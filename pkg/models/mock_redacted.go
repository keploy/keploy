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
	redactedRotatingHeaderPrefix    = RedactedRotatingPrefix + RedactedHeaderPrefix
	redactedRotatingQueryPrefix     = RedactedRotatingPrefix + RedactedURLQueryPrefix
	redactedRotatingBodyPrefix      = RedactedRotatingPrefix + RedactedBodyPrefix
	redactedArrayBodyPrefix         = RedactedBody + "["
	redactedRotatingArrayBodyPrefix = RedactedRotatingPrefix + redactedArrayBodyPrefix
	redactedRotatingFormPrefix      = RedactedRotatingPrefix + RedactedBodyFormPrefix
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

// HasAnyRedactedQuery reports whether m marks any query parameter (static or
// rotating) or its raw query string as redacted.
func (m *Mock) HasAnyRedactedQuery() bool {
	for _, p := range m.RedactedList() {
		if p == RedactedURLRawQuery ||
			strings.HasPrefix(p, RedactedURLQueryPrefix) ||
			strings.HasPrefix(p, redactedRotatingQueryPrefix) {
			return true
		}
	}
	return false
}

// HasExactQuery reports whether m marks query parameter name directly (static
// "url.query.<name>" or "rotating.url.query.<name>"), without "url.rawquery"
// wildcarding.
func (m *Mock) HasExactQuery(name string) bool {
	if name == "" {
		return false
	}
	for _, p := range m.RedactedList() {
		if matchPrefixSuffix(p, RedactedURLQueryPrefix, name) ||
			matchPrefixSuffix(p, redactedRotatingQueryPrefix, name) {
			return true
		}
	}
	return false
}

// HasRedactedQuery reports whether m marks query parameter name (static or
// rotating) or the whole raw query string as redacted.
func (m *Mock) HasRedactedQuery(name string) bool {
	for _, p := range m.RedactedList() {
		if p == RedactedURLRawQuery ||
			(name != "" && (matchPrefixSuffix(p, RedactedURLQueryPrefix, name) ||
				matchPrefixSuffix(p, redactedRotatingQueryPrefix, name))) {
			return true
		}
	}
	return false
}

