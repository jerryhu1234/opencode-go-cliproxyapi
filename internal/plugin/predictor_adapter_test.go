package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"opencode-go-cliproxyapi/internal/config"
	"opencode-go-cliproxyapi/internal/predictor"
)

// usageResponder answers the /usage fetch with a fixed body (or a canned
// HTTP status) and the /models catalog with the shared fixture.
func usageResponder(body string, status int, headers http.Header) func(string, []byte) ([]byte, error) {
	return func(method string, payload []byte) ([]byte, error) {
		if method != pluginabi.MethodHostHTTPDo {
			return hostOK(map[string]any{}), nil
		}
		var req struct {
			URL     string      `json:"url"`
			Headers http.Header `json:"headers"`
		}
		if json.Unmarshal(payload, &req) == nil && strings.HasSuffix(req.URL, "/models") {
			return hostOK(pluginapi.HTTPResponse{
				StatusCode: http.StatusOK,
				Headers:    http.Header{"Content-Type": []string{"application/json"}},
				Body:       []byte(testCatalogJSON),
			}), nil
		}
		if status != http.StatusOK {
			return hostOK(pluginapi.HTTPResponse{StatusCode: status, Headers: headers, Body: []byte(body)}), nil
		}
		return hostOK(pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(body)}), nil
	}
}

func adapterManager(t *testing.T, responder func(string, []byte) ([]byte, error)) *Manager {
	t.Helper()
	m := NewManager(NewHostBridge(responder))
	t.Cleanup(func() { _, _ = m.HandleCall("plugin.shutdown", nil) })
	if _, err := m.HandleCall("plugin.register", lifecycleRequestBody(testValidYAML)); err != nil {
		t.Fatalf("register: %v", err)
	}
	return m
}

// TestFetchPredictorSnapshotMapsUsageWindows pins the /usage mapping: percent
// is USED, so remaining = 100 − used; the weekly rate-limited window carries
// 0 remaining; missing resets stay zero; the snapshot carries no USD surface.
func TestFetchPredictorSnapshotMapsUsageWindows(t *testing.T) {
	body := `{"usage":{` +
		`"rolling":{"status":"ok","percent":30,"resetsAt":"2026-11-21T15:00:00.000Z"},` +
		`"weekly":{"status":"rate-limited","percent":100},` +
		`"monthly":{"status":"ok","percent":50,"resetsAt":"2026-12-01T00:00:00Z"}}}`
	m := adapterManager(t, usageResponder(body, http.StatusOK, nil))
	snap, err := m.fetchPredictorSnapshot(context.Background(), testKey)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Included != nil || snap.PurchasedUSD != -1 || len(snap.Hours) != 0 {
		t.Fatalf("usd/hours surfaces = %+v/%v/%d, want absent", snap.Included, snap.PurchasedUSD, len(snap.Hours))
	}
	id, _ := quotaIdentity(testKey)
	if snap.KeyID != id {
		t.Fatalf("key id = %q, want digest %q", snap.KeyID, id)
	}
	wantReset, _ := time.Parse(time.RFC3339, "2026-11-21T15:00:00Z")
	if snap.Rolling == nil || snap.Rolling.RemainingPercent != 70 || !snap.Rolling.ResetsAt.Equal(wantReset) {
		t.Fatalf("rolling = %+v, want 70 remaining at %v", snap.Rolling, wantReset)
	}
	if snap.Weekly == nil || snap.Weekly.RemainingPercent != 0 {
		t.Fatalf("weekly = %+v, want 0 remaining (rate-limited)", snap.Weekly)
	}
	if snap.Monthly == nil || snap.Monthly.RemainingPercent != 50 {
		t.Fatalf("monthly = %+v, want 50 remaining", snap.Monthly)
	}
	if snap.Weekly.ResetsAt != (time.Time{}) {
		t.Fatalf("weekly reset = %v, want zero (upstream omitted it)", snap.Weekly.ResetsAt)
	}
}

