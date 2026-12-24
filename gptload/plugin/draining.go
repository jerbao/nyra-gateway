package nyra

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"gpt-load/internal/control"
	"gpt-load/internal/state"
)

const (
	drainingFile    = "nyra-draining.json"
	sweepInterval   = time.Minute
	defaultAffinity = time.Hour
)

type drainEntry struct {
	GroupID uint      `json:"group_id"`
	LastHit time.Time `json:"last_hit"`
	// Auto marks a drain set by the quota sweep: it ends when the quota resets, never by disabling the credential.
	Auto bool `json:"auto,omitzero"`
}

// drainSet is the credentials that take no new chats; the zero value is usable and memory-only.
type drainSet struct {
	mu      sync.Mutex
	path    string
	entries map[uint]drainEntry
	dirty   bool
}

func (d *drainSet) load(path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.path = path
	d.entries = map[uint]drainEntry{}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			logrus.Warnf("nyra plugin: read %s: %v", path, err)
		}
		return
	}
	if err := json.Unmarshal(raw, &d.entries); err != nil {
		logrus.Warnf("nyra plugin: parse %s: %v", path, err)
		d.entries = map[uint]drainEntry{}
	}
}

func (d *drainSet) has(id uint) bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.entries[id]
	return ok
}

func (d *drainSet) hit(id uint, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if entry, ok := d.entries[id]; ok {
		entry.LastHit = now
		d.entries[id] = entry
		d.dirty = true
	}
}

func (d *drainSet) set(id, groupID uint, now time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.entries == nil {
		d.entries = map[uint]drainEntry{}
	}
	d.entries[id] = drainEntry{GroupID: groupID, LastHit: now}
	return d.saveLocked()
}

func (d *drainSet) get(id uint) (drainEntry, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.entries[id]
	return entry, ok
}

// setAuto drains id for the quota sweep unless it already drains; a manual drain is never turned into an auto one.
func (d *drainSet) setAuto(id, groupID uint, now time.Time) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.entries == nil {
		d.entries = map[uint]drainEntry{}
	}
	if _, ok := d.entries[id]; ok {
		return false, nil
	}
	d.entries[id] = drainEntry{GroupID: groupID, LastHit: now, Auto: true}
	return true, d.saveLocked()
}

func (d *drainSet) clear(id uint) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.entries[id]; !ok {
		return nil
	}
	delete(d.entries, id)
	return d.saveLocked()
}

// pruneAuto forgets the auto entries of credentials that no longer exist.
func (d *drainSet) pruneAuto(listed map[uint]bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	pruned := false
	for id, entry := range d.entries {
		if entry.Auto && !listed[id] {
			delete(d.entries, id)
			pruned = true
		}
	}
	if !pruned {
		return nil
	}
	return d.saveLocked()
}

// sweep disables every manual entry idle for longer than ttl and forgets it; a failed disable is retried next sweep.
func (d *drainSet) sweep(now time.Time, ttl time.Duration, disable func(groupID, credentialID uint) error) {
	d.mu.Lock()
	expired := map[uint]drainEntry{}
	for id, entry := range d.entries {
		if !entry.Auto && now.Sub(entry.LastHit) > ttl {
			expired[id] = entry
		}
	}
	d.mu.Unlock()
	// A hit, re-drain or cancel that lands while unlocked changes the entry; skip it then.
	unchanged := func(id uint, entry drainEntry) bool {
		cur, ok := d.entries[id]
		return ok && cur == entry
	}
	for id, entry := range expired {
		d.mu.Lock()
		still := unchanged(id, entry)
		d.mu.Unlock()
		if !still {
			continue
		}
		if err := disable(entry.GroupID, id); err != nil {
			logrus.Warnf("nyra plugin: disable drained credential %d: %v", id, err)
			continue
		}
		d.mu.Lock()
		if unchanged(id, entry) {
			delete(d.entries, id)
			d.dirty = true
		}
		d.mu.Unlock()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.dirty {
		if err := d.saveLocked(); err != nil {
			logrus.Warnf("nyra plugin: save %s: %v", d.path, err)
		}
	}
}

// saveLocked leaves dirty set when it fails, so the next sweep writes again.
func (d *drainSet) saveLocked() error {
	d.dirty = d.path != ""
	if d.path == "" {
		return nil
	}
	raw, err := json.Marshal(d.entries)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(d.path), drainingFile+".*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(raw)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), d.path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	d.dirty = false
	return nil
}

func dataPath() string {
	dir := os.Getenv("DATA_DIR")
	if dir == "" {
		dir = "./data"
	}
	return filepath.Join(dir, drainingFile)
}

func (a *api) disableCredential(ctx context.Context, groupID, credentialID uint) error {
	update := control.CredentialUpdateRequest{}
	update.Status.Set, update.Status.Value = true, state.CredentialStatusDisabled
	_, err := a.deps.Service.UpdateGroupCredential(ctx, groupID, credentialID, update)
	return err
}

func (a *api) sweepDraining(now time.Time) {
	ttl := defaultAffinity
	if snapshot := a.deps.Manager.Current(); snapshot != nil && snapshot.Settings.AffinityTTL > 0 {
		ttl = snapshot.Settings.AffinityTTL
	}
	a.autoDrain(context.Background(), now)
	a.drain.sweep(now, ttl, func(groupID, credentialID uint) error {
		return a.disableCredential(context.Background(), groupID, credentialID)
	})
}

func (a *api) runSweeper() {
	for range time.Tick(sweepInterval) {
		func() {
			defer func() {
				if r := recover(); r != nil {
					logrus.Errorf("nyra plugin: draining sweep panicked: %v", r)
				}
			}()
			a.sweepDraining(time.Now())
		}()
	}
}

func (p *plugin) Draining(credentialID uint) bool { return p.drain.has(credentialID) }

// LastResort lets an auto drain, which only saves quota, still serve when nothing else can.
func (p *plugin) LastResort(credentialID uint) bool {
	entry, ok := p.drain.get(credentialID)
	return ok && entry.Auto
}

func (p *plugin) NoteAffinityHit(credentialID uint) { p.drain.hit(credentialID, time.Now()) }
