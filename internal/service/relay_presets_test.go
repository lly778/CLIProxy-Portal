package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"cliproxy-portal/internal/cpamp"
	"cliproxy-portal/internal/domain"
	"cliproxy-portal/internal/relay"
)

type relayCPA struct {
	cpamp.API
	keys []string
}

func (c *relayCPA) ListAPIKeys(context.Context) ([]string, error) { return c.keys, nil }
func (c *relayCPA) AddAPIKey(_ context.Context, k string) error {
	c.keys = append(c.keys, k)
	return nil
}
func (c *relayCPA) RemoveAPIKey(_ context.Context, k string) error           { c.keys = nil; return nil }
func (c *relayCPA) ListAliases(context.Context) ([]cpamp.APIKeyAlias, error) { return nil, nil }
func (c *relayCPA) ReplaceAliases(_ context.Context, rows []cpamp.APIKeyAlias, _ []string, _ bool) ([]cpamp.APIKeyAlias, error) {
	return rows, nil
}
func (c *relayCPA) DeleteAlias(context.Context, string) error { return nil }

func TestSharedPortalKeyAndRelayEditor(t *testing.T) {
	_, st := accountsForTest(t)
	ctx := context.Background()
	now := time.Now().UTC()
	user := domain.User{ID: "usr_portal_test", Name: "Demo", Role: domain.RoleUser, Phone: "13800000000", PasswordHash: "hash", Status: domain.StatusApproved, CreatedAt: now, UpdatedAt: now}
	if e := st.CreateUser(ctx, user); e != nil {
		t.Fatal(e)
	}
	c := &relayCPA{}
	k := NewKeys(st, c)
	var raw string
	fail := true
	mapping := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any
		switch r.URL.Path {
		case "/api/admin/client-keys/create":
			if fail {
				w.WriteHeader(503)
				return
			}
			var request struct{ CustomKey string }
			json.NewDecoder(r.Body).Decode(&request)
			raw = request.CustomKey
			data = map[string]string{"id": "one"}
		case "/api/admin/client-keys":
			if raw == "" {
				data = map[string]any{"total": 0, "items": []any{}}
				break
			}
			data = map[string]any{"total": 1, "items": []any{map[string]any{"id": "one", "prefix": raw[:10], "enabled": true}}}
		case "/api/admin/client-keys/reveal":
			data = map[string]string{"plaintextKey": raw}
		case "/api/admin/client-keys/delete":
			raw = ""
		case "/api/admin/settings":
			data = map[string]any{"configRevision": 1, "modelMappings": mapping}
		case "/api/admin/settings/update":
			var body struct{ ModelMappings map[string]string }
			if e := json.NewDecoder(r.Body).Decode(&body); e != nil {
				t.Error(e)
			}
			mapping = body.ModelMappings
		case "/v1/models":
			if r.URL.Query().Get("client_version") != "" {
				fmt.Fprint(w, `{"models":[{"slug":"demo","supported_reasoning_levels":[{"effort":"high"}]}]}`)
			} else {
				fmt.Fprint(w, `{"data":[{"id":"demo"},{"id":"other"}]}`)
			}
			return
		default:
			t.Error(r.URL.Path)
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": data})
	}))
	defer server.Close()
	k.Relay, _ = relay.Open(server.URL, "admin", false)
	if _, _, e := k.Issue(ctx, user); e == nil || len(c.keys) != 0 {
		t.Fatal("failed registration did not roll back")
	}
	fail = false
	key, _, e := k.Issue(ctx, user)
	if e != nil || key == "" || key != raw || len(c.keys) != 1 || c.keys[0] != key {
		t.Fatal("dual issue", e)
	}
	k.Relay.Publish(true)
	snap, e := k.OAuthPresetSnapshot(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if len(snap.Channels) != 1 || snap.Channels[0].Channel != "cpr" {
		t.Fatal("unexpected channel")
	}
	rev := OAuthConfigurationRevision(snap)
	ch := &snap.Channels[0]
	ch.Aliases = []cpamp.OAuthModelAlias{{Name: "demo", Alias: "alternative"}}
	ch.ReasoningCaps = map[string]string{"demo": "high"}
	for i, m := range ch.Models {
		if m.ID == "other" {
			ch.Models[i].Enabled = false
		}
	}
	if e = k.ApplyOAuthConfiguration(ctx, snap, rev); e != nil {
		t.Fatal(e)
	}
	if mapping["alternative"] != "demo" {
		t.Fatal("missing native mapping")
	}
	loaded, e := k.OAuthPresetSnapshot(ctx)
	if e != nil || !OAuthPresetSnapshotsEqual(loaded, snap) {
		t.Fatal("editor round trip", e, loaded)
	}
	k.Relay.Publish(false)
	if _, e = k.Revoke(ctx, user); e != nil || len(c.keys) > 0 || raw != "" {
		t.Fatal("dual revoke", e)
	}
}
