package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"cliproxy-portal/internal/agy"
)

// Gateway rows describe delivery. Native receipts describe upstream execution.
// Store both identities so ingestion is idempotent across restarts and restores.
const relayUsageSchema = `
CREATE TABLE IF NOT EXISTS relay_gateway_ids (
 timing_id TEXT PRIMARY KEY,request_id TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_relay_gateway_id ON relay_gateway_ids(request_id);
CREATE TABLE IF NOT EXISTS relay_key_bindings(
 key_id TEXT PRIMARY KEY,key_hash TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS relay_deferred(
 request_id TEXT PRIMARY KEY,key_id TEXT NOT NULL,started_ms INTEGER NOT NULL,receipt TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_relay_deferred_time ON relay_deferred(started_ms);
CREATE TABLE IF NOT EXISTS relay_receipts(
 request_id TEXT PRIMARY KEY, timing_id TEXT, key_hash TEXT NOT NULL,
 response_id TEXT NOT NULL, origin TEXT NOT NULL, outcome TEXT NOT NULL,
 started_ms INTEGER NOT NULL,duration_ms INTEGER NOT NULL,endpoint TEXT NOT NULL,
 model TEXT NOT NULL,requested_model TEXT NOT NULL,effort TEXT NOT NULL,status INTEGER NOT NULL, upstream_status INTEGER NOT NULL DEFAULT 0,
 user_agent TEXT NOT NULL,input_tokens INTEGER NOT NULL,output_tokens INTEGER NOT NULL,
 cached_tokens INTEGER NOT NULL,reasoning_tokens INTEGER NOT NULL,total_tokens INTEGER NOT NULL,
 usage_known INTEGER NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS idx_relay_receipt_timing ON relay_receipts(timing_id) WHERE timing_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_relay_receipt_time ON relay_receipts(origin,started_ms);
CREATE INDEX IF NOT EXISTS idx_relay_receipt_started ON relay_receipts(started_ms);
CREATE INDEX IF NOT EXISTS idx_relay_receipt_key ON relay_receipts(key_hash,started_ms);
CREATE INDEX IF NOT EXISTS idx_relay_native_key_time ON relay_receipts(key_hash,started_ms) WHERE origin='native';
CREATE INDEX IF NOT EXISTS idx_relay_receipt_response ON relay_receipts(key_hash,response_id) WHERE response_id<>'';
`

type RelayReceipt struct {
	ID, KeyHash, ResponseID, Model, Requested, Effort, Path, Outcome, Agent string
	StartedMS, DurationMS                                                   int64
	Status, UpstreamStatus                                                  int
	Usage                                                                   agy.Usage
}

// Persist only verified hashes. An ID must never be reassigned to a different
// user by a stale CPR inventory or by a restore from a different deployment.
func (s *Store) BindRelayKey(ctx context.Context, id, hash string) error {
	return bindRelayKey(ctx, s.db, id, hash)
}

func bindRelayKey(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, id, hash string) error {
	if id == "" || hash == "" {
		return errors.New("CPR Key 身份缺失")
	}
	result, err := db.ExecContext(ctx, `INSERT INTO relay_key_bindings(key_id,key_hash) VALUES(?,?) ON CONFLICT(key_id) DO UPDATE SET key_hash=excluded.key_hash WHERE key_hash=excluded.key_hash`, id, hash)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("CPR Key 的归属不一致")
	}
	return nil
}

func (s *Store) RelayKeyHash(ctx context.Context, id string) (string, error) {
	var hash string
	err := s.db.QueryRowContext(ctx, `SELECT key_hash FROM relay_key_bindings WHERE key_id=?`, id).Scan(&hash)
	return hash, err
}

