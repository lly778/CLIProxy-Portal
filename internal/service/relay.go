package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/domain"
	"cliproxy-portal/internal/relay"
	"cliproxy-portal/internal/store"
)

// Validate the destination without requiring the old backend to be online.
func (k *Keys) SwitchRelay(ctx context.Context, on bool) error {
	k.routeMu.Lock()
	defer k.routeMu.Unlock()
	if k.Relay == nil {
		return errors.New("未配置 CPR")
	}
	k.presetMu.Lock()
	defer k.presetMu.Unlock()
	if on == k.Relay.Active() {
		return nil
	}
	pending, err := k.Store.PendingKeys(ctx)
	if err != nil {
		return err
	}
	for _, key := range pending {
		if (key.Target == "cpr") == on {
			return errors.New("目标后端还有待同步的 Key，请先同步 Key 再切换")
		}
	}
	if on {
		accounts, err := k.Relay.Accounts(ctx)
		if err != nil {
			return err
		}
		ready := false
		for _, a := range accounts {
			if a.CanServe() {
				ready = true
				break
			}
		}
		if !ready {
			return errors.New("CPR 暂无可用的上游账号，请先在 CPR 添加并启用账号")
		}
		if err = k.checkRelayKeys(ctx, false, true); err != nil {
			return err
		}
	} else if k.CPAMP == nil {
		return errors.New("未配置 CPA / CPAMP，未切换")
	} else {
		if _, err := k.CPAMP.ListAPIKeys(ctx); err != nil {
			return errors.New("CPA / CPAMP 暂时无法读取 Key，未切换")
		}
	}
	if err := k.Store.SaveRelay(ctx, on); err != nil {
		return errors.New("无法保存路由选择")
	}
	k.Relay.Publish(on)
	k.InvalidateUpstreamReadCache()
	return nil
}

type relayKeyDrift struct{ missing, disabled, extra int }

func (d *relayKeyDrift) Error() string {
	return fmt.Sprintf("CPR 缺少 %d 把，已停用 %d 把，额外启用 %d 把", d.missing, d.disabled, d.extra)
}
func (k *Keys) checkRelayKeys(ctx context.Context, create, probe bool) error {
	b, err := k.keyBackends(ctx)
	if err != nil {
		return err
	}
	if !b.cpr || create && !b.cpa {
		return errors.New("无法读取同步需要的上游 Key")
	}
	return k.verifyRelayInventory(ctx, b, create, probe)
}

