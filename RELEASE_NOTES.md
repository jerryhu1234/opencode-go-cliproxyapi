## What's Changed

### New Features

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
