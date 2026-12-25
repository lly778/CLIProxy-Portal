package store

import (
	"context"
	"errors"
)

const relaySetting = "gateway:use-codex-relay"

func (s *Store) RelayEnabled(ctx context.Context) (bool, error) {
	value, err := s.upstreamSetting(ctx, relaySetting)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return value == "yes", err
}
func (s *Store) SaveRelay(ctx context.Context, on bool) error {
	value := "no"
	if on {
		value = "yes"
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", relaySetting, value)
	return err
}
