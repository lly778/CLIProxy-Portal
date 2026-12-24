package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/cpr"
	"cliproxy-portal/internal/domain"
	"cliproxy-portal/internal/security"
	"cliproxy-portal/internal/service"
	"cliproxy-portal/internal/store"
	"cliproxy-portal/internal/webui"
)

func (s *Server) adminDashboard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u := currentUser(r)
	to := time.Now().UTC()
	from := to.Add(-7 * 24 * time.Hour)
	a, usageErr := s.Keys.GlobalOverviewUsage(r.Context(), from, to)
	from, to = usageWindow(a, from, to)
	summary, _, _, _ := s.usageViews(a, from, to)
	statuses := []struct{ label, status string }{{"待审批", string(domain.StatusPending)}, {"已批准", string(domain.StatusApproved)}, {"已停用", string(domain.StatusSuspended)}, {"全部用户", ""}}
	v := webui.AdminDashboardView{LayoutView: s.layout(u, currentToken(r), "管理概览", "admin-dashboard"), Usage: summary}
	if a.RequestLogNote != "" {
		v.Error = a.RequestLogNote
	}
	if a.AGYUsageNote != "" {
		v.Notice = a.AGYUsageNote
	}
	for _, x := range statuses {
		n, _ := s.Store.CountUsers(r.Context(), x.status)
		v.Counts = append(v.Counts, webui.CountView{Label: x.label, Value: strconv.Itoa(n)})
	}
	v.Health = []webui.HealthCheckView{s.gatewayHealthView(r.Context()), s.modelUpstreamHealthView(r.Context()), s.keyReconcileHealthView()}
	if usageErr != nil {
		v.Error = "全局用量暂时不可用"
	} else {
		type rank struct {
			user          domain.User
			calls, tokens int64
		}
		byUser := map[string]*rank{}
		var unlinked cpamp.UsageSummary
		directory, directoryErr := s.usageDirectory(r.Context(), a.APIKeyStats, a.RequestLogUsers)
		if directoryErr != nil {
			v.Error = "用户用量归属暂时不可用"
		}
		for _, stat := range a.APIKeyStats {
			userID, linked := directory.Owners[strings.ToLower(strings.TrimSpace(stat.APIKeyHash))]
			if !linked {
				if directoryErr == nil {
					unlinked.TotalCalls += stat.Calls
					unlinked.SuccessCalls += stat.SuccessCalls
					unlinked.FailureCalls += stat.FailureCalls
					unlinked.InputTokens += stat.InputTokens
					unlinked.OutputTokens += stat.OutputTokens
					unlinked.TotalTokens += stat.TotalTokens
				}
				continue
			}
			target := directory.Users[userID]
			x := byUser[target.ID]
			if x == nil {
				x = &rank{user: target}
				byUser[target.ID] = x
			}
			x.calls += stat.Calls
			x.tokens += stat.TotalTokens
		}
		for _, d := range a.RequestLogUsers {
			target, ok := directory.Users[d.UserID]
			if !ok {
				unlinked.TotalCalls += d.Calls
				unlinked.FailureCalls += d.Calls
				continue
			}
			x := byUser[target.ID]
			if x == nil {
				x = &rank{user: target}
				byUser[target.ID] = x
			}
			x.calls += d.Calls
		}
		v.UnlinkedSummary, _, _, _ = s.usageViews(cpamp.AnalyticsResponse{Summary: &unlinked}, from, to)
		ranks := make([]rank, 0, len(byUser))
		for _, x := range byUser {
			ranks = append(ranks, *x)
		}
		sort.Slice(ranks, func(i, j int) bool { return ranks[i].calls > ranks[j].calls })
		totalCalls := int64(0)
		for _, x := range ranks {
			totalCalls += x.calls
		}
		if totalCalls <= 0 {
			totalCalls = 1
		}
		for i, x := range ranks {
			if i >= 10 {
				break
			}
			v.TopUsers = append(v.TopUsers, webui.UserUsageRankView{Rank: i + 1, User: s.userViewWithKey(x.user, directory.ActiveKeys[x.user.ID]), Requests: compactNumber(x.calls), Tokens: compactNumber(x.tokens), Percent: int(x.calls * 100 / totalCalls)})
		}
	}
	v.Resources = s.resourceView(r.Context())
	ctx, cancel := context.WithTimeout(cpamp.WithUpstreamReadCache(r.Context()), 5*time.Second)
	defer cancel()
	upstreams, upstreamErr := s.Keys.EnabledUpstreams(ctx)
	if upstreamErr != nil {
		v.UpstreamsError = "上游配置暂时不可用"
		if len(upstreams) > 0 {
			v.UpstreamsError = "部分上游配置暂时不可用"
		}
	}
	for _, row := range upstreams {
		v.Upstreams = append(v.Upstreams, webui.UpstreamSummaryView{Channel: row.Channel, Label: service.OAuthChannelLabel(row.Channel), Accounts: row.Accounts, Models: row.Models, ModelsReady: row.ModelsReady})
	}
	events, requestErr := s.Keys.GlobalRequests(r.Context(), 8)
	if requestErr != nil {
		v.RequestsError = "全局调用元数据暂时不可用"
	}
	events = s.supplementGatewayFailures(r.Context(), events, to.AddDate(-10, 0, 0), to, "", 8)
	v.RecentRequests = s.globalRequestViews(r.Context(), events.Items)
	_ = s.UI.Render(w, webui.PageAdminDashboard, v)
}

func (s *Server) adminUsage(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	from, to, name := s.usageRange(r)
	var target *webui.UserView
	var a cpamp.AnalyticsResponse
	var err error
	userID := strings.TrimSpace(r.URL.Query().Get("user"))
	if userID != "" {
		targetUser, findErr := s.Store.UserByID(r.Context(), userID)
		if findErr != nil {
			s.errorPage(w, r, 404, "用户不存在", nil)
			return
		}
		targetView := s.userView(targetUser)
		target = &targetView
		if r.URL.Query().Get("refresh") == "1" {
			a, err = s.Keys.RefreshUsage(r.Context(), userID, from, to, 0)
		} else {
			a, err = s.Keys.Usage(r.Context(), userID, from, to, 0)
		}
	} else {
		if r.URL.Query().Get("refresh") == "1" {
			a, err = s.Keys.RefreshGlobalUsage(r.Context(), from, to, 0)
		} else {
			a, err = s.Keys.GlobalUsage(r.Context(), from, to, 0)
		}
	}
	if r.URL.Query().Get("refresh") == "1" && err == nil {
		query := r.URL.Query()
		query.Del("refresh")
		http.Redirect(w, r, r.URL.Path+"?"+query.Encode(), http.StatusSeeOther)
		return
	}
	from, to = usageWindow(a, from, to)
	summary, daily, models, requests := s.usageViews(a, from, to)
	modelsByRequests, modelsByTokens := modelUsageCharts(models)
	formFrom, formTo := s.usageRangeFormDates(from, to, name)
	if name == "24h" {
		summary.WindowLabel = "最近 24 小时"
	}
	v := webui.UsageView{LayoutView: s.layout(u, currentToken(r), "全局使用量", "admin-usage"), FormAction: "/admin/usage", UserID: userID, Target: target, From: formFrom, To: formTo, Range: name, IsAdmin: true, Summary: summary, Daily: daily, Trend: usageTrend(daily), ByModelRequests: modelsByRequests, ByModelTokens: modelsByTokens, Requests: requests}
	if a.AGYUsageNote != "" {
		v.Notice = a.AGYUsageNote
	}
	v.HealthTrend = requestLogHealthTrend(daily, a)
	if a.RequestLogNote != "" {
		v.Error = a.RequestLogNote
	}
	if a.TimingStats != nil && a.TimingStats.Note != "" {
		v.Error = a.TimingStats.Note
	}
	v.ModelStatsNote = a.ModelStatsNote
	if err != nil {
		v.Error = "全局用量暂时不可用"
	} else if userID == "" {
		v.ShowUserStats = true
		v.ByUserRequests, v.ByUserTokens, v.UnlinkedRequests, v.UnlinkedTokens, v.HasUnlinked, err = s.adminUsageByUser(r, a.APIKeyStats, name, formFrom, formTo, a.RequestLogUsers)
		if err != nil {
			v.Error = "用户用量归属暂时不可用"
		}
	}
	_ = s.UI.Render(w, webui.PageUsage, v)
}

