// Package cpr provides the small, server-side adapter used to integrate
// codex-proxy-rs with the existing CPA portal.
package cpr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"cliproxy-portal/internal/cpamp"
)

const maxResponseSize = 32 << 20

type Config struct {
	BaseURL    string
	AdminKey   string
	HTTPClient *http.Client
	Timeout    time.Duration
}

type Client struct {
	baseURL    *url.URL
	adminKey   string
	httpClient *http.Client
	timeout    time.Duration
}

func New(cfg Config) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("cpr base URL is required")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("cpr base URL must be a plain HTTP(S) URL")
	}
	key := strings.TrimSpace(cfg.AdminKey)
	if key == "" {
		return nil, errors.New("cpr admin API key is required")
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{}
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	return &Client{baseURL: u, adminKey: key, httpClient: cfg.HTTPClient, timeout: cfg.Timeout}, nil
}

type envelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (c *Client) request(ctx context.Context, method, path string, query url.Values, payload any, out any) error {
	if c == nil || c.baseURL == nil {
		return errors.New("cpr client is not configured")
	}
	u := *c.baseURL
	u.Path = strings.TrimRight(c.baseURL.Path, "/") + path
	u.RawQuery = query.Encode()
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", c.adminKey)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	tctx, cancel := context.WithTimeout(req.Context(), c.timeout)
	defer cancel()
	req = req.WithContext(tctx)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("cpr request failed: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return fmt.Errorf("cpr response read failed: %w", err)
	}
	if len(data) > maxResponseSize {
		return errors.New("cpr response too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("cpr request failed with HTTP %d", resp.StatusCode)
	}
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("cpr response decode failed: %w", err)
	}
	if env.Code != 0 && env.Code != 200 {
		if env.Message == "" {
			env.Message = "API error"
		}
		return fmt.Errorf("cpr API error %d: %s", env.Code, env.Message)
	}
	if out == nil || len(env.Data) == 0 || string(env.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("cpr data decode failed: %w", err)
	}
	return nil
}

type ClientKey struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Label             string   `json:"label"`
	Prefix            string   `json:"prefix"`
	Enabled           bool     `json:"enabled"`
	MaxConcurrency    int      `json:"maxConcurrency"`
	RequestsPerMinute int      `json:"requestsPerMinute"`
	DailyLimitUSD     string   `json:"dailyLimitUsd"`
	WeeklyLimitUSD    string   `json:"weeklyLimitUsd"`
	CreatedAt         string   `json:"createdAt"`
	LastUsedAt        string   `json:"lastUsedAt"`
	DailyUsedUSD      string   `json:"dailyUsedUsd"`
	WeeklyUsedUSD     string   `json:"weeklyUsedUsd"`
	ProviderKinds     []string `json:"providerKinds"`
}

type ClientKeyPage struct {
	Items      []ClientKey `json:"items"`
	NextCursor string      `json:"nextCursor"`
	Total      int         `json:"total"`
}

type clientKeyReveal struct {
	PlaintextKey string `json:"plaintextKey"`
}

func (c *Client) RevealClientKey(ctx context.Context, id string) (string, error) {
	var revealed clientKeyReveal
	err := c.request(ctx, http.MethodGet, "/api/admin/client-keys/reveal", url.Values{"id": []string{id}}, nil, &revealed)
	return revealed.PlaintextKey, err
}

func (c *Client) ListClientKeys(ctx context.Context) (ClientKeyPage, error) {
	var page ClientKeyPage
	q := url.Values{"limit": []string{"1000"}}
	err := c.request(ctx, http.MethodGet, "/api/admin/client-keys", q, nil, &page)
	return page, err
}

type ClientKeyWrite struct {
	ID                              string         `json:"id,omitempty"`
	CustomKey                       string         `json:"customKey,omitempty"`
	Name                            string         `json:"name"`
	Label                           string         `json:"label"`
	GroupIDs                        []string       `json:"groupIds"`
	MaxConcurrency                  int            `json:"maxConcurrency"`
	RequestsPerMinute               int            `json:"requestsPerMinute"`
	DailyLimitUSD                   string         `json:"dailyLimitUsd"`
	WeeklyLimitUSD                  string         `json:"weeklyLimitUsd"`
	PeerSharing                     map[string]any `json:"peerSharing"`
	ProviderRequestProfileOverrides map[string]any `json:"providerRequestProfileOverrides"`
}

