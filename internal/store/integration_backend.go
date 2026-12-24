package store

import (
	"context"
	"errors"
	"strings"
)

const integrationBackendKey = "portal:integration_backend:v1"

const (
	IntegrationBackendCPAMP = "cpamp"
	IntegrationBackendCPR   = "cpr"
)

// IntegrationBackend selects which upstream management and gateway backend the
// portal should use after startup. CPAMP remains the safe default for existing
// installations.
func (s *Store) IntegrationBackend(ctx context.Context) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key=?`, integrationBackendKey).Scan(&value)
	if errors.Is(err, ErrNotFound) {
		return IntegrationBackendCPAMP, nil
	}
	if err != nil {
		return "", err
	}
	value = strings.ToLower(strings.TrimSpace(value))
	if value != IntegrationBackendCPR {
		return IntegrationBackendCPAMP, nil
	}
	return value, nil
}

func (s *Store) SetIntegrationBackend(ctx context.Context, value string) error {
	value = strings.ToLower(strings.TrimSpace(value))
	if value != IntegrationBackendCPAMP && value != IntegrationBackendCPR {
		return errors.New("invalid integration backend")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, integrationBackendKey, value)
	return err
}
