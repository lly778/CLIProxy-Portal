package relay

import (
	"cliproxy-portal/internal/domain"
	"context"
	"encoding/json"
	"errors"
	"strings"
)

type Settings struct {
	Revision int64                      `json:"configRevision"`
	Mapping  map[string]string          `json:"modelMappings"`
	Profiles map[string]json.RawMessage `json:"providerRequestProfiles"`
	fields   map[string]json.RawMessage
}

func (r *Remote) Settings(ctx context.Context) (Settings, error) {
	var s Settings
	var data json.RawMessage
	if e := r.call(ctx, "/api/admin/settings", nil, &data, ""); e != nil {
		return s, e
	}
	if json.Unmarshal(data, &s) != nil || s.Mapping == nil || json.Unmarshal(data, &s.fields) != nil || s.fields["configRevision"] == nil {
		return s, errors.New("CPR 设置版本不兼容")
	}
	return s, nil
}

// CPR uses full replacement for settings but patch semantics for profiles.
// Remove display-only fields and send only the requested profile change.
func (r *Remote) Edit(ctx context.Context, revision int64, provider, content string) error {
	s, e := r.Settings(ctx)
	if e != nil {
		return e
	}
	if s.Revision != revision {
		return errors.New("配置已更新，请刷新后重新编辑")
	}
	for _, k := range []string{"updatedAt", "updatedAtDisplay", "smartSchedulingDefaults", "quotaResetWindowWeightsDefaults", "providerRequestProfiles"} {
		delete(s.fields, k)
	}
	if provider == "" {
		var mapping map[string]string
		if json.Unmarshal([]byte(content), &mapping) != nil || mapping == nil {
			return errors.New("请填写模型映射 JSON 对象")
		}
		seen := map[string]bool{}
		for name, target := range mapping {
			id := strings.ToLower(name)
			if !domain.ValidClientModelID(name) || !domain.ValidClientModelID(target) || seen[id] || strings.HasPrefix(id, "agy/") {
				return errors.New("模型名无效、重复或占用了 AGY 前缀")
			}
			seen[id] = true
		}
		s.fields["modelMappings"], _ = json.Marshal(mapping)
	} else {
		if _, ok := s.Profiles[provider]; !ok {
			return errors.New("未知的提供商")
		}
		var profile map[string]json.RawMessage
		if json.Unmarshal([]byte(content), &profile) != nil || profile == nil {
			return errors.New("请填写提供商请求配置 JSON 对象")
		}
		s.fields["providerRequestProfiles"], _ = json.Marshal(map[string]any{provider: profile})
	}
	return r.call(ctx, "/api/admin/settings/update", s.fields, nil, "")
}
