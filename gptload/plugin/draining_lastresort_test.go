package nyra

import (
	"testing"
	"time"

	"gpt-load/internal/extension"
)

var _ extension.LastResorter = (*plugin)(nil)

func TestLastResortIsOnlyForAutoDrain(t *testing.T) {
	p := &plugin{}
	now := time.Now()
	if p.LastResort(1) {
		t.Fatal("a credential that does not drain is no last resort")
	}
	if err := p.drain.set(2, 7, now); err != nil {
		t.Fatal(err)
	}
	if p.LastResort(2) {
		t.Fatal("a manual drain must never be a last resort")
	}
	if ok, err := p.drain.setAuto(1, 7, now); err != nil || !ok {
		t.Fatalf("setAuto = %v, %v", ok, err)
	}
	if !p.LastResort(1) {
		t.Fatal("an auto drain must be a last resort")
	}
	if err := p.drain.set(1, 7, now); err != nil {
		t.Fatal(err)
	}
	if p.LastResort(1) || !p.Draining(1) {
		t.Fatal("an auto drain turned manual must keep draining and stop being a last resort")
	}
}
