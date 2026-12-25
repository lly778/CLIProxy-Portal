package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"cliproxy-portal/internal/agy"
	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/domain"
	"cliproxy-portal/internal/relay"
	"cliproxy-portal/internal/security"
	"cliproxy-portal/internal/store"
)

type Keys struct {
	Relay               *relay.Remote
	relayUsage          relayUsageState
	routeMu             sync.Mutex
	AGY                 *agy.Client
	Store               *store.Store
	CPAMP               cpamp.API
	Now                 func() time.Time
	CacheTTL            time.Duration
	QuotaCacheTTL       time.Duration
	cacheMu             sync.Mutex
	cache               map[string]analyticsCache
	analyticsFlights    map[string]*analyticsFlight
	usageSource         usageSourceCache
	actualModelMu       sync.Mutex
	actualModels        map[string]*actualModelSnapshot
	timingMu            sync.Mutex
	usageTimings        map[string]*usageTimingSnapshot
	outcomeMu           sync.Mutex
	usageOutcomes       map[string]*usageOutcomeSnapshot
	UsageTimingLocation *time.Location
	quota               quotaPoolCache
	refreshMu           sync.Mutex
	refresh             QuotaRefreshStatus
	refreshedQuota      map[string][]cpamp.CodexQuotaWindow
	antigravityQuota    map[string][]cpamp.AntigravityQuotaWindow
	antigravityAttempt  map[string]time.Time
	quotaFetchMu        sync.Mutex
	modelConfigMu       sync.Mutex
	clientCatalog       clientCatalogCache
	upstreamViews       upstreamViewCache
	presetMu            sync.Mutex
	reconcileMu         sync.Mutex
	reconcileStatusMu   sync.RWMutex
	reconcileStatus     ReconcileStatus
	lastSeenSyncAt      time.Time
	RefreshCooldown     time.Duration
	RefreshTimeout      time.Duration
}

type analyticsCache struct {
	value     cpamp.AnalyticsResponse
	expiresAt time.Time
	scope     usageScope
}

type quotaPoolCache struct {
	value     UpstreamQuotaPool
	expiresAt time.Time
}

type directQuotaItem struct {
	Unavailable bool
	RowKey      string
	Windows     []cpamp.CodexQuotaWindow
}

// UpstreamQuotaPool is a privacy-preserving summary of current provider quota.
// Percentages are account-weighted because provider plans do not expose a
// common absolute token capacity.
type UpstreamQuotaPool struct {
	Provider       string
	TotalAccounts  int
	UsableAccounts int
	Groups         []UpstreamQuotaGroup
	UnknownCount   int
}

type UpstreamQuotaGroup struct {
	Label             string
	PlanType          string
	Period            string
	KnownAccounts     int
	AvailableAccounts int
	RemainingPercent  int
	NextResetAt       time.Time
	ObservedAt        time.Time
	Estimated         bool
}

// UpstreamAccount is the sanitized administrator-facing identity and state of
// one Codex credential. It never contains provider tokens or auth-file data.
type UpstreamAccount struct {
	ID        string
	Name      string
	Account   string
	Provider  string
	AuthIndex string
	Disabled  bool
}

// UpstreamAccountQuota contains one credential's current provider quota
// windows. It is keyed by the same opaque account ID used for status changes.
type UpstreamAccountQuota struct {
	AccountID string
	Windows   []UpstreamAccountQuotaWindow
}

type UpstreamAccountQuotaWindow struct {
	Label            string
	Available        bool
	Period           string
	PlanType         string
	RemainingPercent int
	ResetAt          time.Time
	ObservedAt       time.Time
}

// OAuthModelSetting is one global OAuth model routing switch. A model disabled
// by a wildcard rule is read-only here because removing that rule would affect
// other models as well.
type OAuthModelSetting struct {
	ID                     string
	DisplayName            string
	ThinkingLevels         []string
	ThinkingMin            int
	ThinkingMax            int
	ThinkingZeroAllowed    bool
	ThinkingDynamicAllowed bool
	Enabled                bool
	WildcardRule           string
}

// OAuthModelAliasInput is one editable Codex model mapping. Aliases is a
// comma-separated list of client-visible IDs for the upstream model.
type OAuthModelAliasInput struct {
	Model        string
	Aliases      string
	KeepOriginal bool
}

var oauthAliasIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)

var (
	ErrQuotaRefreshRunning  = errors.New("额度正在刷新")
	ErrQuotaRefreshCooldown = errors.New("额度刚刚刷新过，请稍后再试")
)

type QuotaRefreshStatus struct {
	Running        bool
	LastStartedAt  time.Time
	LastFinishedAt time.Time
	NextAllowedAt  time.Time
	Succeeded      int
	Failed         int
	Message        string
}

func NewKeys(st *store.Store, api cpamp.API) *Keys {
	return &Keys{
		Store: st, CPAMP: api, Now: func() time.Time { return time.Now().UTC() },
		CacheTTL: 2 * time.Minute, QuotaCacheTTL: 30 * time.Minute, RefreshCooldown: time.Minute, RefreshTimeout: 3 * time.Minute,
		cache:               make(map[string]analyticsCache),
		UsageTimingLocation: time.FixedZone("Asia/Shanghai", 8*60*60),
		refreshedQuota:      make(map[string][]cpamp.CodexQuotaWindow),
	}
}

// StartQuotaRefresh starts one shared background refresh for every approved
// portal user. The lock and cooldown are global to this portal process so
// concurrent clicks cannot fan out into duplicate provider requests.
func (k *Keys) StartQuotaRefresh(channels ...string) (QuotaRefreshStatus, error) {
	selected := map[string]bool{"codex": true, "antigravity": true}
	if k.AGY != nil {
		selected["agy"] = true
	}
	if len(channels) > 0 {
		channel, err := selectedOAuthChannel(channels)
		if err != nil {
			return QuotaRefreshStatus{}, err
		}
		if channel == "cpr" && k.Relay.Active() {
			channel = "codex"
		}
		if channel != "codex" && channel != "antigravity" && !(channel == "agy" && k.AGY != nil) {
			return QuotaRefreshStatus{}, errors.New("该渠道暂未接入额度查询")
		}
		selected = map[string]bool{channel: true}
	}
	typed, ok := k.CPAMP.(interface {
		ListAuthFiles(context.Context) ([]cpamp.AuthFile, error)
	})
	if k.Relay.Active() && selected["codex"] {
		selected["cpr"] = true
	}
	if !ok && !selected["agy"] && !selected["cpr"] {
		return QuotaRefreshStatus{}, errors.New("CPAMP 客户端不支持手动刷新额度")
	}
	now := k.Now()
	k.refreshMu.Lock()
	if k.refresh.Running {
		status := k.refresh
		k.refreshMu.Unlock()
		return status, ErrQuotaRefreshRunning
	}
	if !k.refresh.NextAllowedAt.IsZero() && now.Before(k.refresh.NextAllowedAt) {
		status := k.refresh
		k.refreshMu.Unlock()
		return status, ErrQuotaRefreshCooldown
	}
	k.refresh = QuotaRefreshStatus{
		Running:       true,
		LastStartedAt: now,
		NextAllowedAt: now.Add(k.RefreshCooldown),
		Message:       "正在从上游读取额度，完成后会自动更新",
	}
	status := k.refresh
	k.refreshMu.Unlock()

	timeout := k.RefreshTimeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	go k.runQuotaRefresh(typed, timeout, selected)
	return status, nil
}

func (k *Keys) QuotaRefreshStatus() QuotaRefreshStatus {
	k.refreshMu.Lock()
	defer k.refreshMu.Unlock()
	return k.refresh
}

func (k *Keys) runQuotaRefresh(client interface {
	ListAuthFiles(context.Context) ([]cpamp.AuthFile, error)
}, timeout time.Duration, selected map[string]bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	k.quotaFetchMu.Lock()
	defer k.quotaFetchMu.Unlock()
	agyAttempts, agySucceeded := 0, 0
	if selected["agy"] && k.AGY != nil {
		account, err := k.agyAccount(ctx)
		if err != nil {
			agyAttempts = 1
		} else if account.LoggedIn {
			agyAttempts = 1
			if _, err = k.AGYQuota(ctx, true); err == nil {
				agySucceeded = 1
			}
		}
	}
	if selected["cpr"] {
		accounts, err := k.Relay.Accounts(ctx)
		if err != nil {
			k.finishQuotaRefresh(agySucceeded, agyAttempts-agySucceeded+1, "无法读取 CPR 账号，请稍后再试")
			return
		}
		seen := map[string]bool{}
		attempts, succeeded := agyAttempts, agySucceeded
		for _, a := range accounts {
			if !a.Enabled || a.ID == "" || seen[a.ID] {
				continue
			}
			seen[a.ID] = true
			attempts++
			if ctx.Err() == nil && k.Relay.AccountAction(ctx, a.ID, "refresh") == nil {
				succeeded++
			}
		}
		k.upstreamViews.invalidate(relayAccountsView)
		k.finishAccountRefresh(succeeded, attempts-succeeded)
		return
	}
	var files []cpamp.AuthFile
	readFailed := 0
	if selected["codex"] || selected["antigravity"] {
		var err error
		files, err = k.upstreamAuthFiles(ctx)
		if err != nil {
			if agyAttempts == 0 {
				k.finishQuotaRefresh(0, 0, "无法读取上游账号，请稍后再试")
				return
			}
			readFailed = 1
		}
	}
	eligible := make([]cpamp.AuthFile, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		if file.Disabled || !selected[strings.ToLower(strings.TrimSpace(file.Provider))] || strings.TrimSpace(file.Name) == "" {
			continue
		}
		identity := upstreamAccountID(file)
		if _, exists := seen[identity]; exists {
			continue
		}
		seen[identity] = struct{}{}
		eligible = append(eligible, file)
		if len(eligible) == 200 {
			break
		}
	}
	if len(eligible) == 0 && agyAttempts == 0 {
		k.finishQuotaRefresh(0, 0, "没有可刷新的上游账号")
		return
	}
	succeeded := agySucceeded
	for _, file := range eligible {
		if ctx.Err() != nil {
			break
		}
		if strings.EqualFold(strings.TrimSpace(file.Provider), "antigravity") {
			if k.fetchAntigravityQuota(ctx, file, k.Now()) == nil {
				succeeded++
			}
			continue
		}
		codex, ok := k.CPAMP.(interface {
			FetchCodexQuota(context.Context, cpamp.AuthFile, time.Time) ([]cpamp.CodexQuotaWindow, error)
		})
		if !ok {
			continue
		}
		rowKey := strings.TrimSpace(file.Name) + "\x00" + strings.TrimSpace(file.AuthIndex)
		windows, err := codex.FetchCodexQuota(ctx, file, k.Now())
		if err == nil {
			k.putRefreshedQuota(rowKey, windows)
			succeeded++
		} else {
			k.dropRefreshedQuota(rowKey)
		}
	}
	failed := len(eligible) + agyAttempts + readFailed - succeeded
	k.finishAccountRefresh(succeeded, failed)
}

func (k *Keys) finishAccountRefresh(succeeded, failed int) {
	k.invalidateQuota()
	if failed+succeeded == 0 {
		k.finishQuotaRefresh(0, 0, "没有可刷新的上游账号")
		return
	}
	message := fmt.Sprintf("已刷新 %d 个账号", succeeded)
	if failed > 0 {
		message = fmt.Sprintf("已刷新 %d 个账号，%d 个失败", succeeded, failed)
	}
	if succeeded == 0 {
		message = "额度刷新失败，请稍后再试"
	}
	k.finishQuotaRefresh(succeeded, failed, message)
}

