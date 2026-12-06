# Usage Prediction Port (commandcode → opencode-go) — Design

Status: draft for builder check. Donor repo: `/home/huming/jusda/commandcode-go-cliproxyapi`; receiver: `/home/huming/jusda/opencode-go-cliproxyapi` (branch `feature/quota-management-page` lineage; prediction lands after the quota-page merge).

## Intent

Port the donor's Usage Prediction feature (plan §6/§7/§8 in `docs/usage-prediction-plan.md` of the donor) into the OpenCode Go plugin, at full depth: the provider-agnostic `internal/predictor` engine (sampler, time-series store, persistence, per-window ETA projection with confidence and risk grades, fleet aggregation by type), the plugin-side wiring (lifecycle, sampling adapter, management POST handler), the 933-line prediction page, and the `predictor` config section. The user picked **完整移植** (full port) over a reduced engine or data-endpoint-only.

Why: the quota page shows current windows; the predictor projects when each window will run out, so users can plan credential rotation.

## The core adaptation (one upstream difference)

The donor engine consumes two window families: USD (credits balance, monthly allowance — CommandCode billing surface) and PCT (percent rate-limit windows). **OpenCode's upstream has no billing/credits/plan surface** — only `GET {base}/usage` percent windows (`rolling`, `weekly`, `monthly`, each `{percent, resetsAt}`) via the existing quota fetch path. Therefore:

