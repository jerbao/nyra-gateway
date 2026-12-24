package nyra

import (
	"net/http"
	"testing"
	"time"
)

var quotaNow = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

func quotaCases() []struct {
	name    string
	windows []window
	want    bool
} {
	future := quotaNow.Add(time.Hour).Format(time.RFC3339)
	past := quotaNow.Add(-time.Hour).Format(time.RFC3339)
	full := func(reset string) window { return window{Scope: "account", UsedPercent: fp(100), ResetsAt: reset} }
	return []struct {
		name    string
		windows []window
		want    bool
	}{
		{"no windows", nil, true},
		{"below 100 with future reset", []window{{Scope: "account", UsedPercent: fp(99.9), ResetsAt: future}}, true},
		{"used nil", []window{{Scope: "account", ResetsAt: future}}, true},
		{"100 and reset in the past", []window{full(past)}, true},
		{"100 and reset exactly now", []window{full(quotaNow.Format(time.RFC3339))}, true},
		{"100 and future reset", []window{full(future)}, false},
		{"above 100 and future reset", []window{{Scope: "account", UsedPercent: fp(120), ResetsAt: future}}, false},
		{"100 without reset", []window{full("")}, false},
		{"100 with invalid reset", []window{full("tomorrow")}, false},
		{"two full, both reset", []window{full(past), full(past)}, true},
		{"two full, first still closed", []window{full(future), full(past)}, false},
		{"two full, second still closed", []window{full(past), full(future)}, false},
		{"model scope does not count", []window{{Scope: "model", UsedPercent: fp(100), ResetsAt: future}}, true},
	}
}

func TestQuotaLeft(t *testing.T) {
	for _, c := range quotaCases() {
		t.Run(c.name, func(t *testing.T) {
			if got := quotaLeft(account{Windows: c.windows}, quotaNow); got != c.want {
				t.Fatalf("quotaLeft(%+v) = %v, want %v", c.windows, got, c.want)
			}
		})
	}
}

func TestHasOtherReady(t *testing.T) {
	target := account{ID: "target", groupID: 1}
	check := func(t *testing.T, peer account, want bool) {
		t.Helper()
		if got := hasOtherReady([]account{target, peer}, &target, quotaNow); got != want {
			t.Fatalf("hasOtherReady(%+v) = %v, want %v", peer, got, want)
		}
	}
	peer := func(state string, windows []window) account {
		return account{ID: "peer", groupID: 1, State: state, selectable: true, Windows: windows}
	}
	for _, c := range quotaCases() {
		for _, state := range []string{"ready", "limited"} {
			t.Run(state+"/"+c.name, func(t *testing.T) { check(t, peer(state, c.windows), c.want) })
		}
	}
	reset := []window{{Scope: "account", UsedPercent: fp(100), ResetsAt: quotaNow.Add(-time.Hour).Format(time.RFC3339)}}
	for name, change := range map[string]func(*account){
		"same account":                   func(a *account) { a.ID = target.ID },
		"other group":                    func(a *account) { a.groupID = 2 },
		"draining":                       func(a *account) { a.Draining = true },
		"disabled":                       func(a *account) { a.State = "disabled" },
		"reauth_required":                func(a *account) { a.State = "reauth_required" },
		"unavailable":                    func(a *account) { a.State = "unavailable" },
		"account or model in a cooldown": func(a *account) { a.selectable = false },
	} {
		t.Run(name, func(t *testing.T) {
			p := peer("limited", reset)
			change(&p)
			check(t, p, false)
		})
	}
}

// limitedPeer exhausts the other account's quota and checks that the listing still reports it as limited.
func (f *patchFixture) limitedPeer(t *testing.T, resetAt time.Time) {
	t.Helper()
	f.setQuota(t, f.others[0].credentialID, 1, resetAt)
	accounts, err := f.api.list(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, acc := range accounts {
		if acc.ID == f.others[0].ID && (acc.State != "limited" || !acc.selectable) {
			t.Fatalf("fixture: peer state = %q selectable = %v, want limited and selectable", acc.State, acc.selectable)
		}
	}
}

func TestAutoDrainCountsALimitedPeerPastItsReset(t *testing.T) {
	t.Setenv(autoDrainEnv, "")
	f := newPatchFixture(t)
	now := time.Now()
	f.hot(t, f.account, now)
	f.limitedPeer(t, now.Add(-time.Minute))
	for _, sweep := range []string{"first", "next"} {
		f.api.autoDrain(t.Context(), now)
		if entry, ok := f.api.drain.get(f.account); !ok || !entry.Auto {
			t.Fatalf("%s sweep: the account must be auto drained: %+v ok=%v", sweep, entry, ok)
		}
	}
}

func TestAutoDrainIgnoresALimitedPeerBeforeItsReset(t *testing.T) {
	t.Setenv(autoDrainEnv, "")
	f := newPatchFixture(t)
	now := time.Now()
	f.hot(t, f.account, now)
	f.limitedPeer(t, now.Add(time.Hour))
	f.api.autoDrain(t.Context(), now)
	if f.api.drain.has(f.account) {
		t.Fatal("must not drain beside a peer that is still exhausted")
	}
	if _, err := f.api.drain.setAuto(f.account, f.group, now); err != nil {
		t.Fatal(err)
	}
	f.api.autoDrain(t.Context(), now)
	if f.api.drain.has(f.account) {
		t.Fatal("an existing auto drain must end while the peer is exhausted")
	}
}

func TestPatchDrainingAcceptedBesideAnAutoDrainedAccount(t *testing.T) {
	t.Setenv(autoDrainEnv, "")
	f := newPatchFixture(t)
	now := time.Now()
	peer := f.others[0].credentialID
	f.hot(t, peer, now)
	f.cool(t, f.account, now)
	f.api.autoDrain(t.Context(), now)
	if entry, ok := f.api.drain.get(peer); !ok || !entry.Auto {
		t.Fatalf("fixture: peer must be auto drained: %+v ok=%v", entry, ok)
	}
	if code, got := f.patch(t, `{"draining":true}`); code != http.StatusOK || !got.Draining {
		t.Fatalf("PATCH beside an auto drained peer -> %d %+v", code, got)
	}
	if entry, ok := f.api.drain.get(f.account); !ok || entry.Auto {
		t.Fatalf("the patched account must be a manual drain: %+v ok=%v", entry, ok)
	}
	f.api.autoDrain(t.Context(), now)
	if f.api.drain.has(peer) {
		t.Fatal("the next sweep must release the peer's auto drain")
	}
	if entry, ok := f.api.drain.get(f.account); !ok || entry.Auto {
		t.Fatalf("the manual drain must survive the sweep: %+v ok=%v", entry, ok)
	}
	// The target is drained by hand, so the peer is now the last serving account.
	if code, _ := f.patchID(t, f.others[0].ID, `{"draining":true}`); code != http.StatusConflict || f.api.drain.has(peer) {
		t.Fatalf("PATCH beside a manually drained peer -> %d, want 409", code)
	}
}
