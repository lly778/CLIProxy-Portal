package service

import (
	"context"
	"errors"
	"strings"

	"cliproxy-portal/internal/domain"
	"cliproxy-portal/internal/store"
)

var ErrClientModelsUnavailable = errors.New("管理员尚未设置客户端模型配置")

// PublishedClientModels contains only the administrator's public client defaults.
// Actual API requests still require their own API key and upstream permissions.
func (k *Keys) PublishedClientModels(ctx context.Context) (domain.ClientModels, error) {
	config, err := k.Store.ClientModels(ctx)
	if err != nil {
		return domain.ClientModels{}, err
	}
	if len(config.Models) == 0 {
		return domain.ClientModels{}, ErrClientModelsUnavailable
	}
	config.Enabled = true
	config.Version = domain.ClientModelsVersion
	// Reuse the bounded, coalesced static catalog. A temporary management failure
	// must not prevent fetching saved defaults or preserving native client data.
	declared := map[string]ClientCatalogModel{}
	if catalog, catalogErr := k.ClientModelCatalog(ctx); catalogErr == nil {
		for _, model := range catalog {
			declared[strings.ToLower(model.ID)] = model
		}
	}
	var policy store.RelayPolicy
	if k.Relay.Active() {
		policy, err = k.Store.RelayPolicy(ctx)
		if err != nil {
			return domain.ClientModels{}, err
		}
	}
	return publishedModels(config, declared, policy)
}

// Apply the selected backend's visibility and caps on a copy. A switch back to
// CPA must preserve the administrator's stored defaults and all AGY models.
func publishedModels(config domain.ClientModels, declared map[string]ClientCatalogModel, policy store.RelayPolicy) (domain.ClientModels, error) {
	models := make([]domain.ClientModel, 0, len(config.Models))
	defaultVisible := false
	for _, m := range config.Models {
		cap, blocked := policy.Resolve(m.ID)
		if blocked {
			continue
		}
		m.ReasoningLevels = nil
		meta := declared[strings.ToLower(m.ID)]
		m.SupportedReasoningLevels = cappedReasoningLevels(meta.SupportedReasoningLevels, cap)
		m.NativeDefaultReasoning = ""
		if m.DefaultReasoning == "" {
			m.NativeDefaultReasoning = meta.NativeDefaultReasoning
		}
		if cap != "" && m.DefaultReasoning != "" && !WithinReasoningCap(m.DefaultReasoning, cap) {
			m.DefaultReasoning = cap
			if levels := m.SupportedReasoningLevels; len(levels) > 0 && !containsFold(levels, cap) {
				m.DefaultReasoning = levels[len(levels)-1]
			}
		}
		models = append(models, m)
		defaultVisible = defaultVisible || m.ID == config.DefaultModel
	}
	if len(models) == 0 {
		return domain.ClientModels{}, ErrClientModelsUnavailable
	}
	if !defaultVisible {
		config.DefaultModel = models[0].ID
	}
	config.Models = models
	return config, config.Validate()
}
func cappedReasoningLevels(levels []string, cap string) []string {
	var out []string
	for _, level := range levels {
		if cap == "" || WithinReasoningCap(level, cap) {
			out = append(out, level)
		}
	}
	return out
}
