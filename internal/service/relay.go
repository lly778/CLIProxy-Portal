package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/domain"
)

// Both backends share portal-issued keys. CPA remains the reconciliation source.
// A missing CPR account or partial inventory must never revoke a portal key.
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
	if on {
		accounts, err := k.Relay.Accounts(ctx)
		if err != nil {
			return err
		}
		ready := false
		for _, a := range accounts {
			if a.Available() {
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

func (k *Keys) SyncRelay(ctx context.Context) error {
	k.routeMu.Lock()
	defer k.routeMu.Unlock()
	return k.checkRelayKeys(ctx, true, false)
}
func (k *Keys) checkRelayKeys(ctx context.Context, create, probe bool) error {
	rows, err := k.Relay.Entries(ctx)
	if err != nil {
		return err
	}
	active, err := k.Store.ActiveKeys(ctx)
	if err != nil {
		return errors.New("读取门户 Key 失败")
	}
	raw, err := k.CPAMP.ListAPIKeys(ctx)
	if err != nil {
		return errors.New("读取 CPA Key 失败")
	}
	byHash := map[string]string{}
	for _, value := range raw {
		byHash[cpamp.HashAPIKey(value)] = value
	}
	var example string
	missing, disabled := 0, 0
	for _, key := range active {
		value := byHash[key.Hash]
		if value == "" {
			return errors.New("门户与 CPA 的 Key 不一致，请先检查对账状态")
		}
		row, err := k.Relay.Match(ctx, rows, value)
		if err != nil {
			return err
		}
		if row.ID == "" {
			if !create {
				missing++
				continue
			}
			if _, err = k.Relay.Register(ctx, value, key.Alias); err != nil {
				return fmt.Errorf("同步中止，已创建的 Key 会保留，可重新同步。%w", err)
			}
		} else if !row.Enabled {
			disabled++
			continue
		}
		example = value
	}
	if missing+disabled > 0 {
		return fmt.Errorf("CPR 缺少 %d 个 Key，停用 %d 个。请同步缺失的 Key 或检查停用状态", missing, disabled)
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
func (k *Keys) removeRelayKey(ctx context.Context, raw string) error {
	rows, e := k.Relay.Entries(ctx)
	if e != nil {
		return e
	}
	row, e := k.Relay.Match(ctx, rows, raw)
	if e != nil || row.ID == "" {
		return e
	}
	return k.Relay.Delete(ctx, row.ID)
}
func (k *Keys) relayDefinitions(ctx context.Context) (map[string][]string, error) {
	keys, e := k.CPAMP.ListAPIKeys(ctx)
	if e != nil {
		return nil, e
	}
	declared := map[string][]string{}
	var raw string
	for _, key := range keys {
		if owner, err := k.Store.KeyByHash(ctx, cpamp.HashAPIKey(key)); err == nil && owner.Status == "active" {
			raw = key
			break
		}
	}
	if raw == "" {
		return nil, errors.New("暂无有效门户 Key")
	}
	list, e := k.Relay.Models(ctx, raw)
	if e != nil {
		return nil, e
	}
	for _, v := range list.Data {
		declared[v.ID] = nil
	}
	rich, e := k.Relay.Catalog(ctx, raw)
	if e != nil {
		return nil, e
	}
	for _, m := range rich {
		declared[m.Slug] = nil
		for _, level := range domain.ClientReasoningLevels() {
			if containsFold(m.Levels, level) {
				declared[m.Slug] = append(declared[m.Slug], level)
			}
		}
	}
	return declared, nil
}
func (k *Keys) relayCatalog(ctx context.Context) ([]ClientCatalogModel, error) {
	declared, e := k.relayDefinitions(ctx)
	if e != nil {
		return nil, e
	}
	cfg, e := k.Relay.Settings(ctx)
	if e != nil {
		return nil, e
	}
	for alias, target := range cfg.Mapping {
		if levels, ok := declared[target]; ok && len(levels) > 0 {
			declared[alias] = levels
		}
	}
	policy, e := k.Store.RelayPolicy(ctx)
	if e != nil {
		return nil, e
	}
	for id := range declared {
		if _, blocked := policy.Resolve(id); blocked {
			delete(declared, id)
		}
	}
	agy, e := k.agyCatalog(ctx)
	if e != nil {
		return nil, e
	}
	for _, m := range agy {
		declared[m.ID] = m.SupportedReasoningLevels
	}
	out := []ClientCatalogModel{}
	for id, levels := range declared {
		if domain.ValidClientModelID(id) {
			out = append(out, ClientCatalogModel{ID: id, SupportedReasoningLevels: levels})
		}
	}
	sort.Slice(out, func(i, j int) bool { return ModelIDLess(out[i].ID, out[j].ID) })
	return out, nil
}

func (k *Keys) relayQuota(ctx context.Context) (UpstreamQuotaPool, error) {
	pool := UpstreamQuotaPool{Provider: "CPR"}
	accounts, e := k.Relay.Accounts(ctx)
	if e != nil {
		return pool, e
	}
	groups := map[string]*UpstreamQuotaGroup{}
	for _, a := range accounts {
		if !a.Enabled {
			continue
		}
		pool.TotalAccounts++
		known, usable := false, false
		for _, q := range a.Quota.Windows {
			if q.UsedPercent == nil || q.Stale {
				continue
			}
			label := q.WindowLabelDisplay
			if label == "" {
				label = q.LabelDisplay
			}
			id := a.Provider + " " + label
			g := groups[id]
			if g == nil {
				g = &UpstreamQuotaGroup{Label: strings.TrimSpace(id), Estimated: true}
				groups[id] = g
			}
			pct := max(0, min(100, int(100-*q.UsedPercent+0.5)))
			known = true
			g.KnownAccounts++
			g.RemainingPercent += pct
			if pct > 0 && a.Available() {
				usable = true
				g.AvailableAccounts++
			}
			if reset, err := time.Parse(time.RFC3339, q.ResetAt); err == nil && (g.NextResetAt.IsZero() || reset.Before(g.NextResetAt)) {
				g.NextResetAt = reset
			}
		}
		if !known {
			pool.UnknownCount++
		}
		if usable {
			pool.UsableAccounts++
		}
	}
	for _, g := range groups {
		g.RemainingPercent /= g.KnownAccounts
		pool.Groups = append(pool.Groups, *g)
	}
	sort.Slice(pool.Groups, func(i, j int) bool { return pool.Groups[i].Label < pool.Groups[j].Label })
	return pool, nil
}
