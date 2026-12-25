package gateway

import (
	"cliproxy-portal/internal/agy"
	"cliproxy-portal/internal/store"
	"io"
	"net/http"
	"strings"
)

// CPR shares a listener with its admin API. Only forward inference routes.
func relayPath(method, path string) bool {
	if method == http.MethodGet {
		if path == "/v1/models" || path == "/v1beta/models" || path == "/v1/responses" {
			return true
		}
		if _, ok := relayDetailModel(path); ok {
			return true
		}
		return false
	}
	if method != http.MethodPost {
		return false
	}
	switch path {
	case "/v1/responses", "/v1/responses/compact", "/v1/chat/completions", "/v1/messages", "/v1/messages/count_tokens", "/v1/images/generations", "/v1/images/edits", "/v1/embeddings":
		return true
	}
	_, methodName, ok := relayGeminiAction(path)
	return ok && (methodName == "generateContent" || methodName == "streamGenerateContent" || methodName == "countTokens")
}

func relayGeminiAction(path string) (string, string, bool) {
	tail, ok := strings.CutPrefix(path, "/v1beta/models/")
	if !ok {
		return "", "", false
	}
	model, action, ok := strings.Cut(tail, ":")
	return model, action, ok && relayModelSegment(model)
}

func relayDetailModel(path string) (string, bool) {
	for _, prefix := range []string{"/v1/models/", "/v1beta/models/"} {
		if m, ok := strings.CutPrefix(path, prefix); ok {
			return m, relayModelSegment(m)
		}
	}
	return "", false
}

func relayModelSegment(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 512 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-@", r)) {
			return false
		}
	}
	return true
}

func relayMediaPath(path string) bool {
	return path == "/v1/images/generations" || path == "/v1/images/edits" || path == "/v1/embeddings"
}

func relayMetered(method, path string) bool {
	return method == http.MethodPost && (relayMediaPath(path) || path == "/v1/responses/compact")
}

type relayMeter struct {
	m        *requestMeasurement
	tracker  agy.Tracker
	path     string
	nativeID string
}

func newRelayMeter(r *http.Request, m *requestMeasurement, c *requestCapture) *relayMeter {
	if c != nil {
		c.cpaRequestID = "cpr:" + m.row.ID
	}
	return &relayMeter{m: m, path: r.URL.Path}
}
func (t *relayMeter) Write(p []byte) (int, error) { t.tracker.Feed(p); return len(p), nil }
func (t *relayMeter) observe(resp *http.Response) {
	if id := strings.TrimSpace(resp.Header.Get("X-Gateway-Request-Id")); id != "" && len(id) <= 160 && !strings.ContainsAny(id, " \t\r\n") {
		t.nativeID = id
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return
	}
	// Image and embedding responses can be large. Only retain their native
	// request identity. The accounting poll retrieves the official counters.
	if relayMediaPath(t.path) {
		return
	}
	t.tracker.Stream = strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	resp.Body = &teeReadCloser{Reader: io.TeeReader(resp.Body, t), Closer: resp.Body}
}
func (t *relayMeter) finish() {
	tr := &t.tracker
	tr.Finish()
	m := t.m
	m.mu.Lock()
	defer m.mu.Unlock()
	m.row.CPARequestID = "cpr:" + m.row.ID
	if tr.Model == "" {
		tr.Model = m.requestedModel
	}
	if tr.Model == "" {
		tr.Model = "unknown"
	}
	if tr.ResponseID != "" {
		tr.ResponseID = "cpr:" + tr.ResponseID
	}
	if tr.Failure != "" && m.row.FailureReason == "" {
		m.row.FailureReason = "upstream_failed"
	}
	m.row.AGY = &store.AGYUsage{RelayPath: t.path, RelayID: t.nativeID, Requested: m.requestedModel, Model: tr.Model, Effort: tr.Effort, Usage: tr.Usage, ResponseID: tr.ResponseID}
}
