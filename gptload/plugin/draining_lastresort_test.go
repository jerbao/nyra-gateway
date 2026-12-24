package nyra

import (
	"testing"
	"time"

	"gpt-load/internal/extension"
)

var _ extension.Drainer = (*plugin)(nil)

func TestLastResortIsOnlyForAutoDrain(t *testing.T) {
	p := &plugin{}
	now := time.Now()
	check := func(id uint, wantDraining, wantLastResort bool, why string) {
		t.Helper()
		if draining, lastResort := p.Draining(id); draining != wantDraining || lastResort != wantLastResort {
			t.Fatalf("Draining(%d) = %v, %v: %s", id, draining, lastResort, why)
		}
	}
	check(1, false, false, "a credential that does not drain is no last resort")
	if err := p.drain.set(2, 7, now); err != nil {
		t.Fatal(err)
	}
	check(2, true, false, "a manual drain must never be a last resort")
	if ok, err := p.drain.setAuto(1, 7, now); err != nil || !ok {
		t.Fatalf("setAuto = %v, %v", ok, err)
	}
	check(1, true, true, "an auto drain must be a last resort")
	if err := p.drain.set(1, 7, now); err != nil {
		t.Fatal(err)
	}
	check(1, true, false, "an auto drain turned manual must keep draining and stop being a last resort")
}
