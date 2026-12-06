# Usage Prediction Port Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Port the commandcode Usage Prediction feature (engine + adapter + lifecycle + management API + page) into the opencode-go plugin, PCT-windows-only, at full depth per the approved design.

**Architecture:** The provider-agnostic `internal/predictor` engine (sampler → time-series store → persistence → ETA projection → fleet aggregation) is ported near-verbatim with one ledgered deviation (window-name classification for rolling/monthly). The plugin layer binds the engine to opencode's `/usage` surface via `fetchPredictorSnapshot`, wires engine lifecycle into register/reconfigure/shutdown, serves the data route + page through the existing management surface, and adds the `predictor` config section.

**Tech Stack:** Go 1.26.x (receiver module), SDK pluginabi/pluginapi v8.1.3, embedded HTML page, donor test suites as the verification gate.

**Spec:** `docs/superpowers/specs/2026-12-06-usage-prediction-port-design.md` (approved; includes the builder-check corrections).

**Donor paths (all under `/home/huming/jusda/commandcode-go-cliproxyapi/`):** `internal/predictor/{types,model,aggregate,views,store,persist,predictor}.go` + `*_test.go`; `internal/plugin/{predictor,predictor_adapter}.go` + `predictor_test.go` + `predictor_adapter_test.go`; `resources/prediction_page.html`; `internal/config/config.go` Predictor section (~lines 33-60, 409-475).

## Global Constraints

- Donor code ported verbatim except the design's documented adaptations; every deviation gets a `Ruling:` line in the SDD ledger (`.superpowers/sdd/2026-12-06-usage-prediction/progress.md`).
- Raw API keys never enter logs, persistence, page payloads, or error text (digest identities only, donor §10 data-safety boundary).
- Page/API reads never touch the upstream; sampling is the only upstream traffic path, bounded by the token budget (default 8 calls/min).
- `registeredSchemaVersion` stays 6; `management.register` gains route/resource additively.
- Engine stop-and-join must complete before the bridge drain in shutdown (`predictorStopTimeout` 10s, package var for tests).
- Upstream `/usage` fetch keeps the 20s cap and existing request shape; 429 → Retry-After backoff with 60s floor / 1h cap.
- Persistence dir: `~/.cli-proxy-api/usage-predictor/opencode-go/` (per-provider namespacing, user-decided); `off` and explicit path honored; auto-resolve failure → memory-only + warn.
- Fleet USD aggregation surfaces stay donor-parity inert under PCT-only input (user-decided); no pct-aware aggregate extension.
- Environment: every go command needs `PATH=/tmp/opencode/go/bin:$PATH GOPROXY=https://goproxy.cn,direct HTTPS_PROXY=http://127.0.0.1:10809`; `.so` rebuild uses the `/tmp/opencode/gcc-toolchain` prefix (see Task 7).
- Git identity in-repo: `jerryhu1234 <jerryhu1234@users.noreply.github.com>`; work happens on `feature/quota-management-page` (continues the quota-page branch; merge order decided at completion); no pushing.
- Language adaptations only: "CommandCode" → "OpenCode Go" wording, `commandcode-go-cliproxyapi` → `opencode-go-cliproxyapi`, `commandcode` → `opencode-go` in identifiers/strings.

## Review Focus

1. **Engine outlives the bridge** — predictor goroutines hold host-callback in-flight counts; shutdown must stop-and-join the engine *before* `WaitForInFlight`. Test: `TestShutdownStopsPredictorBeforeBridgeDrain` (Task 4, shrunken `predictorStopTimeout`).
2. **Keys never persist** — the sample file must contain digest IDs only. Test: engine persistence test (ported donor suite, Task 1) + one receiver-side integration assertion in Task 4 that the ndjson body has no raw key substring.
3. **Reads are store-only** — `POST /prediction` (snapshot and disabled-engine paths) must issue zero `host.http.do` calls. Test: `TestPredictorManagementReadsAreStoreOnly` (Task 5, counting responder).
4. **429 backoff honored** — a `/usage` 429 with `Retry-After: 45` surfaces as `predictor.RetryAfter` with 45s so the engine cools down exactly that long. Test: `TestFetchPredictorSnapshotRetryAfter` (Task 3).
5. **Window-name classification** — `rolling`/`monthly` must classify as PCT, not USD (the engine deviation). Test: ported store/views tests plus `TestSnapshotWindowClassification` (Task 3).
6. **Config defaults survive a bad yaml** — malformed predictor section degrades to defaults (or disables), never fails plugin registration. Test: `TestLoadPredictorDefaults` (Task 2).

