# Port CommandCode Quota Plumbing to opencode-go-cliproxyapi — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Port commandcode-go-cliproxyapi's quota credential-resolution chain (quotaProvider + hostbridge AuthGet/auth_index fallback) and its 429 retry-hint semantics (Retry-After header + body reset-instant → `RetryAfterSeconds`) into opencode-go-cliproxyapi, keeping opencode's own `/usage` percent-window upstream untouched.

**Architecture:** The opencode plugin currently fetches quota with only `req.Attributes["api_key"]`, so the documented host flow (`POST /v0/management/quota/fetch` with `auth_index`) cannot work. We restructure along the donor repo's shape: a `quotaProvider` implementing `pluginapi.QuotaProvider`, a host bridge that carries a request-scoped `hostCallbackID` and can resolve persisted credential storage via `host.auth.get`, and an executor envelope that surfaces upstream retry hints on the wire. The SDK moves v8.0.0 → v8.1.3 for `pluginabi.Error.RetryAfterSeconds`, with the negotiated schema pinned at 6 exactly as the donor does.

**Tech Stack:** Go 1.26.x, CLIProxyAPI/v8 SDK (pluginabi/pluginapi), `go test` (TDD, existing fakeCaller fixtures).

**Spec:** `docs/superpowers/specs/2026-12-05-port-commandcode-quota-design.md` (conversation-approved short design; donor repo: `/home/huming/jusda/commandcode-go-cliproxyapi`, receiver: this repo).

## Global Constraints

- Never place API keys, auth headers, prompts, or bodies in log messages or error text (hostbridge package comment; `Redact` in errclass).
- Every host-callback payload field added must be `json:"...,omitempty"` — older hosts must ignore it.
- All network/tool downloads go through proxy `http://127.0.0.1:10809`; Go module fetches use `GOPROXY=https://goproxy.cn,direct` plus `HTTPS_PROXY=http://127.0.0.1:10809` (proxy.golang.org is unreachable).
- `registeredSchemaVersion = 6` is pinned; registration must still report 6 after the SDK bump.
- Upstream quota semantics stay opencode's: GET `{base-url}/usage` → `{usage:{rolling,weekly,monthly:{percent,resetsAt}}}` → `normalizeQuota`. No donor billing/credits endpoints, no donor `nativeQuotaResponse`.
- Donor behavior parity: only the non-stream 4xx executor path gets headers; the stream `http_status` path stays plain `classEnvelope`.
- Error wording uses "opencode-go"/"OpenCode Go" where the donor says "commandcode"/"CommandCode".

## Review Focus

1. AuthGet result whose storage declares a foreign `type`/`provider` must be rejected, never used as a credential → Task 3 validation test.
2. AuthGet returning empty/undecodable JSON must fail with a redacted error, not fall through to an empty key → Task 3 test.
3. Non-numeric `Retry-After` header must fall back to the body-message hint, not zero the hint → Task 5 test.
4. A reset instant already in the past yields no hint (no negative/zero seconds on the wire) → Task 5 test.
5. Registration schema version must stay 6 after the SDK bump (silent 6→10 would change negotiated wire behavior) → Task 1 test assertion.

---

### Task 1: SDK bump v8.1.3 + schema pin

**Files:**
- Modify: `go.mod` (require `github.com/router-for-me/CLIProxyAPI/v8 v8.1.3`)
- Modify: `internal/plugin/plugin.go:167-168` (comment), `internal/plugin/plugin.go:245-248` (`registrationEnvelope`)

**Interfaces:**
- Produces: `const registeredSchemaVersion uint32 = 6` (package plugin) — later tasks rely on registration still reporting 6.

- [ ] **Step 1: Install the Go toolchain** (no Go present on this machine)

```bash
mkdir -p ~/.local/go-toolchain && curl -sS -x http://127.0.0.1:10809 -L \
  https://golang.google.cn/dl/go1.26.10.linux-amd64.tar.gz -o /tmp/opencode/go1.26.10.tar.gz \
  && tar -C ~/.local/go-toolchain -xzf /tmp/opencode/go1.26.10.tar.gz
export PATH=~/.local/go-toolchain/go/bin:$PATH
export GOPROXY=https://goproxy.cn,direct HTTPS_PROXY=http://127.0.0.1:10809
go version   # expect go1.26.10
```

