package models

import (
	"bytes"
	"encoding/json"
	"slices"
	"sort"
	"strings"

	yamlLib "gopkg.in/yaml.v3"
)

// Redacted position prefixes and literals written onto Mock.Redacted by a
// secret redactor at record time.
const (
	RedactedHeaderPrefix        = "header."
	RedactedURLPath             = "url.path"
	RedactedURLQueryPrefix      = "url.query."
	RedactedURLRawQuery         = "url.rawquery"
	RedactedBody                = "body"
	RedactedBodyPrefix          = "body."
	RedactedBodyFormPrefix      = "body.form."
	RedactedBodyMultipartPrefix = "body.multipart."
	RedactedBodyPropagated      = "body.propagated"
	RedactedRotatingPrefix      = "rotating."
)

const (
	redactedRotatingHeaderPrefix = RedactedRotatingPrefix + RedactedHeaderPrefix
	redactedRotatingBodyPrefix   = RedactedRotatingPrefix + RedactedBodyPrefix
	redactedRotatingFormPrefix   = RedactedRotatingPrefix + RedactedBodyFormPrefix
)

// RedactedMarks records the exact request positions whose values were replaced
// by a secret redactor. Held behind a single pointer on Mock so unredacted
// mocks stay nil and Mock stays within its 640-byte size class.
//
// Positions is exported so encoding/gob carries it natively; JSON and YAML
// encode and decode RedactedMarks as a flat sorted string array.
type RedactedMarks struct {
	Positions []string
}

func (r *RedactedMarks) clone() *RedactedMarks {
	if r == nil {
		return nil
	}
	return &RedactedMarks{Positions: slices.Clone(r.Positions)}
}

func normalizeRedactedPositions(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, p := range in {
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return slices.Compact(out)
}

func sortedUniquePositions(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	alreadyCanonical := in[0] != ""
	for i := 1; alreadyCanonical && i < len(in); i++ {
		if in[i] == "" || in[i] <= in[i-1] {
			alreadyCanonical = false
		}
	}
	if alreadyCanonical {
		return in
	}
	return normalizeRedactedPositions(in)
}

// MarshalJSON encodes RedactedMarks as a flat sorted JSON array of positions.
func (r *RedactedMarks) MarshalJSON() ([]byte, error) {
	if r == nil || len(r.Positions) == 0 {
		return []byte("null"), nil
	}
	return json.Marshal(sortedUniquePositions(r.Positions))
}

// UnmarshalJSON decodes a flat JSON array of positions into RedactedMarks.
func (r *RedactedMarks) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		r.Positions = nil
		return nil
	}
	var list []string
	if err := json.Unmarshal(trimmed, &list); err != nil {
		return err
	}
	r.Positions = normalizeRedactedPositions(list)
	return nil
}

// MarshalYAML encodes RedactedMarks as a flat sorted YAML sequence of positions.
func (r *RedactedMarks) MarshalYAML() (any, error) {
	if r == nil || len(r.Positions) == 0 {
		return nil, nil
	}
	return sortedUniquePositions(r.Positions), nil
}

// UnmarshalYAML decodes a flat YAML sequence of positions into RedactedMarks.
func (r *RedactedMarks) UnmarshalYAML(value *yamlLib.Node) error {
	if value == nil || value.Tag == "!!null" {
		r.Positions = nil
		return nil
	}
	var list []string
	if err := value.Decode(&list); err != nil {
		return err
	}
	r.Positions = normalizeRedactedPositions(list)
	return nil
}

// SetRedacted replaces m's redacted positions with a sorted, deduplicated copy
// of positions. When positions contains no non-empty entries, m.Redacted is
// cleared to nil.
func (m *Mock) SetRedacted(positions []string) {
	if m == nil {
		return
	}
	norm := normalizeRedactedPositions(positions)
	if len(norm) == 0 {
		m.Redacted = nil
		return
	}
	m.Redacted = &RedactedMarks{Positions: norm}
}

