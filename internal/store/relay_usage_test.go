package store

import (
	"cliproxy-portal/internal/agy"
	"cliproxy-portal/internal/domain"
	"fmt"
	"testing"
	"time"
)

func TestRelayRequestPageFiltersBeforeTakingBothPrefixes(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	base := time.Now().UTC().Truncate(time.Minute)
	for i := 0; i < 8; i++ {
		start := base.Add(time.Duration(i) * time.Second)
		key, model := "owned", "kept"
		if i >= 4 {
			key = "other"
		}
		if i == 3 {
			model = "excluded"
		}
		id := fmt.Sprint(i)
		if err := s.SaveGatewayRequestTiming(ctx, GatewayRequestTiming{ID: "g" + id, UserID: "user", APIKeyHash: key,
			StartedAt: start, EndedAt: start.Add(time.Millisecond), Completed: true, StatusCode: 200,
			AGY: &AGYUsage{RelayID: "request" + id, RelayPath: "/v1/responses", Model: model}}); err != nil {
			t.Fatal(err)
		}
		if origin, err := s.ApplyRelayReceipt(ctx, RelayReceipt{ID: id, KeyHash: key, Model: model,
			StartedMS: start.UnixMilli(), Outcome: "succeeded", Path: "/v1/responses"}); err != nil || origin != "native" {
			t.Fatal(origin, err)
		}
	}
	for _, hashes := range [][]string{{"owned"}, {"missing", "owned"}} {
		rows, count, err := s.AGYRequestPage(ctx, base.UnixMilli(), base.Add(time.Minute).UnixMilli(), hashes, 3, "kept")
		if err != nil || count != 6 || len(rows) != 3 || rows[0].TimingID != "g2" || rows[1].TimingID != "native:2" || rows[2].TimingID != "g1" {
			t.Fatalf("filtered page or tie order changed: count=%d rows=%v err=%v", count, rows, err)
		}
	}
}