func (k *Keys) putRefreshedQuota(rowKey string, windows []cpamp.CodexQuotaWindow) {
	k.refreshMu.Lock()
	defer k.refreshMu.Unlock()
	if k.refreshedQuota == nil {
		k.refreshedQuota = make(map[string][]cpamp.CodexQuotaWindow)
	}
	k.refreshedQuota[rowKey] = append([]cpamp.CodexQuotaWindow(nil), windows...)
}

func (k *Keys) currentRefreshedQuota(now time.Time) []directQuotaItem {
	k.refreshMu.Lock()
	defer k.refreshMu.Unlock()
	if len(k.refreshedQuota) == 0 {
		return nil
	}
	items := make([]directQuotaItem, 0, len(k.refreshedQuota))
	for rowKey, windows := range k.refreshedQuota {
		active := make([]cpamp.CodexQuotaWindow, 0, len(windows))
		for _, window := range windows {
			if quotaRefreshWindowFresh(window, now, k.QuotaCacheTTL) {
				active = append(active, window)
			}
		}
		if len(active) == 0 {
			delete(k.refreshedQuota, rowKey)
			continue
		}
		items = append(items, directQuotaItem{RowKey: rowKey, Windows: active})
	}
	return items
}

func quotaRefreshWindowFresh(window cpamp.CodexQuotaWindow, now time.Time, ttl time.Duration) bool {
	if window.ObservedAtMS <= 0 || window.ObservedAtMS > now.UnixMilli() {
		return false
	}
	if ttl <= 0 {
		return window.ObservedAtMS == now.UnixMilli()
	}
	return now.UnixMilli()-window.ObservedAtMS <= ttl.Milliseconds()
}

// refreshCurrentCodexQuota reads current provider values through CPAMP's
// read-only API proxy when the 30-minute quota cache is stale. This keeps page
// loads current without issuing duplicate provider requests on every visit.
// The shared client refresh also clears stale CPA cooldowns after confirming
// live quota availability, just as it does for a manual refresh.
func (k *Keys) refreshCurrentCodexQuota(ctx context.Context, client interface {
	FetchCodexQuota(context.Context, cpamp.AuthFile, time.Time) ([]cpamp.CodexQuotaWindow, error)
}, files []cpamp.AuthFile, now time.Time) int {
	k.quotaFetchMu.Lock()
	defer k.quotaFetchMu.Unlock()

	succeeded := 0
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		if file.Disabled || !strings.EqualFold(strings.TrimSpace(file.Provider), "codex") || strings.TrimSpace(file.Name) == "" {
			continue
		}
		rowKey := strings.TrimSpace(file.Name) + "\x00" + strings.TrimSpace(file.AuthIndex)
		if _, exists := seen[rowKey]; exists {
			continue
		}
		seen[rowKey] = struct{}{}
		if k.hasFreshRefreshedQuota(rowKey, now) {
			continue
		}
		windows, err := client.FetchCodexQuota(ctx, file, now)
		if err != nil {
			k.dropRefreshedQuota(rowKey)
			continue
		}
		k.putRefreshedQuota(rowKey, windows)
		succeeded++
		if len(seen) == 200 || ctx.Err() != nil {
			break
		}
	}
	if succeeded > 0 {
		k.invalidateQuota()
	}
	return succeeded
}

func (k *Keys) hasFreshRefreshedQuota(rowKey string, now time.Time) bool {
	k.refreshMu.Lock()
	defer k.refreshMu.Unlock()
	windows := k.refreshedQuota[rowKey]
	if len(windows) == 0 {
		return false
	}
	for _, window := range windows {
		if !quotaRefreshWindowFresh(window, now, k.QuotaCacheTTL) {
			return false
		}
	}
	return true
}

func (k *Keys) dropRefreshedQuota(rowKey string) {
	k.refreshMu.Lock()
	defer k.refreshMu.Unlock()
	delete(k.refreshedQuota, rowKey)
}

func (k *Keys) finishQuotaRefresh(succeeded, failed int, message string) {
	k.refreshMu.Lock()
	defer k.refreshMu.Unlock()
	k.refresh.Running = false
	k.refresh.LastFinishedAt = k.Now()
	k.refresh.Succeeded = succeeded
	k.refresh.Failed = failed
	k.refresh.Message = message
}

func (k *Keys) invalidateQuota() {
	k.cacheMu.Lock()
	defer k.cacheMu.Unlock()
	k.quota = quotaPoolCache{}
}

func (k *Keys) Issue(ctx context.Context, user domain.User) (string, domain.APIKey, error) {
	k.routeMu.Lock()
	defer k.routeMu.Unlock()
	if user.Status != domain.StatusApproved {
		return "", domain.APIKey{}, errors.New("账号尚未批准或已停用")
	}
	now := k.Now()
	_, oldErr := k.Store.ActiveKey(ctx, user.ID)
	if oldErr == nil {
		return "", domain.APIKey{}, errors.New("当前已有有效 API Key")
	}
	if !store.IsNotFound(oldErr) {
		return "", domain.APIKey{}, oldErr
	}
	secret, err := security.NewAPIKey()
	if err != nil {
		return "", domain.APIKey{}, err
	}
	hash := cpamp.HashAPIKey(secret)
	id, err := security.NewID("key_")
	if err != nil {
		return "", domain.APIKey{}, err
	}
	alias := security.Alias(user.Name, user.Phone, user.ID)
	next := domain.APIKey{ID: id, UserID: user.ID, Hash: hash, LastFour: security.LastFour(secret), Alias: alias, Status: "active", IssuedAt: now}
	backends, err := k.keyBackends(ctx)
	if err != nil {
		return "", domain.APIKey{}, err
	}
	var added string
	if backends.cpa {
		if err = k.addCPAKey(ctx, secret, alias); err != nil {
			return "", domain.APIKey{}, err
		}
	}
	if backends.cpr {
		added, err = k.Relay.Register(ctx, secret, alias)
	}
	if err == nil {
		err = k.Store.SaveIssuedKey(ctx, next, added, backends.pending)
	}
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if added != "" {
			_ = k.Relay.Delete(cleanup, added)
		}
		if backends.cpa {
			_ = k.deleteCPAKey(cleanup, secret, hash)
		}
		return "", domain.APIKey{}, fmt.Errorf("保存 Key 状态失败: %w", err)
	}
	_ = k.Store.DeleteModelTestResults(ctx, user.ID)
	return secret, next, nil
}

func (k *Keys) Revoke(ctx context.Context, user domain.User) (bool, error) {
	return k.revokeKey(ctx, user, "")
}

