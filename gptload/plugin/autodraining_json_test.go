package nyra

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// wantDrainJSON reads the account from the raw bodies of GET /usage and GET /accounts, so an absent key differs from false.
// A nil draining or auto means the key must be absent.
func (f *patchFixture) wantDrainJSON(t *testing.T, id, state string, draining, auto any) {
	t.Helper()
	get := func(path string, into any) {
		t.Helper()
		rec := httptest.NewRecorder()
		f.engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s -> %d %s", path, rec.Code, rec.Body)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			t.Fatal(err)
		}
	}
	var usage struct {
		Providers map[string]struct {
			Accounts []map[string]any `json:"accounts"`
		} `json:"providers"`
	}
	get("/usage", &usage)
	var listing struct {
		Accounts []map[string]any `json:"accounts"`
	}
	get("/accounts", &listing)
	for path, accounts := range map[string][]map[string]any{"/usage": usage.Providers["codex"].Accounts, "/accounts": listing.Accounts} {
		found := false
		for _, acc := range accounts {
			if acc["id"] != id {
				continue
			}
			found = true
			if acc["state"] != state {
				t.Errorf("GET %s: state = %v, want %q", path, acc["state"], state)
			}
			for key, want := range map[string]any{"draining": draining, "auto_draining": auto} {
				if got, present := acc[key]; present != (want != nil) || got != want {
					t.Errorf("GET %s: %s = %v (present=%v), want %v", path, key, got, present, want)
				}
			}
		}
		if !found {
			t.Fatalf("GET %s: account %s not listed: %v", path, id, accounts)
		}
	}
}

// newAutoDrainedFixture has the first account auto drained by the quota sweep and the GET routes mounted.
func newAutoDrainedFixture(t *testing.T) *patchFixture {
	t.Helper()
	t.Setenv(autoDrainEnv, "")
	f := newPatchFixture(t)
	f.engine.GET("/usage", f.api.usage)
	f.engine.GET("/accounts", f.api.accounts)
	now := time.Now()
	f.hot(t, f.account, now)
	f.cool(t, f.others[0].credentialID, now)
	f.api.autoDrain(t.Context(), now)
	return f
}

func TestAutoDrainingJSONMarksOnlyTheAutoDrain(t *testing.T) {
	f := newAutoDrainedFixture(t)
	f.wantDrainJSON(t, f.id, "draining", true, true)
	f.wantDrainJSON(t, f.others[0].ID, "ready", nil, nil)

	if code, _ := f.patch(t, `{"draining":true}`); code != http.StatusOK {
		t.Fatalf("manual drain over the auto one -> %d", code)
	}
	f.wantDrainJSON(t, f.id, "draining", true, nil)
}

func TestAutoDrainingJSONAbsentOnManualDrain(t *testing.T) {
	f := newPatchFixture(t)
	f.engine.GET("/usage", f.api.usage)
	f.engine.GET("/accounts", f.api.accounts)
	f.cool(t, f.account, time.Now())
	if code, _ := f.patch(t, `{"draining":true}`); code != http.StatusOK {
		t.Fatalf("manual drain -> %d", code)
	}
	f.wantDrainJSON(t, f.id, "draining", true, nil)
}

func TestAutoDrainingJSONAbsentOnDisabledAccountWithAutoEntry(t *testing.T) {
	f := newAutoDrainedFixture(t)
	// Disabled behind the plugin's back: PATCH would also clear the drain entry.
	if err := f.api.disableCredential(t.Context(), f.group, f.account); err != nil {
		t.Fatal(err)
	}
	if entry, ok := f.api.drain.get(f.account); !ok || !entry.Auto {
		t.Fatalf("fixture: the auto entry must still be recorded: %+v ok=%v", entry, ok)
	}
	f.wantDrainJSON(t, f.id, "disabled", nil, nil)
}