// RuntimeSettings is the complete CPR gateway settings document. CPR replaces
// this document atomically, so callers must read it before changing one of the
// portal-managed sections. Raw deliberately keeps fields unknown to the portal
// intact across an update.
type RuntimeSettings struct {
	Raw                     map[string]any
	ConfigRevision          string
	RotationStrategy        string
	ModelMappings           map[string]string
	ProviderRequestProfiles map[string]map[string]any
}

func (c *Client) GetRuntimeSettings(ctx context.Context) (RuntimeSettings, error) {
	var raw map[string]any
	if err := c.request(ctx, http.MethodGet, "/api/admin/settings", nil, nil, &raw); err != nil {
		return RuntimeSettings{}, err
	}
	return decodeRuntimeSettings(raw), nil
}

func (c *Client) UpdateRuntimeSettings(ctx context.Context, settings RuntimeSettings) error {
	if settings.Raw == nil {
		return errors.New("cpr runtime settings are empty")
	}
	return c.request(ctx, http.MethodPost, "/api/admin/settings/update", nil, settings.Raw, nil)
}

func decodeRuntimeSettings(raw map[string]any) RuntimeSettings {
	settings := RuntimeSettings{Raw: raw, ModelMappings: map[string]string{}, ProviderRequestProfiles: map[string]map[string]any{}}
	settings.ConfigRevision = jsonString(raw["configRevision"])
	settings.RotationStrategy = jsonString(raw["rotationStrategy"])
	if values, ok := raw["modelMappings"].(map[string]any); ok {
		for key, value := range values {
			if mapped := strings.TrimSpace(jsonString(value)); mapped != "" {
				settings.ModelMappings[key] = mapped
			}
		}
	}
	if values, ok := raw["providerRequestProfiles"].(map[string]any); ok {
		for provider, value := range values {
			if profile, ok := value.(map[string]any); ok {
				settings.ProviderRequestProfiles[provider] = profile
			}
		}
	}
	return settings
}

func (s *RuntimeSettings) SetModelMappings(values map[string]string) {
	if s == nil {
		return
	}
	if s.Raw == nil {
		s.Raw = map[string]any{}
	}
	mappings := make(map[string]any, len(values))
	for key, value := range values {
		mappings[key] = value
	}
	s.Raw["modelMappings"] = mappings
	s.ModelMappings = values
}

func (s *RuntimeSettings) SetProviderRequestProfiles(values map[string]map[string]any) {
	if s == nil {
		return
	}
	if s.Raw == nil {
		s.Raw = map[string]any{}
	}
	profiles := make(map[string]any, len(values))
	for provider, profile := range values {
		profiles[provider] = profile
	}
	s.Raw["providerRequestProfiles"] = profiles
	s.ProviderRequestProfiles = values
}

func (c *Client) CreateClientKey(ctx context.Context, key, name string) error {
	p := ClientKeyWrite{CustomKey: key, Name: name, Label: "CPA 门户", GroupIDs: []string{}, PeerSharing: map[string]any{"enabled": false, "sharePool": false, "shareQuota": false, "sharePlans": false}, ProviderRequestProfileOverrides: map[string]any{}}
	return c.request(ctx, http.MethodPost, "/api/admin/client-keys/create", nil, p, nil)
}

func (c *Client) UpdateClientKey(ctx context.Context, key ClientKeyWrite) error {
	return c.request(ctx, http.MethodPost, "/api/admin/client-keys/update", nil, key, nil)
}

func (c *Client) DeleteClientKey(ctx context.Context, id string) error {
	return c.request(ctx, http.MethodPost, "/api/admin/client-keys/delete", nil, map[string]string{"id": id}, nil)
}
func (c *Client) RemoveClientKeyBySecret(ctx context.Context, secret string) error {
	page, err := c.ListClientKeys(ctx)
	if err != nil {
		return err
	}
	hash := hashKey(secret)
	for _, key := range page.Items {
		revealed, err := c.RevealClientKey(ctx, key.ID)
		if err != nil {
			continue
		}
		if hashKey(revealed) == hash {
			return c.DeleteClientKey(ctx, key.ID)
		}
	}
	return nil
}
func (c *Client) SetClientKeyEnabled(ctx context.Context, id string, enabled bool) error {
	action := "disable"
	if enabled {
		action = "enable"
	}
	return c.request(ctx, http.MethodPost, "/api/admin/client-keys/"+action, nil, map[string]string{"id": id}, nil)
}

