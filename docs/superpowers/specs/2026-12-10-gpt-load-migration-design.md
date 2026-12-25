# Move the subscription gateway from CLIProxyAPI to GPT-Load

Status: approved by the owner on 2026-12-10 (decisions D1–D7). Phases 1 and 2 ship together.

Repository: `jerbao/CLIProxyAPI-bundle`. It keeps its role (one tested image, rebuilt for every upstream release), with GPT-Load as the base instead of CLIProxyAPI.

## Goal

1. Hermes talks to one gateway, GPT-Load, that holds the subscription accounts (Claude, Codex, Antigravity) and, later, paid API keys.
2. Everything the Rust plugin gives Hermes today keeps working: `pricing` on `GET /v1/models` (the 5-minute and 1-hour cache keep-alive depend on it) and the quota read in schema 1 (`cli_proxy.py`, `inventory.py`).
3. Accounts can be switched on and off and renamed from Hermes (plugin and desktop app), not only from a web panel.
4. Our changes live in a plugin. A GPT-Load update touches, at most, one small patch.
5. The CLIProxyAPI server and the Rust plugin leave the path once the cutover is verified.

## Facts this design relies on (GPT-Load `v2.0.0-rc.69`, commit `55b7f69b`, read 2026-12-10)

- GPT-Load compiles CLIProxyAPI code inside itself (`third_party/cpaembedded/README.md`) and owns account storage, selection, retry, affinity and quota: "It intentionally excludes CPA Manager, selector, account pool".
- Subscription channels: `claude`, `codex`, `antigravity` (`internal/channel/modules/*.go`, `spec.ConnectionSubscription`). CPA auth files import as format `cpa` (`internal/subscription/providers/importfile/importfile.go:186-187`).
- Quota: passive from response headers (`internal/subscription/passive_quota.go`, `providers/{claude,codex}/observation.go`) and active per credential (`quota_windows`, `internal/control/credential_observations.go:84`; manual refresh `Service.RefreshCredentialObservation`, `:129`).
- Prices: models.dev catalog compiled to a table keyed by `{ChannelID, ModelID}` (`internal/pricing/types.go:29-32`, `Table.Lookup`), with `CacheRead`, `CacheWrite` and the 1-hour write at `CacheWrite × 8/5` (`internal/pricing/quote.go:13`). The gateway already holds the table (`Handler.priceTables`, `internal/gateway/handler.go:74-76`).
- `GET /v1/models` is built by GPT-Load from its own catalog, without prices: `openAIModel{id, object, created, owned_by}` (`internal/gateway/models.go:33-36`, written by `writeVisibleModelList`, `:188`).
- Account alias: column `credentials.name` ("display alias", migration `0026_credential_names.go`), editable with `CredentialUpdateRequest{name, status, ...}` (`internal/control/credentials.go:34-39`) through `Service.UpdateGroupCredential` (`internal/control/credential_mutations.go:137`). Status values: `active`, `disabled` (`internal/state/registry.go:17-18`).
- Credential mutations need the admin `AUTH_KEY`; an AccessKey only reads `/api/models`, `/api/usage`, `/api/logs` (`internal/control/auth.go:56-63`).
- No plugin system. The binary is built with `CGO_ENABLED=0` (`Dockerfile:23`), so it cannot load the Rust `.so`.
- HTTP routes come from modules assembled in one place: `newHTTPRegistry` (`internal/container/container.go:374`). Request completion reaches one sink, `telemetry.RequestLogSink` (`internal/container/container.go:107`).
- Go `internal/` rule: only code under the `gpt-load/` module tree can import `gpt-load/internal/...`.

## Decisions (owner, 2026-12-10)

- **D1 — plugin as a Go module compiled in** (option A). A focused patch opens extension points; the plugin is a package built into the binary.
- **D2 — CLIProxyAPI leaves the path.** The owner uses neither Kimi nor Meta, so nothing needs the CPA server.
- **D3 — authentication by AccessKey.** The plugin's routes accept only the AccessKey ids listed in its config (Hermes's key). No key of its own: ADR 001 is superseded.
- **D4 — human names from GPT-Load's alias.** Label = `name`, else the account email, else `<Family> <short id>`. `accountNames` in the Hermes config becomes optional.
- **D5 — Hermes switches between subscription and paid API.** Subscription and API keys live in separate GPT-Load groups with no failover between them; Hermes's fallback chain moves from one route to the other, so it knows when the cache is lost.
- **D6 — cutover in one window.** Scale CPA to 0, import its auth files into GPT-Load, switch Hermes and Open WebUI in one rollout (section 6).
- **D7 — phases 1 and 2 together.** Account toggle and rename in the desktop app and compaction before a quota-driven switch ship with the gateway.

## Design

### 1. The patch (`gptload/patches/0001-extension-points.patch`)

One new package, `internal/extension`, and three call sites. The plugin imports only `gpt-load/internal/extension`, so a GPT-Load update changes the patch, not the plugin, unless the extension contract itself changes.

