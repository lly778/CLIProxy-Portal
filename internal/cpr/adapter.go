package cpr

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/domain"
)

// Adapter exposes the common CPAMP surface backed by codex-proxy-rs. It lets
// existing portal pages continue to use their existing service layer when the
// selected backend is CPR.
type Adapter struct {
	Client     *Client
	generation atomic.Uint64
}

func NewAdapter(client *Client) *Adapter { return &Adapter{Client: client} }

func (*Adapter) UsesCPR() bool { return true }

func (a *Adapter) Health(context.Context) (cpamp.HealthResponse, error) {
	if a == nil || a.Client == nil {
		return cpamp.HealthResponse{}, errors.New("cpr adapter is not configured")
	}
	return cpamp.HealthResponse{OK: true, Service: "codex-proxy-rs"}, nil
}
func (a *Adapter) Status(ctx context.Context) (cpamp.StatusResponse, error) {
	if _, err := a.Client.ListAccounts(ctx); err != nil {
		return cpamp.StatusResponse{}, err
	}
	return cpamp.StatusResponse{Service: "codex-proxy-rs"}, nil
}

func (a *Adapter) plaintextKeys(ctx context.Context) ([]string, map[string]ClientKey, error) {
	page, err := a.Client.ListClientKeys(ctx)
	if err != nil {
		return nil, nil, err
	}
	keys := make([]string, 0, len(page.Items))
	byHash := make(map[string]ClientKey, len(page.Items))
	for _, item := range page.Items {
		if !item.Enabled {
			continue
		}
		secret, revealErr := a.Client.RevealClientKey(ctx, item.ID)
		if revealErr != nil || strings.TrimSpace(secret) == "" {
			continue
		}
		keys = append(keys, secret)
		byHash[hashKey(secret)] = item
	}
	return keys, byHash, nil
}
func (a *Adapter) ListAPIKeys(ctx context.Context) ([]string, error) {
	keys, _, err := a.plaintextKeys(ctx)
	return keys, err
}
func (a *Adapter) ReplaceAPIKeys(ctx context.Context, keys []string) error {
	current, err := a.Client.ListClientKeys(ctx)
	if err != nil {
		return err
	}
	want := make(map[string]bool, len(keys))
	for _, key := range keys {
		want[hashKey(key)] = true
	}
	for _, item := range current.Items {
		secret, revealErr := a.Client.RevealClientKey(ctx, item.ID)
		if revealErr != nil {
			continue
		}
		if err := a.Client.SetClientKeyEnabled(ctx, item.ID, want[hashKey(secret)]); err != nil {
			return err
		}
	}
	return nil
}
func (a *Adapter) AddAPIKey(ctx context.Context, key string) error {
	return a.Client.CreateClientKey(ctx, key, "CPA 门户")
}
func (a *Adapter) RemoveAPIKey(ctx context.Context, key string) error {
	return a.Client.RemoveClientKeyBySecret(ctx, key)
}

func (a *Adapter) ListAliases(ctx context.Context) ([]cpamp.APIKeyAlias, error) {
	keys, byHash, err := a.plaintextKeys(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]cpamp.APIKeyAlias, 0, len(keys))
	for _, key := range keys {
		item := byHash[hashKey(key)]
		alias := item.Name
		if alias == "" {
			alias = item.Label
		}
		out = append(out, cpamp.APIKeyAlias{APIKeyHash: hashKey(key), Alias: alias})
	}
	return out, nil
}
func (a *Adapter) ReplaceAliases(ctx context.Context, aliases []cpamp.APIKeyAlias, _ []string, _ bool) ([]cpamp.APIKeyAlias, error) {
	page, err := a.Client.ListClientKeys(ctx)
	if err != nil {
		return nil, err
	}
	byHash := make(map[string]cpamp.APIKeyAlias, len(aliases))
	for _, item := range aliases {
		byHash[strings.ToLower(item.APIKeyHash)] = item
	}
	for _, item := range page.Items {
		secret, revealErr := a.Client.RevealClientKey(ctx, item.ID)
		if revealErr != nil {
			continue
		}
		alias, ok := byHash[hashKey(secret)]
		if !ok {
			continue
		}
		if strings.TrimSpace(alias.Alias) == "" {
			continue
		}
		if err := a.Client.UpdateClientKey(ctx, ClientKeyWrite{ID: item.ID, Name: alias.Alias, Label: item.Label, GroupIDs: []string{}, MaxConcurrency: item.MaxConcurrency, RequestsPerMinute: item.RequestsPerMinute, DailyLimitUSD: item.DailyLimitUSD, WeeklyLimitUSD: item.WeeklyLimitUSD, PeerSharing: map[string]any{"enabled": false, "sharePool": false, "shareQuota": false, "sharePlans": false}, ProviderRequestProfileOverrides: map[string]any{}}); err != nil {
			return nil, err
		}
	}
	return aliases, nil
}
func (a *Adapter) DeleteAlias(context.Context, string) error { return nil }