type AccountPage struct {
	Items []Account `json:"items"`
	Page  struct {
		Total int `json:"total"`
	} `json:"page"`
}

type Account struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	Provider  string       `json:"provider"`
	Email     string       `json:"email"`
	AccountID string       `json:"accountId"`
	Status    string       `json:"status"`
	Enabled   bool         `json:"enabled"`
	PlanType  string       `json:"planTypeDisplay"`
	UpdatedAt string       `json:"updatedAt"`
	Quota     AccountQuota `json:"quota"`
}
type AccountQuota struct {
	RefreshedAt string               `json:"refreshedAt"`
	Windows     []AccountQuotaWindow `json:"windows"`
}
type AccountQuotaWindow struct {
	Key              string   `json:"key"`
	Group            string   `json:"group"`
	Label            string   `json:"labelDisplay"`
	WindowLabel      string   `json:"windowLabelDisplay"`
	UsedPercent      *float64 `json:"usedPercent"`
	RemainingPercent *float64 `json:"remainingPercent"`
	ResetAt          string   `json:"resetAt"`
	ResetAtDisplay   string   `json:"resetAtDisplay"`
	LimitReached     bool     `json:"limitReached"`
}

func (c *Client) ListAccounts(ctx context.Context) (AccountPage, error) {
	var page AccountPage
	q := url.Values{"page": []string{"1"}, "pageSize": []string{"1000"}}
	err := c.request(ctx, http.MethodGet, "/api/admin/accounts", q, nil, &page)
	return page, err
}
func (c *Client) SetAccountEnabled(ctx context.Context, id string, enabled bool) error {
	return c.request(ctx, http.MethodPost, "/api/admin/accounts/batch-update", nil, map[string]any{"accountIds": []string{id}, "enabled": enabled}, nil)
}
func (c *Client) RefreshAccountQuota(ctx context.Context, id string) (Account, error) {
	var out struct {
		Account Account `json:"account"`
	}
	err := c.request(ctx, http.MethodPost, "/api/admin/accounts/quota/refresh", nil, map[string]string{"accountId": id}, &out)
	return out.Account, err
}

type UsageRecord struct {
	ID                   string `json:"id"`
	Provider             string `json:"provider"`
	AccountID            string `json:"accountId"`
	AccountEmail         string `json:"accountEmail"`
	Route                string `json:"route"`
	Model                string `json:"model"`
	RequestedModel       string `json:"requestedModel"`
	StatusCode           *int   `json:"statusCode"`
	ClientStatusCode     *int   `json:"clientStatusCode"`
	UpstreamStatusCode   *int   `json:"upstreamStatusCode"`
	ClientTransport      string `json:"clientTransport"`
	ReasoningEffort      string `json:"reasoningEffort"`
	InputTokens          *int64 `json:"inputTokens"`
	OutputTokens         *int64 `json:"outputTokens"`
	TotalTokens          *int64 `json:"totalTokens"`
	LatencyMS            *int64 `json:"latencyMs"`
	Message              string `json:"message"`
	LogicalOutcome       string `json:"logicalOutcome"`
	ErrorMessage         string `json:"errorMessage"`
	UpstreamErrorMessage string `json:"upstreamErrorMessage"`
	CreatedAt            string `json:"createdAt"`
	UserAgent            string `json:"userAgent"`
}
type UsagePage struct {
	Items       []UsageRecord `json:"items"`
	CurrentPage int           `json:"currentPage"`
	PageSize    int           `json:"pageSize"`
	Total       int64         `json:"total"`
}

