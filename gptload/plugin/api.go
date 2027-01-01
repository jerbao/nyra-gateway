package nyra

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"

	"gpt-load/internal/connection"
	"gpt-load/internal/control"
	"gpt-load/internal/extension"
	app_errors "gpt-load/internal/platform/errors"
	"gpt-load/internal/state"
)

const (
	refreshDeadline = 12 * time.Second
	// answerDeadline stays under the 15 s that the quota plugin waits.
	answerDeadline = 14 * time.Second
	pageSize       = 100
)

var families = []string{"claude", "codex", "gemini"}

var channelFamily = map[string]string{"claude": "claude", "codex": "codex", "antigravity": "gemini"}

var familyTitle = map[string]string{"claude": "Claude", "codex": "Codex", "gemini": "Gemini"}

type window struct {
	Label       string   `json:"label"`
	UsedPercent *float64 `json:"used_percent,omitempty"`
	ResetsAt    string   `json:"resets_at,omitempty"`
	Scope       string   `json:"scope"`

	seconds int64
}

type account struct {
	ID       string `json:"id"`
	Family   string `json:"family,omitempty"`
	Label    string `json:"label"`
	Name     string `json:"name"`
	Email    string `json:"email"`
	Enabled  bool   `json:"enabled"`
	Draining bool   `json:"draining,omitempty"`
	// AutoDraining marks a quota drain, which never disables the account, unlike a manual one left to finish.
	AutoDraining bool     `json:"auto_draining,omitempty"`
	State        string   `json:"state"`
	Reason       string   `json:"reason"`
	ResetsAt     string   `json:"resets_at,omitempty"`
	Windows      []window `json:"windows"`

	groupID      uint
	credentialID uint
	subscription bool
	selectable   bool
}

// hasOtherServing reports whether target's group keeps an enabled account for new chats; an auto drain still takes them as a last resort.
func hasOtherServing(accounts []account, target *account) bool {
	for _, other := range accounts {
		if other.ID != target.ID && other.groupID == target.groupID && other.Enabled && (!other.Draining || other.AutoDraining) && other.State != "reauth_required" {
			return true
		}
	}
	return false
}

type api struct {
	deps extension.Deps
	// patchMu serialises account PATCHes so two drains cannot both pass the last-serving check.
	patchMu sync.Mutex
	logins  logins
	drain   *drainSet
}

func accountID(family string, groupID, credentialID uint) string {
	sum := sha256.Sum256([]byte(family + ":" + strconv.FormatUint(uint64(groupID), 10) + ":" + strconv.FormatUint(uint64(credentialID), 10)))
	return hex.EncodeToString(sum[:])[:20]
}

func formatMS(ms *int64) string {
	if ms == nil {
		return ""
	}
	return time.UnixMilli(*ms).UTC().Format(time.RFC3339)
}

func buildAccount(family string, groupID uint, item control.CredentialItemResponse, draining bool) account {
	id := accountID(family, groupID, item.CredentialID)
	result := account{
		ID:           id,
		Family:       family,
		Name:         item.Name,
		Email:        item.Account.Email,
		Enabled:      item.ConfiguredStatus != string(state.CredentialStatusDisabled),
		Windows:      []window{},
		groupID:      groupID,
		credentialID: item.CredentialID,
		subscription: item.ConnectionType == connection.Subscription,
		// EffectiveStatus ignores a cooldown of a single model, which can still block a new chat.
		selectable: item.EffectiveStatus == "available" && len(item.ModelCooldowns) == 0,
	}
	switch {
	case item.Name != "":
		result.Label = item.Name
	case item.Account.Email != "":
		result.Label = item.Account.Email
	default:
		result.Label = familyTitle[family] + " " + id[:6]
	}
	observation := item.Observation
	if observation != nil && observation.Snapshot != nil {
		var limitedReset string
		limited := false
		for _, source := range observation.Snapshot.QuotaWindows {
			entry := window{Label: source.Label, Scope: source.Scope, ResetsAt: formatMS(source.ResetAtMS)}
			if source.WindowSeconds != nil {
				entry.seconds = *source.WindowSeconds
			}
			if source.Utilization != nil {
				percent := *source.Utilization * 100
				entry.UsedPercent = &percent
				if source.Scope == "account" && *source.Utilization >= 1 {
					limited = true
					if limitedReset == "" || (entry.ResetsAt > limitedReset) {
						limitedReset = entry.ResetsAt
					}
				}
			}
			result.Windows = append(result.Windows, entry)
		}
		result.State = "ready"
		if limited {
			result.State = "limited"
			result.ResetsAt = limitedReset
		}
	} else {
		result.State = "unavailable"
		result.Reason = "no observation yet"
		if observation != nil && observation.LastErrorCode != "" {
			result.Reason = observation.LastErrorCode
		}
	}
	if draining {
		result.Draining = true
		result.State = "draining"
	}
	if !result.Enabled {
		result.State = "disabled"
		result.Draining = false
	} else if item.AuthState == string(state.CredentialAuthStateReauthorizationRequired) {
		result.State = "reauth_required"
		result.Reason = item.AuthErrorCode
	}
	return result
}

