package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"opencode-go-cliproxyapi/internal/config"
	"opencode-go-cliproxyapi/internal/resources"
)

// quotaWindow is one percent window as the page consumes it; status is
// derived here so the UI never has to interpret raw readings.
type quotaWindow struct {
	Percent  float64 `json:"percent"`
	ResetsAt string  `json:"resets_at,omitempty"`
	Status   string  `json:"status"`
}

// quotaUsage carries the card's windows; absent windows are omitted so the
// page renders "Not refreshed" placeholders.
type quotaUsage struct {
	Rolling *quotaWindow `json:"rolling,omitempty"`
	Weekly  *quotaWindow `json:"weekly,omitempty"`
	Monthly *quotaWindow `json:"monthly,omitempty"`
}

// quotaCard is one credential's management payload. The key itself never
// appears: KeyID is the credential hash and Error is static text.
type quotaCard struct {
	KeyID string      `json:"key_id"`
	Label string      `json:"label"`
	Usage *quotaUsage `json:"usage,omitempty"`
	Error string      `json:"error,omitempty"`
}

type quotaRequest struct {
	KeyID string `json:"key_id"`
}

type quotaList struct {
	Cards []quotaCard `json:"cards"`
}

// quotaIdentity derives the card identity from the credential value: the id
// matches the materialized auth record id (opencode-go-key-<hash>), so page
// entries line up with the host's auth file list; the label is a static
// hash prefix and never carries the key itself.
func authKeyHash(key string) string {
	digest := sha256.Sum256([]byte(key))
	return hex.EncodeToString(digest[:])
}

func authRecordIDFromHash(hash string) string { return ProviderID + "-key-" + hash }

func quotaIdentity(key string) (id, label string) {
	hash := authKeyHash(key)
	return authRecordIDFromHash(hash), "OpenCode Go credential " + hash[:12]
}

func quotaJSON(v any) (pluginapi.ManagementResponse, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return pluginapi.ManagementResponse{}, fmt.Errorf("quota response encoding failed")
	}
	return pluginapi.ManagementResponse{Headers: http.Header{"Content-Type": []string{"application/json"}}, Body: body}, nil
}

// HandleManagement serves the quota page resource and the quota-usage data
// route. The list path is deliberately cheap (no upstream calls; the page
// drives its own per-card refreshes), the keyed path reuses the /usage fetch
// with its 20s cap, and one card's failure never blanks the page.
func (m *Manager) HandleManagement(ctx context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	if req.Method == http.MethodGet && req.Path == "/v0/resource/plugins/"+pluginName+"/quota" {
		return pluginapi.ManagementResponse{Headers: http.Header{"Content-Type": []string{"text/html; charset=utf-8"}}, Body: []byte(resources.QuotaPage)}, nil
	}
	if req.Method == http.MethodGet && req.Path == "/v0/resource/plugins/"+pluginName+"/prediction" {
		return pluginapi.ManagementResponse{Headers: http.Header{"Content-Type": []string{"text/html; charset=utf-8"}}, Body: []byte(resources.PredictionPage)}, nil
	}
	if req.Method == http.MethodPost && req.Path == "/v0/management/plugins/"+pluginName+"/prediction" {
		return m.handlePredictorManagement(req)
	}
	if req.Method != http.MethodPost || req.Path != "/v0/management/plugins/"+pluginName+"/quota-usage" {
		return pluginapi.ManagementResponse{StatusCode: http.StatusNotFound, Body: []byte(`{"error":"not found"}`)}, nil
	}
	var body quotaRequest
	if len(req.Body) > 0 {
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return pluginapi.ManagementResponse{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":"invalid request"}`)}, nil
		}
	}
	m.mu.RLock()
	keys := append([]config.APIKey(nil), m.cfg.APIKeys...)
	m.mu.RUnlock()
	if body.KeyID == "" {
		cards := make([]quotaCard, 0, len(keys))
		for _, key := range keys {
			id, label := quotaIdentity(key.Value)
			if key.Name != "" {
				label = key.Name
			}
			cards = append(cards, quotaCard{KeyID: id, Label: label})
		}
		return quotaJSON(quotaList{Cards: cards})
	}
	for _, key := range keys {
		id, label := quotaIdentity(key.Value)
		if id != body.KeyID {
			continue
		}
		if key.Name != "" {
			label = key.Name
		}
		resp, err := m.fetchQuotaUpstream(ctx, m.bridge, key.Value)
		if err != nil {
			// One unreachable or malformed upstream answer must not blank
			// the page: the card carries the (static) failure text so the
			// others still render, and the hash stays as the fallback label.
			return quotaJSON(quotaCard{KeyID: id, Label: label, Error: err.Error()})
		}
		return quotaJSON(quotaCard{KeyID: id, Label: label, Usage: cardUsage(resp)})
	}
	return pluginapi.ManagementResponse{StatusCode: http.StatusNotFound, Body: []byte(`{"error":"unknown quota key"}`)}, nil
}

