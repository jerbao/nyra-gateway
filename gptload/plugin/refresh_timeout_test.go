package nyra

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"gorm.io/gorm"

	"gpt-load/internal/storage/models"
)

type refreshRequestKey struct{}

// gateRefresh mounts GET /usage/refresh and hooks its queries. onRefresh sees the observation refreshes,
// onListing the n-th listing of the request (the fixture has one group, so one group query per listing).
func (f *patchFixture) gateRefresh(t *testing.T, onRefresh func(*gorm.DB), onListing func(int32, *gorm.DB)) {
	t.Helper()
	f.engine.GET("/usage/refresh", f.api.usageRefresh)
	var listings atomic.Int32
	if err := f.db.Callback().Query().Before("gorm:query").Register("test:gate_refresh", func(tx *gorm.DB) {
		// The fixture database has a single connection: stall only before one is taken, never inside a transaction.
		if _, pooled := tx.Statement.ConnPool.(*sql.DB); !pooled {
			return
		}
		// Only the request context carries the key; the observation refreshes run on their own context.
		if tx.Statement.Context.Value(refreshRequestKey{}) == nil {
			onRefresh(tx)
		} else if tx.Statement.Table == "groups" {
			onListing(listings.Add(1), tx)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *patchFixture) serveRefresh() (*httptest.ResponseRecorder, <-chan time.Duration) {
	return f.serveRefreshContext(context.Background())
}

func (f *patchFixture) serveRefreshContext(ctx context.Context) (*httptest.ResponseRecorder, <-chan time.Duration) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/usage/refresh", nil)
	req = req.WithContext(context.WithValue(ctx, refreshRequestKey{}, true))
	answered := make(chan time.Duration, 1)
	start := time.Now()
	go func() {
		f.engine.ServeHTTP(rec, req)
		answered <- time.Since(start)
	}()
	return rec, answered
}

// failRefresh keeps the observation refreshes away from the real upstream.
func failRefresh(tx *gorm.DB) { _ = tx.AddError(errors.New("no upstream in tests")) }

// stall holds queries until the test ends, then fails them, so a released refresh never reaches the upstream.
type stall struct {
	release         chan struct{}
	stuck, returned atomic.Int32
}

// newStall must be called after the fixtures, so its cleanup runs before their databases close.
func newStall(t *testing.T) *stall {
	s := &stall{release: make(chan struct{})}
	t.Cleanup(func() {
		close(s.release)
		for wait := time.Now().Add(5 * time.Second); s.returned.Load() != s.stuck.Load() && time.Now().Before(wait); {
			time.Sleep(10 * time.Millisecond)
		}
	})
	return s
}

func (s *stall) hold(tx *gorm.DB) {
	s.stuck.Add(1)
	<-s.release
	failRefresh(tx)
	s.returned.Add(1)
}

// refreshContext gates /usage/refresh and hands out the context of the observation refreshes,
// taken from their first query. Its cleanup lets the refreshes end before the fake upstream goes away.
func (f *patchFixture) refreshContext(t *testing.T, upstream *codexUpstream) <-chan context.Context {
	t.Helper()
	seen := make(chan context.Context, 1)
	var first atomic.Pointer[context.Context]
	f.gateRefresh(t, func(tx *gorm.DB) {
		ctx := tx.Statement.Context
		if first.CompareAndSwap(nil, &ctx) {
			seen <- ctx
		}
	}, func(int32, *gorm.DB) {})
	t.Cleanup(func() {
		upstream.release()
		if ctx := first.Load(); ctx != nil {
			select {
			case <-(*ctx).Done():
			case <-time.After(5 * time.Second):
			}
		}
	})
	return seen
}

func awaitContext(t *testing.T, seen <-chan context.Context) context.Context {
	t.Helper()
	select {
	case ctx := <-seen:
		return ctx
	case <-time.After(5 * time.Second):
		t.Fatal("no query ran on a context of the observation refreshes")
		return nil
	}
}

// wantCanceled waits for the handler to cancel the refresh context, which it does once every refresh ended.
func wantCanceled(t *testing.T, refreshCtx context.Context) {
	t.Helper()
	select {
	case <-refreshCtx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the refresh context was not canceled after the refreshes ended")
	}
	if err := refreshCtx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("refresh context ended with %v, want %v", err, context.Canceled)
	}
}

// codexUpstream stands in for the Codex usage and token endpoints. The imported access tokens are refused,
// which forces a token exchange; the exchanges answer only after release.
type codexUpstream struct {
	exchanging chan struct{}
	release    func()
}

// newCodexUpstream replaces http.DefaultTransport, which the upstream clones for every Codex request,
// so no upstream code is patched and nothing leaves the machine.
func newCodexUpstream(t *testing.T) *codexUpstream {
	t.Helper()
	held := make(chan struct{})
	u := &codexUpstream{exchanging: make(chan struct{}, 16), release: sync.OnceFunc(func() { close(held) })}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			token := r.PostFormValue("refresh_token")
			u.exchanging <- struct{}{}
			<-held
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "new-" + token, "refresh_token": "new-" + token, "expires_in": 3600})
		case strings.HasPrefix(r.Header.Get("Authorization"), "Bearer new-"):
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	previous := http.DefaultTransport
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.InsecureSkipVerify = true
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	http.DefaultTransport = transport
	t.Cleanup(func() {
		u.release()
		server.Close()
		http.DefaultTransport = previous
	})
	return u
}

