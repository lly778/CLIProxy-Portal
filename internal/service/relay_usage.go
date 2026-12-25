package service

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"cliproxy-portal/internal/relay"
	"cliproxy-portal/internal/store"
)

type RelaySyncStatus struct {
	CheckedAt       time.Time
	Failed, Pending bool
	Summary         store.RelayUsageSummary
}
type relayUsageState struct {
	mu      sync.RWMutex
	running bool
	last    RelaySyncStatus
	// Only the single running pass touches the following checkpoints.
	lastReview, reviewFrom, reviewTo time.Time
	waiting                          map[time.Time]struct{}
}

func (k *Keys) RelaySyncStatus() RelaySyncStatus {
	k.relayUsage.mu.RLock()
	defer k.relayUsage.mu.RUnlock()
	return k.relayUsage.last
}

const (
	relayOverlap        = 2 * time.Minute
	relayReviewInterval = 15 * time.Minute
	relayLateWindow     = time.Hour
	relayPageBudget     = 50
)

type relayUsagePass struct {
	*Keys
	now       time.Time
	changes   usageChanges
	inventory map[string]relay.Entry
	pages     int
}

// Keep the durable cursor on the newest fully imported time range. Only one
// pass runs at a time. Idempotent inserts let a failed pass safely resume.
func (k *Keys) SyncRelayUsage(parent context.Context) (result error) {
	if k.Relay == nil {
		return nil
	}
	state := &k.relayUsage
	state.mu.Lock()
	if state.running {
		state.mu.Unlock()
		return nil
	}
	state.running = true
	state.mu.Unlock()
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	now := k.Now().UTC().Truncate(time.Millisecond)
	pass := relayUsagePass{Keys: k, now: now, changes: make(usageChanges)}
	pending := false
	defer func() {
		k.invalidateUsage(pass.changes)
		summary, err := k.Store.RelayUsageSummary(parent, now.Add(-24*time.Hour))
		if result == nil {
			result = err
		}
		state.mu.Lock()
		state.last = RelaySyncStatus{CheckedAt: k.Now().UTC(), Failed: result != nil, Pending: pending, Summary: summary}
		state.running = false
		state.mu.Unlock()
	}()
	ready, err := k.Store.BoundRelayReceipts(ctx)
	if err != nil {
		return err
	}
	pending = len(ready) == 100
	for _, r := range ready {
		if err := pass.apply(ctx, r); err != nil {
			return err
		}
	}
	cursor, err := k.Store.RelayUsageCursor(ctx)
	if err != nil {
		return err
	}
	if state.waiting == nil || cursor.After(now) {
		state.waiting = make(map[time.Time]struct{})
		state.lastReview, state.reviewFrom, state.reviewTo = time.Time{}, time.Time{}, time.Time{}
	}
	// Cover the 90-second gateway flush grace period without reloading an
	// hour of completed requests every minute.
	from := cursor.Add(-relayOverlap)
	if cursor.IsZero() || cursor.After(now) {
		from = now.Add(-29 * 24 * time.Hour)
	}
	if !cursor.Equal(now) {
		to := now
		if to.Sub(from) > 29*24*time.Hour {
			to = from.Add(29 * 24 * time.Hour)
		}
		end, err := pass.readWindow(ctx, from, to, cursor)
		if err != nil {
			return err
		}
		if !end.After(from) || !end.After(cursor) && cursor.Before(now) {
			pending = true
			return nil
		}
		if err = k.Store.SaveRelayUsageCursor(ctx, end); err != nil {
			return err
		}
		if end.Before(now) {
			pending = true
			return nil
		}
	}
	// Backfill late arrivals independently of the live cursor, including after
	// a restart. Bound each pass and continue dense historical windows later.
	if state.reviewTo.IsZero() && (state.lastReview.IsZero() || now.Sub(state.lastReview) >= relayReviewInterval) {
		start := state.lastReview.Add(-relayLateWindow)
		if state.lastReview.IsZero() {
			start = cursor.Add(-relayLateWindow - relayReviewInterval)
		}
		if !cursor.IsZero() && !cursor.After(now) && start.Before(from) {
			state.reviewFrom, state.reviewTo = start, from
		}
		state.lastReview = now
	}
	var reviewedFrom, reviewedTo time.Time
	if !state.reviewTo.IsZero() {
		reviewedFrom, reviewedTo = state.reviewFrom, state.reviewTo
		end, err := pass.readWindow(ctx, state.reviewFrom, state.reviewTo, time.Time{})
		if err != nil {
			return err
		}
		state.reviewFrom = end
		if end.Before(state.reviewTo) {
			pending = true
			return nil
		}
		state.reviewTo = time.Time{}
	}
	// Follow long generations by their start minute. A single slow response
	// should never pull the entire live window back to its start time.
	var older []time.Time
	for minute := range state.waiting {
		if minute.Before(now.Add(-relayLateWindow - relayReviewInterval)) {
			delete(state.waiting, minute)
		} else if minute.Before(from) && (minute.Before(reviewedFrom) || minute.Add(time.Minute).After(reviewedTo)) {
			older = append(older, minute)
		}
	}
	slices.SortFunc(older, time.Time.Compare)
	for _, minute := range older {
		if pass.pages >= relayPageBudget {
			pending = true
			break
		}
		if _, err := pass.readWindow(ctx, minute, minute.Add(time.Minute), time.Time{}); err != nil {
			return err
		}
	}
	return nil
}

