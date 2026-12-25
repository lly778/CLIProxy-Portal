package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"strings"

	"cliproxy-portal/internal/service"
)

// Gemini expresses the effort under generationConfig. Preserve all unrelated
// fields and don't translate numeric token budgets into invented effort ranks.
func capGeminiThinking(config map[string]json.RawMessage, cap string) (bool, error) {
	key := "thinkingConfig"
	if config["thinking_config"] != nil {
		if config[key] != nil {
			return false, errIdentityJSON
		}
		key = "thinking_config"
	}
	opts := map[string]json.RawMessage{}
	if raw := config[key]; len(raw) > 0 {
		if json.Unmarshal(raw, &opts) != nil {
			return false, errIdentityJSON
		}
		if opts == nil {
			opts = map[string]json.RawMessage{}
		}
	}
	level, budget := "thinkingLevel", "thinkingBudget"
	if opts["thinking_level"] != nil {
		if opts[level] != nil {
			return false, errIdentityJSON
		}
		level = "thinking_level"
	}
	if opts["thinking_budget"] != nil {
		if opts[budget] != nil {
			return false, errIdentityJSON
		}
		budget = "thinking_budget"
	}
	var requested string
	if raw := opts[level]; len(raw) > 0 && json.Unmarshal(raw, &requested) != nil {
		return false, errIdentityJSON
	}
	if raw := opts[budget]; len(raw) > 0 {
		var n int64
		if json.Unmarshal(raw, &n) != nil || len(opts[level]) != 0 {
			return false, errIdentityJSON
		}
		if n == 0 {
			return false, nil
		}
		// A numeric budget cannot be compared to a named cap. Preserve the
		// disabled setting, otherwise use the permitted native level.
		delete(opts, budget)
	}
	if service.WithinReasoningCap(requested, cap) {
		return false, nil
	}
	switch cap {
	case "none":
		delete(opts, level)
		opts[budget] = json.RawMessage("0")
	case "minimal", "low", "medium", "high":
		opts[level], _ = json.Marshal(strings.ToUpper(cap))
	default:
		// Higher OpenAI-specific levels impose no additional Gemini limit.
		return false, nil
	}
	config[key], _ = json.Marshal(opts)
	return true, nil
}

func isRelayMultipart(ct string) bool {
	media, _, e := mime.ParseMediaType(ct)
	return e == nil && media == "multipart/form-data"
}

// The upload has already been spooled by the gateway. Read text metadata
// only, draining file parts directly without decoding images into memory.
func relayMultipartFields(src io.Reader, ct string, wantPrompt bool) (string, string, error) {
	_, params, err := mime.ParseMediaType(ct)
	if err != nil || params["boundary"] == "" {
		return "", "", errIdentityJSON
	}
	reader := multipart.NewReader(src, params["boundary"])
	var model, prompt string
	var modelSeen bool
	for {
		p, err := reader.NextPart()
		if err == io.EOF {
			return model, prompt, nil
		}
		if err != nil {
			return model, prompt, err
		}
		name := p.FormName()
		if name == "model" {
			if modelSeen || p.FileName() != "" {
				return "", "", errIdentityJSON
			}
			modelSeen = true
			b, err := io.ReadAll(io.LimitReader(p, 2049))
			if err != nil || len(b) > 2048 {
				return "", "", errIdentityJSON
			}
			model = strings.TrimSpace(string(b))
		} else if wantPrompt && name == "prompt" && p.FileName() == "" {
			b, e := io.ReadAll(io.LimitReader(p, CaptureLimit))
			if e != nil {
				return model, prompt, e
			}
			prompt = string(b)
		}
		if err := p.Close(); err != nil {
			return model, prompt, err
		}
	}
}

func relayMediaEvents(data []byte, ct string) (string, []RecordEvent) {
	var model string
	var events []RecordEvent
	add := func(text string) {
		if text != "" && !mediaData(text) {
			events = append(events, textRecord("user", text)...)
		}
	}
	if isRelayMultipart(ct) {
		name, prompt, _ := relayMultipartFields(bytes.NewReader(data), ct, true)
		add(prompt)
		return name, events
	}
	var payload struct {
		Model, Prompt string
		Input         json.RawMessage
	}
	if json.Unmarshal(data, &payload) != nil {
		return "", nil
	}
	model = payload.Model
	add(payload.Prompt)
	var input string
	if json.Unmarshal(payload.Input, &input) == nil {
		add(input)
	} else {
		var items []string
		if json.Unmarshal(payload.Input, &items) == nil {
			for _, s := range items {
				add(s)
			}
		}
	}
	return model, events
}