// awaitExchange returns once a token exchange is in flight. The upstream observes one account at a time,
// so the other refreshes are still queued behind it.
func (u *codexUpstream) awaitExchange(t *testing.T) {
	t.Helper()
	select {
	case <-u.exchanging:
	case <-time.After(5 * time.Second):
		t.Fatal("no token exchange started")
	}
}

// wantRefreshed releases the held exchanges and checks that every refresh finished its work.
func (u *codexUpstream) wantRefreshed(t *testing.T, f *patchFixture, refreshCtx context.Context) {
	t.Helper()
	if err := refreshCtx.Err(); err != nil {
		t.Errorf("refresh context = %v with exchanges in flight, want it alive", err)
	}
	u.release()
	wantCanceled(t, refreshCtx)
	var credentials []models.Credential
	if err := f.db.Find(&credentials).Error; err != nil {
		t.Fatal(err)
	}
	if len(credentials) != 1+len(f.others) {
		t.Fatalf("credentials = %d, want %d", len(credentials), 1+len(f.others))
	}
	for _, c := range credentials {
		if c.AuthState != models.CredentialAuthStateReady || c.AuthErrorCode != "" {
			t.Errorf("credential %d: auth_state=%s code=%s, want ready", c.ID, c.AuthState, c.AuthErrorCode)
		}
		observation, err := f.api.deps.Service.GetCredentialObservation(t.Context(), c.GroupID, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if observation.ObservedAtMS == nil || observation.LastErrorCode != "" {
			t.Errorf("credential %d: observed_at_ms=%v last_error_code=%q, want a recorded observation", c.ID, observation.ObservedAtMS, observation.LastErrorCode)
		}
	}
}

// A client that gives up must not cut the token exchanges it started.
func TestUsageRefreshOutlivesACanceledRequest(t *testing.T) {
	f := newPatchFixture(t)
	upstream := newCodexUpstream(t)
	refreshing := f.refreshContext(t, upstream)
	ctx, giveUp := context.WithCancel(t.Context())
	defer giveUp()

	_, answered := f.serveRefreshContext(ctx)
	upstream.awaitExchange(t)
	giveUp()
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("the canceled request did not return")
	}
	upstream.wantRefreshed(t, f, awaitContext(t, refreshing))
}

func TestUsageRefreshCancelsItsContextWhenTheRefreshesEnd(t *testing.T) {
	f := newPatchFixture(t)
	upstream := newCodexUpstream(t)
	upstream.release()
	refreshing := f.refreshContext(t, upstream)

	rec, answered := f.serveRefresh()
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("GET /usage/refresh did not answer")
	}
	refreshUsage(t, rec)
	// No waiting here: the handler cancels before it answers.
	refreshCtx := awaitContext(t, refreshing)
	if err := refreshCtx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("refresh context = %v after the answer, want %v", err, context.Canceled)
	}
}

