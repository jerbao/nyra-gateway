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

	autoDrainListTimeout = 10 * time.Second
)

// quotaHot reports whether an account-scope window is at or above the threshold and has not reset yet.
func quotaHot(acc account, now time.Time) bool {
	for _, w := range acc.Windows {
		if w.Scope != "account" || w.UsedPercent == nil || *w.UsedPercent < autoDrainPercent {
			continue
		}
		// Without a reset time the drain could never end, so such a window does not count.
		reset, err := time.Parse(time.RFC3339, w.ResetsAt)
		if err == nil && reset.After(now) {
			return true
		}
	}
	return false
}

// autoDrain drains accounts whose quota crossed the threshold and undrains its own entries once the quota reset,
// so bound chats keep their cache on the account while new chats go to the others.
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
	for i := range accounts {
		acc := &accounts[i]
		hot := quotaHot(*acc, now)
		entry, drained := a.drain.get(acc.credentialID)
		switch {
		case drained && entry.Auto && (!hot || !enabled):
			if err := a.drain.clear(acc.credentialID); err != nil {
				logrus.Warnf("nyra plugin: auto undrain %s: %v", acc.Label, err)
				continue
			}
			acc.Draining = false
			logrus.Infof("nyra plugin: quota reset, %s takes new chats again", acc.Label)
		case enabled && !drained && hot && acc.Enabled && acc.State != "reauth_required" && hasOtherServing(accounts, acc):
			set, err := a.drain.setAuto(acc.credentialID, acc.groupID, now)
			if err != nil {
				logrus.Warnf("nyra plugin: auto drain %s: %v", acc.Label, err)
				continue
			}
			if set {
				acc.Draining = true
				logrus.Infof("nyra plugin: %s crossed %.0f%% of its quota, draining until the reset", acc.Label, autoDrainPercent)
			}
		}
	}
}
