package gateway

import (
	"bufio"
	"bytes"
	"cliproxy-portal/internal/service"
	"cliproxy-portal/internal/store"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

var errRelayDisabled = errors.New("该模型已停用或未保留原名")

// Inspect metadata in the existing upload spool. Replacing a reasoning field
// must not require decoding a large prompt or image into memory.
func (g *Gateway) applyRelayPolicy(r *http.Request, m *requestMeasurement) (func(), error) {
	if r.Method != "POST" || (!isDialoguePath(r.Method, r.URL.Path) && r.URL.Path != "/v1/responses/compact") {
		return nil, nil
	}
	p, e := g.store.RelayPolicy(r.Context())
	if e != nil || len(p) == 0 {
		return nil, e
	}
	b, ok := r.Body.(*spooledBody)
	var cleanup func()
	if !ok {
		sp := g.identitySpools()
		cleanup = sp.close
		f, e := sp.create()
		if e != nil {
			return cleanup, e
		}
		n, e := identityCopy(r.Context(), f, r.Body)
		r.Body.Close()
		if e != nil {
			return cleanup, e
		}
		b = &spooledBody{Reader: io.NewSectionReader(f, 0, n), wire: f, size: n, spools: sp}
		r.Body = b
		b.decoded, b.decodedSize, e = decodeIdentitySpool(r.Context(), sp, f, n, r.Header.Get("Content-Encoding"))
		if e != nil {
			return cleanup, e
		}
	}
	if b.decoded == nil {
		return cleanup, errIdentityJSON
	}
	f, n := b.decoded, b.decodedSize
	s := &identityJSON{ctx: r.Context(), file: f, r: bufio.NewReader(io.NewSectionReader(f, 0, n))}
	var model string
	var start, end int64
	chat := r.URL.Path == "/v1/chat/completions"
	field := "reasoning"
	if chat {
		field = "reasoning_effort"
	}
	seen := false
	e = s.object(func(k string) error {
		if k == "model" {
			if seen {
				return errIdentityJSON
			}
			seen = true
			var e error
			model, e = s.metadata(2048)
			return e
		}
		if k != field {
			return s.skip()
		}
		if start != 0 {
			return errIdentityJSON
		}
		start = s.pos
		e := s.skip()
		end = s.pos
		return e
	})
	if e != nil || model == "" {
		return cleanup, errIdentityJSON
	}
	if m != nil {
		m.requestedModel = model
	}
	cap, blocked := p.Resolve(model)
	if blocked {
		return cleanup, errRelayDisabled
	}
	if cap == "" {
		return cleanup, nil
	}
	opts := map[string]json.RawMessage{}
	var effort string
	if start != 0 {
		if end-start > 65536 {
			return cleanup, errIdentityJSON
		}
		data := make([]byte, end-start)
		if _, e = f.ReadAt(data, start); e != nil {
			return cleanup, e
		}
		if chat {
			if json.Unmarshal(data, &effort) != nil {
				return cleanup, errIdentityJSON
			}
		} else {
			if json.Unmarshal(data, &opts) != nil {
				return cleanup, errIdentityJSON
			}
			if opts == nil {
				opts = map[string]json.RawMessage{}
			}
			if v := opts["effort"]; v != nil && json.Unmarshal(v, &effort) != nil {
				return cleanup, errIdentityJSON
			}
		}
	}
	if service.WithinReasoningCap(effort, cap) {
		return cleanup, nil
	}
	replacement, _ := json.Marshal(cap)
	if !chat {
		opts["effort"] = replacement
		replacement, _ = json.Marshal(opts)
	}
	if start == 0 {
		start = s.pos - 1
		end = start
		replacement = append([]byte(",\""+field+"\":"), replacement...)
	}
	r.Body = io.NopCloser(io.MultiReader(io.NewSectionReader(f, 0, start), bytes.NewReader(replacement), io.NewSectionReader(f, end, n-end)))
	r.ContentLength = n - (end - start) + int64(len(replacement))
	r.TransferEncoding = nil
	r.GetBody = nil
	for _, h := range []string{"Content-Encoding", "Content-Length", "Content-MD5", "Digest"} {
		r.Header.Del(h)
	}
	return cleanup, nil
}

// Preserve rich Codex metadata when projecting aliases into either model list.
func relayModelList(data []byte, p store.RelayPolicy) ([]byte, error) {
	if len(p) == 0 {
		return data, nil
	}
	var env map[string]json.RawMessage
	if e := json.Unmarshal(data, &env); e != nil {
		return nil, e
	}
	for field, id := range map[string]string{"data": "id", "models": "slug"} {
		if env[field] == nil {
			continue
		}
		var rows []map[string]json.RawMessage
		if e := json.Unmarshal(env[field], &rows); e != nil {
			return nil, e
		}
		out := []json.RawMessage{}
		seen := map[string]bool{}
		for _, row := range rows {
			var name string
			if json.Unmarshal(row[id], &name) != nil {
				return nil, errIdentityJSON
			}
			rule := p[strings.ToLower(name)]
			names := append([]string{name}, rule.Aliases...)
			for _, public := range names {
				key := strings.ToLower(public)
				_, hidden := p.Resolve(public)
				if hidden || seen[key] {
					continue
				}
				seen[key] = true
				row[id], _ = json.Marshal(public)
				if id == "slug" && name != public {
					row["display_name"] = row[id]
				}
				raw, _ := json.Marshal(row)
				out = append(out, raw)
			}
		}
		env[field], _ = json.Marshal(out)
	}
	return json.Marshal(env)
}