- [ ] **Step 2: Bump the SDK and resolve modules**

```bash
go mod edit -require=github.com/router-for-me/CLIProxyAPI/v8@v8.1.3 && go mod tidy
go build ./...   # fix any compile fallout minimally (API surface used by this repo is small)
```

- [ ] **Step 3: Pin the schema version** — port donor `internal/plugin/plugin.go:217-224` verbatim (const + comment, wording adjusted to opencode), and change `registrationEnvelope()` line `SchemaVersion: pluginabi.SchemaVersion` → `SchemaVersion: registeredSchemaVersion`. Update the `lifecycleRequest` comment (lines 167-168) that says "registration echoes pluginabi.SchemaVersion" to say it echoes `registeredSchemaVersion`.

- [ ] **Step 4: Pin it with a test** — in `internal/plugin/quota_test.go` `TestQuotaRegistration`, after decoding `registration`, add: `if registration.SchemaVersion != 6 { t.Fatalf(...) }`.

- [ ] **Step 5: Full suite green** — `go test ./...` (expect PASS; this is the baseline gate before any feature code).

- [ ] **Step 6: Commit** — `git commit -am "feat(deps): SDK v8.1.3 + pinned schema 6 (quota port prereq)"`

### Task 2: HostBridge hostCallbackID + AuthGet

**Files:**
- Modify: `internal/plugin/hostbridge.go` (struct lines 27-44, `hostHTTPReq` 45-53, `Do` 289-301, `DoStream` 312-342)
- Modify: `internal/plugin/executor.go:402` only if the `inFlight` field-type change requires it (it does not: `m.bridge.inFlight.Add(1)` works on a pointer field)
- Test: `internal/plugin/hostbridge_test.go`

**Interfaces:**
- Consumes: `pluginabi.MethodHostAuthGet`, `pluginapi.HostAuthGetResponse{AuthIndex, JSON}` (both exist in v8.0.0 and v8.1.3 SDKs).
- Produces (used by Task 3):
  - `func (b *HostBridge) withHostCallbackID(id string) *HostBridge` — nil-safe, returns a bridge sharing `call` and `inFlight` with `hostCallbackID: strings.TrimSpace(id)`.
  - `func (b *HostBridge) AuthGet(ctx context.Context, authIndex string) ([]byte, error)` — donor hostbridge.go:68-84 verbatim (redacted error text).
  - `hostHTTPReq` gains `HostCallbackID string \`json:"host_callback_id,omitempty"\``; `Do`/`DoStream` set it from `b.hostCallbackID`.
- Structural change: `inFlight sync.WaitGroup` (value) → `inFlight *sync.WaitGroup` (pointer), so `withHostCallbackID` can share it; `NewHostBridge` allocates it. Every use site (`callWithTimeoutResult`, `WaitForInFlight`, executor.go:402, shutdown) keeps working unchanged.

- [ ] **Step 1: Write failing tests** in `hostbridge_test.go` (fixtures `fakeCaller`, `hostOK`, `callsOf` already exist):
  1. `TestHostBridgeWithCallbackIDRoutesHTTPDo`: `base := NewHostBridge(f.call); scoped := base.withHostCallbackID("cb-1")`; `scoped.Do(...)` → the marshaled `host.http.do` payload contains `"host_callback_id":"cb-1"`; `base.Do(...)` → payload has no `host_callback_id`.
  2. `TestHostBridgeWithCallbackIDSharesInFlight`: `base.withHostCallbackID("x").inFlight == base.inFlight` (same pointer).
  3. `TestHostBridgeWithCallbackIDNilSafe`: `var b *HostBridge; b.withHostCallbackID("x") == nil`.
  4. `TestHostBridgeAuthGet`: fake responder for `host.auth.get` asserting payload `{"auth_index":"idx-7","host_callback_id":"cb-1"}`, returning `hostOK(pluginapi.HostAuthGetResponse{AuthIndex:"idx-7", JSON: json.RawMessage(`{"api_key":"k"}`)})` → `AuthGet` returns those bytes. Empty result / `!env.OK` → error mentioning "credential storage unavailable" and NOT echoing the credential JSON.
