package nyra

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpt-load/internal/channel"
	"gpt-load/internal/extension"
	"gpt-load/internal/state"
)

func TestDrainSweepBoundaryIsStrictlyOlderThanTTL(t *testing.T) {
	var d drainSet
	d.load(filepath.Join(t.TempDir(), drainingFile))
	t0 := time.Unix(1000, 0)
	_ = d.set(1, 10, t0)
	var disabled []uint
	disable := func(_, id uint) error { disabled = append(disabled, id); return nil }
	d.sweep(t0.Add(time.Hour), time.Hour, disable)
	if len(disabled) != 0 || !d.has(1) {
		t.Fatalf("exactly ttl old must stay: disabled=%v", disabled)
	}
	d.sweep(t0.Add(time.Hour+time.Nanosecond), time.Hour, disable)
	if len(disabled) != 1 || d.has(1) {
		t.Fatalf("older than ttl must be disabled and forgotten: disabled=%v", disabled)
	}
}

func TestDrainSweepPassesGroupAndCredentialToDisable(t *testing.T) {
	var d drainSet
	_ = d.set(5, 42, time.Unix(0, 0))
	var gotGroup, gotID uint
	d.sweep(time.Unix(0, 0).Add(2*time.Hour), time.Hour, func(g, id uint) error { gotGroup, gotID = g, id; return nil })
	if gotGroup != 42 || gotID != 5 {
		t.Fatalf("disable(%d,%d), want (42,5)", gotGroup, gotID)
	}
}

func TestDrainSurvivesRestartAndHitIsPersistedBySweep(t *testing.T) {
	path := filepath.Join(t.TempDir(), drainingFile)
	var first drainSet
	first.load(path)
	t0 := time.Unix(1000, 0)
	_ = first.set(1, 10, t0)
	hitAt := t0.Add(10 * time.Minute)
	first.hit(1, hitAt)
	first.hit(99, hitAt)
	first.sweep(t0.Add(20*time.Minute), time.Hour, func(_, _ uint) error { t.Fatal("must not disable"); return nil })
	var second drainSet
	second.load(path)
	if len(second.entries) != 1 || !second.entries[1].LastHit.Equal(hitAt) || second.entries[1].GroupID != 10 {
		t.Fatalf("after restart: %v", second.entries)
	}
	raw, _ := os.ReadFile(path)
	if !json.Valid(raw) {
		t.Fatalf("file is not valid json: %q", raw)
	}
}

func TestDrainLoadCorruptOrMissingFileStartsEmpty(t *testing.T) {
	dir := t.TempDir()
	var d drainSet
	d.load(filepath.Join(dir, "missing.json"))
	if d.entries == nil || len(d.entries) != 0 {
		t.Fatalf("missing: %v", d.entries)
	}
	bad := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(bad, []byte("{not json"), 0o600)
	d.load(bad)
	if d.entries == nil || len(d.entries) != 0 {
		t.Fatalf("corrupt: %v", d.entries)
	}
	if err := d.set(1, 1, time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
}

func TestDrainSetFailureLeavesOldFileIntact(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, drainingFile)
	var d drainSet
	d.load(path)
	_ = d.set(1, 10, time.Unix(1, 0))
	before, _ := os.ReadFile(path)
	_ = os.Chmod(dir, 0o500)
	defer func() { _ = os.Chmod(dir, 0o700) }()
	if err := d.set(2, 10, time.Unix(2, 0)); err == nil {
		t.Fatal("expected save error")
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatalf("file changed on failed save: %s -> %s", before, after)
	}
}

func TestDrainClearUnknownAndPluginMethods(t *testing.T) {
	var d drainSet
	if err := d.clear(1); err != nil {
		t.Fatal(err)
	}
	var nilSet *drainSet
	if nilSet.has(1) {
		t.Fatal("nil set must not drain")
	}
	p := &plugin{}
	p.NoteAffinityHit(1)
	if draining, _ := p.Draining(1); draining || len(p.drain.entries) != 0 {
		t.Fatal("hit on a non-draining credential must not create an entry")
	}
	_ = p.drain.set(1, 1, time.Unix(1, 0))
	if draining, _ := p.Draining(1); !draining {
		t.Fatal("Draining() does not reflect the set")
	}
}

func TestDataPathUsesDataDir(t *testing.T) {
	t.Setenv("DATA_DIR", "/x/y")
	if got := dataPath(); got != "/x/y/"+drainingFile {
		t.Fatalf("dataPath = %s", got)
	}
	t.Setenv("DATA_DIR", "")
	if got := dataPath(); got != "data/"+drainingFile {
		t.Fatalf("default dataPath = %s", got)
	}
}