// Removed CPR identities cannot be matched by name or prefix. Keep their
// sanitized counters separate until the portal has verified a binding. This
// must never hold the pagination cursor back for other clients.
func (s *Store) DeferRelayUsage(ctx context.Context, id string, r RelayReceipt) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO relay_deferred(request_id,key_id,started_ms,receipt) VALUES(?,?,?,?)`, r.ID, id, r.StartedMS, string(data))
	return err
}

func (s *Store) BoundRelayReceipts(ctx context.Context) ([]RelayReceipt, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT d.receipt,COALESCE(b.key_hash,a.key_hash)
 FROM relay_deferred d LEFT JOIN relay_key_bindings b ON d.key_id=b.key_id
 LEFT JOIN relay_gateway_ids g ON d.request_id=g.request_id LEFT JOIN agy_requests a ON a.timing_id=g.timing_id
 WHERE COALESCE(b.key_hash,a.key_hash) IS NOT NULL AND (b.key_hash IS NULL OR a.key_hash IS NULL OR b.key_hash=a.key_hash)
 ORDER BY d.started_ms LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RelayReceipt
	for rows.Next() {
		var body, hash string
		if err = rows.Scan(&body, &hash); err != nil {
			return nil, err
		}
		var receipt RelayReceipt
		if err = json.Unmarshal([]byte(body), &receipt); err != nil {
			return nil, err
		}
		receipt.KeyHash = hash
		out = append(out, receipt)
	}
	return out, rows.Err()
}

// MissingRelayUsage checks a whole CPR page in one read. An absent ID has
// already been imported or deferred. An empty hash needs a native lookup.
func (s *Store) MissingRelayUsage(ctx context.Context, ids []string) (map[string]string, error) {
	missing := make(map[string]string)
	if len(ids) == 0 {
		return missing, nil
	}
	data, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT i.value,
 COALESCE((SELECT a.key_hash FROM relay_gateway_ids g JOIN agy_requests a USING(timing_id) WHERE g.request_id=i.value LIMIT 1),'')
 FROM json_each(?) i WHERE NOT EXISTS(SELECT 1 FROM relay_receipts WHERE request_id=i.value)
 AND NOT EXISTS(SELECT 1 FROM relay_deferred WHERE request_id=i.value)`, string(data))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, hash string
		if err := rows.Scan(&id, &hash); err != nil {
			return nil, err
		}
		missing[id] = hash
	}
	return missing, rows.Err()
}

func (s *Store) RelayUsageIdentity(ctx context.Context, id string) (bool, string, error) {
	missing, err := s.MissingRelayUsage(ctx, []string{id})
	hash, ok := missing[id]
	return !ok && err == nil, hash, err
}

