package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/domain"
	"cliproxy-portal/internal/relay"
	"cliproxy-portal/internal/store"
)

type offlineUsage struct{ *relayCPA }

func (offlineUsage) Analytics(context.Context, cpamp.AnalyticsRequest) (cpamp.AnalyticsResponse, error) {
	return cpamp.AnalyticsResponse{}, errors.New("CPAMP down")
}

func parityKeys(t *testing.T, api cpamp.API, raw string) (*Keys, domain.User) {
	t.Helper()
	_, st := accountsForTest(t)
	now := time.Now().UTC().Truncate(time.Second)
	u := domain.User{ID: "usr_relay_a", Phone: "13800000000", Name: "Tester", Role: domain.RoleUser, Status: domain.StatusApproved, PasswordHash: "hash", CreatedAt: now.Add(-time.Hour), UpdatedAt: now}
	if err := st.CreateUser(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateKey(t.Context(), domain.APIKey{ID: "key-a", UserID: u.ID, Hash: cpamp.HashAPIKey(raw), Alias: "local", LastFour: "test", Status: "active", IssuedAt: u.CreatedAt}); err != nil {
		t.Fatal(err)
	}
	k := NewKeys(st, api)
	k.Now = func() time.Time { return now }
	return k, u
}

func TestRelayNativeIngestionAndOfflineHistory(t *testing.T) {
	ctx := t.Context()
	raw := "portal-test"
	hash := cpamp.HashAPIKey(raw)
	k, u := parityKeys(t, offlineUsage{&relayCPA{keys: []string{raw}}}, raw)
	now := k.Now()
	var details atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "secret" || r.Method != "GET" {
			t.Error("non-read-only access")
		}
		switch r.URL.Path {
		case "/api/admin/usage/records":
			if r.URL.Query().Get("status") != "all" || r.URL.Query().Get("pageSize") != "100" {
				t.Error("incomplete scope")
			}
			var items []map[string]any
			for i, id := range []string{"paired", "native", "gone"} {
				row := map[string]any{"id": id, "logicalOutcome": "succeeded", "route": "/v1/responses", "requestedModel": "alias", "upstreamModel": "actual", "createdAt": now.Add(time.Duration(i-6) * time.Minute), "clientStatusCode": 200, "latencyMs": 123, "tokenDetails": map[string]int{"inputTokens": 10, "outputTokens": i, "totalTokens": 10 + i}}
				if i == 1 {
					row["logicalOutcome"] = "failed"
					row["upstreamStatusCode"] = 429
				}
				items = append(items, row)
			}
			json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"total": 3, "pageSize": 100, "currentPage": 1, "items": items}})
		case "/api/admin/usage/records/detail":
			details.Add(1)
			id := r.URL.Query().Get("id")
			if id == "paired" {
				t.Error("extra detail read for an exact match")
			}
			fmt.Fprintf(w, `{"code":200,"data":{"id":%q,"requestId":%q,"clientApiKeyId":%q,"responseId":%q}}`, id, id, id, id)
		case "/api/admin/client-keys":
			fmt.Fprint(w, `{"code":200,"data":{"items":[{"id":"native","enabled":true,"prefix":"portal"}],"total":1}}`)
		case "/api/admin/client-keys/reveal":
			fmt.Fprintf(w, `{"code":200,"data":{"plaintextKey":%q}}`, raw)
		default:
			t.Errorf("unexpected service %q", r.URL.Path)
		}
	}))
	defer server.Close()
	k.Relay, _ = relay.Open(server.URL, "secret", true)
	begin := now.Add(-6 * time.Minute)
	if err := k.Store.SaveGatewayRequestTiming(ctx, store.GatewayRequestTiming{ID: "timing1", UserID: u.ID, APIKeyHash: hash, CPARequestID: "cpr:timing1", StartedAt: begin, EndedAt: begin.Add(time.Second), TotalMS: 1000, Completed: false, StatusCode: 200, AGY: &store.AGYUsage{RelayID: "paired", RelayPath: "/v1/responses", Model: "alias", Requested: "alias"}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := k.SyncRelayUsage(ctx); err != nil {
			t.Fatal(err)
		}
	}
	status := k.RelaySyncStatus()
	if details.Load() != 2 || status.Summary.Gateway != 1 || status.Summary.Native != 1 || status.Summary.Interrupted != 1 || status.Summary.Unassigned != 1 || status.Failed {
		t.Fatal(details.Load(), status)
	}
	cursor, err := k.Store.RelayUsageCursor(ctx)
	if err != nil || !cursor.Equal(now) {
		t.Fatal("unbound key blocked sync", cursor, err)
	}
	page, err := k.GlobalRequests(ctx, 100)
	if err != nil || len(page.Items) != 2 || page.PortalNote != "" || !page.Items[0].PortalNative || page.Items[0].UpstreamHTTPStatus != 429 || page.Items[0].FailStatusCode == nil || *page.Items[0].FailStatusCode != 200 {
		t.Fatalf("offline page: %+v %v", page, err)
	}
	personal, err := k.UserRequests(ctx, u.ID, u.CreatedAt, 100)
	if err != nil || len(personal.Items) != 2 || personal.PortalNote != "" {
		t.Fatal("offline user page", personal.TotalCount, err)
	}
	interrupted := page.Items[1]
	if !interrupted.Failed || interrupted.FailStatusCode == nil || *interrupted.FailStatusCode != 200 || interrupted.FailSummary != "Connection interrupted or response incomplete" || interrupted.TotalTokens != 10 || interrupted.UpstreamOutcome != "succeeded" {
		t.Fatalf("transport and upstream state conflated: %+v", interrupted)
	}
	usage, err := k.GlobalUsage(ctx, now.Add(-time.Hour), now, 100)
	if err != nil || !usage.PortalOnly || usage.Summary == nil || usage.Summary.TotalCalls != 2 || usage.Summary.TotalTokens != 21 || len(usage.ModelStats) != 1 {
		t.Fatalf("incomplete local summary %+v %v", usage, err)
	}
	if usage.AGYUsageNote != "" || usage.TimingStats == nil || usage.TimingStats.Samples != 2 || usage.TimingStats.TotalMS != 1123 {
		t.Fatalf("incorrect local gateway/native timing: %+v, %q", usage.TimingStats, usage.AGYUsageNote)
	}
	stats, partial, err := k.APIKeyUsageWithCoverage(ctx, []string{hash}, now.Add(-time.Hour), now)
	if err != nil || !partial || len(stats) != 1 || stats[0].TotalTokens != 21 {
		t.Fatal(stats, partial, err)
	}
	if err = k.Store.BindRelayKey(ctx, "gone", hash); err != nil {
		t.Fatal(err)
	}
	if err = k.SyncRelayUsage(ctx); err != nil {
		t.Fatal(err)
	}
	status = k.RelaySyncStatus()
	if status.Summary.Unassigned != 0 || status.Summary.Native != 2 {
		t.Fatal(status)
	}
	v, err := k.Store.ActiveKey(ctx, u.ID)
	if err != nil || !v.LastSeenAt.Equal(now.Add(-4*time.Minute)) {
		t.Fatal("last use", v.LastSeenAt, err)
	}
	if err = k.Store.SetKeyLastSeen(ctx, hash, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	v, _ = k.Store.ActiveKey(ctx, u.ID)
	if !v.LastSeenAt.Equal(now.Add(-4 * time.Minute)) {
		t.Fatal("last use regressed")
	}
}

func TestPortalOnlyUsageTimingScopeAndBuckets(t *testing.T) {
	ctx := t.Context()
	raw := "portal-timings"
	k, user := parityKeys(t, offlineUsage{&relayCPA{keys: []string{raw}}}, raw)
	k.Relay, _ = relay.Open("http://cpr.invalid", "secret", true)
	now := k.Now()
	start := domain.UsageBucketStart(now, 3, k.UsageTimingLocation).Add(-6 * time.Hour)
	save := func(id, key string, offset, elapsed time.Duration, local bool) {
		t.Helper()
		at := start.Add(offset)
		read, first := elapsed.Milliseconds()/10, elapsed.Milliseconds()/4
		row := store.GatewayRequestTiming{ID: id, UserID: user.ID, APIKeyHash: cpamp.HashAPIKey(key), CPARequestID: id,
			RequestReadMS: &read, ResponseStartedMS: &first,
			StartedAt: at, EndedAt: at.Add(elapsed), TotalMS: elapsed.Milliseconds(), Completed: true, StatusCode: 200}
		if local {
			row.AGY = &store.AGYUsage{Model: "agy/test"}
			if id == "second" {
				row.AGY = &store.AGYUsage{Model: "cpr-model", RelayID: id, RelayPath: "/v1/responses"}
			}
		}
		if err := k.Store.SaveGatewayRequestTiming(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	save("first", raw, time.Minute, time.Second, true)
	save("second", raw, time.Hour, 2*time.Second, true)
	save("third", raw, time.Hour+time.Minute, 6*time.Second, true)
	save("other-key", "other", 3*time.Hour, 11*time.Second, true)
	save("cpa-history", raw, 4*time.Hour, time.Minute, false)
	from := now.Add(-7 * 24 * time.Hour)
	want := domain.GatewayTimingTotal{BucketMS: start.UnixMilli(), Samples: 3, TotalMS: 9000, StageSamples: 3, UploadMS: 900, WaitMS: 1350, ResponseMS: 6750}
	personal, err := k.Usage(ctx, user.ID, from, now, 1)
	if stats := personal.TimingStats; err != nil || stats == nil || len(stats.Buckets) != 1 || stats.Buckets[0] != want ||
		!strings.Contains(personal.AGYUsageNote, "3 条成功请求") || strings.Contains(personal.AGYUsageNote, "CPAMP") {
		t.Fatalf("personal timings=%+v note=%q err=%v", stats, personal.AGYUsageNote, err)
	}
	global, err := k.GlobalUsage(ctx, from, now, 1)
	if stats := global.TimingStats; err != nil || stats == nil || stats.Samples != 4 || stats.TotalMS != 20000 || len(stats.Buckets) != 2 ||
		stats.Buckets[0] != want || stats.Buckets[1].BucketMS != start.Add(3*time.Hour).UnixMilli() || stats.Buckets[1].Samples != 1 ||
		stats.Buckets[1].StageSamples != 1 || stats.Buckets[1].UploadMS != 1100 || stats.Buckets[1].WaitMS != 1650 || stats.Buckets[1].ResponseMS != 8250 {
		t.Fatalf("global timings=%+v err=%v", stats, err)
	}
	k.Relay.Publish(false)
	if k.LocalUsageNotice() == "" {
		t.Fatal("missing history for the selected CPA backend should still be reported")
	}
}

func TestRelayCanceledRequestLogReasons(t *testing.T) {
	ctx := t.Context()
	raw := "portal-cancel-test"
	hash := cpamp.HashAPIKey(raw)
	k, u := parityKeys(t, offlineUsage{&relayCPA{keys: []string{raw}}}, raw)
	k.Relay, _ = relay.Open("http://cpr.invalid", "secret", true)
	start := k.Now().Add(-5 * time.Minute)
	if err := k.Store.SaveGatewayRequestTiming(ctx, store.GatewayRequestTiming{
		ID: "canceled", UserID: u.ID, APIKeyHash: hash, CPARequestID: "cpr:canceled",
		StartedAt: start, EndedAt: start.Add(time.Second), TotalMS: 1000, Completed: true, StatusCode: 200,
		AGY: &store.AGYUsage{RelayID: "paired", RelayPath: "/v1/responses", Model: "actual"},
	}); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"paired", "direct"} {
		if _, err := k.Store.ApplyRelayReceipt(ctx, store.RelayReceipt{
			ID: id, KeyHash: hash, Model: "actual", StartedMS: start.Add(time.Duration(i) * time.Minute).UnixMilli(),
			DurationMS: 1000, Status: 200, Outcome: "cancelled", Path: "/v1/responses",
		}); err != nil {
			t.Fatal(err)
		}
	}
	page, err := k.GlobalRequests(ctx, 100)
	if err != nil || len(page.Items) != 2 || !page.Items[0].PortalNative || page.Items[1].PortalNative {
		t.Fatalf("unexpected canceled requests: %+v %v", page, err)
	}
	for _, item := range page.Items {
		if !item.Failed || item.FailStatusCode == nil || *item.FailStatusCode != 200 || item.FailSummary != "CPR request canceled" {
			t.Fatalf("unexpected cancellation summary: %+v", item)
		}
	}
}

func TestCPRVisibleModelsOnlyListsEnabledRealNames(t *testing.T) {
	ctx := t.Context()
	k, _ := parityKeys(t, &relayCPA{}, "portal-test")
	k.Relay, _ = relay.Open("http://127.0.0.1", "test", true)
	p := store.RelayPolicy{
		"gpt-6.2-sol":   {Disabled: true},
		"gpt-6.3-astra": {Aliases: []string{"gpt-6.2-sol", "legacy", "real"}, Cap: "high"},
		"real":          {},
		"hidden":        {Hide: true, Aliases: []string{"other"}},
	}
	if err := k.Store.SaveRelayPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
	models := []cpamp.Model{{ID: "gpt-6.2-sol"}, {ID: "gpt-6.3-astra", OwnedBy: "gateway"}, {ID: "LEGACY"}, {ID: "real"}, {ID: "REAL"}, {ID: "hidden"}, {ID: "other"}}
	for range 2 {
		var err error
		models, err = k.VisibleModels(ctx, models)
		if err != nil || len(models) != 2 || models[0].ID != "gpt-6.3-astra" || models[0].OwnedBy != "gateway" || models[1].ID != "real" {
			t.Fatal(models, err)
		}
	}
	if cap, blocked := p.Resolve("gpt-6.2-sol"); blocked || cap != "high" {
		t.Fatal("old alias no longer usable")
	}
}

func TestCPRInventoryDriftAndDashboard(t *testing.T) {
	raw := "portal-test"
	cp := &relayCPA{keys: []string{raw}}
	k, u := parityKeys(t, cp, raw)
	ctx := t.Context()
	var disabled, deleted atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/admin/client-keys":
			fmt.Fprint(w, `{"code":200,"data":{"total":2,"items":[{"id":"a","prefix":"portal","enabled":true},{"id":"extra","prefix":"other","enabled":true}]}}`)
		case "/api/admin/client-keys/reveal":
			if r.URL.Query().Get("id") != "a" {
				t.Error("unrelated key read")
			}
			fmt.Fprintf(w, `{"code":200,"data":{"plaintextKey":%q}}`, raw)
		case "/api/admin/client-keys/disable", "/api/admin/client-keys/delete":
			var in struct{ ID string }
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.ID != "a" {
				t.Error("unowned key would be modified")
			}
			if strings.HasSuffix(r.URL.Path, "disable") {
				disabled.Add(1)
			} else {
				deleted.Add(1)
			}
			fmt.Fprint(w, `{"code":200}`)
		case "/api/admin/settings":
			fmt.Fprint(w, `{"code":200,"data":{"configRevision":1,"modelMappings":{"alias":"demo"}}}`)
		case "/api/admin/accounts":
			fmt.Fprint(w, `{"code":200,"data":{"items":[{"id":"1","enabled":true,"status":"normal"},{"id":"2","enabled":false,"status":"disabled"}],"page":{"total":2}}}`)
		case "/v1/models":
			if r.URL.Query().Has("client_version") {
				fmt.Fprint(w, `{"models":[{"slug":"demo","default_reasoning_level":"high","supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}]}]}`)
			} else {
				fmt.Fprint(w, `{"data":[{"id":"demo"},{"id":"off"}]}`)
			}
		default:
			t.Error("unexpected request", r.URL.Path)
		}
	}))
	defer server.Close()
	k.Relay, _ = relay.Open(server.URL, "secret", true)
	if ok, err := k.RelayMappingsMatch(ctx); err != nil || ok {
		t.Fatal("missing drift", err)
	}
	p := store.RelayPolicy{"demo": {Cap: "low", Aliases: []string{"alias"}}, "off": {Disabled: true}}
	if err := k.Store.SaveRelayPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
	if ok, err := k.RelayMappingsMatch(ctx); err != nil || !ok {
		t.Fatal("mapping mismatch", err)
	}
	enabled, err := k.EnabledUpstreams(ctx)
	if err != nil || len(enabled) != 1 || enabled[0].Channel != "cpr" || enabled[0].Accounts != 1 || !enabled[0].ModelsReady || !slices.Equal(enabled[0].Models, []string{"demo"}) {
		t.Fatalf("dashboard %+v %v", enabled, err)
	}
	catalog, err := k.relayCatalog(ctx)
	if err != nil || len(catalog) != 2 || len(catalog[0].SupportedReasoningLevels) != 1 || len(catalog[1].SupportedReasoningLevels) != 1 {
		t.Fatalf("catalog %+v %v", catalog, err)
	}
	cfg := domain.ClientModels{DefaultModel: "demo", Enabled: true, Models: []domain.ClientModel{{ID: "demo"}, {ID: "alias"}}}
	if err := k.Store.SaveClientModels(ctx, cfg, 0); err != nil {
		t.Fatal(err)
	}
	pub, err := k.PublishedClientModels(ctx)
	if err != nil || len(pub.Models) != 2 {
		t.Fatalf("publication %+v %v", pub, err)
	}
	for _, model := range pub.Models {
		if model.DefaultReasoning != "" || model.NativeDefaultReasoning != "high" || !slices.Equal(model.SupportedReasoningLevels, []string{"low"}) {
			t.Fatalf("gateway cap changed inherited effort: %+v", model)
		}
	}
	var diff *relayKeyDrift
	if err = k.checkRelayKeys(ctx, false, false); !errors.As(err, &diff) || diff.extra != 1 || disabled.Load() != 0 {
		t.Fatal("unexpected parity", err)
	}
	cp.keys = nil
	if err = k.Store.SetKeyStatus(ctx, cpamp.HashAPIKey(raw), "external_revoked"); err != nil {
		t.Fatal(err)
	}
	if err = k.checkRelayKeys(ctx, false, false); !errors.As(err, &diff) || diff.extra != 1 || disabled.Load() != 1 || deleted.Load() != 0 {
		t.Fatal("revoked replica handling", err)
	}
	if err = k.Store.SetKeyStatus(ctx, cpamp.HashAPIKey(raw), "active"); err != nil {
		t.Fatal(err)
	}
	if pending, e := k.Revoke(ctx, u); pending || e != nil || deleted.Load() != 1 {
		t.Fatal("explicit revoke missed existing replica", pending, e)
	}
}