- [ ] **Step 2: Run** `go test ./internal/plugin/ -run TestHostBridgeWith -v` → FAIL (compile error: field/method missing).
- [ ] **Step 3: Implement** per Interfaces above (port donor code verbatim; only the `inFlight` pointer change is local adaptation).
- [ ] **Step 4: Run** the Task-2 tests plus `go test ./internal/plugin/` → PASS (all existing bridge tests included).
- [ ] **Step 5: Commit** — `git commit -am "feat(hostbridge): request-scoped host callback id + host.auth.get"`

### Task 3: quotaProvider with credential chain

**Files:**
- Create: `internal/plugin/quota_provider.go`
- Modify: `internal/plugin/quota.go` (extract fetch core), `internal/plugin/plugin.go:133-148` (quota dispatch)
- Test: `internal/plugin/quota_provider_test.go` (new), `internal/plugin/quota_test.go` (must keep passing)

**Interfaces:**
- Consumes: Task 2's `withHostCallbackID`/`AuthGet`; existing `normalizeQuota(body []byte) (pluginapi.QuotaFetchResponse, error)`.
- Produces:
  - `type quotaProvider struct{ manager *Manager; hostCallbackID string }`; `var _ pluginapi.QuotaProvider = quotaProvider{}`; `func newQuotaProvider(manager *Manager, hostCallbackID string) quotaProvider`.
  - `func (quotaProvider) DescribeQuota(...) (pluginapi.QuotaDescribeResponse, error)` → `{SupportedProviders: []string{ProviderID}, DisplayName: "OpenCode Go", SupportsReset: false}`.
  - `func (p quotaProvider) FetchQuota(ctx, req) (pluginapi.QuotaFetchResponse, error)` — reject `req.Provider != ProviderID` ("quota credential is not owned by opencode-go"); `bridge := p.manager.bridge.withHostCallbackID(p.hostCallbackID)` (nil-bridge guarded); resolve `storageJSON := req.StorageJSON`, else `bridge.AuthGet(ctx, req.AuthIndex)` (error: "opencode-go quota credential storage is unavailable"); `key, err := quotaCredential(req.Attributes, storageJSON)`; return `p.manager.fetchQuotaUpstream(ctx, key)`.
  - `func (quotaProvider) ResetQuota(...) (...)` → error `"opencode-go quota reset is unsupported"` (mirrors donor; the plugin.go `MethodQuotaReset` envelope text "OpenCode Go does not support quota resets" stays).
  - `func quotaCredential(attributes map[string]string, storageJSON []byte) (string, error)` — donor quota_provider.go:71-94 verbatim except: `ProviderID` in place of the literal, and error wording "opencode-go …". Validation: storage `type`/`provider` empty-or-match `ProviderID`, non-empty `api_key`, `attributes["api_key"]` empty-or-equal.
  - `func (m *Manager) fetchQuotaUpstream(ctx context.Context, key string) (pluginapi.QuotaFetchResponse, error)` — the body of today's `Manager.FetchQuota` from `key := ...` onward (RLock cfg, nil-bridge guard, 20s cap, `/usage` GET, `normalizeQuota`), moved unchanged.
  - `Manager.FetchQuota` stays (existing tests call it) as: provider check + key from attributes + `m.fetchQuotaUpstream(ctx, key)` — behavior byte-identical to today.
  - `plugin.go` dispatch: `MethodQuotaDescribe` → `newQuotaProvider(m, "").DescribeQuota(...)`; `MethodQuotaFetch` decodes `var req struct { pluginapi.QuotaFetchRequest; HostCallbackID string \`json:"host_callback_id,omitempty"\` }` (donor plugin.go:146-158 shape) and calls `newQuotaProvider(m, req.HostCallbackID).FetchQuota(ctx, req.QuotaFetchRequest)`. `MethodQuotaIdentifier`/`MethodQuotaReset` unchanged.