func (s *Store) RelayUsageCursor(ctx context.Context) (time.Time, error) {
	var ms int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM settings WHERE key='gateway:cpr-usage-cursor'),0)`).Scan(&ms)
	if ms <= 0 {
		return time.Time{}, err
	}
	return time.UnixMilli(ms), err
}
func (s *Store) SaveRelayUsageCursor(ctx context.Context, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES('gateway:cpr-usage-cursor',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, at.UnixMilli())
	return err
}

func (s *Store) ApplyRelayReceipt(ctx context.Context, r RelayReceipt) (string, error) {
	origin, _, err := s.RecordRelayReceipt(ctx, r)
	return origin, err
}

// RecordRelayReceipt returns the time of the changed usage row. Gateway
// timestamps may differ from CPR's start time across a reporting boundary.
// A duplicate or quarantined receipt does not affect displayed usage.
func (s *Store) RecordRelayReceipt(ctx context.Context, r RelayReceipt) (string, int64, error) {
	if r.ID == "" || r.KeyHash == "" || r.StartedMS <= 0 || r.Model == "" {
		return "", 0, errors.New("CPR 用量缺少必要字段")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM relay_deferred WHERE request_id=?`, r.ID); err != nil {
		return "", 0, err
	}
	at := r.StartedMS
	var origin, timing string
	err = tx.QueryRowContext(ctx, `SELECT origin FROM relay_receipts WHERE request_id=?`, r.ID).Scan(&origin)
	if err == nil {
		return origin, 0, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", 0, err
	}
	err = tx.QueryRowContext(ctx, `SELECT a.timing_id,a.started_ms FROM relay_gateway_ids g JOIN agy_requests a USING(timing_id)
 WHERE g.request_id=? AND a.key_hash=? ORDER BY a.id LIMIT 1`, r.ID, r.KeyHash).Scan(&timing, &at)
	if errors.Is(err, sql.ErrNoRows) && r.ResponseID != "" {
		// Never pair by timestamp, account name, model name or token count.
		err = tx.QueryRowContext(ctx, `SELECT a.timing_id,a.started_ms FROM agy_requests a JOIN relay_paths p USING(timing_id)
  WHERE a.key_hash=? AND a.response_id=? AND a.response_id<>'' AND NOT EXISTS (SELECT 1 FROM relay_gateway_ids WHERE timing_id=a.timing_id)
  AND NOT EXISTS (SELECT 1 FROM relay_receipts WHERE timing_id=a.timing_id) ORDER BY a.id LIMIT 1`, r.KeyHash, r.ResponseID).Scan(&timing, &at)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", 0, err
	}
	switch {
	case timing != "":
		origin = "gateway"
		if err = correctRelayUsage(ctx, tx, timing, r); err != nil {
			return "", 0, err
		}
	default:
		origin = "native"
		// If an older gateway attempt has no ID, do not guess its delivery
		// status or count another request. Only add unequivocally missing tokens.
		var candidates, known int
		err = tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(a.usage_known),0) FROM agy_requests a JOIN relay_paths p USING(timing_id)
  WHERE a.key_hash=? AND a.started_ms BETWEEN ? AND ? AND a.ended_ms>=? AND p.endpoint=?
  AND (a.requested_model=? OR a.requested_model='' OR ?='') AND a.response_id=''
  AND NOT EXISTS(SELECT 1 FROM relay_gateway_ids WHERE timing_id=a.timing_id)
  AND NOT EXISTS(SELECT 1 FROM relay_receipts WHERE timing_id=a.timing_id)`,
			r.KeyHash, r.StartedMS-86400000, r.StartedMS+1000, r.StartedMS-1000, r.Path, r.Requested, r.Requested, r.Requested).Scan(&candidates, &known)
		if err != nil {
			return "", 0, err
		}
		if candidates > 0 {
			origin = "supplement"
		}
		if known > 0 {
			origin = "review"
		}
		if r.ResponseID != "" {
			var repeated bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM relay_receipts WHERE key_hash=? AND response_id=? AND response_id<>'' AND usage_known AND origin!='review')
    OR EXISTS(SELECT 1 FROM agy_requests WHERE key_hash=? AND response_id=? AND response_id<>'' AND usage_known)`, r.KeyHash, r.ResponseID, r.KeyHash, r.ResponseID).Scan(&repeated)
			if err != nil {
				return "", 0, err
			}
			if repeated {
				origin = "review"
			}
		}
	}
	u := r.Usage
	_, err = tx.ExecContext(ctx, `INSERT INTO relay_receipts(request_id,timing_id,key_hash,response_id,origin,outcome,started_ms,duration_ms,endpoint,model,requested_model,effort,status,upstream_status,user_agent,input_tokens,output_tokens,cached_tokens,reasoning_tokens,total_tokens,usage_known)
 VALUES(?,NULLIF(?,''),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.ID, timing, r.KeyHash, r.ResponseID, origin, r.Outcome, r.StartedMS, r.DurationMS, r.Path, r.Model, r.Requested, r.Effort, r.Status, r.UpstreamStatus, r.Agent, u.Input, u.Output, u.Cache, u.Reasoning, u.Total, u.Known)
	if err != nil {
		return "", 0, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE api_keys SET last_seen_at_ms=? WHERE key_hash=? AND COALESCE(last_seen_at_ms,0)<?`, r.StartedMS, r.KeyHash, r.StartedMS); err != nil {
		return "", 0, err
	}
	if origin == "review" {
		at = 0
	}
	return origin, at, tx.Commit()
}

