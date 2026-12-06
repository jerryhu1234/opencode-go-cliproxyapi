package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"opencode-go-cliproxyapi/internal/config"
	"opencode-go-cliproxyapi/internal/predictor"
)

// predictorKeys converts config credentials into engine refs (digest
// identity — the raw key travels only inside Fetch calls).
func predictorKeys(cfg config.Config) []predictor.KeyRef {
	refs := make([]predictor.KeyRef, 0, len(cfg.APIKeys))
	for _, k := range cfg.APIKeys {
		id, label := quotaIdentity(k.Value)
		if k.Name != "" {
			label = k.Name
		}
		refs = append(refs, predictor.KeyRef{ID: id, Label: label, Key: k.Value})
	}
	return refs
}

// predictorDataDir resolves the persistence root: "off" disables
// persistence, "" auto-resolves under the user home, explicit path passes
// through. Auto-resolution failure degrades to memory-only with a warn
// (donor D1: persistence is default-on but never blocks the plugin over a
// filesystem matter).
func predictorDataDir(cfg config.Config) string {
	switch {
	case cfg.Predictor.DataDir == config.PredictorDataDirOff:
		return ""
	case cfg.Predictor.DataDir != "":
		return cfg.Predictor.DataDir
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, config.DefaultPredictorDataDirSuffix)
}

// retryAfterFloor keeps a missing or misreported Retry-After meaningful: the
// usage surface is interactive-grade, so a minute of cooling down is a sane
// worst-case wait.
const retryAfterFloor = 60 * time.Second