- [ ] **Step 1: Write failing tests** in new `quota_provider_test.go` (adapt donor `quota_provider_test.go`; fixtures `quotaProviderFixture(t)` → local helper building `NewManager(NewHostBridge(f.call))` + `m.cfg = config.Config{BaseURL: "https://quota.test"}`, secret constant renamed `quotaProviderSecret` value like donor):
  1. `TestQuotaProviderFetchesTrustedStorageByAuthIndex` (donor:181-194+): fake `host.auth.get` asserts payload `auth_index="trusted-index"`, `host_callback_id="quota-callback"`, returns `HostAuthGetResponse{JSON: {"type":"opencode-go","api_key":<secret>}}`; fake `host.http.do` asserts URL `{base}/usage` and `Authorization: Bearer <secret>`; `FetchQuota{Provider: ProviderID, AuthIndex: "trusted-index"}` (no Attributes, no StorageJSON) succeeds with 3 buckets; also assert the `host.http.do` payload carries `host_callback_id="quota-callback"`.
  2. `TestQuotaProviderValidationUnknownsAndReset` (donor:136-179 adapted): table of requests that must all error without any `host.http.do` call: provider mismatch; malformed storage; storage `type:"other"` / `provider:"other"`; storage with no identity fields; type+provider conflict; attributes/storage key conflict. `ResetQuota` errors containing "unsupported" and makes no HTTP calls.
  3. `TestQuotaProviderAuthGetUnavailable`: `host.auth.get` fails / returns empty → error is redacted (no secret) and says storage is unavailable.
  4. Malformed `MethodQuotaFetch` body → `invalid_request` envelope (donor:171-178; already covered for old shape — keep after rework).
- [ ] **Step 2: Run** `go test ./internal/plugin/ -run TestQuotaProvider -v` → FAIL (quotaProvider undefined).
- [ ] **Step 3: Implement** per Interfaces above.
- [ ] **Step 4: Run** `go test ./internal/plugin/ -run TestQuota -v` → PASS, including all pre-existing tests in `quota_test.go` unchanged.
- [ ] **Step 5: Commit** — `git commit -am "feat(plugin): quota provider with auth_index credential chain"`

### Task 4: errclass quota vocabulary

**Files:**
- Modify: `internal/errclass/errclass.go:42-48`
- Test: `internal/errclass/errclass_test.go`

**Interfaces:**
- Consumes: existing `ClassQuota`, `quotaClass` helper.
- Produces: `quota := strings.Contains(lowerMsg, "quota") || strings.Contains(lowerMsg, "insufficient credits") || strings.Contains(lowerMsg, "usage limit")` with a comment noting plan-window messages ("You've reached your weekly usage limit for your plan … resets at <ISO>") are plan quotas, not generic rate limits.

- [ ] **Step 1: Write failing tests** — extend the `errclass_test.go` classification table with: `{429, "you've reached your weekly usage limit for your plan", ClassQuota, true}`, `{402, "insufficient credits to continue", ClassQuota, true}`, `{403, "usage limit reached", ClassQuota, true}`, `{401, "usage limit reached", ClassAuth, true}` (401 stays auth, mirroring donor errclass_test.go:45).
- [ ] **Step 2: Run** `go test ./internal/errclass/ -v` → FAIL on the new cases.
- [ ] **Step 3: Implement** the vocabulary change.
- [ ] **Step 4: Run** `go test ./internal/errclass/ -v` → PASS.
- [ ] **Step 5: Commit** — `git commit -am "feat(errclass): plan-window 'usage limit' and 'insufficient credits' classify as quota"`

### Task 5: Executor retry hint

**Files:**
- Modify: `internal/plugin/executor.go` (imports; `classEnvelope` 309-315; non-stream 4xx call site line 123)
- Test: `internal/plugin/executor_test.go` (append; helpers `fakeCaller`, `wrapWithCatalog(testCatalogJSON, ...)`, `mustExecute`, `lifecycleRequestBody(testValidYAML)`, `ccRequestBody`, model `opencode-go/glm-5.3` all exist)