// TestFetchPredictorSnapshotClampsPins pins the percent clamp: a used percent
// over 100 (upstream quirk) maps to 0 remaining, and an undecodable usage
// body fails with a redacted error.
func TestFetchPredictorSnapshotClampsPins(t *testing.T) {
	m := adapterManager(t, usageResponder(`{"usage":{"rolling":{"percent":120}}}`, http.StatusOK, nil))
	snap, err := m.fetchPredictorSnapshot(context.Background(), testKey)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Rolling == nil || snap.Rolling.RemainingPercent != 0 {
		t.Fatalf("rolling = %+v, want 0 (clamped)", snap.Rolling)
	}

	bad := adapterManager(t, usageResponder(`{"usage":{`, http.StatusOK, nil))
	if _, err := bad.fetchPredictorSnapshot(context.Background(), testKey); err == nil ||
		strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), `"usage"`) {
		t.Fatalf("bad body err = %v, want redacted failure", err)
	}
}

// TestFetchPredictorSnapshotRetryAfter pins the backoff contract: an upstream
// 429 surfaces as predictor.RetryAfter so the engine parks the key, with the
// header's hint honored and a 60s floor when the header is absent.
func TestFetchPredictorSnapshotRetryAfter(t *testing.T) {
	m := adapterManager(t, usageResponder(`{"error":"slow down"}`, http.StatusTooManyRequests,
		http.Header{"Retry-After": []string{"45"}}))
	_, err := m.fetchPredictorSnapshot(context.Background(), testKey)
	if d, ok := predictor.RetrySeconds(err); !ok || d != 45*time.Second {
		t.Fatalf("retry hint = (%v, %t), want 45s", d, ok)
	}

	m2 := adapterManager(t, usageResponder(`{"error":"slow down"}`, http.StatusTooManyRequests, nil))
	_, err = m2.fetchPredictorSnapshot(context.Background(), testKey)
	if d, ok := predictor.RetrySeconds(err); !ok || d != 60*time.Second {
		t.Fatalf("floor hint = (%v, %t), want 60s", d, ok)
	}
}

// TestPredictorKeysUseDigestIdentity pins the engine seed list: digest IDs
// matching the materialized auth records, config names as labels.
func TestPredictorKeysUseDigestIdentity(t *testing.T) {
	cfg := config.Config{APIKeys: []config.APIKey{{Value: testKey, Name: "Personal"}, {Value: "k-two"}}}
	refs := predictorKeys(cfg)
	if len(refs) != 2 {
		t.Fatalf("refs = %d", len(refs))
	}
	id, fallback := quotaIdentity("k-two")
	if refs[0].ID != authRecordIDFromHash(authKeyHash(testKey)) || refs[0].Label != "Personal" {
		t.Fatalf("ref 0 = %+v", refs[0])
	}
	if refs[1].ID != id || refs[1].Label != fallback || refs[1].Key != "k-two" {
		t.Fatalf("ref 1 = %+v", refs[1])
	}
}

// TestPredictorDataDirResolution pins the persistence root: off → empty,
// explicit passes through, auto resolves under home with the provider
// namespaced suffix.
func TestPredictorDataDirResolution(t *testing.T) {
	if got := predictorDataDir(config.Config{Predictor: config.Predictor{DataDir: config.PredictorDataDirOff}}); got != "" {
		t.Fatalf("off = %q, want empty", got)
	}
	if got := predictorDataDir(config.Config{Predictor: config.Predictor{DataDir: "/data/pred"}}); got != "/data/pred" {
		t.Fatalf("explicit = %q", got)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home dir in this environment")
	}
	auto := predictorDataDir(config.Config{})
	if auto != filepath.Join(home, config.DefaultPredictorDataDirSuffix) {
		t.Fatalf("auto = %q", auto)
	}
}