func (k *Keys) verifyRelayInventory(ctx context.Context, b keyBackends, create, probe bool) error {
	active, err := k.Store.ActiveKeys(ctx)
	if err != nil {
		return errors.New("读取门户 Key 失败")
	}
	rows, byHash := b.rows, b.raw
	var example string
	drift := &relayKeyDrift{}
	matched := map[string]bool{}
	for _, key := range active {
		value := byHash[key.Hash]
		var row relay.Entry
		if value == "" {
			target, e := k.Store.PendingKeyTarget(ctx, key.Hash)
			if e != nil {
				return e
			}
			if b.cpa && target != "cpa" {
				return errors.New("门户与 CPA 的 Key 不一致，请先检查对账状态")
			}
			row, err = k.boundRelayEntry(ctx, rows, key.Hash)
		} else {
			row, err = k.Relay.Match(ctx, rows, value)
		}
		if err != nil {
			return err
		}
		if row.ID == "" {
			if !create && !probe {
				target, e := k.Store.PendingKeyTarget(ctx, key.Hash)
				if e != nil {
					return e
				}
				if target == "cpr" {
					// Already shown as a pending change, not an unexpected loss.
					continue
				}
			}
			if !create || value == "" {
				drift.missing++
				continue
			}
			if row.ID, err = k.Relay.Register(ctx, value, key.Alias); err != nil {
				return fmt.Errorf("同步中止，已创建的 Key 会保留，可重新同步。%w", err)
			}
			row.Enabled = true
		}
		matched[row.ID] = true
		if err = k.Store.BindRelayKey(ctx, row.ID, key.Hash); err != nil {
			return err
		}
		if !row.Enabled {
			drift.disabled++
			continue
		}
		if value != "" {
			example = value
		} else if probe && example == "" {
			example, err = k.Relay.BoundKey(ctx, row.ID, key.Hash)
			if err != nil {
				return err
			}
		}
	}
	for _, row := range rows {
		if row.Enabled && !matched[row.ID] {
			// Only a previously bound portal key, now absent from CPA, can
			// be disabled automatically. Unrelated CPR keys are report-only.
			if !probe && !create && b.cpa {
				disabled, err := k.disableRevokedRelayKey(ctx, row, byHash)
				if err != nil {
					return err
				}
				if disabled {
					continue
				}
			}
			drift.extra++
		}
	}
	// Additional external keys must be reported but never removed, adopted or
	// silently enabled as a side effect of a backend switch.
	if drift.missing+drift.disabled > 0 || (!probe && drift.extra > 0) {
		return drift
	}
	if probe {
		if example == "" {
			return errors.New("尚无可验证的门户 Key")
		}
		if _, err := k.Relay.Models(ctx, example); err != nil {
			return fmt.Errorf("CPR 模型检查未通过。%w", err)
		}
	}
	return nil
}
func (k *Keys) disableRevokedRelayKey(ctx context.Context, row relay.Entry, inventory map[string]string) (bool, error) {
	hash, err := k.Store.RelayKeyHash(ctx, row.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if inventory[hash] != "" {
		return false, nil
	}
	key, err := k.Store.KeyByHash(ctx, hash)
	if store.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if key.Status != "external_revoked" && key.Status != "revoked" {
		return false, nil
	}
	digest, err := k.Relay.EntryDigest(ctx, row)
	if err != nil || digest != hash {
		return false, err
	}
	if err = k.Relay.DisableKey(ctx, row.ID); err != nil {
		return false, err
	}
	return true, nil
}

func (k *Keys) relayExampleKey(ctx context.Context) (string, error) {
	if k.CPAMP != nil {
		read, cancel := context.WithTimeout(ctx, 3*time.Second)
		keys, err := k.CPAMP.ListAPIKeys(read)
		cancel()
		if err == nil {
			for _, key := range keys {
				if owner, err := k.Store.KeyByHash(ctx, cpamp.HashAPIKey(key)); err == nil && owner.Status == "active" {
					if target, err := k.Store.PendingKeyTarget(ctx, owner.Hash); err == nil && target != "cpr" {
						return key, nil
					}
				}
			}
		}
	}
	rows, err := k.Relay.Entries(ctx)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if !row.Enabled {
			continue
		}
		hash, err := k.Store.RelayKeyHash(ctx, row.ID)
		if err != nil {
			continue
		}
		if key, err := k.Store.KeyByHash(ctx, hash); err == nil && key.Status == "active" {
			return k.Relay.BoundKey(ctx, row.ID, hash)
		}
	}
	return "", errors.New("暂无有效门户 Key")
}

func (k *Keys) relayDefinitions(ctx context.Context) (relayModelSource, error) {
	raw, e := k.relayExampleKey(ctx)
	if e != nil {
		return relayModelSource{}, e
	}
	src := relayModelSource{levels: map[string][]string{}, defaults: map[string]string{}}
	list, e := k.Relay.Models(ctx, raw)
	if e != nil {
		return relayModelSource{}, e
	}
	for _, v := range list.Data {
		src.levels[v.ID] = nil
	}
	rich, e := k.Relay.Catalog(ctx, raw)
	if e != nil {
		return relayModelSource{}, e
	}
	for _, m := range rich {
		src.levels[m.Slug] = nil
		for _, level := range domain.ClientReasoningLevels() {
			if containsFold(m.Levels, level) {
				src.levels[m.Slug] = append(src.levels[m.Slug], level)
			}
			if strings.EqualFold(m.Default, level) && (len(m.Levels) == 0 || containsFold(m.Levels, level)) {
				src.defaults[m.Slug] = level
			}
		}
	}
	return src, nil
}

type relayModelSource struct {
	levels   map[string][]string
	defaults map[string]string
	mapping  map[string]string
}

// Share only model metadata between the preset editor and the client picker.
// Do not retain the management settings payload or any key used to read it.
func (k *Keys) relaySource(ctx context.Context) (relayModelSource, error) {
	return upstreamView(ctx, k, "cpr:definitions", func(ctx context.Context) (relayModelSource, error) {
		src, err := k.relayDefinitions(ctx)
		if err != nil {
			return relayModelSource{}, err
		}
		cfg, err := k.Relay.Settings(ctx)
		src.mapping = cfg.Mapping
		return src, err
	}, func(src relayModelSource) relayModelSource {
		src.mapping = maps.Clone(src.mapping)
		src.defaults = maps.Clone(src.defaults)
		src.levels = maps.Clone(src.levels)
		for name, levels := range src.levels {
			src.levels[name] = slices.Clone(levels)
		}
		return src
	})
}

