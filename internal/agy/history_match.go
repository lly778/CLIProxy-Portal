package agy

import (
	"encoding/json"
	"io"
	"maps"
	"strconv"
	"strings"
)

// Call IDs may be renamed when a client replays a transcript. Use their
// first-occurrence order only for candidate lookup; sessionMatchesRequest must
// still verify the complete transcript before accepting any candidate.
func routingFingerprints(items []map[string]any) []string {
	items = canonicalHistoryItems(items)
	aliases := map[string]string{}
	alias := func(id string) string {
		if aliases[id] == "" {
			aliases[id] = "history_call_" + strconv.Itoa(len(aliases))
		}
		return aliases[id]
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		// Clients may omit terminal hosted search metadata. Candidate indexes
		// must work with either representation; acceptance still restores and
		// checks the complete authoritative transcript below.
		if item["type"] == "web_search_call" {
			continue
		}
		v := item
		id := stringField(item, "call_id")
		arguments := historyFunctionArguments(item)
		if id != "" || arguments != nil {
			v = maps.Clone(item)
			if id != "" {
				v["call_id"] = alias(id)
			}
			if arguments != nil {
				v["arguments"] = arguments
			}
		}
		out = append(out, itemFingerprint(v))
	}
	return out
}

// The caller owns s.mu (or an unshared disk candidate). Memory and disk use the
// same acceptance rules; an index key alone is never sufficient for recovery.
func sessionMatchesRequest(s *session, r request) bool {
	if !clientBindingAllows(s, r) {
		return false
	}
	canonicalSessionHistory(s)
	if carriesRecoveredResult(s, r.Items) {
		if r.Previous != "" {
			if _, owned := s.responses[r.Previous]; !owned {
				return false
			}
		}
		// Route even a conflicting receipt to its original call so the strict
		// validation returns an error instead of creating a fresh model task.
		return true
	}
	r.Items = expandRecoveryHistory(s, r.Items)
	if r.Previous != "" {
		if s.responses[r.Previous] {
			return true
		}
		// A user follow-up may arrive before the response to its base has
		// completed. Route it to that same owner's queue, never to a new run.
		if s.running && s.requestPrevious == r.Previous && s.model == r.Model && !isCodexCompactionRequest(r) {
			system, err := systemText(r)
			_, follows := followupInput(s.history, requestFingerprints(r.Items), r.Items)
			return err == nil && s.system == digest(system) && (onlyFollowupMessages(r.Items) || follows)
		}
		return false
	}
	for _, item := range r.Items {
		if id := resultCallID(item); id != "" && s.pending[id] != nil {
			return true
		}
	}
	if s.model != r.Model || len(s.history) == 0 {
		return false
	}
	if _, match := alignToolIDs(s, r.Items); match {
		return true
	}
	if isCodexCompactionRequest(r) {
		_, match := checkpointHistory(s, r.Items)
		return match
	}
	if !s.running && prefix(s.history, requestFingerprints(r.Items)) {
		return true
	}
	_, detached := detachedTailMatch(s, r)
	return detached
}

// Codex may put a reasoning item after the tool calls from the same assistant
// response when replaying history. Only canonicalize contiguous reasoning/call
// runs: never cross a user message, tool result, or visible assistant message.
// All item contents and the relative order of calls/reasoning remain intact.
func canonicalHistoryItems(items []map[string]any) []map[string]any {
	var out []map[string]any
	for start := 0; start < len(items); {
		end, calls, displaced := start, false, false
		for end < len(items) {
			kind := stringField(items[end], "type")
			if kind == "reasoning" {
				displaced = displaced || calls
			} else if isCallItem(kind) {
				calls = true
			} else {
				break
			}
			end++
		}
		if displaced {
			if out == nil {
				out = append([]map[string]any(nil), items...)
			}
			next := start
			for _, reasoning := range []bool{true, false} {
				for _, item := range items[start:end] {
					if (item["type"] == "reasoning") == reasoning {
						out[next] = item
						next++
					}
				}
			}
		}
		start = max(start+1, end)
	}
	if out != nil {
		return out
	}
	return items
}

// Keep the actual item positions in sync with fingerprints, so suffix slicing
// and renamed tool-ID matching still refer to the same records.
func canonicalSessionHistory(s *session) {
	if len(s.items) > 0 {
		items := canonicalHistoryItems(s.items)
		if &items[0] != &s.items[0] || len(s.history) != len(items) {
			s.history = requestFingerprints(items)
		}
		s.items = items
	}
}