// AddRedacted merges positions into m's redacted positions, keeping them sorted
// and deduplicated.
func (m *Mock) AddRedacted(positions ...string) {
	if m == nil || len(positions) == 0 {
		return
	}
	existing := m.RedactedList()
	merged := make([]string, 0, len(existing)+len(positions))
	merged = append(merged, existing...)
	merged = append(merged, positions...)
	m.SetRedacted(merged)
}

// RedactedList returns m's redacted positions, or nil when m has none.
func (m *Mock) RedactedList() []string {
	if m == nil || m.Redacted == nil || len(m.Redacted.Positions) == 0 {
		return nil
	}
	return m.Redacted.Positions
}

// HasRedactions reports whether m carries any explicit redacted positions.
func (m *Mock) HasRedactions() bool {
	return m != nil && m.Redacted != nil && len(m.Redacted.Positions) > 0
}

// HasAnyRedactedHeader reports whether m marks any request header (static or
// rotating) as redacted.
func (m *Mock) HasAnyRedactedHeader() bool {
	for _, p := range m.RedactedList() {
		if strings.HasPrefix(p, RedactedHeaderPrefix) || strings.HasPrefix(p, redactedRotatingHeaderPrefix) {
			return true
		}
	}
	return false
}

// HasRedactedHeader reports whether m marks lowerName (lowercased header name)
// as redacted (either static "header.<name>" or "rotating.header.<name>").
func (m *Mock) HasRedactedHeader(lowerName string) bool {
	if lowerName == "" {
		return false
	}
	for _, p := range m.RedactedList() {
		if matchPrefixSuffix(p, RedactedHeaderPrefix, lowerName) ||
			matchPrefixSuffix(p, redactedRotatingHeaderPrefix, lowerName) {
			return true
		}
	}
	return false
}

// HasRotatingHeader reports whether m marks lowerName (lowercased header name)
// as a rotating credential ("rotating.header.<name>").
func (m *Mock) HasRotatingHeader(lowerName string) bool {
	if lowerName == "" {
		return false
	}
	for _, p := range m.RedactedList() {
		if matchPrefixSuffix(p, redactedRotatingHeaderPrefix, lowerName) {
			return true
		}
	}
	return false
}

// HasRedactedURLPath reports whether m marks its URL path as redacted.
func (m *Mock) HasRedactedURLPath() bool {
	for _, p := range m.RedactedList() {
		if p == RedactedURLPath {
			return true
		}
	}
	return false
}

// HasAnyRedactedQuery reports whether m marks any query parameter or its raw
// query string as redacted.
func (m *Mock) HasAnyRedactedQuery() bool {
	for _, p := range m.RedactedList() {
		if p == RedactedURLRawQuery || strings.HasPrefix(p, RedactedURLQueryPrefix) {
			return true
		}
	}
	return false
}

// HasRedactedQuery reports whether m marks query parameter name (or the whole
// raw query string) as redacted.
func (m *Mock) HasRedactedQuery(name string) bool {
	for _, p := range m.RedactedList() {
		if p == RedactedURLRawQuery || (name != "" && matchPrefixSuffix(p, RedactedURLQueryPrefix, name)) {
			return true
		}
	}
	return false
}

// HasRedactedRawQuery reports whether m marks its raw query string as redacted.
func (m *Mock) HasRedactedRawQuery() bool {
	for _, p := range m.RedactedList() {
		if p == RedactedURLRawQuery {
			return true
		}
	}
	return false
}

// HasRedactedBody reports whether m marks its whole request body or any body
// field (static or rotating) as redacted.
func (m *Mock) HasRedactedBody() bool {
	for _, p := range m.RedactedList() {
		if p == RedactedBody ||
			strings.HasPrefix(p, RedactedBodyPrefix) ||
			strings.HasPrefix(p, redactedRotatingBodyPrefix) {
			return true
		}
	}
	return false
}

// HasRedactedBodyPropagated reports whether m marks its body as containing
// cross-request propagated redactions.
func (m *Mock) HasRedactedBodyPropagated() bool {
	for _, p := range m.RedactedList() {
		if p == RedactedBodyPropagated {
			return true
		}
	}
	return false
}