type credentialRow struct {
	family  string
	groupID uint
	item    control.CredentialItemResponse
}

func (a *api) list(ctx context.Context) ([]account, error) {
	rows, err := a.rows(ctx)
	if err != nil {
		return nil, err
	}
	return a.build(rows), nil
}

// build reads the drain state at call time, so rows listed earlier still get the current one.
func (a *api) build(rows []credentialRow) []account {
	var accounts []account
	for _, row := range rows {
		entry, draining := a.drain.get(row.item.CredentialID)
		acc := buildAccount(row.family, row.groupID, row.item, draining)
		acc.AutoDraining = acc.Draining && entry.Auto
		accounts = append(accounts, acc)
	}
	return accounts
}

func (a *api) rows(ctx context.Context) ([]credentialRow, error) {
	snapshot := a.deps.Manager.Current()
	if snapshot == nil {
		return nil, errors.New("no configuration snapshot")
	}
	groupIDs := make([]uint, 0, len(snapshot.Groups))
	for id, group := range snapshot.Groups {
		if group.ConnectionType == connection.Subscription {
			groupIDs = append(groupIDs, id)
		}
	}
	sort.Slice(groupIDs, func(i, j int) bool { return groupIDs[i] < groupIDs[j] })
	var rows []credentialRow
	for _, groupID := range groupIDs {
		family, ok := channelFamily[string(snapshot.Groups[groupID].ChannelID)]
		if !ok {
			continue
		}
		for page := 1; ; page++ {
			response, err := a.deps.Service.ListGroupCredentials(ctx, groupID, control.CredentialCollectionQuery{Page: page, PageSize: pageSize})
			if err != nil {
				return nil, err
			}
			for _, item := range response.Items {
				rows = append(rows, credentialRow{family: family, groupID: groupID, item: item})
			}
			if page >= response.Pagination.TotalPages {
				break
			}
		}
	}
	return rows, nil
}

func usageBody(accounts []account, fetchedAt time.Time) gin.H {
	providers := map[string][]account{}
	for _, family := range families {
		providers[family] = []account{}
	}
	for _, entry := range accounts {
		family := entry.Family
		entry.Family = ""
		providers[family] = append(providers[family], entry)
	}
	wrapped := gin.H{}
	for family, list := range providers {
		wrapped[family] = gin.H{"accounts": list}
	}
	return gin.H{"schema": 1, "fetched_at": fetchedAt.UTC().Format(time.RFC3339), "providers": wrapped}
}

func (a *api) respondUsage(c *gin.Context) {
	accounts, err := a.list(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, usageBody(accounts, time.Now()))
}

func (a *api) usage(c *gin.Context) { a.respondUsage(c) }

