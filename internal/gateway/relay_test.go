package gateway

import (
	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/relay"
	"cliproxy-portal/internal/store"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type switchKeys struct {
	cpamp.API
	key string
}

func (k switchKeys) ListAPIKeys(context.Context) ([]string, error) { return []string{k.key}, nil }

func TestRelayLiveSwitch(t *testing.T) {
	cpa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "original") }))
	defer cpa.Close()
	g, st, key := captureGatewayForTest(t, cpa.URL)
	g.keys.CPAMP = switchKeys{key: key}
	var ready atomic.Bool
	cpr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/admin/") {
			if r.Header.Get("X-API-Key") != "admin-test" {
				t.Error("missing management authorization")
			}
		} else if r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("X-API-Key") != "" {
			t.Error("incorrect inference authorization")
		}
		switch r.URL.Path {
		case "/api/admin/accounts":
			if !ready.Load() {
				fmt.Fprint(w, `{"code":200,"data":{"items":[],"page":{"total":0}}}`)
				return
			}
			fmt.Fprint(w, `{"code":200,"data":{"items":[{"id":"a","enabled":true,"status":"normal"}],"page":{"total":1}}}`)
		case "/api/admin/client-keys":
			fmt.Fprint(w, `{"code":200,"data":{"total":1,"items":[{"id":"id","prefix":"capture","enabled":true}]}}`)
		case "/api/admin/client-keys/reveal":
			fmt.Fprintf(w, `{"code":200,"data":{"plaintextKey":%q}}`, key)
		case "/v1/models":
			fmt.Fprint(w, `{"data":[{"id":"demo"}]}`)
		case "/v1/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"type":"response.completed","response":{"id":"test","model":"demo","status":"completed","usage":{"input_tokens":5,"output_tokens":4,"total_tokens":9}}}`)
		default:
			t.Error("unexpected path")
		}
	}))
	defer cpr.Close()
	var e error
	g.keys.Relay, e = relay.Open(cpr.URL, "admin-test", false)
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	check := func(on bool) {
		t.Helper()
		stored, e := st.RelayEnabled(ctx)
		if e != nil || stored != on || g.keys.Relay.Active() != on {
			t.Fatalf("route mismatch %v %v", stored, e)
		}
	}
	check(false)
	if g.keys.SwitchRelay(ctx, true) == nil {
		t.Fatal("empty backend selected")
	}
	check(false)
	ready.Store(true)
	if e = g.keys.SwitchRelay(ctx, true); e != nil {
		t.Fatal(e)
	}
	check(true)
	call := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", path, strings.NewReader(`{"model":"demo"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		g.Handler().ServeHTTP(w, req)
		return w
	}
	if call("/api/admin/accounts").Code != 404 {
		t.Fatal("admin exposed")
	}
	if got := call("/v1/responses"); !strings.Contains(got.Body.String(), "response.completed") {
		t.Fatal(got.Code, got.Body.String())
	}
	if e = g.WaitCaptures(ctx); e != nil {
		t.Fatal(e)
	}
	rows, _, e := st.AGYRequestPage(ctx, 0, time.Now().Add(time.Hour).UnixMilli(), nil, 10)
	if e != nil || len(rows) != 1 || rows[0].Usage.Total != 9 || rows[0].RelayPath != "/v1/responses" || rows[0].Failed {
		t.Fatalf("usage mismatch %+v %v", rows, e)
	}
	if e = g.keys.SwitchRelay(ctx, false); e != nil {
		t.Fatal(e)
	}
	check(false)
	if call("/v1/responses").Body.String() != "original" {
		t.Fatal("not restored")
	}
}

func TestRelayModelPolicy(t *testing.T) {
	g, st, _ := captureGatewayForTest(t, "http://127.0.0.1")
	p := store.RelayPolicy{"demo": {Hide: true, Aliases: []string{"alt"}, Cap: "medium"}, "off": {Disabled: true}}
	if e := st.SaveRelayPolicy(context.Background(), p); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct{ body, want string }{
		{`{"model":"demo"}`, ""},
		{`{"model":"off"}`, ""},
		{`{"model":"alt","reasoning":{"effort":"high","summary":"auto"}}`, `{"model":"alt","reasoning":{"effort":"medium","summary":"auto"}}`},
		{`{"model":"alt","reasoning":{"effort":"low"}}`, `{"model":"alt","reasoning":{"effort":"low"}}`},
		{`{"model":"alt"}`, `{"model":"alt","reasoning":{"effort":"medium"}}`},
	} {
		r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(tc.body))
		cleanup, e := g.applyRelayPolicy(r, nil)
		if cleanup != nil {
			defer cleanup()
		}
		if tc.want == "" {
			if e != errRelayDisabled {
				t.Fatal(e)
			}
			continue
		}
		if e != nil {
			t.Fatal(e)
		}
		b, e := io.ReadAll(r.Body)
		if e != nil || string(b) != tc.want {
			t.Fatal(string(b), e)
		}
	}
	data, e := relayModelList([]byte(`{"data":[{"id":"demo"},{"id":"off"},{"id":"alt"},{"id":"real"}],"models":[{"slug":"demo"},{"slug":"alt"},{"slug":"real"}]}`), p)
	if e != nil || string(data) != `{"data":[{"id":"real"}],"models":[{"slug":"real"}]}` {
		t.Fatal(string(data), e)
	}
}
