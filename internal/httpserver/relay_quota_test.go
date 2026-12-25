package httpserver

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cliproxy-portal/internal/relay"
	"cliproxy-portal/internal/service"
	"cliproxy-portal/internal/webui"
)

func TestRelayQuotaUsesCodexRows(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := `{"configRevision":1,"modelMappings":{}}`
		if r.URL.Path == "/api/admin/accounts" {
			data = `{"page":{"total":2},"items":[{"planTypeDisplay":"ProLite","quota":{"windows":[{"windowSeconds":604800,"usedPercent":5,"resetAt":"2027-01-01T03:27:54+08:00"}]}},{"planTypeDisplay":"Plus","quota":{"windows":[{"windowSeconds":18000,"usedPercent":92},{"windowSeconds":604800,"usedPercent":65,"stale":true}]}}]}`
		}
		fmt.Fprintf(w, `{"code":200,"data":%s}`, data)
	}))
	defer srv.Close()
	remote, err := relay.Open(srv.URL, "test", true)
	if err != nil {
		t.Fatal(err)
	}
	s := Server{Keys: &service.Keys{Relay: remote}}
	s.Cfg.TimeZone = time.FixedZone("CST", 8*3600)
	v := webui.AdminUpstreamsView{HideChannel: true}
	s.loadRelay(httptest.NewRequest("GET", "/admin/upstreams", nil), &v)
	renderer, err := webui.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err = renderer.Execute(&b, webui.PageAdminUpstreams, v); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Pro Lite", "PLUS", "重置 2027-01-01 03:27", "重置 —", "上次同步", "quota-progress danger", "quota-progress warning", "quota-progress success", `aria-valuenow="8"`, `aria-valuenow="95"`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Count(b.String(), "5H额度剩余") != 1 || strings.Count(b.String(), "7D额度剩余") != 2 {
		t.Error("unexpected windows")
	}
}
