## What's Changed

### New Features

- Port the CommandCode usage-prediction engine as the **OpenCode Go Usage Prediction** feature: a provider-agnostic sampler → time-series store → ETA projection engine (near-verbatim from donor, with one documented deviation — rolling/monthly percent-window classification) wired into register/reconfigure/shutdown (the engine's bounded join completes before the bridge drain), a `POST /v0/management/plugins/opencode-go-cliproxyapi/prediction` data route (snapshot / deadline card / in-budget re-sample; reads never touch the upstream), a Management Center page (`GET /v0/resource/plugins/opencode-go-cliproxyapi/prediction`), and a `predictor:` config section (enabled/persistence default on, sample-interval 10m, budget 8/min, history 7d, horizon 48h, per-provider persistence dir `~/.cli-proxy-api/usage-predictor/opencode-go`, peer-plugins for cross-type aggregation). The adapter maps the `/usage` percent windows (used% → remaining, clamped; 429 Retry-After honored with a 60s floor / 1h cap). A `monthly-cap-usd` basis (predictor global, per-key override on api-keys entries) synthesizes an Included USD window from the monthly percent window so the donor-parity USD fleet aggregates (total remaining, projection curve, deadline card) render — a display convention, not a billing figure; unset (default 0) keeps USD surfaces empty. Raw keys never reach persistence, logs, pages, or error text (digest identities only).

- Port the quota credential chain and plan-window retry semantics from commandcode-go-cliproxyapi. Quota fetch now resolves the credential from host storage via `auth_index` (host.auth.get through the request-scoped host callback) when the provider request omits StorageJSON; persisted storage wins over caller-supplied attributes, and the attributes-only selection remains as a fallback. Plan-window 429 messages ("You've reached your weekly usage limit for your plan … resets at <ISO>") and "insufficient credits" now classify as quota exhaustion. When no `Retry-After` header is present, the message's absolute reset instant converts into the wire `retry_after_seconds` hint so the host conductor times the credential cooldown instead of default-backoff retrying a multi-day window: header wins, floored to positive ints, hour-capped like the header form, and an already-passed instant yields no hint.

- Port the CommandCode quota management page as **OpenCode Go Quota**: a Management Center resource (`GET /v0/resource/plugins/opencode-go-cliproxyapi/quota`) with one card per configured key and a `quota-usage` data route (`POST /v0/management/plugins/opencode-go-cliproxyapi/quota-usage`) showing rolling/weekly/monthly percent windows. The list call makes no upstream requests; each card refreshes on demand and failures render as generic text — no credential, key, or upstream diagnostic ever appears in the page. (This reverses the previous "plugin page removed" design.)

### Internal Changes

- CLIProxyAPI SDK moved from v8.0.0 to v8.1.3 for the `RetryAfterSeconds` wire field; the negotiated plugin schema stays pinned at 6, unchanged from the previous release.

### Bug Fixes

- Read context/output limits and modalities from the nested `limit` and `modalities` objects in the dynamic OpenCode Go `/models` catalog, so registered models carry them again. Flat fields remain a fallback; malformed or non-positive values are ignored with a diagnostic instead of failing discovery. Routing is unchanged.

- Preserve DeepSeek `reasoning_content` across Responses tool turns on Chat Completions routes: streamed and non-streamed responses return it as a reasoning output item, which is restored to the matching assistant turn on replay. Assistant turns with no recoverable reasoning send an empty `reasoning_content` to DeepSeek models. Foreign reasoning summaries and encrypted reasoning are not replayed as full reasoning.

- Preserve Claude `output_config.effort` when routing Messages requests to Chat Completions and Responses models. The explicit effort now takes precedence over the level derived from a thinking budget; `auto` is still omitted on the Responses wire.

Special thanks to @samaluk in #19, #20, and #21.

## Upgrade Notes

- Replace the old plugin binary with the new release binary.
- Restart CLIProxyAPI after replacing the plugin.

**Full Changelog**: https://github.com/massiveits/opencode-go-cliproxyapi/compare/v0.2.2...v0.2.3
