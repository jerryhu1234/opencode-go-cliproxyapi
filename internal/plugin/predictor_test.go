package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"opencode-go-cliproxyapi/internal/predictor"
)

// blockedUsageResponder answers the /usage fetch by parking until release
// (holding a host-callback in-flight count); every other method passes
// through to hostOK so lifecycle bookkeeping works.
func blockedUsageResponder(release chan struct{}, started chan<- struct{}) func(string, []byte) ([]byte, error) {
	return func(method string, payload []byte) ([]byte, error) {
		if method == pluginabi.MethodHostHTTPDo {
			var wire struct {
				URL string `json:"url"`
			}
			if json.Unmarshal(payload, &wire) == nil && strings.HasSuffix(wire.URL, "/usage") {
				if started != nil {
					close(started)
				}
				<-release
				return hostOK(pluginapi.HTTPResponse{
					StatusCode: 200,
					Body:       []byte(`{"usage":{"rolling":{"status":"ok","percent":10}}}`),
				}), nil
			}
		}
		return hostOK(map[string]any{}), nil
	}
}

// TestPredictorEngineInstallsOnRegister pins the D1 wiring shape: the
// engine installs and starts on register when enabled (unless persistence
// would touch the developer's real home dir — tests pin data-dir off), and
// stays nil when explicitly disabled.
func TestPredictorEngineInstallsOnRegister(t *testing.T) {
	m := adapterManager(t, usageResponder(`{"usage":{}}`, 200, nil))

	if _, err := m.HandleCall(pluginabi.MethodPluginRegister, lifecycleRequestBody(testValidYAML+"predictor:\n  enabled: false\n")); err != nil {
		t.Fatal(err)
	}
	if m.currentPredictor() != nil {
		t.Fatal("engine must be nil when disabled")
	}
	if _, err := m.HandleCall(pluginabi.MethodPluginShutdown, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}

	if _, err := m.HandleCall(pluginabi.MethodPluginRegister, lifecycleRequestBody(testValidYAML+"predictor:\n  data-dir: off\n")); err != nil {
		t.Fatal(err)
	}
	pred := m.currentPredictor()
	if pred == nil {
		t.Fatal("engine missing when enabled by default")
	}
	// Upstream silence is the hermetic guarantee: the first sample waits a
	// full interval (default 10m), far beyond any test lifetime.
	resp, err := m.HandleCall(pluginabi.MethodPluginShutdown, []byte(`{}`))
	if err != nil || len(resp) == 0 {
		t.Fatalf("shutdown: %v", err)
	}
	if m.currentPredictor() != nil {
		t.Fatal("engine must be cleared by shutdown")
	}
}

// TestShutdownStopsPredictorBeforeBridgeDrain pins the shutdown-order
// guarantee: a predictor fetch parked inside the host callback must not
// stall the shutdown — the engine's bounded join completes first (its loops
// exit via ctx cancellation) and the drain then waits out the parked
// callback. If the engine join were unbounded (or ran after the drain),
// shutdown would block on the engine instead of proceeding.
func TestShutdownStopsPredictorBeforeBridgeDrain(t *testing.T) {
	oldStop, oldDrain := predictorStopTimeout, shutdownDrainTimeout
	predictorStopTimeout, shutdownDrainTimeout = 300*time.Millisecond, 5*time.Second
	defer func() { predictorStopTimeout, shutdownDrainTimeout = oldStop, oldDrain }()

	release := make(chan struct{})
	started := make(chan struct{})
	m := adapterManager(t, blockedUsageResponder(release, started))

	if _, err := m.HandleCall(pluginabi.MethodPluginRegister, lifecycleRequestBody(testValidYAML+"predictor:\n  data-dir: off\n")); err != nil {
		t.Fatal(err)
	}
	pred := m.currentPredictor()
	if pred == nil {
		t.Fatal("engine missing")
	}
	id, _ := quotaIdentity(testKey)
	if !pred.RequestRefresh(id) {
		t.Fatal("refresh rejected for the configured key")
	}
	select {
	case <-started:
	// The engine drips its call budget at minute/budget cadence (7.5s at the
	// default budget), so the first manual-refresh fetch lands after the
	// next refill tick.
	case <-time.After(20 * time.Second):
		t.Fatal("fetch never reached the host callback")
	}

	done := make(chan error, 1)
	go func() {
		_, err := m.HandleCall(pluginabi.MethodPluginShutdown, []byte(`{}`))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown stalled on the parked predictor fetch")
	}
	if m.currentPredictor() != nil {
		t.Fatal("engine must be cleared by shutdown")
	}
	close(release) // let the parked callback goroutine exit
}

// TestPersistedSamplesCarryNoRawKey pins the data-safety boundary: the
// ndjson sample file carries digest identities only — the raw credential
// never reaches persistence.
func TestPersistedSamplesCarryNoRawKey(t *testing.T) {
	dir := t.TempDir()
	m := adapterManager(t, usageResponder(
		`{"usage":{"rolling":{"status":"ok","percent":30,"resetsAt":"2026-12-06T15:00:00Z"}}}`,
		200, nil))

	if _, err := m.HandleCall(pluginabi.MethodPluginRegister,
		lifecycleRequestBody(testValidYAML+"predictor:\n  data-dir: "+dir+"\n")); err != nil {
		t.Fatal(err)
	}
	pred := m.currentPredictor()
	if pred == nil {
		t.Fatal("engine missing")
	}
	id, _ := quotaIdentity(testKey)
	if !pred.RequestRefresh(id) {
		t.Fatal("refresh rejected")
	}
	// The manual-refresh fetch lands after the next budget refill tick
	// (minute/budget cadence); the sample is applied to the store before
	// the fetch returns.
	deadline := time.Now().Add(20 * time.Second)
	for {
		if len(pred.Store().Series(id, predictor.WindowRolling)) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sample never reached the store")
		}
		time.Sleep(50 * time.Millisecond)
	}
	m.stopPredictor()

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("persistence dir = %v/%v, want the sample file", entries, err)
	}
	body := ""
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		body += string(b)
	}
	if !strings.Contains(body, id) {
		t.Fatalf("sample file lacks the digest id %q: %s", id, body)
	}
	if strings.Contains(body, testKey) {
		t.Fatal("raw key leaked into persistence")
	}
}