func (s *Server) adminUsageByUser(r *http.Request, stats []cpamp.APIKeyUsageStat, rangeName, formFrom, formTo string, deltas ...[]domain.RequestUserDelta) ([]webui.UserUsageView, []webui.UserUsageView, string, string, bool, error) {
	type aggregate struct {
		user          domain.User
		calls, tokens int64
	}
	byUser := make(map[string]*aggregate)
	var unlinkedCalls, unlinkedTokens int64
	directory, err := s.usageDirectory(r.Context(), stats, deltas...)
	if err != nil {
		return nil, nil, "—", "—", false, err
	}
	for _, stat := range stats {
		id, linked := directory.Owners[strings.ToLower(strings.TrimSpace(stat.APIKeyHash))]
		if !linked {
			unlinkedCalls += stat.Calls
			unlinkedTokens += stat.TotalTokens
			continue
		}
		user := directory.Users[id]
		item := byUser[user.ID]
		if item == nil {
			item = &aggregate{user: user}
			byUser[user.ID] = item
		}
		item.calls += stat.Calls
		item.tokens += stat.TotalTokens
	}
	for _, set := range deltas {
		for _, d := range set {
			user, ok := directory.Users[d.UserID]
			if !ok {
				unlinkedCalls += d.Calls
				continue
			}
			item := byUser[user.ID]
			if item == nil {
				item = &aggregate{user: user}
				byUser[user.ID] = item
			}
			item.calls += d.Calls
		}
	}
	rows := make([]webui.UserUsageView, 0, len(byUser))
	for _, item := range byUser {
		query := url.Values{"user": {item.user.ID}, "range": {rangeName}}
		if rangeName == "custom" {
			query.Set("from", formFrom)
			query.Set("to", formTo)
		}
		rows = append(rows, webui.UserUsageView{User: s.userViewWithKey(item.user, directory.ActiveKeys[item.user.ID]), UsageURL: "/admin/usage?" + query.Encode(), Requests: compactNumber(item.calls), Tokens: compactNumber(item.tokens), RequestValue: item.calls, TokenValue: item.tokens})
	}
	byRequests, byTokens := userUsageCharts(rows)
	return byRequests, byTokens, compactNumber(unlinkedCalls), compactNumber(unlinkedTokens), unlinkedCalls > 0 || unlinkedTokens > 0, nil
}

func (s *Server) adminUsers(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	page := parseInt(r.URL.Query().Get("page"), 1)
	if page < 1 {
		page = 1
	}
	const size = 30
	status, q := r.URL.Query().Get("status"), strings.TrimSpace(r.URL.Query().Get("q"))
	sortValue := strings.TrimSpace(r.URL.Query().Get("sort"))
	if sortValue == "" {
		if cookie, cookieErr := r.Cookie("portal_admin_user_sort"); cookieErr == nil {
			sortValue = cookie.Value
		}
	}
	sortOrder := normalizeAdminUserSort(sortValue)
	if strings.TrimSpace(r.URL.Query().Get("sort")) != "" {
		http.SetCookie(w, &http.Cookie{Name: "portal_admin_user_sort", Value: sortOrder, Path: "/admin/users", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 365 * 24 * 60 * 60})
	}
	total, err := s.Store.CountUsersMatching(r.Context(), status, q)
	if err != nil {
		s.errorPage(w, r, 500, "用户列表暂时不可用", err)
		return
	}
	pages := (total + size - 1) / size
	if pages < 1 {
		pages = 1
	}
	if page > pages {
		page = pages
	}
	// Usage/last-seen sorts need all matching rows to rank correctly. Name and
	// creation sorts can paginate before reading keys or querying CPAMP usage.
	paged := strings.HasPrefix(sortOrder, "created_") || strings.HasPrefix(sortOrder, "name_")
	var users []domain.User
	if paged {
		users, err = s.Store.ListUserDisplayPage(r.Context(), status, q, sortOrder, size, (page-1)*size)
	} else {
		users, err = s.Store.ListUsers(r.Context(), status, q, max(1, total), 0)
	}
	if err != nil {
		s.errorPage(w, r, 500, "用户列表暂时不可用", err)
		return
	}
	v := webui.AdminUsersView{LayoutView: s.layout(u, currentToken(r), "用户管理", "admin-users"), Query: q, Status: status, Sort: sortOrder, Statuses: []string{"pending", "rejected", "approved", "suspended", "suspended_pending", "delete_pending"}, Page: page, PageCount: pages, Total: strconv.Itoa(total)}
	if msg := strings.TrimSpace(r.URL.Query().Get("msg")); msg != "" {
		v.Flash = &webui.FlashView{Kind: "success", Message: msg}
	}
	if msg := strings.TrimSpace(r.URL.Query().Get("error")); msg != "" {
		v.Error = msg
	}
	keyOwners := make(map[string]string)
	lastUsedByUser := make(map[string]time.Time)
	var hashes []string
	userIDs := make([]string, 0, len(users))
	for _, user := range users {
		userIDs = append(userIDs, user.ID)
	}
	directory, directoryErr := s.Store.UserDirectoryFor(r.Context(), userIDs, nil, true)
	if directoryErr != nil {
		v.Error = "用户 Key 资料暂时不可用"
	}
	for _, x := range users {
		keys := directory.Keys[x.ID]
		for _, key := range keys {
			keyOwners[strings.ToLower(strings.TrimSpace(key.Hash))] = x.ID
			hashes = append(hashes, key.Hash)
			if key.LastSeenAt.After(lastUsedByUser[x.ID]) {
				lastUsedByUser[x.ID] = key.LastSeenAt
			}
		}
	}
	usageByUser := make(map[string]cpamp.UsageSummary)
	usageLoaded := directoryErr == nil
	now := time.Now().UTC()
	stats, usageErr := s.Keys.APIKeyUsage(r.Context(), hashes, now.AddDate(0, 0, -7), now)
	if usageErr != nil {
		usageLoaded = false
		if v.Error == "" {
			v.Error = "用户用量暂时不可用，其他账号资料仍可正常查看"
		}
	} else {
		for _, stat := range stats {
			userID, ok := keyOwners[strings.ToLower(strings.TrimSpace(stat.APIKeyHash))]
			if !ok {
				continue
			}
			summary := usageByUser[userID]
			summary.TotalCalls += stat.Calls
			summary.TotalTokens += stat.TotalTokens
			usageByUser[userID] = summary
			if stat.LastSeenMS > 0 {
				lastUsed := time.UnixMilli(stat.LastSeenMS).UTC()
				if lastUsed.After(lastUsedByUser[userID]) {
					lastUsedByUser[userID] = lastUsed
				}
			}
		}
	}
	type sortableUser struct {
		user     domain.User
		lastUsed time.Time
		usage    cpamp.UsageSummary
	}
	rows := make([]sortableUser, 0, len(users))
	for _, x := range users {
		rows = append(rows, sortableUser{user: x, lastUsed: lastUsedByUser[x.ID], usage: usageByUser[x.ID]})
	}
	if !paged {
		sort.SliceStable(rows, func(i, j int) bool {
			left, right := rows[i], rows[j]
			switch sortOrder {
			case "created_desc":
				return left.user.CreatedAt.After(right.user.CreatedAt)
			case "created_asc":
				return left.user.CreatedAt.Before(right.user.CreatedAt)
			case "last_used_desc":
				return adminUserTimeBefore(left.lastUsed, right.lastUsed, true)
			case "last_used_asc":
				return adminUserTimeBefore(left.lastUsed, right.lastUsed, false)
			case "usage_desc":
				if left.usage.TotalCalls != right.usage.TotalCalls {
					return left.usage.TotalCalls > right.usage.TotalCalls
				}
				return left.usage.TotalTokens > right.usage.TotalTokens
			case "usage_asc":
				if left.usage.TotalCalls != right.usage.TotalCalls {
					return left.usage.TotalCalls < right.usage.TotalCalls
				}
				return left.usage.TotalTokens < right.usage.TotalTokens
			case "name_asc":
				return strings.ToLower(left.user.Name) < strings.ToLower(right.user.Name)
			case "name_desc":
				return strings.ToLower(left.user.Name) > strings.ToLower(right.user.Name)
			default:
				return left.user.CreatedAt.After(right.user.CreatedAt)
			}
		})
	}
	start := (page - 1) * size
	end := start + size
	if paged {
		start, end = 0, len(rows)
	}
	if end > len(rows) {
		end = len(rows)
	}
	if start > end {
		start = end
	}
	for _, item := range rows[start:end] {
		x := item.user
		usage := webui.UsageSummaryView{Requests: "—", TotalTokens: "—"}
		if usageLoaded {
			summary := item.usage
			usage.Requests = compactNumber(summary.TotalCalls)
			usage.TotalTokens = compactNumber(summary.TotalTokens)
		}
		row := webui.UserRowView{User: s.userViewWithKey(x, directory.ActiveKeys[x.ID]), Pending: x.Status == domain.StatusPending, LastUsed: s.formatTime(item.lastUsed), CanManage: true, Usage: usage}
		v.Users = append(v.Users, row)
	}
	_ = s.UI.Render(w, webui.PageAdminUsers, v)
}

