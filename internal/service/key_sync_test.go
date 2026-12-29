package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/domain"
	"cliproxy-portal/internal/relay"
)

type syncCPA struct {
	relayCPA
	offline bool
}

func (c *syncCPA) ListAPIKeys(context.Context) ([]string, error) {
	if c.offline {
		return nil, errors.New("offline")
	}
	return slices.Clone(c.keys), nil
}
func (c *syncCPA) RemoveAPIKey(_ context.Context, raw string) error {
	c.keys = slices.DeleteFunc(c.keys, func(s string) bool { return s == raw })
	return nil
}
func (c *syncCPA) Analytics(context.Context, cpamp.AnalyticsRequest) (cpamp.AnalyticsResponse, error) {
	return cpamp.AnalyticsResponse{}, nil
}

type syncCPR struct {
	mu                            sync.Mutex
	offline, failCreate, disabled bool
	raw, id                       string
	created, deleted              int
}

func (s *syncCPR) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offline {
		http.Error(w, "offline", 503)
		return
	}
	var body struct{ ID, CustomKey string }
	if r.Method == "POST" {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	var data any
	switch r.URL.Path {
	case "/api/admin/client-keys":
		var rows []relay.Entry
		if s.raw != "" {
			rows = append(rows, relay.Entry{ID: s.id, Prefix: s.raw[:6], Enabled: !s.disabled})
		}
		data = map[string]any{"items": rows, "total": len(rows)}
	case "/api/admin/client-keys/create":
		if s.failCreate || s.raw != "" {
			http.Error(w, "not created", 409)
			return
		}
		s.created++
		s.raw, s.id = body.CustomKey, fmt.Sprint(s.created)
		s.disabled = false
		data = map[string]string{"id": s.id}
	case "/api/admin/client-keys/reveal":
		if r.URL.Query().Get("id") != s.id {
			http.NotFound(w, r)
			return
		}
		data = map[string]string{"plaintextKey": s.raw}
	case "/api/admin/client-keys/delete", "/api/admin/client-keys/disable":
		if body.ID != s.id || s.raw == "" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/api/admin/client-keys/delete" {
			s.deleted++
			s.raw = ""
		} else {
			s.disabled = true
		}
	default:
		http.NotFound(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "code": 200})
}

func TestRevokeUnboundPortalCopy(t *testing.T) {
	ctx := t.Context()
	_, st := accountsForTest(t)
	r := &syncCPR{id: "imported", raw: "cpa_portal_imported"}
	s := httptest.NewServer(r)
	defer s.Close()
	k := NewKeys(st, nil)
	k.Relay, _ = relay.Open(s.URL, "test", true)
	rows, err := k.Relay.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.deleteRelayCopy(ctx, rows, cpamp.HashAPIKey("cpa_portal_other"), ""); err != nil || r.deleted != 0 {
		t.Fatal("prefix match must not authorize deletion", err)
	}
	if err := k.deleteRelayCopy(ctx, rows, cpamp.HashAPIKey(r.raw), ""); err != nil || r.deleted != 1 {
		t.Fatal("failed to remove verified copy", err)
	}
}

