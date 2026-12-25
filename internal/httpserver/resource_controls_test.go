package httpserver

import (
	"cliproxy-portal/internal/agy"
	"cliproxy-portal/internal/config"
	"cliproxy-portal/internal/domain"
	"cliproxy-portal/internal/resourcecontrol"
	"cliproxy-portal/internal/service"
	"cliproxy-portal/internal/store"
	"cliproxy-portal/internal/webui"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResourceAdminAccessSaveAndTotalBudgets(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "portal.db")
	state := filepath.Join(dir, "resources")
	st, e := store.Open(db, true)
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	secret := []byte("01234567890123456789012345678901")
	accounts := service.NewAccounts(st, secret)
	password := "resource-admin-test-password"
	admin, e := accounts.CreateAdmin(t.Context(), "13900139000", "资源管理员", password, nil, "")
	if e != nil {
		t.Fatal(e)
	}
	user := domain.User{ID: "ordinary", Phone: "13800138000", Name: "普通用户", PasswordHash: admin.PasswordHash, Role: domain.RoleUser, Status: domain.StatusApproved, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if e = st.CreateUser(t.Context(), user); e != nil {
		t.Fatal(e)
	}
	var workerLimit atomic.Int64
	workerLimit.Store(3)
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+string(secret) {
			t.Error("worker settings request missing service authentication")
		}
		switch r.URL.Path {
		case "/internal/status":
			_ = json.NewEncoder(w).Encode(agy.Status{Ready: true, MaxSessions: int(workerLimit.Load())})
		case "/internal/resident-limit":
			var v struct {
				Limit int `json:"max_sessions"`
			}
			if json.NewDecoder(r.Body).Decode(&v) != nil || v.Limit < 0 || v.Limit > 16 {
				t.Error("invalid worker limit update")
			}
			workerLimit.Store(int64(v.Limit))
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer worker.Close()
	keys := service.NewKeys(st, &backupTestAPI{})
	keys.AGY, e = agy.NewClient(worker.URL, string(secret))
	if e != nil {
		t.Fatal(e)
	}
	s, e := New(config.Config{DatabasePath: db, BackupStateDir: filepath.Join(dir, "backup"), CookieName: "portal_session", TimeZone: time.UTC}, st, accounts, keys, secret, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if e != nil {
		t.Fatal(e)
	}
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	login := func(phone string) (*http.Client, string) {
		jar, _ := cookiejar.New(nil)
		c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		page := getBody(t, c, server.URL+"/login", 200)
		csrf := extract(t, page, `name="csrf_token" value="([^"]+)"`)
		postForm(t, c, server.URL+"/login", url.Values{"csrf_token": {csrf}, "phone": {phone}, "password": {password}}, 303)
		return c, csrf
	}
	anonymous := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	getBody(t, anonymous, server.URL+"/admin/system/resources/status", 303)
	getBody(t, anonymous, server.URL+"/admin/system/resources/history", 303)
	ordinary, _ := login(user.Phone)
	getBody(t, ordinary, server.URL+"/admin/system/resources/status", 403)
	getBody(t, ordinary, server.URL+"/admin/system/resources/history", 403)
	postForm(t, ordinary, server.URL+"/admin/system/resources/save", url.Values{}, 403)
	client, _ := login(admin.Phone)
	page := getBody(t, client, server.URL+"/admin/system", 200)
	csrf := extract(t, page, `name="csrf_token" value="([^"]+)"`)
	if !strings.Contains(page, "观察模式") || !strings.Contains(page, "资源保护") || !strings.Contains(page, "AGY 常驻对话上限（个）") || strings.Contains(page, "resource-body") || strings.Contains(page, "name=\"body_mb\"") {
		t.Fatal("default panel missing")
	}
	if _, e = os.Stat(state); !os.IsNotExist(e) {
		t.Fatal("read-only page created resource state")
	}
	for _, action := range []string{"save"} {
		postForm(t, client, server.URL+"/admin/system/resources/"+action, url.Values{"csrf_token": {"wrong"}, "admin_password": {password}}, 403)
	}
	form := url.Values{"csrf_token": {csrf}, "revision": {"1"}, "mode": {"enforce"}, "global": {"2"}, "per_user": {"1"}, "agy_resident_limit": {"3"}, "cpu_percent": {"90"}, "memory_mb": {"805.306368"}}
	form["global"] = []string{"2", "3"}
	postForm(t, client, server.URL+"/admin/system/resources/save", form, 400)
	form.Set("global", "2")
	s.limit = newLimiter()
	postForm(t, client, server.URL+"/admin/system/resources/save", form, 303)
	p, e := st.ResourcePolicy(t.Context())
	if e != nil || p.Revision != 2 || p.Mode != "enforce" || p.AGYResidentLimit != 3 || p.MemoryMB != 805.306368 || s.Resources.Policy().Mode != "enforce" {
		t.Fatal("save not active", p, e)
	}
	if _, e = os.Stat(state); !os.IsNotExist(e) {
		t.Fatal("settings save created host state")
	}
	form.Set("global", "3")
	postForm(t, client, server.URL+"/admin/system/resources/save", form, 303)
	p, _ = st.ResourcePolicy(t.Context())
	if p.Global != 2 {
		t.Fatal("stale editor overwrote settings")
	}
	used := 120.0
	m := resourcecontrol.Metrics{At: time.Now(), HostID: "cpa-suite", CPUCount: 1, CPUPercent: 12.3, TotalMiB: 926, AvailableMiB: 410, SuiteUsedMiB: &used}
	s.Resources.UpdateMetrics(m, time.Now())
	form.Set("revision", "2")
	form.Set("memory_mb", "970.981376")
	postForm(t, client, server.URL+"/admin/system/resources/save", form, 303)
	p, _ = st.ResourcePolicy(t.Context())
	if p.Revision != 2 || p.MemoryMB != 805.306368 {
		t.Fatal("impossible total budget saved")
	}
	page = getBody(t, client, server.URL+"/admin/system", 200)
	if strings.Contains(page, "最近保护记录") || strings.Contains(page, "resource-save-password") || strings.Contains(page, "portal_memory") || strings.Contains(page, "cpa_memory") || strings.Contains(page, "CPA 套件 CPU") || !strings.Contains(page, "整机 CPU 使用率上限") || !strings.Contains(page, "整机已用内存") || !strings.Contains(page, "541 / 805 MB") || !strings.Contains(page, "整机可用 430 / 971 MB") {
		t.Fatal("panel does not display whole-machine usage and availability")
	}
	// Decimal MB settings persist exact byte limits and round-trip unchanged.
	form.Set("memory_mb", "800")
	form.Set("agy_resident_limit", "5")
	postForm(t, client, server.URL+"/admin/system/resources/save", form, 303)
	p, _ = st.ResourcePolicy(t.Context())
	v := s.resourceView(t.Context())
	if p.Revision != 3 || p.AGYResidentLimit != 5 || workerLimit.Load() != 5 || p.MemoryMB != 800 || v.MemoryMB != 800 {
		t.Fatalf("decimal MB settings changed their byte limits: %+v / %+v", p, v)
	}
	form.Set("revision", "3")
	form.Set("memory_mb", "906.981376") // Host total minus exactly 64 decimal MB.
	postForm(t, client, server.URL+"/admin/system/resources/save", form, 303)
	p, _ = st.ResourcePolicy(t.Context())
	if p.Revision != 4 || p.MemoryMB != 906.981376 {
		t.Fatalf("64 MB headroom boundary rejected: %+v", p)
	}
	form.Set("revision", "4")
	for _, invalid := range []string{"906.981377", "NaN", "+Inf", "-0.1"} {
		form.Set("memory_mb", invalid)
		postForm(t, client, server.URL+"/admin/system/resources/save", form, 303)
		p, _ = st.ResourcePolicy(t.Context())
		if p.Revision != 4 {
			t.Fatalf("invalid MB limit saved: %s", invalid)
		}
	}
	form.Set("memory_mb", "906.981376")
	for _, invalid := range []string{"-1", "17", "1.5"} {
		form.Set("agy_resident_limit", invalid)
		postForm(t, client, server.URL+"/admin/system/resources/save", form, 303)
		p, _ = st.ResourcePolicy(t.Context())
		if p.Revision != 4 || workerLimit.Load() != 5 {
			t.Fatal("invalid resident limit applied", invalid)
		}
	}
	form.Set("agy_resident_limit", "5")
	// Values shown in the table are escaped, including user-controlled names.
	s.Resources.Record("<script>bad</script>", "global_concurrency")
	s.Resources.FlushEvents(t.Context())
	page = getBody(t, client, server.URL+"/admin/system", 200)
	if strings.Contains(page, "<script>bad</script>") || strings.Contains(page, "资源保护拦截") || strings.Contains(page, "audit-result-cell") {
		t.Fatal("protection events or result column remain in system logs")
	}
	requests := getBody(t, client, server.URL+"/admin/requests", 200)
	if strings.Contains(requests, "<script>bad</script>") || !strings.Contains(requests, "&lt;script&gt;bad&lt;/script&gt;") || !strings.Contains(requests, "已拦截") || !strings.Contains(requests, "HTTP 429") {
		t.Fatalf("protection request log missing or unsafe: escaped=%v blocked=%v code=%v", strings.Contains(requests, "&lt;script&gt;bad&lt;/script&gt;"), strings.Contains(requests, "已拦截"), strings.Contains(requests, "HTTP 429"))
	}
	for _, field := range []string{"global", "per_user", "cpu_percent", "memory_mb", "agy_resident_limit"} {
		form.Set(field, "0")
	}
	postForm(t, client, server.URL+"/admin/system/resources/save", form, 303)
	saved, e := st.ResourcePolicy(t.Context())
	if e != nil || saved.Global != 0 || saved.PerUser != 0 || saved.CPUPercent != 0 || saved.MemoryMB != 0 || saved.AGYResidentLimit != 0 {
		t.Fatal("zero limits did not persist", saved, e)
	}
	if s.resourceView(t.Context()).AGYResident != "0 / 不限" {
		t.Fatal("zero resident setting displayed as zero capacity")
	}
	if s.resourceView(t.Context()).Active != "0 / 不限" {
		t.Fatal("unlimited concurrency displayed as zero capacity")
	}
	if s.resourceView(t.Context()).Memory != "541 MB / 不限" {
		t.Fatal("unlimited memory displayed as zero capacity")
	}
	response, e := client.Get(server.URL + "/admin/system/resources/status")
	if e != nil {
		t.Fatal(e)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.Header.Get("Cache-Control") != "no-store" || !json.Valid(body) || strings.Contains(string(body), password) || strings.Contains(string(body), admin.PasswordHash) {
		t.Fatal("unsafe status response")
	}
	restarted, e := New(s.Cfg, st, accounts, s.Keys, secret, s.Logger)
	if e != nil {
		t.Fatal(e)
	}
	if restarted.Resources.Snapshot().Rejected != 0 || restarted.resourceView(t.Context()).Rejected != "1" {
		t.Fatal("seven-day counters were reset with the controller")
	}
	historyResponse, e := client.Get(server.URL + "/admin/system/resources/history")
	if e != nil {
		t.Fatal(e)
	}
	historyBody, _ := io.ReadAll(historyResponse.Body)
	historyResponse.Body.Close()
	var history struct {
		From          time.Time              `json:"from"`
		To            time.Time              `json:"to"`
		SampleSeconds int                    `json:"sample_seconds"`
		Points        []resourceHistoryPoint `json:"points"`
	}
	if e := json.Unmarshal(historyBody, &history); e != nil || historyResponse.StatusCode != 200 || historyResponse.Header.Get("Cache-Control") != "no-store" || len(history.Points) != 1 || history.Points[0].UsedMB != 541.065216 || history.To.Sub(history.From) != time.Hour || time.Since(history.To) > time.Minute || history.SampleSeconds != 10 {
		t.Fatalf("history did not return the current rolling hour: %s, %v", historyBody, e)
	}
	// External host metrics drive CPU, memory protection, availability and history together.
	s.Cfg.HostMetricsPath = "/data/esxi-metrics.json"
	host := m
	// The controller discards equal timestamps. Consecutive time.Now calls
	// can share a tick on Windows, even with a local HTTP request in between.
	host.At, host.CPUPercent, host.HostTotalMiB = m.At.Add(time.Millisecond), 12.2, 24420
	hostUsed := 14000.0
	host.HostUsedMiB = &hostUsed
	s.Resources.UpdateMetrics(host, host.At)
	view := s.resourceView(t.Context())
	if !view.ESXi || view.CPU != "12.2%" || view.Memory != "14680 MB / 不限" || view.Available != "宿主机可用 10926 / 25606 MB" {
		t.Fatal("external whole-machine memory scope is inconsistent", view)
	}
	hostPage := getBody(t, client, server.URL+"/admin/system", 200)
	for _, label := range []string{"宿主机 CPU", "宿主机内存（右轴 MB）", "宿主机已用内存"} {
		if !strings.Contains(hostPage, label) {
			t.Fatal("ESXi labels missing", label)
		}
	}
	s.Cfg.HostMetricsPath = ""
	limited := saved
	limited.MemoryMB = 768
	s.Resources.SetPolicy(limited)
	hot := m
	hot.At, hot.AvailableMiB = host.At.Add(time.Millisecond), 100
	hotUsed := 800.0
	hot.SuiteUsedMiB = &hotUsed
	s.Resources.UpdateMetrics(hot, hot.At)
	if view := s.resourceView(t.Context()); view.StateClass != "danger" || !strings.Contains(view.State, "暂停新请求") || !strings.Contains(view.StateHelp, "自动接收新请求") {
		t.Fatalf("missing resource error presentation: %+v", view)
	}
	s.Resources.SetPolicy(saved)
	// Optional browser-review fixture; contains synthetic test data only.
	if out := os.Getenv("PORTAL_TEST_UI_DIR"); out != "" {
		if e = os.MkdirAll(filepath.Join(out, "static"), 0700); e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(filepath.Join(out, "index.html"), []byte(page), 0600); e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(filepath.Join(out, "requests.html"), []byte(requests), 0600); e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(filepath.Join(out, "status.json"), body, 0600); e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(filepath.Join(out, "history.json"), historyBody, 0600); e != nil {
			t.Fatal(e)
		}
		entries, _ := fs.ReadDir(webui.Assets(), ".")
		for _, entry := range entries {
			if !entry.IsDir() {
				b, e := fs.ReadFile(webui.Assets(), entry.Name())
				if e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(filepath.Join(out, "static", entry.Name()), b, 0600); e != nil {
					t.Fatal(e)
				}
			}
		}
	}
}
