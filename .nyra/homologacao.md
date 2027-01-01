# Homologation

gate: gptload/plugin/** gptload/patches/** gptload/Dockerfile

Covers the GPT-Load gateway with the nyra plugin (`gptload/`). Other parts of the repo have no script yet.

## Bring up

- Base and target: `git archive <sha>` into separate folders and `docker build -f gptload/Dockerfile`, one image per side.
  On the shared PC, lower the parallelism of `go build` (`GOMAXPROCS=4 nice -n 15`, `-p 2`).
- Each side gets its own container, port on 127.0.0.1 and data folder (`/app/data`), with a test `AUTH_KEY`.
- `GPTLOAD_PLUGIN_NYRA_ACCESS_KEY_IDS` needs the real AccessKey id: create the key, read the id and restart.
- Fake Claude upstream over HTTPS: the group's `params.base_url` points to it and `SSL_CERT_FILE` to the test certificate.
  It answers `/v1/messages`, usage and profile, and sets the usage through the `Anthropic-Ratelimit-Unified-5h-*` and `-7d-*` headers.
- Fake accounts: `POST /api/credential-stages/import`, then `POST /api/groups` with `staged_credential_ids`.
  One group per scenario, each with its own model alias, fits in a single instance.

## Scenarios

- Automatic drain: account at 95% next to a peer that is free, at 100%, in cooldown (account and model), without observation and disabled.
- Thresholds per window: 5h at 90% drains; 7d at 95% does not and at 99% does (`Anthropic-Ratelimit-Unified-7d-*`).
- The peer stops serving with the first account already drained: measure the answers to new chats until the next sweep.
  One new chat every 2 s for 80 s, with an account 429, a model 429 and a disabled account: statuses must match the base.
- The peer serves again: new chats return to it and the chats of the drained account stay where they are.
  The cooldown of a 429 can outlast its `Retry-After`: wait for `model_cooldowns` to empty before checking.
- The peer fails mid-request (429, 500, 529, closed connection), and nobody can serve (status and `Retry-After`).
- Groups with the same model and different priorities, with and without drain. The higher number is preferred.
- WebSocket on `/v1/responses`: `codex` group with `base_url` on the fake upstream and `responses_websocket_enabled` on.
- Peer at 100% with an expired reset and no traffic: it stays `limited`, but the sweep drains the account at 95% and keeps the drain.
  With a future reset it does not drain, and an existing automatic drain ends. Do not call `/usage/refresh` after the reset: it renews the observation.
- `PATCH {"draining": true}`: 200 next to an account in automatic drain (the next sweep releases that drain).
  409 next to an account in manual drain, disabled or in `reauth_required` (`auth_state` in SQLite, with the process stopped).
- Usage drops, window resets, account deleted, group disabled and enabled again, failure to write `nyra-draining.json`.
- Manual drain until the idle disable (short `affinity_ttl` in `PUT /api/settings`).
- Restart with an active drain, `GPTLOAD_PLUGIN_NYRA_AUTO_DRAIN=off`, and return to the previous version with the same file.
- Slow database write: `BEGIN IMMEDIATE` in SQLite during the sweep, with PATCH and chats in parallel.

## Measure (base vs target)

- `/v1/models` with pricing, routes and codes of `/plugins/nyra`, AccessKey outside the list, cache TTL, affinity.
- p50/p95 of a chat, `/v1/models` and `/usage` with 4 clients for at least two sweeps.
