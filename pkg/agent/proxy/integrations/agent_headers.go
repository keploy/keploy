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

// AbsentHeaderVerdict is the three-state outcome of Rule 1's absent
// agent-header evaluation for one absent recorded header key on a candidate
// mock.
type AbsentHeaderVerdict int

const (
	// AbsentVerdictNotGoverned means Rule 1 does not govern this header key on
	// the candidate mock; downstream rules (envrewrite, per-test list,
	// requestheader bucket) may still evaluate it.
	AbsentVerdictNotGoverned AbsentHeaderVerdict = iota
	// AbsentVerdictExcused means Rule 1 affirmatively excused the absent key.
	AbsentVerdictExcused
	// AbsentVerdictRefused means Rule 1 governs this header key (e.g. marked on
	// the mock as propagated or hop-minted) and refused excusal; this refusal
	// is final and must not be overridden by the per-test list or the
	// requestheader bucket.
	AbsentVerdictRefused
)

// AbsentVerdictMatcher is an optional MockMemDb capability alongside
// AbsentPropagatedMatcher that distinguishes Rule 1 refusals from
// not-governed keys so downstream per-test or requestheader bucket excusals
// never override a Rule 1 refusal.
type AbsentVerdictMatcher interface {
	// AbsentVerdict returns a per-candidate closure returning the three-state
	// Rule 1 verdict for an absent recorded header key and value. Returns nil
	// when neither the mock nor the open test carries Rule 1 state.
	// Pure read — must NOT mutate MockState.
	AbsentVerdict(m *models.Mock) func(key, recVal string) AbsentHeaderVerdict
}

// AbsentNamesMatcher is an optional MockMemDb capability implemented by
// MockManager (and forwarded through connection/round wrappers) for per-test
// ExcusedAbsentHeaderNames and per-test-ID attribution of absent-header-name
// excusals (from either the per-test list or the requestheader bucket).
type AbsentNamesMatcher interface {
	// HasAbsentNames reports whether the currently open test carries any
	// ExcusedAbsentHeaderNames. Must be a cheap, allocation-free check so the
	// default path (no list installed) skips absent-name lookups entirely.
	HasAbsentNames() bool
	// AbsentNameOK reports whether lowercased header key is in the currently
	// open test's ExcusedAbsentHeaderNames list (names refused by
	// models.AllowsAbsentHeaderName always return false). Pure read — must NOT
	// mutate state.
	AbsentNameOK(key string) bool
	// RecordExcusedAbsentHeaderNames records absent-header-name excusals
	// (source "list" or "bucket") at serve time, keyed by the open test's ID,
	// and flags the served mock ServedWithHeaderExcusal so no req_body_noise
	// is learned from that serve.
	RecordExcusedAbsentHeaderNames(m *models.Mock, excusals []models.ExcusedAbsentHeader)
}

// AbsentVerdictFor returns the per-candidate three-state Rule 1 verdict
// closure from db. When db implements AbsentVerdictMatcher it delegates
// directly; otherwise, it adapts AbsentPropagatedMatcher (if implemented) and
// inspects m's Rule 1 metadata marks (propagated_headers / hop_minted_headers)
// so any marked header refused by AbsentOK still returns AbsentVerdictRefused
// instead of failing open as AbsentVerdictNotGoverned. Returns nil when db has
// no AbsentOK closure and m carries no Rule 1 marks.
func AbsentVerdictFor(db MockMemDb, m *models.Mock) func(key, recVal string) AbsentHeaderVerdict {
	if vm, ok := db.(AbsentVerdictMatcher); ok {
		return vm.AbsentVerdict(m)
	}
	okFn := AbsentOKFor(db, m)
	var markedProp, markedHop map[string]struct{}
	if m != nil && m.Spec.Metadata != nil {
		if raw := m.Spec.Metadata[models.MetadataPropagatedHeaders]; raw != "" {
			markedProp = ParsePropagatedHeaderKeys(raw)
		}
		if raw := m.Spec.Metadata[models.MetadataHopMintedHeaders]; raw != "" {
			markedHop = ParsePropagatedHeaderKeys(raw)
		}
	}
	if okFn == nil && len(markedProp) == 0 && len(markedHop) == 0 {
		return nil
	}
	return func(key, recVal string) AbsentHeaderVerdict {
		if okFn != nil && okFn(key, recVal) {
			return AbsentVerdictExcused
		}
		lk := strings.ToLower(strings.TrimSpace(key))
		if _, ok := markedProp[lk]; ok {
			return AbsentVerdictRefused
		}
		if _, ok := markedHop[lk]; ok {
			return AbsentVerdictRefused
		}
		return AbsentVerdictNotGoverned
	}
}