func normalizeAdminUserSort(value string) string {
	switch value {
	case "created_desc", "created_asc", "last_used_desc", "last_used_asc", "usage_desc", "usage_asc", "name_asc", "name_desc":
		return value
	default:
		return "last_used_desc"
	}
}

func adminUserTimeBefore(left, right time.Time, descending bool) bool {
	if left.IsZero() || right.IsZero() {
		if left.IsZero() && right.IsZero() {
			return false
		}
		return !left.IsZero()
	}
	if descending {
		return left.After(right)
	}
	return left.Before(right)
}

func (s *Server) adminUser(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	target, err := s.Store.UserByID(r.Context(), r.PathValue("id"))
	if err != nil {
		s.errorPage(w, r, 404, "用户不存在", nil)
		return
	}
	if r.URL.Query().Get("refresh") == "1" {
		to := time.Now().UTC()
		if _, err := s.Keys.RefreshUsage(r.Context(), target.ID, to.AddDate(0, 0, -7), to, 100); err != nil {
			s.errorPage(w, r, http.StatusBadGateway, "刷新模型请求日志失败", err)
			return
		}
		http.Redirect(w, r, r.URL.Path+"#requests", http.StatusSeeOther)
		return
	}
	s.renderAdminUser(w, r, target, "", nil)
}
func (s *Server) renderAdminUser(w http.ResponseWriter, r *http.Request, target domain.User, msg string, errMsg error) {
	actor := currentUser(r)
	to := time.Now().UTC()
	from := to.AddDate(0, 0, -7)
	a, _ := s.Keys.Usage(r.Context(), target.ID, from, to, 100)
	from, to = usageWindow(a, from, to)
	a = s.usageWithGatewayFailures(r.Context(), a, from, to, target.ID, 100)
	summary, daily, models, requests := s.usageViews(a, from, to)
	v := webui.AdminUserDetailView{LayoutView: s.layout(actor, currentToken(r), target.Name, "admin-users"), Target: s.userView(target), Key: s.keyView(target), StatusCard: s.adminStatusCard(target), Usage: summary, Daily: daily, Trend: usageTrend(daily), ByModel: models, Requests: requests, CanApprove: target.Status == domain.StatusPending || target.Status == domain.StatusRejected, CanReject: target.Status == domain.StatusPending, CanSuspend: target.Status == domain.StatusApproved, CanUnsuspend: target.Status == domain.StatusSuspended, CanDelete: target.ID != actor.ID, CanReset: target.Status != domain.StatusDeleted, CanChangePhone: target.Status != domain.StatusDeleted, DeleteWarning: "将先撤销 API Key，再永久匿名化账号。此操作不可恢复。"}
	if target.IsAdmin() {
		canDemote := target.ID != actor.ID
		if canDemote && target.Status == domain.StatusApproved {
			adminCount, countErr := s.Store.CountAdmins(r.Context())
			canDemote = countErr == nil && adminCount > 1
		}
		if canDemote {
			v.CanChangeRole, v.NextRole, v.RoleAction = true, string(domain.RoleUser), "转为普通用户"
			v.RoleConfirm = "确定将该管理员转为普通用户吗？其现有登录会话将立即失效。"
		}
	} else if target.Status == domain.StatusApproved {
		v.CanChangeRole, v.NextRole, v.RoleAction = true, string(domain.RoleAdmin), "设为管理员"
		v.RoleConfirm = "确定将该用户设为管理员吗？其现有登录会话将立即失效。"
	}
	if msg != "" {
		v.Flash = &webui.FlashView{Kind: "success", Message: msg}
	}
	if errMsg != nil {
		v.Error = errMsg.Error()
		w.WriteHeader(400)
	}
	_ = s.UI.Render(w, webui.PageAdminUser, v)
}

func (s *Server) adminUserAction(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		s.errorPage(w, r, 403, "请求已失效", nil)
		return
	}
	actor := currentUser(r)
	target, err := s.Store.UserByID(r.Context(), r.PathValue("id"))
	if err != nil {
		s.errorPage(w, r, 404, "用户不存在", nil)
		return
	}
	action := r.PathValue("action")
	msg := "操作已完成"
	switch action {
	case "approve":
		err = s.Accounts.Approve(r.Context(), actor, target, r.FormValue("note"), s.clientIP(r))
		msg = "用户已批准"
	case "reject":
		err = s.Accounts.Reject(r.Context(), actor, target, r.FormValue("reason"), s.clientIP(r))
		msg = "申请已拒绝"
	case "unsuspend":
		err = s.Store.SetUserStatus(r.Context(), target.ID, domain.StatusApproved, "")
		s.audit(r, actor, "user.unsuspend", target.ID, "")
		msg = "账号已恢复"
	case "suspend":
		if target.IsAdmin() {
			count, _ := s.Store.CountAdmins(r.Context())
			if count <= 1 {
				err = errors.New("必须保留至少一位有效管理员")
			} else {
				err = s.suspendOrDelete(r, actor, target, false)
			}
		} else {
			err = s.suspendOrDelete(r, actor, target, false)
		}
		msg = "账号已停用"
	case "delete":
		if !security.VerifyPassword(actor.PasswordHash, r.FormValue("admin_password")) {
			err = errors.New("管理员密码错误")
		} else if target.ID == actor.ID {
			err = errors.New("不能删除当前登录管理员")
		} else if target.IsAdmin() {
			count, _ := s.Store.CountAdmins(r.Context())
			if target.Status == domain.StatusApproved && count <= 1 {
				err = errors.New("必须保留至少一位有效管理员")
			} else {
				err = s.suspendOrDelete(r, actor, target, true)
				msg = "账号已删除或进入撤销队列"
			}
		} else {
			err = s.suspendOrDelete(r, actor, target, true)
			msg = "账号已删除或进入撤销队列"
		}
	case "reset-password":
		var code string
		code, err = s.Accounts.GenerateReset(r.Context(), actor, target, s.clientIP(r))
		if err == nil {
			msg = "一次性重置码：" + code + "（15 分钟内有效，仅显示本次）"
		}
	case "change-phone":
		err = s.Accounts.ChangePhone(r.Context(), actor, target, r.FormValue("phone"), s.clientIP(r))
		msg = "手机号已修改"
	case "role":
		nextRole := domain.Role(strings.TrimSpace(r.FormValue("role")))
		switch {
		case target.ID == actor.ID:
			err = errors.New("不能修改当前登录账号的管理员角色")
		case nextRole == domain.RoleAdmin && !target.IsAdmin() && target.Status == domain.StatusApproved:
			err = s.Store.SetUserRole(r.Context(), target.ID, domain.RoleAdmin)
			if err == nil {
				_ = s.Store.DeleteUserSessions(r.Context(), target.ID, "")
				s.audit(r, actor, "admin.promote", target.ID, "user -> admin")
				msg = "该用户已设为管理员"
			}
		case nextRole == domain.RoleUser && target.IsAdmin():
			var changed bool
			changed, err = s.Store.DemoteAdmin(r.Context(), target.ID)
			if err == nil && !changed {
				err = errors.New("必须保留至少一位有效管理员")
			}
			if err == nil {
				_ = s.Store.DeleteUserSessions(r.Context(), target.ID, "")
				s.audit(r, actor, "admin.demote", target.ID, "admin -> user")
				msg = "该管理员已转为普通用户"
			}
		default:
			err = errors.New("当前账号状态不能变更角色")
		}
	default:
		err = errors.New("未知操作")
	}
	if action == "role" {
		query := url.Values{}
		if err != nil {
			query.Set("error", err.Error())
		} else {
			query.Set("msg", msg)
		}
		http.Redirect(w, r, "/admin/users/"+target.ID+"?"+query.Encode(), http.StatusSeeOther)
		return
	}
	if err != nil {
		s.renderAdminUser(w, r, target, "", err)
		return
	}
	if action == "delete" {
		http.Redirect(w, r, "/admin/users?msg="+urlQuery(msg), http.StatusSeeOther)
		return
	}
	target, _ = s.Store.UserByID(r.Context(), target.ID)
	s.renderAdminUser(w, r, target, msg, nil)
}