func (a *Adapter) ListModels(ctx context.Context) (cpamp.ModelListResponse, error) {
	keys, err := a.ListAPIKeys(ctx)
	if err != nil {
		return cpamp.ModelListResponse{}, err
	}
	if len(keys) == 0 {
		return cpamp.ModelListResponse{Object: "list", Data: []cpamp.Model{}}, nil
	}
	return a.Client.ListModels(ctx, keys[0])
}
func (a *Adapter) ListModelsWithAPIKey(ctx context.Context, key string) (cpamp.ModelListResponse, error) {
	return a.Client.ListModels(ctx, key)
}

func (a *Adapter) Analytics(ctx context.Context, req cpamp.AnalyticsRequest) (cpamp.AnalyticsResponse, error) {
	from, to := time.UnixMilli(req.FromMS), time.UnixMilli(req.ToMS)
	if req.FromMS <= 0 || req.ToMS <= req.FromMS {
		to = time.Now().UTC()
		from = to.Add(-24 * time.Hour)
	}
	events, err := a.Client.UsageEvents(ctx, from, to, eventLimit(req.Include.EventsPage))
	if err != nil {
		return cpamp.AnalyticsResponse{}, err
	}
	result := cpamp.AnalyticsResponse{GeneratedAtMS: time.Now().UnixMilli(), Granularity: req.Include.Granularity, Events: &events}
	summary := &cpamp.UsageSummary{}
	models := map[string]*cpamp.ModelUsageStat{}
	for _, event := range events.Items {
		summary.TotalCalls++
		summary.InputTokens += event.InputTokens
		summary.OutputTokens += event.OutputTokens
		summary.TotalTokens += event.TotalTokens
		if event.Failed {
			summary.FailureCalls++
		} else {
			summary.SuccessCalls++
		}
		model := event.Model
		row := models[model]
		if row == nil {
			row = &cpamp.ModelUsageStat{Model: model}
			models[model] = row
		}
		row.Calls++
		row.InputTokens += event.InputTokens
		row.OutputTokens += event.OutputTokens
		row.TotalTokens += event.TotalTokens
		if event.Failed {
			row.FailureCalls++
		} else {
			row.SuccessCalls++
		}
	}
	if summary.TotalCalls > 0 {
		summary.SuccessRate = float64(summary.SuccessCalls) / float64(summary.TotalCalls)
	}
	result.Summary = summary
	for _, row := range models {
		if row.Calls > 0 {
			row.SuccessRate = float64(row.SuccessCalls) / float64(row.Calls)
		}
		result.ModelStats = append(result.ModelStats, *row)
	}
	sort.Slice(result.ModelStats, func(i, j int) bool { return result.ModelStats[i].Calls > result.ModelStats[j].Calls })
	return result, nil
}
func eventLimit(page *cpamp.EventsPage) int {
	if page == nil || page.Limit <= 0 {
		return 100
	}
	if page.Limit > 1000 {
		return 1000
	}
	return page.Limit
}