// A renamed ID is accepted only when the entire preceding transcript still
// matches, including every function name, argument and result. Results alone
// can never establish an alias or cross an owner boundary.
func alignToolIDs(s *session, items []map[string]any) ([]map[string]any, bool) {
	if aligned, ok := alignExactToolIDs(s, items); ok {
		return aligned, true
	}
	// Restore only terminal hosted search records already retained by this
	// owning session. Never discard a client message, call, argument or result,
	// and never execute the restored search again. A partial match must not
	// change the request used by the normal history-change path.
	searches := map[string]string{}
	for _, old := range s.items {
		if retainedSearchRecord(old) {
			searches[stringField(old, "id")] = itemFingerprint(old)
		}
	}
	if len(searches) == 0 {
		return items, false
	}
	for _, item := range items {
		if item["type"] == "web_search_call" {
			if fp, exists := searches[stringField(item, "id")]; exists && fp != itemFingerprint(item) {
				return items, false
			}
		}
	}
	expanded := make([]map[string]any, 0, len(items)+len(searches))
	j, restored := 0, false
	for _, old := range s.items {
		if retainedSearchRecord(old) && (j == len(items) || itemFingerprint(old) != itemFingerprint(items[j])) {
			// A different presented search must match a later retained search;
			// otherwise it is a real edit, not omitted transport metadata.
			if j < len(items) && items[j]["type"] == "web_search_call" && searches[stringField(items[j], "id")] != itemFingerprint(items[j]) {
				return items, false
			}
			expanded = append(expanded, old)
			restored = true
			continue
		}
		if j == len(items) {
			return items, false
		}
		expanded = append(expanded, items[j])
		j++
	}
	if restored {
		expanded = append(expanded, items[j:]...)
		if aligned, ok := alignExactToolIDs(s, expanded); ok {
			return aligned, true
		}
	}
	return items, false
}

// Limit omission compatibility to the terminal search/open-page metadata shape
// used by the portal. Other hosted operations and unfinished searches remain
// mandatory, as do all visible messages and client tools.
func retainedSearchRecord(item map[string]any) bool {
	if item["type"] != "web_search_call" || !strings.HasPrefix(stringField(item, "id"), "ws_") || (item["status"] != "completed" && item["status"] != "failed") {
		return false
	}
	action, ok := item["action"].(map[string]any)
	return ok && (action["type"] == "search" || action["type"] == "open_page")
}

// Decode function arguments for history equivalence only. Reject duplicate
// keys so an ambiguous object cannot match by silently dropping a value.
func historyFunctionArguments(item map[string]any) map[string]any {
	if item["type"] != "function_call" {
		return nil
	}
	raw, ok := item["arguments"].(string)
	if !ok || len(raw) > MaxText {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	value, valid := historyJSONValue(decoder)
	arguments, object := value.(map[string]any)
	if !valid || !object || decoder.Decode(new(any)) != io.EOF {
		return nil
	}
	return arguments
}

func historyJSONValue(decoder *json.Decoder) (any, bool) {
	token, err := decoder.Token()
	if err != nil {
		return nil, false
	}
	switch token {
	case json.Delim('{'):
		object := map[string]any{}
		for decoder.More() {
			key, err := decoder.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return nil, false
			}
			if _, duplicate := object[name]; duplicate {
				return nil, false
			}
			value, valid := historyJSONValue(decoder)
			if !valid {
				return nil, false
			}
			object[name] = value
		}
		close, err := decoder.Token()
		return object, err == nil && close == json.Delim('}')
	case json.Delim('['):
		array := []any{}
		for decoder.More() {
			value, valid := historyJSONValue(decoder)
			if !valid {
				return nil, false
			}
			array = append(array, value)
		}
		close, err := decoder.Token()
		return array, err == nil && close == json.Delim(']')
	default:
		_, delimiter := token.(json.Delim)
		return token, !delimiter
	}
}

func alignExactToolIDs(s *session, items []map[string]any) ([]map[string]any, bool) {
	if len(s.items) == 0 || len(items) < len(s.items) {
		return items, false
	}
	if prefix(s.history, requestFingerprints(items)) {
		return items, true
	}
	mapping := map[string]string{}
	reverse := map[string]string{}
	for i, old := range s.items {
		current := items[i]
		if !isCallItem(stringField(old, "type")) {
			continue
		}
		if old["type"] != current["type"] {
			return items, false
		}
		oldID, currentID := resultCallID(old), resultCallID(current)
		if oldID == "" || currentID == "" {
			return items, false
		}
		if previous := mapping[currentID]; previous != "" && previous != oldID {
			return items, false
		}
		if previous := reverse[oldID]; previous != "" && previous != currentID {
			return items, false
		}
		mapping[currentID] = oldID
		reverse[oldID] = currentID
	}
	if len(mapping) == 0 {
		return items, false
	}
	next := copyItems(items)
	for i, v := range next {
		if i < len(s.items) && v["type"] == "function_call" {
			old := s.items[i]
			if raw, ok := old["arguments"].(string); ok && v["arguments"] != raw {
				oldArgs, currentArgs := historyFunctionArguments(old), historyFunctionArguments(v)
				if oldArgs != nil && currentArgs != nil && jsonValueEqual(oldArgs, currentArgs) {
					// Keep the original wire item and its existing history and receipt hashes.
					v["arguments"] = raw
				}
			}
		}
		if id := stringField(v, "call_id"); mapping[id] != "" {
			v["call_id"] = mapping[id]
		}
		if v["type"] == "local_shell_call" || v["type"] == "local_shell_call_output" {
			if id := stringField(v, "id"); mapping[id] != "" {
				v["id"] = mapping[id]
			}
		}
	}
	if !prefix(s.history, requestFingerprints(next)) {
		return items, false
	}
	return next, true
}

func isCallItem(kind string) bool {
	return kind == "function_call" || kind == "custom_tool_call" || kind == "tool_search_call" || isNativeCallItem(kind)
}

func fullHistoryInput(items []map[string]any) bool {
	for _, v := range items {
		if isCallItem(stringField(v, "type")) || v["role"] == "assistant" {
			return true
		}
	}
	return false
}
