package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/relay"
	"cliproxy-portal/internal/store"
)

type globalHistoryCPAMP struct{ *incrementalModelCPAMP }

func (f globalHistoryCPAMP) Analytics(ctx context.Context, req cpamp.AnalyticsRequest) (cpamp.AnalyticsResponse, error) {
	value, err := f.incrementalModelCPAMP.Analytics(ctx, req)
	value.GeneratedAtMS = req.NowMS
	if req.Include.Timeline {
		n := value.Summary.TotalCalls
		value.Timeline = []cpamp.UsageTimelinePoint{{BucketMS: f.rows[0].TimestampMS, Calls: n, Success: n}}
	}
	return value, err
}

func TestGlobalUsageReusesCompleteHistoryAndKeepsSnapshotCutoff(t *testing.T) {
	ctx := t.Context()
	fake := globalHistoryCPAMP{&incrementalModelCPAMP{}}
	k, u := parityKeys(t, fake, "usage")
	k.Relay, _ = relay.Open("http://127.0.0.1", "secret", true)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	k.Now = func() time.Time { return now }
	at := now.Add(-48 * time.Hour)
	hash := cpamp.HashAPIKey("usage")
	// Only the second page has the matching trace. Another key reused the
	// second trace ID, so that gateway failure must still count separately.
	for i := 0; i <= actualModelPageSize; i++ {
		fake.rows = append(fake.rows, cpamp.EventRow{
			EventHash: fmt.Sprint(i + 1), TimestampMS: at.Add(time.Duration(i) * time.Millisecond).UnixMilli(),
			APIKeyHash: hash, ResolvedModel: "model", TotalTokens: 1,
		})
	}
	fake.rows[0].RequestID = "matched"
	fake.rows[1].RequestID, fake.rows[1].APIKeyHash = "missing", "other"
	for _, id := range []string{"matched", "missing"} {
		if err := k.Store.SaveGatewayRequestTiming(ctx, store.GatewayRequestTiming{
			ID: id, UserID: u.ID, APIKeyHash: hash, CPARequestID: id, StartedAt: at,
			EndedAt: at.Add(time.Second), TotalMS: 1000, StatusCode: 502, FailureReason: "idle_timeout",
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(refresh bool, wantReads int) cpamp.AnalyticsResponse {
		t.Helper()
		before := len(fake.requests)
		value, err := k.globalUsage(ctx, now.Add(-7*24*time.Hour), now, 0, false, refresh)
		if err != nil || value.RequestLogNote != "" || value.ModelStatsNote != "" || value.PortalOnly ||
			value.Summary.TotalCalls != actualModelPageSize+2 || value.Summary.FailureCalls != 2 ||
			value.Summary.TotalTokens != actualModelPageSize+1 {
			t.Fatalf("incorrect totals: %+v, %q, %q, %v", value.Summary, value.RequestLogNote, value.ModelStatsNote, err)
		}
		if got := len(fake.requests) - before; got != wantReads {
			t.Fatalf("got %d CPAMP reads, want %d", got, wantReads)
		}
		return value
	}
	first := read(false, 2)
	changes := make(usageChanges)
	changes.add(hash, now.Add(time.Second).UnixMilli())
	k.invalidateUsage(changes)
	now = now.Add(30 * time.Second)
	if read(false, 0).WindowToMS != first.WindowToMS {
		t.Fatal("newer CPR traffic advanced an already cached window")
	}
	changes.add(hash, at.UnixMilli())
	k.invalidateUsage(changes)
	read(false, 1)
	now = now.Add(k.CacheTTL + time.Second)
	read(false, 1)
	read(true, 2)
	read(false, 0)
}

func TestRelayUsageCacheScopeAndInFlightInvalidation(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Minute)
	client := &userRequestsCPAMP{value: cpamp.AnalyticsResponse{Summary: &cpamp.UsageSummary{}}}
	k := NewKeys(nil, client)
	k.Now = func() time.Time { return now }
	read := func(key string, hashes []string, at time.Time) {
		t.Helper()
		from := at.Add(-24 * time.Hour)
		_, err := k.loadScopedAnalytics(ctx, key, k.usageScope(from, at, hashes), false, func(ctx context.Context) (cpamp.AnalyticsResponse, error) {
			return k.queryUsageAnalytics(ctx, cpamp.AnalyticsRequest{
				FromMS: from.UnixMilli(), ToMS: at.UnixMilli(), NowMS: now.UnixMilli(),
				Filters: cpamp.AnalyticsFilters{APIKeyHashes: hashes}, Include: cpamp.AnalyticsInclude{Summary: true},
			}, false)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	all := func() {
		read("global", nil, now)
		read("affected", []string{"old", "a"}, now)
		read("other", []string{"b"}, now)
		read("history", []string{"a"}, now.Add(-48*time.Hour))
	}
	all()
	changes := make(usageChanges)
	changes.add("a", now.Add(time.Second).UnixMilli())
	k.invalidateUsage(changes)
	if len(k.cache) != 2 || k.cache["history"].value.Summary == nil || k.cache["other"].value.Summary == nil {
		t.Fatal("unrelated snapshot discarded or stale empty result retained")
	}
	all()
	if len(client.requests) != 6 {
		t.Fatalf("unexpected number of shared reads: %d", len(client.requests))
	}

	// An invalidated query may return to its original caller but cannot
	// populate the cache after a second reader has published newer data.
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	scope := k.usageScope(now.Add(-time.Hour), now, []string{"a"})
	var calls atomic.Int32
	fetch := func(ctx context.Context) (cpamp.AnalyticsResponse, error) {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return cpamp.AnalyticsResponse{}, ctx.Err()
			}
		}
		return cpamp.AnalyticsResponse{Summary: &cpamp.UsageSummary{TotalCalls: int64(n)}}, nil
	}
	go func() {
		defer close(done)
		_, _ = k.loadScopedAnalytics(ctx, "flight", scope, false, fetch)
	}()
	<-started
	k.invalidateUsage(changes)
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	value, err := k.loadScopedAnalytics(readCtx, "flight", scope, false, fetch)
	close(release)
	<-done
	if err != nil || value.Summary.TotalCalls != 2 {
		t.Fatal("joined stale query", err)
	}
	value, err = k.loadScopedAnalytics(ctx, "flight", scope, false, fetch)
	if err != nil || value.Summary.TotalCalls != 2 || calls.Load() != 2 {
		t.Fatal("stale query replaced newer data", err)
	}
}

func TestRelayAccountSnapshotRefreshAndIsolation(t *testing.T) {
	var reads, writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/admin/accounts":
			fmt.Fprintf(w, `{"code":200,"data":{"items":[{"id":"one","enabled":true,"status":"normal","quota":{"windows":[{"accountWide":true,"windowSeconds":18000,"usedPercent":%d}]}}],"page":{"total":1}}}`, reads.Add(1))
		case "/api/admin/accounts/quota/refresh":
			writes.Add(1)
			fmt.Fprint(w, `{"code":200}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer server.Close()
	k := NewKeys(nil, &relayCPA{})
	k.Relay, _ = relay.Open(server.URL, "secret", true)
	ctx := cpamp.WithUpstreamReadCache(t.Context())
	rows, err := k.RelayAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	*rows[0].Quota.Windows[0].UsedPercent = 99
	*rows[0].Quota.Windows[0].AccountWide = false
	_, _ = k.UpstreamQuota(ctx)
	rows, err = k.RelayAccounts(ctx)
	if err != nil || reads.Load() != 1 || *rows[0].Quota.Windows[0].UsedPercent != 1 || !*rows[0].Quota.Windows[0].AccountWide {
		t.Fatal("account snapshot not shared or mutated", err)
	}
	k.runQuotaRefresh(nil, 5*time.Second, map[string]bool{"cpr": true})
	rows, err = k.RelayAccounts(ctx)
	if err != nil || writes.Load() != 1 || reads.Load() != 3 || *rows[0].Quota.Windows[0].UsedPercent != 3 {
		t.Fatal("refresh used stale accounts", err, reads.Load(), writes.Load())
	}
	if _, err = k.RelayAccounts(cpamp.WithFreshUpstreamReads(ctx)); err != nil || reads.Load() != 4 {
		t.Fatal("live account check reused cache")
	}
}

func TestRelayUsageIncrementalWindowsAndLateResults(t *testing.T) {
	ctx := t.Context()
	k, _ := parityKeys(t, &relayCPA{}, "key-a")
	base := k.Now().Truncate(time.Minute)
	now := base
	k.Now = func() time.Time { return now }
	if err := k.Store.BindRelayKey(ctx, "id", "hash"); err != nil {
		t.Fatal(err)
	}
	var phase, details atomic.Int32
	windows := make(chan time.Duration, 100)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/admin/usage/records":
			from, _ := time.Parse(time.RFC3339Nano, r.URL.Query().Get("startTime"))
			to, _ := time.Parse(time.RFC3339Nano, r.URL.Query().Get("endTime"))
			windows <- to.Sub(from)
			items := []map[string]any{}
			add := func(id, outcome string, started time.Time) {
				if !started.Before(from) && started.Before(to) {
					items = append(items, map[string]any{"id": id, "logicalOutcome": outcome, "createdAt": started, "model": "m", "tokenDetails": map[string]int{"totalTokens": 7}})
				}
			}
			outcome := "running"
			if phase.Load() >= 2 {
				outcome = "incomplete"
			}
			add("long", outcome, base.Add(-8*time.Minute))
			add("gateway-grace", "succeeded", base.Add(-time.Minute))
			if phase.Load() >= 3 {
				add("late", "succeeded", base.Add(-48*time.Minute))
			}
			json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"items": items, "pageSize": 100, "currentPage": 1, "total": len(items)}})
		case "/api/admin/usage/records/detail":
			details.Add(1)
			fmt.Fprintf(w, `{"code":200,"data":{"id":%q,"clientApiKeyId":"id"}}`, r.URL.Query().Get("id"))
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer server.Close()
	k.Relay, _ = relay.Open(server.URL, "secret", true)
	run := func(minute int, wantDetails int32, durations ...time.Duration) {
		t.Helper()
		phase.Store(int32(minute))
		now = base.Add(time.Duration(minute) * time.Minute)
		if err := k.SyncRelayUsage(ctx); err != nil {
			t.Fatal(err)
		}
		var seen []time.Duration
		for len(windows) > 0 {
			seen = append(seen, <-windows)
		}
		if !slices.Equal(seen, durations) || details.Load() != wantDetails {
			t.Fatalf("tick %d: %v windows, %d details", minute, seen, details.Load())
		}
	}
	run(0, 0, 29*24*time.Hour)
	run(1, 1, 3*time.Minute, time.Minute)
	run(2, 2, 3*time.Minute, time.Minute)
	run(3, 2, 3*time.Minute)
	run(15, 3, 14*time.Minute, 61*time.Minute)
	run(16, 3, 3*time.Minute)
	rows, count, err := k.Store.AGYRequestPage(ctx, base.Add(-time.Hour).UnixMilli(), now.UnixMilli(), nil, 100)
	if err != nil || count != 3 || len(rows) != 3 || !rows[1].Failed || rows[1].NativeOutcome != "incomplete" {
		t.Fatalf("missing or duplicated late records: %d %v %v", count, rows, err)
	}
}

func TestRelayModelMetadataSharedAcrossViews(t *testing.T) {
	raw := "model-cache-test"
	k, _ := parityKeys(t, &relayCPA{keys: []string{raw}}, raw)
	var models, settings atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			models.Add(1)
			if r.URL.Query().Has("client_version") {
				fmt.Fprint(w, `{"models":[{"slug":"actual","supported_reasoning_levels":[{"effort":"high"}]}]}`)
			} else {
				fmt.Fprint(w, `{"data":[{"id":"actual"}]}`)
			}
		case "/api/admin/settings":
			settings.Add(1)
			fmt.Fprint(w, `{"code":200,"data":{"configRevision":1,"modelMappings":{"alias":"actual"}}}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer server.Close()
	k.Relay, _ = relay.Open(server.URL, "secret", true)
	ctx := cpamp.WithUpstreamReadCache(t.Context())
	for pass := int32(1); pass <= 2; pass++ {
		editor, _, err := k.OAuthModelSettings(ctx, "cpr")
		if err != nil || len(editor) != 1 || editor[0].ID != "actual" {
			t.Fatal(editor, err)
		}
		editor[0].ThinkingLevels[0] = "low"
		catalog, err := k.ClientModelCatalog(ctx)
		if err != nil || len(catalog) != 2 || !slices.Equal(catalog[0].SupportedReasoningLevels, []string{"high"}) {
			t.Fatal("metadata not isolated", catalog, err)
		}
		if models.Load() != 2*pass || settings.Load() != pass {
			t.Fatal("repeated model discovery", models.Load(), settings.Load())
		}
		k.InvalidateUpstreamReadCache()
	}
	if _, err := k.relayView(cpamp.WithFreshUpstreamReads(ctx)); err != nil || settings.Load() != 3 {
		t.Fatal("verification reused a cached view", err)
	}
}

func TestRelayDenseOverlapAndFailedPagePreserveCursor(t *testing.T) {
	ctx := t.Context()
	k, _ := parityKeys(t, &relayCPA{}, "key-a")
	now := k.Now()
	cursor := now.Add(-time.Minute)
	if err := k.Store.SaveRelayUsageCursor(ctx, cursor); err != nil {
		t.Fatal(err)
	}
	k.relayUsage.waiting = make(map[time.Time]struct{})
	k.relayUsage.lastReview = cursor
	var reads atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		q := r.URL.Query()
		start, _ := time.Parse(time.RFC3339Nano, q.Get("startTime"))
		if start.Before(cursor) {
			fmt.Fprint(w, `{"code":200,"data":{"items":[{}],"total":9999,"pageSize":100,"currentPage":1}}`)
			return
		}
		if q.Get("currentPage") == "2" && fail.Load() {
			http.Error(w, "retry", 503)
			return
		}
		fmt.Fprintf(w, `{"code":200,"data":{"items":[{"id":"active","logicalOutcome":"running","createdAt":%q}],"total":2,"pageSize":1,"currentPage":%s}}`,
			cursor.Add(time.Second).Format(time.RFC3339Nano), q.Get("currentPage"))
	}))
	defer server.Close()
	k.Relay, _ = relay.Open(server.URL, "secret", true)
	if err := k.SyncRelayUsage(ctx); err == nil {
		t.Fatal("accepted an incomplete page")
	}
	if at, err := k.Store.RelayUsageCursor(ctx); err != nil || !at.Equal(cursor) {
		t.Fatal("cursor advanced on partial data", at, err)
	}
	fail.Store(false)
	if err := k.SyncRelayUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if at, err := k.Store.RelayUsageCursor(ctx); err != nil || !at.Equal(now) || reads.Load() != 6 {
		t.Fatal("dense overlap blocked progress", at, err, reads.Load())
	}
}