func (s *Server) suspendOrDelete(r *http.Request, actor, target domain.User, del bool) error {
	pending, err := s.Keys.Revoke(r.Context(), target)
	action := "suspend"
	pendingStatus := domain.StatusSuspendedPending
	if del {
		action = "delete"
		pendingStatus = domain.StatusDeletePending
	}
	if err != nil || pending {
		key, _ := s.Store.ActiveKey(r.Context(), target.ID)
		_ = s.Store.SetUserStatus(r.Context(), target.ID, pendingStatus, r.FormValue("reason"))
		idErr := s.Store.EnqueueJob(r.Context(), domain.SyncJob{UserID: target.ID, Action: action, KeyHash: key.Hash, NextAt: time.Now().UTC().Add(s.Cfg.PendingRetry), CreatedAt: time.Now().UTC()})
		if idErr != nil {
			return idErr
		}
		s.audit(r, actor, "user."+action+".pending", target.ID, "等待 CPAMP 撤销")
		return nil
	}
	if del {
		err = s.Store.AnonymizeUser(r.Context(), target.ID, "已删除用户-"+security.ShortID(target.ID))
	} else {
		err = s.Store.SetUserStatus(r.Context(), target.ID, domain.StatusSuspended, r.FormValue("reason"))
	}
	if err == nil {
		s.audit(r, actor, "user."+action, target.ID, r.FormValue("reason"))
	}
	return err
}

func (s *Server) adminApprovalAction(w http.ResponseWriter, r *http.Request) {
	r.SetPathValue("id", r.PathValue("id"))
	s.adminUserAction(w, r)
}
func (s *Server) adminApprovals(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	pending, _ := s.Store.ListUsers(r.Context(), string(domain.StatusPending), "", 100, 0)
	rejected, _ := s.Store.ListUsers(r.Context(), string(domain.StatusRejected), "", 30, 0)
	v := webui.AdminApprovalsView{LayoutView: s.layout(u, currentToken(r), "审批队列", "admin-approvals"), PendingCount: strconv.Itoa(len(pending))}
	for _, x := range pending {
		v.Pending = append(v.Pending, webui.ApprovalView{ApplicationID: x.ID, User: s.userView(x), SubmittedAt: s.formatTime(x.CreatedAt), RulesVersion: strconv.Itoa(x.PolicyVersion), CanApprove: true, CanReject: true})
	}
	for _, x := range rejected {
		v.Rejected = append(v.Rejected, webui.ApprovalView{ApplicationID: x.ID, User: s.userView(x), SubmittedAt: s.formatTime(x.UpdatedAt), RulesVersion: strconv.Itoa(x.PolicyVersion), Reason: x.RejectionReason})
	}
	_ = s.UI.Render(w, webui.PageAdminApprovals, v)
}

func (s *Server) adminPolicy(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	current, err := s.Store.LatestPolicy(r.Context())
	if err != nil {
		s.errorPage(w, r, 500, "规则暂时不可用", err)
		return
	}
	all, _ := s.Store.ListPolicies(r.Context(), 20)
	open, _ := s.Store.RegistrationOpen(r.Context())
	v := webui.AdminPolicyView{LayoutView: s.layout(u, currentToken(r), "使用规则", "admin-policy"), Current: policyView(s, current), EditTitle: current.Title, EditBody: current.Body, RegistrationOpen: open}
	for _, p := range all {
		v.Versions = append(v.Versions, webui.PolicyVersionView{PolicyView: policyView(s, p), Current: p.Version == current.Version})
	}
	_ = s.UI.Render(w, webui.PageAdminPolicy, v)
}
func policyView(s *Server, p domain.Policy) webui.PolicyView {
	return webui.PolicyView{Version: strconv.Itoa(p.Version), Title: p.Title, Body: p.Body, PublishedAt: s.formatTime(p.CreatedAt), PublishedBy: emptyDash(p.CreatedBy)}
}
func (s *Server) adminPolicySave(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		s.errorPage(w, r, 403, "请求已失效", nil)
		return
	}
	title, body := strings.TrimSpace(r.FormValue("title")), strings.TrimSpace(r.FormValue("body"))
	if title == "" || body == "" || len([]rune(body)) > 10000 {
		s.errorPage(w, r, 400, "规则标题和正文不能为空，正文最多 10000 字", nil)
		return
	}
	u := currentUser(r)
	p, err := s.Store.SavePolicy(r.Context(), title, body, u.Name)
	if err != nil {
		s.errorPage(w, r, 500, "保存规则失败", err)
		return
	}
	s.audit(r, u, "policy.publish", strconv.Itoa(p.Version), title)
	http.Redirect(w, r, "/admin/policy", http.StatusSeeOther)
}
func (s *Server) adminRegistration(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		s.errorPage(w, r, 403, "请求已失效", nil)
		return
	}
	open := r.FormValue("open") == "true"
	if err := s.Store.SetRegistrationOpen(r.Context(), open); err != nil {
		s.errorPage(w, r, 500, "更新注册开关失败", err)
		return
	}
	s.audit(r, currentUser(r), "registration.toggle", "", strconv.FormatBool(open))
	http.Redirect(w, r, "/admin/policy", http.StatusSeeOther)
}

