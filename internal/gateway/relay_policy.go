package gateway

import (
	"bufio"
	"bytes"
	"cliproxy-portal/internal/service"
	"cliproxy-portal/internal/store"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strings"
)

var errRelayDisabled = errors.New("该模型已停用或未保留原名")

// Inspect metadata in the existing upload spool. Replacing a reasoning field
// must not require decoding a large prompt or image into memory.
func (g *Gateway) applyRelayPolicy(r *http.Request, m *requestMeasurement) (func(), error) {
	if r.Method == http.MethodGet {
		if model, ok := relayDetailModel(r.URL.Path); ok {
			policy, err := g.store.RelayPolicy(r.Context())
			if err != nil {
				return nil, err
			}
			if _, blocked := policy.Resolve(model); blocked {
				return nil, errRelayDisabled
			}
		}
		return nil, nil
	}
	if r.Method != "POST" {
		return nil, nil
	}
	p, e := g.store.RelayPolicy(r.Context())
	if e != nil {
		return nil, e
	}
	pathModel, action, gemini := relayGeminiAction(r.URL.Path)
	if gemini {
		if m != nil {
			m.requestedModel = pathModel
		}
		cap, blocked := p.Resolve(pathModel)
		if blocked {
			return nil, errRelayDisabled
		}
		if cap == "" || action == "countTokens" {
			return nil, nil
		}
	}
	if len(p) == 0 && !relayMediaPath(r.URL.Path) {
		return nil, nil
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
	if isRelayMultipart(r.Header.Get("Content-Type")) && relayMediaPath(r.URL.Path) {
		model, _, err := relayMultipartFields(io.NewSectionReader(f, 0, n), r.Header.Get("Content-Type"), false)
		if err != nil {
			return cleanup, errIdentityJSON
		}
		if m != nil {
			m.requestedModel = model
		}
		if _, blocked := p.Resolve(model); blocked {
			return cleanup, errRelayDisabled
		}
		return cleanup, nil
	}
	s := &identityJSON{ctx: r.Context(), file: f, r: bufio.NewReader(io.NewSectionReader(f, 0, n))}
	model := pathModel
	var start, end int64
	chat := r.URL.Path == "/v1/chat/completions"
	field := "reasoning"
	if chat {
		field = "reasoning_effort"
	} else if gemini {
		field = "generationConfig"
	} else if r.URL.Path == "/v1/messages" {
		field = "output_config"
	}
	fields := 0
	var geminiConfigSeen, insideConfig bool
	var configInsert int64
	var configFields int
	thinkingField := "thinkingConfig"
	seen := false
	e = s.object(func(k string) error {
		fields++
		if gemini && (k == "generation_config" || k == "generationConfig") {
			if geminiConfigSeen {
				return errIdentityJSON
			}
			geminiConfigSeen = true
			field = k
			if next, _ := s.peek(); next == '{' {
				// responseSchema may be large. Only materialize thinkingConfig.
				insideConfig = true
				err := s.object(func(name string) error {
					configFields++
					if name != "thinkingConfig" && name != "thinking_config" {
						return s.skip()
					}
					if start != 0 {
						return errIdentityJSON
					}
					thinkingField = name
					start = s.pos
					err := s.skip()
					end = s.pos
					return err
				})
				configInsert = s.pos - 1
				return err
			}
		}
		if k == "model" && !gemini {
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
	if e != nil || model == "" && !relayMediaPath(r.URL.Path) {
		return cleanup, errIdentityJSON
	}
	if m != nil {
		m.requestedModel = model
	}
	cap, blocked := p.Resolve(model)
	if blocked {
		return cleanup, errRelayDisabled
	}
	if cap == "" || relayMediaPath(r.URL.Path) || r.URL.Path == "/v1/messages/count_tokens" {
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
		if insideConfig {
			opts[thinkingField] = data
		} else if chat {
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
	var replacement []byte
	if gemini {
		updated, err := capGeminiThinking(opts, cap)
		if err != nil || !updated {
			return cleanup, err
		}
		if insideConfig {
			replacement = opts[thinkingField]
			if start == 0 {
				start, end = configInsert, configInsert
				prefix := ""
				if configFields > 0 {
					prefix = ","
				}
				replacement = append([]byte(prefix+"\""+thinkingField+"\":"), replacement...)
			}
		} else {
			replacement, _ = json.Marshal(opts)
		}
	} else {
		if service.WithinReasoningCap(effort, cap) {
			return cleanup, nil
		}
		replacement, _ = json.Marshal(cap)
		if !chat {
			opts["effort"] = replacement
			replacement, _ = json.Marshal(opts)
		}
	}
	if start == 0 {
		start = s.pos - 1
		end = start
		prefix := ""
		if fields > 0 {
			prefix = ","
		}
		replacement = append([]byte(prefix+"\""+field+"\":"), replacement...)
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

// Keep descriptions and extension fields while limiting client choices.
func capRelayMetadata(row map[string]json.RawMessage, cap string) error {
	var entries []json.RawMessage
	if data := row["supported_reasoning_levels"]; len(data) > 0 && string(data) != "null" {
		if err := json.Unmarshal(data, &entries); err != nil {
			return errIdentityJSON
		}
		allowed := make([]json.RawMessage, 0, len(entries))
		for _, raw := range entries {
			var level struct{ Effort string }
			if json.Unmarshal(raw, &level) != nil {
				_ = json.Unmarshal(raw, &level.Effort)
			}
			if service.WithinReasoningCap(level.Effort, cap) {
				allowed = append(allowed, raw)
			}
		}
		row["supported_reasoning_levels"], _ = json.Marshal(allowed)
	}
	var def string
	if json.Unmarshal(row["default_reasoning_level"], &def) == nil && def != "" && !service.WithinReasoningCap(def, cap) {
		row["default_reasoning_level"], _ = json.Marshal(cap)
	}
	return nil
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
			if field == "models" {
				id = "slug"
			}
			if field == "models" && row["slug"] == nil && row["name"] != nil {
				id = "name"
			}
			if json.Unmarshal(row[id], &name) != nil {
				return nil, errIdentityJSON
			}
			if id == "name" {
				name = strings.TrimPrefix(name, "models/")
			}
			rule := p[strings.ToLower(name)]
			names := append([]string{name}, rule.Aliases...)
			for _, public := range names {
				key := strings.ToLower(public)
				cap, hidden := p.Resolve(public)
				if hidden || seen[key] {
					continue
				}
				seen[key] = true
				item := maps.Clone(row)
				item[id], _ = json.Marshal(public)
				if id == "name" {
					item[id], _ = json.Marshal("models/" + public)
				}
				if id == "slug" && name != public {
					item["display_name"] = item[id]
				}
				if cap != "" {
					if err := capRelayMetadata(item, cap); err != nil {
						return nil, err
					}
				}
				raw, _ := json.Marshal(item)
				out = append(out, raw)
			}
		}
		env[field], _ = json.Marshal(out)
	}
	return json.Marshal(env)
}
