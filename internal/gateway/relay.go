package gateway

import (
	"cliproxy-portal/internal/agy"
	"cliproxy-portal/internal/store"
	"io"
	"net/http"
	"strings"
)

// CPR shares a listener with its admin API. Only forward inference routes.
func relayPath(path string) bool {
	switch path {
	case "/v1/models", "/v1/responses", "/v1/responses/compact", "/v1/chat/completions", "/v1/messages", "/v1/images/generations", "/v1/images/edits", "/v1/embeddings":
		return true
	}
	return false
}

type relayMeter struct {
	m       *requestMeasurement
	tracker agy.Tracker
	path    string
}

func newRelayMeter(r *http.Request, m *requestMeasurement, c *requestCapture) *relayMeter {
	if c != nil {
		c.cpaRequestID = "cpr:" + m.row.ID
	}
	return &relayMeter{m: m, path: r.URL.Path}
}
func (t *relayMeter) Write(p []byte) (int, error) { t.tracker.Feed(p); return len(p), nil }
func (t *relayMeter) observe(resp *http.Response) {
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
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
	m.row.AGY = &store.AGYUsage{RelayPath: t.path, Requested: m.requestedModel, Model: tr.Model, Effort: tr.Effort, Usage: tr.Usage, ResponseID: tr.ResponseID}
}