// refreshUsage decodes a 200 answer into its fetched_at and its codex accounts by id.
func refreshUsage(t *testing.T, rec *httptest.ResponseRecorder) (time.Time, map[any]map[string]any) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /usage/refresh -> %d %s", rec.Code, rec.Body)
	}
	var usage struct {
		FetchedAt time.Time `json:"fetched_at"`
		Providers map[string]struct {
			Accounts []map[string]any `json:"accounts"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &usage); err != nil {
		t.Fatal(err)
	}
	accounts := map[any]map[string]any{}
	for _, acc := range usage.Providers["codex"].Accounts {
		accounts[acc["id"]] = acc
	}
	return usage.FetchedAt, accounts
}

func wantManualDrain(t *testing.T, acc map[string]any) {
	t.Helper()
	if acc["draining"] != true {
		t.Errorf("draining = %v, want true", acc["draining"])
	}
	if auto, present := acc["auto_draining"]; present {
		t.Errorf("auto_draining = %v, want the key absent", auto)
	}
}

// Waits out the real refreshDeadline and answerDeadline, both constants. The requests run at once,
// so the suite pays only the longer wait. No t.Parallel: the fixture uses t.Setenv.
func TestUsageRefreshDeadlines(t *testing.T) {
	if testing.Short() {
		t.Skip("waits answerDeadline")
	}
	// slow: the refreshes never end, the final listing works. cut: the final listing never ends either.
	// late: like slow, but the first listing alone takes 3 s; refreshDeadline still counts from the request.
	slow, cut, late := newAutoDrainedFixture(t), newAutoDrainedFixture(t), newAutoDrainedFixture(t)
	// exchange: the answer leaves with token exchanges in flight.
	exchange := newPatchFixture(t)
	slow.wantDrainJSON(t, slow.id, "draining", true, true)
	cut.wantDrainJSON(t, cut.id, "draining", true, true)

	slowRefresh, cutRefresh, cutListing := newStall(t), newStall(t), newStall(t)
	slow.gateRefresh(t, slowRefresh.hold, func(int32, *gorm.DB) {})
	refreshing := make(chan struct{}, 1)
	cut.gateRefresh(t, func(tx *gorm.DB) {
		select {
		case refreshing <- struct{}{}:
		default:
		}
		cutRefresh.hold(tx)
	}, func(n int32, tx *gorm.DB) {
		if n == 2 {
			cutListing.hold(tx)
		}
	})

	lateRefresh := newStall(t)
	var lateFinalAt time.Time
	late.gateRefresh(t, lateRefresh.hold, func(n int32, tx *gorm.DB) {
		switch n {
		case 1:
			time.Sleep(3 * time.Second)
		case 2:
			lateFinalAt = time.Now()
			if err := late.db.Exec("UPDATE credentials SET name = ? WHERE id = ?", "renamed", late.account).Error; err != nil {
				_ = tx.AddError(err)
			}
		}
	})

	upstream := newCodexUpstream(t)
	exchanging := exchange.refreshContext(t, upstream)

	start := time.Now()
	_, exchangeAnswered := exchange.serveRefresh()
	lateRec, lateAnswered := late.serveRefresh()
	slowRec, slowAnswered := slow.serveRefresh()
	cutRec, cutAnswered := cut.serveRefresh()

	// A refresh in flight means the first listing is done: turn both auto drains into manual ones now.
	select {
	case <-refreshing:
	case <-time.After(5 * time.Second):
		t.Fatal("no observation refresh started")
	}
	listedBy := time.Now()
	for _, f := range []*patchFixture{slow, cut} {
		if err := f.api.drain.set(f.account, f.group, time.Now()); err != nil {
			t.Fatal(err)
		}
	}

	wait := func(name string, answered <-chan time.Duration, atLeast, below time.Duration) {
		t.Helper()
		select {
		case elapsed := <-answered:
			if elapsed < atLeast || elapsed >= below {
				t.Fatalf("%s: answered after %v, want [%v, %v)", name, elapsed, atLeast, below)
			}
		case <-time.After(time.Until(start.Add(answerDeadline + 5*time.Second))):
			t.Fatalf("%s: GET /usage/refresh did not answer", name)
		}
	}
	upstream.awaitExchange(t)
	wait("token exchange", exchangeAnswered, refreshDeadline, answerDeadline)
	upstream.wantRefreshed(t, exchange, awaitContext(t, exchanging))
	wait("slow refresh", slowAnswered, refreshDeadline, answerDeadline)
	wait("slow first listing", lateAnswered, refreshDeadline, answerDeadline)
	// 15 s is what the quota plugin waits.
	wait("stuck listing", cutAnswered, answerDeadline, 15*time.Second)

	if want := int32(1 + len(slow.others)); slowRefresh.stuck.Load() != want || slowRefresh.returned.Load() != 0 {
		t.Fatalf("refreshes stuck=%d returned=%d, want %d still running", slowRefresh.stuck.Load(), slowRefresh.returned.Load(), want)
	}
	if cutListing.stuck.Load() != 1 || cutListing.returned.Load() != 0 {
		t.Fatalf("final listings stuck=%d returned=%d, want 1 still running", cutListing.stuck.Load(), cutListing.returned.Load())
	}

	if want := int32(1 + len(late.others)); lateRefresh.stuck.Load() != want || lateRefresh.returned.Load() != 0 {
		t.Fatalf("slow first listing: refreshes stuck=%d returned=%d, want %d still running", lateRefresh.stuck.Load(), lateRefresh.returned.Load(), want)
	}
	lateFetchedAt, lateAccounts := refreshUsage(t, lateRec)
	if got := lateAccounts[late.id]["name"]; got != "renamed" {
		t.Errorf("slow first listing: name = %v, want the one of the final listing", got)
	}
	if lateFetchedAt.Before(lateFinalAt.Truncate(time.Second)) {
		t.Errorf("slow first listing: fetched_at = %v, want the final listing, not before %v", lateFetchedAt, lateFinalAt)
	}

	_, accounts := refreshUsage(t, slowRec)
	wantManualDrain(t, accounts[slow.id])

	fetchedAt, accounts := refreshUsage(t, cutRec)
	if len(accounts) != 1+len(cut.others) {
		t.Errorf("accounts = %v, want the %d of the first listing", accounts, 1+len(cut.others))
	}
	wantManualDrain(t, accounts[cut.id])
	// fetched_at has whole seconds; the answer comes answerDeadline later, so it cannot pass for the first listing.
	if fetchedAt.Before(start.Truncate(time.Second)) || fetchedAt.After(listedBy) {
		t.Errorf("fetched_at = %v, want the first listing, between %v and %v", fetchedAt, start, listedBy)
	}
}

func TestUsageRefreshAnswersFromTheFinalListing(t *testing.T) {
	f := newAutoDrainedFixture(t)
	var finalAt time.Time
	f.gateRefresh(t, failRefresh, func(n int32, tx *gorm.DB) {
		if n != 2 {
			return
		}
		// Puts the final listing in a later second than the first; fetched_at has whole seconds.
		time.Sleep(1100 * time.Millisecond)
		finalAt = time.Now()
		if err := f.db.Exec("UPDATE credentials SET name = ? WHERE id = ?", "renamed", f.account).Error; err != nil {
			_ = tx.AddError(err)
		}
	})

	rec, answered := f.serveRefresh()
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("GET /usage/refresh did not answer")
	}
	fetchedAt, accounts := refreshUsage(t, rec)
	if got := accounts[f.id]["name"]; got != "renamed" {
		t.Errorf("name = %v, want the one of the final listing", got)
	}
	if fetchedAt.Before(finalAt.Truncate(time.Second)) {
		t.Errorf("fetched_at = %v, want the final listing, not before %v", fetchedAt, finalAt)
	}
}

func TestUsageRefreshFinalListingFailure(t *testing.T) {
	for _, test := range []struct {
		name string
		fail func(*gorm.DB)
		code int
	}{
		{"error", func(tx *gorm.DB) { _ = tx.AddError(gorm.ErrRecordNotFound) }, http.StatusNotFound},
		// Without the recover in the listing goroutine this kills the test binary.
		{"panic", func(*gorm.DB) { panic("listing blew up") }, http.StatusInternalServerError},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAutoDrainedFixture(t)
			previous := logrus.StandardLogger().ReplaceHooks(logrus.LevelHooks{})
			t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(previous) })
			logged := logtest.NewGlobal()
			f.gateRefresh(t, failRefresh, func(n int32, tx *gorm.DB) {
				if n == 2 {
					test.fail(tx)
				}
			})

			rec, answered := f.serveRefresh()
			select {
			case <-answered:
			case <-time.After(5 * time.Second):
				t.Fatal("GET /usage/refresh did not answer")
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if rec.Code != test.code || body["error"] == nil || body["providers"] != nil {
				t.Fatalf("GET /usage/refresh -> %d %s, want %d with an error only", rec.Code, rec.Body, test.code)
			}
			if test.name != "panic" {
				return
			}
			panics := 0
			for _, entry := range logged.AllEntries() {
				line, err := entry.String()
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(line, "listing blew up") {
					t.Errorf("log carries the panic value: %s", line)
				}
				if strings.Contains(entry.Message, "nyra plugin: usage refresh listing panicked") {
					panics++
					if entry.Level != logrus.ErrorLevel {
						t.Errorf("level = %v, want error", entry.Level)
					}
				}
			}
			if panics != 1 {
				t.Errorf("panic logged %d times, want 1", panics)
			}
		})
	}
}
