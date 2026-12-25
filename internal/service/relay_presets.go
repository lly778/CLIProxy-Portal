package service

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/store"
)

func WithinReasoningCap(effort, cap string) bool {
	rank := reasoningEffortIndex(strings.ToLower(effort))
	return rank >= 0 && rank <= reasoningEffortIndex(cap)
}

func (k *Keys) relayChannels(ctx context.Context) ([]string, error) {
	out := []string{"cpr"}
	if k.AGY != nil {
		cfg, e := k.Store.AGYSettings(ctx)
		if e != nil {
			return nil, e
		}
		if len(cfg.Models) > 0 {
			out = append(out, "agy")
		}
	}
	return out, nil
}
func (k *Keys) PresetForBackend(s OAuthPresetSnapshot) bool {
	for _, v := range s.Channels {
		if v.Channel == "cpr" {
			return k.Relay.Active()
		}
	}
	return !k.Relay.Active()
}

// Compare the native mappings with the portal's saved visibility and cap
// rules after a restore or an out-of-band update. Never overwrite either side.
func (k *Keys) RelayMappingsMatch(ctx context.Context) (bool, error) {
	if k.Relay == nil {
		return true, nil
	}
	policy, err := k.Store.RelayPolicy(ctx)
	if err != nil {
		return false, err
	}
	settings, err := k.Relay.Settings(ctx)
	if err != nil {
		return false, err
	}
	expected := map[string]string{}
	for id, rule := range policy {
		for _, alias := range rule.Aliases {
			if !strings.EqualFold(alias, id) {
				expected[alias] = id
			}
		}
	}
	for alias, id := range settings.Mapping {
		if strings.EqualFold(alias, id) {
			continue
		}
		if !strings.EqualFold(expected[alias], id) {
			return false, nil
		}
		delete(expected, alias)
	}
	return len(expected) == 0, nil
}

type relayModelView struct {
	models  []OAuthModelSetting
	aliases []cpamp.OAuthModelAlias
	caps    map[string]string
}

func (k *Keys) relayView(ctx context.Context) (relayModelView, error) {
	if !k.Relay.Active() {
		return relayModelView{}, errors.New("请先切换至 CPR")
	}
	return upstreamView(ctx, k, "cpr:catalog", func(ctx context.Context) (relayModelView, error) {
		v := relayModelView{caps: map[string]string{}}
		ids, e := k.relayDefinitions(ctx)
		if e != nil {
			return v, e
		}
		cfg, e := k.Relay.Settings(ctx)
		if e != nil {
			return v, e
		}
		p, e := k.Store.RelayPolicy(ctx)
		if e != nil {
			return v, e
		}
		for alias, target := range cfg.Mapping {
			if alias == target {
				continue
			}
			if _, ok := ids[target]; !ok {
				ids[target] = ids[alias]
			}
			rule := p[strings.ToLower(target)]
			v.aliases = append(v.aliases, cpamp.OAuthModelAlias{Name: target, Alias: alias, Fork: !rule.Hide})
		}
		for id, levels := range ids {
			if _, alias := cfg.Mapping[id]; alias && cfg.Mapping[id] != id {
				continue
			}
			key := strings.ToLower(id)
			rule := p[key]
			v.models = append(v.models, OAuthModelSetting{ID: id, Enabled: !rule.Disabled, ThinkingLevels: levels})
			if rule.Cap != "" {
				v.caps[key] = rule.Cap
			}
		}
		sort.Slice(v.models, func(i, j int) bool { return ModelIDLess(v.models[i].ID, v.models[j].ID) })
		return v, nil
	}, func(v relayModelView) relayModelView { return v })
}

func (k *Keys) applyRelayChannel(ctx context.Context, s OAuthChannelPreset) error {
	if !k.Relay.Active() {
		return ErrOAuthConfigurationChanged
	}
	cfg, e := k.Relay.Settings(ctx)
	if e != nil {
		return e
	}
	p, e := k.Store.RelayPolicy(ctx)
	if e != nil {
		return e
	}
	mapping := map[string]string{}
	for _, model := range s.Models {
		key := strings.ToLower(model.ID)
		p[key] = store.RelayRule{Disabled: !model.Enabled, Cap: s.ReasoningCaps[key]}
	}
	for _, a := range s.Aliases {
		if strings.EqualFold(a.Name, a.Alias) {
			continue
		}
		key := strings.ToLower(a.Name)
		rule := p[key]
		rule.Aliases = append(rule.Aliases, a.Alias)
		rule.Hide = !a.Fork
		p[key] = rule
		mapping[a.Alias] = a.Name
	}
	b, e := json.Marshal(mapping)
	if e != nil {
		return e
	}
	if e = k.Relay.Edit(ctx, cfg.Revision, "", string(b)); e != nil {
		return e
	}
	return k.Store.SaveRelayPolicy(ctx, p)
}