func (k *Keys) revokeKey(ctx context.Context, user domain.User, expectedHash string) (bool, error) {
	k.routeMu.Lock()
	defer k.routeMu.Unlock()
	active, err := k.Store.ActiveKey(ctx, user.ID)
	if err != nil {
		if store.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	// A delayed retry for a previous key must not revoke its replacement.
	if expectedHash != "" && active.Hash != expectedHash {
		return false, nil
	}
	backends, err := k.keyBackends(ctx)
	if err != nil {
		return true, err
	}
	raw := backends.raw[active.Hash]
	if backends.cpr {
		if err = k.deleteRelayCopy(ctx, backends.rows, active.Hash, raw); err != nil {
			return true, err
		}
	}
	status := "revoked"
	if backends.cpa {
		if raw == "" && k.Relay == nil {
			status = "external_revoked"
		}
		if err = k.deleteCPAKey(ctx, raw, active.Hash); err != nil {
			return true, err
		}
	}
	if err = k.Store.SaveRevokedKey(ctx, active.Hash, status, backends.pending); err != nil {
		return true, err
	}
	_ = k.Store.DeleteModelTestResults(ctx, user.ID)
	return false, nil
}

var errKeyMissing = errors.New("key no longer exists in CPA")

// ErrKeyExternallyRevoked indicates that a portal-managed key no longer
// exists in CPA. Callers may use it to show a safe, actionable message without
// exposing the complete key or an upstream response body.
var ErrKeyExternallyRevoked = errors.New("API Key 已被 CPA 或 CPAMP 外部撤销")

func (k *Keys) rawKeyByHash(ctx context.Context, hash string) (string, error) {
	target, err := k.Store.PendingKeyTarget(ctx, hash)
	if err != nil {
		return "", err
	}
	if target != "" && (target == "cpr") == k.Relay.Active() {
		return "", errors.New("当前后端的 Key 待同步，请联系管理员")
	}
	if k.Relay.Active() && (target == "cpa" || k.CPAMP == nil) {
		rows, err := k.Relay.Entries(ctx)
		if err != nil {
			return "", err
		}
		return k.boundRelayRaw(ctx, rows, hash)
	}
	if k.CPAMP == nil {
		return "", errors.New("CPA / CPAMP 未配置")
	}
	keys, err := k.CPAMP.ListAPIKeys(ctx)
	if err != nil {
		if k.Relay.Active() {
			rows, e := k.Relay.Entries(ctx)
			if e != nil {
				return "", e
			}
			return k.boundRelayRaw(ctx, rows, hash)
		}
		return "", err
	}
	for _, raw := range keys {
		if cpamp.HashAPIKey(raw) == hash {
			return raw, nil
		}
	}
	return "", errKeyMissing
}

// TestKey verifies a user's active key by using it to read CPA's model list.
// Reading /v1/models does not submit a model inference request.
func (k *Keys) TestKey(ctx context.Context, userID string) ([]cpamp.Model, error) {
	active, err := k.Store.ActiveKey(ctx, userID)
	if err != nil {
		if store.IsNotFound(err) {
			return nil, errors.New("当前没有可测试的 API Key")
		}
		return nil, err
	}
	raw, err := k.rawKeyByHash(ctx, active.Hash)
	if err != nil {
		if errors.Is(err, errKeyMissing) {
			_ = k.Store.SetKeyStatus(ctx, active.Hash, "external_revoked")
			_ = k.CPAMP.DeleteAlias(ctx, active.Hash)
			_ = k.Store.DeleteModelTestResults(ctx, userID)
			return nil, ErrKeyExternallyRevoked
		}
		return nil, err
	}
	_, ok := k.CPAMP.(interface {
		ListModelsWithAPIKey(context.Context, string) (cpamp.ModelListResponse, error)
	})
	if !ok && !k.Relay.Active() {
		return nil, errors.New("CPAMP 客户端不支持 Key 测试")
	}
	result, err := k.modelsWithAPIKey(ctx, raw)
	if err != nil {
		return nil, errors.New("Key 已存在，但当前模型接口测试失败")
	}
	if k.Relay.Active() {
		return k.VisibleModels(ctx, result.Data)
	}
	return result.Data, nil
}

// ModelTestResult reports only non-sensitive information about one real,
// minimal model request. Models is returned so the UI can keep its selector
// visible after the request.
func (k *Keys) BackendLabel() string {
	if k.Relay.Active() {
		return "CPR"
	}
	return "CPA"
}

type ModelTestResult struct {
	Backend string
	Model   string
	Latency time.Duration
}

// TestModel sends one minimal, non-streaming OpenAI-compatible chat request
// through CPA. It intentionally tests only the submitted model and does not
// reload the complete model catalog.
func (k *Keys) TestModel(ctx context.Context, userID, model, cpaBaseURL string) (ModelTestResult, error) {
	model = strings.TrimSpace(model)
	result := ModelTestResult{Model: model, Backend: k.BackendLabel()}
	if model == "" || len(model) > 256 || strings.ContainsAny(model, "\r\n\x00") {
		return result, errors.New("请选择有效的模型")
	}
	active, err := k.Store.ActiveKey(ctx, userID)
	if err != nil {
		return result, errors.New("当前没有可测试的 API Key")
	}
	raw, err := k.rawKeyByHash(ctx, active.Hash)
	if err != nil {
		if errors.Is(err, errKeyMissing) {
			_ = k.Store.SetKeyStatus(ctx, active.Hash, "external_revoked")
			_ = k.CPAMP.DeleteAlias(ctx, active.Hash)
			_ = k.Store.DeleteModelTestResults(ctx, userID)
			return result, ErrKeyExternallyRevoked
		}
		return result, errors.New("暂时无法读取 Key 状态")
	}
	base, err := url.Parse(strings.TrimRight(strings.TrimSpace(cpaBaseURL), "/"))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return result, errors.New("门户配置的模型 API 地址无效")
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/v1/chat/completions"
	base.RawQuery, base.Fragment = "", ""
	requestBody := map[string]any{
		"model":    model,
		"messages": []map[string]string{{"role": "user", "content": "Reply with OK."}},
		"stream":   false,
	}
	if strings.HasPrefix(strings.ToLower(model), "gpt-") {
		requestBody["max_completion_tokens"] = 16
	} else {
		requestBody["max_tokens"] = 1
	}
	agySettings, err := k.Store.AGYSettings(ctx)
	if err != nil {
		return result, errors.New("无法读取模型路由配置")
	}
	_, agyModel := agySettings.Resolve(model)
	if strings.HasPrefix(model, agy.Prefix) || agyModel {
		result.Backend = "AGY"
		base.Path = strings.TrimSuffix(base.Path, "/v1/chat/completions") + "/v1/responses"
		requestBody = map[string]any{"model": model, "input": "Reply with OK.", "stream": false}
	}
	payload, err := json.Marshal(requestBody)
	if err != nil {
		return result, errors.New("无法创建模型测试请求")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base.String(), bytes.NewReader(payload))
	if err != nil {
		return result, errors.New("无法创建模型测试请求")
	}
	req.Header.Set("Authorization", "Bearer "+raw)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{
		Timeout: 45 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	started := time.Now()
	resp, err := client.Do(req)
	result.Latency = time.Since(started)
	if err != nil {
		return result, errors.New("无法连接当前模型接口")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 32<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return result, errors.New("模型请求未通过鉴权")
		case http.StatusNotFound:
			return result, errors.New("当前上游未找到该模型或模型接口")
		case http.StatusTooManyRequests:
			return result, errors.New("模型已连接，但当前额度不足或触发限流")
		default:
			if resp.StatusCode >= 500 {
				return result, errors.New("模型上游暂时不可用")
			}
			return result, fmt.Errorf("模型测试失败（HTTP %d）", resp.StatusCode)
		}
	}
	return result, nil
}

func (k *Keys) upsertAlias(ctx context.Context, hash, alias string) error {
	items, err := k.CPAMP.ListAliases(ctx)
	if err != nil {
		return err
	}
	rawKeys, err := k.CPAMP.ListAPIKeys(ctx)
	if err != nil {
		return err
	}
	activeHashes := make([]string, 0, len(rawKeys))
	activeSet := make(map[string]struct{}, len(rawKeys))
	for _, raw := range rawKeys {
		activeHash := cpamp.HashAPIKey(raw)
		activeHashes = append(activeHashes, activeHash)
		activeSet[activeHash] = struct{}{}
	}
	found := false
	allowOrphanCleanup := false
	filtered := make([]cpamp.APIKeyAlias, 0, len(items)+1)
	for i := range items {
		itemHash := strings.ToLower(strings.TrimSpace(items[i].APIKeyHash))
		if strings.EqualFold(itemHash, hash) {
			items[i].Alias = alias
			items[i].APIKeyHash = hash
			filtered = append(filtered, items[i])
			found = true
			continue
		}
		if strings.EqualFold(strings.TrimSpace(items[i].Alias), strings.TrimSpace(alias)) {
			if _, active := activeSet[itemHash]; active {
				return errors.New("该 Key 别名已被另一个有效 Key 使用")
			}
			// CPAMP keeps alias rows independently from CPA keys. Exclude a
			// stale row from this upsert and explicitly authorize CPAMP's
			// orphan-cleanup guard to replace it with the new key hash.
			allowOrphanCleanup = true
			continue
		}
		filtered = append(filtered, items[i])
	}
	if !found {
		filtered = append(filtered, cpamp.APIKeyAlias{APIKeyHash: hash, Alias: alias})
	}
	_, err = k.CPAMP.ReplaceAliases(ctx, filtered, activeHashes, allowOrphanCleanup)
	return err
}

func (k *Keys) Usage(ctx context.Context, userID string, from, to time.Time, events int) (cpamp.AnalyticsResponse, error) {
	return k.usage(ctx, userID, from, to, events, false, false)
}

// UserOverviewUsage reads only the summary, status timeline and small request
// preview displayed on the account overview. It never walks model history.
func (k *Keys) UserOverviewUsage(ctx context.Context, userID string, from, to time.Time) (cpamp.AnalyticsResponse, error) {
	return k.usage(ctx, userID, from, to, 10, false, true)
}

// RefreshUsage bypasses the portal cache once and replaces its entry with the
// latest CPAMP response. Subsequent ordinary page loads still use CacheTTL.
func (k *Keys) RefreshUsage(ctx context.Context, userID string, from, to time.Time, events int) (cpamp.AnalyticsResponse, error) {
	return k.usage(ctx, userID, from, to, events, true, false)
}

func (k *Keys) usage(ctx context.Context, userID string, from, to time.Time, events int, refresh, overview bool) (cpamp.AnalyticsResponse, error) {
	granularity := usageGranularity(from, to)
	hashes, err := k.hashesForUser(ctx, userID)
	if err != nil {
		return cpamp.AnalyticsResponse{}, err
	}
	profile, pageSize := "usage", actualModelPageSize
	if overview {
		profile, pageSize = "overview", events
	}
	cacheKey := fmt.Sprintf("user:%s:%s:%s:%s", userID, security.SHA256(strings.Join(hashes, ",")), profile, analyticsRangeKey(k.Now(), from, to))
	value, err := k.loadScopedAnalytics(ctx, cacheKey, k.usageScope(from, to, hashes), refresh, func(fetchCtx context.Context) (cpamp.AnalyticsResponse, error) {
		req := cpamp.AnalyticsRequest{FromMS: from.UnixMilli(), ToMS: to.UnixMilli(), NowMS: k.Now().UnixMilli(), TimeZone: "Asia/Shanghai", Filters: cpamp.AnalyticsFilters{APIKeyHashes: hashes}, Include: cpamp.AnalyticsInclude{Summary: true, Timeline: true, Granularity: granularity, EventsPage: &cpamp.EventsPage{Limit: pageSize}}}
		if len(hashes) == 0 {
			value := cpamp.AnalyticsResponse{Summary: &cpamp.UsageSummary{}, WindowFromMS: req.FromMS, WindowToMS: req.ToMS}
			if !overview {
				value = k.withUsageTimings(fetchCtx, cacheKey, userID, req, value, refresh)
			}
			data, err := k.requestLogSource(fetchCtx, []string{userID}, false, req, refresh)
			if err != nil {
				return value, err
			}
			value.RequestLogData = data
			return k.withRequestLogStatus(value, req), nil
		}
		if !overview {
			req.Include.EventsPage.Limit = k.actualModelInitialPageSize(req, refresh)
		}
		value, err := k.queryUsageForRequestLog(fetchCtx, req, userID, refresh, !overview)
		if err != nil {
			return cpamp.AnalyticsResponse{}, err
		}
		req.FromMS, req.ToMS = value.WindowFromMS, value.WindowToMS
		if value.PortalOnly {
			return k.annotateRequestFailures(fetchCtx, value)
		}
		if !overview {
			value = k.withUsageTimings(fetchCtx, cacheKey, userID, req, value, refresh)
		}
		value.WindowFromMS, value.WindowToMS = req.FromMS, req.ToMS
		value = k.withRequestLogStatus(usageStatusFromModels(value), req)
		return k.annotateRequestFailures(fetchCtx, value)
	})
	return analyticsPreview(value, events), err
}

// usageStatusFromTimeline avoids CPAMP's filtered daily-rollup status counts.
// Only use a complete, consistently classified timeline from the same query;
// never derive all-time totals from a capped recent-events page.
func usageStatusFromTimeline(value cpamp.AnalyticsResponse) cpamp.AnalyticsResponse {
	if value.Summary == nil || len(value.Timeline) == 0 {
		return value
	}
	var calls, successes, failures int64
	for _, point := range value.Timeline {
		if point.Calls < 0 || point.Success < 0 || point.Failure < 0 || point.Success+point.Failure != point.Calls {
			return value
		}
		calls += point.Calls
		successes += point.Success
		failures += point.Failure
	}
	if calls != value.Summary.TotalCalls {
		return value
	}
	// Copy the summary so correction cannot mutate another cached response.
	summary := *value.Summary
	summary.SuccessCalls, summary.FailureCalls = successes, failures
	summary.SuccessRate = 0
	if calls > 0 {
		summary.SuccessRate = float64(successes) / float64(calls)
	}
	value.Summary = &summary
	return value
}

// Full usage already maintains these counters with the model checkpoint. Use
// them directly; lighter overview reads keep their existing upstream summary.
func usageStatusFromModels(value cpamp.AnalyticsResponse) cpamp.AnalyticsResponse {
	if value.Summary == nil || value.ModelStatsNote != "" || value.ModelStatsReconcileAtMS <= 0 {
		return value
	}
	var calls, successes, failures int64
	for _, m := range value.ModelStats {
		calls += m.Calls
		successes += m.SuccessCalls
		failures += m.FailureCalls
	}
	if calls != value.Summary.TotalCalls || successes < 0 || failures < 0 || successes+failures != calls {
		return value
	}
	summary := *value.Summary
	summary.SuccessCalls, summary.FailureCalls = successes, failures
	summary.SuccessRate = 0
	if calls > 0 {
		summary.SuccessRate = float64(successes) / float64(calls)
	}
	value.Summary = &summary
	return value
}

func (k *Keys) GlobalUsage(ctx context.Context, from, to time.Time, events int) (cpamp.AnalyticsResponse, error) {
	return k.globalUsage(ctx, from, to, events, false, false)
}

func (k *Keys) RefreshGlobalUsage(ctx context.Context, from, to time.Time, events int) (cpamp.AnalyticsResponse, error) {
	return k.globalUsage(ctx, from, to, events, false, true)
}

// GlobalOverviewUsage reads ranking totals without model history or a timeline.
// The overview requests its latest eight events independently.
func (k *Keys) GlobalOverviewUsage(ctx context.Context, from, to time.Time) (cpamp.AnalyticsResponse, error) {
	return k.globalUsage(ctx, from, to, 0, true, false)
}

func (k *Keys) globalUsage(ctx context.Context, from, to time.Time, events int, overview, refresh bool) (cpamp.AnalyticsResponse, error) {
	granularity := usageGranularity(from, to)
	if overview {
		req := cpamp.AnalyticsRequest{FromMS: from.UnixMilli(), ToMS: to.UnixMilli(), NowMS: k.Now().UnixMilli(), TimeZone: "Asia/Shanghai", Include: cpamp.AnalyticsInclude{Summary: true, APIKeyStats: true, Granularity: granularity}}
		return k.loadScopedAnalytics(ctx, "global:overview:"+analyticsRangeKey(k.Now(), from, to), k.usageScope(from, to, nil), refresh, func(ctx context.Context) (cpamp.AnalyticsResponse, error) {
			value, err := k.queryUsageForRequestLog(ctx, req, "", refresh, false)
			if err != nil {
				return value, err
			}
			req.FromMS, req.ToMS = value.WindowFromMS, value.WindowToMS
			return k.withRequestLogStatus(value, req), nil
		})
	}
	cacheKey := "global:usage:" + analyticsRangeKey(k.Now(), from, to)
	// Keep the same snapshot cutoff as CPA for the page TTL. A CPR receipt
	// inside this window still invalidates it, unlike a newer request.
	scope := usageScope{fromMS: from.UnixMilli(), toMS: to.UnixMilli()}
	value, err := k.loadScopedAnalytics(ctx, cacheKey, scope, refresh, func(fetchCtx context.Context) (cpamp.AnalyticsResponse, error) {
		req := cpamp.AnalyticsRequest{FromMS: from.UnixMilli(), ToMS: to.UnixMilli(), NowMS: k.Now().UnixMilli(), TimeZone: "Asia/Shanghai", Include: cpamp.AnalyticsInclude{Summary: true, APIKeyStats: true, Granularity: granularity}}
		req.Include.Timeline = true
		req.Include.EventsPage = &cpamp.EventsPage{Limit: k.actualModelInitialPageSize(req, refresh)}
		value, err := k.queryUsageForRequestLog(fetchCtx, req, "", refresh, true)
		if err != nil {
			return cpamp.AnalyticsResponse{}, err
		}
		req.FromMS, req.ToMS = value.WindowFromMS, value.WindowToMS
		if value.PortalOnly {
			return k.annotateRequestFailures(fetchCtx, value)
		}
		value = k.withUsageTimings(fetchCtx, cacheKey, "", req, value, refresh)
		value.WindowFromMS, value.WindowToMS = req.FromMS, req.ToMS
		// Preserve the request-status summary used by CPAMP's timeline and
		// request logs. Per-key aggregates are only for usage rankings; their
		// success/failure counts may disagree even when total calls match.
		value = k.withRequestLogStatus(usageStatusFromModels(value), req)
		return k.annotateRequestFailures(fetchCtx, value)
	})
	return analyticsPreview(value, events), err
}

// GlobalRequests returns the latest sanitized model-request metadata across
// every API key. Prompt and response bodies are never requested or exposed.
func (k *Keys) GlobalRequests(ctx context.Context, limit int) (cpamp.EventsResponse, error) {
	return k.globalRequests(ctx, limit, false)
}

// RefreshGlobalRequests bypasses the portal cache once and primes it with the
// latest global request events for subsequent normal page loads.
func (k *Keys) RefreshGlobalRequests(ctx context.Context, limit int) (cpamp.EventsResponse, error) {
	return k.globalRequests(ctx, limit, true)
}

func (k *Keys) globalRequests(ctx context.Context, limit int, refresh bool) (cpamp.EventsResponse, error) {
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}
	now := k.Now()
	from := now.AddDate(-10, 0, 0)
	cacheKey := fmt.Sprintf("global-requests:%d", limit)
	value, err := k.loadAnalytics(ctx, cacheKey, refresh, func(fetchCtx context.Context) (cpamp.AnalyticsResponse, error) {
		req := cpamp.AnalyticsRequest{
			FromMS: from.UnixMilli(), ToMS: now.UnixMilli(), NowMS: now.UnixMilli(), TimeZone: "Asia/Shanghai",
			Include: cpamp.AnalyticsInclude{EventsPage: &cpamp.EventsPage{Limit: limit}},
		}
		value, err := k.displayUsage(fetchCtx, req, refresh)
		if err != nil {
			return cpamp.AnalyticsResponse{}, err
		}
		if value.Events == nil {
			return cpamp.AnalyticsResponse{}, errors.New("cpamp global request events missing")
		}
		page := *value.Events
		page.Items = append([]cpamp.EventRow(nil), page.Items...)
		sort.SliceStable(page.Items, func(i, j int) bool { return page.Items[i].TimestampMS > page.Items[j].TimestampMS })
		if len(page.Items) > limit {
			page.Items = page.Items[:limit]
		}
		value.Events = &page
		return k.annotateRequestFailures(fetchCtx, value)
	})
	if err != nil {
		return cpamp.EventsResponse{}, err
	}
	return *value.Events, nil
}

