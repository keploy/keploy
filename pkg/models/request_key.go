package models

import "sync"

// REQUEST KEYS (design v14, a2).
//
// A miss under exact serving that is a recording made elsewhere names that
// recording, which keploy record's judging bakes into the set's worker scope.
// The recording may be of a test that has not begun, which the agent keeps on
// disk until the test opens. The disk store indexes its mocks by the request
// keys their parser declares, so a miss's diagnosis reads, and decodes, only
// the recordings that may be its call: those under the keys it asks by.
//
// A key narrows; the parser's own comparison decides. So a parser declares
// keys such that every call its comparison accepts as a recording asks by at
// least one key the recording is indexed under: an HTTP call's method and
// path, say, and, for a recording whose comparison tolerates another path (a
// segment it learned as noise), its method and number of path segments.

// RegisterRequestKeys declares request keys for mocks of kind: keys returns
// those of a recorded mock, or none when it has none. Multiple parsers sharing
// a kind (for example HTTP and an HTTP-carried protocol on models.HTTP) may
// each register an extractor; RequestKeys returns the extractor's slice
// directly when zero or one extractor yields keys, and returns a freshly
// allocated deduplicated union in registration order when two or more
// extractors yield keys. A nil keys function is ignored and returns a no-op
// unregister. The returned function removes only this registration and is
// idempotent; production code ignores it, tests use it.
func RegisterRequestKeys(kind Kind, keys func(*Mock) []string) (unregister func()) {
	if keys == nil {
		return func() {}
	}
	entry := &requestKeyEntry{fn: keys}
	requestKeys.mu.Lock()
	func() {
		defer requestKeys.mu.Unlock()
		if requestKeys.byKind == nil {
			requestKeys.byKind = map[Kind][]*requestKeyEntry{}
		}
		prev := requestKeys.byKind[kind]
		next := make([]*requestKeyEntry, len(prev)+1)
		copy(next, prev)
		next[len(prev)] = entry
		requestKeys.byKind[kind] = next
		mockRulesChanged()
	}()
	return func() {
		requestKeys.mu.Lock()
		defer requestKeys.mu.Unlock()
		entries := requestKeys.byKind[kind]
		for i, e := range entries {
			if e == entry {
				if len(entries) == 1 {
					delete(requestKeys.byKind, kind)
				} else {
					trimmed := make([]*requestKeyEntry, len(entries)-1)
					copy(trimmed, entries[:i])
					copy(trimmed[i:], entries[i+1:])
					requestKeys.byKind[kind] = trimmed
				}
				mockRulesChanged()
				return
			}
		}
	}
}

type requestKeyEntry struct {
	fn func(*Mock) []string
}

var requestKeys struct {
	mu     sync.RWMutex
	byKind map[Kind][]*requestKeyEntry
}

// RequestKeys are m's request keys across every extractor declared for its kind
// (RegisterRequestKeys), deduplicated in registration order; none when none are
// declared.
func RequestKeys(m *Mock) []string {
	if m == nil {
		return nil
	}
	requestKeys.mu.RLock()
	entries := requestKeys.byKind[m.Kind]
	requestKeys.mu.RUnlock()
	if len(entries) == 0 {
		return nil
	}
	if len(entries) == 1 {
		return entries[0].fn(m)
	}
	var single []string
	var merged []string
	var seen map[string]struct{}
	for _, e := range entries {
		ks := e.fn(m)
		if len(ks) == 0 {
			continue
		}
		if single == nil && merged == nil {
			single = ks
			continue
		}
		if merged == nil {
			merged = make([]string, 0, len(single)+len(ks))
			for _, k := range single {
				merged, seen = appendUniqueRequestKey(merged, seen, k)
			}
			single = nil
		}
		for _, k := range ks {
			merged, seen = appendUniqueRequestKey(merged, seen, k)
		}
	}
	if merged != nil {
		return merged
	}
	return single
}

func appendUniqueRequestKey(dst []string, seen map[string]struct{}, k string) ([]string, map[string]struct{}) {
	if seen != nil {
		if _, dup := seen[k]; dup {
			return dst, seen
		}
		seen[k] = struct{}{}
		return append(dst, k), seen
	}
	for _, existing := range dst {
		if existing == k {
			return dst, nil
		}
	}
	dst = append(dst, k)
	if len(dst) > 8 {
		seen = make(map[string]struct{}, len(dst)*2)
		for _, existing := range dst {
			seen[existing] = struct{}{}
		}
	}
	return dst, seen
}

// HasRequestKeys reports whether any parser declared request keys for kind
// (RegisterRequestKeys). A store narrows a lookup by a call's keys only for
// such a kind: a kind with none files no recording under any key.
func HasRequestKeys(kind Kind) bool {
	requestKeys.mu.RLock()
	defer requestKeys.mu.RUnlock()
	return len(requestKeys.byKind[kind]) > 0
}
