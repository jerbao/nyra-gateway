package nyra

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

const (
	autoDrainEnv     = "GPTLOAD_PLUGIN_NYRA_AUTO_DRAIN"
	autoDrainPercent = 90.0
	// Quota left at the weekly reset is lost, and 10% of a week is many hours of use.
	autoDrainWeeklyPercent = 99.0
	weekSeconds            = 7 * 24 * 60 * 60

	autoDrainListTimeout = 10 * time.Second
)

// Codex can report a week as 10079 minutes, so the match allows 5% either way, as its own CLI does.
func drainPercent(w window) float64 {
	if w.seconds >= weekSeconds*95/100 && w.seconds <= weekSeconds*105/100 {
		return autoDrainWeeklyPercent
	}
	return autoDrainPercent
}

// quotaHot returns the first account-scope window at or above its threshold that has not reset yet.
func quotaHot(acc account, now time.Time) (window, bool) {
	for _, w := range acc.Windows {
		if w.Scope != "account" || w.UsedPercent == nil || *w.UsedPercent < drainPercent(w) {
			continue
		}
		// Without a reset time the drain could never end, so such a window does not count.
		reset, err := time.Parse(time.RFC3339, w.ResetsAt)
		if err == nil && reset.After(now) {
			return w, true
		}
	}
	return window{}, false
}

// quotaLeft reports whether every exhausted account-scope window has already reset: without traffic the
// observation, and so the limited state, outlives the reset.
func quotaLeft(acc account, now time.Time) bool {
	for _, w := range acc.Windows {
		if w.Scope != "account" || w.UsedPercent == nil || *w.UsedPercent < 100 {
			continue
		}
		reset, err := time.Parse(time.RFC3339, w.ResetsAt)
		if err != nil || reset.After(now) {
			return false
		}
	}
	return true
}

// hasOtherReady is stricter than hasOtherServing: the other account must also have quota left and no cooldown.
func hasOtherReady(accounts []account, target *account, now time.Time) bool {
	for _, other := range accounts {
		// State is from the start of the sweep; Draining also covers a drain made in this sweep.
		if other.ID != target.ID && other.groupID == target.groupID && !other.Draining &&
			(other.State == "ready" || other.State == "limited") && other.selectable && quotaLeft(other, now) {
			return true
		}
	}
	return false
}

// autoDrain drains accounts whose quota crossed the threshold and undrains its own entries once the quota reset
// or no other account of the group has quota left, so bound chats keep their cache on the account while new chats go to the others.
func (a *api) autoDrain(ctx context.Context, now time.Time) {
	enabled := strings.TrimSpace(os.Getenv(autoDrainEnv)) != "off"
	a.patchMu.Lock()
	defer a.patchMu.Unlock()
	// A stuck listing would keep patchMu and block every account PATCH.
	ctx, cancel := context.WithTimeout(ctx, autoDrainListTimeout)
	defer cancel()
	accounts, err := a.list(ctx)
	if err != nil {
		logrus.Warnf("nyra plugin: auto drain list: %v", err)
		return
	}
	listed := make(map[uint]bool, len(accounts))
	for _, acc := range accounts {
		listed[acc.credentialID] = true
	}
	if err := a.drain.pruneAuto(listed); err != nil {
		logrus.Warnf("nyra plugin: prune auto drains: %v", err)
	}
	for i := range accounts {
		acc := &accounts[i]
		hotWindow, hot := quotaHot(*acc, now)
		entry, drained := a.drain.get(acc.credentialID)
		switch {
		case drained && entry.Auto && (!hot || !enabled || !hasOtherReady(accounts, acc, now)):
			if err := a.drain.clear(acc.credentialID); err != nil {
				logrus.Warnf("nyra plugin: auto undrain %s: %v", acc.Label, err)
			}
			acc.Draining = false
			logrus.Infof("nyra plugin: auto drain of %s ended, it takes new chats again", acc.Label)
		case enabled && !drained && hot && acc.Enabled && acc.State != "reauth_required" && hasOtherReady(accounts, acc, now):
			set, err := a.drain.setAuto(acc.credentialID, acc.groupID, now)
			if err != nil {
				logrus.Warnf("nyra plugin: auto drain %s: %v", acc.Label, err)
			}
			if set {
				acc.Draining = true
				logrus.Infof("nyra plugin: %s crossed %.0f%% of its %q quota window, draining until the reset", acc.Label, drainPercent(hotWindow), hotWindow.Label)
			}
		}
	}
}