// TestFetchPredictorSnapshotSynthesizesIncluded pins the fleet-USD bridge:
// with a configured monthly cap, the monthly percent window synthesizes an
// Included USD window (remaining% × cap) so the engine's donor-parity USD
// fleet aggregates come alive; without the cap or without the monthly
// window, Included stays absent (absent beats fabricated).
func TestFetchPredictorSnapshotSynthesizesIncluded(t *testing.T) {
	body := `{"usage":{"monthly":{"status":"ok","percent":50,"resetsAt":"2026-12-01T00:00:00Z"},"rolling":{"percent":10}}}`
	m := adapterManager(t, usageResponder(body, http.StatusOK, nil))
	m.mu.Lock()
	m.cfg.Predictor.MonthlyCapUSD = 40
	m.mu.Unlock()
	snap, err := m.fetchPredictorSnapshot(context.Background(), testKey)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Included == nil || snap.Included.Cap != 40 || snap.Included.Remaining != 20 {
		t.Fatalf("included = %+v, want remaining 20 of cap 40", snap.Included)
	}
	wantReset, _ := time.Parse(time.RFC3339, "2026-12-01T00:00:00Z")
	if !snap.Included.ResetsAt.Equal(wantReset) {
		t.Fatalf("included reset = %v, want %v", snap.Included.ResetsAt, wantReset)
	}

	// No monthly window → no synthesis even with a cap.
	m2 := adapterManager(t, usageResponder(`{"usage":{"rolling":{"percent":10}}}`, http.StatusOK, nil))
	m2.mu.Lock()
	m2.cfg.Predictor.MonthlyCapUSD = 40
	m2.mu.Unlock()
	snap2, err := m2.fetchPredictorSnapshot(context.Background(), testKey)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap2.Included != nil {
		t.Fatalf("included = %+v, want absent (no monthly window)", snap2.Included)
	}

	// Default cap 0 → no synthesis (display stays pct-only).
	m3 := adapterManager(t, usageResponder(body, http.StatusOK, nil))
	snap3, err := m3.fetchPredictorSnapshot(context.Background(), testKey)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap3.Included != nil {
		t.Fatalf("included = %+v, want absent (cap unset)", snap3.Included)
	}
}

// TestFetchPredictorSnapshotPerKeyCap pins the cap precedence: an explicit
// per-key monthly-cap-usd wins over the predictor global; keys without one
// fall back to the global; keys with neither synthesize nothing.
func TestFetchPredictorSnapshotPerKeyCap(t *testing.T) {
	body := `{"usage":{"monthly":{"status":"ok","percent":25,"resetsAt":"2026-12-01T00:00:00Z"}}}`
	m := adapterManager(t, usageResponder(body, http.StatusOK, nil))
	m.mu.Lock()
	m.cfg.Predictor.MonthlyCapUSD = 40
	m.cfg.APIKeys = []config.APIKey{
		{Value: testKey, MonthlyCapUSD: 10},
		{Value: "k-two", MonthlyCapUSD: 0},
	}
	m.mu.Unlock()

	snap, err := m.fetchPredictorSnapshot(context.Background(), testKey)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Included == nil || snap.Included.Cap != 10 || snap.Included.Remaining != 7.5 {
		t.Fatalf("included = %+v, want remaining 7.5 of cap 10 (per-key override)", snap.Included)
	}

	other, err := m.fetchPredictorSnapshot(context.Background(), "k-two")
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if other.Included == nil || other.Included.Cap != 40 || other.Included.Remaining != 30 {
		t.Fatalf("included = %+v, want remaining 30 of cap 40 (global fallback)", other.Included)
	}

	// A key absent from config has no per-key override, so it uses the
	// global fallback too — the rule has no membership exceptions.
	unknown, err := m.fetchPredictorSnapshot(context.Background(), "k-three")
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if unknown.Included == nil || unknown.Included.Cap != 40 || unknown.Included.Remaining != 30 {
		t.Fatalf("included = %+v, want global fallback (cap 40, remaining 30)", unknown.Included)
	}
}

// TestFetchPredictorSnapshotUsesConfigName pins the label chain: the config
// `name` reaches the snapshot (and through it the store's label record and
// the page), the digest placeholder only for unnamed entries.
func TestFetchPredictorSnapshotUsesConfigName(t *testing.T) {
	m := adapterManager(t, usageResponder(`{"usage":{"rolling":{"percent":10}}}`, http.StatusOK, nil))
	m.mu.Lock()
	m.cfg.APIKeys = []config.APIKey{{Value: testKey, Name: "Personal"}, {Value: "k-two"}}
	m.mu.Unlock()
	snap, err := m.fetchPredictorSnapshot(context.Background(), testKey)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Label != "Personal" {
		t.Fatalf("label = %q, want the config name", snap.Label)
	}
	other, err := m.fetchPredictorSnapshot(context.Background(), "k-two")
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if _, fallback := quotaIdentity("k-two"); other.Label != fallback {
		t.Fatalf("label = %q, want the digest placeholder %q", other.Label, fallback)
	}
}
