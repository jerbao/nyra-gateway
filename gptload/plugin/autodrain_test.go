package nyra

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpt-load/internal/control"
	"gpt-load/internal/storage/models"
)

func TestQuotaHot(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour).Format(time.RFC3339)
	past := now.Add(-time.Hour).Format(time.RFC3339)
	for _, c := range []struct {
		name string
		w    window
		want bool
	}{
		{"90 and future reset", window{Scope: "account", UsedPercent: fp(90), ResetsAt: future}, true},
		{"100 and future reset", window{Scope: "account", UsedPercent: fp(100), ResetsAt: future}, true},
		{"89.9", window{Scope: "account", UsedPercent: fp(89.9), ResetsAt: future}, false},
		{"reset in the past", window{Scope: "account", UsedPercent: fp(95), ResetsAt: past}, false},
		{"reset exactly now", window{Scope: "account", UsedPercent: fp(95), ResetsAt: now.Format(time.RFC3339)}, false},
		{"reset empty", window{Scope: "account", UsedPercent: fp(95)}, false},
		{"reset invalid", window{Scope: "account", UsedPercent: fp(95), ResetsAt: "tomorrow"}, false},
		{"scope model", window{Scope: "model", UsedPercent: fp(95), ResetsAt: future}, false},
		{"used nil", window{Scope: "account", ResetsAt: future}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := quotaHot(account{Windows: []window{c.w}}, now); got != c.want {
				t.Fatalf("quotaHot(%+v) = %v, want %v", c.w, got, c.want)
			}
		})
	}
	if quotaHot(account{}, now) {
		t.Fatal("account without windows must not be hot")
	}
	cool, hot := window{Scope: "account", UsedPercent: fp(10), ResetsAt: future}, window{Scope: "account", UsedPercent: fp(95), ResetsAt: future}
	if !quotaHot(account{Windows: []window{cool, hot}}, now) {
		t.Fatal("any hot window makes the account hot")
	}
}