// AbsentNamesFor returns the per-open-test excused-absent-header-name check
// from db when db implements AbsentNamesMatcher and currently holds at least
// one excused name, or nil otherwise (avoiding method-value and per-serve
// allocations on the default path).
func AbsentNamesFor(db MockMemDb) func(key string) bool {
	if am, ok := db.(AbsentNamesMatcher); ok && am.HasAbsentNames() {
		return am.AbsentNameOK
	}
	return nil
}

// RecordExcusedAbsentHeaderNames records absent-header-name excusals for a
// served mock when db implements AbsentNamesMatcher.
func RecordExcusedAbsentHeaderNames(db MockMemDb, m *models.Mock, excusals []models.ExcusedAbsentHeader) {
	if len(excusals) == 0 {
		return
	}
	if am, ok := db.(AbsentNamesMatcher); ok {
		am.RecordExcusedAbsentHeaderNames(m, excusals)
	}
}

// Pass1AbsentTolerator is an optional MockMemDb capability implemented by
// MockManager (and forwarded through connection/round wrappers) for the Pass-1
// guarded absent-header-key fallback tier.
type Pass1AbsentTolerator interface {
	// TolerateAbsentHeaderKeys reports whether the currently open test opted
	// into the Pass-1 guarded absent-header-key fallback tier. Always false in
	// KEPLOY_PROVEN=1, on staging/pool calls, and when no test is open.
	// Pure read — must NOT mutate state.
	TolerateAbsentHeaderKeys() bool
	// IsExplicitWorkerOrStartup reports whether mock name was explicitly named
	// in Mapping.Worker or Mapping.Startup for the current test set (as opposed
	// to an unnamed lifetime-less session/connection mock). Pure read.
	IsExplicitWorkerOrStartup(name string) bool
}

// TolerateAbsentHeaderKeysFor reports whether db enables the Pass-1 guarded
// absent-header-key fallback tier for the currently open test. Returns false
// when db does not implement Pass1AbsentTolerator.
func TolerateAbsentHeaderKeysFor(db MockMemDb) bool {
	if pt, ok := db.(Pass1AbsentTolerator); ok {
		return pt.TolerateAbsentHeaderKeys()
	}
	return false
}

// IsExplicitWorkerOrStartupFor reports whether mock name is explicitly listed
// in Mapping.Worker or Mapping.Startup on db. Returns false when db does not
// implement Pass1AbsentTolerator.
func IsExplicitWorkerOrStartupFor(db MockMemDb, name string) bool {
	if name == "" {
		return false
	}
	if pt, ok := db.(Pass1AbsentTolerator); ok {
		return pt.IsExplicitWorkerOrStartup(name)
	}
	return false
}

// MergeExcusedAbsentHeaderEntries merges two slices of ExcusedAbsentHeader into
// a freshly allocated, sorted, deduplicated slice (normalized to lowercased
// name and host).
func MergeExcusedAbsentHeaderEntries(existing, added []models.ExcusedAbsentHeader) []models.ExcusedAbsentHeader {
	if len(existing) == 0 && len(added) == 0 {
		return nil
	}
	seen := make(map[models.ExcusedAbsentHeader]struct{}, len(existing)+len(added))
	out := make([]models.ExcusedAbsentHeader, 0, len(existing)+len(added))
	for _, list := range [][]models.ExcusedAbsentHeader{existing, added} {
		for _, e := range list {
			norm := models.ExcusedAbsentHeader{
				Name:   strings.ToLower(strings.TrimSpace(e.Name)),
				Source: strings.TrimSpace(e.Source),
				Host:   strings.ToLower(strings.TrimSpace(e.Host)),
			}
			if norm.Name == "" || norm.Source == "" {
				continue
			}
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, func(a, b models.ExcusedAbsentHeader) int {
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		if a.Source != b.Source {
			return strings.Compare(a.Source, b.Source)
		}
		return strings.Compare(a.Host, b.Host)
	})
	return out
}
