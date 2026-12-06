package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// TestBridgeCallTimeout pins the F-watchdog contract: a black-holed host
// callback returns a timeout-classified error within the ctx budget while
// the orphaned goroutine drains on release.
func TestBridgeCallTimeout(t *testing.T) {
	oldGrace := streamTimeoutGrace
	streamTimeoutGrace = 20 * time.Millisecond
	defer func() { streamTimeoutGrace = oldGrace }()
	release := make(chan struct{})
	defer close(release) // drain the orphaned goroutine
	blocking := func(string, []byte) ([]byte, error) {
		<-release
		return hostOK(map[string]any{}), nil
	}
	f := &fakeCaller{responder: blocking}
	b := NewHostBridge(f.call)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	if _, err := b.Do(ctx, pluginapi.HTTPRequest{}); err == nil ||
		!strings.Contains(err.Error(), "host call host.http.do timed out") {
		t.Fatalf("Do err = %v", err)
	}
	if _, _, _, err := b.DoStream(ctx, pluginapi.HTTPRequest{}); err == nil ||
		!strings.Contains(err.Error(), "host call host.http.do_stream timed out") {
		t.Fatalf("DoStream err = %v", err)
	}
}

// TestBridgeWaitForInFlight pins the shutdown-drain contract: an orphaned
// host callback (parked past its deadline) keeps the bridge's in-flight
// count held — WaitForInFlight must time out while it lives — and the
// count drops only after the orphan returns AND its late-drain cleanup
// (the salvage stream_close) has fully run.
func TestBridgeWaitForInFlight(t *testing.T) {
	if !NewHostBridge(nil).WaitForInFlight(50 * time.Millisecond) {
		t.Fatal("idle bridge must report no in-flight callbacks")
	}

	oldGrace := streamTimeoutGrace
	streamTimeoutGrace = 20 * time.Millisecond
	defer func() { streamTimeoutGrace = oldGrace }()

	release := make(chan struct{})
	f := &fakeCaller{responder: func(method string, _ []byte) ([]byte, error) {
		switch method {
		case pluginabi.MethodHostHTTPDoStream:
			<-release // parked far past deadline + grace: the orphan
			return hostOK(hostStreamStartResp{StatusCode: http.StatusOK, StreamID: "orphan-stream"}), nil
		case pluginabi.MethodHostHTTPStreamClose:
			return hostOK(map[string]any{}), nil
		}
		return hostOK(map[string]any{}), nil
	}}
	b := NewHostBridge(f.call)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	if _, _, _, err := b.DoStream(ctx, pluginapi.HTTPRequest{}); err == nil ||
		!strings.Contains(err.Error(), "host call host.http.do_stream timed out") {
		t.Fatalf("err = %v, want timeout", err)
	}
	start := time.Now()
	if b.WaitForInFlight(50 * time.Millisecond) {
		t.Fatal("WaitForInFlight reported idle while the orphaned callback is still parked")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout branch took %v, want ~50ms", elapsed)
	}

	close(release)
	if !b.WaitForInFlight(time.Second) {
		t.Fatal("WaitForInFlight timed out even after the orphan was released")
	}
	closes := f.callsOf(pluginabi.MethodHostHTTPStreamClose)
	if len(closes) != 1 {
		t.Fatalf("stream_close calls = %d, want 1", len(closes))
	}
	if m := decodePayload(t, closes[0]); m["stream_id"] != "orphan-stream" {
		t.Fatalf("late close released wrong stream: %v", m)
	}
}