func (a *api) usageRefresh(c *gin.Context) {
	ctx := c.Request.Context()
	start := time.Now()
	rows, err := a.rows(ctx)
	if err != nil {
		writeError(c, err)
		return
	}
	listedAt := time.Now()
	var wg sync.WaitGroup
	// The refreshes outlive the answer: a token exchange cut midway leaves the account in outcome_unknown.
	refreshCtx, cancel := context.WithTimeout(context.Background(), 2*refreshDeadline)
	for _, entry := range a.build(rows) {
		if !entry.subscription {
			continue
		}
		wg.Add(1)
		go func(groupID, credentialID uint) {
			defer wg.Done()
			defer func() { _ = recover() }()
			_, _ = a.deps.Service.RefreshCredentialObservation(refreshCtx, groupID, credentialID)
		}(entry.groupID, entry.credentialID)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); cancel(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Until(start.Add(refreshDeadline))):
	case <-ctx.Done():
		return
	}
	type listing struct {
		rows []credentialRow
		err  error
	}
	// The upstream listing can wait on a write lock that ignores the context.
	listed := make(chan listing, 1)
	go func() {
		result := listing{err: errors.New("listing panicked")}
		defer func() {
			// The panic value stays out of the log, as in the upstream handler recovery.
			if recover() != nil {
				logrus.Error("nyra plugin: usage refresh listing panicked")
			}
			listed <- result
		}()
		result.rows, result.err = a.rows(ctx)
	}()
	select {
	case result := <-listed:
		if result.err != nil {
			writeError(c, result.err)
			return
		}
		rows, listedAt = result.rows, time.Now()
	case <-time.After(time.Until(start.Add(answerDeadline))):
	case <-ctx.Done():
		return
	}
	c.JSON(http.StatusOK, usageBody(a.build(rows), listedAt))
}

func (a *api) accounts(c *gin.Context) {
	accounts, err := a.list(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	if accounts == nil {
		accounts = []account{}
	}
	c.JSON(http.StatusOK, gin.H{"accounts": accounts})
}

type updateRequest struct {
	Name    *string `json:"name"`
	Enabled *bool   `json:"enabled"`
	// Draining keeps the credential enabled but off new chats until its affinity expires.
	Draining *bool `json:"draining"`
}

func (a *api) updateAccount(c *gin.Context) {
	var request updateRequest
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || (request.Name == nil && request.Enabled == nil && request.Draining == nil) || (request.Enabled != nil && request.Draining != nil) || decoder.More() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body must be {\"name\"?: string, \"enabled\"?: bool} or {\"name\"?: string, \"draining\"?: bool}"})
		return
	}
	a.patchMu.Lock()
	defer a.patchMu.Unlock()
	accounts, err := a.list(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	var target *account
	for index := range accounts {
		if accounts[index].ID == c.Param("id") {
			target = &accounts[index]
		}
	}
	if target == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown account"})
		return
	}
	update := control.CredentialUpdateRequest{}
	if request.Name != nil {
		update.Name.Set, update.Name.Value = true, *request.Name
	}
	if request.Enabled != nil {
		update.Status.Set, update.Status.Value = true, state.CredentialStatusActive
		if !*request.Enabled {
			update.Status.Value = state.CredentialStatusDisabled
		}
	}
	if request.Draining != nil && *request.Draining && !target.Enabled {
		c.JSON(http.StatusConflict, gin.H{"error": "account is disabled"})
		return
	}
	if request.Draining != nil && *request.Draining && !hasOtherServing(accounts, target) {
		c.JSON(http.StatusConflict, gin.H{"error": "last serving account in its group"})
		return
	}
	if update.Name.Set || update.Status.Set {
		if _, err := a.deps.Service.UpdateGroupCredential(c.Request.Context(), target.groupID, target.credentialID, update); err != nil {
			writeError(c, err)
			return
		}
	}
	var drainErr error
	if request.Draining != nil && *request.Draining {
		drainErr = a.drain.set(target.credentialID, target.groupID, time.Now())
	} else if request.Draining != nil || request.Enabled != nil {
		drainErr = a.drain.clear(target.credentialID)
	}
	if drainErr != nil {
		writeError(c, drainErr)
		return
	}
	refreshed, err := a.list(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	for _, entry := range refreshed {
		if entry.ID == target.ID {
			c.JSON(http.StatusOK, entry)
			return
		}
	}
	c.JSON(http.StatusNotFound, gin.H{"error": "unknown account"})
}

func writeError(c *gin.Context, err error) {
	var apiError *app_errors.APIError
	if errors.As(err, &apiError) {
		c.JSON(apiError.HTTPStatus, gin.H{"error": apiError.Message})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
}