```go
package extension

type Host interface {
    // Subscription credentials across all groups.
    Credentials(ctx context.Context) ([]Credential, error)
    UpdateCredential(ctx context.Context, groupID, credentialID uint, name *string, status *string) (Credential, error)
    RefreshObservation(ctx context.Context, groupID, credentialID uint) error
    // Per-token USD prices for the model a client name routes to, or false.
    Price(clientProtocol string, clientModel string) (Price, bool)
    // Resolves a bearer token to an AccessKey id; false when unknown or disabled.
    AccessKeyID(token string) (uint, bool)
}

type Credential struct {
    GroupID, CredentialID uint
    ChannelID   string // "claude", "codex", "antigravity", ...
    Name        string // owner alias, may be empty
    Email       string
    Status      string // "active" | "disabled"
    Windows     []QuotaWindow
    ObservedAt  time.Time
}

type QuotaWindow struct {
    Label       string
    Scope       string   // "account" | "model"
    Utilization *float64 // 0..1
    ResetAt     *time.Time
    State       string
}

type Price struct{ Prompt, Completion, CacheRead, CacheWrite, CacheWrite1h string } // USD per token, decimal strings

type Plugin interface {
    Name() string
    Start(host Host, config map[string]string) error
    // Body of /v1/models after GPT-Load built it; return it unchanged to pass.
    ModelList(clientProtocol string, body []byte) []byte
    Routes() []Route // mounted under /plugins/<Name()>/
}

func Register(p Plugin)
```

Call sites:

1. `internal/gateway/models.go` `writeVisibleModelList`: pass `body` through every registered plugin's `ModelList` before writing it; recompute `Content-Length`.
2. `internal/container/container.go` `newHTTPRegistry`: add one `httproute.Module` per plugin, prefix `/plugins/<name>`, authenticated as AccessKey (`httproute.AuthAccessKey`), so GPT-Load rejects a missing or invalid key before the plugin runs.
3. Startup: build the `Host` from `control.Service`, the price table, the config snapshot and the access-key matcher, and call `Start` for each plugin. Config comes from environment variables `GPTLOAD_PLUGIN_<NAME>_<KEY>`.

The plugin is enabled by one generated file at build time, `plugins_enabled.go` (`package main; import _ "gpt-load/plugins/nyra"`), so the patch itself names no plugin.

### 2. The plugin (`gptload/plugin/`, copied to `plugins/nyra/` at build time)

Name `nyra`, so routes live under `/plugins/nyra/`.