- The adapter emits **PCT windows only** (rolling/weekly/monthly). The engine is ported verbatim **with one ledgered deviation**: `AccountSnapshot`/store have fixed window slots keyed by name, so `WindowRolling`/`WindowMonthly` constants, a `Monthly` PCT slot, and the four name-classification sites (store, views, predictor, aggregate) must be extended for the receiver's window names — otherwise unknown names classify as USD.
- Fleet-level USD aggregation surfaces (fleet projection curve, RemainingUSD, FleetETA, deadline card's AvailableUSD/Fraction) are USD-window sums in the donor engine. ~~Per user decision, they stay donor-parity inert under PCT-only input.~~ **Amended (post-review user decision):** the adapter synthesizes an Included USD window from the monthly percent window when a monthly credit basis resolves — `predictor.monthly-cap-usd` global with per-key `monthly-cap-usd` override on api-keys entries, per-key >0 wins; 0 everywhere = no synthesis (absent beats fabricated). Rationale: OpenCode Go meters by request weight across the 5h/weekly/monthly windows against one monthly budget, so `remaining% × budget` is the account's remaining monthly allowance in display dollars; the pct windows still gate. Extending aggregate to pct-aware fleet projection remains declined (the synthesis is adapter-level; the engine is untouched).
- Percent mapping direction (builder correction): the receiver `/usage` percent is **used** percent; `PctWindow.RemainingPercent` is **remaining**. Map from the raw bucket: `RemainingPercent = remainingFraction × 100` (i.e. `100 − used%`), used ≥ 100 → 0%, `ResetsAt = parseRFC3339(ResetTime)`; unusable windows → nil (donor's absent-beats-fabricated rule). The upstream also reports a `status` field (`ok` / `rate-limited`) which may be passed through where it beats derivation.
- No email/account identity: labels come from config key names (same policy as the quota page cards: `key.Name` else `OpenCode Go credential <hash12>`). Donor's email seeding (`accountEmails`) and whoami fallback are dropped.
- Everything else is donor-parity: states (`exhausts-in`/`resets-first`/`exhausted`/`stable`/`no-data`), confidence grades, risk badges, deadline evaluation card, in-budget refresh requests, persistence.

## Goals

- `internal/predictor` package ported near-verbatim (engine, model, aggregate, views, store, persist, types + tests; ~2600 lines + ~1400 test lines).
- Plugin wiring `predictor.go` / `predictor_adapter.go` adapted: `predictorTypeKey = "opencode-go"`, `fetchPredictorSnapshot` maps `/usage` → `AccountSnapshot` (PCT windows: percent → Remaining fraction with ResetsAt), 429 → Retry-After backoff (donor's 60s-floor/1h-cap parser).
- `predictor` config section ported (Enabled, Persistence, SampleInterval 10m, BudgetPerMinute 8, History 7d, Horizon 48h, DataDir auto/`off`/explicit, PeerPlugins).
- Lifecycle: buildPredictor on register/reconfigure, stop-and-join **before** bridge drain on shutdown (predictorStopTimeout 10s).
- Management surface: `POST /plugins/<id>/prediction` route + `/prediction` resource ("OpenCode Go Usage Prediction"); page reads never touch upstream.
- Page adapted: endpoint/selfID/storage keys → `opencode-go-cliproxyapi`; window labels rolling/weekly/monthly; fleet `by_type.opencode-go`; cross-type peer tab kept (works when sibling plugins exist); USD-specific labels remain inert.

## Non-goals / anti-goals

- No billing/credits endpoints or projections (upstream has no data; fabricating denominators is an anti-goal).
- No email sync (upstream has no email; the usage response carries no identity).
- No change to the `/usage` fetch contract, the executor, or schema 6.
- Raw keys never enter logs, persistence, or page payloads (digest identities only).

## Constraints

- Data safety boundary (plan §10): sampling is the only upstream traffic path, bounded by a global token budget (default 8 calls/min); page/API reads are store-only.
- Donor code ported verbatim except the documented adaptations; every deviation is ruled and recorded in the SDD ledger.
- TDD mandatory: RED before GREEN per task; existing tests must not weaken.
- Environment: Go via `/tmp/opencode/go/bin`, `GOPROXY=https://goproxy.cn,direct`, proxy `http://127.0.0.1:10809`; gcc toolchain at `/tmp/opencode/gcc-toolchain` for the final `.so` rebuild.
- Git identity in-repo: `jerryhu1234 <jerryhu1234@users.noreply.github.com>`; no pushing.

## Approaches considered

1. **Full port (chosen)** — donor-parity engine + PCT-only adapter + adapted page. Cost: ~5k lines to port; benefit: identical behavior, states, persistence, and cross-plugin fleet view; future USD sources could light up without engine changes.
2. Reduced sampler (memory-only, linear extrapolation, simplified page) — 1/5 the code but diverges from donor, no persistence/confidence/risk grades, no fleet view; rejected by user.
3. Data-endpoint-only (no page) — rejected: the page is the user-visible point of the feature.

## Decisions already made

- `predictorTypeKey = "opencode-go"`; `emptyPredictorResponse` keeps the `opencode-go` fleet present-but-zeroed.
- Persistence default: per user decision, **per-provider namespaced** under the CPA host convention (`~/.cli-proxy-api/usage-predictor/opencode-go/usage-samples.ndjson`) so a co-hosted commandcode plugin never shares the sample file; `off` honored, explicit path honored; auto-resolve failure degrades to memory-only with a warn.
- Sampling cadence/budget defaults: donor's (10 min, 8/min, 7d history, 48h horizon).
- Quota fetch reuse: the adapter reuses the existing `/usage` request shape and 20s cap; a 429 is annotated with Retry-After (floor 60s, cap 1h) so the engine backs off exactly as demanded.
- Registration: `management.register` gains the prediction route/resource alongside the quota ones (schema stays 6).
- Peer aggregation (P3b) is kept verbatim; with no sibling plugins the page shows the single `opencode-go` fleet.

## Left to the builder

- Exact placement of ported files and test mapping (donor `internal/predictor/*_test.go` → receiver same paths).
- Receiver config plumbing: add `rawPredictor` mirror + `loadPredictor`/`validatePredictor` (builder-confirmed mechanical; receiver's `parseDuration`/`orDefault` cover it).
- `parseRFC3339Time` helper ported into the plugin package (donor keeps it in predictor_adapter.go).
- Page language-switch strings: translate window label entries only where opencode windows differ; leave donor's i18n scaffold untouched.
- Test adaptation details: adapter tests probe `/usage` instead of billing endpoints; existing quota route/resource registration tests gain the prediction route (update, don't weaken).
- Builder check confirmed: no hidden donor interactions (orphan/integration tests have zero predictor references); receiver has no conflicting shutdown hook — predictor stop-and-join inserts after closeStop, before WaitForInFlight; test fixtures (fakeCaller/hostOK/...) suffice.
