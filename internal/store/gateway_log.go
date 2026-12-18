package store

import (
	"context"
	"encoding/json"
	"time"
)

// A request can finish writing its timing and its encrypted dialogue in
// either order. Both use the same local ID. Only match upstream IDs within
// their key, and never infer a link from a similar timestamp or model.
type GatewayLogRef struct {
	LocalID, RequestID, KeyHash string
}

// Captures and trend samples share a local ID even after timing details expire.
func (s *Store) GatewayCaptureDuration(ctx context.Context, capture GatewayCapture) (int64, error) {
	var total int64
	err := s.db.QueryRowContext(ctx, `SELECT total_ms FROM gateway_timing_samples
		WHERE id=? AND user_id=? AND started_at_ms=?`, capture.ID, capture.UserID, capture.CreatedAt.UnixMilli()).Scan(&total)
	return total, err
}

func (s *Store) ProtectGatewayLog(ctx context.Context, refs []GatewayLogRef, until time.Time) error {
	if len(refs) == 0 {
		return nil
	}
	raw, err := json.Marshal(refs)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM gateway_log_pins WHERE until_ms<=?`, time.Now().UnixMilli()); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `WITH refs AS MATERIALIZED (
		SELECT value->>'LocalID' AS local_id,value->>'RequestID' AS trace,value->>'KeyHash' AS key_hash
		FROM json_each(?)
	), ids AS (
		SELECT local_id AS id FROM refs WHERE local_id<>''
		UNION
		SELECT t.id FROM refs r JOIN gateway_request_timings t
			ON t.cpa_request_id=r.trace AND t.api_key_hash=r.key_hash WHERE r.trace<>'' AND r.local_id=''
		UNION
		SELECT c.id FROM refs r JOIN gateway_captures c
			ON c.cpa_request_id=r.trace AND c.api_key_hash=r.key_hash WHERE r.trace<>'' AND r.local_id=''
	)
	INSERT INTO gateway_log_pins(id,until_ms) SELECT id,? FROM ids WHERE true
	ON CONFLICT(id) DO UPDATE SET until_ms=MAX(until_ms,excluded.until_ms)`, string(raw), until.UnixMilli())
	if err != nil {
		return err
	}
	return tx.Commit()
}
