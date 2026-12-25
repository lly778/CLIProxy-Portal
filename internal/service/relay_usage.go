package service

import (
	"context"
	"database/sql"
	"errors"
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
}

func (k *Keys) RelaySyncStatus() RelaySyncStatus {
	k.relayUsage.mu.RLock()
	defer k.relayUsage.mu.RUnlock()
	return k.relayUsage.last
}

// Synchronize outside the user request path. Use a bounded window, a fixed
// end time per pass and overlapping cursors for long-running generations.
// Partially consumed pages are safe to retry because receipts have unique IDs.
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
	now := k.Now().UTC()
	changed, pending := false, false
	defer func() {
		if changed {
			k.invalidateUsage()
		}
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
	for _, r := range ready {
		if _, err = k.Store.ApplyRelayReceipt(ctx, r); err != nil {
			return err
		}
		changed = true
	}
	cursor, err := k.Store.RelayUsageCursor(ctx)
	if err != nil {
		return err
	}
	from := cursor.Add(-time.Hour)
	if cursor.IsZero() || cursor.After(now) {
		from = now.Add(-29 * 24 * time.Hour)
	}
	to := now
	if to.Sub(from) > 29*24*time.Hour {
		to = from.Add(29 * 24 * time.Hour)
	}
	var inventory map[string]relay.Entry

	// Keep an upper bound on work per cycle, even for large initial histories.
	for page := 1; page <= 50; page++ {
		p, err := k.Relay.UsageRecords(ctx, from, to, page)
		if err != nil {
			return err
		}
		if page == 1 && p.Total > 5000 {
			if to.Sub(from) < time.Minute {
				return errors.New("CPR 用量过于密集")
			}
			to = from.Add(to.Sub(from) / 2)
			if !cursor.IsZero() && !to.After(cursor) && cursor.Before(now) {
				// Very busy servers can exceed one batch during the normal
				// overlap alone. Reduce overlap to guarantee progress.
				from = cursor.Add(-time.Second)
				to = cursor.Add(now.Sub(cursor) / 2)
			}
			page = 0
			continue
		}
		for _, v := range p.Items {
			if !v.Final() {
				continue
			}
			u, err := v.Usage()
			if err != nil {
				return err
			}
			if v.CreatedAt.Before(from.Add(-time.Second)) || v.CreatedAt.After(to.Add(time.Second)) {
				return errors.New("CPR 用量超出查询范围")
			}
			done, hash, err := k.Store.RelayUsageIdentity(ctx, v.ID)
			if err != nil {
				return err
			}
			if done {
				continue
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
				if now.Sub(v.CreatedAt.Add(time.Duration(v.LatencyMS)*time.Millisecond)) < 90*time.Second {
					continue
				}
				d, err := k.Relay.UsageIdentity(ctx, v.ID)
				if err != nil {
					return err
				}
				if d.ResponseID != "" {
					r.ResponseID = "cpr:" + d.ResponseID
				}
				r.KeyHash, err = k.Store.RelayKeyHash(ctx, d.ClientAPIKeyID)
				if errors.Is(err, sql.ErrNoRows) {
					if inventory == nil {
						rows, e := k.Relay.Entries(ctx)
						if e != nil {
							return e
						}
						inventory = make(map[string]relay.Entry, len(rows))
						for _, row := range rows {
							inventory[row.ID] = row
						}
					}
					entry, ok := inventory[d.ClientAPIKeyID]
					if !ok {
						if err = k.Store.DeferRelayUsage(ctx, d.ClientAPIKeyID, r); err != nil {
							return err
						}
						continue
					}
					r.KeyHash, err = k.Relay.EntryDigest(ctx, entry)
					if err == nil {
						err = k.Store.BindRelayKey(ctx, d.ClientAPIKeyID, r.KeyHash)
					}
				}
				if err != nil {
					return err
				}
			}
			if _, err = k.Store.ApplyRelayReceipt(ctx, r); err != nil {
				return err
			}
			changed = true
		}
		if page*p.PageSize >= p.Total {
			pending = to.Before(now) || len(ready) == 100
			if to.Equal(cursor) && cursor.Equal(now) {
				return nil
			}
			if !to.After(cursor) && !cursor.After(now) {
				return errors.New("CPR 用量游标未推进")
			}
			return k.Store.SaveRelayUsageCursor(ctx, to)
		}
	}
	pending = true
	return nil
}

func (k *Keys) invalidateUsage() {
	k.cacheMu.Lock()
	k.cache = make(map[string]analyticsCache)
	k.cacheMu.Unlock()
	k.usageSource.mu.Lock()
	for _, s := range k.usageSource.scopes {
		s.entries = nil
		s.generation++
	}
	k.usageSource.mu.Unlock()
}
