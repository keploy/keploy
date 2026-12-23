package mocknoise

import (
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	// PIIMetadataKey is the Spec.Metadata key set by enterprise PII masking.
	PIIMetadataKey = "keployPII"
	// PIIFieldsMetadataKey is the Spec.Metadata key listing comma-separated
	// masked field labels ("kind: path" or "path") for a recording.
	PIIFieldsMetadataKey = "keployPIIFields"
)

// MaskedValueRemasker deterministically re-masks a live value using the
// recording's masking configuration (e.g. keyed PII HMAC or legacy redactor)
// when available at replay time. Returning ok=false means masking cannot be
// repeated for this recording/field (for example, the record-time key is absent
// in CI), allowing MatchMaskedValue to fall back to strict form checking.
type MaskedValueRemasker func(m *models.Mock, fieldPath, kind, liveVal string) (masked string, ok bool)

var registeredRemasker atomic.Pointer[MaskedValueRemasker]

// RegisterMaskedValueRemasker installs (or clears, when fn is nil) the
// process-wide deterministic re-masker used by MatchMaskedValue step (b).
func RegisterMaskedValueRemasker(fn MaskedValueRemasker) {
	if fn == nil {
		registeredRemasker.Store(nil)
		return
	}
	registeredRemasker.Store(&fn)
}

// MaskedMatchResult describes the outcome of comparing one recorded scalar
// value against a live scalar value under the shared masked-value policy.
type MaskedMatchResult struct {
	// Matched reports whether the live value satisfies the recorded value.
	Matched bool
	// Masked reports whether the field/value was explicitly listed as masked
	// for this recording (Mock.Noise or Spec.Metadata["keployPIIFields"]).
	Masked bool
	// UsedRemask reports that deterministic re-masking (step b) decided the
	// result (whether Matched is true or false).
	UsedRemask bool
	// UsedFormFallback reports that deterministic re-masking was unavailable
	// and step (c) matched by strict byte-length, class, and punctuation form.
	// Callers should emit one notice per test set when this path serves a call.
	UsedFormFallback bool
	// Kind is the PII kind label from keployPIIFields when matched via PII
	// metadata, or "noise" when matched via Mock.Noise.
	Kind string
}

type piiFieldEntry struct {
	kind string
	path string // lowercased
	leaf string // lowercased last dot-segment
}

// MaskedValueMatcher caches parsed Mock.Noise regexes and Spec.Metadata
// keployPIIFields entries for a single recording so callers can compare many
// leaves without recompiling regexes or resplitting metadata.
type MaskedValueMatcher struct {
	mock      *models.Mock
	nc        *util.NoiseChecker
	piiFields []piiFieldEntry
	remask    MaskedValueRemasker
}

// NewMaskedValueMatcher builds a per-recording matcher for m. If m lists no
// Mock.Noise entries and no Spec.Metadata["keployPIIFields"] entries, it
// returns nil so callers pay zero overhead on unmasked recordings.
func NewMaskedValueMatcher(m *models.Mock) *MaskedValueMatcher {
	return NewMaskedValueMatcherWithRemasker(m, nil)
}

// NewMaskedValueMatcherWithRemasker builds a per-recording matcher with an
// explicit re-masker override (falling back to RegisterMaskedValueRemasker
// when remask is nil).
func NewMaskedValueMatcherWithRemasker(m *models.Mock, remask MaskedValueRemasker) *MaskedValueMatcher {
	if m == nil {
		return nil
	}
	var nc *util.NoiseChecker
	if len(m.Noise) > 0 {
		nc = util.NewNoiseChecker(m.Noise)
	}
	piiEntries := parsePIIFields(m.Spec.Metadata[PIIFieldsMetadataKey])
	if nc == nil && len(piiEntries) == 0 {
		return nil
	}
	if remask == nil {
		if p := registeredRemasker.Load(); p != nil {
			remask = *p
		}
	}
	return &MaskedValueMatcher{
		mock:      m,
		nc:        nc,
		piiFields: piiEntries,
		remask:    remask,
	}
}