func (c *Client) ListUsage(ctx context.Context, from, to time.Time, page, pageSize int) (UsagePage, error) {
	var out UsagePage
	q := url.Values{"startTime": []string{from.UTC().Format(time.RFC3339)}, "endTime": []string{to.UTC().Format(time.RFC3339)}, "currentPage": []string{strconv.Itoa(page)}, "pageSize": []string{strconv.Itoa(pageSize)}}
	err := c.request(ctx, http.MethodGet, "/api/admin/usage/records", q, nil, &out)
	return out, err
}

func (c *Client) UsageEvents(ctx context.Context, from, to time.Time, limit int) (cpamp.EventsResponse, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	page, err := c.ListUsage(ctx, from, to, 1, limit)
	if err != nil {
		return cpamp.EventsResponse{}, err
	}
	out := cpamp.EventsResponse{TotalCount: page.Total}
	for _, item := range page.Items {
		row := cpamp.EventRow{RequestID: item.ID, TimestampMS: parseTimeMS(item.CreatedAt), Model: item.Model, RequestedModel: item.RequestedModel, Endpoint: item.Route, Method: "POST", Path: item.Route, Source: item.Provider, AuthIndex: item.AccountID, UserAgent: item.UserAgent, InputTokens: valueInt64(item.InputTokens), OutputTokens: valueInt64(item.OutputTokens), TotalTokens: valueInt64(item.TotalTokens), LatencyMS: item.LatencyMS, FailSummary: firstString(item.ErrorMessage, item.UpstreamErrorMessage, item.Message)}
		if item.StatusCode != nil && *item.StatusCode >= 400 {
			code := int64(*item.StatusCode)
			row.Failed = true
			row.FailStatusCode = &code
		}
		if strings.EqualFold(item.LogicalOutcome, "failure") || strings.EqualFold(item.LogicalOutcome, "error") {
			row.Failed = true
		}
		out.Items = append(out.Items, row)
	}
	return out, nil
}

func parseTimeMS(value string) int64 {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}
func valueInt64(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}
func firstString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (c *Client) ListModels(ctx context.Context, key string) (cpamp.ModelListResponse, error) {
	var out cpamp.ModelListResponse
	if key == "" {
		return out, errors.New("cpr model API key is empty")
	}
	// This endpoint is not wrapped in the admin envelope.
	u := *c.baseURL
	u.Path = strings.TrimRight(c.baseURL.Path, "/") + "/v1/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return out, fmt.Errorf("cpr model catalog failed with HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(&out); err != nil {
		return out, err
	}
	return out, nil
}

type CodexReasoningLevel struct {
	Effort      string `json:"effort"`
	Description string `json:"description"`
}

type CodexModel struct {
	Slug                     string                `json:"slug"`
	DisplayName              string                `json:"display_name"`
	DefaultReasoningLevel    string                `json:"default_reasoning_level"`
	SupportedReasoningLevels []CodexReasoningLevel `json:"supported_reasoning_levels"`
}

type CodexModelCatalog struct {
	Models []CodexModel `json:"models"`
}

// ListCodexModels reads CPR's client-aware Codex catalog. The catalog carries
// the reasoning levels advertised by CPR, which is richer than /v1/models.
func (c *Client) ListCodexModels(ctx context.Context, key, clientVersion string) (CodexModelCatalog, error) {
	var out CodexModelCatalog
	if strings.TrimSpace(key) == "" {
		return out, errors.New("cpr model API key is empty")
	}
	u := *c.baseURL
	u.Path = strings.TrimRight(c.baseURL.Path, "/") + "/v1/models"
	q := url.Values{}
	if strings.TrimSpace(clientVersion) != "" {
		q.Set("client_version", clientVersion)
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return out, fmt.Errorf("cpr codex model catalog failed with HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(&out); err != nil {
		return out, err
	}
	return out, nil
}

func jsonString(value any) string {
	switch value := value.(type) {
	case string:
		return value
	case json.Number:
		return value.String()
	case float64:
		return strconv.FormatInt(int64(value), 10)
	case float32:
		return strconv.FormatInt(int64(value), 10)
	case int:
		return strconv.Itoa(value)
	case int64:
		return strconv.FormatInt(value, 10)
	default:
		return ""
	}
}

func hashKey(key string) string { sum := sha256.Sum256([]byte(key)); return hex.EncodeToString(sum[:]) }
