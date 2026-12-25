package httpserver

import (
	"cliproxy-portal/internal/webui"
	"context"
	"encoding/json"
	"fmt"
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
	accounts, e := remote.Accounts(ctx)
	if e != nil {
		p.Error += " 无法读取 CPR 账号。" + e.Error()
		return
	}
	for _, a := range accounts {
		label := a.Email
		if label == "" {
			label = a.Name
		}
		item := webui.RelayAccount{ID: a.ID, Label: label, Provider: a.Provider, Status: a.Status, Enabled: a.Enabled}
		for _, q := range a.Quota.Windows {
			if q.UsedPercent == nil {
				continue
			}
			name := q.WindowLabelDisplay
			if name == "" {
				name = q.LabelDisplay
			}
			value := fmt.Sprintf("%s 剩余 %.0f%%", name, max(0.0, min(100.0, 100-*q.UsedPercent)))
			if q.ResetAtDisplay != "" {
				value += " · 重置 " + q.ResetAtDisplay
			}
			if q.Stale {
				value += "（上次同步）"
			}
			item.Windows = append(item.Windows, value)
		}
		p.Accounts = append(p.Accounts, item)
		if a.Available() {
			p.Ready = true
		}
	}
	entries, e := remote.Entries(ctx)
	if e != nil {
		p.Error += " 无法读取 CPR Key。" + e.Error()
	} else {
		p.KeysKnown = true
		p.Keys = len(entries)
		for _, k := range entries {
			if k.Enabled {
				p.Enabled++
			}
		}
	}
	cfg, e := remote.Settings(ctx)
	if e != nil {
		p.Error += " 无法读取 CPR 配置。" + e.Error()
		return
	}
	p.Revision = cfg.Revision
	p.Profiles = map[string]string{}
	for name, profile := range cfg.Profiles {
		b, _ := json.MarshalIndent(profile, "", "  ")
		p.Profiles[name] = string(b)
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
	switch action {
	case "cpa", "cpr":
		err = s.Keys.SwitchRelay(ctx, action == "cpr")
		message = "已切回 CPA / CPAMP"
		if action == "cpr" {
			message = "已切换至 CPR"
		}
	case "sync":
		err = s.Keys.SyncRelay(ctx)
		message = "已同步缺失的 Key"
	case "enable", "disable", "refresh":
		id := r.PostForm.Get("id")
		if id == "" {
			http.Error(w, "请指定账号", 400)
			return
		}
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
	s.audit(r, currentUser(r), "relay."+action, "gateway", message)
	http.Redirect(w, r, "/admin/upstreams?"+field+"="+url.QueryEscape(message)+"#relay", http.StatusSeeOther)
}
