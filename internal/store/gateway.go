package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// HistoricalRequestClients reads only the requested user's events. CPAMP's
// filtered event page can omit the user agent even when the raw event has it.
func (s *Store) HistoricalRequestClients(ctx context.Context, userID string, eventHashes []string) (map[[2]string]string, error) {
	if userID == "" || len(eventHashes) == 0 {
		return nil, nil
	}
	payload, err := json.Marshal(eventHashes)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT h.event_hash,h.api_key_hash,h.user_agent
		FROM request_client_history h JOIN api_keys k ON k.key_hash=h.api_key_hash
		WHERE h.event_hash IN (SELECT value FROM json_each(?)) AND k.user_id=?`, string(payload), userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	clients := make(map[[2]string]string)
	for rows.Next() {
		var eventHash, keyHash, agent string
		if err := rows.Scan(&eventHash, &keyHash, &agent); err != nil {
			return nil, err
		}
		clients[[2]string{eventHash, keyHash}] = agent
	}
	return clients, rows.Err()
}

// GatewayCapture is metadata only. Request and response bodies are stored as
// encrypted files outside SQLite so normal database queries never load them.
type GatewayCapture struct {
	ID                  string
	UserID              string
	APIKeyHash          string
	CPARequestID        string
	CreatedAt           time.Time
	Method              string
	Path                string
	RequestedModel      string
	StatusCode          int
	RequestContentType  string
	ResponseContentType string
	RequestTruncated    bool
	ResponseTruncated   bool
}

const gatewayCaptureColumns = `id,user_id,api_key_hash,cpa_request_id,created_at_ms,method,path,requested_model,status_code,request_content_type,response_content_type,request_truncated,response_truncated`

// GatewayCaptureMessage references one encrypted, per-user shared message.
type GatewayCaptureMessage struct {
	Side string
	ID   string
	Role string
}

type GatewayCaptureDeletion struct {
	CaptureIDs []string
	MessageIDs []string
}

func scanGatewayCapture(scanner interface{ Scan(...any) error }) (GatewayCapture, error) {
	var row GatewayCapture
	var created int64
	var requestTruncated, responseTruncated int
	err := scanner.Scan(&row.ID, &row.UserID, &row.APIKeyHash, &row.CPARequestID, &created, &row.Method, &row.Path, &row.RequestedModel, &row.StatusCode, &row.RequestContentType, &row.ResponseContentType, &requestTruncated, &responseTruncated)
	row.CreatedAt = time.UnixMilli(created).UTC()
	row.RequestTruncated = requestTruncated != 0
	row.ResponseTruncated = responseTruncated != 0
	return row, err
}

func (s *Store) SaveGatewayCapture(ctx context.Context, row GatewayCapture) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO gateway_captures (`+gatewayCaptureColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, row.ID, row.UserID, row.APIKeyHash, row.CPARequestID, row.CreatedAt.UnixMilli(), row.Method, row.Path, row.RequestedModel, row.StatusCode, row.RequestContentType, row.ResponseContentType, row.RequestTruncated, row.ResponseTruncated)
	return err
}

func (s *Store) SaveGatewayCaptureWithMessages(ctx context.Context, row GatewayCapture, messages []GatewayCaptureMessage) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO gateway_captures (`+gatewayCaptureColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, row.ID, row.UserID, row.APIKeyHash, row.CPARequestID, row.CreatedAt.UnixMilli(), row.Method, row.Path, row.RequestedModel, row.StatusCode, row.RequestContentType, row.ResponseContentType, row.RequestTruncated, row.ResponseTruncated); err != nil {
		return err
	}
	for position, message := range messages {
		if _, err := tx.ExecContext(ctx, `INSERT INTO gateway_capture_messages(capture_id,side,position,message_id,role) VALUES(?,?,?,?,?)`, row.ID, message.Side, position, message.ID, message.Role); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) GatewayCaptureMessages(ctx context.Context, captureID, side string) ([]GatewayCaptureMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT message_id,role FROM gateway_capture_messages WHERE capture_id=? AND side=? ORDER BY position`, captureID, side)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var messages []GatewayCaptureMessage
	for rows.Next() {
		var message GatewayCaptureMessage
		if err := rows.Scan(&message.ID, &message.Role); err != nil {
			return nil, err
		}
		message.Side = side
		messages = append(messages, message)
	}
	return messages, rows.Err()
}

func (s *Store) GatewayCaptureByID(ctx context.Context, id string) (GatewayCapture, error) {
	return scanGatewayCapture(s.db.QueryRowContext(ctx, `SELECT `+gatewayCaptureColumns+` FROM gateway_captures WHERE id=?`, id))
}

