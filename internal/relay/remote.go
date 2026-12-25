// Package relay implements the optional codex-proxy-rs data plane.
// Its management credential is never used for inference.
package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cliproxy-portal/internal/cpamp"
)

type Remote struct {
	endpoint url.URL
	admin    string
	http     *http.Client
	selected atomic.Bool
	verified sync.Map // immutable key ID + last update -> hash only
}

func Open(endpoint, admin string, selected bool) (*Remote, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.TrimSpace(admin) == "" {
		return nil, errors.New("CPR 地址或管理配置无效")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	r := &Remote{endpoint: *u, admin: admin, http: &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	r.selected.Store(selected)
	return r, nil
}
func (r *Remote) Active() bool    { return r != nil && r.selected.Load() }
func (r *Remote) Publish(on bool) { r.selected.Store(on) }
func (r *Remote) Target() url.URL { return r.endpoint }

func (r *Remote) call(ctx context.Context, path string, in, out any, key string) error {
	method := http.MethodGet
	var body io.Reader
	if in != nil {
		b, e := json.Marshal(in)
		if e != nil {
			return e
		}
		method = http.MethodPost
		body = bytes.NewReader(b)
	}
	req, e := http.NewRequestWithContext(ctx, method, r.endpoint.String()+path, body)
	if e != nil {
		return errors.New("CPR 请求地址无效")
	}
	if strings.HasPrefix(path, "/api/admin/") {
		req.Header.Set("X-API-Key", r.admin)
	} else {
		if key == "" {
			return errors.New("未提供客户端 Key")
		}
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, e := r.http.Do(req)
	if e != nil {
		return errors.New("无法连接 CPR 服务")
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("CPR 返回 HTTP %d", resp.StatusCode)
	}
	data, e := io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
	if e != nil || len(data) > 8<<20 {
		return errors.New("读取 CPR 响应失败")
	}
	if strings.HasPrefix(path, "/api/admin/") {
		var reply struct {
			Code *int
			Data json.RawMessage
		}
		if json.Unmarshal(data, &reply) != nil || reply.Code == nil || (*reply.Code != 200 && *reply.Code != 0) {
			return errors.New("CPR 未确认操作")
		}
		data = reply.Data
	}
	if out != nil && (string(data) == "null" || json.Unmarshal(data, out) != nil) {
		return errors.New("CPR 响应格式异常")
	}
	return nil
}

type Account struct {
	ID, Name, Email, Provider, Status, PlanTypeDisplay string
	Enabled                                            bool
	Quota                                              struct {
		Windows []struct {
			LabelDisplay, WindowLabelDisplay, ResetAt, ResetAtDisplay string
			WindowSeconds                                             int64
			UsedPercent                                               *float64
			Stale                                                     bool
		}
	}
}

func (a Account) Available() bool { return a.Enabled && a.Status == "normal" }
func (r *Remote) Accounts(ctx context.Context) ([]Account, error) {
	var rows []Account
	for page := 1; page <= 100; page++ {
		var p struct {
			Items []Account
			Page  struct{ Total int }
		}
		if err := r.call(ctx, fmt.Sprintf("/api/admin/accounts?page=%d&pageSize=50", page), nil, &p, ""); err != nil {
			return nil, err
		}
		rows = append(rows, p.Items...)
		if len(rows) >= p.Page.Total && len(p.Items) < 50 || len(rows) == p.Page.Total {
			return rows, nil
		}
		if len(p.Items) == 0 {
			break
		}
	}
	return nil, errors.New("CPR 账号列表不完整")
}
func (r *Remote) AccountAction(ctx context.Context, id, action string) error {
	switch action {
	case "refresh":
		return r.call(ctx, "/api/admin/accounts/quota/refresh", map[string]string{"accountId": id}, nil, "")
	case "enable", "disable":
		return r.call(ctx, "/api/admin/accounts/batch-update", map[string]any{"accountIds": []string{id}, "enabled": action == "enable"}, nil, "")
	}
	return errors.New("无效的账号操作")
}

type Entry struct {
	ID, Prefix, Name, UpdatedAt string
	Enabled                     bool
}

func (r *Remote) Entries(ctx context.Context) ([]Entry, error) {
	path := "/api/admin/client-keys?limit=100"
	var rows []Entry
	for i := 0; i < 100; i++ {
		var p struct {
			Items      []Entry
			NextCursor string
			Total      int
		}
		if err := r.call(ctx, path, nil, &p, ""); err != nil {
			return nil, err
		}
		rows = append(rows, p.Items...)
		if p.NextCursor == "" {
			if len(rows) != p.Total {
				return nil, errors.New("CPR Key 列表不完整")
			}
			return rows, nil
		}
		path = "/api/admin/client-keys?limit=100&cursor=" + url.QueryEscape(p.NextCursor)
	}
	return nil, errors.New("CPR Key 列表过长")
}
func (r *Remote) Register(ctx context.Context, raw, name string) (string, error) {
	var result struct{ ID string }
	err := r.call(ctx, "/api/admin/client-keys/create", map[string]any{"customKey": raw, "name": name, "groupIds": []string{}, "maxConcurrency": 0, "requestsPerMinute": 0}, &result, "")
	if err == nil && result.ID == "" {
		err = errors.New("CPR 未确认创建 Key")
	}
	return result.ID, err
}
func (r *Remote) Delete(ctx context.Context, id string) error {
	return r.call(ctx, "/api/admin/client-keys/delete", map[string]string{"id": id}, nil, "")
}

// Only compare matching prefixes in memory. Never authorize deletion by prefix.
func (r *Remote) Match(ctx context.Context, rows []Entry, raw string) (Entry, error) {
	for _, row := range rows {
		if row.Prefix == "" || !strings.HasPrefix(raw, row.Prefix) {
			continue
		}
		// Portal keys share the same prefix. Avoid repeatedly reading the same
		// credential for every other user in the inventory.
		version := row.ID + "@" + row.UpdatedAt
		if known, ok := r.verified.Load(version); ok {
			if known == cpamp.HashAPIKey(raw) {
				return row, nil
			}
			continue
		}
		var value struct{ PlaintextKey string }
		if err := r.call(ctx, "/api/admin/client-keys/reveal?id="+url.QueryEscape(row.ID), nil, &value, ""); err != nil {
			return Entry{}, err
		}
		if value.PlaintextKey == "" {
			return Entry{}, errors.New("CPR 未确认 Key 身份")
		}
		r.verified.Store(version, cpamp.HashAPIKey(value.PlaintextKey))
		if raw == value.PlaintextKey {
			return row, nil
		}
	}
	return Entry{}, nil
}
func (r *Remote) Models(ctx context.Context, raw string) (cpamp.ModelListResponse, error) {
	var list cpamp.ModelListResponse
	err := r.call(ctx, "/v1/models", nil, &list, raw)
	if err == nil && len(list.Data) == 0 {
		err = errors.New("CPR 暂无可用模型")
	}
	return list, err
}

type Model struct {
	Slug, Default string
	Levels        []string
}

func (r *Remote) Catalog(ctx context.Context, raw string) ([]Model, error) {
	var catalog struct {
		Models []struct {
			Slug    string
			Default string                    `json:"default_reasoning_level"`
			Levels  []struct{ Effort string } `json:"supported_reasoning_levels"`
		}
	}
	if e := r.call(ctx, "/v1/models?client_version=0.167.0", nil, &catalog, raw); e != nil {
		return nil, e
	}
	var out []Model
	for _, v := range catalog.Models {
		m := Model{Slug: v.Slug, Default: v.Default}
		for _, l := range v.Levels {
			m.Levels = append(m.Levels, l.Effort)
		}
		out = append(out, m)
	}
	return out, nil
}