// setQuota writes the observation row that the control service lists for the credential.
func (f *patchFixture) setQuota(t *testing.T, credentialID uint, utilization float64, resetAt time.Time) {
	t.Helper()
	var credential models.Credential
	if err := f.db.Where("id = ?", credentialID).Take(&credential).Error; err != nil {
		t.Fatal(err)
	}
	resetMS := resetAt.UnixMilli()
	snapshot, err := json.Marshal(control.CredentialObservationSnapshot{
		QuotaWindows: []control.ObservationQuotaWindow{{
			ID: "five-hour", Label: "5h", Scope: "account", Unit: "ratio",
			Utilization: &utilization, ResetAtMS: &resetMS, State: "available",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	nowMS := time.Now().UnixMilli()
	row := models.CredentialObservation{
		CredentialID: credential.ID, IdentityFingerprint: credential.IdentityFingerprint,
		SchemaVersion: 1, ObservationVersion: 1, SnapshotJSON: snapshot,
		State: models.CredentialObservationFresh, ObservedAtMS: &nowMS, LastAttemptAtMS: &nowMS, UpdatedAtMS: nowMS,
	}
	if err := f.db.Save(&row).Error; err != nil {
		t.Fatal(err)
	}
}

func (f *patchFixture) hot(t *testing.T, credentialID uint, now time.Time) {
	t.Helper()
	f.setQuota(t, credentialID, 0.95, now.Add(time.Hour))
}

func (f *patchFixture) cool(t *testing.T, credentialID uint, now time.Time) {
	t.Helper()
	f.setQuota(t, credentialID, 0.10, now.Add(time.Hour))
}

// cooldownAccount puts the whole credential in cooldown and returns how to clear it.
func (f *patchFixture) cooldownAccount(t *testing.T, credentialID uint, until time.Time) func() {
	t.Helper()
	if !f.registry.SetCooldown(credentialID, until) {
		t.Fatal("fixture: account cooldown not set")
	}
	return func() {
		if !f.registry.ClearCooldownIfMatch(credentialID, until) {
			t.Fatal("fixture: account cooldown not cleared")
		}
	}
}

// cooldownModel puts one model of the credential in cooldown and returns how to clear it.
func (f *patchFixture) cooldownModel(t *testing.T, credentialID uint, until time.Time) func() {
	t.Helper()
	ref, ok := f.registry.CredentialRef(credentialID)
	if !ok {
		t.Fatal("fixture: no credential ref")
	}
	if accepted, _ := f.registry.SetModelCooldown(ref, "gpt-5.2", until, time.Now()); !accepted {
		t.Fatal("fixture: model cooldown not set")
	}
	return func() {
		if !f.registry.ClearModelCooldowns(credentialID) {
			t.Fatal("fixture: model cooldown not cleared")
		}
	}
}

func TestAutoDrainFixtureSeesQuota(t *testing.T) {
	f := newPatchFixture(t)
	now := time.Now()
	f.hot(t, f.account, now)
	accounts, err := f.api.list(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, acc := range accounts {
		if acc.ID == f.id && !quotaHot(acc, now) {
			t.Fatalf("fixture quota not visible: %+v", acc.Windows)
		}
	}
}

func TestAutoDrainDrainsHotAccountWithAnotherServing(t *testing.T) {
	t.Setenv(autoDrainEnv, "")
	f := newPatchFixture(t)
	now := time.Now()
	f.hot(t, f.account, now)
	f.cool(t, f.others[0].credentialID, now)
	f.api.autoDrain(t.Context(), now)
	entry, ok := f.api.drain.get(f.account)
	if !ok || !entry.Auto || entry.GroupID != f.group {
		t.Fatalf("hot account must be auto drained in its group: %+v ok=%v", entry, ok)
	}
	if f.api.drain.has(f.others[0].credentialID) {
		t.Fatal("the cool account must keep serving")
	}
}

func TestAutoDrainKeepsLastServingAccount(t *testing.T) {
	for _, c := range []struct {
		name   string
		sizes  []int
		before func(t *testing.T, f *patchFixture)
	}{
		{"only account", []int{1}, nil},
		{"other account disabled", []int{2}, func(t *testing.T, f *patchFixture) {
			if code, _ := f.patchID(t, f.others[0].ID, `{"enabled":false}`); code != 200 {
				t.Fatalf("disable other -> %d", code)
			}
		}},
		{"other account in another group", []int{1, 1}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPatchFixtureGroups(t, c.sizes...)
			now := time.Now()
			for _, other := range f.others {
				f.cool(t, other.credentialID, now)
			}
			if c.before != nil {
				c.before(t, f)
			}
			f.hot(t, f.account, now)
			f.api.autoDrain(t.Context(), now)
			if f.api.drain.has(f.account) {
				t.Fatal("the last serving account of the group must not be drained")
			}
		})
	}
}

func TestAutoDrainDrainsOnlyOneOfTwoHotAccounts(t *testing.T) {
	f := newPatchFixture(t)
	now := time.Now()
	f.hot(t, f.account, now)
	f.hot(t, f.others[0].credentialID, now)
	f.api.autoDrain(t.Context(), now)
	if f.api.drain.has(f.account) == f.api.drain.has(f.others[0].credentialID) {
		t.Fatalf("exactly one of two hot accounts may drain: first=%v second=%v",
			f.api.drain.has(f.account), f.api.drain.has(f.others[0].credentialID))
	}
}

func TestAutoDrainSkipsDisabledAndReauthRequired(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		f := newPatchFixtureGroups(t, 3)
		if code, _ := f.patch(t, `{"enabled":false}`); code != 200 {
			t.Fatalf("disable target -> %d", code)
		}
		now := time.Now()
		f.hot(t, f.account, now)
		f.cool(t, f.others[0].credentialID, now)
		f.api.autoDrain(t.Context(), now)
		if f.api.drain.has(f.account) {
			t.Fatal("a disabled account must not be drained")
		}
	})
	t.Run("reauth_required", func(t *testing.T) {
		f := newPatchFixtureGroups(t, 3)
		if err := f.db.Model(&models.Credential{}).Where("id = ?", f.account).
			Update("auth_state", models.CredentialAuthStateReauthorizationRequired).Error; err != nil {
			t.Fatal(err)
		}
		f.registry.SetCredentialAuthState(f.account, "reauthorization_required")
		accounts, err := f.api.list(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, acc := range accounts {
			if acc.ID == f.id && acc.State != "reauth_required" {
				t.Fatalf("fixture: state = %q, want reauth_required", acc.State)
			}
		}
		now := time.Now()
		f.hot(t, f.account, now)
		f.cool(t, f.others[0].credentialID, now)
		f.api.autoDrain(t.Context(), now)
		if f.api.drain.has(f.account) {
			t.Fatal("a reauth_required account must not be drained")
		}
	})
}

func TestAutoDrainDoesNotTurnManualDrainIntoAuto(t *testing.T) {
	f := newPatchFixture(t)
	if code, _ := f.patch(t, `{"draining":true}`); code != 200 {
		t.Fatalf("manual drain -> %d", code)
	}
	now := time.Now()
	f.hot(t, f.account, now)
	f.cool(t, f.others[0].credentialID, now)
	f.api.autoDrain(t.Context(), now)
	if entry, ok := f.api.drain.get(f.account); !ok || entry.Auto {
		t.Fatalf("manual drain must stay manual: %+v ok=%v", entry, ok)
	}
}

func TestAutoDrainReleasesAutoEntryAfterReset(t *testing.T) {
	f := newPatchFixture(t)
	now := time.Now()
	f.hot(t, f.account, now)
	f.cool(t, f.others[0].credentialID, now)
	f.api.autoDrain(t.Context(), now)
	if !f.api.drain.has(f.account) {
		t.Fatal("fixture: account must be drained first")
	}
	f.api.autoDrain(t.Context(), now.Add(30*time.Minute))
	if !f.api.drain.has(f.account) {
		t.Fatal("still hot before the reset: drain must stay")
	}
	f.api.autoDrain(t.Context(), now.Add(2*time.Hour))
	if f.api.drain.has(f.account) {
		t.Fatal("after the reset time the auto drain must end")
	}
}

func TestAutoDrainReleasesAutoEntryWhenUsageDrops(t *testing.T) {
	f := newPatchFixture(t)
	now := time.Now()
	f.hot(t, f.account, now)
	f.cool(t, f.others[0].credentialID, now)
	f.api.autoDrain(t.Context(), now)
	if !f.api.drain.has(f.account) {
		t.Fatal("fixture: account must be drained first")
	}
	f.cool(t, f.account, now)
	f.api.autoDrain(t.Context(), now)
	if f.api.drain.has(f.account) {
		t.Fatal("auto drain must end when the account is no longer hot")
	}
}

func TestAutoDrainLeavesManualDrainAloneWhenNotHot(t *testing.T) {
	f := newPatchFixture(t)
	if code, _ := f.patch(t, `{"draining":true}`); code != 200 {
		t.Fatalf("manual drain -> %d", code)
	}
	now := time.Now()
	f.cool(t, f.account, now)
	f.api.autoDrain(t.Context(), now)
	f.api.autoDrain(t.Context(), now.Add(3*time.Hour))
	if entry, ok := f.api.drain.get(f.account); !ok || entry.Auto {
		t.Fatalf("manual drain must survive the quota sweep: %+v ok=%v", entry, ok)
	}
}

func TestAutoDrainOffDrainsNothingAndReleasesAutoEntries(t *testing.T) {
	for _, value := range []string{"off", " off "} {
		t.Run(value, func(t *testing.T) {
			t.Setenv(autoDrainEnv, "")
			f := newPatchFixtureGroups(t, 4)
			now := time.Now()
			f.hot(t, f.account, now)
			f.cool(t, f.others[2].credentialID, now)
			f.api.autoDrain(t.Context(), now)
			if !f.api.drain.has(f.account) {
				t.Fatal("fixture: account must be auto drained while enabled")
			}
			manual := f.others[0]
			if code, _ := f.patchID(t, manual.ID, `{"draining":true}`); code != 200 {
				t.Fatalf("manual drain -> %d", code)
			}
			f.hot(t, f.others[1].credentialID, now)

			t.Setenv(autoDrainEnv, value)
			f.api.autoDrain(t.Context(), now)
			if f.api.drain.has(f.account) {
				t.Fatal("off must release the existing auto drain")
			}
			if f.api.drain.has(f.others[1].credentialID) {
				t.Fatal("off must not drain anything new")
			}
			if entry, ok := f.api.drain.get(manual.credentialID); !ok || entry.Auto {
				t.Fatalf("off must not touch a manual drain: %+v ok=%v", entry, ok)
			}
		})
	}
}

func TestAutoDrainStuckListingTimesOutAndFreesPatch(t *testing.T) {
	t.Setenv(autoDrainEnv, "")
	f := newPatchFixtureGroups(t, 3)
	now := time.Now()
	// A working listing would drain the hot account and release the cool auto entry.
	hot, stale := f.account, f.others[0].credentialID
	f.hot(t, hot, now)
	f.cool(t, f.others[1].credentialID, now)
	if _, err := f.api.drain.setAuto(stale, f.group, now); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := f.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	// The pool has a single connection: holding it stalls every query of the listing.
	conn, err := sqlDB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.api.autoDrain(t.Context(), now)
	}()
	select {
	case <-done:
	case <-time.After(autoDrainListTimeout + 5*time.Second):
		_ = conn.Close()
		<-done
		t.Fatalf("autoDrain still stuck %v after start, limit is %v", time.Since(start), autoDrainListTimeout)
	}
	if elapsed := time.Since(start); elapsed < autoDrainListTimeout {
		t.Fatalf("autoDrain returned after %v, before the %v limit: the listing was not stuck", elapsed, autoDrainListTimeout)
	}
	if f.api.drain.has(hot) || !f.api.drain.has(stale) {
		t.Fatalf("a failed listing must not change the drain set: hot=%v stale=%v", f.api.drain.has(hot), f.api.drain.has(stale))
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	patched := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		f.engine.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/accounts/"+f.id, strings.NewReader(`{"name":"after"}`)))
		patched <- rec.Code
	}()
	select {
	case code := <-patched:
		if code != http.StatusOK {
			t.Fatalf("PATCH after the timeout -> %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("PATCH blocked: autoDrain kept patchMu")
	}

	f.api.autoDrain(t.Context(), now)
	if !f.api.drain.has(hot) || f.api.drain.has(stale) {
		t.Fatalf("control: with the database free the sweep must drain and release: hot=%v stale=%v", f.api.drain.has(hot), f.api.drain.has(stale))
	}
}

func TestSweepNeverDisablesAutoEntryButDisablesManual(t *testing.T) {
	now := time.Now()
	var d drainSet
	d.load(filepath.Join(t.TempDir(), drainingFile))
	if _, err := d.setAuto(1, 7, now.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := d.set(2, 7, now.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var disabled []uint
	d.sweep(now, time.Hour, func(groupID, credentialID uint) error {
		disabled = append(disabled, credentialID)
		return nil
	})
	if len(disabled) != 1 || disabled[0] != 2 {
		t.Fatalf("disabled = %v, want only the manual entry 2", disabled)
	}
	if !d.has(1) || d.has(2) {
		t.Fatalf("auto entry must stay and manual must go: %v", d.entries)
	}
}

func TestSweepDrainingKeepsIdleAutoEntryThroughService(t *testing.T) {
	f := newPatchFixture(t)
	now := time.Now()
	f.setQuota(t, f.account, 0.95, now.Add(24*time.Hour))
	f.cool(t, f.others[0].credentialID, now)
	f.api.sweepDraining(now.Add(2 * time.Hour))
	f.api.sweepDraining(now.Add(2*time.Hour + 30*time.Minute))
	entry, ok := f.api.drain.get(f.account)
	if !ok || !entry.Auto {
		t.Fatalf("sweepDraining must auto drain the hot account: %+v ok=%v", entry, ok)
	}
	// Idle for more than the 1h default TTL, quota still hot (reset in 25h): it must not be disabled.
	f.api.sweepDraining(now.Add(5 * time.Hour))
	if !f.api.drain.has(f.account) {
		t.Fatal("auto entry dropped by the sweep while still hot")
	}
	accounts, err := f.api.list(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, acc := range accounts {
		if acc.ID == f.id && !acc.Enabled {
			t.Fatal("an auto drained account must never be disabled by the sweep")
		}
	}
}

func TestDrainAutoFlagPersistsAcrossSaveLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), drainingFile)
	var d drainSet
	d.load(path)
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := d.setAuto(1, 7, now); err != nil {
		t.Fatal(err)
	}
	if err := d.set(2, 7, now); err != nil {
		t.Fatal(err)
	}
	var reloaded drainSet
	reloaded.load(path)
	if e, ok := reloaded.get(1); !ok || !e.Auto || e.GroupID != 7 {
		t.Fatalf("auto flag lost: %+v ok=%v", e, ok)
	}
	if e, ok := reloaded.get(2); !ok || e.Auto {
		t.Fatalf("manual entry came back auto: %+v ok=%v", e, ok)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	if generic["1"]["auto"] != true {
		t.Fatalf(`file must carry "auto": true for the auto entry: %s`, raw)
	}
}

func TestDrainLoadOldFileWithoutAutoIsManual(t *testing.T) {
	path := filepath.Join(t.TempDir(), drainingFile)
	old := `{"5":{"group_id":3,"last_hit":"2026-12-01T10:00:00Z"}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	var d drainSet
	d.load(path)
	if e, ok := d.get(5); !ok || e.Auto || e.GroupID != 3 {
		t.Fatalf("old entry must load as manual: %+v ok=%v", e, ok)
	}
}

func TestDrainSetAutoDoesNotOverwriteExistingEntry(t *testing.T) {
	now := time.Now()
	var d drainSet
	if err := d.set(1, 7, now); err != nil {
		t.Fatal(err)
	}
	if set, err := d.setAuto(1, 7, now); err != nil || set {
		t.Fatalf("setAuto on a manual entry = %v, %v; want false, nil", set, err)
	}
	if e, _ := d.get(1); e.Auto {
		t.Fatal("manual entry turned auto")
	}
}

func TestAutoDrainNeedsAReadyPeer(t *testing.T) {
	for _, c := range []struct {
		name string
		peer func(t *testing.T, f *patchFixture, now time.Time)
	}{
		{"peer at 100%", func(t *testing.T, f *patchFixture, now time.Time) {
			f.setQuota(t, f.others[0].credentialID, 1, now.Add(time.Hour))
		}},
		{"peer without observation", func(*testing.T, *patchFixture, time.Time) {}},
		{"peer in account cooldown", func(t *testing.T, f *patchFixture, now time.Time) {
			f.cool(t, f.others[0].credentialID, now)
			f.cooldownAccount(t, f.others[0].credentialID, now.Add(time.Hour))
		}},
		{"peer with one model in cooldown", func(t *testing.T, f *patchFixture, now time.Time) {
			f.cool(t, f.others[0].credentialID, now)
			f.cooldownModel(t, f.others[0].credentialID, now.Add(time.Hour))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(autoDrainEnv, "")
			f := newPatchFixture(t)
			now := time.Now()
			f.hot(t, f.account, now)
			c.peer(t, f, now)
			f.api.autoDrain(t.Context(), now)
			if f.api.drain.has(f.account) {
				t.Fatal("the account at 95% must not drain without a ready peer")
			}
		})
	}
}

func TestAutoDrainReleasesWhenPeerStopsBeingReady(t *testing.T) {
	for _, c := range []struct {
		name string
		lose func(t *testing.T, f *patchFixture, now time.Time)
	}{
		{"peer reaches 100%", func(t *testing.T, f *patchFixture, now time.Time) {
			f.setQuota(t, f.others[0].credentialID, 1, now.Add(time.Hour))
		}},
		{"peer disabled by PATCH", func(t *testing.T, f *patchFixture, _ time.Time) {
			if code, _ := f.patchID(t, f.others[0].ID, `{"enabled":false}`); code != 200 {
				t.Fatalf("disable peer -> %d", code)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(autoDrainEnv, "")
			f := newPatchFixture(t)
			now := time.Now()
			f.hot(t, f.account, now)
			f.cool(t, f.others[0].credentialID, now)
			f.api.autoDrain(t.Context(), now)
			if !f.api.drain.has(f.account) {
				t.Fatal("fixture: account must be drained first")
			}
			c.lose(t, f, now)
			f.api.autoDrain(t.Context(), now)
			if f.api.drain.has(f.account) {
				t.Fatal("the auto drain must end once no peer is ready")
			}
		})
	}
}

func TestAutoDrainFailedSaveStillDrainsOnlyOne(t *testing.T) {
	t.Setenv(autoDrainEnv, "")
	f := newPatchFixture(t)
	now := time.Now()
	f.hot(t, f.account, now)
	f.hot(t, f.others[0].credentialID, now)
	f.api.drain.path = filepath.Join(t.TempDir(), "missing", drainingFile)
	f.api.autoDrain(t.Context(), now)
	if f.api.drain.has(f.account) == f.api.drain.has(f.others[0].credentialID) {
		t.Fatalf("exactly one of two hot accounts may drain: first=%v second=%v",
			f.api.drain.has(f.account), f.api.drain.has(f.others[0].credentialID))
	}
}

func TestSweepRewritesFileAfterFailedClear(t *testing.T) {
	t.Setenv(autoDrainEnv, "")
	f := newPatchFixture(t)
	now := time.Now()
	good := f.api.drain.path
	f.hot(t, f.account, now)
	f.cool(t, f.others[0].credentialID, now)
	f.api.autoDrain(t.Context(), now)
	f.cool(t, f.account, now)
	f.api.drain.path = filepath.Join(t.TempDir(), "missing", drainingFile)
	f.api.autoDrain(t.Context(), now)
	persisted := func() bool {
		var d drainSet
		d.load(good)
		return d.has(f.account)
	}
	if f.api.drain.has(f.account) || !persisted() {
		t.Fatalf("fixture: want the entry cleared in memory only: memory=%v file=%v", f.api.drain.has(f.account), persisted())
	}
	f.api.drain.path = good
	f.api.sweepDraining(now)
	if persisted() {
		t.Fatal("the next sweep must write the cleared entry to the file")
	}
}

func TestAutoDrainReleasesDuringPeerCooldownAndDrainsAgainAfter(t *testing.T) {
	for _, c := range []struct {
		name     string
		cooldown func(*patchFixture, *testing.T, uint, time.Time) func()
		expire   bool
	}{
		{"account cooldown expires", (*patchFixture).cooldownAccount, true},
		{"account cooldown cleared", (*patchFixture).cooldownAccount, false},
		{"model cooldown expires", (*patchFixture).cooldownModel, true},
		{"model cooldown cleared", (*patchFixture).cooldownModel, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(autoDrainEnv, "")
			f := newPatchFixture(t)
			now := time.Now()
			peer := f.others[0].credentialID
			f.hot(t, f.account, now)
			f.cool(t, peer, now)
			f.api.autoDrain(t.Context(), now)
			if !f.api.drain.has(f.account) {
				t.Fatal("fixture: account must be drained first")
			}
			// The listing reads cooldowns against the real clock, so expiry needs a real wait.
			length := time.Hour
			if c.expire {
				length = 3 * time.Second
			}
			until := time.Now().Add(length)
			clearCooldown := c.cooldown(f, t, peer, until)
			f.api.autoDrain(t.Context(), now)
			if f.api.drain.has(f.account) {
				t.Fatal("the auto drain must end while the peer is in cooldown")
			}
			if c.expire {
				time.Sleep(time.Until(until) + 100*time.Millisecond)
			} else {
				clearCooldown()
			}
			f.api.autoDrain(t.Context(), now)
			if entry, ok := f.api.drain.get(f.account); !ok || !entry.Auto {
				t.Fatalf("the account must be auto drained again: %+v ok=%v", entry, ok)
			}
		})
	}
}

// deleteAccount removes the fixture's first credential through the control service.
func (f *patchFixture) deleteAccount(t *testing.T) {
	t.Helper()
	if err := f.api.deps.Service.DeleteGroupCredential(t.Context(), f.group, f.account); err != nil {
		t.Fatal(err)
	}
}

// persistedDrain reads the entry back from the drain file.
func (f *patchFixture) persistedDrain(id uint) (drainEntry, bool) {
	var d drainSet
	d.load(f.api.drain.path)
	return d.get(id)
}

func TestSweepForgetsAutoEntryOfDeletedAccount(t *testing.T) {
	for _, env := range []string{"", "off"} {
		t.Run("env="+env, func(t *testing.T) {
			t.Setenv(autoDrainEnv, "")
			f := newPatchFixtureGroups(t, 3)
			now := time.Now()
			f.hot(t, f.account, now)
			f.cool(t, f.others[0].credentialID, now)
			f.api.autoDrain(t.Context(), now)
			if _, ok := f.persistedDrain(f.account); !ok {
				t.Fatal("fixture: auto drain must be in the file")
			}
			f.deleteAccount(t)
			t.Setenv(autoDrainEnv, env)
			f.api.sweepDraining(now)
			if f.api.drain.has(f.account) {
				t.Fatal("the entry of a deleted account must leave memory")
			}
			if entry, ok := f.persistedDrain(f.account); ok {
				t.Fatalf("the entry of a deleted account must leave the file: %+v", entry)
			}
		})
	}
}

func TestAutoDrainKeepsManualEntryOfDeletedAccount(t *testing.T) {
	t.Setenv(autoDrainEnv, "")
	f := newPatchFixtureGroups(t, 3)
	if code, _ := f.patch(t, `{"draining":true}`); code != 200 {
		t.Fatalf("manual drain -> %d", code)
	}
	f.deleteAccount(t)
	f.api.autoDrain(t.Context(), time.Now())
	if entry, ok := f.api.drain.get(f.account); !ok || entry.Auto {
		t.Fatalf("manual entry must stay in memory: %+v ok=%v", entry, ok)
	}
	if entry, ok := f.persistedDrain(f.account); !ok || entry.Auto {
		t.Fatalf("manual entry must stay in the file: %+v ok=%v", entry, ok)
	}
}

func TestAutoDrainFailedListingPrunesNothing(t *testing.T) {
	t.Setenv(autoDrainEnv, "")
	f := newPatchFixture(t)
	now := time.Now()
	if _, err := f.api.drain.setAuto(f.account, f.group, now); err != nil {
		t.Fatal(err)
	}
	f.deleteAccount(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.api.list(ctx); err == nil {
		t.Fatal("fixture: the listing must fail")
	}
	f.api.autoDrain(ctx, now)
	if !f.api.drain.has(f.account) {
		t.Fatal("a failed listing must not prune from memory")
	}
	if _, ok := f.persistedDrain(f.account); !ok {
		t.Fatal("a failed listing must not prune from the file")
	}
}

func (f *patchFixture) groupEnabled(t *testing.T, on bool) {
	t.Helper()
	var request control.GroupSettingsUpdateRequest
	request.Enabled.Set, request.Enabled.Value = true, on
	if _, err := f.api.deps.Service.UpdateGroupSettings(t.Context(), f.group, request); err != nil {
		t.Fatal(err)
	}
}

func TestSweepDropsAutoEntryOfDisabledGroupAndDrainsAgainWhenEnabled(t *testing.T) {
	t.Setenv(autoDrainEnv, "")
	f := newPatchFixture(t)
	now := time.Now()
	f.hot(t, f.account, now)
	f.cool(t, f.others[0].credentialID, now)
	f.api.sweepDraining(now)
	if _, ok := f.persistedDrain(f.account); !ok {
		t.Fatal("fixture: auto drain must be in the file")
	}
	f.groupEnabled(t, false)
	f.api.sweepDraining(now)
	if f.api.drain.has(f.account) {
		t.Fatal("the auto entry of a disabled group must leave memory")
	}
	if entry, ok := f.persistedDrain(f.account); ok {
		t.Fatalf("the auto entry of a disabled group must leave the file: %+v", entry)
	}
	f.groupEnabled(t, true)
	f.api.sweepDraining(now)
	if entry, ok := f.persistedDrain(f.account); !ok || !entry.Auto {
		t.Fatalf("the sweep must drain again once the group is back: %+v ok=%v", entry, ok)
	}
}

func TestSweepRewritesFileAfterFailedPrune(t *testing.T) {
	t.Setenv(autoDrainEnv, "")
	f := newPatchFixtureGroups(t, 3)
	now := time.Now()
	good := f.api.drain.path
	f.hot(t, f.account, now)
	f.cool(t, f.others[0].credentialID, now)
	f.api.sweepDraining(now)
	f.deleteAccount(t)
	f.api.drain.path = filepath.Join(t.TempDir(), "missing", drainingFile)
	f.api.sweepDraining(now)
	persisted := func() bool {
		var d drainSet
		d.load(good)
		return d.has(f.account)
	}
	if f.api.drain.has(f.account) || !persisted() {
		t.Fatalf("fixture: want the entry pruned in memory only: memory=%v file=%v", f.api.drain.has(f.account), persisted())
	}
	f.api.drain.path = good
	f.api.sweepDraining(now)
	if persisted() {
		t.Fatal("the next sweep must write the pruned entry to the file")
	}
}

func TestSweepKeepsManualDrainWithoutReadyPeer(t *testing.T) {
	t.Setenv(autoDrainEnv, "")
	f := newPatchFixture(t)
	now := time.Now()
	if code, _ := f.patch(t, `{"draining":true}`); code != 200 {
		t.Fatalf("manual drain -> %d", code)
	}
	f.hot(t, f.account, now)
	f.setQuota(t, f.others[0].credentialID, 1, now.Add(time.Hour))
	f.api.sweepDraining(now)
	if entry, ok := f.api.drain.get(f.account); !ok || entry.Auto {
		t.Fatalf("manual drain must survive the sweep: %+v ok=%v", entry, ok)
	}
}