---

### Task 1: Port `internal/predictor` package

**Files:**
- Create: `internal/predictor/types.go`, `model.go`, `store.go`, `persist.go`, `aggregate.go`, `views.go`, `predictor.go` (engine)
- Test: `internal/predictor/types_test.go`, `model_test.go`, `store_test.go`, `persist_test.go`, `aggregate_test.go`, `views_test.go`, `engine_test.go`, `first_depletion_test.go` (ported from donor `internal/predictor/`)

**Interfaces:**
- Produces: package `predictor` with `Engine`, `NewEngine(Options)`, `Options{Interval, BudgetPerMinute, History, Horizon, TypeKey, DataDir, Keys, Fetch, Log}`, `KeyRef{ID, Label, Key}`, `AccountSnapshot`, `PctWindow{RemainingPercent, ResetsAt, Status}`, `Response`, `AccountView`, `FleetView`, `ProjectionPoint`, `PersistStatus`, `RetryAfter(err, d)`, state/confidence/risk constants, `FormatTimestamp` — signatures as in donor `types.go`/`predictor.go`.
- Deviation (the only engine change, ruled in ledger): add `WindowRolling = "rolling"` and `WindowMonthly = "monthly"` constants; add `Monthly *PctWindow` snapshot slot; extend the name-classification switch sites (donor `store.go:96-107,245`, `views.go:78-85,308`, `predictor.go:445`, `aggregate.go` unit detection) so `rolling`/`weekly`/`monthly` are PCT and unknown names still classify as USD (donor-parity fallback).

- [ ] **Step 1: Port the test files verbatim** (donor → receiver, same package name `predictor`), then add one classification test: a snapshot with rolling/weekly/monthly PCT windows aggregates as percent windows and the fleet USD surfaces read zero/empty (`fleetUSD == 0`, empty projection points have no USD fields set).
- [ ] **Step 2: Run** `go test ./internal/predictor/` → expect FAIL (package not found / compile errors).
- [ ] **Step 3: Port the seven source files verbatim** with the window-name deviation applied (donor `session`→`rolling` naming where the donor maps its 5-hour window; keep donor field names otherwise).
- [ ] **Step 4: Run** `go test ./internal/predictor/` → PASS (the donor suite is the gate; any donor test that exercises USD windows keeps passing — the engine must stay USD-capable).
- [ ] **Step 5: Commit** `feat(predictor): port usage-prediction engine (PCT windows + rolling/monthly classification)`.

### Task 2: Receiver config plumbing

**Files:**
- Modify: `internal/config/config.go` (add `Predictor` config struct, `rawPredictor` yaml mirror, `loadPredictor`/`validatePredictor`, defaults `DefaultPredictorSampleInterval=10m`, `BudgetPerMinute=8`, `History=7d`, `Horizon=48h`, `PredictorDataDirOff="off"`, suffix `".cli-proxy-api/usage-predictor/opencode-go"`)
- Test: `internal/config/config_test.go` (add cases)

**Interfaces:**
- Produces: `config.Config.Predictor` with fields `Enabled, Persistence, SampleInterval, BudgetPerMinute, History, Horizon, DataDir, PeerPlugins []string`; `config.DefaultPredictorDataDirSuffix = ".cli-proxy-api/usage-predictor/opencode-go"`.

