package store

import (
	"cliproxy-portal/internal/agy"
	"context"
	"database/sql"
	"encoding/json"
)

type AGYUsage struct {
	RelayPath, RelayID                   string
	Model, Requested, Effort, ResponseID string
	Usage                                agy.Usage
}

func (s *Store) migrateAGY(ctx context.Context) error {
	_, e := s.db.ExecContext(ctx, relayUsageSchema+`CREATE TABLE IF NOT EXISTS relay_paths(timing_id TEXT PRIMARY KEY, endpoint TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS agy_requests (
 id INTEGER PRIMARY KEY AUTOINCREMENT,timing_id TEXT NOT NULL UNIQUE,user_id TEXT NOT NULL,key_hash TEXT NOT NULL,
 started_ms INTEGER NOT NULL,ended_ms INTEGER NOT NULL,model TEXT NOT NULL,requested_model TEXT NOT NULL,effort TEXT NOT NULL,
 response_id TEXT NOT NULL,status INTEGER NOT NULL,failed INTEGER NOT NULL,reason TEXT NOT NULL,duration_ms INTEGER NOT NULL,
 input_tokens INTEGER NOT NULL,output_tokens INTEGER NOT NULL,cached_tokens INTEGER NOT NULL,reasoning_tokens INTEGER NOT NULL,total_tokens INTEGER NOT NULL,usage_known INTEGER NOT NULL);
 CREATE INDEX IF NOT EXISTS idx_agy_request_time ON agy_requests(started_ms DESC,id DESC);
 CREATE INDEX IF NOT EXISTS idx_agy_request_key ON agy_requests(key_hash,started_ms DESC,id DESC);
 CREATE INDEX IF NOT EXISTS idx_agy_request_response ON agy_requests(key_hash,response_id) WHERE response_id<>'';
 CREATE TABLE IF NOT EXISTS agy_usage_minutes (
 minute_ms INTEGER NOT NULL,key_hash TEXT NOT NULL,model TEXT NOT NULL,calls INTEGER NOT NULL,success INTEGER NOT NULL,failures INTEGER NOT NULL,
 input_tokens INTEGER NOT NULL,output_tokens INTEGER NOT NULL,cached_tokens INTEGER NOT NULL,reasoning_tokens INTEGER NOT NULL,total_tokens INTEGER NOT NULL,unknown_usage INTEGER NOT NULL,total_duration_ms INTEGER NOT NULL,last_seen_ms INTEGER NOT NULL,
 PRIMARY KEY(minute_ms,key_hash,model));
 CREATE INDEX IF NOT EXISTS idx_agy_usage_key ON agy_usage_minutes(key_hash,minute_ms);`)
	return e
}

// The portal-only chart must use the same requests as the local usage totals.
// Match by timing ID, never by time range alone (which includes CPA traffic).
// Missing/invalid stage boundaries must not drop the request or its duration.
const agyTimedRequests = ` FROM agy_requests a LEFT JOIN gateway_timing_samples s
 ON s.id=a.timing_id AND s.total_ms=a.duration_ms `
const agyMinuteColumns = `minute_ms,key_hash,model,calls,success,failures,input_tokens,output_tokens,
 cached_tokens,reasoning_tokens,total_tokens,unknown_usage,total_duration_ms,last_seen_ms,
 stage_samples,upload_ms,wait_ms,response_ms`
const agyMinuteTotals = `SELECT started_ms/60000*60000,key_hash,model,COUNT(*),SUM(1-failed),SUM(failed),
 SUM(input_tokens),SUM(output_tokens),SUM(cached_tokens),SUM(reasoning_tokens),SUM(total_tokens),
 SUM(1-usage_known),SUM(duration_ms),MAX(started_ms)` + timingStageSums
const insertAGYMinute = `INSERT INTO agy_usage_minutes(` + agyMinuteColumns + `) ` + agyMinuteTotals + agyTimedRequests

