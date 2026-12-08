package router

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"
	"sync"
)

const prefixCacheLimit = 4096

func marshalJSONNoEscapeHTML(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

func decodeCanonicalValue(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

type canonicalToolEntry struct {
	toolType string
	name     string
	encoded  string
	raw      json.RawMessage
}

func extractToolSortKey(value any) (toolType, name string) {
	obj, ok := value.(map[string]any)
	if !ok {
		return "", ""
	}
	if t, ok := obj["type"].(string); ok {
		toolType = t
	}
	if n, ok := obj["name"].(string); ok && n != "" {
		name = n
	} else if fn, ok := obj["function"].(map[string]any); ok {
		if n, ok := fn["name"].(string); ok {
			name = n
		}
	}
	return toolType, name
}

// canonicalizeToolList sorts a JSON array of tool/function definitions by (type, name, canonical JSON)
// and recursively sorts object keys while preserving exact numeric literals and unescaped HTML characters.
// It returns (nil, false, false) when raw is not a non-empty JSON array.
func canonicalizeToolList(raw json.RawMessage) (canonical json.RawMessage, hasItems bool, changed bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, false, false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil || len(items) == 0 {
		return nil, false, false
	}
	entries := make([]canonicalToolEntry, 0, len(items))
	for _, item := range items {
		value, err := decodeCanonicalValue(item)
		if err != nil {
			return nil, false, false
		}
		encoded, err := marshalJSONNoEscapeHTML(value)
		if err != nil {
			return nil, false, false
		}
		toolType, name := extractToolSortKey(value)
		entries = append(entries, canonicalToolEntry{
			toolType: toolType,
			name:     name,
			encoded:  string(encoded),
			raw:      json.RawMessage(encoded),
		})
	}
	slices.SortStableFunc(entries, func(a, b canonicalToolEntry) int {
		if a.toolType != b.toolType {
			return strings.Compare(a.toolType, b.toolType)
		}
		if a.name != b.name {
			return strings.Compare(a.name, b.name)
		}
		return strings.Compare(a.encoded, b.encoded)
	})
	ordered := make([]json.RawMessage, len(entries))
	for i, entry := range entries {
		ordered[i] = entry.raw
	}
	encodedList, err := marshalJSONNoEscapeHTML(ordered)
	if err != nil {
		return nil, false, false
	}
	return json.RawMessage(encodedList), true, !bytes.Equal(trimmed, encodedList)
}

func hasDuplicateFoldedKey(fields map[string]json.RawMessage, target string) bool {
	count := 0
	for key := range fields {
		if strings.EqualFold(key, target) {
			count++
			if count > 1 {
				return true
			}
		}
	}
	return false
}

// canonicalizeToolsInFields canonicalizes "tools" (and legacy "functions" on chat completions) in place.
func canonicalizeToolsInFields(fields map[string]json.RawMessage, path string) (hasTools bool, changed bool) {
	keys := []string{"tools"}
	if path == "/v1/chat/completions" {
		keys = append(keys, "functions")
	}
	for _, key := range keys {
		raw, ok := fields[key]
		if !ok || hasDuplicateFoldedKey(fields, key) {
			continue
		}
		canonical, hasItems, fieldChanged := canonicalizeToolList(raw)
		if !hasItems {
			continue
		}
		hasTools = true
		if fieldChanged {
			fields[key] = canonical
			changed = true
		}
	}
	return hasTools, changed
}

// canonicalizeToolsBody canonicalizes tool definitions in a request body without modifying other fields.
func canonicalizeToolsBody(body []byte, path string) (updated []byte, hasTools bool, changed bool) {
	if path != "/v1/chat/completions" && path != "/v1/responses" {
		return body, false, false
	}
	maybeTools := bytes.Contains(body, []byte(`"tools"`)) ||
		(path == "/v1/chat/completions" && bytes.Contains(body, []byte(`"functions"`)))
	if !maybeTools {
		return body, false, false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return body, false, false
	}
	hasTools, changed = canonicalizeToolsInFields(fields, path)
	if !changed {
		return body, hasTools, false
	}
	encoded, err := marshalJSONNoEscapeHTML(fields)
	if err != nil {
		return body, hasTools, false
	}
	return encoded, hasTools, true
}

const (
	prefixStatusNew             = "new"
	prefixStatusHit             = "hit"
	prefixStatusSystemChanged   = "miss_system_changed"
	prefixStatusToolsChanged    = "miss_tools_changed"
	prefixStatusHistoryRewrites = "miss_history_rewritten"
)

type prefixKey struct {
	auth     [sha256.Size]byte
	endpoint string
	model    string
	byHeader bool
	conv     [sha256.Size]byte
}

type prefixState struct {
	key        prefixKey
	systemHash [sha256.Size]byte
	toolsHash  [sha256.Size]byte
	prevCount  int
	prevHash   [sha256.Size]byte
}

// prefixTracker tracks per-conversation prompt prefix hashes in a bounded LRU to detect
// system prompt changes, tool schema drift, and history rewrites without retaining prompt text.
type prefixTracker struct {
	mu      sync.Mutex
	limit   int
	order   *list.List
	entries map[prefixKey]*list.Element
}

func newPrefixTracker(limit int) *prefixTracker {
	if limit < 1 {
		limit = prefixCacheLimit
	}
	return &prefixTracker{
		limit:   limit,
		order:   list.New(),
		entries: make(map[prefixKey]*list.Element),
	}
}

type prefixFingerprint struct {
	systemHash [sha256.Size]byte
	toolsHash  [sha256.Size]byte
	prefixes   [][sha256.Size]byte
}

func canonicalHashItem(raw json.RawMessage) ([sha256.Size]byte, bool) {
	value, err := decodeCanonicalValue(raw)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	encoded, err := marshalJSONNoEscapeHTML(value)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(encoded), true
}

func extractPrefixFingerprint(path string, body []byte) (prefixFingerprint, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return prefixFingerprint{}, false
	}

	// Hash raw tools/functions bytes (after optional canonicalization) so tool reordering without
	// canonicalization is faithfully surfaced as tools drift.
	toolsHasher := sha256.New()
	if raw := bytes.TrimSpace(fields["tools"]); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		_, _ = toolsHasher.Write([]byte("tools:"))
		_, _ = toolsHasher.Write(raw)
		_, _ = toolsHasher.Write([]byte{0})
	}
	if path == "/v1/chat/completions" {
		if raw := bytes.TrimSpace(fields["functions"]); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
			_, _ = toolsHasher.Write([]byte("functions:"))
			_, _ = toolsHasher.Write(raw)
			_, _ = toolsHasher.Write([]byte{0})
		}
	}

	sysHasher := sha256.New()
	var items []json.RawMessage
	switch path {
	case "/v1/chat/completions":
		if !isSet(fields["messages"]) {
			return prefixFingerprint{}, false
		}
		if err := json.Unmarshal(fields["messages"], &items); err != nil {
			return prefixFingerprint{}, false
		}
	case "/v1/responses":
		if raw := bytes.TrimSpace(fields["instructions"]); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
			if digest, ok := canonicalHashItem(raw); ok {
				_, _ = sysHasher.Write([]byte("instructions:"))
				_, _ = sysHasher.Write(digest[:])
				_, _ = sysHasher.Write([]byte{0})
			}
		}
		if isSet(fields["input"]) {
			var text string
			if json.Unmarshal(fields["input"], &text) == nil {
				encoded, err := marshalJSONNoEscapeHTML(map[string]string{"role": "user", "content": text})
				if err != nil {
					return prefixFingerprint{}, false
				}
				items = []json.RawMessage{encoded}
			} else if err := json.Unmarshal(fields["input"], &items); err != nil {
				return prefixFingerprint{}, false
			}
		}
	default:
		return prefixFingerprint{}, false
	}

	var fp prefixFingerprint
	copy(fp.toolsHash[:], toolsHasher.Sum(nil))

	var prev [sha256.Size]byte
	for _, raw := range items {
		var meta struct {
			Role string `json:"role"`
		}
		_ = json.Unmarshal(raw, &meta)
		itemDigest, ok := canonicalHashItem(raw)
		if !ok {
			return prefixFingerprint{}, false
		}
		if meta.Role == "system" || meta.Role == "developer" {
			_, _ = sysHasher.Write(itemDigest[:])
			_, _ = sysHasher.Write([]byte{0})
			continue
		}
		chain := sha256.New()
		_, _ = chain.Write(prev[:])
		_, _ = chain.Write([]byte{0})
		_, _ = chain.Write(itemDigest[:])
		copy(prev[:], chain.Sum(nil))
		fp.prefixes = append(fp.prefixes, prev)
	}
	copy(fp.systemHash[:], sysHasher.Sum(nil))
	return fp, true
}

