package httpserver

import (
	"cliproxy-portal/internal/webui"
	"context"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

func (s *Server) loadRelay(r *http.Request, v *webui.AdminUpstreamsView) {
	remote := s.Keys.Relay
	if remote == nil {
		return
	}
	p := &webui.RelayPanel{Active: remote.Active(), Notice: r.URL.Query().Get("relay_msg"), Error: r.URL.Query().Get("relay_error")}
	v.Relay = p
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	if s.Store != nil {
		if keys, err := s.Store.PendingKeys(ctx); err == nil {
			p.PendingKeys = len(keys)
		}
	}
	accounts, e := s.Keys.RelayAccounts(ctx)
	if e != nil {
		p.Error += " 无法读取 CPR 账号。" + e.Error()
		return
	}
	for _, a := range accounts {
		if a.Enabled {
			p.EnabledCount++
		} else {
			p.DisabledCount++
		}
		label := a.Email
		if label == "" {
			label = a.Name
		}
		item := webui.RelayAccount{ID: a.ID, Label: label, Provider: a.Provider, Status: a.Status, Enabled: a.Enabled}
		for _, q := range a.Quota.Windows {
			if q.AccountWide != nil && !*q.AccountWide {
				continue
			}
			if q.UsedPercent == nil && !q.LimitReached {
				continue
			}
			name := q.WindowLabelDisplay
			if name == "" {
				name = q.LabelDisplay
			}
			switch q.WindowSeconds {
			case 18000:
				name = "5H"
			case 604800:
				name = "7D"
			default:
				if name == "5小时额度" {
					name = "5H"
				} else if name != "" {
					name = upstreamAccountQuotaLabel("cpr", name, "")
				} else {
					name = "额度"
				}
			}
			reset, err := time.Parse(time.RFC3339, q.ResetAt)
			remaining := 0
			if !q.LimitReached && q.UsedPercent != nil {
				remaining = min(100, max(0, int(math.Round(100-*q.UsedPercent))))
			}
			row := s.accountQuotaRow(name, a.PlanTypeDisplay, remaining, reset)
			if err != nil && q.ResetAtDisplay != "" {
				row.ResetAt = q.ResetAtDisplay
				if t, e := time.Parse("2006-01-02 15:04:05", q.ResetAtDisplay); e == nil {
					row.ResetAt = t.Format("2006-01-02 15:04")
				}
			}
			item.Stale = item.Stale || q.Stale
			item.Quotas = append(item.Quotas, row)
		}
		p.Accounts = append(p.Accounts, item)
		if a.CanServe() {
			p.Ready = true
		}
	}
}

func (s *Server) adminRelay(w http.ResponseWriter, r *http.Request) {
	remote := s.Keys.Relay
	if remote == nil {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if r.ParseForm() != nil || !s.verifyCSRF(r) {
		http.Error(w, "请求无效，请刷新后重试", 403)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	action := r.PostForm.Get("action")
	var err error
	message := "操作成功"
	target := "gateway"
	switch action {
	case "cpa", "cpr":
		err = s.Keys.SwitchRelay(ctx, action == "cpr")
		message = "已切回 CPA / CPAMP"
		if action == "cpr" {
			message = "已切换至 CPR"
		}
	case "sync":
		err = s.Keys.SyncRelay(ctx)
		message = "CPA 与 CPR 的门户 Key 已同步"
	case "enable", "disable", "refresh":
		id := r.PostForm.Get("id")
		if id == "" {
			http.Error(w, "请指定账号", 400)
			return
		}
		target = id
		message = map[string]string{"refresh": "已刷新 1 个账号", "enable": "已启用 CPR 账号", "disable": "已停用 CPR 账号"}[action]
		err = remote.AccountAction(ctx, id, action)
	case "settings":
		revision, e := strconv.ParseInt(r.PostForm.Get("revision"), 10, 64)
		if e != nil {
			http.Error(w, "配置版本无效", 400)
			return
		}
		if r.PostForm.Get("provider") == "" {
			http.Error(w, "请指定提供商", 400)
			return
		}
		err = remote.Edit(ctx, revision, r.PostForm.Get("provider"), r.PostForm.Get("content"))
		message = "已保存 CPR 配置"
	default:
		http.Error(w, "未知操作", 400)
		return
	}
	field := "relay_msg"
	if err != nil {
		field = "relay_error"
		message = err.Error()
	} else {
		s.Keys.InvalidateUpstreamReadCache()
	}
	s.audit(r, currentUser(r), "relay."+action, target, message)
	http.Redirect(w, r, "/admin/upstreams?"+field+"="+url.QueryEscape(message)+"#relay", http.StatusSeeOther)
}