func TestCPAMPCPRSameModelSingleRank(t *testing.T) {
	merged := withAGYUsage(cpamp.AnalyticsResponse{ModelStats: []cpamp.ModelUsageStat{{Model: "gpt-6.3-astra", Calls: 3, SuccessCalls: 2, FailureCalls: 1, TotalTokens: 3, Cost: 2}}, AGYSource: &cpamp.AnalyticsResponse{ModelStats: []cpamp.ModelUsageStat{{Model: "gpt-6.3-astra", Calls: 1, SuccessCalls: 1, TotalTokens: 50, Cost: 1}, {Model: "another", Calls: 1, TotalTokens: 1}}}})
	if len(merged.ModelStats) != 2 {
		t.Fatal(merged.ModelStats)
	}
	m := merged.ModelStats[1]
	if m.Model != "gpt-6.3-astra" || m.Calls != 4 || m.TotalTokens != 53 || m.SuccessRate != .75 || m.Cost != 3 {
		t.Fatal(m)
	}
	again := withAGYUsage(merged)
	if again.ModelStats[1].TotalTokens != 53 {
		t.Fatal("recounted")
	}
}

func TestRelayPlanWindowsAndCatalogCaps(t *testing.T) {
	var accounts []relay.Account
	err := json.Unmarshal([]byte(`[
      {"id":"A","enabled":true,"status":"normal","planTypeDisplay":"Plus","quota":{"refreshedAt":"2026-12-25T03:00:00Z","windows":[{"windowSeconds":18000,"usedPercent":100},{"windowSeconds":604800,"usedPercent":5}]}},
      {"id":"B","enabled":true,"status":"normal","planTypeDisplay":"ProLite","quota":{"refreshedAt":"2026-12-25T03:00:00Z","windows":[{"windowSeconds":604800,"usedPercent":10},{"windowSeconds":18000,"usedPercent":100,"accountWide":false}]}},
      {"id":"C","enabled":false,"status":"disabled"}
    ]`), &accounts)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 25, 3, 1, 0, 0, time.UTC)
	pool := relayQuotaPool(accounts, now)
	if accounts[0].CanServe() || !accounts[1].CanServe() || pool.TotalAccounts != 2 || pool.UsableAccounts != 1 || len(pool.Groups) != 3 {
		t.Fatalf("window overcount: %+v", pool)
	}
	for _, g := range pool.Groups {
		if g.ObservedAt.IsZero() {
			t.Fatal("missing observed time", g)
		}
	}
	p := store.RelayPolicy{"model": {Cap: "medium", Aliases: []string{"alias"}}, "off": {Disabled: true}}
	orig := domain.ClientModels{Version: 2, DefaultModel: "off", Enabled: true, Models: []domain.ClientModel{{ID: "off"}, {ID: "alias", DefaultReasoning: "xhigh"}, {ID: "model", DefaultReasoning: "low"}, {ID: "agy/demo", DefaultReasoning: "high"}}}
	levels := []string{"low", "medium", "high", "xhigh"}
	def := ClientCatalogModel{SupportedReasoningLevels: levels, NativeDefaultReasoning: "high"}
	got, err := publishedModels(orig, map[string]ClientCatalogModel{"alias": def, "model": def, "agy/demo": def}, p)
	if err != nil || len(got.Models) != 3 || got.DefaultModel != "alias" || got.Models[0].DefaultReasoning != "medium" || !slices.Equal(got.Models[0].SupportedReasoningLevels, levels[:2]) || got.Models[1].DefaultReasoning != "low" || len(got.Models[2].SupportedReasoningLevels) != 4 || orig.Models[1].DefaultReasoning != "xhigh" {
		t.Fatalf("client projection %+v %v", got, err)
	}
	if got.Models[0].NativeDefaultReasoning != "" {
		t.Fatal("an explicit override must not publish a fallback")
	}
}
