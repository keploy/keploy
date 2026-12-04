package integrations

import (
	"slices"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
)

// AbsentPropagatedMatcher is an optional MockMemDb capability implemented by
// MockManager (and forwarded through connection/round wrappers) for
// deterministic absent agent-header excusal.
//
// Protected headers (models.IsProtectedAbsentHeader) are always refused
// fail-closed. Otherwise, MockManager checks whether an absent outgoing header
// key satisfies any of:
//   - propagated: marked in m.Spec.Metadata["propagated_headers"] and equals
//     the open test's incoming header value;
//   - hop-minted: marked in m.Spec.Metadata["hop_minted_headers"] and equals
//     the open test's recorded response header value;
//   - minted agent keys: listed in the open test's key-only minted agent keys.
type AbsentPropagatedMatcher interface {
	// AbsentOK returns a per-candidate closure reporting whether an absent
	// header key (lowercased) with recorded value recVal is eligible for excusal
	// on m. Returns nil when inactive.
	// Pure read — must NOT mutate MockState because it runs for every candidate.
	AbsentOK(m *models.Mock) func(key, recVal string) bool
	// RecordServedAbsentExcused attaches excused header names to the MockState
	// trail ONLY for the single candidate mock that is actually selected and served.
	RecordServedAbsentExcused(m *models.Mock, keys []string)
}

// ParsePropagatedHeaderKeys parses a comma-separated
// Spec.Metadata["propagated_headers"] value into a set of lowercased, trimmed
// non-empty header keys. Returns nil when raw contains no keys.
func ParsePropagatedHeaderKeys(raw string) map[string]struct{} {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out map[string]struct{}
	for _, part := range strings.Split(raw, ",") {
		k := strings.ToLower(strings.TrimSpace(part))
		if k == "" {
			continue
		}
		if out == nil {
			out = make(map[string]struct{})
		}
		out[k] = struct{}{}
	}
	return out
}

// NormalizePropagatedHeaderValue normalizes a recorded or incoming header
// value for exact equality comparison: outer whitespace is trimmed and
// comma-separated multi-value headers are normalized to ", ".
func NormalizePropagatedHeaderValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || !strings.Contains(v, ",") {
		return v
	}
	parts := strings.Split(v, ",")
	for i, p := range parts {
		parts[i] = strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

// MergeExcusedAbsentHeaders merges two slices of header names into a freshly
// allocated, sorted, deduplicated slice of lowercased trimmed non-empty keys.
func MergeExcusedAbsentHeaders(existing, added []string) []string {
	if len(existing) == 0 && len(added) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(existing)+len(added))
	out := make([]string, 0, len(existing)+len(added))
	for _, list := range [][]string{existing, added} {
		for _, k := range list {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk == "" {
				continue
			}
			if _, dup := seen[lk]; dup {
				continue
			}
			seen[lk] = struct{}{}
			out = append(out, lk)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

// AbsentOKFor returns the per-candidate absent-propagated-header closure from
// db when db implements AbsentPropagatedMatcher, or nil otherwise.
func AbsentOKFor(db MockMemDb, m *models.Mock) func(key, recVal string) bool {
	if ap, ok := db.(AbsentPropagatedMatcher); ok {
		return ap.AbsentOK(m)
	}
	return nil
}

// RecordServedAbsentExcused records excused absent header names for a served
// mock when db implements AbsentPropagatedMatcher.
func RecordServedAbsentExcused(db MockMemDb, m *models.Mock, keys []string) {
	if len(keys) == 0 {
		return
	}
	if ap, ok := db.(AbsentPropagatedMatcher); ok {
		ap.RecordServedAbsentExcused(m, keys)
	}
}