// TestBridgeStreamCloseJoinsInFlight pins the shutdown-drain fix for the
// unbounded upstream stream callbacks: a StreamClose parked inside the host
// (executor watchdog StreamClose path) holds one inFlight count, so
// handleShutdown's WaitForInFlight must NOT return while it lives — Unix
// dlclose would otherwise unmap its live FFI frame — and must report idle
// only after release, with the late close recorded.
func TestBridgeStreamCloseJoinsInFlight(t *testing.T) {
	release := make(chan struct{})
	f := &fakeCaller{responder: func(_ string, _ []byte) ([]byte, error) {
		<-release // parked inside the host until signalled
		return hostOK(map[string]any{}), nil
	}}
	b := NewHostBridge(f.call)
	done := make(chan error, 1)
	go func() { done <- b.StreamClose("parked-stream") }()

	// The fake caller records the invocation before parking, so seeing it
	// recorded proves the inFlight count is already held.
	deadline := time.Now().Add(2 * time.Second)
	for len(f.callsOf(pluginabi.MethodHostHTTPStreamClose)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("StreamClose never reached the host")
		}
		time.Sleep(time.Millisecond)
	}
	if b.WaitForInFlight(50 * time.Millisecond) {
		t.Fatal("WaitForInFlight reported idle while StreamClose is parked inside the host")
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("StreamClose: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("released StreamClose never returned")
	}
	if !b.WaitForInFlight(2 * time.Second) {
		t.Fatal("WaitForInFlight timed out even after StreamClose was released")
	}
	closes := f.callsOf(pluginabi.MethodHostHTTPStreamClose)
	if len(closes) != 1 {
		t.Fatalf("stream_close calls = %d, want 1", len(closes))
	}
	if m := decodePayload(t, closes[0]); m["stream_id"] != "parked-stream" {
		t.Fatalf("late close released wrong stream: %v", m)
	}
}

