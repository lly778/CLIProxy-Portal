package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// Both upstreams can explicitly send identity or omit the encoding entirely.
func identityEncoding(h http.Header) bool {
	encoding := strings.TrimSpace(h.Get("Content-Encoding"))
	return encoding == "" || strings.EqualFold(encoding, "identity")
}

func plainEventStream(h http.Header) bool {
	media, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	return identityEncoding(h) && strings.EqualFold(strings.TrimSpace(media), "text/event-stream")
}

// Inspect only one bounded SSE line until the first model output. Comments and
// empty protocol handshakes keep the network alive but do not shorten the model
// wait stage. Bytes are forwarded untouched; no response or usage is retained.
type modelStreamBody struct {
	io.ReadCloser
	measurement *requestMeasurement
	line        []byte
	event       string
	large       *largeEventType
	started     bool
}

func (b *modelStreamBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if !b.started && n > 0 {
		b.feed(p[:n])
	}
	return n, err
}

func (b *modelStreamBody) feed(p []byte) {
	for len(p) > 0 && !b.started {
		part, rest, complete := bytes.Cut(p, []byte{'\n'})
		b.appendLine(part)
		if !complete {
			return
		}
		p = rest
		switch {
		case len(bytes.TrimSpace(b.line)) == 0:
			b.event = ""
		case bytes.HasPrefix(b.line, []byte("event:")) && len(b.line) <= 128:
			b.event = string(bytes.TrimSpace(b.line[6:]))
		case bytes.HasPrefix(b.line, []byte("data:")) && !streamControl(b.event):
			if b.large != nil {
				b.started = !streamControl(b.large.kind)
			} else {
				b.started = modelStreamData(bytes.TrimSpace(b.line[5:]))
			}
		}
		b.line, b.large = b.line[:0], nil
		if b.started {
			b.line, b.event = nil, ""
			b.measurement.modelResponseStarted(true)
			return
		}
	}
}

func (b *modelStreamBody) appendLine(part []byte) {
	const limit = 64 << 10
	if b.large == nil {
		n := min(len(part), limit-len(b.line))
		b.line = append(b.line, part[:n]...)
		if n == len(part) {
			return
		}
		// A response.created envelope can echo hundreds of KiB of tool
		// definitions. Size alone says nothing about model progress.
		b.large = &largeEventType{}
		if bytes.HasPrefix(b.line, []byte("data:")) && !streamControl(b.event) {
			b.large.feed(b.line[5:])
		}
		part = part[n:]
	}
	if bytes.HasPrefix(b.line, []byte("data:")) && !streamControl(b.event) {
		b.large.feed(part)
	}
}

// CPR can forward codex.response.metadata well before response.created.
// Never count connection, quota or lifecycle events as generated output.
func streamControl(kind string) bool {
	switch kind {
	case "ping", "heartbeat", "keepalive", "message_start", "codex.rate_limits", "codex.response.metadata",
		"response.metadata", "response.created", "response.in_progress", "response.queued",
		"response.content_part.added", "response.reasoning_summary_part.added":
		return true
	}
	return false
}

// Only oversized data lines need this scanner.
// Inspect the top-level "type" even if it follows a large nested response.
// Ignore quoted braces, escaped quotes and nested type fields.
type largeEventType struct {
	kind                    string
	depth                   int
	quoted, escape, typeKey bool
	token                   []byte
}

func (e *largeEventType) feed(p []byte) {
	if e.kind != "" {
		return
	}
	for _, c := range p {
		if e.quoted {
			switch {
			case e.escape:
				e.escape = false
			case c == '\\':
				e.escape = true
			case c == '"':
				e.quoted = false
				if e.depth == 1 && e.typeKey {
					e.kind = string(e.token)
					return
				}
			case e.depth == 1 && len(e.token) < 128:
				e.token = append(e.token, c)
			}
			continue
		}
		switch c {
		case '{', '[':
			e.depth++
		case '}', ']':
			e.depth--
		case '"':
			e.quoted, e.token = true, e.token[:0]
		case ':':
			e.typeKey = e.depth == 1 && string(e.token) == "type"
		case ',':
			e.typeKey = false
		}
	}
}

func modelStreamData(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		return true
	}
	if bytes.Equal(data, []byte("ping")) || bytes.Equal(data, []byte("keepalive")) || bytes.Equal(data, []byte("heartbeat")) {
		return false
	}
	var v map[string]any
	if json.Unmarshal(data, &v) != nil {
		return true // Preserve timing for unknown providers' non-JSON SSE data.
	}
	kind, _ := v["type"].(string)
	if streamControl(kind) {
		return false
	}
	switch kind {
	case "response.output_item.added":
		item, _ := v["item"].(map[string]any)
		t, _ := item["type"].(string)
		return t != "" && t != "message" && t != "reasoning"
	case "content_block_start":
		block, _ := v["content_block"].(map[string]any)
		return block["type"] == "tool_use" || hasModelValue(block, "text", "thinking")
	}
	if strings.HasPrefix(kind, "response.") {
		return kind == "response.completed" || kind == "response.failed" || hasModelValue(v, "delta", "text", "arguments")
	}
	if choices, ok := v["choices"].([]any); ok {
		for _, raw := range choices {
			choice, _ := raw.(map[string]any)
			delta, _ := choice["delta"].(map[string]any)
			if hasModelValue(delta, "content", "reasoning", "reasoning_content", "tool_calls", "function_call") || choice["finish_reason"] != nil {
				return true
			}
		}
		return false
	}
	if kind == "content_block_delta" {
		delta, _ := v["delta"].(map[string]any)
		return hasModelValue(delta, "text", "thinking", "partial_json", "signature")
	}
	if candidates, ok := v["candidates"].([]any); ok {
		for _, raw := range candidates {
			candidate, _ := raw.(map[string]any)
			content, _ := candidate["content"].(map[string]any)
			if hasModelValue(content, "parts") || candidate["finishReason"] != nil {
				return true
			}
		}
		return false
	}
	return true
}

func hasModelValue(v map[string]any, keys ...string) bool {
	for _, key := range keys {
		switch x := v[key].(type) {
		case string:
			if x != "" {
				return true
			}
		case []any:
			if len(x) > 0 {
				return true
			}
		case map[string]any:
			if len(x) > 0 {
				return true
			}
		}
	}
	return false
}