// HasRotatingQuery reports whether m marks query parameter name as a rotating
// credential ("rotating.url.query.<name>").
func (m *Mock) HasRotatingQuery(name string) bool {
	if name == "" {
		return false
	}
	for _, p := range m.RedactedList() {
		if matchPrefixSuffix(p, redactedRotatingQueryPrefix, name) {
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
			strings.HasPrefix(p, redactedArrayBodyPrefix) ||
			strings.HasPrefix(p, redactedRotatingBodyPrefix) ||
			strings.HasPrefix(p, RedactedRotatingPrefix+redactedArrayBodyPrefix) {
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
		if strings.HasPrefix(p, redactedRotatingBodyPrefix) ||
			strings.HasPrefix(p, redactedRotatingArrayBodyPrefix) {
			return true
		}
	}
	return false
}

// HasRedactedBodyPath reports whether m marks dotPath (relative to body, e.g.
// "password" or "items[0].token") as redacted via whole-body, exact, or
// array-normalized ("items[].token") entries.
func (m *Mock) HasRedactedBodyPath(dotPath string) bool {
	for _, p := range m.RedactedList() {
		if p == RedactedBody {
			return true
		}
		if dotPath == "" || p == RedactedBodyPropagated {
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
		if p == RedactedBody {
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
		if p == RedactedBody {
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
	if dotPath != "" && dotPath[0] == '[' {
		// A document whose root is an array: "body[0].token" / "body[].token".
		prefix = prefix[:len(prefix)-1]
	}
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

// RedactedLookup is an immutable, O(1) lookup index built once from a Mock's
// explicit Redacted positions. A nil *RedactedLookup safely reports false for
// every query so unmarked mocks incur zero allocations.
type RedactedLookup struct {
	hasMarks          bool
	wholeBody         bool
	bodyPropagated    bool
	urlPath           bool
	rawQuery          bool
	hasWildcardBody   bool
	hasWildcardRot    bool
	headers           map[string]bool
	rotatingHeaders   map[string]bool
	queries           map[string]bool
	rotatingQueries   map[string]bool
	bodyPaths         map[string]bool
	rotatingBodyPaths map[string]bool
	mixedBodyPaths    []string
	mixedRotatingBody []string
	formKeys          map[string]bool
	rotatingFormKeys  map[string]bool
	multipartParts    map[string]bool
}

// NewRedactedLookup builds an immutable O(1) lookup view over m.Redacted.
// Returns nil with zero allocations when m is nil or has no redaction marks.
func NewRedactedLookup(m *Mock) *RedactedLookup {
	positions := m.RedactedList()
	if len(positions) == 0 {
		return nil
	}
	l := &RedactedLookup{hasMarks: true}
	for _, p := range positions {
		switch {
		case p == "":
			continue
		case p == RedactedURLPath:
			l.urlPath = true
		case p == RedactedURLRawQuery:
			l.rawQuery = true
		case p == RedactedBody:
			l.wholeBody = true
		case p == RedactedBodyPropagated:
			l.bodyPropagated = true
		case strings.HasPrefix(p, RedactedHeaderPrefix):
			if name := toLowerASCIIFast(p[len(RedactedHeaderPrefix):]); name != "" {
				addSet(&l.headers, name)
			}
		case strings.HasPrefix(p, redactedRotatingHeaderPrefix):
			if name := toLowerASCIIFast(p[len(redactedRotatingHeaderPrefix):]); name != "" {
				addSet(&l.headers, name)
				addSet(&l.rotatingHeaders, name)
			}
		case strings.HasPrefix(p, RedactedURLQueryPrefix):
			if name := p[len(RedactedURLQueryPrefix):]; name != "" {
				addSet(&l.queries, name)
			}
		case strings.HasPrefix(p, redactedRotatingQueryPrefix):
			if name := p[len(redactedRotatingQueryPrefix):]; name != "" {
				addSet(&l.queries, name)
				addSet(&l.rotatingQueries, name)
			}
		case strings.HasPrefix(p, RedactedBodyFormPrefix):
			if key := p[len(RedactedBodyFormPrefix):]; key != "" {
				addSet(&l.formKeys, key)
				insertBodyPath(&l.bodyPaths, &l.mixedBodyPaths, &l.hasWildcardBody, p[len(RedactedBodyPrefix):])
			}
		case strings.HasPrefix(p, redactedRotatingFormPrefix):
			if key := p[len(redactedRotatingFormPrefix):]; key != "" {
				addSet(&l.formKeys, key)
				addSet(&l.rotatingFormKeys, key)
				bodyRest := p[len(redactedRotatingBodyPrefix):]
				insertBodyPath(&l.bodyPaths, &l.mixedBodyPaths, &l.hasWildcardBody, bodyRest)
				insertBodyPath(&l.rotatingBodyPaths, &l.mixedRotatingBody, &l.hasWildcardRot, bodyRest)
			}
		case strings.HasPrefix(p, RedactedBodyMultipartPrefix):
			if name := p[len(RedactedBodyMultipartPrefix):]; name != "" {
				addSet(&l.multipartParts, name)
				insertBodyPath(&l.bodyPaths, &l.mixedBodyPaths, &l.hasWildcardBody, p[len(RedactedBodyPrefix):])
			}
		case strings.HasPrefix(p, RedactedBodyPrefix):
			insertBodyPath(&l.bodyPaths, &l.mixedBodyPaths, &l.hasWildcardBody, p[len(RedactedBodyPrefix):])
		case strings.HasPrefix(p, redactedArrayBodyPrefix):
			insertBodyPath(&l.bodyPaths, &l.mixedBodyPaths, &l.hasWildcardBody, p[len(RedactedBody):])
		case strings.HasPrefix(p, redactedRotatingBodyPrefix):
			bodyRest := p[len(redactedRotatingBodyPrefix):]
			insertBodyPath(&l.bodyPaths, &l.mixedBodyPaths, &l.hasWildcardBody, bodyRest)
			insertBodyPath(&l.rotatingBodyPaths, &l.mixedRotatingBody, &l.hasWildcardRot, bodyRest)
		case strings.HasPrefix(p, redactedRotatingArrayBodyPrefix):
			bodyRest := p[len(RedactedRotatingPrefix)+len(RedactedBody):]
			insertBodyPath(&l.bodyPaths, &l.mixedBodyPaths, &l.hasWildcardBody, bodyRest)
			insertBodyPath(&l.rotatingBodyPaths, &l.mixedRotatingBody, &l.hasWildcardRot, bodyRest)
		}
	}
	return l
}

// HasMarks reports whether any explicit redaction positions were indexed.
func (l *RedactedLookup) HasMarks() bool {
	return l != nil && l.hasMarks
}

// HasWholeBodyMark reports whether the whole-body mark ("body") is present.
func (l *RedactedLookup) HasWholeBodyMark() bool {
	return l != nil && l.wholeBody
}

// HasBodyPropagated reports whether "body.propagated" is present.
func (l *RedactedLookup) HasBodyPropagated() bool {
	return l != nil && l.bodyPropagated
}

// HasRedactedBody reports whether the whole body, propagated body, or any body
// field/form key/multipart part is marked redacted.
func (l *RedactedLookup) HasRedactedBody() bool {
	return l != nil && (l.wholeBody || l.bodyPropagated || len(l.bodyPaths) > 0 || len(l.formKeys) > 0 || len(l.multipartParts) > 0)
}

// HasAnyRotatingBody reports whether any body field or form key is marked
// rotating.
func (l *RedactedLookup) HasAnyRotatingBody() bool {
	return l != nil && (len(l.rotatingBodyPaths) > 0 || len(l.rotatingFormKeys) > 0)
}

// HasExactBodyPath reports whether dotPath is marked directly (exact or
// array-normalized, static or rotating), without whole-body ("body") or
// "body.propagated" wildcarding.
func (l *RedactedLookup) HasExactBodyPath(dotPath string) bool {
	if l == nil {
		return false
	}
	return lookupBodyPath(l.bodyPaths, l.mixedBodyPaths, l.hasWildcardBody, dotPath)
}

// HasRedactedBodyPath reports whether dotPath is marked via whole-body ("body")
// or an exact/array-normalized body mark. "body.propagated" is never a wildcard.
func (l *RedactedLookup) HasRedactedBodyPath(dotPath string) bool {
	if l == nil {
		return false
	}
	return l.wholeBody || lookupBodyPath(l.bodyPaths, l.mixedBodyPaths, l.hasWildcardBody, dotPath)
}

// HasRotatingBodyPath reports whether dotPath is marked as a rotating body
// credential via exact or array-normalized "rotating.body.<path>".
func (l *RedactedLookup) HasRotatingBodyPath(dotPath string) bool {
	if l == nil {
		return false
	}
	return lookupBodyPath(l.rotatingBodyPaths, l.mixedRotatingBody, l.hasWildcardRot, dotPath)
}

// HasExactFormKey reports whether form key is marked directly (static or
// rotating), without whole-body ("body") or "body.propagated" wildcarding.
func (l *RedactedLookup) HasExactFormKey(key string) bool {
	return l != nil && key != "" && l.formKeys[key]
}

// HasRedactedFormKey reports whether form key is marked via whole-body ("body")
// or an explicit form key mark. "body.propagated" is never a wildcard.
func (l *RedactedLookup) HasRedactedFormKey(key string) bool {
	return l != nil && (l.wholeBody || (key != "" && l.formKeys[key]))
}

// HasRotatingFormKey reports whether form key is marked as a rotating
// credential ("rotating.body.form.<key>").
func (l *RedactedLookup) HasRotatingFormKey(key string) bool {
	return l != nil && key != "" && l.rotatingFormKeys[key]
}

// HasExactMultipartPart reports whether multipart part name is marked directly,
// without whole-body ("body") or "body.propagated" wildcarding.
func (l *RedactedLookup) HasExactMultipartPart(name string) bool {
	return l != nil && name != "" && l.multipartParts[name]
}

// HasRedactedMultipartPart reports whether multipart part name is marked via
// whole-body ("body") or an explicit multipart mark. "body.propagated" is never
// a wildcard.
func (l *RedactedLookup) HasRedactedMultipartPart(name string) bool {
	return l != nil && (l.wholeBody || (name != "" && l.multipartParts[name]))
}

// HasAnyRedactedHeader reports whether any request header (static or rotating)
// is marked redacted.
func (l *RedactedLookup) HasAnyRedactedHeader() bool {
	return l != nil && len(l.headers) > 0
}

// HasRedactedHeader reports whether header name (case-insensitive ASCII) is
// marked redacted (static or rotating).
func (l *RedactedLookup) HasRedactedHeader(name string) bool {
	if l == nil || name == "" || len(l.headers) == 0 {
		return false
	}
	return l.headers[toLowerASCIIFast(name)]
}

// HasRotatingHeader reports whether header name (case-insensitive ASCII) is
// marked as a rotating credential ("rotating.header.<name>").
func (l *RedactedLookup) HasRotatingHeader(name string) bool {
	if l == nil || name == "" || len(l.rotatingHeaders) == 0 {
		return false
	}
	return l.rotatingHeaders[toLowerASCIIFast(name)]
}

// HasAnyRedactedQuery reports whether any query parameter or raw query string
// is marked redacted.
func (l *RedactedLookup) HasAnyRedactedQuery() bool {
	return l != nil && (l.rawQuery || len(l.queries) > 0)
}

// HasExactQuery reports whether query parameter name is marked directly (static
// or rotating), without "url.rawquery" wildcarding.
func (l *RedactedLookup) HasExactQuery(name string) bool {
	return l != nil && name != "" && l.queries[name]
}

// HasRedactedQuery reports whether query parameter name is marked via
// "url.rawquery" or an explicit query mark.
func (l *RedactedLookup) HasRedactedQuery(name string) bool {
	return l != nil && (l.rawQuery || (name != "" && l.queries[name]))
}

// HasRotatingQuery reports whether query parameter name is marked as a rotating
// credential ("rotating.url.query.<name>").
func (l *RedactedLookup) HasRotatingQuery(name string) bool {
	return l != nil && name != "" && l.rotatingQueries[name]
}

// HasRedactedURLPath reports whether "url.path" is marked.
func (l *RedactedLookup) HasRedactedURLPath() bool {
	return l != nil && l.urlPath
}

// HasRedactedRawQuery reports whether "url.rawquery" is marked.
func (l *RedactedLookup) HasRedactedRawQuery() bool {
	return l != nil && l.rawQuery
}

func addSet(set *map[string]bool, key string) {
	if *set == nil {
		*set = make(map[string]bool)
	}
	(*set)[key] = true
}

func toLowerASCIIFast(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			return strings.ToLower(s)
		}
	}
	return s
}

func hasNumericArrayIndex(p string) bool {
	for i := 0; i < len(p); i++ {
		if p[i] != '[' {
			continue
		}
		j := i + 1
		for j < len(p) && p[j] >= '0' && p[j] <= '9' {
			j++
		}
		if j > i+1 && j < len(p) && p[j] == ']' {
			return true
		}
	}
	return false
}

func insertBodyPath(set *map[string]bool, mixed *[]string, hasWild *bool, p string) {
	if p == "" {
		return
	}
	addSet(set, p)
	if strings.Contains(p, "[]") {
		*hasWild = true
		if hasNumericArrayIndex(p) {
			*mixed = append(*mixed, p)
		}
	}
}

func lookupBodyPath(set map[string]bool, mixed []string, hasWild bool, dotPath string) bool {
	if len(set) == 0 || dotPath == "" {
		return false
	}
	if set[dotPath] {
		return true
	}
	if hasWild && strings.IndexByte(dotPath, '[') >= 0 {
		var stack [128]byte
		var buf []byte
		if len(dotPath) <= len(stack) {
			buf = stack[:0]
		} else {
			buf = make([]byte, 0, len(dotPath))
		}
		changed := false
		for i := 0; i < len(dotPath); {
			if dotPath[i] == '[' {
				j := i + 1
				for j < len(dotPath) && dotPath[j] >= '0' && dotPath[j] <= '9' {
					j++
				}
				if j > i+1 && j < len(dotPath) && dotPath[j] == ']' {
					buf = append(buf, '[', ']')
					i = j + 1
					changed = true
					continue
				}
			}
			buf = append(buf, dotPath[i])
			i++
		}
		if changed && set[string(buf)] {
			return true
		}
		for _, p := range mixed {
			if matchesNormalizedArrayPath(p, dotPath) {
				return true
			}
		}
	}
	return false
}