// APIKeyUsage returns one aggregate row per requested portal key. It is used
// by paginated administrator lists so one CPAMP query can populate every row.
func (k *Keys) APIKeyUsage(ctx context.Context, hashes []string, from, to time.Time) ([]cpamp.APIKeyUsageStat, error) {
	rows, _, err := k.APIKeyUsageWithCoverage(ctx, hashes, from, to)
	return rows, err
}

func (k *Keys) APIKeyUsageWithCoverage(ctx context.Context, hashes []string, from, to time.Time) ([]cpamp.APIKeyUsageStat, bool, error) {
	unique := make(map[string]struct{}, len(hashes))
	normalized := make([]string, 0, len(hashes))
	for _, hash := range hashes {
		hash = strings.ToLower(strings.TrimSpace(hash))
		if hash == "" {
			continue
		}
		if _, exists := unique[hash]; exists {
			continue
		}
		unique[hash] = struct{}{}
		normalized = append(normalized, hash)
	}
	if len(normalized) == 0 {
		return []cpamp.APIKeyUsageStat{}, false, nil
	}
	sort.Strings(normalized)
	req := cpamp.AnalyticsRequest{FromMS: from.UnixMilli(), ToMS: to.UnixMilli(), NowMS: k.Now().UnixMilli(), TimeZone: "Asia/Shanghai", Filters: cpamp.AnalyticsFilters{APIKeyHashes: normalized}, Include: cpamp.AnalyticsInclude{APIKeyStats: true, Granularity: usageGranularity(from, to)}}
	value, err := k.loadScopedAnalytics(ctx, "key-usage:"+k.actualModelScopeKey(req), k.usageScope(from, to, normalized), false, func(ctx context.Context) (cpamp.AnalyticsResponse, error) {
		return k.apiKeyUsage(ctx, req, normalized, unique)
	})
	return append([]cpamp.APIKeyUsageStat(nil), value.APIKeyStats...), value.PortalOnly, err
}

func (k *Keys) apiKeyUsage(ctx context.Context, req cpamp.AnalyticsRequest, normalized []string, unique map[string]struct{}) (cpamp.AnalyticsResponse, error) {
	value, err := k.displayUsage(ctx, req, false)
	if err != nil || value.PortalOnly {
		return value, err
	}
	if k.Store != nil {
		directory, readErr := k.Store.UserDirectoryFor(ctx, nil, normalized, false)
		if readErr != nil {
			return value, readErr
		}
		users := []string{}
		for id := range directory.Users {
			users = append(users, id)
		}
		req.FromMS, req.ToMS = value.WindowFromMS, value.WindowToMS
		data, readErr := k.requestLogSource(ctx, users, false, req, false)
		if readErr != nil {
			return value, readErr
		}
		if data != nil && data.RequiredUpstreamMS > 0 && value.GeneratedAtMS > 0 && value.GeneratedAtMS < data.RequiredUpstreamMS {
			value, err = k.queryUsageAnalytics(ctx, req, true)
			if err != nil {
				return value, err
			}
		}
		if data != nil && data.Note != "" {
			return value, errors.New(data.Note)
		}
		value.RequestLogData = data
		byHash := map[string]cpamp.APIKeyUsageStat{}
		for _, s := range value.APIKeyStats {
			if _, ok := unique[s.APIKeyHash]; ok {
				byHash[s.APIKeyHash] = s
			}
		}
		for _, d := range requestLogDeltas(data, req.FromMS, req.ToMS) {
			// This partial query supplies counts/tokens to user lists. CPAMP's
			// per-key status rollups are not the canonical status summary; do not
			// reclassify those counters using a different event-based baseline.
			if d.calls == 0 {
				continue
			}
			hash := d.key
			if hash == "" {
				for _, h := range normalized {
					if directory.Owners[h] == d.user {
						hash = h
						break
					}
				}
			}
			if _, ok := unique[hash]; !ok {
				continue
			}
			s := byHash[hash]
			s.APIKeyHash = hash
			s.Calls += d.calls
			s.FailureCalls += d.calls
			if s.Calls > 0 {
				s.SuccessRate = float64(s.SuccessCalls) / float64(s.Calls)
			}
			byHash[hash] = s
		}
		value.APIKeyStats = nil
		for _, s := range byHash {
			value.APIKeyStats = append(value.APIKeyStats, s)
		}
	}
	stats := make([]cpamp.APIKeyUsageStat, 0, len(normalized))
	for _, stat := range value.APIKeyStats {
		if _, ok := unique[strings.ToLower(strings.TrimSpace(stat.APIKeyHash))]; ok {
			stats = append(stats, stat)
		}
	}
	value.APIKeyStats = stats
	return withAGYUsage(value), nil
}

func usageGranularity(from, to time.Time) string {
	if to.After(from) && to.Sub(from) <= 7*24*time.Hour {
		return "hour"
	}
	return "day"
}

// UpstreamAccounts lists the selected channel's credentials that administrators may enable or
// disable. The opaque ID is derived from CPAMP's full sanitized identity so a
// submitted action can be matched against a fresh listing.
func (k *Keys) UpstreamAccounts(ctx context.Context, channels ...string) ([]UpstreamAccount, error) {
	channel, err := selectedOAuthChannel(channels)
	if err != nil {
		return nil, err
	}
	return upstreamView(ctx, k, "accounts:"+channel, func(ctx context.Context) ([]UpstreamAccount, error) {
		return k.readUpstreamAccounts(ctx, channel)
	}, func(value []UpstreamAccount) []UpstreamAccount { return append([]UpstreamAccount(nil), value...) })
}

func (k *Keys) readUpstreamAccounts(ctx context.Context, channel string) ([]UpstreamAccount, error) {
	if channel == "agy" {
		return []UpstreamAccount{}, nil
	}
	_, ok := k.CPAMP.(interface {
		ListAuthFiles(context.Context) ([]cpamp.AuthFile, error)
	})
	if !ok {
		return nil, errors.New("CPAMP 客户端不支持上游账号管理")
	}
	files, err := k.upstreamAuthFiles(ctx)
	if err != nil {
		return nil, err
	}
	accounts := make([]UpstreamAccount, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		if !strings.EqualFold(strings.TrimSpace(file.Provider), channel) || strings.TrimSpace(file.Name) == "" {
			continue
		}
		id := upstreamAccountID(file)
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		label := strings.TrimSpace(file.AccountSnapshot)
		if label == "" {
			label = strings.TrimSpace(file.Name)
		}
		accounts = append(accounts, UpstreamAccount{
			ID: id, Name: strings.TrimSpace(file.Name), Account: label,
			Provider: OAuthChannelLabel(channel), AuthIndex: strings.TrimSpace(file.AuthIndex), Disabled: file.Disabled,
		})
	}
	sort.SliceStable(accounts, func(i, j int) bool {
		if accounts[i].Disabled != accounts[j].Disabled {
			return !accounts[i].Disabled
		}
		return strings.ToLower(accounts[i].Account) < strings.ToLower(accounts[j].Account)
	})
	return accounts, nil
}