// observe classifies a request's prefix stability relative to prior turns of the same conversation.
func (t *prefixTracker) observe(path, authScope, convHeader, endpoint, model string, body []byte) string {
	fp, ok := extractPrefixFingerprint(path, body)
	if !ok {
		return ""
	}
	key := prefixKey{
		auth:     sha256.Sum256([]byte(authScope)),
		endpoint: endpoint,
		model:    model,
	}
	if convHeader != "" {
		key.byHeader = true
		key.conv = sha256.Sum256([]byte(convHeader))
	} else if len(fp.prefixes) > 0 {
		key.conv = fp.prefixes[0]
	} else {
		return ""
	}

	var latestHash [sha256.Size]byte
	if len(fp.prefixes) > 0 {
		latestHash = fp.prefixes[len(fp.prefixes)-1]
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if elem, exists := t.entries[key]; exists {
		state := elem.Value.(*prefixState)
		t.order.MoveToFront(elem)
		status := prefixStatusHit
		switch {
		case state.systemHash != fp.systemHash:
			status = prefixStatusSystemChanged
		case state.toolsHash != fp.toolsHash:
			status = prefixStatusToolsChanged
		case state.prevCount == 0 || (len(fp.prefixes) == 0 && key.byHeader):
			// No prior non-system messages to contradict, or stateful Responses continuation with no new input items.
			status = prefixStatusHit
		case len(fp.prefixes) >= state.prevCount && fp.prefixes[state.prevCount-1] == state.prevHash:
			status = prefixStatusHit
		default:
			status = prefixStatusHistoryRewrites
		}
		state.systemHash = fp.systemHash
		state.toolsHash = fp.toolsHash
		if len(fp.prefixes) > 0 {
			state.prevCount = len(fp.prefixes)
			state.prevHash = latestHash
		}
		return status
	}

	state := &prefixState{
		key:        key,
		systemHash: fp.systemHash,
		toolsHash:  fp.toolsHash,
		prevCount:  len(fp.prefixes),
		prevHash:   latestHash,
	}
	elem := t.order.PushFront(state)
	t.entries[key] = elem
	for t.order.Len() > t.limit {
		oldest := t.order.Back()
		if oldest == nil {
			break
		}
		t.order.Remove(oldest)
		delete(t.entries, oldest.Value.(*prefixState).key)
	}
	return prefixStatusNew
}