**Interfaces:**
- Consumes: `errclass.ToEnvelopeError`, `pluginabi.Envelope`.
- Produces:
  - `func classEnvelope(e *errclass.Error) []byte` → becomes `return classEnvelopeWithRetry(e, nil)`.
  - `func classEnvelopeWithRetry(e *errclass.Error, headers http.Header) []byte` — donor executor.go:332-361 verbatim with donor comments (adapting the comment's "CommandCode plan windows" mention to "plan-window messages").
  - `func retryAfterFromMessage(message string) int` — donor executor.go:363-381 verbatim.
  - `var resetInstantRe = regexp.MustCompile("(?i)resets?\\s+(?:at\\s+)?(\\d{4}-\\d{2}-\\d{2}[Tt ]\\d{2}:\\d{2}:\\d{2}(?:\\.\\d+)?(?:[Zz]|[+-]\\d{2}:?\\d{2}))")` — donor executor.go:383-386.
  - Call site line 123: `return classEnvelopeWithRetry(shared.UpstreamStatusError(resp.StatusCode, resp.Body), resp.Headers), nil`.
  - New imports: `strconv`, `regexp` (`time`, `strings`, `encoding/json`, `net/http` already imported).

- [ ] **Step 1: Write failing tests** (port donor executor_test.go:1914-2006, adapted: model `opencode-go/glm-5.3`, register with `lifecycleRequestBody(testValidYAML)`):
  1. `TestExecuteNonStreamCarriesUpstreamRetryAfter`: 429 with header `Retry-After: 30` → `env.Error.RetryAfterSeconds == 30`, `Code == "rate_limit"`, `HTTPStatus == 429`.
  2. `TestExecuteNonStreamCarriesBodyResetHint`: 429, no header, body `{"error":{"message":"You've reached your weekly usage limit for your plan. Your limit resets at <ISO>. …"}}`; subtests: reset in 48h → `== 3600` (hour cap); reset in 20m → `1200 ± 90`.
  3. `TestRetryAfterFromMessage` (unit): no match → 0; already-passed instant → 0; non-RFC3339 match → 0.
- [ ] **Step 2: Run** `go test ./internal/plugin/ -run 'TestExecuteNonStreamCarries|TestRetryAfterFromMessage' -v` → FAIL (RetryAfterSeconds always 0 / function undefined).
- [ ] **Step 3: Implement** per Interfaces above.
- [ ] **Step 4: Run** the Task-5 tests, then `go test ./internal/plugin/ -v` → PASS (no regressions in existing retry/cooldown tests).
- [ ] **Step 5: Commit** — `git commit -am "feat(executor): upstream Retry-After header and body reset instant surface as retry_after_seconds"`

### Task 6: Docs + final validation

**Files:**
- Modify: `RELEASE_NOTES.md` (top entry)
- Test: none new; full-suite gate.

**Interfaces:**
- Consumes: everything above.
- Produces: release-notes entry describing the ported behavior.

- [ ] **Step 1: RELEASE_NOTES.md** — one entry adapted from donor RELEASE_NOTES (commit 0667c60 wording), mentioning: quota fetch now resolves the credential from host storage via `auth_index` when the provider request omits StorageJSON; 429 plan-window messages classify as quota; when no `Retry-After` header is present, an absolute "resets at <ISO>" instant converts to `retry_after_seconds` (header wins; floored positive ints; hour-capped; passed instant → no hint); schema stays pinned at 6.
- [ ] **Step 2: Full gate**:
```bash
go vet ./...
go test ./...
go build -buildmode=c-shared -o /tmp/opencode/opencode-go-cliproxyapi.so .
```
Expected: all PASS / builds clean.
- [ ] **Step 3: Commit** — `git commit -am "docs: release notes for ported quota credential chain and retry hints"`

## Self-Review Notes

- Spec coverage: design points 1–7 all map to Tasks 1–6 (design point 3's Describe/Reset route through the provider in Task 3).
- Type consistency: `quotaProvider`/`newQuotaProvider`/`quotaCredential`/`fetchQuotaUpstream`/`withHostCallbackID`/`AuthGet`/`classEnvelopeWithRetry`/`retryAfterFromMessage`/`resetInstantRe`/`registeredSchemaVersion` — names match across tasks.
- Proportion: bodies are ported verbatim from the donor repo (paths + line refs given), so the plan references instead of transcribing; tests give exact names and assertions.