func (k *Keys) relayCatalog(ctx context.Context) ([]ClientCatalogModel, error) {
	src, e := k.relaySource(ctx)
	if e != nil {
		return nil, e
	}
	declared := src.levels
	for alias, target := range src.mapping {
		if levels, ok := declared[target]; ok && len(levels) > 0 {
			declared[alias] = levels
			src.defaults[alias] = src.defaults[target]
		}
	}
	policy, e := k.Store.RelayPolicy(ctx)
	if e != nil {
		return nil, e
	}
	for id := range declared {
		cap, blocked := policy.Resolve(id)
		if blocked {
			delete(declared, id)
			continue
		}
		declared[id] = cappedReasoningLevels(declared[id], cap)
	}
	agy, e := k.agyCatalog(ctx)
	if e != nil {
		return nil, e
	}
	for _, m := range agy {
		declared[m.ID] = m.SupportedReasoningLevels
		delete(src.defaults, m.ID)
	}
	out := []ClientCatalogModel{}
	for id, levels := range declared {
		if domain.ValidClientModelID(id) {
			out = append(out, ClientCatalogModel{ID: id, SupportedReasoningLevels: levels, NativeDefaultReasoning: src.defaults[id]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return ModelIDLess(out[i].ID, out[j].ID) })
	return out, nil
}

const relayAccountsView = "cpr:accounts"

// RelayAccounts shares the read-only panel and overview snapshot. Health
// checks, switching and refreshes still read directly from the remote.
func (k *Keys) RelayAccounts(ctx context.Context) ([]relay.Account, error) {
	return upstreamView(ctx, k, relayAccountsView, k.Relay.Accounts, func(accounts []relay.Account) []relay.Account {
		out := slices.Clone(accounts)
		for i := range out {
			windows := slices.Clone(out[i].Quota.Windows)
			for j := range windows {
				if p := windows[j].UsedPercent; p != nil {
					v := *p
					windows[j].UsedPercent = &v
				}
				if p := windows[j].AccountWide; p != nil {
					v := *p
					windows[j].AccountWide = &v
				}
			}
			out[i].Quota.Windows = windows
		}
		return out
	})
}

func (k *Keys) relayQuota(ctx context.Context) (UpstreamQuotaPool, error) {
	accounts, e := k.RelayAccounts(ctx)
	if e != nil {
		return UpstreamQuotaPool{Provider: "CPR"}, e
	}
	return relayQuotaPool(accounts, k.Now()), nil
}

func relayQuotaPool(accounts []relay.Account, now time.Time) UpstreamQuotaPool {
	seen := make(map[string]struct{})
	var items []directQuotaItem
	for _, a := range accounts {
		if !a.Enabled {
			continue
		}
		if _, ok := seen[a.ID]; ok {
			continue
		}
		seen[a.ID] = struct{}{}
		item := directQuotaItem{RowKey: a.ID, Unavailable: !a.Available() || a.Quota.LimitReached}
		at, _ := time.Parse(time.RFC3339, a.Quota.RefreshedAt)
		plan := a.PlanTypeDisplay
		if strings.EqualFold(plan, "ProLite") {
			plan = "Pro Lite"
		}
		for _, q := range a.Quota.Windows {
			if q.AccountWide != nil && !*q.AccountWide {
				continue
			}
			period := relayQuotaPeriod(q.WindowSeconds, q.WindowLabelDisplay+" "+q.LabelDisplay)
			if period == "" {
				continue
			}
			if q.Stale || q.UsedPercent == nil {
				item.Unavailable = true
				continue
			}
			w := cpamp.CodexQuotaWindow{WindowKind: period, PlanType: plan, UsedPercent: q.UsedPercent}
			if q.LimitReached {
				used := 100.0
				w.UsedPercent = &used
			}
			if !at.IsZero() {
				w.ObservedAtMS = at.UnixMilli()
			}
			if reset, err := time.Parse(time.RFC3339, q.ResetAt); err == nil {
				ms := reset.UnixMilli()
				w.CycleEndMS = &ms
			}
			item.Windows = append(item.Windows, w)
		}
		items = append(items, item)
	}
	return summarizeQuota(UpstreamQuotaPool{Provider: "CPR", TotalAccounts: len(seen)}, items, seen, now)
}

func relayQuotaPeriod(seconds int64, label string) string {
	switch {
	case seconds == 18000:
		return "five_hour"
	case seconds == 604800:
		return "weekly"
	case seconds >= 28*86400 && seconds <= 31*86400:
		return "monthly"
	case strings.Contains(label, "5小时") || strings.Contains(label, "5 小时"):
		return "five_hour"
	case strings.Contains(label, "周") || strings.Contains(strings.ToLower(label), "7d"):
		return "weekly"
	case strings.Contains(label, "月"):
		return "monthly"
	default:
		return quotaWindowPeriod(cpamp.CodexQuotaWindow{WindowKind: label})
	}
}