// UpstreamAccountQuotas returns current quota windows per enabled Codex
// credential. It never exposes provider tokens or credential file contents.
func (k *Keys) UpstreamAccountQuotas(ctx context.Context, channels ...string) (map[string]UpstreamAccountQuota, error) {
	channel, err := selectedOAuthChannel(channels)
	if err != nil {
		return nil, err
	}
	if channel == "antigravity" {
		return k.antigravityAccountQuotas(ctx)
	}
	if channel != "codex" {
		return nil, errors.New("该渠道暂未接入额度查询")
	}
	typed, ok := k.CPAMP.(interface {
		ListAuthFiles(context.Context) ([]cpamp.AuthFile, error)
		FetchCodexQuota(context.Context, cpamp.AuthFile, time.Time) ([]cpamp.CodexQuotaWindow, error)
	})
	if !ok {
		return nil, errors.New("CPAMP 客户端不支持实时额度查询")
	}
	files, err := k.upstreamAuthFiles(ctx)
	if err != nil {
		return nil, err
	}
	accountIDByRowKey := make(map[string]string, len(files))
	for _, file := range files {
		if !strings.EqualFold(strings.TrimSpace(file.Provider), "codex") || file.Disabled || strings.TrimSpace(file.Name) == "" {
			continue
		}
		rowKey := strings.TrimSpace(file.Name) + "\x00" + strings.TrimSpace(file.AuthIndex)
		if _, exists := accountIDByRowKey[rowKey]; exists {
			continue
		}
		accountIDByRowKey[rowKey] = upstreamAccountID(file)
		if len(accountIDByRowKey) == 200 {
			break
		}
	}
	result := make(map[string]UpstreamAccountQuota, len(accountIDByRowKey))
	if len(accountIDByRowKey) == 0 {
		return result, nil
	}
	now := k.Now()
	k.refreshCurrentCodexQuota(ctx, typed, files, now)
	items := k.currentRefreshedQuota(now)
	if len(items) == 0 {
		return nil, errors.New("无法从 CPAMP 获取当前额度")
	}
	for _, item := range items {
		accountID := accountIDByRowKey[item.RowKey]
		if accountID == "" {
			continue
		}
		selected := currentQuotaWindows(item.Windows, now)
		quota := UpstreamAccountQuota{AccountID: accountID}
		for _, selection := range selected {
			plan := strings.ToUpper(strings.TrimSpace(selection.Window.PlanType))
			if plan == "" {
				plan = "套餐未知"
			}
			quota.Windows = append(quota.Windows, UpstreamAccountQuotaWindow{
				Period: selection.Period, PlanType: plan,
				RemainingPercent: int(math.Round(quotaRemaining(selection.Window))),
				ResetAt:          quotaWindowEffectiveReset(selection.Period, selection.Window, selected, now),
				ObservedAt:       time.UnixMilli(selection.Window.ObservedAtMS).UTC(),
			})
		}
		if len(quota.Windows) > 0 {
			result[accountID] = quota
		}
	}
	return result, nil
}

// SetUpstreamAccountDisabled re-resolves the submitted opaque ID immediately
// before mutating CPAMP, then verifies that the requested state was applied.
func (k *Keys) SetUpstreamAccountDisabled(ctx context.Context, id string, disabled bool, channels ...string) (UpstreamAccount, error) {
	ctx = cpamp.WithFreshUpstreamReads(ctx)
	k.InvalidateUpstreamReadCache()
	defer k.InvalidateUpstreamReadCache()
	k.presetMu.Lock()
	defer k.presetMu.Unlock()
	channel, err := selectedOAuthChannel(channels)
	if err != nil {
		return UpstreamAccount{}, err
	}
	typed, ok := k.CPAMP.(interface {
		ListAuthFiles(context.Context) ([]cpamp.AuthFile, error)
		SetAuthFileDisabled(context.Context, cpamp.AuthFile, bool) error
	})
	if !ok {
		return UpstreamAccount{}, errors.New("CPAMP 客户端不支持上游账号管理")
	}
	files, err := k.upstreamAuthFiles(ctx)
	if err != nil {
		return UpstreamAccount{}, err
	}
	var selected cpamp.AuthFile
	found := false
	for _, file := range files {
		if strings.EqualFold(strings.TrimSpace(file.Provider), channel) && upstreamAccountID(file) == strings.TrimSpace(id) {
			selected, found = file, true
			break
		}
	}
	if !found {
		return UpstreamAccount{}, errors.New("上游账号不存在或已发生变化，请刷新后重试")
	}
	if selected.Disabled != disabled {
		if err := typed.SetAuthFileDisabled(ctx, selected, disabled); err != nil {
			return UpstreamAccount{}, err
		}
		confirmed, err := k.upstreamAuthFiles(ctx)
		if err != nil {
			return UpstreamAccount{}, err
		}
		verified := false
		for _, file := range confirmed {
			if upstreamAccountID(file) == strings.TrimSpace(id) {
				if file.Disabled != disabled {
					return UpstreamAccount{}, errors.New("CPAMP 未确认上游账号状态变更")
				}
				selected, verified = file, true
				break
			}
		}
		if !verified {
			return UpstreamAccount{}, errors.New("状态变更后无法确认上游账号")
		}
	}
	k.invalidateQuota()
	k.refreshMu.Lock()
	k.refreshedQuota = make(map[string][]cpamp.CodexQuotaWindow)
	k.antigravityQuota = make(map[string][]cpamp.AntigravityQuotaWindow)
	k.antigravityAttempt = make(map[string]time.Time)
	k.refreshMu.Unlock()
	label := strings.TrimSpace(selected.AccountSnapshot)
	if label == "" {
		label = strings.TrimSpace(selected.Name)
	}
	return UpstreamAccount{ID: upstreamAccountID(selected), Name: strings.TrimSpace(selected.Name), Account: label, Provider: OAuthChannelLabel(channel), AuthIndex: strings.TrimSpace(selected.AuthIndex), Disabled: disabled}, nil
}

func upstreamAccountID(file cpamp.AuthFile) string {
	return security.SHA256(strings.Join([]string{
		strings.TrimSpace(file.Name), strings.TrimSpace(file.RuntimeID), strings.TrimSpace(file.AuthIndex),
		strings.ToLower(strings.TrimSpace(file.Provider)), strings.TrimSpace(file.AccountID), strings.TrimSpace(file.AccountSnapshot),
	}, "\x00"))
}

// OAuthModelSettings combines CPAMP's selected channel catalog with the global
// OAuth exclusion rules so administrators can see the effective state.
func (k *Keys) OAuthModelSettings(ctx context.Context, channels ...string) ([]OAuthModelSetting, []string, error) {
	channel, err := selectedOAuthChannel(channels)
	if err != nil {
		return nil, nil, err
	}
	value, err := upstreamView(ctx, k, "models:"+channel, func(ctx context.Context) (upstreamModelView, error) {
		models, wildcards, err := k.readOAuthModelSettings(ctx, channel)
		return upstreamModelView{Models: models, Wildcards: wildcards}, err
	}, cloneUpstreamModels)
	return value.Models, value.Wildcards, err
}

func (k *Keys) readOAuthModelSettings(ctx context.Context, channel string) ([]OAuthModelSetting, []string, error) {
	if channel == "cpr" {
		v, e := k.relayView(ctx)
		return v.models, nil, e
	}
	if channel == "agy" {
		return k.agyModelSettings(ctx)
	}
	if IsCompatibleChannel(channel) {
		models, _, err := k.compatibleModelSettings(ctx, channel)
		return models, nil, err
	}
	typed, ok := k.CPAMP.(interface {
		ListOAuthModelDefinitions(context.Context, string) ([]cpamp.OAuthModelDefinition, error)
		ListOAuthExcludedModels(context.Context, string) ([]string, error)
	})
	if !ok {
		return nil, nil, errors.New("CPAMP 客户端不支持 OAuth 模型管理")
	}
	definitions, err := k.upstreamModelDefinitions(ctx, channel)
	if err != nil {
		return nil, nil, err
	}
	rules, err := typed.ListOAuthExcludedModels(ctx, channel)
	if err != nil {
		return nil, nil, err
	}
	models := make([]OAuthModelSetting, 0, len(definitions))
	for _, definition := range definitions {
		matched, wildcard := excludedModelRule(definition.ID, rules)
		models = append(models, OAuthModelSetting{ID: definition.ID, DisplayName: definition.DisplayName, ThinkingLevels: definition.ThinkingLevels, ThinkingMin: definition.ThinkingMin, ThinkingMax: definition.ThinkingMax, ThinkingZeroAllowed: definition.ThinkingZeroAllowed, ThinkingDynamicAllowed: definition.ThinkingDynamicAllowed, Enabled: matched == "", WildcardRule: wildcard})
	}
	sort.SliceStable(models, func(i, j int) bool { return strings.ToLower(models[i].ID) < strings.ToLower(models[j].ID) })
	wildcards := make([]string, 0)
	for _, rule := range rules {
		if strings.Contains(rule, "*") {
			wildcards = append(wildcards, rule)
		}
	}
	return models, wildcards, nil
}

// OAuthModelAliases returns CPA's selected channel mappings and a revision token
// so a stale browser form cannot silently overwrite changes made elsewhere.
func (k *Keys) OAuthModelAliases(ctx context.Context, channels ...string) ([]cpamp.OAuthModelAlias, string, error) {
	channel, err := selectedOAuthChannel(channels)
	if err != nil {
		return nil, "", err
	}
	value, err := upstreamView(ctx, k, "aliases:"+channel, func(ctx context.Context) (upstreamAliasView, error) {
		aliases, revision, err := k.readOAuthModelAliases(ctx, channel)
		return upstreamAliasView{Aliases: aliases, Revision: revision}, err
	}, cloneUpstreamAliases)
	return value.Aliases, value.Revision, err
}

func (k *Keys) readOAuthModelAliases(ctx context.Context, channel string) ([]cpamp.OAuthModelAlias, string, error) {
	if channel == "cpr" {
		v, e := k.relayView(ctx)
		return v.aliases, "", e
	}
	if channel == "agy" {
		return k.agyAliases(ctx)
	}
	if IsCompatibleChannel(channel) {
		_, aliases, err := k.compatibleModelSettings(ctx, channel)
		return aliases, oauthChannelAliasRevision(channel, aliases), err
	}
	typed, ok := k.CPAMP.(interface {
		ListOAuthModelAliases(context.Context, string) ([]cpamp.OAuthModelAlias, error)
	})
	if !ok {
		return nil, "", errors.New("CPAMP 客户端不支持 OAuth 模型别名")
	}
	aliases, err := typed.ListOAuthModelAliases(ctx, channel)
	if err != nil {
		return nil, "", err
	}
	return aliases, oauthChannelAliasRevision(channel, aliases), nil
}

// HiddenModelAliases returns client-visible alias IDs that should not appear
// in model catalogs, across every discovered/configured OAuth channel. An
// alias that is also an enabled real model in any channel stays visible.
func (k *Keys) HiddenModelAliases(ctx context.Context) (map[string]bool, error) {
	return upstreamView(ctx, k, "hidden-aliases", k.readHiddenModelAliases, func(value map[string]bool) map[string]bool {
		result := make(map[string]bool, len(value))
		for id, hidden := range value {
			result[id] = hidden
		}
		return result
	})
}

func (k *Keys) readHiddenModelAliases(ctx context.Context) (map[string]bool, error) {
	channels, err := k.oauthChannels(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("读取模型目录渠道失败：%w", err)
	}
	// Collect all alias candidates before resolving real-name exceptions. A
	// channel without aliases can still supply an enabled real model whose ID
	// is used as an alias elsewhere, so its definitions must also be considered.
	hidden := make(map[string]bool)
	for _, channel := range channels {
		aliases, _, err := k.OAuthModelAliases(ctx, channel)
		if err != nil {
			return nil, fmt.Errorf("读取 %s 模型目录别名失败：%w", OAuthChannelLabel(channel), err)
		}
		for _, alias := range aliases {
			name := strings.TrimSpace(alias.Alias)
			if name != "" && !strings.EqualFold(name, strings.TrimSpace(alias.Name)) {
				hidden[strings.ToLower(name)] = true
			}
		}
	}
	if len(hidden) == 0 {
		return hidden, nil
	}
	for _, channel := range channels {
		models, _, err := k.OAuthModelSettings(ctx, channel)
		if err != nil {
			return nil, fmt.Errorf("读取 %s 模型目录启用状态失败：%w", OAuthChannelLabel(channel), err)
		}
		for _, model := range models {
			if model.Enabled {
				delete(hidden, strings.ToLower(strings.TrimSpace(model.ID)))
			}
		}
	}
	return hidden, nil
}

