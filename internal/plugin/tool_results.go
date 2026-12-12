package plugin

import (
	"bytes"
	"encoding/json"
	"strings"

	"opencode-go-cliproxyapi/internal/catalog"
)

// Chat Completions tools strict upstream regression cover: opencode can send
// role:"tool" messages whose content is an array of parts or null; openai
// strict upstreams (Pydantic-validated chat gateways) reject those with
// 422 "messages.N.tool.content.str … Input should be a valid string". The
// mirror of CLIProxyAPI's final semantic barrier
// (NormalizeOpenAIToolResultsTextOnlyDoc) coerces every tool content to a
// plain string in place, before the body leaves the executor.

const toolResultImageOmittedText = "[image omitted: unsupported by upstream]"

// normalizeChatToolResultContents flattens non-string role:"tool" content in a
// chat completions request body to plain strings. String contents (and every
// other message) pass through untouched; the returned bool reports whether
// anything changed. Array contents join their text parts with "\n\n"; image
// parts become the omitted marker so text-only upstreams stay valid.
func normalizeChatToolResultContents(body []byte) ([]byte, bool) {
	if len(body) == 0 || !bytes.Contains(body, []byte(`"tool"`)) {
		return body, false
	}
	var req map[string]json.RawMessage
	if err := json.Unmarshal(body, &req); err != nil {
		return body, false
	}
	rawMsgs, ok := req["messages"]
	if !ok {
		return body, false
	}
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(rawMsgs, &msgs); err != nil {
		return body, false
	}

	modified := false
	for _, msg := range msgs {
		if role, _ := jsonRawString(msg["role"]); role != "tool" {
			continue
		}
		raw, ok := msg["content"]
		if !ok {
			continue
		}
		if len(raw) > 0 && raw[0] == '"' {
			continue // already a string
		}
		flat, okFlat := flattenToolContent(raw)
		if !okFlat {
			continue
		}
		encoded, err := json.Marshal(flat)
		if err != nil {
			continue
		}
		msg["content"] = encoded
		modified = true
	}
	if !modified {
		return body, false
	}
	encodedMsgs, err := json.Marshal(msgs)
	if err != nil {
		return body, false
	}
	req["messages"] = encodedMsgs
	out, err := json.Marshal(req)
	if err != nil {
		return body, false
	}
	return out, true
}

// flattenToolContent converts one tool content value to its string form:
// null/absent → "", JSON string/number/bool → same value as a string,
// array → text parts joined with "\n\n" (image parts → omitted marker),
// object → its text field, the omitted marker for image parts, or the raw.
func flattenToolContent(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	switch {
	case len(trimmed) == 0, string(trimmed) == "null":
		return "", true
	case trimmed[0] == '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", false
		}
		return s, true
	case trimmed[0] == '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return "", false
		}
		parts := make([]string, 0, len(items))
		for _, item := range items {
			text, ok := toolResultPartText(item)
			if !ok {
				continue
			}
			parts = append(parts, text)
		}
		return joinToolParts(parts), true
	case trimmed[0] == '{':
		return toolResultPartText(trimmed)
	default:
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s, true
		}
		return string(trimmed), true
	}
}

// toolResultPartText renders one content part as text: bare strings and
// object "text" fields pass through, image parts become the omitted marker,
// and anything else is kept as its compact raw JSON (mirrors CPA's fallback).
func toolResultPartText(item json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(item)
	if len(trimmed) == 0 {
		return "", false
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", false
		}
		return s, true
	}
	if trimmed[0] != '{' {
		return string(trimmed), true
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return "", false
	}
	if isImageToolResultPart(obj) {
		return toolResultImageOmittedText, true
	}
	if textRaw, ok := obj["text"]; ok {
		if text, _ := jsonRawString(textRaw); text != "" {
			return text, true
		}
	}
	return string(trimmed), true
}

// isImageToolResultPart matches image/image_url/input_image part types and
// objects carrying an image_url or input_image field (case-insensitive type).
func isImageToolResultPart(obj map[string]json.RawMessage) bool {
	if typeStr, ok := jsonRawString(obj["type"]); ok {
		lowered := strings.ToLower(typeStr)
		if lowered == "image" || lowered == "image_url" || lowered == "input_image" {
			return true
		}
	}
	if _, ok := obj["image_url"]; ok {
		return true
	}
	if _, ok := obj["input_image"]; ok {
		return true
	}
	return false
}

func jsonRawString(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", false
	}
	return s, true
}

func joinToolParts(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	joined := parts[0]
	for _, part := range parts[1:] {
		joined += "\n\n" + part
	}
	return joined
}

// applyChatToolContentNormalization coerces tool contents for chat completions
// upstreams only, where the schema demands a string. Claude and Responses
// upstreams accept structured tool content and are left untouched.
func applyChatToolContentNormalization(route catalog.Route, upstreamBody []byte) []byte {
	if route != catalog.RouteChatCompletions {
		return upstreamBody
	}
	if out, changed := normalizeChatToolResultContents(upstreamBody); changed {
		return out
	}
	return upstreamBody
}