func (s *Server) adminUpstreams(w http.ResponseWriter, r *http.Request) {
	backend, backendErr := s.Store.IntegrationBackend(r.Context())
	if backendErr != nil {
		backend = store.IntegrationBackendCPAMP
	}
	if backend == store.IntegrationBackendCPR {
		if s.CPR == nil {
			s.errorPage(w, r, http.StatusServiceUnavailable, "codex-proxy-rs 尚未配置", nil)
			return
		}
		v := s.adminCPRView(r)
		_ = s.UI.Render(w, webui.PageAdminUpstreams, v)
		return
	}
	r = r.WithContext(cpamp.WithUpstreamReadCache(r.Context()))
	channel, ok := s.upstreamChannel(w, r)
	if !ok {
		return
	}
	// All channel credentials and configuration summaries appear in the initial HTML.
	// Bound the combined reads so an unavailable provider cannot stall the page.
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	r = r.WithContext(s.Store.WithUpstreamPageSettings(r.Context()))
	layout := s.layout(currentUser(r), currentToken(r), "上游管理", "admin-upstreams")
	v := s.adminUpstreamChannelView(r, channel, layout, true)
	v.IntegrationBackend = store.IntegrationBackendCPAMP
	v.IntegrationBackendLabel = "CPA / CPAMP"
	s.loadClientModelView(r, &v)
	s.loadAGYView(r, &v)
	s.loadOAuthPresetViews(r, &v)
	v.PresetCardOrder, v.PresetLayoutError = s.upstreamCardOrder(r.Context(), "presets")
	channels, channelErr := s.Keys.OAuthChannels(r.Context())
	if channelErr != nil {
		v.Error = "渠道列表暂时不可用"
		channels = []string{channel}
	}
	// Credentials can change between channel validation and discovery. Keep the
	// already-loaded selected panel available even when its last account vanished.
	selectedFound := false
	for _, value := range channels {
		selectedFound = selectedFound || value == channel
	}
	if !selectedFound {
		channels = append(channels, channel)
	}
	sort.SliceStable(channels, func(i, j int) bool { return service.UpstreamChannelLess(channels[i], channels[j]) })
	for _, value := range channels {
		if value == channel {
			panel := v
			panel.ChannelPanels = nil
			v.ChannelPanels = append(v.ChannelPanels, panel)
		} else {
			v.ChannelPanels = append(v.ChannelPanels, s.adminUpstreamChannelView(r, value, layout, false))
		}
	}
	v.CompatibleModelPanels = s.compatibleModelPanels(r)
	refresh := s.Keys.QuotaRefreshStatus()
	v.QuotaRefreshLabel = "刷新额度"
	v.QuotaRefreshMessage = refresh.Message
	v.QuotaRefreshRunning = refresh.Running
	if !refresh.Running && refresh.Message != "" {
		v.QuotaRefreshKind = "success"
		if refresh.Failed > 0 || refresh.Succeeded == 0 {
			v.QuotaRefreshKind = "warning"
		}
	}
	if refresh.Running {
		v.QuotaRefreshDisabled = true
		v.QuotaRefreshLabel = "正在刷新…"
	} else if s.Keys.Now().Before(refresh.NextAllowedAt) {
		v.QuotaRefreshDisabled = true
		v.QuotaRefreshLabel = "稍后可刷新"
	}
	if !refresh.NextAllowedAt.IsZero() {
		v.QuotaRefreshNext = refresh.NextAllowedAt.UnixMilli()
	}
	if message := r.URL.Query().Get("quota_msg"); message != "" {
		v.QuotaRefreshMessage = message
	}
	_ = s.UI.Render(w, webui.PageAdminUpstreams, v)
}

func (s *Server) adminCPRView(r *http.Request) webui.AdminUpstreamsView {
	layout := s.layout(currentUser(r), currentToken(r), "上游管理", "admin-upstreams")
	externalURL := s.Cfg.CPRExternalURL
	if externalURL == "" {
		externalURL = s.Cfg.CPRBaseURL
	}
	v := webui.AdminUpstreamsView{LayoutView: layout, Channel: "cpr", ChannelLabel: "codex-proxy-rs", IntegrationBackend: store.IntegrationBackendCPR, IntegrationBackendLabel: "codex-proxy-rs", CPR: &webui.CPRView{BaseURL: externalURL}}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	accounts, accountErr := s.CPR.ListAccounts(ctx)
	if accountErr != nil {
		v.CPR.Error = "CPR 账号列表暂时不可用"
		s.Logger.Warn("list CPR accounts", "error", accountErr)
	} else {
		for _, account := range accounts.Items {
			row := webui.CPRAccountView{ID: account.ID, Name: account.Name, Email: account.Email, Provider: account.Provider, Status: account.Status, Enabled: account.Enabled}
			row.StatusLabel = "已启用"
			if !account.Enabled {
				row.StatusLabel = "已停用"
			}
			for _, q := range account.Quota.Windows {
				percent := 0
				if q.RemainingPercent != nil {
					percent = int(*q.RemainingPercent + 0.5)
				} else if q.UsedPercent != nil {
					percent = int(100 - *q.UsedPercent + 0.5)
				}
				statusClass := "success"
				if percent < 20 {
					statusClass = "danger"
				} else if percent < 50 {
					statusClass = "warning"
				}
				reset := q.ResetAtDisplay
				if reset == "" {
					reset = q.ResetAt
				}
				row.Quotas = append(row.Quotas, webui.UpstreamAccountQuotaView{Label: firstNonEmpty(q.Label, q.WindowLabel, q.Key), RemainingPercent: percent, StatusClass: statusClass, ResetAt: reset})
			}
			v.CPR.Accounts = append(v.CPR.Accounts, row)
		}
	}
	keys, keyErr := s.CPR.ListClientKeys(ctx)
	if keyErr != nil {
		if v.CPR.Error == "" {
			v.CPR.Error = "CPR 客户端 Key 列表暂时不可用"
		}
		s.Logger.Warn("list CPR client keys", "error", keyErr)
	} else {
		v.CPR.TotalKeys = keys.Total
		for _, key := range keys.Items {
			v.CPR.Keys = append(v.CPR.Keys, webui.CPRKeyView{ID: key.ID, Name: key.Name, Label: key.Label, Prefix: key.Prefix, Enabled: key.Enabled, LastUsed: key.LastUsedAt})
		}
	}
	settings, settingsErr := s.CPR.GetRuntimeSettings(ctx)
	if settingsErr != nil {
		v.CPR.SettingsError = "CPR 模型与提供商配置暂时不可用"
		s.Logger.Warn("get CPR runtime settings", "error", settingsErr)
	} else {
		v.CPR.SettingsRevision = settings.ConfigRevision
		v.CPR.RotationStrategy = settings.RotationStrategy
		for requested, upstream := range settings.ModelMappings {
			v.CPR.ModelMappings = append(v.CPR.ModelMappings, webui.CPRModelMappingView{Requested: requested, Upstream: upstream})
		}
		sort.Slice(v.CPR.ModelMappings, func(i, j int) bool { return v.CPR.ModelMappings[i].Requested < v.CPR.ModelMappings[j].Requested })
		for provider, profile := range settings.ProviderRequestProfiles {
			data, marshalErr := json.Marshal(profile)
			if marshalErr != nil {
				continue
			}
			v.CPR.ProviderProfiles = append(v.CPR.ProviderProfiles, webui.CPRProviderProfileView{Provider: provider, JSON: string(data)})
		}
		sort.Slice(v.CPR.ProviderProfiles, func(i, j int) bool { return v.CPR.ProviderProfiles[i].Provider < v.CPR.ProviderProfiles[j].Provider })
	}
	s.loadClientModelView(r, &v)
	return v
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return "额度"
}

func (s *Server) adminIntegrationBackend(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		s.errorPage(w, r, http.StatusForbidden, "请求已失效", nil)
		return
	}
	backend := strings.ToLower(strings.TrimSpace(r.FormValue("backend")))
	if backend != store.IntegrationBackendCPAMP && backend != store.IntegrationBackendCPR {
		s.errorPage(w, r, http.StatusBadRequest, "接入后端无效", nil)
		return
	}
	if backend == store.IntegrationBackendCPR && s.CPR == nil {
		s.errorPage(w, r, http.StatusServiceUnavailable, "codex-proxy-rs 尚未配置", nil)
		return
	}
	if err := s.switchIntegrationBackend(r.Context(), backend); err != nil {
		s.errorPage(w, r, http.StatusBadGateway, "切换接入后端失败", err)
		return
	}
	s.audit(r, currentUser(r), "integration.backend.change", backend, "门户上游接入后端")
	http.Redirect(w, r, "/admin/upstreams?msg="+url.QueryEscape("已立即切换到 "+map[string]string{store.IntegrationBackendCPAMP: "CPA / CPAMP", store.IntegrationBackendCPR: "codex-proxy-rs"}[backend]), http.StatusSeeOther)
}

func (s *Server) switchIntegrationBackend(ctx context.Context, backend string) error {
	s.backendMu.Lock()
	defer s.backendMu.Unlock()
	if s.Keys == nil {
		return errors.New("门户 Key 服务未初始化")
	}
	current, currentErr := s.Store.IntegrationBackend(ctx)
	if currentErr != nil {
		current = store.IntegrationBackendCPAMP
	}
	upstream := s.Cfg.CPAUpstreamURL
	var api cpamp.API = s.CPAMP
	if backend == store.IntegrationBackendCPR {
		if s.CPR == nil {
			return errors.New("codex-proxy-rs 尚未配置")
		}
		upstream = s.Cfg.CPRBaseURL
		api = cpr.NewAdapter(s.CPR)
	}
	if api == nil {
		return errors.New("目标接入后端未初始化")
	}
	if s.Gateway != nil {
		if err := s.Gateway.SetUpstream(upstream); err != nil {
			return err
		}
	}
	if err := s.Store.SetIntegrationBackend(ctx, backend); err != nil {
		if s.Gateway != nil {
			rollback := s.Cfg.CPAUpstreamURL
			if current == store.IntegrationBackendCPR {
				rollback = s.Cfg.CPRBaseURL
			}
			_ = s.Gateway.SetUpstream(rollback)
		}
		return err
	}
	s.Keys.CPAMP = api
	s.Keys.InvalidateUpstreamReadCache()
	return nil
}

