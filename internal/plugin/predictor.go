// Plugin-side predictor wiring (ported donor §8): engine construction from
// config, lifecycle start/stop. The engine's goroutines all join before
// shutdown proceeds (they hold host-callback in-flight counts), and
// page/API reads never touch the upstream. The provider type key is
// "opencode-go" and the adapter maps the OpenCode /usage surface.
package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"opencode-go-cliproxyapi/internal/config"
	"opencode-go-cliproxyapi/internal/predictor"
)

// predictorStopTimeout bounds the engine join on shutdown/reconfigure. The
// engine's fetch calls ride host-callback in-flight accounting, so this
// must elapse BEFORE bridge.WaitForInFlight in handleShutdown. Package var
// so tests can shrink it.
var predictorStopTimeout = 10 * time.Second

// predictorTypeKey is the provider fleet key in /prediction responses. The
// cross-type page (donor P3b) reads data.by_type.<key> for the self panel.
const predictorTypeKey = "opencode-go"

// buildPredictor constructs the engine for one lifecycle; nil when the
// predictor is disabled or no credentials are configured. OpenCode exposes
// no mailbox surface, so labels come from the config names via the digest
// identity helpers — no local host reads are needed here (donor deviation:
// the email-label seeding has no receiver counterpart).
func (m *Manager) buildPredictor(ctx context.Context, cfg config.Config) *predictor.Engine {
	_ = ctx // kept for donor signature parity; no synchronous host reads
	if !cfg.Predictor.Enabled || len(cfg.APIKeys) == 0 {
		return nil
	}
	dataDir := predictorDataDir(cfg)
	if dataDir != "" {
		// Best-effort early MkdirAll so a bad path is visible in the log
		// at startup instead of at the first flush.
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			m.predictorLog("warn", "predictor: data dir unusable, persistence disabled",
				map[string]any{"dir": dataDir, "error": err.Error()})
			dataDir = ""
		}
	}
	return predictor.NewEngine(predictor.Options{
		Interval:        cfg.Predictor.SampleInterval,
		BudgetPerMinute: cfg.Predictor.BudgetPerMinute,
		History:         cfg.Predictor.History,
		Horizon:         cfg.Predictor.Horizon,
		TypeKey:         predictorTypeKey,
		DataDir:         dataDir,
		Keys:            predictorKeys(cfg),
		Fetch:           m.fetchPredictorSnapshot,
		Log:             m.predictorLog,
	})
}

// predictorLog adapts the host bridge log. Messages and fields are already
// digest-only by predictor convention (donor §10 data-safety boundary).
func (m *Manager) predictorLog(level, msg string, fields map[string]any) {
	if m.bridge == nil {
		return
	}
	_ = m.bridge.Log(level, msg, fields)
}

// swapPredictor installs a new engine (nil allowed) and returns the retired one.
func (m *Manager) swapPredictor(next *predictor.Engine) *predictor.Engine {
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.pred
	m.pred = next
	return old
}

// currentPredictor reads the active engine (nil when disabled or stopped).
func (m *Manager) currentPredictor() *predictor.Engine {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.pred
}

// stopPredictor retires the active engine with a bounded join and a final
// flush (the engine flushes once its loops have all exited).
func (m *Manager) stopPredictor() {
	if old := m.swapPredictor(nil); old != nil {
		old.Stop()
		if !old.WaitStopped(predictorStopTimeout) {
			m.predictorLog("warn", "predictor: engine did not stop within the budget", nil)
		}
	}
}

// predictorRequest is the body of POST .../prediction (donor plan §6):
//   - {} → read-only snapshot (never an upstream call);
//   - {"deadline":"RFC3339"} → adds the deadline evaluation card;
//   - {"refresh":true,"key_id":"..."} → schedules one in-budget re-sample.
type predictorRequest struct {
	Deadline string `json:"deadline,omitempty"`
	Refresh  bool   `json:"refresh,omitempty"`
	KeyID    string `json:"key_id,omitempty"`
}

// predictorPeers returns the configured sibling plugin IDs (donor P3b),
// self-excluded, served on /prediction responses so the page's cross-type
// tab can fall back to an explicit list when plugin-list discovery fails.
func (m *Manager) predictorPeers() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	peers := make([]string, 0, len(m.cfg.Predictor.PeerPlugins))
	for _, id := range m.cfg.Predictor.PeerPlugins {
		if id != pluginName {
			peers = append(peers, id)
		}
	}
	if len(peers) == 0 {
		return nil
	}
	return peers
}

// handlePredictorManagement serves POST /v0/management/plugins/<id>/prediction.
func (m *Manager) handlePredictorManagement(req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	var body predictorRequest
	if len(req.Body) > 0 {
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return pluginapi.ManagementResponse{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":"invalid request"}`)}, nil
		}
	}
	pred := m.currentPredictor()
	if pred == nil {
		return quotaJSON(withPeers(emptyPredictorResponse(time.Now().UTC()), m.predictorPeers()))
	}
	if body.Refresh {
		if !pred.RequestRefresh(body.KeyID) {
			return pluginapi.ManagementResponse{StatusCode: http.StatusNotFound, Body: []byte(`{"error":"unknown key"}`)}, nil
		}
	}
	if body.Deadline != "" {
		dl := parseRFC3339Time(body.Deadline)
		if dl.IsZero() || !dl.After(time.Now()) {
			return pluginapi.ManagementResponse{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":"deadline must be a future RFC3339 timestamp"}`)}, nil
		}
		return quotaJSON(withPeers(pred.Snapshot(&dl), m.predictorPeers()))
	}
	return quotaJSON(withPeers(pred.Snapshot(nil), m.predictorPeers()))
}

// withPeers decorates a snapshot with the configured peer list (donor P3b).
func withPeers(resp predictor.Response, peers []string) predictor.Response {
	resp.Peers = peers
	return resp
}

// emptyPredictorResponse is the disabled-engine shape: no accounts, the
// opencode-go fleet present-but-zeroed so the page renders its empty state.
func emptyPredictorResponse(now time.Time) predictor.Response {
	return predictor.Response{
		GeneratedAt: predictor.FormatTimestamp(now),
		Persistence: &predictor.PersistStatus{State: predictor.PersistOff, Detail: "predictor disabled"},
		Accounts:    []predictor.AccountView{},
		ByType:      map[string]predictor.FleetView{predictorTypeKey: {Projection: []predictor.ProjectionPoint{}}},
	}
}