func TestRelayUsageReconciliation(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	start := time.Now().UTC().Truncate(time.Minute).Add(-10 * time.Minute)
	gateway := func(id, request, response string, at int, ok bool, tokens int64) {
		t.Helper()
		a := start.Add(time.Duration(at) * time.Second)
		read, first := int64(100), int64(700)
		err := s.SaveGatewayRequestTiming(ctx, GatewayRequestTiming{ID: id, UserID: "user", APIKeyHash: "hash", CPARequestID: "cpr:" + id,
			StartedAt: a, EndedAt: a.Add(4 * time.Second), TotalMS: 4000, Completed: ok, StatusCode: 200,
			RequestReadMS: &read, ResponseStartedMS: &first,
			AGY: &AGYUsage{RelayID: request, RelayPath: "/v1/responses", Model: "alias", Requested: "alias", ResponseID: response, Usage: agy.Usage{Known: tokens > 0, Total: tokens}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	receipt := func(id, response string, at int, tokens int64, want string) {
		t.Helper()
		v := RelayReceipt{ID: id, KeyHash: "hash", Model: "actual", Requested: "alias", ResponseID: response, Path: "/v1/responses", StartedMS: start.Add(time.Duration(at) * time.Second).UnixMilli(), DurationMS: 900, Status: 200, Outcome: "succeeded", Agent: "client", Usage: agy.Usage{Known: true, Total: tokens, Input: tokens - 1, Output: 1}}
		for i := 0; i < 2; i++ {
			if origin, err := s.ApplyRelayReceipt(ctx, v); err != nil || origin != want {
				t.Fatalf("apply %s = %s %v", id, origin, err)
			}
		}
	}
	gateway("interrupted", "one", "", 1, false, 0)
	receipt("one", "", 2, 35, "gateway")
	gateway("old", "", "cpr:r", 11, true, 23)
	receipt("two", "cpr:r", 12, 25, "gateway")
	gateway("no-id", "", "", 22, false, 0)
	receipt("three", "cpr:a", 23, 12, "supplement")
	receipt("four", "cpr:b", 32, 18, "native")
	receipt("five", "cpr:c", 42, 40, "native")
	gateway("late", "five", "cpr:c", 41, true, 40)
	receipt("replay", "cpr:r", 50, 25, "review")
	for _, offset := range []int64{0, 1} {
		lo, hi := start.UnixMilli()+offset, start.Add(time.Minute).UnixMilli()-offset
		agg, err := s.AGYAggregates(ctx, lo, hi, []string{"hash"})
		if err != nil {
			t.Fatal(err)
		}
		var calls, tokens, success int64
		var timed GatewayTimingTotal
		for _, a := range agg {
			calls += a.Calls
			tokens += a.Total
			success += a.Success
			timed.TotalMS += a.Duration
			timed.StageSamples += a.StageSamples
			timed.UploadMS += a.UploadMS
			timed.WaitMS += a.WaitMS
			timed.ResponseMS += a.ResponseMS
		}
		// Four gateway durations survive model corrections and one native
		// receipt adds total time only. Supplements must add neither.
		if timed != (GatewayTimingTotal{TotalMS: 16900, StageSamples: 4, UploadMS: 400, WaitMS: 2400, ResponseMS: 13200}) {
			t.Fatalf("offset %d: inconsistent gateway/native stages: %+v", offset, timed)
		}
		if calls != 5 || tokens != 130 || success != 3 {
			t.Fatalf("duplicate or missing calls: %+v", agg)
		}
		page, count, err := s.AGYRequestPage(ctx, lo, hi, []string{"hash"}, 100)
		if err != nil || count != 5 || len(page) != 5 || !page[4].Failed || page[4].Usage.Total != 35 || page[4].NativeOutcome != "succeeded" || !page[1].NativeOnly || page[1].UserAgent != "client" {
			t.Fatalf("delivery or metering lost: %+v %v %d", page, err, count)
		}
		if _, count, err = s.AGYRequestPage(ctx, lo, hi, []string{"other"}, 100); count != 0 || err != nil {
			t.Fatal("cross-key data", err)
		}
		if data, e := s.AGYAggregates(ctx, lo, hi, []string{"other"}); len(data) != 0 || e != nil {
			t.Fatal("cross-key usage", e)
		}
	}
	summary, err := s.RelayUsageSummary(ctx, start)
	if err != nil || summary.Gateway != 3 || summary.Native != 1 || summary.SupplementTokens != 12 || summary.Review != 1 || summary.Interrupted != 1 {
		t.Fatalf("unexpected status %+v %v", summary, err)
	}
	if err = s.BindRelayKey(ctx, "id", "key-a"); err != nil {
		t.Fatal(err)
	}
	if err = s.BindRelayKey(ctx, "id", "key-b"); err == nil {
		t.Fatal("key ID reassigned")
	}
}

func TestModelTestBackendMigration(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	user := domain.User{ID: "legacy", Phone: "13800138000", Name: "test", Role: domain.RoleUser, Status: domain.StatusApproved, CreatedAt: now, UpdatedAt: now}
	if err := s.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	if _, e := s.db.ExecContext(ctx, `DROP TABLE model_test_results;CREATE TABLE model_test_results(user_id TEXT,model TEXT,status TEXT,message TEXT,latency_ms INTEGER,tested_at_ms INTEGER,PRIMARY KEY(user_id,model));
 INSERT INTO model_test_results VALUES('legacy','demo','success','old',9,1234);`); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 2; i++ {
		if e := s.migrateModelTests(ctx); e != nil {
			t.Fatal(e)
		}
	}
	if e := s.UpsertModelTestResult(ctx, domain.ModelTestResult{UserID: "legacy", Backend: "CPR", Model: "demo", Status: "warning", Message: "new", TestedAt: now}); e != nil {
		t.Fatal(e)
	}
	rows, e := s.ListModelTestResults(ctx, "legacy")
	if e != nil || len(rows) != 2 || rows[0].Backend == rows[1].Backend {
		t.Fatalf("results not isolated %+v %v", rows, e)
	}
}
