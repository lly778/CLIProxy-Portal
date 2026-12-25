package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cliproxy-portal/internal/config"
	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/relay"
	"cliproxy-portal/internal/service"
	"cliproxy-portal/internal/store"
)

type healthReconcileCPAMP struct {
	cpamp.API
	err error
}

func (f *healthReconcileCPAMP) ListAPIKeys(context.Context) ([]string, error) {
	return nil, f.err
}

func TestKeyReconcileHealthView(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "portal.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	fake := &healthReconcileCPAMP{}
	s := &Server{Cfg: config.Config{TimeZone: time.UTC}, Keys: service.NewKeys(db, fake)}
	if v := s.keyReconcileHealthView(); v.Component != "Key 对账" || v.Status != "warning" || v.StatusLabel != "未检查" || v.Metric != "等待检查" || v.CheckedAt != "—" {
		t.Fatalf("unchecked reconcile view = %+v", v)
	}
	for _, tc := range []struct {
		failed                bool
		status, label, metric string
	}{
		{false, "healthy", "正常", "对账正常"}, {true, "warning", "正在重试", "正在重试"}, {false, "healthy", "正常", "对账正常"},
	} {
		fake.err = nil
		if tc.failed {
			fake.err = errors.New("upstream unavailable")
		}
		_ = s.Keys.Reconcile(t.Context())
		if v := s.keyReconcileHealthView(); v.Status != tc.status || v.StatusLabel != tc.label || v.CheckedAt == "" || v.Metric != tc.metric || v.Message == "" {
			t.Fatalf("reconcile view = %+v, want %s/%s", v, tc.status, tc.label)
		}
	}
}

