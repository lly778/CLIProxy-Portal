package relay

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"cliproxy-portal/internal/agy"
)

// Only decode fields used for accounting. Never retain replay, IP addresses,
// provider messages, credentials or headers from the administrator response.
type UsageRecord struct {
	ID, Route, LogicalOutcome, Model, RequestedModel, UpstreamModel string
	ReasoningEffort, UserAgent                                      string
	ClientStatusCode, UpstreamStatusCode                            int
	LatencyMS                                                       int64
	CreatedAt                                                       time.Time
	TokenDetails                                                    struct {
		InputTokens, OutputTokens, CachedInputTokens, ReasoningOutputTokens, TotalTokens *int64
	}
}
type UsagePage struct {
	Items                        []UsageRecord
	Total, CurrentPage, PageSize int
}
type UsageIdentity struct {
	ID, RequestID, ClientAPIKeyID, ResponseID string
}

func (r *Remote) UsageRecords(ctx context.Context, from, to time.Time, page int) (UsagePage, error) {
	q := url.Values{"status": {"all"}, "currentPage": {strconv.Itoa(page)}, "pageSize": {"100"}, "startTime": {from.UTC().Format(time.RFC3339Nano)}, "endTime": {to.UTC().Format(time.RFC3339Nano)}}
	var p UsagePage
	err := r.call(ctx, "/api/admin/usage/records?"+q.Encode(), nil, &p, "")
	if err == nil && (p.CurrentPage != page || p.PageSize < 1 || p.PageSize > 100 || p.Total < 0 || len(p.Items) > p.PageSize || (len(p.Items) == 0 && (page-1)*p.PageSize < p.Total)) {
		err = errors.New("CPR 用量分页不完整")
	}
	return p, err
}

func (r *Remote) UsageIdentity(ctx context.Context, id string) (UsageIdentity, error) {
	var out UsageIdentity
	err := r.call(ctx, "/api/admin/usage/records/detail?id="+url.QueryEscape(id), nil, &out, "")
	if err == nil && (out.ID != id || (out.RequestID != "" && out.RequestID != id) || len(out.ResponseID) > 512) {
		err = errors.New("CPR 用量标识不一致")
	}
	return out, err
}

func (v UsageRecord) Final() bool {
	switch v.LogicalOutcome {
	case "succeeded", "failed", "cancelled", "incomplete":
		return true
	}
	return false
}

func (v UsageRecord) Usage() (agy.Usage, error) {
	var u agy.Usage
	t := v.TokenDetails
	for _, dst := range []struct {
		p      *int64
		target *int64
	}{{t.InputTokens, &u.Input}, {t.OutputTokens, &u.Output}, {t.CachedInputTokens, &u.Cache}, {t.ReasoningOutputTokens, &u.Reasoning}, {t.TotalTokens, &u.Total}} {
		if dst.p != nil {
			if *dst.p < 0 || *dst.p > 1<<42 {
				return u, errors.New("CPR 用量字段超出范围")
			}
			*dst.target = *dst.p
		}
	}
	if v.ID == "" || len(v.ID) > 160 || strings.ContainsAny(v.ID, "\r\n\t ") || v.CreatedAt.IsZero() || len(v.Route) > 256 || len(v.RequestedModel) > 512 || len(v.UpstreamModel) > 512 || len(v.Model) > 512 || len(v.ReasoningEffort) > 64 || v.LatencyMS < 0 || v.LatencyMS > 7*86400000 {
		return u, errors.New("CPR 请求元数据异常")
	}
	u.Known = t.TotalTokens != nil || (t.InputTokens != nil && t.OutputTokens != nil)
	if t.TotalTokens == nil && u.Known {
		u.Total = u.Input + u.Output
	}
	return u, nil
}
