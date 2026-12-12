package plugin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

// Regression cover for the opencode zen strict-upstream 422
// ("param":"messages.N.tool.content.str","message":"Upstream request failed:
// [invalid_request_error] Input should be a valid string"). opencode can send
// chat-completions tool messages whose content is an array of parts or null;
// the openai→openai passthrough path must coerce every role:"tool" content to
// a plain string before the body reaches the upstream.

func chatToolNormalizeBody() []byte {
	body := `{"model":"whatever","messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"part one"},{"type":"image_url","image_url":{"url":"data:image/png;base64,abc"}},{"type":"text","text":"part two"}]},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"c2","type":"function","function":{"name":"g","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c2","content":null},` +
		`{"role":"tool","tool_call_id":"c3","content":"already a string"}` +
		`]}`
	return []byte(body)
}

func TestExecutorNormalizesToolContentToString(t *testing.T) {
	f := &fakeCaller{responder: wrapWithCatalog(testCatalogJSON, upstreamRouter(t, map[string]string{
		"/v1/chat/completions": ccResponseBody,
	}))}
	m := NewManager(NewHostBridge(f.call))
	t.Cleanup(func() { _, _ = m.HandleCall("plugin.shutdown", nil) })
	if _, err := m.HandleCall("plugin.register", lifecycleRequestBody(testValidYAML)); err != nil {
		t.Fatalf("register: %v", err)
	}

	env := mustExecute(t, m, "glm-5.3", "openai", chatToolNormalizeBody())
	if !env.OK || env.Error != nil {
		t.Fatalf("execute envelope error: %+v", env.Error)
	}

	wire := lastWire(t, f, pluginabi.MethodHostHTTPDo)
	if wire["url"] != "https://opencode.ai/zen/go/v1/chat/completions" {
		t.Fatalf("bridged url = %v", wire["url"])
	}
	var upstream struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(wireBody(t, wire, "body"), &upstream); err != nil {
		t.Fatalf("upstream body decode: %v", err)
	}

	// expected tool messages in order: c1 array→string, c2 null→"", c3 string untouched.
	want := []string{
		"part one\n\n[image omitted: unsupported by upstream]\n\npart two",
		"",
		"already a string",
	}
	saw := 0
	for _, msg := range upstream.Messages {
		if msg.Role != "tool" {
			continue
		}
		if saw >= len(want) {
			t.Fatalf("unexpected extra tool message: %s", msg.Content)
		}
		var got string
		if err := json.Unmarshal(msg.Content, &got); err != nil {
			t.Fatalf("tool message %d content is not a JSON string: %s (%v)", saw, msg.Content, err)
		}
		if got != want[saw] {
			t.Fatalf("tool message %d content = %q, want %q", saw, got, want[saw])
		}
		saw++
	}
	if saw != len(want) {
		t.Fatalf("saw %d tool messages, want %d", saw, len(want))
	}
}

func TestExecutorToolContentNormalizationIsTouchless(t *testing.T) {
	f := &fakeCaller{responder: wrapWithCatalog(testCatalogJSON, upstreamRouter(t, map[string]string{
		"/v1/chat/completions": ccResponseBody,
	}))}
	m := NewManager(NewHostBridge(f.call))
	t.Cleanup(func() { _, _ = m.HandleCall("plugin.shutdown", nil) })
	if _, err := m.HandleCall("plugin.register", lifecycleRequestBody(testValidYAML)); err != nil {
		t.Fatalf("register: %v", err)
	}

	// A body with no tool messages at all must reach the upstream byte-identical
	// (modulo the model rewrite done by buildOpenAIRequest).
	body := []byte(`{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)
	env := mustExecute(t, m, "glm-5.3", "openai", body)
	if !env.OK {
		t.Fatalf("execute envelope error: %+v", env.Error)
	}
	wire := lastWire(t, f, pluginabi.MethodHostHTTPDo)
	if wire["method"] != http.MethodPost {
		t.Fatalf("bridged method = %v", wire["method"])
	}
	upstreamBody := wireBody(t, wire, "body")
	if !bytes.Equal(upstreamBody, body) {
		t.Fatalf("upstream body not byte-identical:\n got %s\nwant %s", upstreamBody, body)
	}
	var upstream struct {
		MaxTokens int `json:"max_tokens"`
	}
	if err := json.Unmarshal(upstreamBody, &upstream); err != nil {
		t.Fatalf("upstream body decode: %v", err)
	}
	if upstream.MaxTokens != 16 {
		t.Fatalf("max_tokens = %d, want untouched 16", upstream.MaxTokens)
	}
	if !strings.Contains(string(upstreamBody), `"content":"hi"`) {
		t.Fatalf("user message content altered: %s", upstreamBody)
	}
}