func TestReadDatabaseSpace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "portal.db")
	for name, size := range map[string]int{"": 2048, "-wal": 512, "-shm": 32} {
		if err := os.WriteFile(path+name, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	space, err := readDatabaseSpace(path)
	if err != nil {
		t.Fatal(err)
	}
	if space.main != 2048 || space.wal != 512 || space.shm != 32 || space.total() != 2592 {
		t.Fatalf("database space = %+v, total %d", space, space.total())
	}
	if err := os.Remove(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	space, err = readDatabaseSpace(path)
	if err != nil || space.wal != 0 || space.total() != 2080 {
		t.Fatalf("database without WAL = %+v, error %v", space, err)
	}
	if _, err := readDatabaseSpace(path + ".missing"); err == nil {
		t.Fatal("missing main database should fail")
	}
	if got := fileSizeLabel(1536); got != "1.5 KB" {
		t.Fatalf("size label = %q", got)
	}
}

func TestSingleBackendKeyHealth(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "portal.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var cprDown atomic.Bool
	cpr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cprDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"code":200,"data":{"items":[],"total":0}}`))
	}))
	defer cpr.Close()
	fake := &healthReconcileCPAMP{err: errors.New("offline")}
	s := &Server{Cfg: config.Config{TimeZone: time.UTC}, Keys: service.NewKeys(db, fake)}
	s.Keys.Relay, err = relay.Open(cpr.URL, "secret", true)
	if err != nil {
		t.Fatal(err)
	}
	check := func(backend string) {
		t.Helper()
		if err := s.Keys.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		v := s.keyReconcileHealthView()
		if v.Status != "healthy" || v.StatusLabel != "正常" || v.Metric != "对账正常" || v.Message != "门户已核对 "+backend+" 的有效 Key" {
			t.Fatalf("incorrect %s coverage: %+v", backend, v)
		}
	}
	check("CPR")
	fake.err = nil
	check("CPA 和 CPR")
	cprDown.Store(true)
	if err := s.Keys.Reconcile(t.Context()); err == nil || s.keyReconcileHealthView().Status == "healthy" {
		t.Fatal("unavailable selected backend shown as healthy")
	}
	s.Keys.Relay.Publish(false)
	check("CPA")
}

func TestCPRDatabaseAndRuntimeStorage(t *testing.T) {
	s := &Server{Cfg: config.Config{TimeZone: time.UTC}, Keys: &service.Keys{Relay: &relay.Remote{}}}
	now := time.Now()
	n := int64(42)
	m := hostLogMetrics{GeneratedAt: now, CPRBytes: map[string]*int64{"postgres": &n, "redis": &n, "data": &n, "logs": &n, "app_log": &n, "postgres_log": &n, "redis_log": &n},
		CPRHealth: map[string]string{"postgres": "healthy", "redis": "healthy", "app": "healthy"}}
	v := s.appendCPRStorage(nil, m, now)
	if len(v) != 3 || v[0].StorageBytes != 42 || v[1].StorageBytes != 42 || v[2].StorageBytes != 210 {
		t.Fatalf("wrong sizes %+v", v)
	}
	other := v[0]
	other.Component = "交互记录存储"
	cards, detail := compactStorageViews(append(v, other))
	if len(cards) != 1 || cards[0].StorageBytes != 84 || cards[0].Message != "PostgreSQL 42 B · Redis 42 B" || cards[0].Status != "healthy" ||
		detail == nil || detail.StorageBytes != 252 || len(detail.Items) != 2 || detail.Items[0].Component != cprRuntimeStorage || detail.Status != "healthy" {
		t.Fatalf("incorrect grouping %+v %+v", cards, detail)
	}
	m.CPRHealth["redis"] = "unhealthy"
	cards, detail = compactStorageViews(s.appendCPRStorage(nil, m, now))
	if cards[0].Status != "error" || !strings.Contains(cards[0].Message, "Redis 42 B（异常）") || detail.Status != "healthy" {
		t.Fatal("Redis fault was lost or applied to unrelated storage")
	}
	for key := range m.CPRHealth {
		m.CPRHealth[key] = "stopped"
	}
	cards, detail = compactStorageViews(append(s.appendCPRStorage(nil, m, now), other))
	if cards[0].Status != "stopped" || cards[0].StatusLabel != "已停用" || cards[0].StorageBytes != 84 ||
		detail.Status != "healthy" || detail.StorageBytes != 252 || detail.Items[0].Status != "stopped" {
		t.Fatalf("inactive CPR should preserve storage sizes: %+v %+v", cards, detail)
	}
	s.Keys.Relay.Publish(true)
	cards, detail = compactStorageViews(s.appendCPRStorage(nil, m, now))
	if cards[0].Status != "error" || detail.Status != "error" {
		t.Fatal("stopped active CPR not marked as an error")
	}
	for key := range m.CPRHealth {
		m.CPRHealth[key] = "healthy"
	}
	delete(m.CPRBytes, "data")
	v = s.appendCPRStorage(nil, m, now)
	if v[2].StorageSizeKnown || v[2].Status != "warning" || !v[0].StorageSizeKnown {
		t.Fatalf("missing data shown as zero %+v", v)
	}
	cards, detail = compactStorageViews(v)
	if detail.Metric != "—" || detail.Status != "warning" || cards[0].Metric != "84 B" {
		t.Fatal("missing runtime metrics must not affect database total")
	}
	delete(m.CPRBytes, "postgres")
	cards, _ = compactStorageViews(s.appendCPRStorage(nil, m, now))
	if cards[0].Metric != "—" || cards[0].Status != "warning" || !strings.Contains(cards[0].Message, "Redis 42 B") {
		t.Fatal("partial database total shown as complete or Redis size lost")
	}
	s.Keys.Relay = nil
	if len(s.appendCPRStorage(nil, m, now)) != 0 {
		t.Fatal("unconfigured CPR visible")
	}
}

func TestHostLogMetricsViews(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host-log-metrics.json")
	write := func(generatedAt time.Time) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{
			"generated_at":           generatedAt,
			"cpa_main_log_bytes":     1048576,
			"cpa_response_log_bytes": 2097152,
			"container_log_bytes":    map[string]any{"portal": 1024, "cpamp": 2048, "cpa": 1024},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, payload, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(time.Now().UTC())
	s := &Server{Cfg: config.Config{HostLogMetricsPath: path, TimeZone: time.UTC}}
	views := s.hostLogHealthViews(s.hostMetrics())
	if len(views) != 3 || views[0].Metric != "1.0 MB" || views[1].Metric != "2.0 MB" || views[2].Metric != "4.0 KB" || !strings.Contains(views[2].Message, "CPAMP 2.0 KB") {
		t.Fatalf("host log views = %#v", views)
	}
	write(time.Now().Add(-10 * time.Minute))
	views = s.hostLogHealthViews(s.hostMetrics())
	if views[0].Metric != "—" || views[0].Status != "warning" {
		t.Fatalf("stale host log view = %#v", views[0])
	}
}

func TestDatabaseHealthViewShowsDiskUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "portal.db")
	st, err := store.Open(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &Server{Cfg: config.Config{DatabasePath: path, TimeZone: time.UTC}, Store: st}
	v := s.databaseHealthView(t.Context())
	if v.Status != "healthy" || v.Metric == "—" || !strings.Contains(v.Message, "含主文件、WAL 和 SHM") {
		t.Fatalf("database health = %+v", v)
	}
}

func TestCPAMPDatabaseSize(t *testing.T) {
	got, err := cpampDatabaseSize(json.RawMessage(`{"databaseBytes":638275584,"walBytes":61865952,"shmBytes":32768,"totalBytes":700174304}`))
	if err != nil || got != 700174304 {
		t.Fatalf("CPAMP total = %d, %v", got, err)
	}
	got, err = cpampDatabaseSize(json.RawMessage(`{"databaseBytes":1024,"walBytes":512}`))
	if err != nil || got != 1536 {
		t.Fatalf("CPAMP fallback total = %d, %v", got, err)
	}
	if _, err = cpampDatabaseSize(json.RawMessage(`{"checkpoint":{}}`)); err == nil {
		t.Fatal("missing CPAMP size should fail")
	}
}

func TestCPAMPDatabaseHealthView(t *testing.T) {
	manager := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			t.Errorf("CPAMP path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"service":"manager-server","database":{"totalBytes":1048576}}`))
	}))
	defer manager.Close()
	client, err := cpamp.New(manager.URL, "test-admin-key")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Cfg: config.Config{TimeZone: time.UTC}, Keys: service.NewKeys(nil, client)}
	v := s.cpampDatabaseHealthView(t.Context(), hostLogMetrics{})
	if v.Status != "healthy" || v.Metric != "1.0 MB" {
		t.Fatalf("CPAMP database health = %+v", v)
	}
}