func (s *Server) adminCPRAccountStatus(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		s.errorPage(w, r, http.StatusForbidden, "请求已失效", nil)
		return
	}
	if s.CPR == nil {
		s.errorPage(w, r, http.StatusServiceUnavailable, "codex-proxy-rs 尚未配置", nil)
		return
	}
	enabled := r.FormValue("enabled") == "true"
	if err := s.CPR.SetAccountEnabled(r.Context(), r.PathValue("id"), enabled); err != nil {
		s.errorPage(w, r, http.StatusBadGateway, "更新 CPR 账号失败", err)
		return
	}
	s.audit(r, currentUser(r), "cpr.account.status", r.PathValue("id"), strconv.FormatBool(enabled))
	http.Redirect(w, r, "/admin/upstreams?msg="+url.QueryEscape("CPR 账号状态已更新"), http.StatusSeeOther)
}

func (s *Server) adminCPRAccountQuota(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		s.errorPage(w, r, http.StatusForbidden, "请求已失效", nil)
		return
	}
	if s.CPR == nil {
		s.errorPage(w, r, http.StatusServiceUnavailable, "codex-proxy-rs 尚未配置", nil)
		return
	}
	if _, err := s.CPR.RefreshAccountQuota(r.Context(), r.PathValue("id")); err != nil {
		s.errorPage(w, r, http.StatusBadGateway, "刷新 CPR 额度失败", err)
		return
	}
	http.Redirect(w, r, "/admin/upstreams?msg="+url.QueryEscape("CPR 额度已刷新"), http.StatusSeeOther)
}

func (s *Server) adminCPRKeyStatus(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		s.errorPage(w, r, http.StatusForbidden, "请求已失效", nil)
		return
	}
	if s.CPR == nil {
		s.errorPage(w, r, http.StatusServiceUnavailable, "codex-proxy-rs 尚未配置", nil)
		return
	}
	enabled := r.FormValue("enabled") == "true"
	if err := s.CPR.SetClientKeyEnabled(r.Context(), r.PathValue("id"), enabled); err != nil {
		s.errorPage(w, r, http.StatusBadGateway, "更新 CPR Key 状态失败", err)
		return
	}
	s.audit(r, currentUser(r), "cpr.client_key.status", r.PathValue("id"), strconv.FormatBool(enabled))
	http.Redirect(w, r, "/admin/upstreams?msg="+url.QueryEscape("CPR Key 状态已更新"), http.StatusSeeOther)
}

func (s *Server) adminCPRSettings(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		s.errorPage(w, r, http.StatusForbidden, "请求已失效", nil)
		return
	}
	if s.CPR == nil {
		s.errorPage(w, r, http.StatusServiceUnavailable, "codex-proxy-rs 尚未配置", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if err := r.ParseForm(); err != nil {
		s.errorPage(w, r, http.StatusBadRequest, "CPR 配置表单无效或过大", nil)
		return
	}
	settings, err := s.CPR.GetRuntimeSettings(r.Context())
	if err != nil {
		s.errorPage(w, r, http.StatusBadGateway, "读取 CPR 配置失败，未保存", err)
		return
	}
	mappings := map[string]string{}
	requested := r.PostForm["model_requested"]
	upstream := r.PostForm["model_upstream"]
	if len(requested) != len(upstream) {
		s.errorPage(w, r, http.StatusBadRequest, "模型映射表单不完整", nil)
		return
	}
	for i := range requested {
		key, value := strings.TrimSpace(requested[i]), strings.TrimSpace(upstream[i])
		if key == "" && value == "" {
			continue
		}
		if !domain.ValidClientModelID(key) || !domain.ValidClientModelID(value) {
			s.errorPage(w, r, http.StatusBadRequest, "模型映射名称无效", nil)
			return
		}
		if _, exists := mappings[key]; exists {
			s.errorPage(w, r, http.StatusBadRequest, "模型映射重复", nil)
			return
		}
		mappings[key] = value
	}
	profiles := map[string]map[string]any{}
	providers := r.PostForm["provider_name"]
	profileJSON := r.PostForm["provider_json"]
	if len(providers) != len(profileJSON) {
		s.errorPage(w, r, http.StatusBadRequest, "提供商配置表单不完整", nil)
		return
	}
	for i := range providers {
		provider := strings.TrimSpace(providers[i])
		text := strings.TrimSpace(profileJSON[i])
		if provider == "" && text == "" {
			continue
		}
		if !domain.ValidClientModelID(provider) {
			s.errorPage(w, r, http.StatusBadRequest, "提供商名称无效", nil)
			return
		}
		if text == "" {
			continue
		}
		var profile map[string]any
		if err := json.Unmarshal([]byte(text), &profile); err != nil || profile == nil {
			s.errorPage(w, r, http.StatusBadRequest, "提供商配置必须是 JSON 对象", nil)
			return
		}
		profiles[provider] = profile
	}
	settings.SetModelMappings(mappings)
	settings.SetProviderRequestProfiles(profiles)
	if err := s.CPR.UpdateRuntimeSettings(r.Context(), settings); err != nil {
		s.errorPage(w, r, http.StatusBadGateway, "保存 CPR 配置失败", err)
		return
	}
	s.audit(r, currentUser(r), "cpr.settings.update", "runtime", fmt.Sprintf("%d 个模型映射，%d 个提供商配置", len(mappings), len(profiles)))
	http.Redirect(w, r, "/admin/upstreams?msg="+url.QueryEscape("CPR 模型映射与提供商配置已保存"), http.StatusSeeOther)
}

func (s *Server) compatibleModelPanels(r *http.Request) []webui.AdminUpstreamsView {
	labels, err := s.Keys.CompatibleChannelLabels(r.Context())
	if err != nil {
		s.Logger.Warn("read compatible model summary channels", "error", err)
		return nil
	}
	var panels []webui.AdminUpstreamsView
	for channel, label := range labels {
		panel := webui.AdminUpstreamsView{
			Channel: channel, ChannelLabel: label + "（第三方）", SupportsReasoning: true,
		}
		s.loadUpstreamModelView(r, &panel)
		for _, model := range panel.Models {
			if model.Enabled {
				panels = append(panels, panel)
				break
			}
		}
	}
	sort.Slice(panels, func(i, j int) bool {
		if left, right := strings.ToLower(panels[i].ChannelLabel), strings.ToLower(panels[j].ChannelLabel); left != right {
			return left < right
		}
		return panels[i].Channel < panels[j].Channel
	})
	return panels
}

func (s *Server) adminUpstreamRefresh(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		s.errorPage(w, r, http.StatusForbidden, "请求已失效", nil)
		return
	}
	channel, err := service.NormalizeOAuthChannel(r.FormValue("channel"))
	if err != nil {
		s.errorPage(w, r, http.StatusBadRequest, "OAuth 渠道无效", nil)
		return
	}
	s.Keys.InvalidateUpstreamReadCache()
	message := "已请求刷新上游配置"
	if s.Keys.AGY != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 55*time.Second)
		if err := s.refreshAGYModels(ctx); err != nil {
			message = "已刷新上游配置，AGY 模型目录暂时无法读取"
		}
		if _, err := s.Keys.AGYQuota(ctx, true); err != nil {
			message = "已刷新上游配置，AGY 额度暂时无法读取"
		}
		cancel()
	}
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		clientConfigJSON(w, http.StatusOK, map[string]string{"message": message})
		return
	}
	http.Redirect(w, r, upstreamRedirectURL(channel, "msg", message), http.StatusSeeOther)
}

