package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"opencode-go-cliproxyapi/internal/config"
)

const quotaProviderSecret = "quota-provider-secret-value"

func quotaProviderFixture(t *testing.T) (*Manager, *fakeCaller) {
	t.Helper()
	f := &fakeCaller{responder: func(method string, payload []byte) ([]byte, error) {
		if method != pluginabi.MethodHostHTTPDo {
			t.Fatalf("unexpected host method %s", method)
		}
		var req struct {
			URL     string      `json:"url"`
			Headers http.Header `json:"headers"`
		}
		if json.Unmarshal(payload, &req) != nil || req.URL != "https://quota.test/usage" || req.Headers.Get("Authorization") != "Bearer "+quotaProviderSecret {
			t.Fatalf("upstream request = %s", payload)
		}
		return hostOK(pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"usage":{"rolling":{"percent":25,"resetsAt":"2026-10-01T00:00:00Z"},"weekly":{"percent":100},"monthly":{"percent":0}}}`)}), nil
	}}
	m := NewManager(NewHostBridge(f.call))
	m.cfg = config.Config{BaseURL: "https://quota.test"}
	return m, f
}

// TestQuotaProviderFetchesTrustedStorageByAuthIndex pins the trusted-identity
// chain: when the provider request carries no StorageJSON, the credential is
// resolved from host storage by auth index through the request-scoped host
// callback — never from caller-supplied fields.
func TestQuotaProviderFetchesTrustedStorageByAuthIndex(t *testing.T) {
	m, f := quotaProviderFixture(t)
	f.responder = func(method string, payload []byte) ([]byte, error) {
		if method == pluginabi.MethodHostAuthGet {
			var req struct {
				AuthIndex      string `json:"auth_index"`
				HostCallbackID string `json:"host_callback_id"`
			}
			if json.Unmarshal(payload, &req) != nil || req.AuthIndex != "trusted-index" || req.HostCallbackID != "quota-callback" {
				t.Fatalf("auth get request = %s", payload)
			}
			return hostOK(pluginapi.HostAuthGetResponse{AuthIndex: req.AuthIndex, JSON: json.RawMessage(`{"type":"opencode-go","api_key":"` + quotaProviderSecret + `"}`)}), nil
		}
		if method == pluginabi.MethodHostHTTPDo {
			var wire map[string]any
			if json.Unmarshal(payload, &wire) != nil || wire["host_callback_id"] != "quota-callback" {
				t.Fatalf("upstream request host_callback_id = %v", wire["host_callback_id"])
			}
		}
		return quotaProviderFixtureResponder(t)(method, payload)
	}
	p := newQuotaProvider(m, "quota-callback")
	got, err := p.FetchQuota(context.Background(), pluginapi.QuotaFetchRequest{Provider: ProviderID, AuthIndex: "trusted-index"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Groups) != 1 || len(got.Groups[0].Buckets) != 3 {
		t.Fatalf("buckets = %+v", got)
	}
}

func quotaProviderFixtureResponder(t *testing.T) func(string, []byte) ([]byte, error) {
	t.Helper()
	return func(method string, payload []byte) ([]byte, error) {
		var req struct {
			URL     string      `json:"url"`
			Headers http.Header `json:"headers"`
		}
		if json.Unmarshal(payload, &req) != nil || req.URL != "https://quota.test/usage" || req.Headers.Get("Authorization") != "Bearer "+quotaProviderSecret {
			t.Fatalf("upstream request = %s", payload)
		}
		return hostOK(pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"usage":{"rolling":{"percent":25,"resetsAt":"2026-10-01T00:00:00Z"},"weekly":{"percent":100},"monthly":{"percent":0}}}`)}), nil
	}
}

// TestQuotaProviderValidationUnknownsAndReset pins credential validation: a
// request that fails validation must never reach the upstream, and reset
// stays unsupported without side effects.
func TestQuotaProviderValidationUnknownsAndReset(t *testing.T) {
	m, f := quotaProviderFixture(t)
	p := newQuotaProvider(m, "quota-callback")
	for name, req := range map[string]pluginapi.QuotaFetchRequest{
		"provider mismatch": {Provider: "other", Attributes: map[string]string{"api_key": quotaProviderSecret}, StorageJSON: []byte(`{"type":"opencode-go","api_key":"` + quotaProviderSecret + `"}`)},
		"malformed storage": {Provider: ProviderID, StorageJSON: []byte(`{"api_key":`)},
		"other type":        {Provider: ProviderID, Attributes: map[string]string{"api_key": quotaProviderSecret}, StorageJSON: []byte(`{"type":"other","api_key":"` + quotaProviderSecret + `"}`)},
		"other provider":    {Provider: ProviderID, Attributes: map[string]string{"api_key": quotaProviderSecret}, StorageJSON: []byte(`{"provider":"other","api_key":"` + quotaProviderSecret + `"}`)},
		"missing identity":  {Provider: ProviderID, StorageJSON: []byte(`{"api_key":"` + quotaProviderSecret + `"}`)},
		"conflicting IDs":   {Provider: ProviderID, Attributes: map[string]string{"api_key": quotaProviderSecret}, StorageJSON: []byte(`{"type":"opencode-go","provider":"other","api_key":"` + quotaProviderSecret + `"}`)},
		"key conflict":      {Provider: ProviderID, Attributes: map[string]string{"api_key": quotaProviderSecret}, StorageJSON: []byte(`{"type":"opencode-go","api_key":"different-secret"}`)},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := p.FetchQuota(context.Background(), req); err == nil || strings.Contains(err.Error(), quotaProviderSecret) {
				t.Fatalf("error = %v", err)
			}
		})
	}
	if got := len(f.callsOf(pluginabi.MethodHostHTTPDo)); got != 0 {
		t.Fatalf("invalid credentials made HTTP calls: %d", got)
	}
	if _, err := p.ResetQuota(context.Background(), pluginapi.QuotaResetRequest{Provider: ProviderID, Attributes: map[string]string{"api_key": quotaProviderSecret}}); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("reset error = %v", err)
	}
	if after := len(f.callsOf(pluginabi.MethodHostHTTPDo)); after != 0 {
		t.Fatalf("reset made HTTP calls: %d", after)
	}
}

// TestQuotaProviderAuthGetUnavailable pins that a failed or empty host.auth.get
// surfaces as a redacted "storage unavailable" error, never a blank credential.
func TestQuotaProviderAuthGetUnavailable(t *testing.T) {
	for name, responder := range map[string]func(string, []byte) ([]byte, error){
		"host failure": func(string, []byte) ([]byte, error) { return hostErr("failure", "auth get rejected"), nil },
		"empty result": func(string, []byte) ([]byte, error) { return hostOK(pluginapi.HostAuthGetResponse{}), nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeCaller{responder: responder}
			m := NewManager(NewHostBridge(f.call))
			m.cfg = config.Config{BaseURL: "https://quota.test"}
			_, err := newQuotaProvider(m, "cb").FetchQuota(context.Background(), pluginapi.QuotaFetchRequest{Provider: ProviderID, AuthIndex: "idx", StorageJSON: nil, Attributes: map[string]string{"api_key": quotaProviderSecret}})
			if err == nil || !strings.Contains(err.Error(), "storage is unavailable") || strings.Contains(err.Error(), quotaProviderSecret) {
				t.Fatalf("err = %v", err)
			}
			if got := len(f.callsOf(pluginabi.MethodHostHTTPDo)); got != 0 {
				t.Fatalf("unavailable storage made HTTP calls: %d", got)
			}
		})
	}
}