- [ ] **Step 1: Write failing tests**: yaml `predictor:` section parses (enabled, sample-interval, budget, history, horizon, data-dir, peer-plugins); absent section → defaults with `Enabled=false`; malformed values degrade to defaults with a diagnostic, not an error; `data-dir: off` → `DataDir == config.PredictorDataDirOff`.
- [ ] **Step 2: Run** `go test ./internal/config/` → FAIL (unknown field / no parse).
- [ ] **Step 3: Implement** mirroring donor `config.go:33-60,409-475` (adapt suffix per Global Constraints; keep donor's validation semantics).
- [ ] **Step 4: Run** `go test ./internal/config/` → PASS; `go test ./internal/plugin/` → PASS (registration must not regress).
- [ ] **Step 5: Commit** `feat(config): predictor section (sampler cadence, budget, persistence, peers)`.

### Task 3: Plugin adapter — `/usage` → `AccountSnapshot`

**Files:**
- Create: `internal/plugin/predictor_adapter.go`
- Test: `internal/plugin/predictor_adapter_test.go` (adapted from donor, probing `/usage`)

**Interfaces:**
- Consumes: `predictor.AccountSnapshot`, `predictor.RetryAfter`, `predictor.KeyRef` (Task 1); `Manager.fetchQuotaUpstream` request shape (existing) — the adapter builds its own bridge `Do` call with the 20s cap (reuse `quotaMaxTimeout`).
- Produces: `func (m *Manager) fetchPredictorSnapshot(ctx context.Context, key string) (predictor.AccountSnapshot, error)`; `func retryAfterSeconds(h http.Header) time.Duration` (60s floor/1h cap); `func parseRFC3339Time(s string) time.Time` (ported from donor adapter); `func predictorKeys(cfg config.Config) []predictor.KeyRef` (identity via existing `quotaIdentity`); `func predictorDataDir(cfg config.Config) string` (auto: `home + config.DefaultPredictorDataDirSuffix`).

Mapping (from the design, direction corrected by builder check): percent is **used** → `RemainingPercent = 100 − used%` clamped to `[0,100]`; used ≥ 100 → `RemainingPercent = 0`; window with no `resetsAt` keeps an empty `ResetsAt`; unusable/invalid windows → nil (absent beats fabricated). Pass the upstream `status` string through (`ok`/`rate-limited`) when present. Snapshot `ID/Label` from `quotaIdentity(key)`; **no email/whoami** (upstream has none). Hours stays empty (flat-rate model, donor-parity).

- [ ] **Step 1: Port/adapt the donor adapter tests**: `TestFetchPredictorSnapshotMapsUsageWindows` (fixed `/usage` body → expected snapshot fields), `TestFetchPredictorSnapshotRetryAfter` (429 + `Retry-After: 45` → `predictor.RetryAfter` error carrying 45s; 429 without header → 60s floor), `TestSnapshotWindowClassification` (rolling/weekly/monthly land in PCT slots, none classified USD), `TestPredictorKeysUseDigestIdentity` (IDs are `opencode-go-key-<hash>`, labels from config names).
- [ ] **Step 2: Run** `go test ./internal/plugin/ -run TestFetchPredictor|TestSnapshotWindow|TestPredictorKeys` → FAIL (undefined).
- [ ] **Step 3: Implement** `predictor_adapter.go` per donor `predictor_adapter.go:1-196`, dropping the billing/subscriptions/whoami/email paths (upstream absent) and keeping the bridge call, 429 annotation, and error redaction verbatim.
- [ ] **Step 4: Run** the adapter tests → PASS; then `go test ./internal/plugin/` full → PASS.
- [ ] **Step 5: Commit** `feat(plugin): predictor adapter maps /usage percent windows`.

### Task 4: Lifecycle wiring

**Files:**
- Create: `internal/plugin/predictor.go` (wiring)
- Modify: `internal/plugin/plugin.go` (`pred *predictor.Engine` field; `buildPredictor` call in register/reconfigure after the refresh loop, donor `plugin.go:377-392`; `stopPredictor()` in `handleShutdown` after closeStop, **before** `WaitForInFlight`, donor `plugin.go:560-563`)
- Test: `internal/plugin/predictor_test.go` (adapted from donor; donor email-seeding tests dropped)

**Interfaces:**
- Consumes: Task 1 `predictor.NewEngine/Stop/WaitStopped/Snapshot/RequestRefresh`; Task 3 adapter; Task 2 config.
- Produces: `func (m *Manager) buildPredictor(ctx, cfg) *predictor.Engine` (nil when disabled or no keys; early `MkdirAll` best-effort), `swapPredictor`, `currentPredictor`, `stopPredictor`, `predictorLog`; `predictorTypeKey = "opencode-go"`; `predictorStopTimeout = 10 * time.Second` (package var).

- [ ] **Step 1: Port/adapt donor `predictor_test.go`** (drop email-label cases; add `TestShutdownStopsPredictorBeforeBridgeDrain`: enabled config, engine started via register, shutdown call returns only after the engine's loops exited — shrink `predictorStopTimeout` to 100ms in the test) and `TestPersistedSamplesCarryNoRawKey` (after one sample flush with a fakeCaller upstream, the ndjson file body contains the digest ID and no `sk-`-style raw key substring).
- [ ] **Step 2: Run** `go test ./internal/plugin/ -run TestBuildPredictor|TestShutdownStops|TestPersistedSamples` → FAIL (undefined).
- [ ] **Step 3: Implement** the wiring file verbatim from donor `predictor.go:1-211` minus email seeding; insert the two plugin.go call sites at the donor's positions.
- [ ] **Step 4: Run** `go test ./internal/plugin/` full → PASS (42s suite).
- [ ] **Step 5: Commit** `feat(plugin): predictor engine lifecycle (register/reconfigure/shutdown ordering)`.

### Task 5: Management data route

**Files:**
- Modify: `internal/plugin/predictor.go` (append `handlePredictorManagement`, `predictorRequest`, `predictorPeers`, `withPeers`, `emptyPredictorResponse` — donor `predictor.go:139-211`)
- Modify: `internal/plugin/quota_page.go` (`HandleManagement`: add `GET /v0/resource/plugins/<id>/prediction` → page; `POST /v0/management/plugins/<id>/prediction` → `handlePredictorManagement`)
- Modify: `internal/plugin/plugin.go` `registerManagement` (add route `POST /plugins/<id>/prediction`, resource `/prediction` "OpenCode Go Usage Prediction")
- Test: `internal/plugin/predictor_test.go` / `quota_page_test.go` updates

**Interfaces:**
- Consumes: Task 4 engine accessors; existing `quotaJSON`, `managementHandle` test helper.
- Produces: route contract `predictorRequest{Deadline, Refresh, KeyID}` → `predictor.Response` JSON with `peers`; disabled engine → empty response with `opencode-go` fleet present-but-zeroed and `persistence: off`.

- [ ] **Step 1: Write failing tests**: `TestPredictorManagementReadsAreStoreOnly` (counting responder asserts zero `host.http.do` across disabled-engine `{}`, snapshot `{}`, deadline, and refresh-unknown-key paths); `TestPredictorManagementDeadlineValidation` (past/garbage deadline → 400); `TestPredictorManagementRefreshUnknownKey` → 404; update `TestQuotaRegistration` route/resource counts to include prediction (update, don't weaken).
- [ ] **Step 2: Run** → FAIL.
- [ ] **Step 3: Implement** the donor handler shapes verbatim (status-code semantics: 400/404 explicit, success leaves StatusCode 0).
- [ ] **Step 4: Run** `go test ./internal/plugin/` full → PASS.
- [ ] **Step 5: Commit** `feat(plugin): prediction management route (snapshot/deadline/refresh)`.

### Task 6: Prediction page

**Files:**
- Create: `internal/resources/prediction_page.html` (adapted from donor `resources/prediction_page.html`, 933 lines)
- Modify: `internal/resources/embed.go` (`//go:embed prediction_page.html` → `PredictionPage`)
- Modify: `internal/plugin/quota_page.go` resource branch serves `resources.PredictionPage` (Task 5 already wires the path)
- Test: `internal/plugin/predictor_test.go` (resource serving assertions)

**Interfaces:**
- Consumes: Task 5 route contract (`by_type.opencode-go`, `peers`, `accounts`).
- Produces: page JS constants `endpoint = "/v0/management/plugins/opencode-go-cliproxyapi/prediction"`, `selfID = "opencode-go-cliproxyapi"`, storage keys `opencode-go-cliproxyapi:prediction(-tab|-lang)`; `currentTab = "opencode-go"`; window label map uses rolling/weekly/monthly wording.

Adaptation rules: endpoint/self/storage/tab identifiers retargeted; window labels → "Rolling window"/"Weekly window"/"Monthly window" (keep the i18n scaffold; drop donor's `win-included`/`win-purchased` display rows only if they render from data — the labels may stay inert); USD fleet sections render the donor's empty state (no logic removal); peer tab kept verbatim; the single donor "USD" reference adapted or dropped per render path.

- [ ] **Step 1: Write failing test** `TestPredictorManagementResource`: GET `/v0/resource/plugins/<id>/prediction` → 200/0, `text/html` content type, body contains the retargeted endpoint string and `by_type` consumer.
- [ ] **Step 2: Run** → FAIL (page missing).
- [ ] **Step 3: Adapt the page** with the mechanical replacements above; verify JS syntax: `node --check` on the extracted `<script>` body (the donor pattern).
- [ ] **Step 4: Run** `go test ./internal/plugin/` full → PASS; `grep -ci commandcode internal/resources/prediction_page.html` → 0.
- [ ] **Step 5: Commit** `feat(resources): OpenCode Go usage prediction page`.

### Task 7: Docs + gate + artifact

**Files:**
- Modify: `README.md` (prediction section: page path, data route, config example, sampling semantics), `RELEASE_NOTES.md` (feature entry)
- Rebuild: `plugins/linux/amd64/opencode-go-cliproxyapi.so`

- [ ] **Step 1: Docs** — README gains a "Usage prediction" subsection (page `GET /v0/resource/plugins/opencode-go-cliproxyapi/prediction`, route `POST /v0/management/plugins/opencode-go-cliproxyapi/prediction`, `predictor:` config block with defaults, per-provider persistence dir note, "page reads never touch the upstream" line); RELEASE_NOTES entry under New Features.
- [ ] **Step 2: Gate** — `go vet ./... && go test ./...` → all packages PASS (11 packages + predictor).
- [ ] **Step 3: Rebuild .so** — `PATH=/tmp/opencode/gcc-toolchain/root/usr/bin:/tmp/opencode/go/bin:$PATH LD_LIBRARY_PATH=/tmp/opencode/gcc-toolchain/root/usr/lib/x86_64-linux-gnu GOPROXY=https://goproxy.cn,direct CGO_ENABLED=1 CGO_CPPFLAGS="-I/tmp/opencode/gcc-toolchain/root/usr/include/x86_64-linux-gnu -I/tmp/opencode/gcc-toolchain/root/usr/include" CGO_LDFLAGS="-L/tmp/opencode/gcc-toolchain/root/usr/lib/x86_64-linux-gnu" go build -tags debug -buildmode=c-shared -o plugins/linux/amd64/opencode-go-cliproxyapi.so .` → success; `strings` on the binary contains the prediction endpoint.
- [ ] **Step 4: Commit** `docs: usage prediction; rebuild plugin .so`.
- [ ] **Step 5: Ledger close-out** — record all `Ruling:` lines accumulated during execution in `.superpowers/sdd/2026-12-06-usage-prediction/progress.md`; then whole-branch review (review-package from the quota-page base through HEAD) and merge decision with the user.