// VisibleModels applies the same catalog policy to models read through CPAMP
// as the public gateway applies to GET /v1/models.
func (k *Keys) VisibleModels(ctx context.Context, models []cpamp.Model) ([]cpamp.Model, error) {
	if k.Relay.Active() {
		policy, e := k.Store.RelayPolicy(ctx)
		if e != nil {
			return nil, e
		}
		var visible []cpamp.Model
		seen := map[string]bool{}
		for _, m := range models {
			for _, name := range append([]string{m.ID}, policy[strings.ToLower(m.ID)].Aliases...) {
				_, blocked := policy.Resolve(name)
				if blocked || seen[name] {
					continue
				}
				seen[name] = true
				m.ID = name
				visible = append(visible, m)
			}
		}
		return visible, nil
	}
	models = k.RestoreSchedulableModels(ctx, models)
	hidden, err := k.HiddenModelAliases(ctx)
	if err != nil {
		return nil, err
	}
	visible := make([]cpamp.Model, 0, len(models))
	for _, model := range models {
		if !hidden[strings.ToLower(strings.TrimSpace(model.ID))] {
			visible = append(visible, model)
		}
	}
	return visible, nil
}

func oauthAliasRevision(aliases []cpamp.OAuthModelAlias) string {
	canonical := append([]cpamp.OAuthModelAlias(nil), aliases...)
	sort.Slice(canonical, func(i, j int) bool {
		left, right := strings.ToLower(canonical[i].Name), strings.ToLower(canonical[j].Name)
		if left != right {
			return left < right
		}
		return strings.ToLower(canonical[i].Alias) < strings.ToLower(canonical[j].Alias)
	})
	data, _ := json.Marshal(canonical)
	return security.SHA256(string(data))
}

// SetOAuthModelAliases replaces the selected channel's known model mappings while keeping
// mappings for models not in the current static catalog. Fork retains the
// original ID alongside aliases; force-mapping keeps alias responses labelled
// with the client-facing name.
func (k *Keys) SetOAuthModelAliases(ctx context.Context, inputs []OAuthModelAliasInput, revision string, channels ...string) error {
	ctx = cpamp.WithFreshUpstreamReads(ctx)
	k.InvalidateUpstreamReadCache()
	defer k.InvalidateUpstreamReadCache()
	k.presetMu.Lock()
	defer k.presetMu.Unlock()
	if err := k.setOAuthModelAliases(ctx, inputs, revision, true, channels...); err != nil {
		return err
	}
	channel, _ := selectedOAuthChannel(channels)
	if err := k.refreshOAuthRegistrations(ctx, channel); err != nil {
		return fmt.Errorf("设置已保存，但 CPA 注册刷新失败：%w", err)
	}
	return nil
}

func (k *Keys) setOAuthModelAliases(ctx context.Context, inputs []OAuthModelAliasInput, revision string, checkCrossChannel bool, channels ...string) error {
	channel, err := selectedOAuthChannel(channels)
	if err != nil {
		return err
	}
	k.modelConfigMu.Lock()
	defer k.modelConfigMu.Unlock()
	typed, ok := k.CPAMP.(interface {
		ListOAuthModelAliases(context.Context, string) ([]cpamp.OAuthModelAlias, error)
		SetOAuthModelAliases(context.Context, string, []cpamp.OAuthModelAlias) error
	})
	if !ok {
		return errors.New("CPAMP 客户端不支持 OAuth 模型别名")
	}
	models, _, err := k.OAuthModelSettings(ctx, channel)
	if err != nil {
		return err
	}
	if len(models) == 0 {
		return errors.New("该渠道暂无模型定义，不能保存别名")
	}
	current, err := typed.ListOAuthModelAliases(ctx, channel)
	if err != nil {
		return err
	}
	if revision != oauthChannelAliasRevision(channel, current) {
		return errors.New("模型别名已由其他操作修改，请刷新页面后重试")
	}
	known := make(map[string]OAuthModelSetting, len(models))
	activeCount := 0
	for _, model := range models {
		known[strings.ToLower(model.ID)] = model
		if model.Enabled {
			activeCount++
		}
	}
	if len(inputs) != activeCount {
		return errors.New("模型列表已变化，请刷新页面后重试")
	}
	type selection struct {
		aliases      []string
		keepOriginal bool
	}
	selected := make(map[string]selection, len(inputs))
	seen := make(map[string]bool, len(inputs))
	for _, input := range inputs {
		modelID := strings.ToLower(strings.TrimSpace(input.Model))
		model, exists := known[modelID]
		if !exists || !model.Enabled || seen[modelID] {
			return errors.New("模型列表包含未知或重复项，请刷新页面后重试")
		}
		seen[modelID] = true
		if len(input.Aliases) > 4096 {
			return fmt.Errorf("模型 %s 的别名列表过长", model.ID)
		}
		choice := selection{keepOriginal: input.KeepOriginal}
		local := make(map[string]bool)
		for _, part := range strings.FieldsFunc(input.Aliases, func(r rune) bool { return r == ',' || r == '，' }) {
			alias := strings.TrimSpace(part)
			if alias == "" {
				continue
			}
			if len(alias) > 128 || !oauthAliasIDPattern.MatchString(alias) {
				return fmt.Errorf("模型 %s 的别名只能使用英文字母、数字、点、下划线、冒号、斜杠和连字符，最多 128 字符", model.ID)
			}
			aliasID := strings.ToLower(alias)
			if local[aliasID] {
				return fmt.Errorf("模型 %s 的别名 %s 重复", model.ID, alias)
			}
			local[aliasID] = true
			if aliasID == modelID {
				choice.keepOriginal = true
				continue
			}
			choice.aliases = append(choice.aliases, alias)
			if len(choice.aliases) > 32 {
				return fmt.Errorf("模型 %s 最多设置 32 个别名", model.ID)
			}
		}
		if len(choice.aliases) == 0 {
			choice.keepOriginal = true
		}
		selected[modelID] = choice
	}
	next := make([]cpamp.OAuthModelAlias, 0, len(current)+len(inputs))
	for _, existing := range current {
		if _, exists := known[strings.ToLower(strings.TrimSpace(existing.Name))]; exists {
			continue
		}
		next = append(next, existing)
	}
	for _, model := range models {
		if !model.Enabled {
			continue
		}
		choice := selected[strings.ToLower(model.ID)]
		for _, alias := range choice.aliases {
			next = append(next, cpamp.OAuthModelAlias{Name: model.ID, Alias: alias, Fork: choice.keepOriginal, DisplayName: alias, ForceMapping: true})
		}
	}
	if err := validateOAuthAliasNames(models, next); err != nil {
		return err
	}
	if checkCrossChannel {
		if err := k.validateCrossChannelAliases(ctx, channel, models, next); err != nil {
			return err
		}
	}
	if oauthAliasRevision(next) == oauthAliasRevision(current) {
		return nil
	}
	if err := typed.SetOAuthModelAliases(ctx, channel, next); err != nil {
		return err
	}
	confirmed, err := typed.ListOAuthModelAliases(ctx, channel)
	if err != nil {
		return fmt.Errorf("别名已提交，但无法确认结果：%w", err)
	}
	if oauthAliasRevision(confirmed) != oauthAliasRevision(next) {
		return errors.New("CPAMP 未确认模型别名变更，请检查 CPA 当前配置")
	}
	return nil
}

