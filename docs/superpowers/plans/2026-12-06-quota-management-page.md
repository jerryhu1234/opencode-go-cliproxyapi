# Quota Management Page (ported from commandcode) — Plan

> **For agentic workers:** REQUIRED SUB-SKILL: superpowers:executing-plans (Native, this session). Steps use checkbox syntax.

**Goal:** Port the commandcode quota management UI to opencode-go-cliproxyapi: host-registered management routes + HTML card page + quota-usage data API, reversing the "plugin quota page removed" design.

**Architecture:** Mirror the donor's management surface (plugin.go registerManagement/handleManagement/HandleManagement + resources.QuotaPage), adapted to opencode's upstream: cards are keyed by config API key hash, labels come from the config key names (`accountLabel`), usage windows are rolling/weekly/monthly percent windows from `{base}/usage`, there is no credits/email/whoami data and no email sync. Page auto-refreshes every card on load (no email signal to gate it).

**Spec:** approved in conversation 2026-12-06 (user chose "移植完整界面").

## Global Constraints
- No API key, auth header, or response body ever enters a log message or error text; card errors are static text ("quota upstream request failed").
- Upstream fetch keeps the 20s cap and the /usage percent-window contract; one card's failure must not blank the page.
- `registeredSchemaVersion` stays 6; only `capabilities.ManagementAPI` flips to true.
- Page JS must never render an upstream-provided diagnostic string (generic "Quota refresh failed"), matching the donor's redaction posture.

## Task 1: Management surface (Go, TDD)
Files: internal/plugin/quota_page.go (new), internal/plugin/plugin.go (dispatch + capability), internal/plugin/quota.go (card fetch helpers), tests.
- [ ] RED: flip `TestQuotaRegistration` — ManagementAPI true; `management.register` returns the route + resource; `management.handle` on unknown path returns a 404-status response inside an OK envelope; `MethodQuotaReset` still unsupported.
- [ ] RED: new `quota_page_test.go` — list (empty key_id) returns one card per config key with id `opencode-go-key-<hash>` and label from `accountLabel`, with ZERO host.http.do calls; keyed fetch POSTs `{base}/usage` with that key's Bearer and returns windows; unknown key_id → 404; upstream failure → card error redacted, other cards unaffected.
- [ ] GREEN: implement per donor shapes (plugin.go:250-301, quota.go:166-247): `registerManagement` (routes: POST /plugins/opencode-go-cliproxyapi/quota-usage; resource: /quota "OpenCode Go Quota"), `handleManagement` (ManagementRequest + HostCallbackID), `HandleManagement` (GET resource page; POST quota-usage: cheap list vs keyed fetch via the existing `/usage` GET + 20s cap), `quotaIdentity(key)` → (`opencode-go-key-<hash>`, "OpenCode Go credential <hash12>").
- [ ] Full plugin package green; commit "feat(plugin): quota management page + quota-usage API".

## Task 2: Resources package (page)
Files: internal/resources/embed.go (new), internal/resources/quota_page.html (new).
- [ ] Adapt donor resources/quota_page.html (410 lines): endpoint `/v0/management/plugins/opencode-go-cliproxyapi/quota-usage`, title/badge "OpenCode Go"/"OC", window rows rolling/weekly/monthly, drop credits/email/monthly-credits sections and whoami gating; keep the CPA management-center auth decode, cache, queue, and redaction logic verbatim.
- [ ] Wire `resources.QuotaPage` into `HandleManagement`; test asserts GET resource returns HTML content-type and the adapted endpoint string.
- [ ] Commit "feat(resources): OpenCode Go quota page".

## Task 3: Docs + gate
- [ ] README quota section: page lives at `GET /v0/resource/plugins/opencode-go-cliproxyapi/quota` (opened from Management Center), data via POST quota-usage; keep the host generic-endpoint paragraph for auth_index flow.
- [ ] RELEASE_NOTES entry.
- [ ] `go vet ./... && go test ./...` green; rebuild .so into plugins/linux/amd64/.
- [ ] Commit "docs: quota page".

## Review Focus
1. Malformed quota-usage body → 400, not panic (test).
2. KeyID never echoed into error text; page shows generic error only (test + JS).
3. Card list must not trigger upstream calls (test asserts zero host.http.do).
4. Schema stays 6 with ManagementAPI:true (existing pinned test must still pass).
