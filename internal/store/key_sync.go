package store

import (
	"context"
	"database/sql"
	"errors"

	"cliproxy-portal/internal/domain"
)

// A pending hash always refers to the current portal status. Revocation
// supersedes issuance, including when a user claims a replacement key.
type PendingKey struct {
	Hash, Alias, Status, Target string
}

func (s *Store) PendingKeys(ctx context.Context) ([]PendingKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT k.key_hash,k.alias,k.status,p.target
		FROM key_sync_pending p JOIN api_keys k USING(key_hash)
		ORDER BY k.status='active', k.issued_at_ms, k.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingKey
	for rows.Next() {
		var k PendingKey
		if err := rows.Scan(&k.Hash, &k.Alias, &k.Status, &k.Target); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) PendingKeyTarget(ctx context.Context, hash string) (string, error) {
	var target string
	err := s.db.QueryRowContext(ctx, `SELECT target FROM key_sync_pending WHERE key_hash=?`, hash).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return target, err
}

func (s *Store) FinishKeySync(ctx context.Context, key PendingKey) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM key_sync_pending WHERE key_hash=? AND target=?
		AND EXISTS(SELECT 1 FROM api_keys WHERE key_hash=? AND status=?)`, key.Hash, key.Target, key.Hash, key.Status)
	return err
}

func (s *Store) SaveIssuedKey(ctx context.Context, key domain.APIKey, relayID, pending string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO api_keys(id,user_id,key_hash,last_four,alias,status,issued_at_ms)
		VALUES(?,?,?,?,?,'active',?)`, key.ID, key.UserID, key.Hash, key.LastFour, key.Alias, timeMS(key.IssuedAt)); err != nil {
		return err
	}
	if relayID != "" {
		if err = bindRelayKey(ctx, tx, relayID, key.Hash); err != nil {
			return err
		}
	}
	if pending != "" {
		if _, err = tx.ExecContext(ctx, `INSERT INTO key_sync_pending VALUES(?,?)`, key.Hash, pending); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) SaveRevokedKey(ctx context.Context, hash, status, pending string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE api_keys SET status=?,revoked_at_ms=? WHERE key_hash=?`, status, nowMS(), hash); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM key_sync_pending WHERE key_hash=?`, hash); err != nil {
		return err
	}
	if pending != "" {
		if _, err = tx.ExecContext(ctx, `INSERT INTO key_sync_pending VALUES(?,?)`, hash, pending); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) RelayKeyIDs(ctx context.Context, hash string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key_id FROM relay_key_bindings WHERE key_hash=?`, hash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
