package store

import (
	"context"
	"errors"
	"time"

	"cliproxy-portal/internal/domain"
)

// GatewayRequestTiming contains server-side timings and request metadata.
// It is saved independently of dialogue extraction, including empty/error bodies.
type GatewayRequestTiming struct {
	AGY               *AGYUsage
	ID                string
	UserID            string
	APIKeyHash        string
	CPARequestID      string
	UserAgent         string
	StartedAt         time.Time
	EndedAt           time.Time
	StartSource       string
	RequestReadMS     *int64
	UpstreamHeadersMS *int64
	ResponseStartedMS *int64
	TotalMS           int64
	Completed         bool
	StatusCode        int
	FailureReason     string
}

// Interrupted uploads never have a successful request-read boundary. Use the
// first error-response write as the cutoff for reception/error handling, without
// changing the raw NULL boundary. With no response, reception lasted to closure.
func GatewayTimingStages(row GatewayRequestTiming) GatewayRequestTiming {
	if row.RequestReadMS == nil && row.UpstreamHeadersMS == nil &&
		(row.FailureReason == "upload_interrupted" || row.FailureReason == "upload_interrupted_legacy") {
		end := row.TotalMS
		if row.ResponseStartedMS != nil {
			end = *row.ResponseStartedMS
			if end < 0 || end > row.TotalMS {
				return row
			}
		} else {
			row.ResponseStartedMS = &end
		}
		row.RequestReadMS = &end
	}
	return row
}

const gatewayTimingColumns = `id,user_id,api_key_hash,cpa_request_id,started_at_ms,ended_at_ms,start_source,request_read_ms,upstream_headers_ms,response_started_ms,total_ms,completed,status_code,failure_reason,user_agent`

// A trace and even HTTP 200 can precede an interrupted stream. Such calls
// may have no CPAMP event, so they must not evict a successful request.
const successfulGatewayTiming = `TRIM(cpa_request_id)<>'' AND completed=1 AND status_code<400 AND failure_reason=''`

