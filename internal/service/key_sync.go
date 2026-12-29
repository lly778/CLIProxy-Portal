package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/relay"
	"cliproxy-portal/internal/security"
	"cliproxy-portal/internal/store"
)

// Probe before writing. An unavailable inventory is not an empty one, and
// a failed write to a reachable backend is not a successful offline issue.
type keyBackends struct {
	cpa, cpr bool
	pending  string
	raw      map[string]string
	rows     []relay.Entry
}

func (k *Keys) keyBackends(ctx context.Context) (keyBackends, error) {
	b := keyBackends{raw: make(map[string]string)}
	if k.CPAMP != nil {
		read, cancel := context.WithTimeout(ctx, 5*time.Second)
		keys, err := k.CPAMP.ListAPIKeys(read)
		cancel()
		if err == nil {
			b.cpa = true
			for _, raw := range keys {
				b.raw[cpamp.HashAPIKey(raw)] = raw
			}
		} else if k.Relay == nil {
			return b, err
		}
	}
	if k.Relay != nil {
		read, cancel := context.WithTimeout(ctx, 5*time.Second)
		rows, err := k.Relay.Entries(read)
		cancel()
		if err == nil {
			b.cpr, b.rows = true, rows
		} else {
			b.pending = "cpr"
		}
	}
	if err := ctx.Err(); err != nil {
		return b, err
	}
	if !b.cpa && !b.cpr {
		return b, errors.New("CPA 和 CPR 均无法读取 Key，请稍后重试")
	}
	if !b.cpa {
		b.pending = "cpa"
	}
	return b, nil
}

func (k *Keys) addCPAKey(ctx context.Context, raw, alias string) error {
	if err := k.CPAMP.AddAPIKey(ctx, raw); err != nil {
		return err
	}
	if err := k.upsertAlias(ctx, cpamp.HashAPIKey(raw), alias); err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = k.CPAMP.RemoveAPIKey(cleanup, raw)
		return fmt.Errorf("写入 Key 别名失败: %w", err)
	}
	return nil
}

func (k *Keys) deleteCPAKey(ctx context.Context, raw, hash string) error {
	if raw != "" {
		if err := k.CPAMP.RemoveAPIKey(ctx, raw); err != nil {
			return err
		}
	}
	err := k.CPAMP.DeleteAlias(ctx, hash)
	var httpErr *cpamp.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == 404 {
		return nil
	}
	return err
}

// Reverse sync can only read a key previously bound to this portal.
func (k *Keys) boundRelayEntry(ctx context.Context, rows []relay.Entry, hash string) (relay.Entry, error) {
	ids, err := k.Store.RelayKeyIDs(ctx, hash)
	if err != nil {
		return relay.Entry{}, err
	}
	for _, row := range rows {
		if slices.Contains(ids, row.ID) {
			digest, err := k.Relay.EntryDigest(ctx, row)
			if err != nil {
				return relay.Entry{}, err
			}
			if digest != hash {
				return relay.Entry{}, errors.New("CPR Key 归属不一致")
			}
			return row, nil
		}
	}
	return relay.Entry{}, nil
}

func (k *Keys) boundRelayRaw(ctx context.Context, rows []relay.Entry, hash string) (string, error) {
	row, err := k.boundRelayEntry(ctx, rows, hash)
	if err != nil {
		return "", err
	}
	if row.ID == "" || !row.Enabled {
		return "", errors.New("CPR 中的门户 Key 缺失或已停用，请检查 Key 同步状态")
	}
	return k.Relay.BoundKey(ctx, row.ID, hash)
}

func (k *Keys) deleteRelayCopy(ctx context.Context, rows []relay.Entry, hash, raw string) error {
	row, err := k.boundRelayEntry(ctx, rows, hash)
	if err == nil && row.ID == "" && raw != "" {
		row, err = k.Relay.Match(ctx, rows, raw)
	}
	// Legacy imports or a lost create response may leave a copy without a
	// binding. Only consider unbound portal candidates and verify the full hash.
	if err == nil && row.ID == "" && raw == "" {
		for _, candidate := range rows {
			if candidate.Prefix == "" || (!strings.HasPrefix(candidate.Prefix, security.APIKeyPrefix) && !strings.HasPrefix(security.APIKeyPrefix, candidate.Prefix)) {
				continue
			}
			if _, e := k.Store.RelayKeyHash(ctx, candidate.ID); e == nil {
				continue
			} else if !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			digest, e := k.Relay.EntryDigest(ctx, candidate)
			if e != nil {
				return e
			}
			if digest == hash {
				row = candidate
				break
			}
		}
	}
	if err != nil || row.ID == "" {
		return err
	}
	if err = k.Store.BindRelayKey(ctx, row.ID, hash); err != nil {
		return err
	}
	return k.Relay.Delete(ctx, row.ID)
}

// Process tombstones before additions so that a previous key cannot retain
// its alias or be recreated. Retain failed work for the next manual sync.
func (k *Keys) syncPendingKey(ctx context.Context, b keyBackends, key store.PendingKey) error {
	raw := b.raw[key.Hash]
	if key.Status != "active" {
		if key.Target == "cpa" {
			return k.deleteCPAKey(ctx, raw, key.Hash)
		}
		return k.deleteRelayCopy(ctx, b.rows, key.Hash, raw)
	}
	if key.Target == "cpa" {
		source, err := k.boundRelayRaw(ctx, b.rows, key.Hash)
		if err != nil {
			return err
		}
		if raw != "" {
			return k.upsertAlias(ctx, key.Hash, key.Alias)
		}
		return k.addCPAKey(ctx, source, key.Alias)
	}
	if raw == "" {
		return errors.New("CPA 中缺少源 Key，未向 CPR 写入")
	}
	row, err := k.Relay.Match(ctx, b.rows, raw)
	if err != nil {
		return err
	}
	if row.ID == "" {
		row.ID, err = k.Relay.Register(ctx, raw, key.Alias)
		if err != nil {
			return err
		}
	} else if !row.Enabled {
		return errors.New("CPR 中的 Key 已停用，未自动启用")
	}
	return k.Store.BindRelayKey(ctx, row.ID, key.Hash)
}

// SyncablePendingKeyCount only advertises work the administrator can run now.
// An offline backend must not block the panel or consume the pending changes.
func (k *Keys) SyncablePendingKeyCount(ctx context.Context) int {
	if k.Store == nil || k.CPAMP == nil || k.Relay == nil {
		return 0
	}
	keys, err := k.Store.PendingKeys(ctx)
	if err != nil || len(keys) == 0 {
		return 0
	}
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	b, err := k.keyBackends(probe)
	if err != nil || !b.cpa || !b.cpr {
		return 0
	}
	return len(keys)
}

func (k *Keys) SyncRelay(ctx context.Context) error {
	k.routeMu.Lock()
	defer k.routeMu.Unlock()
	if k.Relay == nil {
		return errors.New("未配置 CPR")
	}
	b, err := k.keyBackends(ctx)
	if err != nil || !b.cpa || !b.cpr {
		return errors.New("请先启动 CPA / CPAMP 和 CPR，再同步 Key")
	}
	keys, err := k.Store.PendingKeys(ctx)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err = k.syncPendingKey(ctx, b, key); err != nil {
			return fmt.Errorf("同步未完成，已完成的操作会保留。%w", err)
		}
		if err = k.Store.FinishKeySync(ctx, key); err != nil {
			return err
		}
	}
	return k.checkRelayKeys(ctx, true, false)
}
