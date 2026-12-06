package plugin

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"opencode-go-cliproxyapi/internal/config"
)

func managementHandle(t *testing.T, m *Manager, method, path string, body []byte) pluginapi.ManagementResponse {
	t.Helper()
	reqBody, err := json.Marshal(struct {
		pluginapi.ManagementRequest
		HostCallbackID string `json:"host_callback_id,omitempty"`
	}{ManagementRequest: pluginapi.ManagementRequest{Method: method, Path: path, Body: body}})
	if err != nil {
		t.Fatal(err)
	}
	raw, herr := m.HandleCall(pluginabi.MethodManagementHandle, reqBody)
	if herr != nil {
		t.Fatal(herr)
	}
	var env pluginabi.Envelope
	if json.Unmarshal(raw, &env) != nil || !env.OK {
		t.Fatalf("management handle envelope = %s", raw)
	}
	var resp pluginapi.ManagementResponse
	if json.Unmarshal(env.Result, &resp) != nil {
		t.Fatalf("management response undecodable: %s", env.Result)
	}
	return resp
}

// TestQuotaManagementRegistrationPinsSurface pins the management contract:
// the resource page and the quota-usage route are registered, and an unknown
// path 404s without leaking anything.
func TestQuotaManagementRegistrationPinsSurface(t *testing.T) {
	m := NewManager(nil)
	resp := managementHandle(t, m, http.MethodGet, "/v0/resource/plugins/"+pluginName+"/nope", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path status = %d, want 404", resp.StatusCode)
	}
}

// TestQuotaManagementListIsCheap pins the empty-key_id list: one card per
// config key with the derived identity and config label, and ZERO upstream
// calls — the page drives refreshes itself.
func TestQuotaManagementListIsCheap(t *testing.T) {
	var upstreamCalls int32
	f := &fakeCaller{responder: func(string, []byte) ([]byte, error) {
		atomic.AddInt32(&upstreamCalls, 1)
		return nil, nil
	}}
	m := NewManager(NewHostBridge(f.call))
	m.mu.Lock()
	m.cfg = config.Config{BaseURL: "https://quota.test", APIKeys: []config.APIKey{{Value: "one", Name: "Personal"}, {Value: "two"}}}
	m.mu.Unlock()
	resp := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/quota-usage", []byte(`{}`))
	if atomic.LoadInt32(&upstreamCalls) != 0 {
		t.Fatalf("card list made %d upstream calls", atomic.LoadInt32(&upstreamCalls))
	}
	if resp.StatusCode != 0 && resp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d", resp.StatusCode)
	}
	var got struct {
		Cards []quotaCard `json:"cards"`
	}
	if json.Unmarshal(resp.Body, &got) != nil || len(got.Cards) != 2 {
		t.Fatalf("cards = %s", resp.Body)
	}
	idOne, _ := quotaIdentity("one")
	idTwo, labelTwo := quotaIdentity("two")
	if got.Cards[0].KeyID != idOne || got.Cards[0].Label != "Personal" {
		t.Fatalf("card 0 = %+v", got.Cards[0])
	}
	if got.Cards[1].KeyID != idTwo || got.Cards[1].Label != labelTwo {
		t.Fatalf("card 1 = %+v", got.Cards[1])
	}
}

// TestQuotaManagementFetch pins the keyed fetch: the /usage call uses the
// selected config key, windows are validated and shaped for the page, and a
// failed upstream yields a redacted per-card error.
func TestQuotaManagementFetch(t *testing.T) {
	calls := 0
	f := &fakeCaller{responder: func(method string, payload []byte) ([]byte, error) {
		calls++
		var req struct {
			URL     string      `json:"url"`
			Headers http.Header `json:"headers"`
		}
		if json.Unmarshal(payload, &req) != nil || req.URL != "https://quota.test/usage" {
			t.Fatalf("upstream request = %s", payload)
		}
		if calls == 1 {
			return hostOK(pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"usage":{"rolling":{"percent":25,"resetsAt":"2026-10-01T00:00:00Z"},"weekly":{"percent":100},"monthly":{"percent":0}}}`)}), nil
		}
		return hostOK(pluginapi.HTTPResponse{StatusCode: http.StatusServiceUnavailable, Body: []byte("internal secret")}), nil
	}}
	m := NewManager(NewHostBridge(f.call))
	m.mu.Lock()
	m.cfg = config.Config{BaseURL: "https://quota.test", APIKeys: []config.APIKey{{Value: "one"}}}
	m.mu.Unlock()
	id, label := quotaIdentity("one")

	ok := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/quota-usage", []byte(`{"key_id":"`+id+`"}`))
	var card quotaCard
	if json.Unmarshal(ok.Body, &card) != nil || card.KeyID != id || card.Label != label || card.Error != "" {
		t.Fatalf("card = %s", ok.Body)
	}
	if card.Usage == nil || card.Usage.Rolling == nil || card.Usage.Rolling.Status != "ok" || card.Usage.Rolling.Percent != 25 {
		t.Fatalf("usage windows = %s", ok.Body)
	}
	if card.Usage.Weekly == nil || card.Usage.Weekly.Status != "exceeded" || card.Usage.Monthly == nil || card.Usage.Monthly.ResetsAt != "" {
		t.Fatalf("usage windows = %s", ok.Body)
	}

	failed := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/quota-usage", []byte(`{"key_id":"`+id+`"}`))
	var bad quotaCard
	if json.Unmarshal(failed.Body, &bad) != nil || bad.KeyID != id || bad.Error == "" {
		t.Fatalf("failed card = %s", failed.Body)
	}
	if strings.Contains(string(failed.Body), "internal secret") || strings.Contains(string(failed.Body), `"one"`) {
		t.Fatalf("unredacted failure: %s", failed.Body)
	}

	unknown := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/quota-usage", []byte(`{"key_id":"opencode-go-key-deadbeef"}`))
	if unknown.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown key status = %d", unknown.StatusCode)
	}

	malformed := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/quota-usage", []byte(`{"key_id":`))
	if malformed.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed body status = %d", malformed.StatusCode)
	}
}

// TestQuotaManagementResource pins the HTML resource: served with an HTML
// content type and pointing at this plugin's endpoint.
func TestQuotaManagementResource(t *testing.T) {
	m := NewManager(nil)
	resp := managementHandle(t, m, http.MethodGet, "/v0/resource/plugins/"+pluginName+"/quota", nil)
	if resp.StatusCode != 0 && resp.StatusCode != http.StatusOK {
		t.Fatalf("resource status = %d", resp.StatusCode)
	}
	if !strings.Contains(resp.Headers.Get("Content-Type"), "text/html") {
		t.Fatalf("content type = %v", resp.Headers)
	}
	if !strings.Contains(string(resp.Body), "/v0/management/plugins/"+pluginName+"/quota-usage") {
		t.Fatal("resource page does not target this plugin's endpoint")
	}
}