// Run after the gateway's own legacy boundary repairs. Install and populate
// the four columns atomically, without rewriting usage or counting calls again.
func (s *Store) migrateAGYTimingStages(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('agy_usage_minutes') WHERE name='stage_samples')`).Scan(&present); err != nil {
		return err
	}
	if present {
		return tx.Commit()
	}
	for _, column := range []string{"stage_samples", "upload_ms", "wait_ms", "response_ms"} {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE agy_usage_minutes ADD COLUMN `+column+` INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `WITH stages(minute_ms,key_hash,model,samples,upload,wait,response) AS (
 SELECT started_ms/60000*60000,key_hash,model`+timingStageSums+agyTimedRequests+`GROUP BY 1,key_hash,model
 )
 UPDATE agy_usage_minutes AS m SET (stage_samples,upload_ms,wait_ms,response_ms)=(samples,upload,wait,response)
 FROM stages t WHERE m.minute_ms=t.minute_ms AND m.key_hash=t.key_hash AND m.model=t.model`)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func saveAGYUsage(ctx context.Context, tx *sql.Tx, row GatewayRequestTiming) error {
	if row.AGY == nil {
		return nil
	}
	v := row.AGY
	u := v.Usage
	failed := !row.Completed || row.StatusCode >= 400 || row.FailureReason != ""
	status := row.StatusCode
	if !row.Completed && row.FailureReason == "" && status < 400 {
		row.FailureReason = "connection_interrupted"
	}
	// A replay is still an HTTP attempt, but re-delivering the same response
	// must not count its model tokens twice. This indexed check is in the same
	// write transaction as the request and minute aggregate updates.
	if u.Known && v.ResponseID != "" {
		var recorded bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agy_requests WHERE key_hash=? AND response_id=? AND response_id<>'' AND usage_known=1)`, row.APIKeyHash, v.ResponseID).Scan(&recorded); err != nil {
			return err
		}
		if recorded {
			u = agy.Usage{Known: true}
		}
	}
	result, e := tx.ExecContext(ctx, `INSERT OR IGNORE INTO agy_requests(timing_id,user_id,key_hash,started_ms,ended_ms,model,requested_model,effort,response_id,status,failed,reason,duration_ms,input_tokens,output_tokens,cached_tokens,reasoning_tokens,total_tokens,usage_known) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, row.ID, row.UserID, row.APIKeyHash, row.StartedAt.UnixMilli(), row.EndedAt.UnixMilli(), v.Model, v.Requested, v.Effort, v.ResponseID, status, failed, row.FailureReason, row.TotalMS, u.Input, u.Output, u.Cache, u.Reasoning, u.Total, u.Known)
	if e != nil {
		return e
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return nil
	}
	if v.RelayPath != "" {
		if _, e = tx.ExecContext(ctx, "INSERT INTO relay_paths(timing_id,endpoint) VALUES(?,?)", row.ID, v.RelayPath); e != nil {
			return e
		}
	}
	_, e = tx.ExecContext(ctx, insertAGYMinute+`WHERE a.timing_id=? GROUP BY 1,key_hash,model
 ON CONFLICT(minute_ms,key_hash,model) DO UPDATE SET
 calls=calls+excluded.calls,success=success+excluded.success,failures=failures+excluded.failures,
 input_tokens=input_tokens+excluded.input_tokens,output_tokens=output_tokens+excluded.output_tokens,
 cached_tokens=cached_tokens+excluded.cached_tokens,reasoning_tokens=reasoning_tokens+excluded.reasoning_tokens,
 total_tokens=total_tokens+excluded.total_tokens,unknown_usage=unknown_usage+excluded.unknown_usage,
 total_duration_ms=total_duration_ms+excluded.total_duration_ms,last_seen_ms=MAX(last_seen_ms,excluded.last_seen_ms),
 stage_samples=stage_samples+excluded.stage_samples,upload_ms=upload_ms+excluded.upload_ms,
 wait_ms=wait_ms+excluded.wait_ms,response_ms=response_ms+excluded.response_ms`, row.ID)
	if e != nil {
		return e
	}
	if _, e = tx.ExecContext(ctx, `UPDATE api_keys SET last_seen_at_ms=? WHERE key_hash=? AND COALESCE(last_seen_at_ms,0)<?`, row.StartedAt.UnixMilli(), row.APIKeyHash, row.StartedAt.UnixMilli()); e != nil {
		return e
	}
	if v.RelayPath != "" {
		return linkRelayTiming(ctx, tx, row)
	}
	return nil
}

type AGYAggregate struct {
	At                                                                                       int64
	Key, Model                                                                               string
	Calls, Success, Failure, Input, Output, Cache, Reasoning, Total, Unknown, Duration, Last int64
	SuccessWithoutUsage                                                                      int64
	StageSamples, UploadMS, WaitMS, ResponseMS                                               int64
}

// Read only requested keys and aggregate rows. Boundary minutes use exact raw
// request timestamps; interior minutes use aggregates maintained on insertion.
func (s *Store) AGYAggregates(ctx context.Context, from, to int64, hashes []string, models ...string) ([]AGYAggregate, error) {
	filter := ""
	var filterArgs []any
	if len(hashes) > 0 {
		b, _ := json.Marshal(hashes)
		filter = ` AND key_hash IN (SELECT value FROM json_each(?))`
		filterArgs = append(filterArgs, string(b))
	}
	if len(models) > 0 {
		b, _ := json.Marshal(models)
		filter += ` AND model IN (SELECT value FROM json_each(?))`
		filterArgs = append(filterArgs, string(b))
	}
	// Use two disjoint index ranges. A single OR over the window forces
	// SQLite to visit interior request rows already covered by the rollups.
	edge := agyMinuteTotals + `,COUNT(*) FILTER (WHERE failed=0 AND usage_known=0)` +
		agyTimedRequests + `WHERE started_ms>=? AND started_ms<?` + filter + ` GROUP BY 1,key_hash,model`
	lo := (from + 59999) / 60000 * 60000
	hi := to / 60000 * 60000
	q := edge + " UNION ALL " + edge
	args := append([]any{from, min(lo, to)}, filterArgs...)
	args = append(args, max(lo, hi), to)
	args = append(args, filterArgs...)
	// The stored unknown count includes failures. Only mixed minutes with
	// missing usage need a lookup to determine which requests lack counters.
	q += ` UNION ALL SELECT ` + agyMinuteColumns + `,
 CASE WHEN unknown_usage=0 OR success=0 THEN 0
      WHEN failures=0 THEN unknown_usage
      ELSE (SELECT COUNT(*) FROM agy_requests r WHERE r.key_hash=m.key_hash AND r.model=m.model
            AND r.started_ms>=m.minute_ms AND r.started_ms<m.minute_ms+60000 AND r.failed=0 AND r.usage_known=0) END
 FROM agy_usage_minutes m WHERE minute_ms>=? AND minute_ms<?`
	args = append(args, lo, hi)
	q += filter
	args = append(args, filterArgs...)

	// Internal summaries add token costs, never a separate gateway request.
	q += ` UNION ALL SELECT at_ms/60000*60000,key_hash,model,0,0,0,SUM(input_tokens),SUM(output_tokens),SUM(cached_tokens),SUM(reasoning_tokens),SUM(total_tokens),SUM(1-usage_known),0,MAX(at_ms),0,0,0,0,0 FROM agy_summary_usage WHERE at_ms>=? AND at_ms<?` + filter + ` GROUP BY 1,key_hash,model`
	args = append(args, from, to)
	args = append(args, filterArgs...)
	// Native-only requests count once. An unpaired receipt for which the
	// gateway already counted a transport attempt contributes tokens only.
	q += ` UNION ALL SELECT started_ms/60000*60000,key_hash,model,
 SUM(origin='native'),SUM(origin='native' AND outcome='succeeded'),SUM(origin='native' AND outcome<>'succeeded'),
 SUM(input_tokens),SUM(output_tokens),SUM(cached_tokens),SUM(reasoning_tokens),SUM(total_tokens),
 SUM(origin='native' AND NOT usage_known),SUM(CASE WHEN origin='native' THEN duration_ms ELSE 0 END),MAX(started_ms),0,0,0,0,
 COUNT(*) FILTER (WHERE origin='native' AND outcome='succeeded' AND usage_known=0)
 FROM relay_receipts WHERE origin IN ('native','supplement') AND started_ms>=? AND started_ms<?` + filter + ` GROUP BY 1,key_hash,model`
	args = append(args, from, to)
	args = append(args, filterArgs...)
	rows, e := s.db.QueryContext(ctx, q, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []AGYAggregate
	for rows.Next() {
		var v AGYAggregate
		if e = rows.Scan(&v.At, &v.Key, &v.Model, &v.Calls, &v.Success, &v.Failure, &v.Input, &v.Output, &v.Cache, &v.Reasoning, &v.Total, &v.Unknown, &v.Duration, &v.Last,
			&v.StageSamples, &v.UploadMS, &v.WaitMS, &v.ResponseMS, &v.SuccessWithoutUsage); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

type AGYRequestRow struct {
	UserAgent, NativeOutcome                                          string
	NativeOnly                                                        bool
	RelayPath                                                         string
	ID, At, Duration                                                  int64
	TimingID, User, Key, Model, Requested, Effort, ResponseID, Reason string
	Status, UpstreamStatus                                            int
	Failed                                                            bool
	Usage                                                             agy.Usage
}

func (s *Store) AGYRequestPage(ctx context.Context, from, to int64, hashes []string, limit int, models ...string) ([]AGYRequestRow, int64, error) {
	where := ` WHERE started_ms>=? AND started_ms<?`
	args := []any{from, to}
	if len(hashes) == 1 {
		where += ` AND key_hash=?`
		args = append(args, hashes[0])
	} else if len(hashes) > 1 {
		b, _ := json.Marshal(hashes)
		where += ` AND key_hash IN (SELECT value FROM json_each(?))`
		args = append(args, string(b))
	}
	if len(models) > 0 {
		b, _ := json.Marshal(models)
		where += ` AND model IN (SELECT value FROM json_each(?))`
		args = append(args, string(b))
	}
	var total int64
	all := append(append([]any{}, args...), args...)
	if e := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM agy_requests`+where+`)+(SELECT COUNT(*) FROM relay_receipts`+where+` AND origin='native')`, all...).Scan(&total); e != nil {
		return nil, 0, e
	}
	// The global top N can contain at most N rows from either source. Filter
	// before taking each indexed prefix, then enrich only the selected rows.
	// Equal timestamps and IDs resolve consistently in favor of the gateway.
	limit = min(max(limit, 1), 5000)
	prefix := append(append([]any(nil), args...), limit)
	args = append(append(prefix, prefix...), limit)
	rows, e := s.db.QueryContext(ctx, `WITH
 gateway AS MATERIALIZED (SELECT id FROM agy_requests`+where+` ORDER BY started_ms DESC,id DESC LIMIT ?),
 native AS MATERIALIZED (SELECT rowid AS id FROM relay_receipts`+where+` AND origin='native' ORDER BY started_ms DESC,rowid DESC LIMIT ?)
 SELECT a.id AS id,a.timing_id,a.user_id,a.key_hash,a.started_ms AS started_ms,a.model,a.requested_model,a.effort,a.response_id,a.status,a.failed,a.reason,
 a.duration_ms,a.input_tokens,a.output_tokens,a.cached_tokens,a.reasoning_tokens,a.total_tokens,a.usage_known,
 COALESCE(p.endpoint,''),COALESCE(n.user_agent,''),COALESCE(n.outcome,''),0 AS native_only,COALESCE(n.upstream_status,0)
 FROM gateway g JOIN agy_requests a ON a.id=g.id
 LEFT JOIN relay_paths p ON p.timing_id=a.timing_id LEFT JOIN relay_receipts n ON n.timing_id=a.timing_id
 UNION ALL
 SELECT n.rowid,'native:'||n.request_id,COALESCE(k.user_id,''),n.key_hash,n.started_ms,n.model,n.requested_model,n.effort,n.response_id,n.status,n.outcome<>'succeeded',
 '',n.duration_ms,n.input_tokens,n.output_tokens,n.cached_tokens,n.reasoning_tokens,n.total_tokens,n.usage_known,n.endpoint,n.user_agent,n.outcome,1,n.upstream_status
 FROM native d JOIN relay_receipts n ON n.rowid=d.id LEFT JOIN api_keys k ON k.key_hash=n.key_hash
 ORDER BY started_ms DESC,id DESC,native_only ASC LIMIT ?`, args...)
	if e != nil {
		return nil, 0, e
	}
	defer rows.Close()
	var out []AGYRequestRow
	for rows.Next() {
		var v AGYRequestRow
		if e = rows.Scan(&v.ID, &v.TimingID, &v.User, &v.Key, &v.At, &v.Model, &v.Requested, &v.Effort, &v.ResponseID, &v.Status, &v.Failed, &v.Reason, &v.Duration, &v.Usage.Input, &v.Usage.Output, &v.Usage.Cache, &v.Usage.Reasoning, &v.Usage.Total, &v.Usage.Known, &v.RelayPath, &v.UserAgent, &v.NativeOutcome, &v.NativeOnly, &v.UpstreamStatus); e != nil {
			return nil, 0, e
		}
		out = append(out, v)
	}
	return out, total, rows.Err()
}
