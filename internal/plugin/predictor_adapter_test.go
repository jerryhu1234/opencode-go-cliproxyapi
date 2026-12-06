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
