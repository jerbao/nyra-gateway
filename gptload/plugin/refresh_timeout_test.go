package nyra

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
)

// Waits out the real refreshDeadline, a constant. No t.Parallel: the fixture uses t.Setenv.
func TestUsageRefreshTimeoutAnswersWithCurrentState(t *testing.T) {
	if testing.Short() {
		t.Skip("waits refreshDeadline")
	}
	f := newAutoDrainedFixture(t)
	f.engine.GET("/usage/refresh", f.api.usageRefresh)
	f.wantDrainJSON(t, f.id, "draining", true, true)
	if code, _ := f.patch(t, `{"draining":true}`); code != http.StatusOK {
		t.Fatalf("manual drain over the auto one -> %d", code)
	}

	// Only the refresh queries carry a deadline here, so only the observation refreshes get stuck.
	var stuck, returned atomic.Int32
	release := make(chan struct{})
	if err := f.db.Callback().Query().Before("gorm:query").Register("test:stall_refresh", func(tx *gorm.DB) {
		// The fixture database has a single connection: stall only before one is taken, never inside a transaction.
		_, pooled := tx.Statement.ConnPool.(*sql.DB)
		if _, ok := tx.Statement.Context.Deadline(); !ok || !pooled {
			return
		}
		stuck.Add(1)
		<-release
		// Fail the query so the released refresh never reaches the upstream.
		_ = tx.AddError(errors.New("released by test"))
		returned.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		close(release)
		for wait := time.Now().Add(5 * time.Second); returned.Load() != stuck.Load() && time.Now().Before(wait); {
			time.Sleep(10 * time.Millisecond)
		}
	})

	rec := httptest.NewRecorder()
	answered := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(answered)
		f.engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage/refresh", nil))
	}()
	select {
	case <-answered:
	case <-time.After(refreshDeadline + 5*time.Second):
		t.Fatal("GET /usage/refresh did not answer after its deadline")
	}
	if elapsed := time.Since(start); elapsed < refreshDeadline {
		t.Fatalf("answered after %v, before the deadline of %v", elapsed, refreshDeadline)
	}
	if want := int32(1 + len(f.others)); stuck.Load() != want || returned.Load() != 0 {
		t.Fatalf("refreshes stuck=%d returned=%d, want %d still running", stuck.Load(), returned.Load(), want)
	}

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /usage/refresh -> %d %s", rec.Code, rec.Body)
	}
	var usage struct {
		Providers map[string]struct {
			Accounts []map[string]any `json:"accounts"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &usage); err != nil {
		t.Fatal(err)
	}
	for _, acc := range usage.Providers["codex"].Accounts {
		if acc["id"] != f.id {
			continue
		}
		if acc["draining"] != true {
			t.Errorf("draining = %v, want true", acc["draining"])
		}
		if auto, present := acc["auto_draining"]; present {
			t.Errorf("auto_draining = %v, want the key absent", auto)
		}
		return
	}
	t.Fatalf("account %s not listed: %s", f.id, rec.Body)
}