- **Prices on `/v1/models`.** For the OpenAI and Claude list formats, add `pricing` to each `data[]` item that lacks one: `{prompt, completion, input_cache_read, input_cache_write, input_cache_write_1h}`, USD per token as strings (the shape Hermes reads, `agent/usage_pricing.py:577-618`). Key order of the item is kept, `pricing` last. Gemini lists pass unchanged.
- **`GET /plugins/nyra/usage`.** The schema 1 body the readers parse today (`hermes_kubernetes/quota/proxy.py:93-141`): `{schema:1, fetched_at, providers:{claude,codex,gemini:{accounts:[...]}}}`. Families: `claude` → claude, `codex` → codex, `antigravity` → gemini; all three always present. Per account: `id = sha256(family + ":" + group_id + ":" + credential_id)[:20]`, `label` (D4), `state` (`limited` when an account-scope window is at 100 %, `unavailable` when the credential has no observation, `ready` otherwise), `reason`, `resets_at`, `windows[{label, used_percent, resets_at, scope}]`. Disabled credentials are listed with `state: "disabled"` so Hermes can show them; they keep `resets_at` from an exhausted account window, so the owner sees when a re-enabled account will answer again. No fabricated zero: a missing utilization stays absent. No `usage` counters (GPT-Load's `/api/usage` keeps them).
- **`GET /plugins/nyra/usage/refresh`.** Calls `RefreshObservation` for every subscription credential in parallel, waits at most 12 s, then answers the same body with the real `fetched_at` (Hermes's caller budget is 15 s).
- **`GET /plugins/nyra/accounts`** and **`PATCH /plugins/nyra/accounts/{id}`** with `{"name"?: string, "enabled"?: bool}`. Answers the updated account. Only these two routes change state.
- **Authorization.** Every route answers 403 unless the AccessKey id is in `GPTLOAD_PLUGIN_NYRA_ACCESS_KEY_IDS` (comma separated). Empty or missing list: the plugin registers no routes and logs one warning (fail closed, as D5 of the bridge design).

### 3. Image and release (this repository)

- `gptload/Dockerfile`: clone `tbphp/gpt-load` at `GPTLOAD_TAG`, apply `gptload/patches/*.patch`, copy `gptload/plugin` to `plugins/nyra`, write `plugins_enabled.go`, then run GPT-Load's own build stages. A `smoke` stage starts the binary with a temporary SQLite `DATA_DIR`, creates an AccessKey through the admin API, and checks `/v1/models` pricing, `/plugins/nyra/usage` (401 without key, 403 with a key outside the list, 200 with the listed key) and `/health`.
- `release.yml` gains a `gptload` job with the same shape as today's: resolve the latest GPT-Load tag, skip if `ghcr.io/jerbao/gpt-load-bundle:<tag>-p<plugin version>` exists, build through the cluster BuildKit, push to GHCR and Harbor. A patch that no longer applies fails the job; nothing is pushed.
- The `cliproxy_update` routine (hermes-pessoal) gets the same flow for the new image after the cutover; until then the CPA bundle keeps its daily release.

### 4. Kubernetes (`manifestos-kubernetes`)

- Namespace `gpt-load`, one replica, `Recreate`, image pinned by Harbor digest.
- PVC `gpt-load-data` at `/app/data` (SQLite). `AUTH_KEY` and `ENCRYPTION_KEY` from a SealedSecret; the encryption key is backed up with the database (losing it loses every credential, and it has no rotation).
- `GPTLOAD_PLUGIN_NYRA_ACCESS_KEY_IDS` in the Deployment env (an id, not a secret).
- NetworkPolicy: `nyra/hermes` and `open-webui` → 3001; egress to HTTPS. The admin UI goes behind the existing oauth2-proxy + Keycloak pattern (`cliproxy-panel-auth`).

### 5. Hermes side

- Provider routes `cli-proxy-*` point at `http://gpt-load.gpt-load.svc.cluster.local:3001/v1` with Hermes's AccessKey.
- `proxy_usage.url` = the GPT-Load origin, `proxy_usage.path` = `/plugins/nyra/usage`, `proxy_usage.refresh_path` = `/plugins/nyra/usage/refresh`; `CLIPROXY_USAGE_KEY` = Hermes's AccessKey. The readers already send the key as `Authorization: Bearer` (branches `feature/usage-bridge-reader` in hermes-kubernetes and `feature/usage-bridge-cutover` in hermes-pessoal).
- Readers use the payload `label` when `accountNames` has no match.
- The quota plugin's desktop panel gains enable/disable and rename, calling the two account routes through the plugin's own backend (the AccessKey never reaches the browser).
- Compact before a quota-driven switch (D5, D7). Core today: `settle_unrecovered_error` → `try_activate_fallback` (`agent/chat_completion_helpers.py:1970`) → `_arm_fallback_restart` → the restart re-runs preflight (`agent/turn_iteration_prep.py:525-546`), which compresses only above the threshold. A minimal patch in hermes-kubernetes adds one plugin hook, `on_fallback_activated(reason, from_provider, from_model, to_provider, to_model)`; a truthy `{"compact": true}` arms one forced compaction pass in that preflight (same `_compress_context` call as `_engine_preflight_maintenance`, `agent/turn_context_compaction.py:486-526`, `trigger="fallback_switch"`). The quota plugin answers `compact` only when the reason is `rate_limit` or `billing` and the source route is a subscription route whose account has a window at 100 % (or whose error says the quota is exhausted). Transient errors never compact. `docs/proxy-quotas.md:59` ("Telemetry never changes model routing") is rewritten in the same change.

### 6. Cutover without losing accounts

OAuth refresh tokens rotate: if CPA and GPT-Load both refresh the same account, the second refresh fails and the account is lost until a new login. Each account therefore lives in exactly one gateway at a time.

1. Deploy GPT-Load with no accounts; verify the smoke in the cluster.
2. Scale CPA to 0 (its PVC stays, `Retain`).
3. Import the CPA auth files into GPT-Load (`/api/credential-stages/import-batch`, format `cpa`), set the aliases (Pessoal, Interjato, Pharma Ervas).
4. Switch Hermes and Open WebUI to GPT-Load in one rollout; verify a real call per family and the usage read.
5. Rollback: scale GPT-Load to 0, scale CPA back to 1, revert the Hermes change. Any account GPT-Load refreshed in the meantime needs a new login in CPA; this is the one cost of rolling back.

## Error handling

- Patch does not apply on a new GPT-Load tag: release job fails, nothing is pushed, card + WhatsApp as today.
- Price missing for a model: no `pricing` key for that item (never a zero).
- Observation missing or failed: account `unavailable` with a reason; never a zero window.
- Refresh not done 12 s after the request started: the accounts are listed again, as in `GET /usage`. If that listing is not done at 14 s, the answer uses the accounts listed at the start, with the current drain state. `fetched_at` is the time of the listing used.
- Plugin panic: recovered in the route and `ModelList` wrappers; the list passes unchanged.

## Testing

- Go unit tests in the plugin: price conversion and key order, schema 1 mapping per family, state rules, label rules, authorization list, fail closed.
- Patch tests inside GPT-Load's tree: `ModelList` is called and `Content-Length` follows the new body; plugin module requires an AccessKey.
- Smoke stage in the image build (section 3).
- Homologation in `testes-efemeros` with a real account before the cutover, then the cutover steps of section 6.

## Not doing

- Persisted usage history in the plugin (`/api/usage` has it).
- A dynamic plugin loader (`.so`/cgo).
- Kimi, Meta and the CPA panel.

## Supersedes

- `docs/adr/001-usage-bridge-authentication.md` (D3).
- `docs/superpowers/specs/2026-12-10-usage-bridge-design.md` sections 3 and 7, once the cutover is done.