// Match compares recordedVal and liveVal at fieldPath in exact ruling order:
//
//	(a) recordedVal == liveVal -> match (unmasked).
//	(b) Field/value is listed as masked for THIS recording (Mock.Noise or
//	    keployPIIFields): if deterministic re-masking is available, re-mask
//	    liveVal and require exact equality (mismatch is a hard refusal).
//	(c) Only when deterministic re-masking cannot run: require strict form
//	    equivalence (same byte length, character classes, separator positions,
//	    and preserved domain TLD suffix).
//
// A field not listed for THIS recording is NEVER excused regardless of how
// obfuscated its value looks.
func (mm *MaskedValueMatcher) Match(fieldPath, recordedVal, liveVal string) MaskedMatchResult {
	if recordedVal == liveVal {
		return MaskedMatchResult{Matched: true}
	}
	if mm == nil {
		return MaskedMatchResult{}
	}
	kind, listed := mm.listedAsMasked(fieldPath, recordedVal)
	if !listed {
		return MaskedMatchResult{}
	}
	if mm.remask != nil {
		if maskedLive, ok := mm.remask(mm.mock, fieldPath, kind, liveVal); ok {
			return MaskedMatchResult{
				Matched:    maskedLive == recordedVal,
				Masked:     true,
				UsedRemask: true,
				Kind:       kind,
			}
		}
	}
	if SameMaskedForm(recordedVal, liveVal) {
		return MaskedMatchResult{
			Matched:          true,
			Masked:           true,
			UsedFormFallback: true,
			Kind:             kind,
		}
	}
	return MaskedMatchResult{
		Matched: false,
		Masked:  true,
		Kind:    kind,
	}
}

// MatchMaskedValue is the one-shot convenience wrapper around
// NewMaskedValueMatcher(m).Match(fieldPath, recordedVal, liveVal).
func MatchMaskedValue(m *models.Mock, fieldPath, recordedVal, liveVal string) MaskedMatchResult {
	if recordedVal == liveVal {
		return MaskedMatchResult{Matched: true}
	}
	mm := NewMaskedValueMatcher(m)
	if mm == nil {
		return MaskedMatchResult{}
	}
	return mm.Match(fieldPath, recordedVal, liveVal)
}

// IsFieldListed reports whether fieldPath or recordedVal is explicitly listed
// as masked for this recording in Mock.Noise or Spec.Metadata["keployPIIFields"].
func (mm *MaskedValueMatcher) IsFieldListed(fieldPath, recordedVal string) bool {
	if mm == nil {
		return false
	}
	_, ok := mm.listedAsMasked(fieldPath, recordedVal)
	return ok
}

func (mm *MaskedValueMatcher) listedAsMasked(fieldPath, recordedVal string) (string, bool) {
	if mm.nc != nil && recordedVal != "" && mm.nc.IsNoisy(recordedVal) {
		return "noise", true
	}
	if len(mm.piiFields) == 0 || fieldPath == "" {
		return "", false
	}
	norm := normalizeMaskedFieldPath(fieldPath)
	leaf := lastPathSegment(norm)
	for _, entry := range mm.piiFields {
		if entry.path == "" {
			continue
		}
		if entry.path == norm {
			return entry.kind, true
		}
		// pii.go records paths rooted at the JSON document inside a Mongo/HTTP
		// body (e.g. "projection.name", "q.name", "[].q.name", "indexes[].name",
		// or a bare leaf "name"), while canonical matchers add outer envelopes
		// like "body.cmd.projection.name" or "docs.msgs.0.q.name".
		if strings.HasSuffix(norm, "."+entry.path) {
			return entry.kind, true
		}
		// Kind-1 MongoDB section sequences (e.g. updates/documents) record
		// paths starting with "[]." (such as "[].q.name" or "[].u.$set.name"),
		// which match canonical paths ending in "msgs[].q.name" / "docs[].q.name".
		if strings.HasPrefix(entry.path, "[].") && strings.HasSuffix(norm, entry.path) {
			return entry.kind, true
		}
		// Match bare field name (no dot in entry.path) against exact leaf key.
		if !strings.Contains(entry.path, ".") && entry.leaf == leaf && leaf != "" {
			return entry.kind, true
		}
	}
	return "", false
}