func TestStoppedCPAMPStorageRequiresCleanStopAndActiveCPR(t *testing.T) {
	manager := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer manager.Close()
	client, err := cpamp.New(manager.URL, "test-admin-key")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Cfg: config.Config{TimeZone: time.UTC}, Keys: service.NewKeys(nil, client)}
	s.Keys.Relay = &relay.Remote{}
	size := int64(1048576)
	m := hostLogMetrics{GeneratedAt: time.Now(), CPAMPHealth: "stopped", CPAMPBytes: &size}
	if v := s.cpampDatabaseHealthView(t.Context(), m); v.Status != "error" {
		t.Fatalf("selected CPA failure suppressed: %+v", v)
	}
	s.Keys.Relay.Publish(true)
	if v := s.cpampDatabaseHealthView(t.Context(), m); v.Status != "stopped" || v.StatusLabel != "已停用" || v.Metric != "1.0 MB" {
		t.Fatalf("inactive CPAMP: %+v", v)
	}
	m.CPAMPHealth = "unhealthy"
	if v := s.cpampDatabaseHealthView(t.Context(), m); v.Status != "error" {
		t.Fatalf("crash suppressed: %+v", v)
	}
}

func TestCaptureHealthViewShowsDirectoryUsage(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "shared"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, size := range map[string]int{"message.request.enc": 1024, filepath.Join("shared", "blob.enc"): 512} {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{Cfg: config.Config{TimeZone: time.UTC, GatewayListenAddr: ":18318", GatewayCaptureDir: dir}}
	v := s.captureHealthView()
	if v.Status != "healthy" || v.Metric != "1.5 KB" || !strings.Contains(v.Message, "存储可写") {
		t.Fatalf("capture health = %+v", v)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("capture probe left a temporary file: %v, %v", entries, err)
	}
}

func TestGatewayHealthView(t *testing.T) {
	var gatewayStatus atomic.Int32
	gatewayStatus.Store(http.StatusUnauthorized)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("gateway path = %q", r.URL.Path)
		}
		w.WriteHeader(int(gatewayStatus.Load()))
	}))
	defer gateway.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("upstream path = %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer upstream.Close()
	dir := t.TempDir()
	s := &Server{Cfg: config.Config{
		TimeZone:          time.UTC,
		GatewayListenAddr: strings.TrimPrefix(gateway.URL, "http://"),
		CPAUpstreamURL:    upstream.URL,
		GatewayCaptureDir: dir,
	}}
	v := s.gatewayHealthView(t.Context())
	if v.Status != "healthy" || v.Metric != "服务可用" || !strings.Contains(v.Message, "网关鉴权正常") {
		t.Fatalf("gateway health = %+v", v)
	}
	upstreamView := s.cpaUpstreamHealthView(t.Context())
	if upstreamView.Status != "healthy" || upstreamView.Metric != "服务可用" {
		t.Fatalf("CPA upstream health = %+v", upstreamView)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("health probe left capture files: %v, %v", entries, err)
	}
	gatewayStatus.Store(http.StatusOK)
	v = s.gatewayHealthView(t.Context())
	if v.Status != "error" || !strings.Contains(v.Message, "网关鉴权异常") {
		t.Fatalf("gateway without auth = %+v", v)
	}
	gatewayStatus.Store(http.StatusUnauthorized)
	upstream.Close()
	upstreamView = s.cpaUpstreamHealthView(t.Context())
	if upstreamView.Status != "error" || !strings.Contains(upstreamView.Message, "CPA 模型接口不可达") {
		t.Fatalf("CPA upstream down = %+v", upstreamView)
	}
	s.Cfg.GatewayListenAddr = ""
	v = s.gatewayHealthView(t.Context())
	if v.StatusLabel != "未启用" {
		t.Fatalf("disabled gateway health = %+v", v)
	}
}

func TestGatewayProbeURL(t *testing.T) {
	if got, err := gatewayProbeURL(":18318"); err != nil || got != "http://127.0.0.1:18318/v1/models" {
		t.Fatalf("gateway probe URL = %q, %v", got, err)
	}
	if got, err := cpaProbeURL("http://cpa:8317/prefix"); err != nil || got != "http://cpa:8317/prefix/v1/models" {
		t.Fatalf("CPA probe URL = %q, %v", got, err)
	}
	if _, err := cpaProbeURL("http://user:secret@cpa:8317"); err == nil {
		t.Fatal("CPA probe URL must reject embedded credentials")
	}
}