func (a *Adapter) accounts(ctx context.Context) ([]Account, error) {
	page, err := a.Client.ListAccounts(ctx)
	return page.Items, err
}
func (a *Adapter) ListAuthFiles(ctx context.Context) ([]cpamp.AuthFile, error) {
	accounts, err := a.accounts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]cpamp.AuthFile, 0, len(accounts))
	for _, item := range accounts {
		out = append(out, cpamp.AuthFile{Name: item.ID, RuntimeID: item.ID, Provider: item.Provider, AuthIndex: item.ID, AccountSnapshot: firstString(item.Email, item.Name), AccountID: item.AccountID, Disabled: !item.Enabled, Status: item.Status, AvailabilityKnown: true})
	}
	return out, nil
}
func (a *Adapter) findAccount(ctx context.Context, id string) (Account, error) {
	accounts, err := a.accounts(ctx)
	if err != nil {
		return Account{}, err
	}
	for _, item := range accounts {
		if item.ID == id || item.AccountID == id {
			return item, nil
		}
	}
	return Account{}, fmt.Errorf("CPR 账号不存在")
}
func (a *Adapter) SetAuthFileDisabled(ctx context.Context, file cpamp.AuthFile, disabled bool) error {
	return a.Client.SetAccountEnabled(ctx, file.Name, !disabled)
}
func (a *Adapter) FetchCodexQuota(ctx context.Context, file cpamp.AuthFile, observedAt time.Time) ([]cpamp.CodexQuotaWindow, error) {
	item, err := a.findAccount(ctx, file.Name)
	if err != nil {
		return nil, err
	}
	return codexQuota(item, observedAt), nil
}
func (a *Adapter) FetchAntigravityQuota(ctx context.Context, file cpamp.AuthFile, observedAt time.Time) ([]cpamp.AntigravityQuotaWindow, error) {
	item, err := a.findAccount(ctx, file.Name)
	if err != nil {
		return nil, err
	}
	windows := codexQuota(item, observedAt)
	out := make([]cpamp.AntigravityQuotaWindow, 0, len(windows))
	for _, w := range windows {
		out = append(out, cpamp.AntigravityQuotaWindow{ID: w.ProviderWindowID, Label: w.WindowKind, GroupID: w.ModelScopeKind, RemainingPercent: remaining(w), ResetAt: time.UnixMilli(valueInt64(w.CycleEndMS)), ObservedAt: time.UnixMilli(w.ObservedAtMS)})
	}
	return out, nil
}
func (a *Adapter) ListAuthFileModels(ctx context.Context, _ cpamp.AuthFile) ([]cpamp.Model, error) {
	value, err := a.ListModels(ctx)
	return value.Data, err
}
func (a *Adapter) ListOAuthModelDefinitions(ctx context.Context, _ string) ([]cpamp.OAuthModelDefinition, error) {
	keys, err := a.ListAPIKeys(ctx)
	if err != nil {
		return nil, err
	}
	if len(keys) > 0 {
		catalog, catalogErr := a.Client.ListCodexModels(ctx, keys[0], "0.167.0")
		if catalogErr == nil && len(catalog.Models) > 0 {
			out := make([]cpamp.OAuthModelDefinition, 0, len(catalog.Models))
			for _, model := range catalog.Models {
				id := strings.TrimSpace(model.Slug)
				if !domain.ValidClientModelID(id) {
					continue
				}
				definition := cpamp.OAuthModelDefinition{ID: id, DisplayName: firstString(model.DisplayName, id)}
				for _, level := range model.SupportedReasoningLevels {
					effort := strings.ToLower(strings.TrimSpace(level.Effort))
					if effort != "" && !containsString(definition.ThinkingLevels, effort) {
						definition.ThinkingLevels = append(definition.ThinkingLevels, effort)
					}
				}
				out = append(out, definition)
			}
			if len(out) > 0 {
				return out, nil
			}
		}
	}
	value, err := a.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]cpamp.OAuthModelDefinition, 0, len(value.Data))
	for _, model := range value.Data {
		if domain.ValidClientModelID(model.ID) {
			out = append(out, cpamp.OAuthModelDefinition{ID: model.ID, DisplayName: model.ID})
		}
	}
	return out, nil
}
func (a *Adapter) ListOAuthModelAliases(ctx context.Context, _ string) ([]cpamp.OAuthModelAlias, error) {
	settings, err := a.Client.GetRuntimeSettings(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]cpamp.OAuthModelAlias, 0, len(settings.ModelMappings))
	for alias, model := range settings.ModelMappings {
		if !domain.ValidClientModelID(alias) || !domain.ValidClientModelID(model) {
			continue
		}
		out = append(out, cpamp.OAuthModelAlias{Name: model, Alias: alias, ForceMapping: true})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Alias < out[j].Alias })
	return out, nil
}
func (a *Adapter) ListOAuthExcludedModels(context.Context, string) ([]string, error) {
	return []string{}, nil
}
func (a *Adapter) SetOAuthExcludedModels(context.Context, string, []string) error { return nil }

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (a *Adapter) SetOAuthModelAliases(ctx context.Context, _ string, aliases []cpamp.OAuthModelAlias) error {
	settings, err := a.Client.GetRuntimeSettings(ctx)
	if err != nil {
		return err
	}
	mappings := make(map[string]string, len(aliases))
	for _, alias := range aliases {
		requested := strings.TrimSpace(alias.Alias)
		upstream := strings.TrimSpace(alias.Name)
		if requested == "" || upstream == "" {
			continue
		}
		if !domain.ValidClientModelID(requested) || !domain.ValidClientModelID(upstream) {
			return fmt.Errorf("模型映射无效: %s", requested)
		}
		mappings[requested] = upstream
	}
	settings.SetModelMappings(mappings)
	return a.Client.UpdateRuntimeSettings(ctx, settings)
}
func (a *Adapter) ListOAuthChannels(ctx context.Context) ([]string, error) {
	accounts, err := a.accounts(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, item := range accounts {
		provider := strings.ToLower(strings.TrimSpace(item.Provider))
		if provider != "" && !seen[provider] {
			seen[provider] = true
			out = append(out, provider)
		}
	}
	sort.Strings(out)
	return out, nil
}
func (a *Adapter) GetConfigYAML(context.Context) ([]byte, error) { return []byte(""), nil }
func (a *Adapter) PutConfigYAML(context.Context, []byte) error   { return nil }
func (a *Adapter) ListConfiguredModelReasoning(context.Context, []byte) []cpamp.ConfiguredModelReasoning {
	return nil
}
func (a *Adapter) UpstreamReadDeadline() time.Time { return time.Time{} }
func (a *Adapter) InvalidateUpstreamReadCache()    { a.generation.Add(1) }
func (a *Adapter) UpstreamReadGeneration() uint64  { return a.generation.Load() }

func codexQuota(account Account, observedAt time.Time) []cpamp.CodexQuotaWindow {
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	out := make([]cpamp.CodexQuotaWindow, 0, len(account.Quota.Windows))
	for _, q := range account.Quota.Windows {
		used := q.UsedPercent
		rem := q.RemainingPercent
		if rem == nil && used != nil {
			v := 100 - *used
			rem = &v
		}
		var cycle *int64
		if t := parseTime(q.ResetAt); !t.IsZero() {
			v := t.UnixMilli()
			cycle = &v
		}
		out = append(out, cpamp.CodexQuotaWindow{ProviderWindowID: q.Key, WindowKind: firstString(q.Label, q.WindowLabel), ModelScopeKind: q.Group, ObservedAtMS: observedAt.UnixMilli(), CycleEndMS: cycle, UsedPercent: used, RemainingPercent: rem, PlanType: account.PlanType, Availability: account.Status})
	}
	return out
}
func remaining(w cpamp.CodexQuotaWindow) float64 {
	if w.RemainingPercent != nil {
		return *w.RemainingPercent
	}
	if w.UsedPercent != nil {
		return 100 - *w.UsedPercent
	}
	return 0
}
func parseTime(value string) time.Time { t, _ := time.Parse(time.RFC3339Nano, value); return t }

var _ cpamp.API = (*Adapter)(nil)