func (s *Store) GatewayCaptureIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM gateway_captures`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

func (s *Store) ReferencedGatewayMessageIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT message_id FROM gateway_capture_messages`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

func (s *Store) GatewayCaptureByCPARequest(ctx context.Context, requestID, apiKeyHash string) (GatewayCapture, error) {
	return scanGatewayCapture(s.db.QueryRowContext(ctx, `SELECT `+gatewayCaptureColumns+` FROM gateway_captures WHERE cpa_request_id=? AND api_key_hash=? ORDER BY created_at_ms DESC LIMIT 1`, requestID, apiKeyHash))
}

func (s *Store) ListGatewayCaptures(ctx context.Context, userID string, limit int) ([]GatewayCapture, error) {
	if limit < 1 || limit > 1000 {
		limit = 100
	}
	query := `SELECT ` + gatewayCaptureColumns + ` FROM gateway_captures`
	args := []any{}
	if userID != "" {
		query += ` WHERE user_id=?`
		args = append(args, userID)
	}
	query += ` ORDER BY created_at_ms DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]GatewayCapture, 0)
	for rows.Next() {
		row, scanErr := scanGatewayCapture(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// DeleteGatewayCapturesExceptFormat removes records from obsolete capture
// formats, including both standalone and shared-message plain-text records.
func (s *Store) DeleteGatewayCapturesExceptFormat(ctx context.Context, contentType string) (GatewayCaptureDeletion, error) {
	return s.deleteGatewayCaptures(ctx, `SELECT id FROM gateway_captures WHERE request_content_type<>?`, contentType)
}

// Keep the existing capture windows, plus the successful timing window.
// A disconnected stream may already have saved its capture before its
// final timing is known, so a capture's HTTP status alone is insufficient.
func (s *Store) DeleteExcessGatewayCaptures(ctx context.Context, userID string, limit int) (GatewayCaptureDeletion, error) {
	if limit < 0 {
		limit = 0
	}
	return s.deleteGatewayCaptures(ctx, `SELECT id FROM (
		SELECT id,ROW_NUMBER() OVER (
			PARTITION BY CASE WHEN TRIM(cpa_request_id)='' THEN 0 ELSE 1 END
			ORDER BY created_at_ms DESC,id DESC
		) AS retention_rank FROM gateway_captures WHERE user_id=?
	) WHERE retention_rank>? AND (?=0 OR id NOT IN (
		SELECT id FROM gateway_log_pins WHERE until_ms>?
		UNION ALL
		SELECT id FROM (
			SELECT id FROM gateway_request_timings WHERE user_id=? AND `+successfulGatewayTiming+`
			ORDER BY started_at_ms DESC,id DESC LIMIT ?
		)
	))`, userID, limit, limit, time.Now().UnixMilli(), userID, limit)
}

func (s *Store) deleteGatewayCaptures(ctx context.Context, query string, args ...any) (GatewayCaptureDeletion, error) {
	var deleted GatewayCaptureDeletion
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return deleted, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return deleted, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return deleted, err
		}
		deleted.CaptureIDs = append(deleted.CaptureIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return deleted, err
	}
	_ = rows.Close()
	if len(deleted.CaptureIDs) == 0 {
		return deleted, nil
	}
	candidates := make(map[string]bool)
	for _, id := range deleted.CaptureIDs {
		messageRows, err := tx.QueryContext(ctx, `SELECT message_id FROM gateway_capture_messages WHERE capture_id=?`, id)
		if err != nil {
			return deleted, err
		}
		for messageRows.Next() {
			var messageID string
			if err := messageRows.Scan(&messageID); err != nil {
				_ = messageRows.Close()
				return deleted, err
			}
			candidates[messageID] = true
		}
		if err := messageRows.Err(); err != nil {
			_ = messageRows.Close()
			return deleted, err
		}
		_ = messageRows.Close()
		if _, err := tx.ExecContext(ctx, `DELETE FROM gateway_captures WHERE id=?`, id); err != nil {
			return deleted, err
		}
	}
	for messageID := range candidates {
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM gateway_capture_messages WHERE message_id=? LIMIT 1`, messageID).Scan(&exists)
		if err == sql.ErrNoRows {
			deleted.MessageIDs = append(deleted.MessageIDs, messageID)
		} else if err != nil {
			return deleted, err
		}
	}
	if err := tx.Commit(); err != nil {
		return GatewayCaptureDeletion{}, err
	}
	return deleted, nil
}
