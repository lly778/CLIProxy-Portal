package service

import (
	"path/filepath"
	"testing"
	"time"

	"cliproxy-portal/internal/agy"
	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/store"
)

func TestAGYUsageLogsAndRollupsShareCountsWithoutDoublingCache(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "portal.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC().Truncate(time.Minute)
	for i, id := range []string{"known", "unknown"} {
		timing := store.GatewayRequestTiming{ID: id, UserID: "owner", APIKeyHash: "key", CPARequestID: "agy:" + id, StartedAt: now, EndedAt: now.Add(time.Second), TotalMS: 1000, Completed: true, StatusCode: 200, AGY: &store.AGYUsage{Model: "agy/test", Requested: "agy/test", Effort: "high"}}
		if i == 0 {
			timing.AGY.Usage = agy.Usage{Known: true, Input: 310, Output: 40, Cache: 210, Reasoning: 30, Total: 350}
		}
		if err = st.SaveGatewayRequestTiming(t.Context(), timing); err != nil {
			t.Fatal(err)
		}
	}
	k := &Keys{Store: st}
	req := cpamp.AnalyticsRequest{FromMS: now.UnixMilli(), ToMS: now.Add(time.Minute).UnixMilli()}
	req.Include.Summary = true
	req.Include.EventsPage = &cpamp.EventsPage{Limit: 100}
	got, err := k.readPortalUsage(t.Context(), req, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Summary.TotalTokens != 350 || got.Summary.CachedTokens+got.Summary.CacheReadTokens+got.Summary.CacheCreationTokens != 210 || got.Summary.TotalCalls != 2 {
		t.Fatalf("rollup double counted: %+v", got.Summary)
	}
	if got.AGYUsageNote == "" || len(got.Events.Items) != 2 {
		t.Fatal("unknown usage note/events missing")
	}
	for _, v := range got.Events.Items {
		if v.PortalUsageKnown == nil || v.ReasoningEffort != "high" {
			t.Fatalf("usage certainty / effort lost: %+v", v)
		}
		if *v.PortalUsageKnown && (v.TotalTokens != 350 || v.CachedTokens+v.CacheReadTokens+v.CacheCreationTokens != 210) {
			t.Fatal("log and rollup disagree")
		}
	}
}

func TestUsageNoticeCountsOnlySuccessfulGatewayCallsWithoutTokens(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "portal.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	k := &Keys{Store: st}
	base := time.Now().UTC().Truncate(time.Minute).Add(-5 * time.Minute)
	// Keep all attempts in the same minute, key and model. A failed call may
	// still have real token costs, and a reported zero is known usage.
	save := func(id, key, reason string, status int, known bool, tokens int64) {
		t.Helper()
		at := base.Add(12 * time.Second)
		timing := store.GatewayRequestTiming{ID: id, UserID: "user", APIKeyHash: key, StartedAt: at, EndedAt: at.Add(time.Second), TotalMS: 1000,
			Completed: true, StatusCode: status, FailureReason: reason,
			AGY: &store.AGYUsage{Model: "test", RelayPath: "/v1/responses", RelayID: id, Usage: agy.Usage{Known: known, Total: tokens}}}
		if err := st.SaveGatewayRequestTiming(ctx, timing); err != nil {
			t.Fatal(err)
		}
	}
	save("ok", "key", "", 200, true, 72)
	save("zero", "key", "", 200, true, 0)
	save("interrupted", "key", "connection_interrupted", 200, false, 0)
	save("timeout", "key", "idle_timeout", 504, false, 0)
	save("failed-with-tokens", "key", "upstream_failed", 502, true, 13)
	save("unrelated", "other", "", 200, false, 0)
	if err := st.SaveAGYObservation(ctx, agy.Observation{ID: "summary", RequestID: "ok", Owner: "user:key", Kind: "summary_usage", State: "failed", Model: "test", At: base.Add(15 * time.Second).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	check := func(wantNote string, wantSuccess, wantFailed int64) {
		t.Helper()
		for _, margin := range []time.Duration{0, time.Second} {
			req := cpamp.AnalyticsRequest{FromMS: base.Add(margin).UnixMilli(), ToMS: base.Add(time.Minute - margin).UnixMilli()}
			req.Filters.APIKeyHashes = []string{"key"}
			req.Include.Summary = true
			got, err := k.readPortalUsage(ctx, req, false)
			if err != nil {
				t.Fatal(err)
			}
			if got.AGYUsageNote != wantNote || got.Summary.SuccessCalls != wantSuccess || got.Summary.FailureCalls != wantFailed || got.Summary.TotalTokens != 85 {
				t.Fatalf("margin=%s note=%q summary=%+v", margin, got.AGYUsageNote, got.Summary)
			}
		}
	}
	check("", 2, 3)
	save("late", "key", "", 200, false, 0)
	check("有 1 条成功请求未返回 Token 用量，统计可能不完整。", 3, 3)
	if _, err := st.ApplyRelayReceipt(ctx, store.RelayReceipt{ID: "late", KeyHash: "key", Model: "test", Path: "/v1/responses", Status: 200, StartedMS: base.Add(12 * time.Second).UnixMilli(), Outcome: "cancelled"}); err != nil {
		t.Fatal(err)
	}
	check("", 2, 4)
	for _, outcome := range []string{"cancelled", "failed", "succeeded"} {
		origin, err := st.ApplyRelayReceipt(ctx, store.RelayReceipt{ID: outcome, KeyHash: "key", Model: "direct", Path: "/v1/responses", StartedMS: base.Add(45 * time.Second).UnixMilli(), Outcome: outcome})
		if err != nil || origin != "native" {
			t.Fatal(origin, err)
		}
	}
	check("有 1 条成功请求未返回 Token 用量，统计可能不完整。", 3, 6)
}