func TestSweepDrainingKeepsYoungEntryWithDefaultAffinityTTL(t *testing.T) {
	a := &api{deps: extension.Deps{Manager: state.NewManager()}, drain: &drainSet{}}
	t0 := time.Unix(1000, 0)
	_ = a.drain.set(1, 10, t0)
	a.sweepDraining(t0.Add(59 * time.Minute))
	if !a.drain.has(1) {
		t.Fatal("entry younger than the 1h default must stay")
	}
}

func TestSweepDrainingUsesSnapshotAffinityTTL(t *testing.T) {
	manager := state.NewManager()
	if _, err := manager.Publish(state.CompileInput{ChannelRegistry: channel.NewRegistry(), SystemSettings: map[string]any{state.SettingAffinityTTL: json.Number("600")}}); err != nil {
		t.Fatal(err)
	}
	a := &api{deps: extension.Deps{Manager: manager}, drain: &drainSet{}}
	t0 := time.Unix(1000, 0)
	_ = a.drain.set(1, 10, t0)
	a.sweepDraining(t0.Add(9 * time.Minute))
	if !a.drain.has(1) {
		t.Fatal("entry younger than the snapshot ttl must stay")
	}
	// Service is nil: reaching disableCredential (panic) is the proof that the 10min snapshot ttl, not the 1h default, expired the entry.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("entry older than the snapshot ttl was not disabled")
			}
		}()
		a.sweepDraining(t0.Add(11 * time.Minute))
	}()
}

func TestUpdateAccountRejectsEnabledTogetherWithDraining(t *testing.T) {
	a := emptyAPI(t)
	a.drain = &drainSet{}
	if rec := serve(a.updateAccount, http.MethodPatch, `{"enabled":true,"draining":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
	if rec := serve(a.updateAccount, http.MethodPatch, `{"draining":true}`); rec.Code != http.StatusNotFound {
		t.Fatalf("draining on unknown id: status %d body %s", rec.Code, rec.Body)
	}
}

func TestDrainSweepKeepsEntryTouchedInsideDisable(t *testing.T) {
	t0 := time.Unix(1000, 0)
	later := t0.Add(3 * time.Hour)
	for _, c := range []struct {
		name   string
		mutate func(d *drainSet)
		want   *drainEntry
	}{
		{"hit", func(d *drainSet) { d.hit(1, later) }, &drainEntry{GroupID: 10, LastHit: later}},
		{"set", func(d *drainSet) { _ = d.set(1, 11, later) }, &drainEntry{GroupID: 11, LastHit: later}},
		{"clear", func(d *drainSet) { _ = d.clear(1) }, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			var d drainSet
			d.load(filepath.Join(t.TempDir(), drainingFile))
			_ = d.set(1, 10, t0)
			d.sweep(t0.Add(2*time.Hour), time.Hour, func(_, _ uint) error { c.mutate(&d); return nil })
			got, ok := d.entries[1]
			if c.want == nil && ok || c.want != nil && (!ok || got != *c.want) {
				t.Fatalf("entry = %+v present=%v, want %+v", got, ok, c.want)
			}
		})
	}
}

func TestDrainSweepSkipsDisableForEntryChangedBeforeIt(t *testing.T) {
	t0 := time.Unix(1000, 0)
	later := t0.Add(3 * time.Hour)
	for _, c := range []struct {
		name   string
		mutate func(d *drainSet, id uint)
		kept   bool
	}{
		{"hit", func(d *drainSet, id uint) { d.hit(id, later) }, true},
		{"set", func(d *drainSet, id uint) { _ = d.set(id, 11, later) }, true},
		{"clear", func(d *drainSet, id uint) { _ = d.clear(id) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var d drainSet
			d.load(filepath.Join(t.TempDir(), drainingFile))
			_ = d.set(1, 10, t0)
			_ = d.set(2, 10, t0)
			var disabled []uint
			// Map order is random: whichever entry goes first changes the other, which must then not be disabled.
			d.sweep(t0.Add(2*time.Hour), time.Hour, func(_, id uint) error {
				disabled = append(disabled, id)
				c.mutate(&d, uint(3)-id)
				return nil
			})
			if len(disabled) != 1 {
				t.Fatalf("disable called for %v, want exactly one entry", disabled)
			}
			if d.has(uint(3)-disabled[0]) != c.kept {
				t.Fatalf("changed entry present = %v, want %v", !c.kept, c.kept)
			}
		})
	}
}