// Correct the measured numbers without turning a broken client connection
// into a successful delivery. Rebuild only the affected per-minute buckets.
func correctRelayUsage(ctx context.Context, tx *sql.Tx, timing string, r RelayReceipt) error {
	var oldModel, response string
	var alreadyFailed bool
	var at int64
	var prev agy.Usage
	err := tx.QueryRowContext(ctx, `SELECT started_ms,model,response_id,failed,input_tokens,output_tokens,cached_tokens,reasoning_tokens,total_tokens,usage_known
 FROM agy_requests WHERE timing_id=? AND key_hash=?`, timing, r.KeyHash).Scan(&at, &oldModel, &response, &alreadyFailed, &prev.Input, &prev.Output, &prev.Cache, &prev.Reasoning, &prev.Total, &prev.Known)
	if err != nil {
		return err
	}
	u := r.Usage
	if !u.Known {
		u = prev
	}
	if response == "" {
		response = r.ResponseID
	}
	if u.Known && response != "" && u.Total > 0 {
		var already bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agy_requests WHERE key_hash=? AND response_id=? AND response_id<>'' AND timing_id<>? AND usage_known=1 AND total_tokens>0)`, r.KeyHash, response, timing).Scan(&already)
		if err != nil {
			return err
		}
		if already {
			u = agy.Usage{Known: true}
		}
	}
	// A completed HTTP transport can still contain a failed or cancelled
	// generation. Do not erase existing gateway failures or their HTTP code.
	failedNow := !alreadyFailed && (r.Outcome == "failed" || r.Outcome == "cancelled" || r.Outcome == "incomplete")
	if failedNow {
		if _, err = tx.ExecContext(ctx, `UPDATE agy_requests SET failed=1,reason=? WHERE timing_id=?`, "cpr_"+r.Outcome, timing); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE agy_requests SET model=?,requested_model=COALESCE(NULLIF(?,''),requested_model),effort=COALESCE(NULLIF(?,''),effort),response_id=?,
 input_tokens=?,output_tokens=?,cached_tokens=?,reasoning_tokens=?,total_tokens=?,usage_known=?
 WHERE timing_id=? AND key_hash=?`, r.Model, r.Requested, r.Effort, response, u.Input, u.Output, u.Cache, u.Reasoning, u.Total, u.Known, timing, r.KeyHash)
	if err != nil || (!failedNow && oldModel == r.Model && prev == u) {
		return err
	}
	minute := at / 60000 * 60000
	for model := range map[string]bool{oldModel: true, r.Model: true} {
		_, err = tx.ExecContext(ctx, `DELETE FROM agy_usage_minutes WHERE minute_ms=? AND key_hash=? AND model=?`, minute, r.KeyHash, model)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO agy_usage_minutes(minute_ms,key_hash,model,calls,success,failures,input_tokens,output_tokens,cached_tokens,reasoning_tokens,total_tokens,unknown_usage,total_duration_ms,last_seen_ms)
  SELECT ?,key_hash,model,COUNT(*),SUM(1-failed),SUM(failed),SUM(input_tokens),SUM(output_tokens),SUM(cached_tokens),SUM(reasoning_tokens),SUM(total_tokens),SUM(1-usage_known),SUM(duration_ms),MAX(started_ms)
  FROM agy_requests WHERE started_ms>=? AND started_ms<? AND key_hash=? AND model=? GROUP BY key_hash,model`, minute, minute, minute+60000, r.KeyHash, model)
		if err != nil {
			return err
		}
	}
	return nil
}

// A slow downstream flush can finish after a CPR polling round. Transfer the
// native receipt to the gateway row in the same transaction as its insertion.
func linkRelayTiming(ctx context.Context, tx *sql.Tx, row GatewayRequestTiming) error {
	native := strings.TrimSpace(row.AGY.RelayID)
	if native != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO relay_gateway_ids(timing_id,request_id) VALUES(?,?)`, row.ID, native); err != nil {
			return err
		}
	}
	if native == "" && row.AGY.ResponseID == "" {
		return nil
	}
	var r RelayReceipt
	r.KeyHash = row.APIKeyHash
	q := `SELECT request_id,response_id,model,requested_model,effort,outcome,input_tokens,output_tokens,cached_tokens,reasoning_tokens,total_tokens,usage_known FROM relay_receipts
 WHERE key_hash=? AND timing_id IS NULL AND `
	args := []any{row.APIKeyHash}
	if native != "" {
		q += "request_id=?"
		args = append(args, native)
	} else {
		q += "response_id=? AND response_id<>'' AND origin!='review' ORDER BY started_ms LIMIT 1"
		args = append(args, row.AGY.ResponseID)
	}
	err := tx.QueryRowContext(ctx, q, args...).Scan(&r.ID, &r.ResponseID, &r.Model, &r.Requested, &r.Effort, &r.Outcome, &r.Usage.Input, &r.Usage.Output, &r.Usage.Cache, &r.Usage.Reasoning, &r.Usage.Total, &r.Usage.Known)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = correctRelayUsage(ctx, tx, row.ID, r); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE relay_receipts SET origin='gateway',timing_id=? WHERE request_id=?`, row.ID, r.ID)
	return err
}

type RelayUsageSummary struct {
	Gateway, Native, Supplement, Review, Interrupted, Unassigned int64
	SupplementTokens                                             int64
}

func (s *Store) RelayUsageSummary(ctx context.Context, from time.Time) (RelayUsageSummary, error) {
	var r RelayUsageSummary
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE origin='gateway'),COUNT(*) FILTER (WHERE origin='native'),
 COUNT(*) FILTER (WHERE origin='supplement'),COUNT(*) FILTER (WHERE origin='review'),COUNT(*) FILTER (WHERE outcome='succeeded' AND a.failed=1),
 COALESCE(SUM(CASE WHEN origin='supplement' THEN n.total_tokens ELSE 0 END),0),(SELECT COUNT(*) FROM relay_deferred WHERE started_ms>=?)
 FROM relay_receipts n LEFT JOIN agy_requests a USING(timing_id) WHERE n.started_ms>=?`, from.UnixMilli(), from.UnixMilli()).Scan(&r.Gateway, &r.Native, &r.Supplement, &r.Review, &r.Interrupted, &r.SupplementTokens, &r.Unassigned)
	return r, err
}