func (s *Store) SaveGatewayRequestTiming(ctx context.Context, row GatewayRequestTiming) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO gateway_request_timings (`+gatewayTimingColumns+`)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, row.ID, row.UserID, row.APIKeyHash, row.CPARequestID,
		row.StartedAt.UnixMilli(), row.EndedAt.UnixMilli(), row.StartSource, row.RequestReadMS,
		row.UpstreamHeadersMS, row.ResponseStartedMS, row.TotalMS, row.Completed, row.StatusCode, row.FailureReason, row.UserAgent)
	if err != nil {
		return err
	}
	// Keep compact trend samples independently of the bounded detail rows. They
	// contain neither conversation content nor API keys/request identifiers.
	stages := GatewayTimingStages(row)
	if _, err = tx.ExecContext(ctx, `INSERT INTO gateway_timing_samples(id,user_id,started_at_ms,total_ms,request_read_ms,response_started_ms)
		VALUES(?,?,?,?,?,?)`, row.ID, row.UserID, row.StartedAt.UnixMilli(), row.TotalMS, stages.RequestReadMS, stages.ResponseStartedMS); err != nil {
		return err
	}
	if err = saveAGYUsage(ctx, tx, row); err != nil {
		return err
	}
	if row.AGY == nil {
		if err = saveGatewayFailure(ctx, tx, row); err != nil {
			return err
		}
	}
	// Keep 100 successful requests independently from other attempts. A page
	// still in cache can also refer to older IDs in either detail table.
	if _, err = tx.ExecContext(ctx, `DELETE FROM gateway_request_timings WHERE id IN
		(SELECT id FROM (
			SELECT id,ROW_NUMBER() OVER (
				PARTITION BY CASE WHEN `+successfulGatewayTiming+` THEN 1 ELSE 0 END
				ORDER BY started_at_ms DESC,id DESC
			) AS retention_rank FROM gateway_request_timings WHERE user_id=?
		) WHERE retention_rank>100 AND id NOT IN (
			SELECT id FROM gateway_log_pins WHERE until_ms>?
		))`, row.UserID, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

func scanGatewayTiming(scanner interface{ Scan(...any) error }) (GatewayRequestTiming, error) {
	var row GatewayRequestTiming
	var start, end int64
	err := scanner.Scan(&row.ID, &row.UserID, &row.APIKeyHash, &row.CPARequestID, &start, &end,
		&row.StartSource, &row.RequestReadMS, &row.UpstreamHeadersMS, &row.ResponseStartedMS,
		&row.TotalMS, &row.Completed, &row.StatusCode, &row.FailureReason, &row.UserAgent)
	row.StartedAt, row.EndedAt = time.UnixMilli(start).UTC(), time.UnixMilli(end).UTC()
	return row, err
}

func (s *Store) GatewayTimingByCPARequest(ctx context.Context, requestID, apiKeyHash string) (GatewayRequestTiming, error) {
	return scanGatewayTiming(s.db.QueryRowContext(ctx, `SELECT `+gatewayTimingColumns+`
		FROM gateway_request_timings WHERE cpa_request_id=? AND api_key_hash=? ORDER BY started_at_ms DESC LIMIT 1`, requestID, apiKeyHash))
}

func (s *Store) GatewayTimingByID(ctx context.Context, id, keyHash string) (GatewayRequestTiming, error) {
	return scanGatewayTiming(s.db.QueryRowContext(ctx, `SELECT `+gatewayTimingColumns+`
		FROM gateway_request_timings WHERE id=? AND api_key_hash=?`, id, keyHash))
}

// Local failures have no trace, or have been reconciled without a CPA event.
// Matched failures are shown through their upstream row, never a second row.
func (s *Store) GatewayUntracedFailures(ctx context.Context, from, to time.Time, userID string, limit int) ([]GatewayRequestTiming, int64, error) {
	where := ` WHERE (f.request_id='' OR (f.checked_at_ms>0 AND json_array_length(f.upstream_json)=0)) AND f.started_at_ms>=? AND f.started_at_ms<?`
	args := []any{from.UnixMilli(), to.UnixMilli()}
	if userID != "" {
		where += ` AND f.user_id=?`
		args = append(args, userID)
	}
	var count int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_request_failures f`+where, args...).Scan(&count); err != nil {
		return nil, 0, err
	}
	query := `SELECT f.id,f.user_id,f.api_key_hash,f.request_id,f.started_at_ms,f.ended_at_ms,
		COALESCE(d.start_source,'handler_started'),d.request_read_ms,d.upstream_headers_ms,d.response_started_ms,
		f.ended_at_ms-f.started_at_ms,0,f.status_code,COALESCE(NULLIF(d.failure_reason,''),f.failure_reason),COALESCE(d.user_agent,'')
		FROM gateway_request_failures f LEFT JOIN gateway_request_timings d ON d.id=f.id` + where + ` ORDER BY f.started_at_ms DESC,f.id DESC LIMIT ?`
	args = append(args, max(1, min(limit, 100)))
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var result []GatewayRequestTiming
	for rows.Next() {
		row, err := scanGatewayTiming(rows)
		if err != nil {
			return nil, 0, err
		}
		result = append(result, row)
	}
	return result, count, rows.Err()
}

type GatewayTimingTotal = domain.GatewayTimingTotal

// All three stages use the same complete sample cohort. NULL or inconsistent
// boundaries are unavailable, not zero-length stages. Completed=false samples
// remain eligible when their boundaries are valid (e.g. interrupted streams).
const validTimingStages = `request_read_ms>=0 AND response_started_ms>=request_read_ms AND total_ms>=response_started_ms`
const timingStageSums = `,COUNT(CASE WHEN ` + validTimingStages + ` THEN 1 END),
	COALESCE(SUM(CASE WHEN ` + validTimingStages + ` THEN request_read_ms END),0),
	COALESCE(SUM(CASE WHEN ` + validTimingStages + ` THEN response_started_ms-request_read_ms END),0),
	COALESCE(SUM(CASE WHEN ` + validTimingStages + ` THEN total_ms-response_started_ms END),0)`

// GatewayTimingTotals filters exact range boundaries before grouping. Average
// durations must be weighted by sample count, never by the number of buckets.
func (s *Store) GatewayTimingTotals(ctx context.Context, from, to time.Time, userID string, anchor time.Time, bucket time.Duration) ([]GatewayTimingTotal, error) {
	if bucket.Milliseconds() <= 0 || anchor.After(from) {
		return nil, errors.New("invalid timing bucket or anchor")
	}
	query := `SELECT ((started_at_ms-?)/?)*?+? AS bucket_ms,COUNT(*),SUM(total_ms)` + timingStageSums + `
		FROM gateway_timing_samples WHERE started_at_ms>=? AND started_at_ms<?`
	args := []any{anchor.UnixMilli(), bucket.Milliseconds(), bucket.Milliseconds(), anchor.UnixMilli(), from.UnixMilli(), to.UnixMilli()}
	if userID != "" {
		query += ` AND user_id=?`
		args = append(args, userID)
	}
	query += ` GROUP BY bucket_ms ORDER BY bucket_ms`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var totals []GatewayTimingTotal
	for rows.Next() {
		var total GatewayTimingTotal
		if err := rows.Scan(&total.BucketMS, &total.Samples, &total.TotalMS, &total.StageSamples, &total.UploadMS, &total.WaitMS, &total.ResponseMS); err != nil {
			return nil, err
		}
		totals = append(totals, total)
	}
	return totals, rows.Err()
}

func (s *Store) GatewayTimingSummary(ctx context.Context, from, to time.Time, userID string) (GatewayTimingTotal, error) {
	query := `SELECT COUNT(*),COALESCE(SUM(total_ms),0) FROM gateway_timing_samples WHERE started_at_ms>=? AND started_at_ms<?`
	args := []any{from.UnixMilli(), to.UnixMilli()}
	if userID != "" {
		query += ` AND user_id=?`
		args = append(args, userID)
	}
	var total GatewayTimingTotal
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&total.Samples, &total.TotalMS)
	return total, err
}