func parsePIIFields(raw string) []piiFieldEntry {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]piiFieldEntry, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || p == "and more" {
			continue
		}
		kind := "pii"
		path := p
		if k, rest, ok := strings.Cut(p, ":"); ok {
			kind = strings.TrimSpace(k)
			path = strings.TrimSpace(rest)
		}
		// Bare kind-only entries ("email", "a field") carry no specific field
		// path and must never act as a wildcard for arbitrary fields.
		if path == "" || path == "a field" || strings.Contains(path, "…") {
			continue
		}
		norm := normalizeMaskedFieldPath(path)
		if norm == "" {
			continue
		}
		out = append(out, piiFieldEntry{
			kind: kind,
			path: norm,
			leaf: lastPathSegment(norm),
		})
	}
	return out
}

// normalizeMaskedFieldPath canonicalizes dotted/bracketed field paths so
// "body.cmd.indexes[3].name", "cmd.indexes.3.name", and "indexes[].name"
// compare consistently without matching unrelated fields.
func normalizeMaskedFieldPath(p string) string {
	p = strings.ToLower(strings.TrimSpace(p))
	for _, prefix := range []string{"request.body.", "response.body.", "body."} {
		p = strings.TrimPrefix(p, prefix)
	}
	// Strip BSON extended-JSON scalar wrapper suffixes (".$numberint", ".$oid", etc.).
	for _, w := range []string{".$numberint", ".$numberlong", ".$numberdouble", ".$numberdecimal", ".$date", ".$oid"} {
		p = strings.TrimSuffix(p, w)
	}
	if p == "" {
		return ""
	}
	// Replace numeric path segments ("indexes.3.name") and "[3]" with "[]".
	segs := strings.Split(p, ".")
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		if s == "" {
			continue
		}
		if isAllDigits(s) {
			if len(out) > 0 && !strings.HasSuffix(out[len(out)-1], "[]") {
				out[len(out)-1] += "[]"
			}
			continue
		}
		// Normalize foo[12] -> foo[]
		if lb := strings.IndexByte(s, '['); lb >= 0 && strings.HasSuffix(s, "]") {
			s = s[:lb] + "[]"
		}
		out = append(out, s)
	}
	return strings.Join(out, ".")
}

func lastPathSegment(norm string) string {
	if norm == "" {
		return ""
	}
	if i := strings.LastIndexByte(norm, '.'); i >= 0 {
		norm = norm[i+1:]
	}
	return strings.TrimSuffix(norm, "[]")
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// SameMaskedForm checks whether liveVal has the exact byte length, character-
// class skeleton, separator positions, and preserved domain TLD suffix of a
// length- and format-preserving masked value recordedVal (as produced by
// Keploy's PII faker and format-preserving secret redactor).
func SameMaskedForm(recordedVal, liveVal string) bool {
	if len(recordedVal) == 0 || len(recordedVal) != len(liveVal) {
		return false
	}
	// Check every byte's character class and exact separator placement.
	for i := 0; i < len(recordedVal); i++ {
		rb, lb := recordedVal[i], liveVal[i]
		rc, lc := byteFormClass(rb), byteFormClass(lb)
		if rc != lc {
			return false
		}
		if rc == formClassPunct && rb != lb {
			return false
		}
	}
	// If recordedVal ends with a domain-style TLD suffix (".io", ".com", etc.),
	// require the exact same TLD suffix on liveVal so "jhmjmi.io" matches
	// "keploy.io" and refuses "keploy.co" or "keploy.ru".
	if dot := strings.LastIndexByte(recordedVal, '.'); dot > 0 && dot < len(recordedVal)-1 {
		tld := recordedVal[dot+1:]
		if len(tld) >= 2 && len(tld) <= 6 && isAllLowerAlpha(tld) {
			if liveVal[dot+1:] != tld {
				return false
			}
		}
	}
	return true
}

type formClass uint8

const (
	formClassPunct formClass = iota
	formClassLower
	formClassUpper
	formClassDigit
	formClassNonASCII
)

func byteFormClass(b byte) formClass {
	switch {
	case b >= 'a' && b <= 'z':
		return formClassLower
	case b >= 'A' && b <= 'Z':
		return formClassUpper
	case b >= '0' && b <= '9':
		return formClassDigit
	case b >= 0x80:
		return formClassNonASCII
	default:
		return formClassPunct
	}
}

func isAllLowerAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return len(s) > 0
}
