package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/relay"
	"cliproxy-portal/internal/store"
)

func TestModelStreamStartDistinguishesProtocolHandshakesAndActualOutput(t *testing.T) {
	for _, tc := range []struct {
		data   string
		starts bool
	}{
		{`{"type":"codex.rate_limits","rate_limits":{}}`, false},
		{`{"type":"codex.response.metadata","metadata":{"type":"response.output_text.delta"}}`, false},
		{`{"type":"response.metadata"}`, false},
		{`{"type":"response.created"}`, false},
		{`{"type":"response.in_progress"}`, false},
		{`{"type":"response.output_item.added","item":{"type":"reasoning"}}`, false},
		{`{"type":"response.output_text.delta","delta":""}`, false},
		{`{"type":"response.output_text.delta","delta":"hello"}`, true},
		{`{"type":"response.function_call_arguments.delta","delta":"{}"}`, true},
		{`heartbeat`, false},
		{`{"type":"response.output_item.added","item":{"type":"message"}}`, false},
		{`{"type":"response.output_item.added","item":{"type":"function_call"}}`, true},
		{`{"type":"response.reasoning_summary_text.delta","delta":"thought"}`, true},
		{`{"choices":[{"delta":{"role":"assistant","content":""}}]}`, false},
		{`{"choices":[{"delta":{"reasoning_content":"thought"}}]}`, true},
		{`{"choices":[{"delta":{"tool_calls":[{"index":0}]}}]}`, true},
		{`{"type":"message_start"}`, false},
		{`{"type":"content_block_start","content_block":{"type":"text","text":""}}`, false},
		{`{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"thought"}}`, true},
		{`{"candidates":[{"content":{"parts":[{"text":"hello"}]}}]}`, true},
		{`{"type":"response.failed"}`, true},
		{`[DONE]`, true},
	} {
		if got := modelStreamData([]byte(tc.data)); got != tc.starts {
			t.Errorf("data=%s got=%v want=%v", tc.data, got, tc.starts)
		}
	}
}

func TestLargeStreamHandshakeWaitsForRealOutput(t *testing.T) {
	large := strings.Repeat(`{\"type\":\"response.output_text.delta\"}]}`, 15000)
	handshake := ": " + large + "\r\n\r\n" +
		"event: codex.response.metadata\r\ndata: {}\r\n\r\n" +
		"data: " + `{"response":{"type":"message","tools":[{"description":"` + large + `"}]},"type":"response.created"}` + "\n\n" +
		"data: " + `{"type":"response.in_progress","response":{"instructions":"` + large + `"}}` + "\n\n" +
		"event: response.queued\ndata: " + large + "\n\n"
	for _, chunk := range []int{1, 32 << 10, len(handshake)} {
		m := &requestMeasurement{row: store.GatewayRequestTiming{StartedAt: time.Now()}}
		b := &modelStreamBody{measurement: m}
		for p := []byte(handshake); len(p) > 0; {
			n := min(chunk, len(p))
			b.feed(p[:n])
			p = p[n:]
			if b.started || len(b.line) > 64<<10 {
				t.Fatalf("premature output or oversized buffer at chunk %d", chunk)
			}
		}
		b.feed([]byte("data: " + `{"delta":"` + large + `","type":"response.output_text.delta"}` + "\n\n"))
		if !b.started || m.row.ResponseStartedMS == nil || b.large != nil || b.line != nil {
			t.Fatalf("large output missed at chunk %d", chunk)
		}
	}
}

func TestCPAAndCPRStartTimingOnTheSameModelEvent(t *testing.T) {
	const metadata = "data: {\"type\":\"codex.response.metadata\"}\n\n"
	const output = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n"
	const end = "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"model\":\"demo\"}}\n\n"
	hello := metadata + "data: " + `{"response":{"instructions":"` + strings.Repeat("x", 600<<10) + `"},"type":"response.created"}` + "\n\n"
	for _, backend := range []string{"CPA", "CPR"} {
		t.Run(backend, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				if backend == "CPR" {
					w.Header().Set("Content-Encoding", "identity")
				} else {
					w.Header().Set("X-CPA-Trace-ID", "1234abcd")
				}
				io.WriteString(w, hello)
				w.(http.Flusher).Flush()
				time.Sleep(100 * time.Millisecond)
				io.WriteString(w, output)
				w.(http.Flusher).Flush()
				time.Sleep(100 * time.Millisecond)
				io.WriteString(w, end)
			}))
			defer upstream.Close()
			g, st, key := captureGatewayForTest(t, upstream.URL)
			if backend == "CPR" {
				remote, err := relay.Open(upstream.URL, "secret", true)
				if err != nil {
					t.Fatal(err)
				}
				g.keys.Relay = remote
			}
			addr := timingServerForTest(t, g)
			req, err := http.NewRequestWithContext(t.Context(), "POST", "http://"+addr+"/v1/responses", strings.NewReader(`{"model":"demo","stream":true,"input":"test"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+key)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || string(body) != hello+output+end {
				t.Fatalf("response changed: status=%d bytes=%d err=%v", resp.StatusCode, len(body), err)
			}
			if err := g.WaitCaptures(t.Context()); err != nil {
				t.Fatal(err)
			}
			rows, err := st.ListGatewayCaptures(t.Context(), "capture-owner", 10)
			if err != nil || len(rows) != 1 {
				t.Fatalf("missing capture: %d %v", len(rows), err)
			}
			row, err := st.GatewayTimingByID(t.Context(), rows[0].ID, cpamp.HashAPIKey(key))
			if err != nil || row.ResponseStartedMS == nil || row.UpstreamHeadersMS == nil ||
				*row.ResponseStartedMS-*row.UpstreamHeadersMS < 75 || row.TotalMS-*row.ResponseStartedMS < 75 {
				t.Fatalf("expected model output between handshake and completion: %+v %v", row, err)
			}
			if strings.HasPrefix(row.CPARequestID, "cpr:") != (backend == "CPR") {
				t.Fatalf("unexpected backend for %s: %s", backend, row.CPARequestID)
			}
		})
	}
}

func TestModelStreamStartSurvivesSplitFramesAndSkipsHeartbeat(t *testing.T) {
	m := &requestMeasurement{row: store.GatewayRequestTiming{StartedAt: time.Now()}}
	m.modelResponseStarted(false)
	b := &modelStreamBody{measurement: m}
	for _, c := range []byte(": keepalive\n\nevent: response.created\ndata: {\"type\":\"response.created\"}\n\n") {
		b.feed([]byte{c})
	}
	if b.started || m.row.ResponseStartedMS != nil {
		t.Fatal("heartbeat/handshake was counted as model output")
	}
	for _, c := range []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n") {
		b.feed([]byte{c})
	}
	if !b.started || m.row.ResponseStartedMS == nil || b.line != nil {
		t.Fatal("actual output was not detected or parser retained its buffer")
	}
}