// Same drain contract for a StreamRead parked mid-stream (the executor
// pump goroutine): in-flight during the park, drained after release.
func TestBridgeStreamReadJoinsInFlight(t *testing.T) {
	release := make(chan struct{})
	f := &fakeCaller{responder: func(method string, _ []byte) ([]byte, error) {
		if method != pluginabi.MethodHostHTTPStreamRead {
			return hostOK(map[string]any{}), nil
		}
		<-release // parked mid-stream until signalled
		return []byte(`{"ok":true,"result":{"payload":"Y2h1bms="}}`), nil
	}}
	b := NewHostBridge(f.call)
	done := make(chan error, 1)
	go func() {
		_, _, _, err := b.StreamRead("mid-stream")
		done <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for len(f.callsOf(pluginabi.MethodHostHTTPStreamRead)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("StreamRead never reached the host")
		}
		time.Sleep(time.Millisecond)
	}
	if b.WaitForInFlight(50 * time.Millisecond) {
		t.Fatal("WaitForInFlight reported idle while StreamRead is parked mid-stream")
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("StreamRead: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("released StreamRead never returned")
	}
	if !b.WaitForInFlight(2 * time.Second) {
		t.Fatal("WaitForInFlight timed out even after StreamRead was released")
	}
}

func TestBridgeNoTimeoutWhenCallbackReturns(t *testing.T) {
	f := &fakeCaller{responder: func(string, []byte) ([]byte, error) {
		return hostOK(map[string]any{}), nil
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := NewHostBridge(f.call).Do(ctx, pluginapi.HTTPRequest{}); err != nil {
		t.Fatalf("fast callback must not time out: %v", err)
	}
}

// TestBridgeLogTimeout pins the bounded host.log contract: a wedged host.log
// callback must surface a timeout error within logTimeout instead of
// blocking forever (the ticker goroutine logs between close(stop) and
// close(done); an unbounded callback there stalls shutdown).
func TestBridgeLogTimeout(t *testing.T) {
	old := logTimeout
	logTimeout = 40 * time.Millisecond
	defer func() { logTimeout = old }()
	release := make(chan struct{})
	defer close(release) // drain the orphaned goroutine
	f := &fakeCaller{responder: func(string, []byte) ([]byte, error) {
		<-release
		return hostOK(map[string]any{}), nil
	}}

	start := time.Now()
	err := NewHostBridge(f.call).Log("warn", "m", nil)
	if err == nil || !strings.Contains(err.Error(), "host call host.log timed out") {
		t.Fatalf("Log err = %v, want timeout", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Log returned after %v, want ~logTimeout", elapsed)
	}

	logTimeout = time.Minute // normal logs unaffected by the bound
	if err := NewHostBridge((&fakeCaller{responder: func(string, []byte) ([]byte, error) {
		return hostOK(map[string]any{}), nil
	}}).call).Log("warn", "m", nil); err != nil {
		t.Fatalf("normal Log: %v", err)
	}
}

// TestHostBridgeWithCallbackIDRoutesHTTPDo pins the request-scoped bridge: a
// bridge opened via withHostCallbackID tags every host.http.do payload with
// host_callback_id so the host routes callbacks through the RPC context that
// opened it; the base bridge sends no such field.
func TestHostBridgeWithCallbackIDRoutesHTTPDo(t *testing.T) {
	f := &fakeCaller{responder: func(string, []byte) ([]byte, error) {
		return hostOK(pluginapi.HTTPResponse{StatusCode: http.StatusOK}), nil
	}}
	base := NewHostBridge(f.call)
	scoped := base.withHostCallbackID("cb-1")
	if _, err := scoped.Do(context.Background(), pluginapi.HTTPRequest{Method: http.MethodGet, URL: "https://x.test/"}); err != nil {
		t.Fatal(err)
	}
	if _, err := base.Do(context.Background(), pluginapi.HTTPRequest{Method: http.MethodGet, URL: "https://x.test/"}); err != nil {
		t.Fatal(err)
	}
	calls := f.callsOf(pluginabi.MethodHostHTTPDo)
	if len(calls) != 2 {
		t.Fatalf("host.http.do calls = %d, want 2", len(calls))
	}
	var wire map[string]any
	if err := json.Unmarshal(calls[0].payload, &wire); err != nil {
		t.Fatal(err)
	}
	if wire["host_callback_id"] != "cb-1" {
		t.Fatalf("scoped payload host_callback_id = %v, want cb-1", wire["host_callback_id"])
	}
	wire = map[string]any{}
	if err := json.Unmarshal(calls[1].payload, &wire); err != nil {
		t.Fatal(err)
	}
	if _, present := wire["host_callback_id"]; present {
		t.Fatalf("base payload carries host_callback_id: %s", calls[1].payload)
	}
}

// TestHostBridgeWithCallbackIDSharesInFlight pins that a scoped bridge shares
// the base bridge's in-flight accounting, so shutdown drains callbacks issued
// through either of them.
func TestHostBridgeWithCallbackIDSharesInFlight(t *testing.T) {
	base := NewHostBridge(nil)
	scoped := base.withHostCallbackID("x")
	if scoped.inFlight != base.inFlight {
		t.Fatal("scoped bridge must share the base in-flight group")
	}
	if scoped.call != nil {
		t.Fatal("scoped bridge must share the base raw caller")
	}
}

// TestHostBridgeWithCallbackIDNilSafe pins that a nil bridge stays nil under
// scoping, so callers can guard on the result without a second nil check.
func TestHostBridgeWithCallbackIDNilSafe(t *testing.T) {
	var b *HostBridge
	if b.withHostCallbackID("x") != nil {
		t.Fatal("nil bridge must scope to nil")
	}
}

// TestHostBridgeAuthGet pins host.auth.get: the persisted credential storage
// for an exact auth index comes back as bytes, the request names the index
// and the request-scoped host callback id, and failures are redacted — the
// credential JSON must never surface in error text.
func TestHostBridgeAuthGet(t *testing.T) {
	f := &fakeCaller{responder: func(method string, payload []byte) ([]byte, error) {
		if method != pluginabi.MethodHostAuthGet {
			t.Fatalf("method = %s, want host.auth.get", method)
		}
		var req struct {
			AuthIndex      string `json:"auth_index"`
			HostCallbackID string `json:"host_callback_id"`
		}
		if json.Unmarshal(payload, &req) != nil || req.AuthIndex != "idx-7" || req.HostCallbackID != "cb-1" {
			t.Fatalf("auth get request = %s", payload)
		}
		return hostOK(pluginapi.HostAuthGetResponse{AuthIndex: "idx-7", JSON: json.RawMessage(`{"api_key":"k"}`)}), nil
	}}
	b := NewHostBridge(f.call).withHostCallbackID("cb-1")
	got, err := b.AuthGet(context.Background(), "idx-7")
	if err != nil || string(got) != `{"api_key":"k"}` {
		t.Fatalf("AuthGet = %q, %v", got, err)
	}

	fail := &fakeCaller{responder: func(string, []byte) ([]byte, error) {
		return hostOK(pluginapi.HostAuthGetResponse{}), nil
	}}
	empty, err := NewHostBridge(fail.call).withHostCallbackID("cb-1").AuthGet(context.Background(), "idx-7")
	if err == nil || !strings.Contains(err.Error(), "credential storage unavailable") || strings.Contains(err.Error(), "api_key") {
		t.Fatalf("empty storage err = %v, %q", err, empty)
	}
	errHost := &fakeCaller{responder: func(string, []byte) ([]byte, error) {
		return hostErr("failure", "host auth get rejected"), nil
	}}
	if _, err := NewHostBridge(errHost.call).withHostCallbackID("cb-1").AuthGet(context.Background(), "idx-7"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("host-failure err = %v", err)
	}
}
