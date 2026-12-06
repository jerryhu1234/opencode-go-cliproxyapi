package plugin

import (
	"encoding/json"
	"net/http"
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

// predictorUpstreamFetches counts /usage host calls in the recorded log.
func predictorUpstreamFetches(calls []capturedCall) int {
	n := 0
	for _, c := range calls {
		var wire map[string]any
		if json.Unmarshal(c.payload, &wire) != nil {
			continue
		}
		if url, ok := wire["url"].(string); ok && strings.Contains(url, "/usage") {
			n++
		}
	}
	return n
}

// TestPredictorManagementWithoutEngine pins the disabled shape: no accounts,
// the opencode-go fleet present-but-zeroed, persistence says off (D10).
func TestPredictorManagementWithoutEngine(t *testing.T) {
	m := NewManager(nil)
	resp := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/prediction", []byte(`{}`))
	var got predictor.Response
	if err := json.Unmarshal(resp.Body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Accounts) != 0 {
		t.Fatalf("accounts = %+v", got.Accounts)
	}
	fleet, ok := got.ByType[predictorTypeKey]
	if !ok || fleet.TotalAccounts != 0 || fleet.Risk != "" {
		t.Fatalf("fleet = %+v", fleet)
	}
	if got.Persistence == nil || got.Persistence.State != predictor.PersistOff {
		t.Fatalf("persistence = %+v, want off for the disabled engine", got.Persistence)
	}
}

// TestPredictorManagementReadsAreStoreOnly pins the hermetic guarantee:
// snapshot, deadline and refresh-unknown-key reads issue ZERO upstream
// calls — sampling is the only traffic path.
func TestPredictorManagementReadsAreStoreOnly(t *testing.T) {
	f := &fakeCaller{}
	m := NewManager(NewHostBridge(f.call))
	t.Cleanup(func() { _, _ = m.HandleCall("plugin.shutdown", nil) })
	if _, err := m.HandleCall(pluginabi.MethodPluginRegister, lifecycleRequestBody(testValidYAML+"predictor:\n  data-dir: off\n")); err != nil {
		t.Fatal(err)
	}
	if n := predictorUpstreamFetches(f.calls); n != 0 {
		t.Fatalf("upstream calls before reads = %d", n)
	}
	if resp := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/prediction", []byte(`{}`)); resp.StatusCode != 0 {
		t.Fatalf("snapshot status = %d", resp.StatusCode)
	}
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if resp := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/prediction", []byte(`{"deadline":"`+future+`"}`)); resp.StatusCode != 0 {
		t.Fatalf("deadline snapshot status = %d", resp.StatusCode)
	}
	if resp := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/prediction", []byte(`{"refresh":true,"key_id":"opencode-go-key-unknown"}`)); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown-key refresh status = %d, want 404", resp.StatusCode)
	}
	if n := predictorUpstreamFetches(f.calls); n != 0 {
		t.Fatalf("management reads issued %d upstream calls, want 0", n)
	}

	// Donor TestPredictorLifecycle assertions restored: the enabled-engine
	// snapshot shape and a known-key refresh through the route are accepted.
	id, _ := quotaIdentity(testKey)
	resp := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/prediction", []byte(`{}`))
	var snap predictor.Response
	if err := json.Unmarshal(resp.Body, &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Accounts) != 1 || snap.Accounts[0].KeyID != id {
		t.Fatalf("accounts = %+v, want one card for %s", snap.Accounts, id)
	}
	if snap.ByType[predictorTypeKey].TotalAccounts != 1 {
		t.Fatalf("fleet = %+v, want one tracked account", snap.ByType[predictorTypeKey])
	}
	if resp := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/prediction",
		[]byte(`{"refresh":true,"key_id":"`+id+`"}`)); resp.StatusCode != 0 {
		t.Fatalf("known-key refresh status = %d, want accepted", resp.StatusCode)
	}
}

// TestPredictorManagementDeadlineValidation pins the 400 contract for a
// past or garbage deadline. The disabled engine short-circuits to the empty
// response (donor parity), so the checks run against an enabled engine.
func TestPredictorManagementDeadlineValidation(t *testing.T) {
	m := adapterManager(t, usageResponder(`{"usage":{}}`, 200, nil))
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	for _, body := range []string{
		`{"deadline":"` + past + `"}`,
		`{"deadline":"not-a-time"}`,
		`{"deadline":""}{"x":1}`,
	} {
		if resp := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/prediction", []byte(body)); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("body %s: status = %d, want 400", body, resp.StatusCode)
		}
	}
}

// TestPredictorManagementUnknownPath keeps the 404 fallback without leaks.
func TestPredictorManagementUnknownPath(t *testing.T) {
	m := NewManager(nil)
	resp := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/no-such-route", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

// TestPredictorPeersDecorated pins the P3b contract: configured
// peer-plugins reach /prediction responses trimmed, deduped and
// self-excluded.
func TestPredictorPeersDecorated(t *testing.T) {
	m := NewManager(nil)
	yamlBytes := lifecycleRequestBody(testValidYAML +
		"predictor:\n" +
		"  data-dir: off\n" +
		"  peer-plugins:\n" +
		"    - \" ollama-cliproxyapi \"\n" +
		"    - " + pluginName + "\n" +
		"    - " + pluginName + "\n")
	if _, err := m.HandleCall(pluginabi.MethodPluginRegister, yamlBytes); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.HandleCall(pluginabi.MethodPluginShutdown, []byte(`{}`)) }()

	resp := managementHandle(t, m, http.MethodPost, "/v0/management/plugins/"+pluginName+"/prediction", []byte(`{}`))
	var got predictor.Response
	if err := json.Unmarshal(resp.Body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Peers) != 1 || got.Peers[0] != "ollama-cliproxyapi" {
		t.Fatalf("peers = %+v, want only the deduped, self-excluded sibling", got.Peers)
	}
}

// TestPredictorManagementResource pins the page resource: served as HTML,
// retargeted endpoint strings, and no donor residue.
func TestPredictorManagementResource(t *testing.T) {
	m := NewManager(nil)
	resp := managementHandle(t, m, http.MethodGet, "/v0/resource/plugins/"+pluginName+"/prediction", nil)
	if resp.StatusCode != 0 || len(resp.Body) == 0 {
		t.Fatalf("status = %d, body = %d bytes", resp.StatusCode, len(resp.Body))
	}
	if ct := resp.Headers.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("content type = %q", ct)
	}
	body := string(resp.Body)
	if !strings.Contains(body, "/v0/management/plugins/"+pluginName+"/prediction") {
		t.Fatal("page does not target the receiver's data endpoint")
	}
	if !strings.Contains(body, "by_type") {
		t.Fatal("page does not consume the by_type fleet payload")
	}
	if strings.Contains(strings.ToLower(body), "commandcode") {
		t.Fatal("donor residue in the prediction page")
	}
}