// readWindow returns the exclusive upper bound of the fully consumed prefix.
// Keep a fixed end during pagination and never advance on a partial page.
func (p *relayUsagePass) readWindow(ctx context.Context, from, to, cursor time.Time) (time.Time, error) {
	waiting := make(map[time.Time]struct{})
	for page := 1; p.pages < relayPageBudget; {
		records, err := p.Relay.UsageRecords(ctx, from, to, page)
		if err != nil {
			return from, err
		}
		p.pages++
		if page == 1 && records.Total > (relayPageBudget-p.pages+1)*records.PageSize {
			if to.Sub(from) <= time.Second {
				if records.Total > relayPageBudget*records.PageSize {
					return from, errors.New("CPR 用量过于密集")
				}
				return from, nil
			}
			mid := from.Add(to.Sub(from) / 2).Truncate(time.Millisecond)
			if cursor.After(from) && cursor.Before(to) && !mid.After(cursor) {
				// Avoid spending the entire page budget on a dense overlap.
				// The separate late-arrival review still covers that prefix.
				from = cursor
			} else {
				to = mid
			}
			continue
		}
		if err := p.importPage(ctx, records.Items, from, to, waiting); err != nil {
			return from, err
		}
		if page*records.PageSize >= records.Total {
			for minute := range p.relayUsage.waiting {
				if !minute.Before(from) && !minute.Add(time.Minute).After(to) {
					delete(p.relayUsage.waiting, minute)
				}
			}
			for minute := range waiting {
				p.relayUsage.waiting[minute] = struct{}{}
			}
			return to, nil
		}
		page++
	}
	return from, nil
}

func (p *relayUsagePass) apply(ctx context.Context, r store.RelayReceipt) error {
	_, at, err := p.Store.RecordRelayReceipt(ctx, r)
	if err == nil {
		p.changes.add(r.KeyHash, at)
	}
	return err
}

func (p *relayUsagePass) importPage(ctx context.Context, items []relay.UsageRecord, from, to time.Time, waiting map[time.Time]struct{}) error {
	ids := make([]string, 0, len(items))
	for _, v := range items {
		if v.CreatedAt.Before(from.Add(-time.Second)) || v.CreatedAt.After(to.Add(time.Second)) {
			return errors.New("CPR 用量超出查询范围")
		}
		if !v.Final() {
			waiting[v.CreatedAt.UTC().Truncate(time.Minute)] = struct{}{}
			continue
		}
		ids = append(ids, v.ID)
	}
	missing, err := p.Store.MissingRelayUsage(ctx, ids)
	if err != nil {
		return err
	}
	for _, v := range items {
		hash, needed := missing[v.ID]
		if !needed || !v.Final() {
			continue
		}
		delete(missing, v.ID)
		u, err := v.Usage()
		if err != nil {
			return err
		}
		actual := v.UpstreamModel
		if actual == "" {
			actual = v.Model
		}
		if actual == "" {
			actual = v.RequestedModel
		}
		if actual == "" {
			actual = "未记录实际模型"
		}
		r := store.RelayReceipt{ID: v.ID, KeyHash: hash, Model: actual, Requested: v.RequestedModel, Effort: v.ReasoningEffort, Path: v.Route, Status: v.ClientStatusCode, UpstreamStatus: v.UpstreamStatusCode, StartedMS: v.CreatedAt.UnixMilli(), DurationMS: v.LatencyMS, Outcome: v.LogicalOutcome, Usage: u}
		if r.Path == "" {
			r.Path = "/v1/responses"
		}
		if len(v.UserAgent) > 512 {
			v.UserAgent = v.UserAgent[:512]
		}
		r.Agent = strings.Join(strings.Fields(strings.ToValidUTF8(v.UserAgent, "")), " ")
		if r.KeyHash == "" {
			// Give the gateway a chance to flush, then use the native detail API to
			// identify old or direct calls by key ID. Names and prefixes are unsafe.
			if p.now.Sub(v.CreatedAt.Add(time.Duration(v.LatencyMS)*time.Millisecond)) < 90*time.Second {
				waiting[v.CreatedAt.UTC().Truncate(time.Minute)] = struct{}{}
				continue
			}
			d, err := p.Relay.UsageIdentity(ctx, v.ID)
			if err != nil {
				return err
			}
			if d.ResponseID != "" {
				r.ResponseID = "cpr:" + d.ResponseID
			}
			r.KeyHash, err = p.Store.RelayKeyHash(ctx, d.ClientAPIKeyID)
			if errors.Is(err, sql.ErrNoRows) {
				if p.inventory == nil {
					rows, e := p.Relay.Entries(ctx)
					if e != nil {
						return e
					}
					p.inventory = make(map[string]relay.Entry, len(rows))
					for _, row := range rows {
						p.inventory[row.ID] = row
					}
				}
				entry, ok := p.inventory[d.ClientAPIKeyID]
				if !ok {
					if err = p.Store.DeferRelayUsage(ctx, d.ClientAPIKeyID, r); err != nil {
						return err
					}
					continue
				}
				r.KeyHash, err = p.Relay.EntryDigest(ctx, entry)
				if err == nil {
					err = p.Store.BindRelayKey(ctx, d.ClientAPIKeyID, r.KeyHash)
				}
			}
			if err != nil {
				return err
			}
		}
		if err := p.apply(ctx, r); err != nil {
			return err
		}
	}
	return nil
}