// registerManagement advertises the management surface: one data route and
// one page resource. The host prefixes both with its own base paths, so the
// plugin only declares the suffixes.
func (m *Manager) registerManagement(request []byte) ([]byte, error) {
	var req struct {
		Plugin           pluginapi.Metadata `json:"Plugin"`
		BasePath         string             `json:"BasePath"`
		ResourceBasePath string             `json:"ResourceBasePath"`
	}
	if err := json.Unmarshal(request, &req); err != nil {
		return ErrEnvelope("invalid_request", "malformed management registration request body"), nil
	}
	return okEnvelope(struct {
		Routes []struct {
			Method string `json:"method"`
			Path   string `json:"path"`
		} `json:"routes"`
		Resources []struct {
			Path        string `json:"path"`
			Menu        string `json:"menu"`
			Description string `json:"description"`
		} `json:"resources"`
	}{
		Routes: []struct {
			Method string `json:"method"`
			Path   string `json:"path"`
		}{
			{Method: "POST", Path: "/plugins/" + pluginName + "/quota-usage"},
			{Method: "POST", Path: "/plugins/" + pluginName + "/prediction"},
		},
		Resources: []struct {
			Path        string `json:"path"`
			Menu        string `json:"menu"`
			Description string `json:"description"`
		}{
			{Path: "/quota", Menu: "OpenCode Go Quota", Description: "View OpenCode Go quota windows."},
			{Path: "/prediction", Menu: "OpenCode Go Usage Prediction", Description: "View OpenCode Go usage predictions."},
		},
	}), nil
}

// handleManagement unwraps the host's management RPC envelope and forwards
// the request into HandleManagement; transport failures surface as a
// management_failure envelope, never as raw error text from upstream.
func (m *Manager) handleManagement(request []byte) ([]byte, error) {
	var req struct {
		pluginapi.ManagementRequest
		HostCallbackID string `json:"host_callback_id,omitempty"`
	}
	if err := json.Unmarshal(request, &req); err != nil {
		return ErrEnvelope("invalid_request", "malformed management request body"), nil
	}
	resp, err := m.HandleManagement(context.Background(), req.ManagementRequest)
	if err != nil {
		return ErrEnvelope("management_failure", err.Error()), nil
	}
	return okEnvelope(resp), nil
}

// cardUsage reshapes the normalized host-facing quota response into the
// page's windows; percent is recovered from the remaining fraction (rounded
// to a micro-percent to undo float noise) and status is derived.
func cardUsage(resp pluginapi.QuotaFetchResponse) *quotaUsage {
	usage := &quotaUsage{}
	for _, group := range resp.Groups {
		for _, bucket := range group.Buckets {
			percent := math.Round((1-bucket.RemainingFraction)*100*1e6) / 1e6
			window := &quotaWindow{Percent: percent, ResetsAt: bucket.ResetTime}
			if percent >= 100 {
				window.Status = "exceeded"
			} else {
				window.Status = "ok"
			}
			switch bucket.Window {
			case "rolling":
				usage.Rolling = window
			case "weekly":
				usage.Weekly = window
			case "monthly":
				usage.Monthly = window
			}
		}
	}
	return usage
}
