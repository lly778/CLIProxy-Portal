package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/security"
)

// UserRequests reads only recent metadata for keys owned by this user, including
// revoked keys. Full usage statistics and model-history pagination belong to Usage.
func (k *Keys) UserRequests(ctx context.Context, userID string, from time.Time, limit int) (cpamp.EventsResponse, error) {
	return k.userRequests(ctx, userID, from, limit, false)
}

func (k *Keys) RefreshUserRequests(ctx context.Context, userID string, from time.Time, limit int) (cpamp.EventsResponse, error) {
	return k.userRequests(ctx, userID, from, limit, true)
}

func (k *Keys) userRequests(ctx context.Context, userID string, from time.Time, limit int, refresh bool) (cpamp.EventsResponse, error) {
	limit = max(1, min(100, limit))
	now := k.Now()
	startKey := from.UnixMilli()
	if from.IsZero() || from.After(now) {
		startKey = 0 // the fallback is rolling, not a new cache scope on each call
		from = now.AddDate(-10, 0, 0)
	} else if from.UnixMilli() == now.UnixMilli() {
		// A newly created account can query within the same clock tick. Keep
		// its real lower bound and give the half-open query a nonempty range.
		now = time.UnixMilli(startKey + 1).UTC()
	}
	hashes, err := k.hashesForUser(ctx, userID)
	if err != nil {
		return cpamp.EventsResponse{}, err
	}
	// Never issue an unfiltered analytics request for users without keys.
	if len(hashes) == 0 {
		return cpamp.EventsResponse{Items: []cpamp.EventRow{}}, nil
	}
	// Let CacheTTL govern reuse instead of invalidating at every minute boundary.
	// The key set is included so newly issued keys immediately invalidate the cache.
	cacheKey := fmt.Sprintf("user-requests:%s:%d:%d:%s", userID, startKey, limit, security.SHA256(strings.Join(hashes, ",")))
	value, err := k.loadScopedAnalytics(ctx, cacheKey, k.usageScope(from, now, hashes), refresh, func(fetchCtx context.Context) (cpamp.AnalyticsResponse, error) {
		req := cpamp.AnalyticsRequest{
			FromMS: from.UnixMilli(), ToMS: now.UnixMilli(), NowMS: now.UnixMilli(), TimeZone: "Asia/Shanghai",
			Filters: cpamp.AnalyticsFilters{APIKeyHashes: hashes},
			Include: cpamp.AnalyticsInclude{EventsPage: &cpamp.EventsPage{Limit: limit}},
		}
		value, err := k.displayUsage(fetchCtx, req, refresh)
		if err != nil {
			return cpamp.AnalyticsResponse{}, err
		}
		if value.Events == nil {
			return cpamp.AnalyticsResponse{}, errors.New("cpamp user request events missing")
		}
		allowed := make(map[string]bool, len(hashes))
		for _, hash := range hashes {
			allowed[hash] = true
		}
		page := *value.Events
		page.Items = append([]cpamp.EventRow(nil), page.Items...)
		for _, event := range page.Items {
			if !allowed[event.APIKeyHash] {
				return cpamp.AnalyticsResponse{}, errors.New("cpamp user request events outside key scope")
			}
		}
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