// retryAfterSeconds parses the Retry-After header (delta-seconds form) with
// a 60s floor and a 1h ceiling so an upstream bug cannot stall sampling.
func retryAfterSeconds(h http.Header) time.Duration {
	if h == nil {
		return retryAfterFloor
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	secs, err := strconv.Atoi(raw)
	if err != nil || secs <= 0 {
		return retryAfterFloor
	}
	if secs > 3600 {
		secs = 3600
	}
	return time.Duration(secs) * time.Second
}

// fetchPredictorSnapshot observes one credential's usage state (predictor
// FetchFn): the rolling/weekly/monthly percent windows come from the /usage
// endpoint with the same 20s-bounded request shape the quota path uses.
// OpenCode exposes no billing surface, so Included/PurchasedUSD stay absent
// and Hours stays empty — the model runs flat-rate, the percent windows
// gate, and the fleet's USD aggregation surfaces stay inert (donor parity).
//
// Mapping (design §core-adaptation; the upstream percent is USED, the
// predictor's meter is REMAINING):
//   - Rolling/Weekly/Monthly: RemainingPercent = 100 − used%, clamped to
//     [0,100] (a used>100 quirk maps to 0); ResetsAt from the upstream
//     instant, zero when omitted; a window the upstream omits maps to nil —
//     absent beats a fabricated window.
//   - The upstream status string (ok / rate-limited) is NOT carried: the
//     donor PctWindow has no status field and a used% of 100 already
//     encodes the rate-limited state; adding a field would be a second
//     engine deviation for data the percent already carries.
func (m *Manager) fetchPredictorSnapshot(ctx context.Context, key string) (predictor.AccountSnapshot, error) {
	if m.bridge == nil {
		return predictor.AccountSnapshot{}, fmt.Errorf("account bridge unavailable")
	}
	m.mu.RLock()
	baseURL, timeout := m.cfg.BaseURL, m.cfg.RequestTimeout
	monthlyCap := m.cfg.Predictor.MonthlyCapUSD
	label := ""
	for _, k := range m.cfg.APIKeys {
		if k.Value != key {
			continue
		}
		if k.MonthlyCapUSD > 0 {
			monthlyCap = k.MonthlyCapUSD
		}
		if k.Name != "" {
			label = k.Name
		}
		break
	}
	m.mu.RUnlock()
	if timeout <= 0 || timeout > 20*time.Second {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, errDo := m.bridge.Do(ctx, pluginapi.HTTPRequest{
		Method: http.MethodGet,
		URL:    strings.TrimRight(baseURL, "/") + "/usage",
		Headers: http.Header{
			"Authorization": []string{"Bearer " + key},
			"Accept":        []string{"application/json"},
		},
	})
	if errDo != nil {
		return predictor.AccountSnapshot{}, fmt.Errorf("account request failed")
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return predictor.AccountSnapshot{}, predictor.RetryAfter(
			fmt.Errorf("account request rejected (%d)", resp.StatusCode),
			retryAfterSeconds(resp.Headers),
		)
	}
	if resp.StatusCode != http.StatusOK {
		return predictor.AccountSnapshot{}, fmt.Errorf("account request rejected (%d)", resp.StatusCode)
	}
	return usageToSnapshot(key, label, time.Now().UTC(), resp.Body, monthlyCap)
}

// usageToSnapshot maps the /usage body into an AccountSnapshot, keyed by
// digest identity; undecodable or non-JSON bodies fail redacted.
//
// The label is the config `name` when the entry sets one (donor parity:
// the donor recorded the resolved mailbox the same way), else the digest
// placeholder — the store's label record then matches what the page shows.
//
// When a monthly cap resolves (>0), the monthly percent window synthesizes
// an Included USD window (Remaining = remaining% × cap): OpenCode Go meters
// usage by request weight across the 5h/weekly/monthly windows against one
// monthly budget, so remaining% × budget is the account's remaining monthly
// allowance in display dollars. The cap is per-key monthly-cap-usd when the
// config entry sets one, else the predictor global monthly-cap-usd; 0 means
// no synthesis (display stays pct-only). This activates the engine's
// donor-parity USD fleet aggregates; the pct windows still gate. Absent
// monthly → no synthesis (absent beats fabricated).
func usageToSnapshot(key, label string, at time.Time, body []byte, monthlyCapUSD float64) (predictor.AccountSnapshot, error) {
	id, fallback := quotaIdentity(key)
	if label == "" {
		label = fallback
	}
	snap := predictor.AccountSnapshot{KeyID: id, Label: label, At: at, PurchasedUSD: -1}
	var decoded struct {
		Usage map[string]usageWindow `json:"usage"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return predictor.AccountSnapshot{}, fmt.Errorf("account usage response invalid")
	}
	snap.Rolling = pctWindowFromUsage(decoded.Usage["rolling"])
	snap.Weekly = pctWindowFromUsage(decoded.Usage["weekly"])
	snap.Monthly = pctWindowFromUsage(decoded.Usage["monthly"])
	if monthlyCapUSD > 0 && snap.Monthly != nil {
		snap.Included = &predictor.USDWindow{
			Remaining: snap.Monthly.RemainingPercent / 100 * monthlyCapUSD,
			Cap:       monthlyCapUSD,
			ResetsAt:  snap.Monthly.ResetsAt,
		}
	}
	return snap, nil
}

// usageWindow is one /usage meter as documented: percent is used 0..100,
// resetsAt is ISO 8601, status is ok or rate-limited.
type usageWindow struct {
	Status   string  `json:"status"`
	Percent  float64 `json:"percent"`
	ResetsAt string  `json:"resetsAt"`
}

// pctWindowFromUsage converts one usage meter into the predictor's percent
// meter; a missing meter maps to nil (absent beats fabricated).
func pctWindowFromUsage(w usageWindow) *predictor.PctWindow {
	if w.Percent == 0 && w.ResetsAt == "" && w.Status == "" {
		return nil
	}
	remaining := 100 - w.Percent
	if remaining < 0 {
		remaining = 0
	}
	if remaining > 100 {
		remaining = 100
	}
	out := predictor.PctWindow{RemainingPercent: remaining}
	if reset := parseRFC3339Time(w.ResetsAt); !reset.IsZero() {
		out.ResetsAt = reset
	}
	return &out
}

// parseRFC3339Time converts an upstream ISO instant to UTC; zero when
// unparseable (the predictor treats a zero reset as "no reset bound").
func parseRFC3339Time(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05Z",
		"2006-01-02T15:04:05",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}
