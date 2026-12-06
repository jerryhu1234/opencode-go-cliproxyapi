package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// quotaProvider implements pluginapi.QuotaProvider on top of the manager's
// upstream fetch: credential resolution is the trusted-identity chain —
// StorageJSON supplied by CPA, else the persisted host storage for the
// requested auth index — and the upstream call always uses the selected key.
type quotaProvider struct {
	manager        *Manager
	hostCallbackID string
}

var _ pluginapi.QuotaProvider = quotaProvider{}

func newQuotaProvider(manager *Manager, hostCallbackID string) quotaProvider {
	return quotaProvider{manager: manager, hostCallbackID: hostCallbackID}
}

func (quotaProvider) Identifier() string { return ProviderID }

func (quotaProvider) DescribeQuota(context.Context, pluginapi.QuotaDescribeRequest) (pluginapi.QuotaDescribeResponse, error) {
	return pluginapi.QuotaDescribeResponse{
		SupportedProviders: []string{ProviderID},
		DisplayName:        "OpenCode Go",
		SupportsReset:      false,
	}, nil
}

func (p quotaProvider) FetchQuota(ctx context.Context, req pluginapi.QuotaFetchRequest) (pluginapi.QuotaFetchResponse, error) {
	if strings.TrimSpace(req.Provider) != ProviderID {
		return pluginapi.QuotaFetchResponse{}, fmt.Errorf("quota credential is not owned by opencode-go")
	}
	if p.manager == nil {
		return pluginapi.QuotaFetchResponse{}, fmt.Errorf("quota provider unavailable")
	}
	bridge := p.manager.bridge.withHostCallbackID(p.hostCallbackID)
	storageJSON := req.StorageJSON
	if len(storageJSON) == 0 && strings.TrimSpace(req.AuthIndex) != "" && bridge != nil {
		resolved, err := bridge.AuthGet(ctx, req.AuthIndex)
		if err != nil {
			return pluginapi.QuotaFetchResponse{}, fmt.Errorf("opencode-go quota credential storage is unavailable")
		}
		storageJSON = resolved
	}
	var key string
	if len(storageJSON) > 0 {
		var err error
		if key, err = quotaCredential(req.Attributes, storageJSON); err != nil {
			return pluginapi.QuotaFetchResponse{}, err
		}
	} else {
		// No persisted storage supplied or resolvable: fall back to the
		// selected credential attribute (the host-managed selection), the
		// pre-chain behavior kept for backward compatibility.
		key = strings.TrimSpace(req.Attributes["api_key"])
		if key == "" {
			return pluginapi.QuotaFetchResponse{}, fmt.Errorf("opencode-go quota credential storage is unavailable")
		}
	}
	return p.manager.fetchQuotaUpstream(ctx, bridge, key)
}

func (quotaProvider) ResetQuota(context.Context, pluginapi.QuotaResetRequest) (pluginapi.QuotaResetResponse, error) {
	return pluginapi.QuotaResetResponse{}, fmt.Errorf("opencode-go quota reset is unsupported")
}

func quotaCredential(attributes map[string]string, storageJSON []byte) (string, error) {
	var stored struct {
		Type     string `json:"type"`
		Provider string `json:"provider"`
		APIKey   string `json:"api_key"`
	}
	if len(storageJSON) == 0 || json.Unmarshal(storageJSON, &stored) != nil {
		return "", fmt.Errorf("opencode-go quota credential storage is invalid")
	}
	typeID := strings.TrimSpace(stored.Type)
	providerID := strings.TrimSpace(stored.Provider)
	if (typeID != "" && typeID != ProviderID) || (providerID != "" && providerID != ProviderID) ||
		(typeID == "" && providerID == "") {
		return "", fmt.Errorf("quota credential is not owned by opencode-go")
	}
	key := strings.TrimSpace(stored.APIKey)
	if key == "" {
		return "", fmt.Errorf("opencode-go quota credential has no api key")
	}
	if attributeKey := strings.TrimSpace(attributes["api_key"]); attributeKey != "" && attributeKey != key {
		return "", fmt.Errorf("opencode-go quota credential is inconsistent")
	}
	return key, nil
}