func (s *Server) adminUpstreamChannelView(r *http.Request, channel string, layout webui.LayoutView, showMessages bool) webui.AdminUpstreamsView {
	v := webui.AdminUpstreamsView{LayoutView: layout, Channel: channel, ChannelLabel: service.OAuthChannelLabel(channel), SupportsQuota: channel == "codex" || channel == "antigravity", SupportsReasoning: channel == "codex" || channel == "antigravity" || channel == "agy"}
	accounts, accountsErr := s.Keys.UpstreamAccounts(r.Context(), channel)
	if accountsErr == nil && len(accounts) == 0 && channel != "agy" {
		v.HideChannel = true
		if msg := strings.TrimSpace(r.URL.Query().Get("msg")); showMessages && msg != "" {
			v.Flash = &webui.FlashView{Kind: "success", Message: msg}
		}
		return v
	}
	v.SupportsIdentityCompatibility = channel != "" && channel != "codex" && channel != "agy"
	if v.SupportsIdentityCompatibility {
		enabled, err := s.Store.EnabledCodexIdentityChannels(r.Context())
		if err != nil {
			v.IdentityCompatibilityError = "指令兼容设置暂时不可用"
			s.Logger.Error("read Codex identity compatibility", "error", err)
		} else {
			v.IdentityCompatibilityEnabled = enabled[channel]
			v.IdentityCompatibilityReady = s.Cfg.GatewayListenAddr != ""
		}
	}
	quotas := map[string]service.UpstreamAccountQuota{}
	if accountsErr == nil && v.SupportsQuota {
		var quotaErr error
		quotas, quotaErr = s.Keys.UpstreamAccountQuotas(r.Context(), channel)
		if quotaErr != nil {
			v.QuotaError = "单账号额度暂时不可用"
			s.Logger.Error("list upstream account quotas", "error", quotaErr)
		}
	}
	if accountsErr != nil {
		v.Error = "上游账号暂时不可用"
		s.Logger.Error("list upstream accounts", "error", accountsErr)
	} else {
		for _, account := range accounts {
			row := webui.UpstreamAccountView{
				ID: account.ID, Name: account.Name, Account: account.Account,
				Provider: account.Provider, AuthIndex: account.AuthIndex,
				Disabled: account.Disabled, StatusLabel: "已启用",
			}
			if account.Disabled {
				row.StatusLabel = "已停用"
				row.QuotaStatus = "账号已停用"
				v.Disabled++
			} else {
				row.QuotaStatus = "额度等待同步"
				if !v.SupportsQuota {
					row.QuotaStatus = "该渠道暂未接入额度查询"
				}
				v.Enabled++
			}
			if quota, ok := quotas[account.ID]; ok {
				row.QuotaStatus = ""
				for _, window := range quota.Windows {
					label := upstreamAccountQuotaLabel(channel, window.Label, window.Period)
					plan := ""
					if channel == "codex" && !strings.EqualFold(strings.TrimSpace(window.PlanType), "unknown") {
						plan = strings.ToUpper(strings.TrimSpace(window.PlanType))
						if plan == "PROLITE" {
							plan = "Pro Lite"
						}
					}
					statusClass := "success"
					if window.RemainingPercent < 20 {
						statusClass = "danger"
					} else if window.RemainingPercent < 50 {
						statusClass = "warning"
					}
					row.Quotas = append(row.Quotas, webui.UpstreamAccountQuotaView{Label: label, Plan: plan, RemainingPercent: window.RemainingPercent, StatusClass: statusClass, ResetAt: s.formatTime(window.ResetAt)})
				}
				if channel == "antigravity" {
					row.QuotaGroups = groupAccountQuotaViews(row.Quotas)
				}
			}
			v.Accounts = append(v.Accounts, row)
		}
	}
	s.loadUpstreamModelView(r, &v)
	if msg := strings.TrimSpace(r.URL.Query().Get("msg")); showMessages && msg != "" {
		v.Flash = &webui.FlashView{Kind: "success", Message: msg}
	}
	if msg := strings.TrimSpace(r.URL.Query().Get("error")); showMessages && msg != "" {
		v.ModelError = msg
	}
	if msg := strings.TrimSpace(r.URL.Query().Get("preset_error")); showMessages && msg != "" {
		v.PresetError = msg
	}
	return v
}

func (s *Server) loadUpstreamModelView(r *http.Request, v *webui.AdminUpstreamsView) {
	channel := v.Channel
	models, wildcards, modelErr := s.Keys.OAuthModelSettings(r.Context(), channel)
	aliases, _, aliasErr := s.Keys.OAuthModelAliases(r.Context(), channel)
	var reasoningCaps map[string]string
	var reasoningErr error
	if v.SupportsReasoning {
		reasoningCaps, _, reasoningErr = s.Keys.OAuthReasoningCaps(r.Context(), channel)
	}
	aliasByModel := make(map[string][]string, len(aliases))
	keepOriginalByModel := make(map[string]bool, len(aliases))
	if aliasErr != nil {
		v.AliasError = "模型别名暂时不可用"
		s.Logger.Error("list OAuth model aliases", "error", aliasErr)
	} else {
		for _, alias := range aliases {
			modelID := strings.ToLower(alias.Name)
			aliasByModel[modelID] = append(aliasByModel[modelID], alias.Alias)
			keepOriginalByModel[modelID] = keepOriginalByModel[modelID] || alias.Fork
		}
	}
	if reasoningErr != nil {
		v.ReasoningError = "思考强度配置暂时不可用"
		s.Logger.Error("list OAuth reasoning caps", "error", reasoningErr)
	}
	if modelErr != nil {
		v.ModelError = "模型状态暂时不可用"
		s.Logger.Error("list OAuth model settings", "error", modelErr)
	} else {
		v.WildcardRules = wildcards
		for _, model := range models {
			modelAliases := aliasByModel[strings.ToLower(model.ID)]
			row := webui.OAuthModelView{ID: model.ID, AliasList: modelAliases, KeepOriginal: len(modelAliases) == 0 || keepOriginalByModel[strings.ToLower(model.ID)], Enabled: model.Enabled}
			if model.Enabled && v.SupportsReasoning {
				cap := reasoningCaps[strings.ToLower(model.ID)]
				if cap != "" {
					row.ReasoningCap = cap
					declared := false
					for _, level := range service.OAuthReasoningLevels(channel, model) {
						declared = declared || strings.EqualFold(cap, level)
					}
					if !declared {
						row.ReasoningCap += "（当前模型未声明）"
					} else if len(model.ThinkingLevels) == 0 {
						if budget, ok := service.OAuthReasoningBudget(channel, model, cap); ok {
							row.ReasoningCap = fmt.Sprintf("%s（%d tokens）", cap, budget)
						}
					}
				}
			}
			v.Models = append(v.Models, row)
		}
	}
}

func (s *Server) adminOAuthPresetApply(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		s.errorPage(w, r, http.StatusForbidden, "请求已失效", nil)
		return
	}
	channel, ok := s.upstreamChannel(w, r)
	if !ok {
		return
	}
	preset, err := s.Store.OAuthPreset(r.Context(), r.PathValue("id"))
	if err != nil {
		http.Redirect(w, r, upstreamRedirectURL(channel, "preset_error", "调用预设不存在"), http.StatusSeeOther)
		return
	}
	var snapshot service.OAuthPresetSnapshot
	if err := json.Unmarshal([]byte(preset.Payload), &snapshot); err != nil {
		http.Redirect(w, r, upstreamRedirectURL(channel, "preset_error", "调用预设内容无效"), http.StatusSeeOther)
		return
	}
	if err := service.ValidateOAuthPresetFormat(snapshot); err != nil {
		s.errorPage(w, r, http.StatusBadRequest, "调用预设内容无效", err)
		return
	}
	if err := s.Keys.ApplyOAuthPreset(r.Context(), snapshot); err != nil {
		s.Logger.Error("apply OAuth preset", "preset", preset.Name, "error", err)
		http.Redirect(w, r, upstreamRedirectURL(channel, "preset_error", err.Error()), http.StatusSeeOther)
		return
	}
	s.audit(r, currentUser(r), "oauth_preset.apply", preset.Name, "跨渠道；OAuth 模型、模型别名映射及思考强度上限")
	http.Redirect(w, r, upstreamRedirectURL(channel, "msg", "调用预设已应用"), http.StatusSeeOther)
}

