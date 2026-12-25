package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cliproxy-portal/internal/relay"
	"cliproxy-portal/internal/store"
)

func TestCPRReasoningMetadataAndNativeRoutes(t *testing.T) {
	p := store.RelayPolicy{"demo": {Cap: "medium", Aliases: []string{"demo-alias"}}, "off": {Disabled: true}}
	list, err := relayModelList([]byte(`{"models":[{"slug":"demo","default_reasoning_level":"xhigh","supported_reasoning_levels":[{"effort":"low","description":"fast"},{"effort":"medium"},{"effort":"high"}]},{"slug":"off"}]}`), p)
	if err != nil || strings.Contains(string(list), "high") || strings.Contains(string(list), "off") || strings.Contains(string(list), "demo-alias") || strings.Count(string(list), `"default_reasoning_level":"medium"`) != 1 || strings.Count(string(list), "fast") != 1 {
		t.Fatal("catalog cap", string(list), err)
	}
	list, err = relayModelList([]byte(`{"models":[{"name":"models/demo","supportedGenerationMethods":["generateContent"]},{"name":"models/off"},{"name":"models/demo-alias"}]}`), p)
	if err != nil || strings.Contains(string(list), "models/off") || strings.Contains(string(list), "models/demo-alias") || !strings.Contains(string(list), "models/demo") {
		t.Fatal(string(list), err)
	}
	for _, path := range []string{"/v1beta/models/demo:generateContent", "/v1beta/models/demo:streamGenerateContent", "/v1beta/models/demo:countTokens", "/v1/messages/count_tokens"} {
		if !relayPath("POST", path) {
			t.Fatal(path)
		}
	}
	for _, path := range []string{"/api/admin/settings", "/v1beta/models/demo:delete", "/v1beta/models/../admin:generateContent", "/v1beta/models/..:generateContent", "/v1/models/../admin", "/v1/cpr/link"} {
		if relayPath("GET", path) || relayPath("POST", path) {
			t.Fatal("exposed non-model operation", path)
		}
	}
	g, st, _ := captureGatewayForTest(t, "http://127.0.0.1")
	if e := st.SaveRelayPolicy(t.Context(), p); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct{ path, body, match string }{
		{"/v1beta/models/demo:generateContent", `{"contents":[],"generationConfig":{"temperature":0.4,"thinkingConfig":{"thinkingLevel":"HIGH"}}}`, `"thinkingLevel":"MEDIUM"`},
		{"/v1beta/models/demo:generateContent", `{"contents":[],"generation_config":{"thinking_config":{"thinking_level":"LOW"}}}`, `"thinking_level":"LOW"`},
		{"/v1beta/models/demo:generateContent", `{"contents":[],"generationConfig":{"responseSchema":{"description":"` + strings.Repeat("x", 170000) + `"}}}`, `"thinkingLevel":"MEDIUM"`},
		{"/v1beta/models/demo:generateContent", `{}`, `"thinkingLevel":"MEDIUM"`},
		{"/v1beta/models/off:generateContent", `{"contents":[]}`, ""},
		{"/v1/embeddings", `{"model":"off","input":"prompt"}`, ""},
		{"/v1/images/generations", `{"model":"demo","prompt":"draw something"}`, `"prompt":"draw something"`},
		{"/v1/messages", `{"model":"demo","output_config":{"effort":"high","keep":true}}`, `"effort":"medium","keep":true`},
		{"/v1/chat/completions", `{"model":"demo-alias","reasoning_effort":"xhigh"}`, `"reasoning_effort":"medium"`},
		{"/v1/responses/compact", `{"model":"demo","reasoning":{"effort":"low"}}`, `"effort":"low"`},
	} {
		r := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body))
		cleanup, e := g.applyRelayPolicy(r, nil)
		if cleanup != nil {
			defer cleanup()
		}
		if tc.match == "" && e == errRelayDisabled {
			continue
		}
		data, readErr := io.ReadAll(r.Body)
		if e != nil || readErr != nil || tc.match == "" || !strings.Contains(string(data), tc.match) || !json.Valid(data) {
			t.Fatal(tc.path, string(data), e)
		}
		if relayMediaPath(tc.path) && tc.body != string(data) {
			t.Fatal("non-reasoning request modified")
		}
	}
}

func TestCPRNativeRequestAndMediaAccounting(t *testing.T) {
	g, st, key := captureGatewayForTest(t, "http://127.0.0.1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key || r.URL.Query().Has("key") {
			t.Error("incorrect authentication")
		}
		body, e := io.ReadAll(r.Body)
		if e != nil {
			t.Error(e)
		}
		if strings.HasPrefix(r.URL.Path, "/v1beta/") && !bytes.Contains(body, []byte("MEDIUM")) {
			t.Error("cap missing")
		}
		w.Header().Set("X-Gateway-Request-Id", "native-"+strings.ReplaceAll(r.URL.Path, "/", "_"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"example","candidates":[{"content":{"role":"model","parts":[{"text":"answer"}]}}]}`)
	}))
	defer server.Close()
	g.keys.Relay, _ = relay.Open(server.URL, "secret", true)
	if err := st.SaveRelayPolicy(context.Background(), store.RelayPolicy{"demo": {Cap: "medium"}, "off": {Disabled: true}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, body string }{
		{"/v1beta/models/demo:generateContent?key=" + key, `{"contents":[{"role":"user","parts":[{"text":"question"}]}]}`},
		{"/v1/images/generations", `{"model":"demo","prompt":"a cat"}`},
		{"/v1/embeddings", `{"model":"demo","input":["a","b"]}`},
		{"/v1/responses/compact", `{"model":"demo","input":"small"}`},
	} {
		req := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body))
		if !req.URL.Query().Has("key") {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		g.Handler().ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatal(tc.path, w.Code)
		}
	}
	if err := g.WaitCaptures(t.Context()); err != nil {
		t.Fatal(err)
	}
	page, total, err := st.AGYRequestPage(t.Context(), 0, time.Now().Add(time.Hour).UnixMilli(), nil, 10)
	if err != nil || total != 4 || len(page) != 4 {
		t.Fatal(total, err)
	}
	for _, row := range page {
		if row.Requested != "demo" || row.Failed {
			t.Fatal(row)
		}
		if _, hash, e := st.RelayUsageIdentity(t.Context(), "native-"+strings.ReplaceAll(row.RelayPath, "/", "_")); e != nil || hash != row.Key {
			t.Fatal("missing correlation", e)
		}
		if _, e := st.GatewayCaptureByID(t.Context(), row.TimingID); e != nil {
			t.Error(row.RelayPath, "missing interaction", e)
		}
	}
	var body bytes.Buffer
	m := multipart.NewWriter(&body)
	_ = m.WriteField("prompt", "draw a cat")
	file, e := m.CreateFormFile("image", "sample.png")
	if e != nil {
		t.Fatal(e)
	}
	_, _ = file.Write([]byte("private-image-bytes"))
	_ = m.WriteField("model", "off")
	_ = m.Close()
	model, records := relayMediaEvents(body.Bytes(), m.FormDataContentType())
	if model != "off" || len(records) != 1 || strings.Contains(fmt.Sprint(records), "private-image-bytes") {
		t.Fatal(records)
	}
	edit := httptest.NewRequest("POST", "/v1/images/edits", &body)
	edit.Header.Set("Content-Type", m.FormDataContentType())
	done, e := g.applyRelayPolicy(edit, nil)
	if done != nil {
		defer done()
	}
	if e != errRelayDisabled {
		t.Fatalf("multipart model not checked: %v", e)
	}
}