// validateOAuthAliasNames checks only model IDs that CPA can currently expose.
// CPA excludes disabled models before applying OAuth aliases, so their names
// remain available to aliases of enabled models.
func validateOAuthAliasNames(models []OAuthModelSetting, aliases []cpamp.OAuthModelAlias) error {
	known := make(map[string]bool, len(models))
	grouped := make(map[string][]cpamp.OAuthModelAlias, len(aliases))
	for _, model := range models {
		known[strings.ToLower(model.ID)] = true
	}
	for _, entry := range aliases {
		key := strings.ToLower(strings.TrimSpace(entry.Name))
		grouped[key] = append(grouped[key], entry)
	}
	used := make(map[string]string, len(models)+len(aliases))
	claim := func(name, owner string) error {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" {
			return nil
		}
		if previous := used[key]; previous != "" && !strings.EqualFold(previous, owner) {
			return fmt.Errorf("用户侧名称 %s 同时指向 %s 和 %s，请调整别名或原名设置", name, previous, owner)
		}
		used[key] = owner
		return nil
	}
	for _, model := range models {
		if !model.Enabled {
			continue
		}
		entries := grouped[strings.ToLower(model.ID)]
		keepOriginal := true
		for _, entry := range entries {
			if alias := strings.TrimSpace(entry.Alias); alias != "" && !strings.EqualFold(alias, model.ID) {
				keepOriginal = false
				break
			}
		}
		for _, entry := range entries {
			if entry.Fork {
				keepOriginal = true
			}
		}
		if keepOriginal {
			if err := claim(model.ID, model.ID); err != nil {
				return err
			}
		}
		for _, entry := range entries {
			if strings.EqualFold(strings.TrimSpace(entry.Alias), model.ID) {
				continue
			}
			if err := claim(entry.Alias, model.ID); err != nil {
				return err
			}
		}
	}
	for modelID, entries := range grouped {
		if known[modelID] {
			continue
		}
		for _, entry := range entries {
			if err := claim(entry.Alias, entry.Name); err != nil {
				return err
			}
			if entry.Fork {
				if err := claim(entry.Name, entry.Name); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// SetOAuthModelEnabled updates only an exact model rule. Wildcard exclusions
// remain untouched because changing one would alter multiple model switches.
func (k *Keys) SetOAuthModelEnabled(ctx context.Context, modelID string, enabled bool, channels ...string) error {
	ctx = cpamp.WithFreshUpstreamReads(ctx)
	k.InvalidateUpstreamReadCache()
	defer k.InvalidateUpstreamReadCache()
	k.presetMu.Lock()
	defer k.presetMu.Unlock()
	if err := k.setOAuthModelEnabled(ctx, modelID, enabled, true, channels...); err != nil {
		return err
	}
	channel, _ := selectedOAuthChannel(channels)
	if err := k.refreshOAuthRegistrations(ctx, channel); err != nil {
		return fmt.Errorf("设置已保存，但 CPA 注册刷新失败：%w", err)
	}
	return nil
}

func (k *Keys) setOAuthModelEnabled(ctx context.Context, modelID string, enabled, checkCrossChannel bool, channels ...string) error {
	channel, err := selectedOAuthChannel(channels)
	if err != nil {
		return err
	}
	k.modelConfigMu.Lock()
	defer k.modelConfigMu.Unlock()
	typed, ok := k.CPAMP.(interface {
		ListOAuthModelDefinitions(context.Context, string) ([]cpamp.OAuthModelDefinition, error)
		ListOAuthExcludedModels(context.Context, string) ([]string, error)
		ListOAuthModelAliases(context.Context, string) ([]cpamp.OAuthModelAlias, error)
		SetOAuthExcludedModels(context.Context, string, []string) error
		SetOAuthModelAliases(context.Context, string, []cpamp.OAuthModelAlias) error
	})
	if !ok {
		return errors.New("CPAMP 客户端不支持 OAuth 模型管理")
	}
	modelID = strings.TrimSpace(modelID)
	definitions, err := k.upstreamModelDefinitions(ctx, channel)
	if err != nil {
		return err
	}
	canonical := ""
	for _, definition := range definitions {
		if strings.EqualFold(strings.TrimSpace(definition.ID), modelID) {
			canonical = strings.TrimSpace(definition.ID)
			break
		}
	}
	if canonical == "" {
		return errors.New("OAuth 模型不存在或模型定义已变化，请刷新后重试")
	}
	rules, err := typed.ListOAuthExcludedModels(ctx, channel)
	if err != nil {
		return err
	}
	aliases, err := typed.ListOAuthModelAliases(ctx, channel)
	if err != nil {
		return err
	}
	matched, wildcard := excludedModelRule(canonical, rules)
	if enabled && wildcard != "" {
		return fmt.Errorf("该模型由通配规则 %q 禁用，请在 CPAMP 中调整该规则", wildcard)
	}
	if enabled {
		settings := make([]OAuthModelSetting, 0, len(definitions))
		for _, definition := range definitions {
			id := strings.TrimSpace(definition.ID)
			if id == "" {
				continue
			}
			excluded, _ := excludedModelRule(id, rules)
			settings = append(settings, OAuthModelSetting{ID: id, Enabled: excluded == "" || strings.EqualFold(id, canonical)})
		}
		if err := validateOAuthAliasNames(settings, aliases); err != nil {
			return fmt.Errorf("无法启用模型：%w", err)
		}
		if checkCrossChannel {
			if err := k.validateCrossChannelAliases(ctx, channel, settings, aliases); err != nil {
				return fmt.Errorf("无法启用模型：%w", err)
			}
		}
	}
	next := make([]string, 0, len(rules)+1)
	for _, rule := range rules {
		if strings.EqualFold(strings.TrimSpace(rule), canonical) {
			continue
		}
		next = append(next, rule)
	}
	if !enabled && matched == "" {
		next = append(next, canonical)
	}
	if (enabled && matched != "") || (!enabled && matched == "") {
		if err := typed.SetOAuthExcludedModels(ctx, channel, next); err != nil {
			return err
		}
	}
	confirmed, err := typed.ListOAuthExcludedModels(ctx, channel)
	if err != nil {
		return err
	}
	confirmedRule, _ := excludedModelRule(canonical, confirmed)
	if (enabled && confirmedRule != "") || (!enabled && confirmedRule == "") {
		return errors.New("CPAMP 未确认 OAuth 模型状态变更")
	}
	if !enabled {
		nextAliases := make([]cpamp.OAuthModelAlias, 0, len(aliases))
		for _, alias := range aliases {
			if !strings.EqualFold(strings.TrimSpace(alias.Name), canonical) {
				nextAliases = append(nextAliases, alias)
			}
		}
		aliasesChanged := oauthAliasRevision(nextAliases) != oauthAliasRevision(aliases)
		if aliasesChanged {
			if err := typed.SetOAuthModelAliases(ctx, channel, nextAliases); err != nil {
				if rollbackErr := typed.SetOAuthExcludedModels(ctx, channel, rules); rollbackErr != nil {
					return fmt.Errorf("删除模型别名失败：%v；恢复模型状态也失败：%w", err, rollbackErr)
				}
				return fmt.Errorf("删除模型别名失败，模型停用已撤销：%w", err)
			}
			confirmedAliases, err := typed.ListOAuthModelAliases(ctx, channel)
			if err != nil || oauthAliasRevision(confirmedAliases) != oauthAliasRevision(nextAliases) {
				aliasErr := err
				if aliasErr == nil {
					aliasErr = errors.New("CPAMP 未确认模型别名已删除")
				}
				aliasRollbackErr := typed.SetOAuthModelAliases(ctx, channel, aliases)
				statusRollbackErr := typed.SetOAuthExcludedModels(ctx, channel, rules)
				if aliasRollbackErr != nil || statusRollbackErr != nil {
					return fmt.Errorf("%v；恢复别名失败：%v；恢复模型状态失败：%v", aliasErr, aliasRollbackErr, statusRollbackErr)
				}
				return fmt.Errorf("%v，模型停用已撤销", aliasErr)
			}
		}
		if err := k.removeChannelReasoningCap(ctx, channel, canonical); err != nil {
			var aliasRollbackErr error
			if aliasesChanged {
				aliasRollbackErr = typed.SetOAuthModelAliases(ctx, channel, aliases)
			}
			statusRollbackErr := typed.SetOAuthExcludedModels(ctx, channel, rules)
			if aliasRollbackErr != nil || statusRollbackErr != nil {
				return fmt.Errorf("删除思考强度上限失败：%v；恢复别名失败：%v；恢复模型状态失败：%v", err, aliasRollbackErr, statusRollbackErr)
			}
			return fmt.Errorf("删除思考强度上限失败，模型停用已撤销：%w", err)
		}
	}
	return nil
}

func excludedModelRule(model string, rules []string) (matched, wildcard string) {
	for _, rule := range rules {
		rule = strings.TrimSpace(rule)
		if rule == "" {
			continue
		}
		if strings.EqualFold(rule, model) {
			matched = rule
			continue
		}
		if strings.Contains(rule, "*") && wildcardModelMatch(rule, model) {
			return rule, rule
		}
	}
	return matched, ""
}

func wildcardModelMatch(pattern, value string) bool {
	pattern, value = strings.ToLower(pattern), strings.ToLower(value)
	p, v, star, checkpoint := 0, 0, -1, 0
	for v < len(value) {
		if p < len(pattern) && pattern[p] == value[v] {
			p++
			v++
			continue
		}
		if p < len(pattern) && pattern[p] == '*' {
			star, checkpoint = p, v
			p++
			continue
		}
		if star >= 0 {
			p = star + 1
			checkpoint++
			v = checkpoint
			continue
		}
		return false
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// UpstreamQuota returns the shared Codex account-pool quota windows without
// exposing auth-file names, account labels, or provider credentials.
func (k *Keys) UpstreamQuota(ctx context.Context) (UpstreamQuotaPool, error) {
	if k.Relay.Active() {
		return k.relayQuota(ctx)
	}
	if value, ok := k.cachedQuota(); ok {
		return value, nil
	}
	typed, ok := k.CPAMP.(interface {
		ListAuthFiles(context.Context) ([]cpamp.AuthFile, error)
		FetchCodexQuota(context.Context, cpamp.AuthFile, time.Time) ([]cpamp.CodexQuotaWindow, error)
	})
	if !ok {
		return UpstreamQuotaPool{}, errors.New("CPAMP 客户端不支持实时额度查询")
	}
	files, err := k.upstreamAuthFiles(ctx)
	if err != nil {
		return UpstreamQuotaPool{}, err
	}
	pool := UpstreamQuotaPool{Provider: "Codex"}
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		provider := strings.ToLower(strings.TrimSpace(file.Provider))
		if provider != "codex" || file.Disabled || strings.TrimSpace(file.Name) == "" {
			continue
		}
		rowKey := strings.TrimSpace(file.Name) + "\x00" + strings.TrimSpace(file.AuthIndex)
		if _, exists := seen[rowKey]; exists {
			continue
		}
		seen[rowKey] = struct{}{}
		pool.TotalAccounts++
		if len(seen) == 200 {
			break
		}
	}
	if len(seen) == 0 {
		k.putQuota(pool)
		return pool, nil
	}
	now := k.Now()
	k.refreshCurrentCodexQuota(ctx, typed, files, now)
	items := k.currentRefreshedQuota(now)
	if len(items) == 0 {
		return pool, errors.New("无法从 CPAMP 获取当前额度")
	}
	pool = summarizeQuota(pool, items, seen, now)
	k.putQuota(pool)
	return pool, nil
}

func summarizeQuota(pool UpstreamQuotaPool, items []directQuotaItem, seen map[string]struct{}, now time.Time) UpstreamQuotaPool {
	type quotaAccumulator struct {
		group          UpstreamQuotaGroup
		remainingTotal float64
	}
	groups := make(map[string]*quotaAccumulator)
	knownAccounts := make(map[string]struct{}, len(items))
	for _, item := range items {
		if _, exists := seen[item.RowKey]; !exists {
			continue
		}
		windows := currentQuotaWindows(item.Windows, now)
		if len(windows) == 0 {
			continue
		}
		knownAccounts[item.RowKey] = struct{}{}
		accountUsable := !item.Unavailable
		for _, selected := range windows {
			if quotaRemaining(selected.Window) <= 0 {
				accountUsable = false
				break
			}
		}
		for _, selected := range windows {
			window, period := selected.Window, selected.Period
			plan := strings.ToLower(strings.TrimSpace(window.PlanType))
			if plan == "" {
				plan = "unknown"
			}
			key := plan + "\x00" + period
			acc := groups[key]
			if acc == nil {
				acc = &quotaAccumulator{group: UpstreamQuotaGroup{PlanType: plan, Period: period}}
				groups[key] = acc
			}
			remaining := quotaWindowEffectiveRemaining(period, window, windows)
			acc.group.KnownAccounts++
			acc.remainingTotal += remaining
			if remaining > 0 && !item.Unavailable {
				acc.group.AvailableAccounts++
			}
			if reset := quotaWindowEffectiveReset(period, window, windows, now); !reset.IsZero() {
				if acc.group.NextResetAt.IsZero() || reset.Before(acc.group.NextResetAt) {
					acc.group.NextResetAt = reset
				}
			}
			observed := time.UnixMilli(window.ObservedAtMS).UTC()
			if window.ObservedAtMS > 0 && (acc.group.ObservedAt.IsZero() || observed.After(acc.group.ObservedAt)) {
				acc.group.ObservedAt = observed
			}
		}
		if accountUsable {
			pool.UsableAccounts++
		}
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		acc := groups[key]
		if acc.group.KnownAccounts > 0 {
			acc.group.RemainingPercent = int(math.Round(acc.remainingTotal / float64(acc.group.KnownAccounts)))
		}
		acc.group.Estimated = acc.group.KnownAccounts > 1
		pool.Groups = append(pool.Groups, acc.group)
	}
	pool.UnknownCount = pool.TotalAccounts - len(knownAccounts)
	if pool.UnknownCount < 0 {
		pool.UnknownCount = 0
	}
	return pool
}

func quotaWindowEffectiveRemaining(period string, window cpamp.CodexQuotaWindow, windows []quotaWindowSelection) float64 {
	remaining := quotaRemaining(window)
	if period != "five_hour" {
		return remaining
	}
	for _, selected := range windows {
		if (selected.Period == "weekly" || selected.Period == "monthly") && quotaRemaining(selected.Window) <= 0 {
			return 0
		}
	}
	return remaining
}

func quotaWindowEffectiveReset(period string, window cpamp.CodexQuotaWindow, windows []quotaWindowSelection, now time.Time) time.Time {
	reset := futureQuotaReset(window, now)
	if period != "five_hour" {
		return reset
	}
	for _, selected := range windows {
		if selected.Period != "weekly" && selected.Period != "monthly" {
			continue
		}
		if quotaRemaining(selected.Window) > 0 {
			continue
		}
		longReset := futureQuotaReset(selected.Window, now)
		if longReset.After(reset) {
			reset = longReset
		}
	}
	return reset
}

func futureQuotaReset(window cpamp.CodexQuotaWindow, now time.Time) time.Time {
	if window.CycleEndMS == nil {
		return time.Time{}
	}
	reset := time.UnixMilli(*window.CycleEndMS).UTC()
	if !reset.After(now) {
		return time.Time{}
	}
	return reset
}

type quotaWindowSelection struct {
	Window cpamp.CodexQuotaWindow
	Period string
}

func currentQuotaWindows(windows []cpamp.CodexQuotaWindow, _ time.Time) []quotaWindowSelection {
	selected := make(map[string]cpamp.CodexQuotaWindow, 3)
	for _, window := range windows {
		scope := strings.ToLower(strings.TrimSpace(window.ModelScopeKind))
		availability := strings.ToLower(strings.TrimSpace(window.Availability))
		period := quotaWindowPeriod(window)
		if period == "" || (scope != "" && scope != "all") || availability == "inactive" || availability == "pending_absent" {
			continue
		}
		if window.UsedPercent == nil && window.RemainingPercent == nil {
			continue
		}
		current, ok := selected[period]
		if !ok || window.ObservedAtMS > current.ObservedAtMS {
			selected[period] = window
		}
	}
	periods := []string{"five_hour", "weekly", "monthly"}
	result := make([]quotaWindowSelection, 0, len(selected))
	for _, period := range periods {
		if window, ok := selected[period]; ok {
			result = append(result, quotaWindowSelection{Window: window, Period: period})
		}
	}
	return result
}

func quotaWindowPeriod(window cpamp.CodexQuotaWindow) string {
	kind := strings.ToLower(strings.TrimSpace(window.WindowKind + " " + window.ProviderWindowID))
	kind = strings.NewReplacer("-", "_", " ", "_").Replace(kind)
	switch {
	case strings.Contains(kind, "five_hour"), strings.Contains(kind, "5h"), strings.Contains(kind, "primary"):
		return "five_hour"
	case strings.Contains(kind, "week"):
		return "weekly"
	case strings.Contains(kind, "month"):
		return "monthly"
	default:
		return ""
	}
}

func quotaRemaining(window cpamp.CodexQuotaWindow) float64 {
	value := float64(0)
	if window.RemainingPercent != nil {
		value = *window.RemainingPercent
	} else if window.UsedPercent != nil {
		value = 100 - *window.UsedPercent
	}
	if value < 0 {
		return 0
	}
	if value > 100 {
		return 100
	}
	return value
}

func (k *Keys) putCache(key string, value cpamp.AnalyticsResponse) {
	k.cacheMu.Lock()
	defer k.cacheMu.Unlock()
	k.putCacheLocked(key, value, usageScope{})
}

func (k *Keys) putCacheLocked(key string, value cpamp.AnalyticsResponse, scope usageScope) {
	if k.CacheTTL <= 0 {
		return
	}
	if k.cache == nil {
		k.cache = make(map[string]analyticsCache)
	}
	if len(k.cache) > 500 {
		k.cache = make(map[string]analyticsCache)
	}
	expiresAt := k.Now().Add(k.CacheTTL)
	if value.SourceExpiresAtMS > 0 {
		if due := time.UnixMilli(value.SourceExpiresAtMS); due.Before(expiresAt) {
			expiresAt = due
		}
	}
	if value.ModelStatsReconcileAtMS > 0 {
		if due := time.UnixMilli(value.ModelStatsReconcileAtMS); due.Before(expiresAt) {
			expiresAt = due
		}
	}
	if value.TimingStats != nil && value.TimingStats.ReconcileAtMS > 0 {
		if due := time.UnixMilli(value.TimingStats.ReconcileAtMS); due.Before(expiresAt) {
			expiresAt = due
		}
	}
	if value.RequestLogData != nil && value.RequestLogData.ReconcileAtMS > 0 {
		if due := time.UnixMilli(value.RequestLogData.ReconcileAtMS); due.Before(expiresAt) {
			expiresAt = due
		}
	}
	k.cache[key] = analyticsCache{value: value, expiresAt: expiresAt, scope: scope}
}

func (k *Keys) cachedQuota() (UpstreamQuotaPool, bool) {
	if k.CacheTTL <= 0 {
		return UpstreamQuotaPool{}, false
	}
	k.cacheMu.Lock()
	defer k.cacheMu.Unlock()
	if k.quota.expiresAt.IsZero() || k.Now().After(k.quota.expiresAt) {
		k.quota = quotaPoolCache{}
		return UpstreamQuotaPool{}, false
	}
	return k.quota.value, true
}

func (k *Keys) putQuota(value UpstreamQuotaPool) {
	if k.CacheTTL <= 0 {
		return
	}
	k.cacheMu.Lock()
	defer k.cacheMu.Unlock()
	k.quota = quotaPoolCache{value: value, expiresAt: k.Now().Add(k.CacheTTL)}
}

func (k *Keys) hashesForUser(ctx context.Context, userID string) ([]string, error) {
	keys, err := k.Store.ListKeysByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(keys))
	for _, v := range keys {
		out = append(out, v.Hash)
	}
	sort.Strings(out)
	return out, nil
}

func (k *Keys) Models(ctx context.Context) ([]cpamp.Model, error) {
	if k.Relay.Active() {
		key, err := k.relayExampleKey(ctx)
		if err != nil {
			return nil, err
		}
		result, err := k.Relay.Models(ctx, key)
		if err != nil {
			return nil, err
		}
		return k.VisibleModels(ctx, result.Data)
	}
	raw, err := k.CPAMP.ListAPIKeys(ctx)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, errors.New("CPA 中没有可用于查询模型的 API Key")
	}
	_, ok := k.CPAMP.(interface {
		ListModelsWithAPIKey(context.Context, string) (cpamp.ModelListResponse, error)
	})
	if !ok {
		return nil, errors.New("CPAMP 客户端不支持模型查询")
	}
	result, err := k.modelsWithAPIKey(ctx, raw[0])
	if err != nil {
		return nil, err
	}
	return k.VisibleModels(ctx, result.Data)
}

// ReconcileStatus records the last completed check, including background checks.
type ReconcileStatus struct {
	Difference string
	CheckedAt  time.Time
	Retrying   bool
}

func (k *Keys) LastReconcileStatus() ReconcileStatus {
	k.reconcileStatusMu.RLock()
	defer k.reconcileStatusMu.RUnlock()
	return k.reconcileStatus
}

func (k *Keys) Reconcile(ctx context.Context) (resultErr error) {
	k.reconcileMu.Lock()
	defer k.reconcileMu.Unlock()
	var difference string
	defer func() {
		k.reconcileStatusMu.Lock()
		k.reconcileStatus = ReconcileStatus{CheckedAt: k.Now().UTC(), Retrying: resultErr != nil, Difference: difference}
		k.reconcileStatusMu.Unlock()
	}()
	k.routeMu.Lock()
	locked := true
	defer func() {
		if locked {
			k.routeMu.Unlock()
		}
	}()
	pending, err := k.Store.PendingKeys(ctx)
	if err != nil {
		return err
	}
	waitingCPA := make(map[string]bool)
	if len(pending) > 0 {
		difference = fmt.Sprintf("有 %d 条 Key 变更待手动同步", len(pending))
		for _, key := range pending {
			if key.Target == "cpa" {
				waitingCPA[key.Hash] = true
			}
		}
	}
	backends, err := k.keyBackends(ctx)
	if err != nil {
		return err
	}
	if backends.pending != "" {
		if (backends.pending == "cpr") == k.Relay.Active() {
			return errors.New("当前后端的 Key 无法读取")
		}
		if difference == "" {
			difference = strings.ToUpper(backends.pending) + " 暂不可用，仅核对当前后端"
		}
	}
	if !backends.cpa {
		// CPR supplies its own last-seen times. Missing CPA data must never
		// be interpreted as an upstream revocation.
		return k.verifyRelayInventory(ctx, backends, false, false)
	}
	active, err := k.Store.ActiveKeys(ctx)
	if err != nil {
		return err
	}
	activeByHash := make(map[string]domain.APIKey, len(active))
	activeHashes := make([]string, 0, len(active))
	for _, v := range active {
		if _, ok := backends.raw[v.Hash]; !ok && !waitingCPA[v.Hash] {
			_ = k.Store.SetKeyStatus(ctx, v.Hash, "external_revoked")
			_ = k.CPAMP.DeleteAlias(ctx, v.Hash)
			_ = k.Store.DeleteModelTestResults(ctx, v.UserID)
			continue
		}
		activeByHash[v.Hash] = v
		activeHashes = append(activeHashes, v.Hash)
	}
	if backends.cpr {
		// Verify both inventories without re-enabling or recreating externally revoked keys.
		relayErr := k.verifyRelayInventory(ctx, backends, false, false)
		var drift *relayKeyDrift
		if difference == "" && errors.As(relayErr, &drift) {
			difference = drift.Error()
		}
		defer func() {
			if resultErr == nil {
				resultErr = relayErr
			}
		}()
	}
	locked = false
	k.routeMu.Unlock()
	if len(activeHashes) == 0 {
		k.lastSeenSyncAt = k.Now().UTC()
		return nil
	}
	now := k.Now().UTC()
	from := k.lastSeenSyncAt
	if from.IsZero() {
		from = now
		for _, key := range activeByHash {
			if !key.IssuedAt.IsZero() && key.IssuedAt.Before(from) {
				from = key.IssuedAt.UTC()
			}
		}
	} else {
		// Keep a small overlap so delayed CPAMP ingestion cannot leave a gap.
		from = from.Add(-15 * time.Minute)
	}
	if !from.Before(now) || from.UnixMilli() >= now.UnixMilli() {
		from = now.Add(-24 * time.Hour)
	}
	usage, err := k.queryUsageAnalytics(ctx, cpamp.AnalyticsRequest{
		FromMS:   from.UnixMilli(),
		ToMS:     now.UnixMilli(),
		NowMS:    now.UnixMilli(),
		TimeZone: "Asia/Shanghai",
		Filters:  cpamp.AnalyticsFilters{APIKeyHashes: activeHashes},
		Include:  cpamp.AnalyticsInclude{APIKeyStats: true},
	}, true)
	if err != nil {
		return fmt.Errorf("sync API key last used time: %w", err)
	}
	for _, stat := range withAGYUsage(usage).APIKeyStats {
		key, ok := activeByHash[strings.ToLower(strings.TrimSpace(stat.APIKeyHash))]
		if !ok || stat.LastSeenMS <= 0 {
			continue
		}
		lastSeen := time.UnixMilli(stat.LastSeenMS).UTC()
		if !key.LastSeenAt.IsZero() && !lastSeen.After(key.LastSeenAt) {
			continue
		}
		if err := k.Store.SetKeyLastSeen(ctx, key.Hash, lastSeen); err != nil {
			return fmt.Errorf("save API key last used time: %w", err)
		}
	}
	k.lastSeenSyncAt = now
	return nil
}

func (k *Keys) ProcessJobs(ctx context.Context, retry time.Duration) error {
	jobs, err := k.Store.DueJobs(ctx, 50)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		user, e := k.Store.UserByID(ctx, job.UserID)
		if e != nil {
			_ = k.Store.DeleteJob(ctx, job.ID)
			continue
		}
		expected := ""
		if job.Action == "revoke" {
			expected = job.KeyHash
		}
		pending, e := k.revokeKey(ctx, user, expected)
		if e != nil || pending {
			msg := "撤销尚未确认"
			if e != nil {
				msg = e.Error()
			}
			_ = k.Store.RetryJob(ctx, job.ID, k.Now().Add(retry), msg)
			continue
		}
		if job.Action == "delete" {
			anon := "已删除用户-" + security.ShortID(user.ID)
			e = k.Store.AnonymizeUser(ctx, user.ID, anon)
		} else if job.Action == "revoke" {
			e = nil
		} else {
			e = k.Store.SetUserStatus(ctx, user.ID, domain.StatusSuspended, user.SuspensionReason)
		}
		if e == nil {
			_ = k.Store.DeleteJob(ctx, job.ID)
		} else {
			_ = k.Store.RetryJob(ctx, job.ID, k.Now().Add(retry), e.Error())
		}
	}
	return nil
}