func TestSingleBackendKeyLifecycle(t *testing.T) {
	for _, cprOnly := range []bool{true, false} {
		t.Run(fmt.Sprintf("cprOnly=%v", cprOnly), func(t *testing.T) {
			ctx := t.Context()
			_, st := accountsForTest(t)
			now := time.Now().UTC()
			user := domain.User{ID: "one", Phone: "13900000000", Name: "Test", Role: domain.RoleUser, Status: domain.StatusApproved, PasswordHash: "hash", CreatedAt: now, UpdatedAt: now}
			if err := st.CreateUser(ctx, user); err != nil {
				t.Fatal(err)
			}
			c := &syncCPA{}
			r := &syncCPR{}
			s := httptest.NewServer(r)
			defer s.Close()
			open := func() *Keys {
				k := NewKeys(st, c)
				k.Relay, _ = relay.Open(s.URL, "test", cprOnly)
				return k
			}
			k := open()
			c.offline, r.offline = true, true
			if raw, _, err := k.Issue(ctx, user); err == nil || raw != "" {
				t.Fatal("issued without an available backend")
			}
			c.offline, r.offline = false, false
			old, first, err := k.Issue(ctx, user)
			if err != nil || old == "" || r.raw != old || !slices.Contains(c.keys, old) {
				t.Fatal("initial dual write", err)
			}
			c.offline, r.offline = cprOnly, !cprOnly
			if pending, err := k.Revoke(ctx, user); pending || err != nil {
				t.Fatal("offline revoke", err)
			}
			fresh, second, err := k.Issue(ctx, user)
			if err != nil || fresh == "" || old == fresh {
				t.Fatal("single backend issue", err)
			}
			if cprOnly && (r.raw != fresh || !slices.Contains(c.keys, old)) || !cprOnly && (r.raw != old || !slices.Contains(c.keys, fresh)) {
				t.Fatal("unexpected backend write")
			}
			if err := k.SyncRelay(ctx); err == nil {
				t.Fatal("sync should require both backends")
			}
			k = open()
			if n := k.SyncablePendingKeyCount(ctx); n != 0 {
				t.Fatalf("single backend advertised %d pending changes", n)
			}
			if err := k.Reconcile(ctx); err != nil || k.LastReconcileStatus().Difference == "" {
				t.Fatal("did not reconcile available backend", err)
			}
			if raw, err := k.rawKeyByHash(ctx, second.Hash); err != nil || raw != fresh {
				t.Fatal("failed to resolve new key", err)
			}
			if err := k.SwitchRelay(ctx, !cprOnly); err == nil {
				t.Fatal("switched to stale backend")
			}
			c.offline, r.offline = false, false
			if n := k.SyncablePendingKeyCount(ctx); n != 2 {
				t.Fatalf("after recovery got %d pending changes, want 2", n)
			}
			if err := k.Reconcile(ctx); err != nil || k.LastReconcileStatus().Difference == "" {
				t.Fatal("pending sync should be reported without retrying", err)
			}
			active, err := st.ActiveKey(ctx, user.ID)
			if err != nil || active.Hash != second.Hash {
				t.Fatal("reconciliation revoked pending key", err)
			}
			waiting, err := st.PendingKeys(ctx)
			if err != nil || len(waiting) != 2 || waiting[0].Hash != first.Hash || waiting[0].Status != "revoked" {
				t.Fatal("missing durable tombstone", err)
			}
			if !cprOnly {
				r.failCreate = true
				if err := k.SyncRelay(ctx); err == nil {
					t.Fatal("failed write reported success")
				}
				waiting, err = st.PendingKeys(ctx)
				if err != nil || len(waiting) != 1 || waiting[0].Hash != second.Hash {
					t.Fatal("lost pending retry")
				}
				r.failCreate = false
			}
			for range 2 {
				if err := k.SyncRelay(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if pending, err := k.revokeKey(ctx, user, first.Hash); err != nil || pending {
				t.Fatal(err)
			}
			if r.raw != fresh || r.created != 2 || r.deleted != 1 || !slices.Equal(c.keys, []string{fresh}) {
				t.Fatal("incorrect state after sync or stale retry")
			}
			if keys, err := st.PendingKeys(ctx); err != nil || len(keys) != 0 {
				t.Fatal("pending after sync", err)
			}
			if n := k.SyncablePendingKeyCount(ctx); n != 0 {
				t.Fatalf("after sync advertised %d pending changes", n)
			}
			c.offline, r.offline = true, true
			if pending, err := k.Revoke(ctx, user); !pending || err == nil {
				t.Fatal("both offline must retry")
			}
			c.offline, r.offline = false, false
			if pending, err := k.Revoke(ctx, user); pending || err != nil {
				t.Fatal("revoke on recovery", err)
			}
			c.offline, r.offline = cprOnly, !cprOnly
			if _, _, err := k.Issue(ctx, user); err != nil {
				t.Fatal("single backend issue before cancellation", err)
			}
			if pending, err := k.Revoke(ctx, user); pending || err != nil {
				t.Fatal("cancel unsynced key", err)
			}
			c.offline, r.offline = false, false
			if err := open().SyncRelay(ctx); err != nil || r.raw != "" || len(c.keys) != 0 {
				t.Fatal("recreated revoked key during sync", err)
			}
		})
	}
}
