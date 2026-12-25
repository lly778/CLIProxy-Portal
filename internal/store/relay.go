package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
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

// RelayPolicy holds the options CPR does not provide natively.
// Model names are indexed case-insensitively, while public names preserve case.
type RelayRule struct {
	Disabled, Hide bool
	Cap            string
	Aliases        []string
}
type RelayPolicy map[string]RelayRule

// HiddenCatalogModels separates discovery from routing. Like CPA, only
// advertise enabled real names. Existing clients can still send an alias.
func (p RelayPolicy) HiddenCatalogModels() map[string]bool {
	hidden := make(map[string]bool)
	for id, rule := range p {
		if rule.Disabled || rule.Hide {
			hidden[id] = true
		}
		for _, alias := range rule.Aliases {
			name := strings.ToLower(strings.TrimSpace(alias))
			if _, real := p[name]; !real {
				hidden[name] = true
			}
		}
	}
	return hidden
}

func (p RelayPolicy) Blocked(id string) bool {
	rule := p[strings.ToLower(id)]
	return rule.Disabled || rule.Hide
}
func (p RelayPolicy) Resolve(id string) (string, bool) {
	for _, rule := range p {
		for _, a := range rule.Aliases {
			if strings.EqualFold(a, id) {
				return rule.Cap, rule.Disabled
			}
		}
	}
	rule := p[strings.ToLower(id)]
	return rule.Cap, rule.Disabled || rule.Hide
}
func (s *Store) RelayPolicy(ctx context.Context) (RelayPolicy, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='gateway:cpr-models'").Scan(&raw)
	if errors.Is(err, ErrNotFound) {
		return RelayPolicy{}, nil
	}
	if err != nil {
		return nil, err
	}
	var p RelayPolicy
	err = json.Unmarshal([]byte(raw), &p)
	return p, err
}
func (s *Store) SaveRelayPolicy(ctx context.Context, p RelayPolicy) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES('gateway:cpr-models',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", string(b))
	return err
}
