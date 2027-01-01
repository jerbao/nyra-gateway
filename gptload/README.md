# GPT-Load bundle

GPT-Load plus the `nyra` plugin, built as one image per upstream release.

- `patches/0001-extension-points.patch`: adds `internal/extension` (route modules, a `/v1/models` post-processor and a per-group request-body rewriter), last-resort credentials in the scheduler and a blank import of the plugin. Applied with `git apply`; a failure stops the build.
- `plugin/`: Go package `gpt-load/plugins/nyra`, copied into the GPT-Load tree at build time. `plugin/VERSION` is the plugin version used in the image tag.
- `Dockerfile`: clones the upstream tag, applies the patch, builds with `CGO_ENABLED=0`, and runs `smoke.sh` in the `smoke` target.
- Image tag: `<upstream tag>-p<plugin version>`, for example `v2.0.0-rc.72-p0.4.1`.

## HTTP surface

All routes sit under `/plugins/nyra/`, need a GPT-Load AccessKey (`Authorization: Bearer`), and answer 403 unless the key id is in `GPTLOAD_PLUGIN_NYRA_ACCESS_KEY_IDS` (comma list). With an empty list no route is registered (404).

| Route | Result |
| --- | --- |
| `GET /usage`, `GET /usage/refresh` | schema 1 quota body, families `claude`, `codex`, `gemini` |
| `GET /accounts` | account list |
| `PATCH /accounts/{id}` | `{"name"?, "enabled"?, "draining"?}`, returns the account |
| `POST /accounts/login` | `{"family":"claude, codex or gemini","group_id"?}`, starts OAuth, returns `stage_id` and `authorization_url` |
| `POST /accounts/login/{stage}/callback` | `{"callback_url"}`, the URL the browser landed on; `status` becomes `connected` |
| `POST /accounts/login/{stage}/poll` | device flow poll |
| `DELETE /accounts/login/{stage}` | cancel |

`GET /v1/models` (OpenAI and Claude format) gains a `pricing` object per priced model, in USD per token.

## Cache TTL on subscriptions

On Claude subscription groups (`channel_id: claude`, `connection_type: subscription`) the plugin sets `cache_control.ttl` to `1h` on every ephemeral marker of an Anthropic request, after the group's parameter overrides. A request with more than 32 markers to rewrite passes through unchanged, because each rewrite copies the whole body. A 5m write and a 1h write cost the same subscription quota, so the longer TTL only adds reuse. API-key groups keep the TTL the client asked for, because there a 1h write is billed at 2× the input price instead of 1.25×. `GPTLOAD_PLUGIN_NYRA_SUBSCRIPTION_CACHE_TTL=off` turns this off.

## Draining accounts

`PATCH /accounts/{id}` with `{"draining": true}` puts a credential in the `draining` state: it stays enabled and keeps serving requests whose affinity already resolved to it, but it takes no new chats. `{"enabled": true}` clears the draining state, `{"enabled": false}` clears it and disables the credential at once. A draining credential is disabled automatically once it has been idle for longer than the affinity TTL.

The quota sweep (every minute) drains a credential on its own when an `account` window of its observation reaches its threshold (99% for a 7-day window, give or take 5% of its length, and 90% for any other) and its reset time is known and still ahead, so the chats already bound to it keep their prompt cache for the rest of the quota while new chats go to the other credentials. It drains a credential only while another one of the group is enabled, not draining, has quota left and has no cooldown, not even for a single model. A credential still reported as `limited` has quota left once the reset time of its exhausted windows has passed. An automatic drain ends when no window is at its threshold any more (the quota reset), when no other credential of the group meets that condition or when the credential is deleted, and it never disables the credential. Until that sweep, an automatically drained credential still takes a new chat when no other one can serve it; a manually drained one never does. Every response that carries an account marks an automatic drain with `"auto_draining": true` next to `"draining": true`; a manual drain has no such field. Plugin versions before 0.5.0 read an automatic drain as a manual one and disable the credential once idle: before going back to one, set `GPTLOAD_PLUGIN_NYRA_AUTO_DRAIN=off` and wait for a sweep. A manual drain stays manual, and `{"draining": true}` on an automatic drain makes it manual. `{"draining": true}` answers 409 when no other credential of the group can serve; an automatically drained one counts as able to. `{"enabled": true}` on an automatic drain lasts until the next sweep, which drains the credential again while a window is still at its threshold. `GPTLOAD_PLUGIN_NYRA_AUTO_DRAIN=off` turns the automatic drain off and the next sweep releases the drains it made.

## Local build

```sh
docker build --target smoke -f gptload/Dockerfile .
docker build --build-arg GPTLOAD_TAG=v2.0.0-rc.72 -f gptload/Dockerfile -t gpt-load-bundle .
```