func (s *Server) adminOAuthPresetDelete(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		s.errorPage(w, r, http.StatusForbidden, "请求已失效", nil)
		return
	}
	channel, ok := s.upstreamChannel(w, r)
	if !ok {
		return
	}
	preset, err := s.Store.OAuthPreset(r.Context(), r.PathValue("id"))
	if err != nil {
		http.Redirect(w, r, upstreamRedirectURL(channel, "preset_error", "调用预设不存在"), http.StatusSeeOther)
		return
	}
	if err := s.Store.DeleteOAuthPreset(r.Context(), preset.ID); err != nil {
		s.errorPage(w, r, http.StatusInternalServerError, "删除调用预设失败", err)
		return
	}
	s.audit(r, currentUser(r), "oauth_preset.delete", preset.Name, "跨渠道；已删除预设，不影响当前调用配置")
	http.Redirect(w, r, upstreamRedirectURL(channel, "msg", "调用预设已删除"), http.StatusSeeOther)
}

func (s *Server) adminUpstreamStatus(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		s.errorPage(w, r, http.StatusForbidden, "请求已失效", nil)
		return
	}
	channel, ok := s.upstreamChannel(w, r)
	if !ok {
		return
	}
	disabled := r.FormValue("disabled") == "true"
	account, err := s.Keys.SetUpstreamAccountDisabled(r.Context(), r.PathValue("id"), disabled, channel)
	if err != nil {
		s.Logger.Error("update upstream account status", "error", err)
		s.errorPage(w, r, http.StatusBadGateway, "更新上游账号失败，请刷新后重试", nil)
		return
	}
	action, message := "upstream.disable", "上游账号已停用"
	if !disabled {
		action, message = "upstream.enable", "上游账号已启用"
	}
	s.audit(r, currentUser(r), action, account.ID, account.Provider)
	http.Redirect(w, r, upstreamRedirectURL(channel, "msg", message), http.StatusSeeOther)
}

func (s *Server) adminRequests(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u := currentUser(r)
	if backend, err := s.Store.IntegrationBackend(r.Context()); err == nil && backend == store.IntegrationBackendCPR && s.CPR != nil {
		now := time.Now().UTC()
		events, usageErr := s.CPR.UsageEvents(r.Context(), now.AddDate(-10, 0, 0), now, 100)
		v := webui.AdminRequestsView{LayoutView: s.layout(u, currentToken(r), "全局日志", "admin-requests"), Shown: strconv.Itoa(len(events.Items)), Total: compactNumber(events.TotalCount)}
		if usageErr != nil {
			v.Error = "CPR 全局调用日志暂时不可用"
			s.Logger.Warn("list CPR usage records", "error", usageErr)
		}
		v.Requests = s.globalRequestViews(r.Context(), events.Items)
		_ = s.UI.Render(w, webui.PageAdminRequests, v)
		return
	}
	if r.URL.Query().Get("refresh") == "1" {
		if _, err := s.Keys.RefreshGlobalRequests(r.Context(), 100); err != nil {
			s.errorPage(w, r, http.StatusBadGateway, "刷新全局日志失败", err)
			return
		}
		http.Redirect(w, r, "/admin/requests", http.StatusSeeOther)
		return
	}
	events, err := s.Keys.GlobalRequests(r.Context(), 100)
	if events.TotalCount == 0 {
		events.TotalCount = int64(len(events.Items))
	}
	now := time.Now().UTC()
	events = s.supplementGatewayFailures(r.Context(), events, now.AddDate(-10, 0, 0), now, "", 100)
	v := webui.AdminRequestsView{LayoutView: s.layout(u, currentToken(r), "全局日志", "admin-requests"), Shown: strconv.Itoa(len(events.Items)), Total: compactNumber(events.TotalCount)}
	if err != nil {
		v.Error = "全局调用元数据暂时不可用"
		s.Logger.Warn("list global request metadata", "error", err)
	}
	if events.TotalCount == 0 && len(events.Items) > 0 {
		v.Total = strconv.Itoa(len(events.Items))
	}
	v.Requests = s.globalRequestViews(r.Context(), events.Items)
	_ = s.UI.Render(w, webui.PageAdminRequests, v)
}

func (s *Server) adminSystem(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet && r.URL.Query().Get("refresh") == "1" {
		http.Redirect(w, r, "/admin/system#audit", http.StatusSeeOther)
		return
	}
	if r.Method == http.MethodPost && !s.verifyCSRF(r) {
		s.errorPage(w, r, 403, "请求已失效", nil)
		return
	}
	scope := ""
	if r.Method == http.MethodPost {
		scope = r.FormValue("check_scope")
		if scope != "" && scope != "storage" && scope != "health" {
			s.errorPage(w, r, http.StatusBadRequest, "检查范围无效", nil)
			return
		}
	}
	u := currentUser(r)
	v := webui.AdminSystemView{LayoutView: s.layout(u, currentToken(r), "系统管理", "admin-system")}
	v.Resources = s.resourceView(r.Context())
	if msg := r.URL.Query().Get("resource_msg"); msg != "" {
		v.Flash = &webui.FlashView{Kind: "success", Message: msg}
	}
	if msg := r.URL.Query().Get("resource_error"); msg != "" {
		v.Flash = &webui.FlashView{Kind: "danger", Message: msg}
	}
	v.Backup = s.backupView()
	var next systemCheckSnapshot
	if scope != "health" {
		next.storage = append(next.storage, s.databaseHealthView(r.Context()), s.cpampDatabaseHealthView(r.Context()), s.captureHealthView())
		next.storage = append(next.storage, s.hostLogHealthViews()...)
		next.storageReady = true
	}
	if scope != "storage" {
		next.checks = append(next.checks, s.gatewayHealthView(r.Context()), s.modelUpstreamHealthView(r.Context()))
		next.retrying = s.Keys.Reconcile(r.Context()) != nil
		next.checks = append(next.checks, s.keyReconcileHealthView())
		next.healthReady = true
	}
	snapshot := s.mergeSystemChecks(next)
	if snapshot.storageReady {
		v.Storage = compactStorageViews(snapshot.storage)
	} else {
		names := []string{"门户 SQLite", "CPAMP SQLite", "交互记录存储", "CPA 主日志", "CPA 请求/响应日志", "容器运行日志"}
		if s.Keys != nil && s.Keys.AGY != nil {
			names = append(names, "AGY 数据")
		}
		v.Storage = compactStorageViews(uncheckedSystemViews(names...))
	}
	if snapshot.healthReady {
		v.Checks = snapshot.checks
		v.Retrying = snapshot.retrying
	} else {
		upstream := "CPA 上游"
		if s.Keys != nil && s.Keys.AGY != nil {
			upstream = "模型上游"
		}
		v.Checks = uncheckedSystemViews("模型网关", upstream, "Key 对账")
	}
	if v.Retrying {
		v.Messages = append(v.Messages, webui.NoticeView{Kind: "warning", Title: "Key 对账失败", Message: "系统会按计划继续重试。"})
	}
	items, auditErr := s.Store.ListAudit(r.Context(), 100, 0)
	if auditErr != nil {
		v.AuditError = "系统日志暂时不可用"
		s.Logger.Error("list audit log", "error", auditErr)
	} else {
		v.Entries = s.auditViews(r.Context(), items)
		v.Shown = strconv.Itoa(len(v.Entries))
		total := int64(len(items))
		if len(items) == 100 {
			var countErr error
			total, countErr = s.Store.CountAudit(r.Context())
			if countErr != nil {
				v.AuditError = "系统日志总数暂时不可用"
				s.Logger.Error("count audit log", "error", countErr)
			}
		}
		v.Total = compactNumber(total)
	}
	_ = s.UI.Render(w, webui.PageAdminSystem, v)
}
func healthView(name string, err error, d time.Duration, s *Server) webui.HealthCheckView {
	v := webui.HealthCheckView{Component: name, Status: "healthy", StatusLabel: "正常", Message: "检查通过", CheckedAt: s.formatTime(time.Now()), Latency: d.Round(time.Millisecond).String()}
	if err != nil {
		v.Status = "error"
		v.StatusLabel = "异常"
		v.Message = "暂时不可访问"
	}
	return v
}
