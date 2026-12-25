package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"cliproxy-portal/internal/cpamp"
)

type analyticsFlight struct {
	done    chan struct{}
	value   cpamp.AnalyticsResponse
	err     error
	refresh bool
	scope   usageScope
}

// Keep dependencies even for an empty result. A first request by a previously
// idle key must invalidate its own log as well as the global statistics.
type usageScope struct {
	hashes       []string
	fromMS, toMS int64
}

func (k *Keys) usageScope(from, to time.Time, hashes []string) usageScope {
	scope := usageScope{hashes: slices.Clone(hashes), fromMS: from.UnixMilli(), toMS: to.UnixMilli()}
	// Rolling views can be reused after their original end time.
	if !to.Before(k.Now().Add(-time.Minute)) {
		scope.toMS = 0
	}
	return scope
}

type usageChanges map[string]struct{ first, last int64 }

func (changes usageChanges) add(hash string, at int64) {
	if at <= 0 {
		return
	}
	span := changes[hash]
	if span.first == 0 || at < span.first {
		span.first = at
	}
	span.last = max(at, span.last)
	changes[hash] = span
}

func (changes usageChanges) affects(scope usageScope) bool {
	overlaps := func(first, last int64) bool {
		return last >= scope.fromMS && (scope.toMS == 0 || first < scope.toMS)
	}
	if scope.hashes == nil {
		for _, span := range changes {
			if overlaps(span.first, span.last) {
				return true
			}
		}
	} else {
		for _, hash := range scope.hashes {
			if span, ok := changes[hash]; ok && overlaps(span.first, span.last) {
				return true
			}
		}
	}
	return false
}

// Invalidate the shared source first, then the derived pages. A read that
// started before the commit may finish, but cannot publish an old snapshot
// into either cache or remove a newer in-flight query.
func (k *Keys) invalidateUsage(changes usageChanges) {
	if len(changes) == 0 {
		return
	}
	k.usageSource.mu.Lock()
	for _, s := range k.usageSource.scopes {
		if changes.affects(s.scope) {
			s.entries = nil
			s.generation++
		}
	}
	k.usageSource.mu.Unlock()
	k.cacheMu.Lock()
	defer k.cacheMu.Unlock()
	for key, entry := range k.cache {
		if changes.affects(entry.scope) {
			delete(k.cache, key)
		}
	}
	for key, flight := range k.analyticsFlights {
		if changes.affects(flight.scope) {
			delete(k.analyticsFlights, key)
		}
	}
}

// Model statistics do not depend on the number of preview rows a page shows.
// Reuse one complete aggregation, then give each page its own bounded preview.
func analyticsPreview(value cpamp.AnalyticsResponse, limit int) cpamp.AnalyticsResponse {
	if limit <= 0 || value.Events == nil {
		value.Events = nil
		return value
	}
	page := *value.Events
	limit = min(limit, 100, len(page.Items))
	page.Items = append([]cpamp.EventRow(nil), page.Items[:limit]...)
	value.Events = &page
	return value
}

// Rolling UI ranges reuse results for CacheTTL rather than expiring at every
// wall-clock minute. Historical ranges retain their exact boundaries; range
// length, granularity and local date prevent incompatible cache reuse.
func analyticsRangeKey(now, from, to time.Time) string {
	span := to.Sub(from)
	nearNow := !to.Before(now.Add(-time.Minute)) && !to.After(now.Add(time.Second))
	if nearNow && (span == 24*time.Hour || span == 7*24*time.Hour || span == 30*24*time.Hour) {
		date := to.In(time.FixedZone("Asia/Shanghai", 8*60*60)).Format("2006-01-02")
		return fmt.Sprintf("rolling:%d:%s:%s", span, usageGranularity(from, to), date)
	}
	return fmt.Sprintf("fixed:%d:%d:%s", from.UnixMilli(), to.UnixMilli(), usageGranularity(from, to))
}

// loadAnalytics shares one bounded query among callers for the same scope.
// Cancelling a page load releases that waiter without cancelling other pages.
// Only successful results enter the cache. Explicit refreshes bypass cached
// values but can join an existing query fetching fresh data for that scope.
func (k *Keys) loadAnalytics(ctx context.Context, key string, refresh bool, fetch func(context.Context) (cpamp.AnalyticsResponse, error)) (cpamp.AnalyticsResponse, error) {
	return k.loadScopedAnalytics(ctx, key, usageScope{}, refresh, fetch)
}

func (k *Keys) loadScopedAnalytics(ctx context.Context, key string, scope usageScope, refresh bool, fetch func(context.Context) (cpamp.AnalyticsResponse, error)) (cpamp.AnalyticsResponse, error) {
	if err := ctx.Err(); err != nil {
		return cpamp.AnalyticsResponse{}, err
	}
	k.cacheMu.Lock()
	if !refresh && k.CacheTTL > 0 {
		if entry, ok := k.cache[key]; ok && k.Now().Before(entry.expiresAt) {
			k.cacheMu.Unlock()
			return entry.value, nil
		}
		delete(k.cache, key)
	}
	if k.analyticsFlights == nil {
		k.analyticsFlights = make(map[string]*analyticsFlight)
	}
	flight := k.analyticsFlights[key]
	if flight != nil && refresh && !flight.refresh {
		// A manual refresh must be able to force full model reconciliation,
		// even when an automatic incremental query is already in progress.
		k.cacheMu.Unlock()
		select {
		case <-ctx.Done():
			return cpamp.AnalyticsResponse{}, ctx.Err()
		case <-flight.done:
			return k.loadScopedAnalytics(ctx, key, scope, true, fetch)
		}
	}
	if flight == nil {
		flight = &analyticsFlight{done: make(chan struct{}), refresh: refresh, scope: scope}
		k.analyticsFlights[key] = flight
		go func() {
			fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
			defer cancel()
			var value cpamp.AnalyticsResponse
			var err error
			defer func() {
				if recover() != nil {
					value = cpamp.AnalyticsResponse{}
					err = errors.New("analytics query failed")
				}
				k.cacheMu.Lock()
				flight.value, flight.err = value, err
				if k.analyticsFlights[key] == flight {
					if err == nil && !value.PortalOnly && value.RequestLogNote == "" && (value.RequestLogData == nil || value.RequestLogData.Note == "") && (value.TimingStats == nil || value.TimingStats.Note == "") {
						k.putCacheLocked(key, value, scope)
					}
					delete(k.analyticsFlights, key)
				}
				close(flight.done)
				k.cacheMu.Unlock()
			}()
			value, err = fetch(fetchCtx)
			if err == nil {
				err = fetchCtx.Err()
			}
		}()
	}
	k.cacheMu.Unlock()
	select {
	case <-ctx.Done():
		return cpamp.AnalyticsResponse{}, ctx.Err()
	case <-flight.done:
		return flight.value, flight.err
	}
}