// HasAnyRotatingBody reports whether m marks any request body field or form
// key as a rotating credential ("rotating.body.*").
func (m *Mock) HasAnyRotatingBody() bool {
	for _, p := range m.RedactedList() {
		if strings.HasPrefix(p, redactedRotatingBodyPrefix) {
			return true
		}
	}
	return false
}

// HasRedactedBodyPath reports whether m marks dotPath (relative to body, e.g.
// "password" or "items[0].token") as redacted via whole-body, propagated,
// exact, or array-normalized ("items[].token") entries.
func (m *Mock) HasRedactedBodyPath(dotPath string) bool {
	for _, p := range m.RedactedList() {
		if p == RedactedBody || p == RedactedBodyPropagated {
			return true
		}
		if dotPath == "" {
			continue
		}
		if matchBodyPath(p, RedactedBodyPrefix, dotPath) ||
			matchBodyPath(p, redactedRotatingBodyPrefix, dotPath) {
			return true
		}
	}
	return false
}

// HasRotatingBodyPath reports whether m marks dotPath (relative to body) as a
// rotating credential via exact or array-normalized "rotating.body.<path>".
func (m *Mock) HasRotatingBodyPath(dotPath string) bool {
	if dotPath == "" {
		return false
	}
	for _, p := range m.RedactedList() {
		if matchBodyPath(p, redactedRotatingBodyPrefix, dotPath) {
			return true
		}
	}
	return false
}

// HasRedactedFormKey reports whether m marks form key as redacted.
func (m *Mock) HasRedactedFormKey(key string) bool {
	for _, p := range m.RedactedList() {
		if p == RedactedBody || p == RedactedBodyPropagated {
			return true
		}
		if key == "" {
			continue
		}
		if matchPrefixSuffix(p, RedactedBodyFormPrefix, key) ||
			matchPrefixSuffix(p, redactedRotatingFormPrefix, key) {
			return true
		}
	}
	return false
}

// HasRotatingFormKey reports whether m marks form key as a rotating credential.
func (m *Mock) HasRotatingFormKey(key string) bool {
	if key == "" {
		return false
	}
	for _, p := range m.RedactedList() {
		if matchPrefixSuffix(p, redactedRotatingFormPrefix, key) {
			return true
		}
	}
	return false
}

// HasRedactedMultipartPart reports whether m marks multipart part name as
// redacted.
func (m *Mock) HasRedactedMultipartPart(name string) bool {
	for _, p := range m.RedactedList() {
		if p == RedactedBody || p == RedactedBodyPropagated {
			return true
		}
		if name != "" && matchPrefixSuffix(p, RedactedBodyMultipartPrefix, name) {
			return true
		}
	}
	return false
}

// matchPrefixSuffix checks entry == prefix+suffix with zero allocations.
func matchPrefixSuffix(entry, prefix, suffix string) bool {
	return len(entry) == len(prefix)+len(suffix) &&
		strings.HasPrefix(entry, prefix) &&
		entry[len(prefix):] == suffix
}

// matchBodyPath checks whether entry equals prefix+dotPath or prefix+normalized(dotPath),
// where normalized replaces numeric "[digits]" segments with "[]". Zero allocations.
func matchBodyPath(entry, prefix, dotPath string) bool {
	if !strings.HasPrefix(entry, prefix) {
		return false
	}
	target := entry[len(prefix):]
	if target == dotPath {
		return true
	}
	return matchesNormalizedArrayPath(target, dotPath)
}

// matchesNormalizedArrayPath reports whether target equals dotPath after
// replacing numeric "[digits]" index segments in dotPath with "[]". Zero allocations.
func matchesNormalizedArrayPath(target, dotPath string) bool {
	ti, di := 0, 0
	for ti < len(target) && di < len(dotPath) {
		if target[ti] != dotPath[di] {
			return false
		}
		if target[ti] == '[' {
			ti++
			di++
			if ti < len(target) && target[ti] == ']' {
				for di < len(dotPath) && dotPath[di] >= '0' && dotPath[di] <= '9' {
					di++
				}
				if di >= len(dotPath) || dotPath[di] != ']' {
					return false
				}
				ti++
				di++
				continue
			}
			continue
		}
		ti++
		di++
	}
	return ti == len(target) && di == len(dotPath)
}
