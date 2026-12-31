package mocknoise

import (
	"bytes"
	"encoding/json"
	"net"
	"regexp"
	"regexp/syntax"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

// PlaceVerdict is the per-place comparison outcome between a recorded request
// value and a live request value under the shared request-masking rules:
//
//   - PlaceEqual: the place is unmasked and equal, deterministic re-masking
//     proved equality, or on a recording without keployPIINoise an in-doubt
//     keployPIIFields place is byte-equal (a fake never equals a real value).
//   - PlaceDifferent: an unmasked place judged different by the protocol's
//     clear-place judge (another call, always), clear literal segments around
//     an embedded noise token differ or a masked gap carries a separator absent
//     from the fake, a one-sided key/arg exists, a JSON scalar type differs, or
//     deterministic re-masking proved inequality.
//   - PlaceMasked: the place is masked (or in doubt and differing without
//     keployPIINoise, or the recording's request is blanked/dropped) and
//     deterministic re-masking could not decide it. A masked place never counts
//     as "equal" and never excuses any other place.
//   - PlaceDynamic: an unmasked place whose raw values differ, but the
//     protocol's clear-place judge classified it as an allowed dynamic value
//     (new timestamp, weekday, app-made id, measured value, or protocol-excused
//     unclear change). Never counts as PlaceDifferent and never refuses a call.
type PlaceVerdict uint8

const (
	// PlaceEqual reports that the recorded and live values at this place match
	// in clear text, via deterministic re-masking, or by byte-equality at an
	// in-doubt keployPIIFields place on a recording without keployPIINoise.
	PlaceEqual PlaceVerdict = iota
	// PlaceDifferent reports that an unmasked value (or clear segment of a
	// compound value, or deterministically re-masked value) at this place
	// differs: this recording is for another call.
	PlaceDifferent
	// PlaceMasked reports that this place is masked (or undecidable without
	// the record-time masking key); it neither proves a match nor excuses any
	// clear-text mismatch at another place.
	PlaceMasked
	// PlaceDynamic reports that an unmasked place differed in raw text, but
	// the protocol's ClearPlaceJudge allowed it (e.g. a new timestamp, weekday,
	// app-made UUID, or measured value). It does not set HasClearMismatch.
	PlaceDynamic
)

// String returns a short human-readable label for v.
func (v PlaceVerdict) String() string {
	switch v {
	case PlaceEqual:
		return "equal"
	case PlaceDifferent:
		return "different"
	case PlaceMasked:
		return "masked"
	case PlaceDynamic:
		return "dynamic"
	default:
		return "unknown"
	}
}

// ClearPlaceJudge is an optional protocol-supplied judge for unmasked places
// whose recorded and live values differ. An unmasked place is judged exactly
// as it would be without any mask: the protocol decides whether a differing
// unmasked value is a dynamic value (new time, weekday, app-made ID, measured
// value -> return PlaceDynamic or PlaceEqual), undecidable (PlaceMasked), or a
// real difference (PlaceDifferent). Only PlaceDifferent marks the recording as
// another call. When nil, differing unmasked values default to PlaceDifferent.
type ClearPlaceJudge func(path, recordedVal, liveVal string) PlaceVerdict

// RequestPlaceMatcherOptions configures optional remasking and clear-place
// judging for NewRequestPlaceMatcherWithOptions.
type RequestPlaceMatcherOptions struct {
	// Remasker overrides the process-wide deterministic re-masker when non-nil.
	Remasker MaskedValueRemasker
	// ClearJudge evaluates differing unmasked places using the protocol's
	// normal unmasked rules (timestamps, weekdays, app-made IDs, etc.).
	ClearJudge ClearPlaceJudge
	// IgnoreMockNoise, when true, ignores Spec.ReqBodyNoise and unanchored or
	// wildcard Mock.Noise (which may carry learned noise marks rather than
	// PII/redaction masks) while keeping anchored literal secret/mask patterns
	// ("^...$" and "(?i)^...$") in Mock.Noise alongside explicit PII/redaction
	// metadata (keployPII, keployPIIFields, keployRedaction, keployPIIUnmasked,
	// and detector fallback). User-configured noise stays controlled separately
	// by the caller.
	IgnoreMockNoise bool
	// HasAnchoredNoiseProof indicates the recording carries at least one
	// anchored literal Mock.Noise entry evaluated separately by the caller
	// (for example when sharing one label-only RequestPlaceMatcher across
	// recordings that have identical metadata labels).
	HasAnchoredNoiseProof bool
}

// RequestPlace carries the recorded and live values at one logical place of a
// request (for example a SQL parameter, JSON field, protobuf field, HTTP query
// parameter, or message key).
type RequestPlace struct {
	// Path is the canonical field or place name (e.g. "customer", "email",
	// "request.body.email", "body.parameters.1"). May be empty for positional
	// protocols where only value-based Mock.Noise patterns are available.
	Path string
	// Recorded is the recorded value at this place.
	Recorded string
	// Live is the live value at this place.
	Live string
	// CaseInsensitive compares unmasked clear-text values with ASCII/Unicode
	// case folding (strings.EqualFold) when true. Default false uses exact
	// string equality.
	CaseInsensitive bool
	// ExpandJSON, when true and both Recorded and Live are valid bounded JSON
	// containers (object or array), expands this place into sorted leaf places
	// so a masked JSON leaf (e.g. "email") never excuses a differing clear
	// sibling (e.g. "customer") and never causes a false refusal when clear
	// siblings match.
	ExpandJSON bool
	// TypeMismatch marks two JSON scalars that stringify identically but carry
	// distinct JSON types (for example 1 vs "1" or null vs "null").
	TypeMismatch bool
}

// PlaceEval is the detailed per-place comparison outcome.
type PlaceEval struct {
	// Verdict is PlaceEqual, PlaceDifferent, PlaceMasked, or PlaceDynamic.
	Verdict PlaceVerdict
	// UsedRemask is true when deterministic re-masking decided Verdict
	// (either PlaceEqual or PlaceDifferent).
	UsedRemask bool
	// UsedFormFallback is true when Verdict is PlaceMasked and FormCompatible
	// succeeded via strict masked-form checking.
	UsedFormFallback bool
	// FormCompatible is true when Verdict is PlaceMasked and the live value (or
	// every masked gap in a compound value) is compatible with the recorded
	// masked value's length and form.
	FormCompatible bool
	// Kind is the PII/mask kind label when masked ("email", "noise",
	// "noise_within", "blanked", "dropped", "json_masked",
	// "json_partial_mask", "dynamic", etc.).
	Kind string
}

// PlacesSummary aggregates per-place verdicts across all places of a request.
type PlacesSummary struct {
	// Verdicts holds the per-place outcome in the same order as the input
	// places slice. For an ExpandJSON container place that matched on clear
	// leaves while carrying one or more masked leaves, Verdicts[i] carries
	// Verdict=PlaceEqual and Kind="json_partial_mask" while MaskedCount holds
	// the exact masked leaf count.
	Verdicts []PlaceEval
	// EqualCount is the number of PlaceEqual places (clear, remask-proven, or
	// byte-equal in-doubt without keployPIINoise).
	EqualCount int
	// DifferentCount is the number of PlaceDifferent places.
	DifferentCount int
	// MaskedCount is the number of PlaceMasked (not decidable) places.
	MaskedCount int
	// DynamicCount is the number of PlaceDynamic places (allowed by
	// ClearPlaceJudge; does not cause a refusal).
	DynamicCount int
	// FirstDifferentPath records the path of the first PlaceDifferent place
	// (including expanded JSON leaf paths) so callers can name the differing
	// place on refusal.
	FirstDifferentPath string
	// HasClearMismatch is true iff DifferentCount > 0 (Rule a: another call,
	// always reject this recording).
	HasClearMismatch bool
	// HasClearDecision is true iff DifferentCount == 0 && EqualCount > 0
	// (Rule c: at least one clear or remask-proven place matched and zero
	// clear places differed).
	HasClearDecision bool
	// AllMaskedOrEmpty is true iff DifferentCount == 0 && EqualCount == 0 &&
	// (MaskedCount > 0 || DynamicCount > 0) (Rule d: evaluated places carried
	// no deciding clear match).
	AllMaskedOrEmpty bool
	// AllMaskedFormOK is true iff every PlaceMasked place had
	// FormCompatible == true.
	AllMaskedFormOK bool
}

type placePIIEntry struct {
	kind     string
	path     string // lowercased, normalized with side/protocol prefixes stripped
	leaf     string // lowercased last dot-segment
	rawPath  string // trimmed raw path from keployPIIFields for MaybeSamePlace
	bareKind bool   // true for bare "<pii_kind>: <mock_kind>" (e.g. "phone: zookeeper")
}

type compoundSpan struct {
	start int
	end   int
}

// RequestPlaceMatcher evaluates per-place request equality and masking for a
// single recording. Build it ONCE per recording (for example during index build
// or once per recording in a shared batched pass) and reuse it concurrently
// across callers: it is immutable after construction, holds no locks, and
// retains no request or response bodies from *models.Mock.
type RequestPlaceMatcher struct {
	mockKind          models.Kind
	metaMock          *models.Mock // metadata-only shallow stub (0 bodies); nil when unnecessary
	matcher           *MaskedValueMatcher
	ncRegexOnly       *util.NoiseChecker // non-nil only when non-literal regex patterns exist
	remask            MaskedValueRemasker
	detector          MaskedValueDetector
	clearJudge        ClearPlaceJudge
	piiFields         []placePIIEntry
	piiTruncated      bool
	noiseExactSet     map[string]struct{} // O(1) exact literal noise lookup (no regex cache thrash)
	noiseLiterals     []string            // sorted longest-first for boundary-checked compound spans
	noiseUnanchored   []*regexp.Regexp    // non-literal unanchored regexes for compound spans
	hasAnyMaskMeta    bool
	hasPIINoiseProof  bool
	hasNonEmptyNoise  bool
	hasRedaction      bool
	hasReqBodyNoise   bool
	reqBodyNoisePaths []string
	wholeReqUnclear   bool
	wholeReqReason    string
	allowPerPlaceIdx  bool
	allowDetectorFall bool
	isLegacyMasked    bool
}

// NewRequestPlaceMatcher constructs an immutable per-recording place matcher
// for m using the process-wide registered remasker/detector (if any).
func NewRequestPlaceMatcher(m *models.Mock) *RequestPlaceMatcher {
	return NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{})
}

// NewRequestPlaceMatcherWithRemasker constructs an immutable per-recording
// place matcher for m with an explicit remasker override (falling back to the
// process-wide remasker when remask is nil).
func NewRequestPlaceMatcherWithRemasker(m *models.Mock, remask MaskedValueRemasker) *RequestPlaceMatcher {
	return NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{Remasker: remask})
}

// NewRequestPlaceMatcherWithOptions constructs an immutable per-recording place
// matcher for m with optional remasker and protocol clear-place judge. It never
// retains m's request or response bodies.
func NewRequestPlaceMatcherWithOptions(m *models.Mock, opts RequestPlaceMatcherOptions) *RequestPlaceMatcher {
	rpm := &RequestPlaceMatcher{
		clearJudge: opts.ClearJudge,
	}
	if m == nil {
		return rpm
	}
	rpm.mockKind = m.Kind

	remask := opts.Remasker
	if remask == nil {
		if p := registeredRemasker.Load(); p != nil {
			remask = *p
		}
	}
	rpm.remask = remask
	if p := registeredDetector.Load(); p != nil {
		rpm.detector = *p
	}

	md := m.Spec.Metadata
	if len(md) > 0 {
		if hasDroppedRequestUnmasked(md[piiUnmaskedMetadataKey]) {
			rpm.wholeReqUnclear = true
			rpm.wholeReqReason = "dropped"
		} else if strings.EqualFold(strings.TrimSpace(md[PIIMetadataKey]), PIIBlankedStamp) {
			rpm.wholeReqUnclear = true
			rpm.wholeReqReason = "blanked"
		}
		if !opts.IgnoreMockNoise {
			rpm.hasPIINoiseProof = strings.TrimSpace(md[PIINoiseMetadataKey]) != ""
		}
		rpm.piiFields, rpm.piiTruncated = parsePlacePIIFieldsForKind(md[PIIFieldsMetadataKey], m.Kind)
		rpm.hasRedaction = hasRedactionStamp(md)
	}

	var nonEmptyNoise []string
	if !opts.IgnoreMockNoise {
		rpm.hasReqBodyNoise = len(m.Spec.ReqBodyNoise) > 0
		if rpm.hasReqBodyNoise {
			rpm.reqBodyNoisePaths = make([]string, 0, len(m.Spec.ReqBodyNoise))
			for noisePath := range m.Spec.ReqBodyNoise {
				if trimmed := strings.TrimSpace(noisePath); trimmed != "" {
					rpm.reqBodyNoisePaths = append(rpm.reqBodyNoisePaths, strings.Clone(trimmed))
				}
			}
		}
		nonEmptyNoise = make([]string, 0, len(m.Noise))
		for _, pat := range m.Noise {
			if strings.TrimSpace(pat) != "" {
				nonEmptyNoise = append(nonEmptyNoise, pat)
			}
		}
		rpm.hasNonEmptyNoise = len(nonEmptyNoise) > 0
	} else if len(m.Noise) > 0 {
		// Preserve anchored literal secret/mask patterns ("^...$" / "(?i)^...$")
		// written by the released version secret redaction even when no metadata keys exist,
		// while ignoring unanchored/wildcard Mock.Noise and Spec.ReqBodyNoise.
		for _, pat := range m.Noise {
			if isAnchoredMaskNoisePattern(pat) {
				nonEmptyNoise = append(nonEmptyNoise, strings.TrimSpace(pat))
			}
		}
		rpm.hasNonEmptyNoise = len(nonEmptyNoise) > 0
	}

	hasPIIMasked := models.MockHasPIIMaskedValues(m)
	rpm.hasAnyMaskMeta = rpm.wholeReqUnclear ||
		rpm.hasNonEmptyNoise ||
		len(rpm.piiFields) > 0 ||
		rpm.piiTruncated ||
		rpm.hasRedaction ||
		rpm.hasReqBodyNoise ||
		hasPIIMasked

	if rpm.hasNonEmptyNoise {
		var nonLitPatterns []string
		rpm.noiseExactSet, rpm.noiseLiterals, rpm.noiseUnanchored, nonLitPatterns = compileCompoundNoiseMatchers(nonEmptyNoise)
		if len(nonLitPatterns) > 0 {
			rpm.ncRegexOnly = util.NewNoiseChecker(nonLitPatterns)
		}
	}

	rpm.isLegacyMasked = IsLegacyMaskedRecording(m)

	// Detector fallback applies on older recordings without Mock.Noise
	//  and on
	// PII-masked recordings without the keployPIINoise proof key. The detector
	// never excuses clear-text IDs such as customer UUIDs.
	unaccountedPIIFields := hasPIIMasked && !rpm.hasPIINoiseProof
	hasAnchoredNoise := rpm.hasNonEmptyNoise || opts.HasAnchoredNoiseProof
	if !rpm.wholeReqUnclear && rpm.hasAnyMaskMeta {
		if (!hasAnchoredNoise && (hasPIIMasked || rpm.hasRedaction)) || unaccountedPIIFields {
			rpm.allowDetectorFall = true
		}
	}

	// Build a tiny metadata-only stub (0 request/response bodies retained) ONLY
	// when remasker, detector, or legacy fallback needs mock metadata.
	if rpm.hasAnyMaskMeta && (rpm.remask != nil || (rpm.allowDetectorFall && rpm.detector != nil) || rpm.isLegacyMasked) {
		rpm.metaMock = cloneMockMetadataOnly(m, nonEmptyNoise)
		if rpm.isLegacyMasked {
			rpm.matcher = NewMaskedValueMatcherWithRemasker(rpm.metaMock, remask)
		}
	}

	// Per-place indexing (allowing both positional value-based indexers and
	// named-field indexers to mark ONLY masked slots unsafe while keeping clear
	// sibling IDs O(1)-indexed) is safe when:
	//   - the recording carries no mask metadata at all (plain or bare stamp), OR
	//   - the request is neither blanked nor dropped, has no ReqBodyNoise, AND:
	//     * keployPIINoise proof is present (every PII-masked value is in
	//       Mock.Noise) with no unnoised keployRedaction, OR
	//     * keployPIIFields is not truncated ("and more", ellipsis, "a field")
	//       and Mock.Noise gives 1-to-1 unambiguous kind-compatible literal
	//       coverage for every keployPIIFields entry (and leaves room for
	//       keployRedaction when present).
	if !rpm.hasAnyMaskMeta {
		rpm.allowPerPlaceIdx = true
	} else if !rpm.wholeReqUnclear && !rpm.hasReqBodyNoise {
		if rpm.hasPIINoiseProof {
			if !rpm.hasRedaction || rpm.hasNonEmptyNoise {
				rpm.allowPerPlaceIdx = true
			}
		} else if rpm.hasNonEmptyNoise && !rpm.piiTruncated {
			if !hasPIIMasked || piiEntriesCoveredByNoisePatterns(rpm.piiFields, nonEmptyNoise, rpm.hasRedaction) {
				rpm.allowPerPlaceIdx = true
			}
		}
	}

	return rpm
}

// WithClearJudge returns a shallow copy of rpm configured with judge so a
// caller can reuse a single cached per-recording RequestPlaceMatcher across
// protocol contexts without mutating shared state.
func (rpm *RequestPlaceMatcher) WithClearJudge(judge ClearPlaceJudge) *RequestPlaceMatcher {
	if rpm == nil {
		return &RequestPlaceMatcher{clearJudge: judge}
	}
	cp := *rpm
	cp.clearJudge = judge
	return &cp
}

func cloneMockMetadataOnly(m *models.Mock, nonEmptyNoise []string) *models.Mock {
	if m == nil {
		return nil
	}
	var mdCopy map[string]string
	if len(m.Spec.Metadata) > 0 {
		mdCopy = make(map[string]string, len(m.Spec.Metadata))
		for k, v := range m.Spec.Metadata {
			mdCopy[k] = v
		}
	}
	var noiseCopy []string
	if len(nonEmptyNoise) > 0 {
		noiseCopy = make([]string, len(nonEmptyNoise))
		copy(noiseCopy, nonEmptyNoise)
	}
	return &models.Mock{
		Kind:  m.Kind,
		Name:  m.Name,
		Noise: noiseCopy,
		Spec: models.MockSpec{
			Metadata: mdCopy,
		},
	}
}

// HasRequestMask reports whether the recording carries mask metadata requiring
// per-place evaluation (never true for a plain recording or bare keployPII
// stamp). Callers must never use this to switch off exact matching or refusal
// for a whole call; instead evaluate each place via IsPlaceMasked / EvalPlace.
func (rpm *RequestPlaceMatcher) HasRequestMask() bool {
	return rpm != nil && rpm.hasAnyMaskMeta
}

// IsWholeRequestUnclear reports whether the entire recording's request is
// blanked or had a dropped/unreadable request part.
func (rpm *RequestPlaceMatcher) IsWholeRequestUnclear() bool {
	return rpm != nil && rpm.wholeReqUnclear
}

// AllowsPerPlaceIndexing reports whether positional and named-field index
// builders (ShapeBucketIndex, BodyKeyIndex, repeat-UUID write guards) may
// safely classify individual places via IsPlaceMasked and keep clear sibling
// places O(1)-indexed. When false (blanked, dropped, ReqBodyNoise, truncated
// keployPIIFields without keployPIINoise, or legacy unnoised/mixed
// recordings), positional index builders must fail closed for the recording
// and let the shared batched pass evaluate places; named-field EvalPlace still
// limits doubt strictly to places named in keployPIIFields.
func (rpm *RequestPlaceMatcher) AllowsPerPlaceIndexing() bool {
	return rpm != nil && rpm.allowPerPlaceIdx
}

func (rpm *RequestPlaceMatcher) isExactNoiseMatch(val string) bool {
	if rpm == nil || val == "" {
		return false
	}
	if _, ok := rpm.noiseExactSet[val]; ok {
		return true
	}
	if rpm.ncRegexOnly != nil && rpm.ncRegexOnly.IsNoisy(val) {
		return true
	}
	return false
}

// IsPlaceMasked reports whether the single recorded place (path, recordedVal)
// is masked or in doubt (or unclear because the whole request is unclear).
// Substring matches inside a longer text count only when no letter or digit
// touches the matched span (e.g. a masked CVV "482" never marks order ID
// "1048213" as masked). With keployPIINoise proof present, only values matched
// by Mock.Noise are masked; without keployPIINoise, places named in
// keployPIIFields (whichever side) are also flagged so indexers keep clear
// sibling IDs in the quick index.
func (rpm *RequestPlaceMatcher) IsPlaceMasked(path, recordedVal string) bool {
	if rpm == nil || !rpm.hasAnyMaskMeta {
		return false
	}
	if rpm.wholeReqUnclear {
		return true
	}
	if rpm.hasNonEmptyNoise && recordedVal != "" {
		if rpm.isExactNoiseMatch(recordedVal) {
			return true
		}
		if len(rpm.findCompoundNoiseSpans(recordedVal)) > 0 {
			return true
		}
	}
	if !rpm.hasPIINoiseProof {
		if _, listed := rpm.matchPIIFieldByPath(path, recordedVal); listed {
			return true
		}
		if rpm.allowDetectorFall && rpm.detector != nil && recordedVal != "" {
			if _, ok := rpm.detector(rpm.metaMock, path, recordedVal, recordedVal); ok {
				return true
			}
		}
	}
	return false
}

// maybeMaskedPlace reports whether path may refer to any keployPIIFields entry
// hasBareKindPII reports whether keployPIIFields contains any bare-kind entry
// (e.g. "phone: zookeeper") with no field path.
func (rpm *RequestPlaceMatcher) hasBareKindPII() bool {
	if rpm == nil {
		return false
	}
	for _, entry := range rpm.piiFields {
		if entry.bareKind {
			return true
		}
	}
	return false
}

// maybePIIMaskedPlace reports whether path may refer to any keployPIIFields
// entry (or whole-request unclear state) using shared MaybeSamePlace, without
// treating ReqBodyNoise marks as PII masks during LearnGuard drift filtering.
func (rpm *RequestPlaceMatcher) maybePIIMaskedPlace(path string) bool {
	if rpm == nil || !rpm.hasAnyMaskMeta {
		return false
	}
	if rpm.wholeReqUnclear {
		return true
	}
	if rpm.hasPIINoiseProof || len(rpm.piiFields) == 0 || path == "" {
		return false
	}
	for _, entry := range rpm.piiFields {
		if entry.bareKind {
			continue
		}
		if entry.rawPath != "" && MaybeSamePlace(entry.rawPath, path) {
			return true
		}
	}
	return false
}

// maybeMaskedPlace reports whether path may refer to any keployPIIFields or
// ReqBodyNoise entry (or whole-request unclear state) using shared MaybeSamePlace.
func (rpm *RequestPlaceMatcher) maybeMaskedPlace(path string) bool {
	if rpm == nil || !rpm.hasAnyMaskMeta {
		return false
	}
	if rpm.wholeReqUnclear {
		return true
	}
	if path == "" {
		return len(rpm.reqBodyNoisePaths) > 0
	}
	for _, noisePath := range rpm.reqBodyNoisePaths {
		if MaybeSamePlace(noisePath, path) {
			return true
		}
	}
	if len(rpm.piiFields) == 0 {
		return false
	}
	for _, entry := range rpm.piiFields {
		if entry.bareKind {
			return true
		}
		if entry.rawPath != "" && MaybeSamePlace(entry.rawPath, path) {
			return true
		}
	}
	return false
}

func stripCollectPathEnvelope(toks []maybeTok) []maybeTok {
	restIdx := 0
	env := ""
	for restIdx < len(toks) {
		t := toks[restIdx]
		if t.isList {
			break
		}
		switch t.text {
		case "header", "headers", "query", "path", "pertest", "body", "form":
			env = t.text
			restIdx++
			goto doneOuter
		case "url":
			if restIdx+1 < len(toks) && !toks[restIdx+1].isList &&
				(toks[restIdx+1].text == "query" || toks[restIdx+1].text == "path") {
				env = toks[restIdx+1].text
				restIdx += 2
				goto doneOuter
			}
			goto doneOuter
		}
		if _, isEnv := maybeSameEnvWords[t.text]; isEnv {
			restIdx++
			continue
		}
		break
	}
doneOuter:
	rem := toks[restIdx:]
	if env != "" && env != "body" && env != "form" {
		return rem
	}
	if stripped, ok := stripMaybeKafkaToks(rem); ok {
		rem = stripped
	}
	for len(rem) > 0 {
		t := rem[0]
		if t.isList {
			break
		}
		switch t.text {
		case "payload", "payloaddata", "messagebody", "raw_body", "value", "bins":
			rem = rem[1:]
			continue
		}
		break
	}
	return rem
}

func strippedPathStats(raw string) (wordCount, totalLists int, endsWithList bool) {
	trim := strings.ToLower(strings.TrimSpace(raw))
	trim = strings.TrimRight(trim, ".")
	if trim == "" {
		return 0, 0, false
	}
	toks := stripCollectPathEnvelope(tokenizeMaybePath(trim))
	if len(toks) == 0 {
		return 0, 0, false
	}
	for _, t := range toks {
		if t.isList {
			totalLists++
		} else {
			wordCount++
		}
	}
	last := toks[len(toks)-1]
	return wordCount, totalLists, last.isList
}

func isUnnamedCollectMaskKey(raw string) bool {
	trim := strings.ToLower(strings.TrimRight(strings.TrimSpace(raw), "."))
	if trim == "" || trim == "*" {
		return true
	}
	toks := stripCollectPathEnvelope(tokenizeMaybePath(trim))
	if len(toks) == 0 {
		return true
	}
	hasWord := false
	hasConcreteNum := false
	for _, t := range toks {
		if t.isNum {
			hasConcreteNum = true
		} else if !t.isList {
			hasWord = true
		}
	}
	return !hasWord && !hasConcreteNum
}

func isPlaceStrictlyInside(parent, child string) bool {
	if parent == "" || child == "" {
		return false
	}
	if !MaybeSamePlace(parent, child) {
		return false
	}
	if !MaybeSamePlace(child, parent) {
		return true
	}
	pWords, pLists, pEndsList := strippedPathStats(parent)
	cWords, cLists, cEndsList := strippedPathStats(child)
	if cWords > pWords {
		return true
	}
	if cWords < pWords {
		return false
	}
	if cLists > pLists {
		return true
	}
	if cLists == pLists && cEndsList && !pEndsList {
		return true
	}
	return false
}

// hasMaskedPlaceInside reports whether any masked place (keployPIIFields or
// ReqBodyNoise) lies strictly inside an unsplit value at path using shared
// MaybeSamePlace. Direct masks on path itself return false.
func (rpm *RequestPlaceMatcher) hasMaskedPlaceInside(path string, reqBodyNoise map[string][]string) bool {
	if rpm == nil || rpm.wholeReqUnclear {
		return false
	}
	if path == "" {
		return len(rpm.piiFields) > 0 || len(reqBodyNoise) > 0 || len(rpm.reqBodyNoisePaths) > 0
	}
	for _, entry := range rpm.piiFields {
		if entry.bareKind || entry.rawPath == "" {
			continue
		}
		if isPlaceStrictlyInside(path, entry.rawPath) {
			return true
		}
	}
	for noisePath := range reqBodyNoise {
		if noisePath == "" {
			continue
		}
		if isPlaceStrictlyInside(path, noisePath) {
			return true
		}
	}
	for _, noisePath := range rpm.reqBodyNoisePaths {
		if isPlaceStrictlyInside(path, noisePath) {
			return true
		}
	}
	return false
}

// EvalPlace compares one recorded value against one live value at path using
// the matcher's configured ClearPlaceJudge (if any).
func (rpm *RequestPlaceMatcher) EvalPlace(path, recordedVal, liveVal string) PlaceEval {
	return rpm.evalPlace(RequestPlace{
		Path:     path,
		Recorded: recordedVal,
		Live:     liveVal,
	}, nil)
}

// EvalPlaceWithJudge compares one recorded value against one live value at
// path using judge (or rpm's configured ClearPlaceJudge when judge is nil) for
// differing unmasked places.
func (rpm *RequestPlaceMatcher) EvalPlaceWithJudge(path, recordedVal, liveVal string, judge ClearPlaceJudge) PlaceEval {
	return rpm.evalPlace(RequestPlace{
		Path:     path,
		Recorded: recordedVal,
		Live:     liveVal,
	}, judge)
}

func (rpm *RequestPlaceMatcher) judgeClearDiff(p RequestPlace, override ClearPlaceJudge) PlaceEval {
	judge := override
	if judge == nil && rpm != nil {
		judge = rpm.clearJudge
	}
	if judge == nil {
		return PlaceEval{Verdict: PlaceDifferent}
	}
	switch judge(p.Path, p.Recorded, p.Live) {
	case PlaceEqual:
		return PlaceEval{Verdict: PlaceEqual}
	case PlaceDynamic:
		return PlaceEval{Verdict: PlaceDynamic, Kind: "dynamic"}
	case PlaceMasked:
		return PlaceEval{Verdict: PlaceMasked, FormCompatible: true, Kind: "unclear"}
	default:
		return PlaceEval{Verdict: PlaceDifferent}
	}
}

func (rpm *RequestPlaceMatcher) evalPlace(p RequestPlace, judgeOverride ClearPlaceJudge) PlaceEval {
	if rpm == nil || (!rpm.hasAnyMaskMeta && rpm.remask == nil) {
		if !p.TypeMismatch && clearValuesEqual(p.Recorded, p.Live, p.CaseInsensitive) {
			return PlaceEval{Verdict: PlaceEqual}
		}
		if p.Recorded == missingJSONSentinel || p.Live == missingJSONSentinel || p.TypeMismatch {
			return PlaceEval{Verdict: PlaceDifferent}
		}
		return rpm.judgeClearDiff(p, judgeOverride)
	}

	if rpm.wholeReqUnclear {
		return PlaceEval{
			Verdict:        PlaceMasked,
			FormCompatible: true,
			Kind:           rpm.wholeReqReason,
		}
	}

	// Structural key/argument absence emitted by ExpandJSONPlaces or
	// CompareCommandArgs is never masked: a live request missing a recorded
	// key/arg (or carrying an extra one, including empty {} or []) differs.
	if p.Recorded == missingJSONSentinel || p.Live == missingJSONSentinel {
		return PlaceEval{Verdict: PlaceDifferent}
	}

	// Step 1: Classify whether this specific place is proven masked by
	// Mock.Noise (whole value or boundary-checked compound substring), in-doubt
	// via keployPIIFields without keployPIINoise, or legacy detector-discovered.
	kind := ""
	masked := false
	withinOnly := false
	withinFormOK := false

	if rpm.hasNonEmptyNoise && p.Recorded != "" {
		if rpm.isExactNoiseMatch(p.Recorded) {
			masked = true
			if k, ok := rpm.matchPIIFieldByPath(p.Path, p.Recorded); ok && k != "" {
				kind = k
			} else {
				kind = "noise"
			}
		} else if spans := rpm.findCompoundNoiseSpans(p.Recorded); len(spans) > 0 {
			// Compound value carrying boundary-valid noise span(s): verify
			// every surrounding clear literal segment in order AND verify no
			// masked gap introduces a structural separator absent from the
			// recorded fake.
			matched, gapFormOK := matchCompoundSpansWithGaps(p.Recorded, p.Live, spans, p.CaseInsensitive)
			if !matched {
				return rpm.judgeClearDiff(p, judgeOverride)
			}
			masked = true
			withinOnly = true
			withinFormOK = gapFormOK
			kind = "noise_within"
		}
	}

	// Without keployPIINoise, a place named in keployPIIFields (whichever side)
	// that did not match Mock.Noise is in doubt:
	//   - live byte-equal to recorded (and same JSON type) -> PlaceEqual
	//     (a fake never equals a real value)
	//   - live different from recorded -> undecidable (check remask, else PlaceMasked)
	if !masked && !rpm.hasPIINoiseProof {
		if k, ok := rpm.matchPIIFieldByPath(p.Path, p.Recorded); ok {
			if !p.TypeMismatch && p.Recorded == p.Live {
				return PlaceEval{Verdict: PlaceEqual}
			}
			masked = true
			kind = k
		}
	}

	// Legacy unnoised recordings (or unaccounted keployPIIFields without key):
	// run detector/legacy fallback BEFORE deterministic re-masking so remask
	// receives the discovered kind and is NEVER called on unmasked clear fields.
	if !masked && rpm.allowDetectorFall && (p.TypeMismatch || !clearValuesEqual(p.Recorded, p.Live, p.CaseInsensitive)) {
		if rpm.detector != nil {
			if detKind, ok := rpm.detector(rpm.metaMock, p.Path, p.Recorded, p.Live); ok {
				kind = detKind
				masked = true
			}
		}
		if !masked && rpm.matcher != nil && rpm.isLegacyMasked {
			if legacyKind, ok := rpm.matcher.legacyPIIFieldFallback(p.Path, p.Recorded, p.Live); ok {
				kind = legacyKind
				masked = true
			}
		}
	}

	// Step 2: Deterministic re-masking (when available) runs strictly on
	// masked/in-doubt whole places (never on unmasked clear-text fields).
	if masked && !withinOnly && rpm.remask != nil {
		if maskedLive, ok := rpm.remask(rpm.metaMock, p.Path, kind, p.Live); ok {
			if !p.TypeMismatch && maskedLive == p.Recorded {
				return PlaceEval{
					Verdict:    PlaceEqual,
					UsedRemask: true,
					Kind:       kind,
				}
			}
			return PlaceEval{
				Verdict:    PlaceDifferent,
				UsedRemask: true,
				Kind:       kind,
			}
		}
	}

	// Step 3 (Rule b): a masked or undecidable place never counts as PlaceEqual
	// and never excuses any other place.
	if masked {
		var formOK bool
		if withinOnly {
			formOK = withinFormOK
		} else {
			formOK = !p.TypeMismatch && (p.Recorded == p.Live || SameMaskedFormForKind(kind, p.Recorded, p.Live))
		}
		return PlaceEval{
			Verdict:          PlaceMasked,
			UsedFormFallback: formOK && !withinOnly && p.Recorded != p.Live,
			FormCompatible:   formOK,
			Kind:             kind,
		}
	}

	// Step 4 (Rule a): unmasked clear-text place is judged identically to an
	// unmasked recording (exact/case-fold equality, else ClearPlaceJudge).
	if !p.TypeMismatch && clearValuesEqual(p.Recorded, p.Live, p.CaseInsensitive) {
		return PlaceEval{Verdict: PlaceEqual}
	}
	if p.TypeMismatch {
		return PlaceEval{Verdict: PlaceDifferent}
	}
	return rpm.judgeClearDiff(p, judgeOverride)
}

func clearValuesEqual(a, b string, fold bool) bool {
	if a == b {
		return true
	}
	return fold && strings.EqualFold(a, b)
}

// ComparePlaces evaluates every place in places and returns a PlacesSummary.
func (rpm *RequestPlaceMatcher) ComparePlaces(places []RequestPlace) PlacesSummary {
	var dst []PlaceEval
	if len(places) > 0 {
		dst = make([]PlaceEval, len(places))
	}
	return rpm.ComparePlacesIntoWithJudge(places, dst, nil)
}

// ComparePlacesInto evaluates every place in places using dst as backing
// storage when cap(dst) >= len(places), avoiding per-call slice allocations in
// hot shared passes.
func (rpm *RequestPlaceMatcher) ComparePlacesInto(places []RequestPlace, dst []PlaceEval) PlacesSummary {
	return rpm.ComparePlacesIntoWithJudge(places, dst, nil)
}

// ComparePlacesIntoWithJudge evaluates every place in places using dst as
// backing storage and judge (or rpm's configured ClearPlaceJudge when judge is
// nil) for unmasked differing places. When an ExpandJSON container matches on
// clear leaves while containing masked leaves, dst[i] records
// Verdict=PlaceEqual with Kind="json_partial_mask" while summary.MaskedCount
// carries the exact masked leaf count. Safe on a nil receiver.
func (rpm *RequestPlaceMatcher) ComparePlacesIntoWithJudge(places []RequestPlace, dst []PlaceEval, judge ClearPlaceJudge) PlacesSummary {
	if cap(dst) >= len(places) {
		dst = dst[:len(places)]
	} else if len(places) > 0 {
		dst = make([]PlaceEval, len(places))
	} else {
		dst = nil
	}

	sum := PlacesSummary{
		Verdicts:        dst,
		AllMaskedFormOK: true,
	}
	wholeUnclear := rpm.IsWholeRequestUnclear()
	for i := range places {
		p := places[i]
		if p.ExpandJSON && !wholeUnclear {
			if subPlaces, ok := ExpandJSONPlaces(p.Path, p.Recorded, p.Live); ok {
				sub := rpm.ComparePlacesIntoWithJudge(subPlaces, nil, judge)
				sum.EqualCount += sub.EqualCount
				sum.DifferentCount += sub.DifferentCount
				sum.MaskedCount += sub.MaskedCount
				sum.DynamicCount += sub.DynamicCount
				if !sub.AllMaskedFormOK {
					sum.AllMaskedFormOK = false
				}
				if sum.FirstDifferentPath == "" && sub.FirstDifferentPath != "" {
					sum.FirstDifferentPath = sub.FirstDifferentPath
				}
				switch {
				case sub.HasClearMismatch:
					dst[i] = PlaceEval{Verdict: PlaceDifferent}
				case sub.HasClearDecision:
					kind := ""
					if sub.MaskedCount > 0 {
						kind = "json_partial_mask"
					}
					dst[i] = PlaceEval{Verdict: PlaceEqual, Kind: kind}
				case sub.DynamicCount > 0 && sub.MaskedCount == 0:
					dst[i] = PlaceEval{Verdict: PlaceDynamic, Kind: "dynamic"}
				default:
					dst[i] = PlaceEval{
						Verdict:        PlaceMasked,
						FormCompatible: sub.AllMaskedFormOK,
						Kind:           "json_masked",
					}
				}
				continue
			}
		}
		ev := rpm.evalPlace(p, judge)
		dst[i] = ev
		switch ev.Verdict {
		case PlaceEqual:
			sum.EqualCount++
		case PlaceDifferent:
			sum.DifferentCount++
			if sum.FirstDifferentPath == "" {
				sum.FirstDifferentPath = p.Path
			}
		case PlaceMasked:
			sum.MaskedCount++
			if !ev.FormCompatible {
				sum.AllMaskedFormOK = false
			}
		case PlaceDynamic:
			sum.DynamicCount++
		}
	}
	sum.HasClearMismatch = sum.DifferentCount > 0
	sum.HasClearDecision = sum.DifferentCount == 0 && sum.EqualCount > 0
	sum.AllMaskedOrEmpty = sum.DifferentCount == 0 && sum.EqualCount == 0 && (sum.MaskedCount > 0 || sum.DynamicCount > 0)
	return sum
}

// CompareRequestPlaces is the one-shot convenience wrapper around
// NewRequestPlaceMatcher(m).ComparePlaces(places). Hot paths scanning many
// callers against the same recording should construct RequestPlaceMatcher once
// per recording instead.
func CompareRequestPlaces(m *models.Mock, places []RequestPlace) PlacesSummary {
	return NewRequestPlaceMatcher(m).ComparePlaces(places)
}

// MaskedCandidateDecisionKind is the protocol-agnostic call-level decision
// produced by DecideMaskedRequestCandidates under Rules (a)-(d).
type MaskedCandidateDecisionKind uint8

const (
	// MaskedDecisionRefuse means no recording may answer this call (Rule a,
	// spent clear-only recordings, or Rule d with multiple differing-answer
	// recordings and no eligible own/pause unused recording). Never return
	// another customer's row and never fall back to fuzzy matching.
	MaskedDecisionRefuse MaskedCandidateDecisionKind = iota
	// MaskedDecisionUniqueClear means clear (or remask-proven) values identify
	// exactly one unused recording (Rule c).
	MaskedDecisionUniqueClear
	// MaskedDecisionClearSet means multiple unused recordings share identical
	// matching clear values and zero clear mismatches (Rule c, ordered with
	// AllMaskedFormOK candidates first). Callers select within MatchingIndices
	// only.
	MaskedDecisionClearSet
	// MaskedDecisionOpenTestOwnNext means nothing in clear decides, a test is
	// open, and the open test's next own unused recording in recorded order
	// (form-compatible first) is chosen (Rule d, open test).
	MaskedDecisionOpenTestOwnNext
	// MaskedDecisionBetweenPauseNext means nothing in clear decides, no test is
	// open, this is a READ, and the present pause's next unused recording in
	// recorded order (form-compatible first) is chosen (Rule d, between tests).
	MaskedDecisionBetweenPauseNext
	// MaskedDecisionBetweenSingleOrSameAnswer means nothing in clear decides,
	// no test is open, this is a READ with no present-pause unused recording,
	// and either there is exactly ONE recording in the whole shape OR all
	// recordings in the whole shape share the same non-empty AnswerKey: serve
	// that one, repeatable, with one notice (Rule d, between tests).
	MaskedDecisionBetweenSingleOrSameAnswer
	// MaskedDecisionBetweenWriteFallback means nothing in clear decides, no
	// test is open, and this is a WRITE: delegate to the protocol's normal
	// unmasked between-test write policy.
	MaskedDecisionBetweenWriteFallback
)

// MaskedCandidate describes one candidate recording evaluated in a shared pass
// for DecideMaskedRequestCandidates.
type MaskedCandidate struct {
	// Index is the caller's opaque index/ID for this recording (returned back
	// in ChosenIndex or MatchingIndices).
	Index int
	// Summary is the per-place evaluation result for this recording.
	Summary PlacesSummary
	// IsOpenTestOwn reports whether this recording belongs to the currently
	// open test (not an outside/background recording or another test).
	IsOpenTestOwn bool
	// IsPresentPause reports whether this recording belongs to the currently
	// active between-tests pause window.
	IsPresentPause bool
	// IsWrite reports whether this call is a write/mutating operation. Between
	// tests when nothing in clear decides, writes delegate via
	// MaskedDecisionBetweenWriteFallback to the protocol's existing unmasked
	// between-test write policy.
	IsWrite bool
	// AlreadyUsed reports whether this recording is a single-use (or
	// once-per-open-test / once-per-pause) recording that has already been
	// served and must not be re-served. Reusable idempotent read recordings
	// leave AlreadyUsed false (except when tracking once-per-pause /
	// once-per-open-test consumption in Rule d).
	AlreadyUsed bool
	// AnswerKey is an optional normalized identity/hash of this recording's
	// response payload. When non-empty and identical across all candidates in
	// the shape, between-tests Rule (d) READ may answer repeatably with one
	// notice because every recording produces the same answer.
	AnswerKey string
}

// MaskedCandidateDecision is the outcome of DecideMaskedRequestCandidates.
type MaskedCandidateDecision struct {
	Kind MaskedCandidateDecisionKind
	// ChosenIndex is set when Kind is MaskedDecisionUniqueClear,
	// MaskedDecisionOpenTestOwnNext, MaskedDecisionBetweenPauseNext, or
	// MaskedDecisionBetweenSingleOrSameAnswer; otherwise -1.
	ChosenIndex int
	// MatchingIndices lists the unused clear-matching candidate indices
	// (ordered with AllMaskedFormOK candidates first) when Kind is
	// MaskedDecisionClearSet (and contains ChosenIndex when Kind is
	// MaskedDecisionUniqueClear).
	MatchingIndices []int
	// NeedsNotice is true when the call should emit a single replay notice
	// (Rule d fallback, or a Rule c clear match containing PlaceDynamic places).
	NeedsNotice bool
}

// DecideMaskedRequestCandidates applies Rules (a)-(d) across a slice of
// evaluated candidate recordings:
//
//   - Rule (a): every candidate with Summary.HasClearMismatch is rejected.
//   - Rule (b): masked places never count as EqualCount and never excuse a
//     clear mismatch.
//   - Rule (c): if clear (or remask-proven) values match one unused recording
//     (HasClearDecision && !AlreadyUsed), returns MaskedDecisionUniqueClear; if
//     multiple unused recordings share those matching clear values, returns
//     MaskedDecisionClearSet ordered with AllMaskedFormOK candidates first
//     (never any foreign recording). If clear values matched only already-spent
//     recordings, returns MaskedDecisionRefuse.
//   - Rule (d) (nothing in clear decides; candidate has Summary.AllMaskedOrEmpty):
//   - Test open: the open test's OWN unused recordings, each once, in order
//     (form-compatible first), else refuse.
//   - Between tests, READ: the PRESENT pause's unused recordings, each once,
//     in order (form-compatible first); else if there is exactly ONE
//     recording in the whole shape OR all recordings in the whole shape share
//     the same non-empty AnswerKey, return that one (repeatable, with notice);
//     otherwise refuse.
//   - Between tests, WRITE: return MaskedDecisionBetweenWriteFallback so the
//     protocol applies its existing unmasked between-test write policy.
func DecideMaskedRequestCandidates(candidates []MaskedCandidate, inOpenTest bool) MaskedCandidateDecision {
	out := MaskedCandidateDecision{
		Kind:        MaskedDecisionRefuse,
		ChosenIndex: -1,
	}
	var clearFormOK []int
	var clearOther []int
	var uniqueClearDyn bool
	sawClearDecision := false

	ownFormOK := -1
	ownOther := -1
	pauseFormOK := -1
	pauseOther := -1
	ruleDCount := 0
	ruleDWrite := false
	firstRuleDFormOK := -1
	firstRuleDOther := -1
	sameAnswerKey := ""
	allSameAnswer := len(candidates) > 0

	for i := range candidates {
		c := &candidates[i]
		if c.AnswerKey == "" {
			allSameAnswer = false
		} else if sameAnswerKey == "" {
			sameAnswerKey = c.AnswerKey
		} else if c.AnswerKey != sameAnswerKey {
			allSameAnswer = false
		}

		if c.Summary.HasClearMismatch {
			// Rule (a): an unmasked value judged different = another call, always.
			continue
		}
		if c.Summary.HasClearDecision {
			sawClearDecision = true
			if !c.AlreadyUsed {
				if c.Summary.AllMaskedFormOK {
					clearFormOK = append(clearFormOK, c.Index)
				} else {
					clearOther = append(clearOther, c.Index)
				}
				if len(clearFormOK)+len(clearOther) == 1 {
					uniqueClearDyn = c.Summary.DynamicCount > 0
				}
			}
			continue
		}
		// Require an actual evaluated AllMaskedOrEmpty summary so zero-value
		// uncompared summaries never enter Rule (d) silently.
		if !c.Summary.AllMaskedOrEmpty {
			continue
		}
		ruleDCount++
		if c.IsWrite {
			ruleDWrite = true
		}
		if c.Summary.AllMaskedFormOK {
			if firstRuleDFormOK < 0 {
				firstRuleDFormOK = c.Index
			}
		} else if firstRuleDOther < 0 {
			firstRuleDOther = c.Index
		}

		if inOpenTest {
			if c.IsOpenTestOwn && !c.AlreadyUsed {
				if c.Summary.AllMaskedFormOK {
					if ownFormOK < 0 {
						ownFormOK = c.Index
					}
				} else if ownOther < 0 {
					ownOther = c.Index
				}
			}
		} else if !c.IsWrite && c.IsPresentPause && !c.AlreadyUsed {
			if c.Summary.AllMaskedFormOK {
				if pauseFormOK < 0 {
					pauseFormOK = c.Index
				}
			} else if pauseOther < 0 {
				pauseOther = c.Index
			}
		}
	}

	clearIdx := make([]int, 0, len(clearFormOK)+len(clearOther))
	clearIdx = append(clearIdx, clearFormOK...)
	clearIdx = append(clearIdx, clearOther...)
	if len(clearIdx) == 1 {
		out.Kind = MaskedDecisionUniqueClear
		out.ChosenIndex = clearIdx[0]
		out.MatchingIndices = clearIdx
		out.NeedsNotice = uniqueClearDyn
		return out
	}
	if len(clearIdx) > 1 {
		out.Kind = MaskedDecisionClearSet
		out.MatchingIndices = clearIdx
		return out
	}
	if sawClearDecision {
		// Clear values matched only already-spent recording(s): refuse rather
		// than re-serving a spent recording or stealing an all-masked one.
		return out
	}
	if ruleDCount == 0 {
		return out
	}
	if inOpenTest {
		chosen := ownFormOK
		if chosen < 0 {
			chosen = ownOther
		}
		if chosen >= 0 {
			out.Kind = MaskedDecisionOpenTestOwnNext
			out.ChosenIndex = chosen
			out.NeedsNotice = true
		}
		return out
	}
	// Between tests: WRITE delegates to the protocol's unmasked write policy.
	if ruleDWrite {
		out.Kind = MaskedDecisionBetweenWriteFallback
		return out
	}
	// Between tests, READ: present pause's unused recordings, each once, in order.
	if chosen := pauseFormOK; chosen >= 0 {
		out.Kind = MaskedDecisionBetweenPauseNext
		out.ChosenIndex = chosen
		out.NeedsNotice = true
		return out
	}
	if chosen := pauseOther; chosen >= 0 {
		out.Kind = MaskedDecisionBetweenPauseNext
		out.ChosenIndex = chosen
		out.NeedsNotice = true
		return out
	}
	// Between tests, READ: exactly ONE recording in the whole shape OR all
	// recordings in the whole shape have the same answer -> repeatable, notice.
	if (len(candidates) == 1 && ruleDCount == 1) || (allSameAnswer && ruleDCount == len(candidates)) {
		chosen := firstRuleDFormOK
		if chosen < 0 {
			chosen = firstRuleDOther
		}
		if chosen >= 0 {
			out.Kind = MaskedDecisionBetweenSingleOrSameAnswer
			out.ChosenIndex = chosen
			out.NeedsNotice = true
			return out
		}
	}
	return out
}

const (
	maxJSONPlaceDepth   = 16
	maxJSONPlaceLeaves  = 512
	maxJSONPlaceBytes   = 256 << 10
	missingJSONSentinel = "\x00<missing>"
)

// ExpandJSONPlaces parses two JSON object/array strings (for example a gRPC
// proto string, SQL Server TDS @p1 JSON parameter, HTTP/1.1 or HTTP/2 JSON
// body, Kafka JSON payload, or MySQL JSON literal) into deterministic sorted
// leaf RequestPlaces under prefix.
//
// Returns (places, true) only when BOTH strings are valid JSON containers
// (object or array) within safety bounds (256 KiB, depth <= 16, leaves <= 512).
// A key existing on one side only (including an empty {} or [] value) emits an
// explicit RequestPlace against the missing sentinel so ComparePlaces flags a
// clear mismatch. Two equal empty containers ({} vs {} or [] vs []) emit one
// equal place so empty bodies compare as PlaceEqual rather than "nothing
// decides". Differing JSON scalar types (1 vs "1", null vs "null", true vs
// "true") set TypeMismatch=true.
//
// Returns (nil, false) when either input is not a JSON container or exceeds
// safety bounds; callers should fall back to scalar EvalPlace (which still
// checks clear segments and gap separators around embedded noise spans).
func ExpandJSONPlaces(prefix, recordedJSON, liveJSON string) ([]RequestPlace, bool) {
	rec := strings.TrimSpace(recordedJSON)
	live := strings.TrimSpace(liveJSON)
	if !looksLikeJSONContainer(rec) || !looksLikeJSONContainer(live) {
		return nil, false
	}
	if len(rec) > maxJSONPlaceBytes || len(live) > maxJSONPlaceBytes {
		return nil, false
	}
	recVal, ok := decodeJSONUseNumber(rec)
	if !ok {
		return nil, false
	}
	liveVal, ok := decodeJSONUseNumber(live)
	if !ok {
		return nil, false
	}
	var out []RequestPlace
	if !collectJSONPlaces(prefix, recVal, liveVal, 0, &out) {
		return nil, false
	}
	return out, true
}

// CompareJSONPlace expands a JSON container place via ExpandJSONPlaces and
// evaluates every leaf with rpm.ComparePlaces (including rpm's ClearPlaceJudge).
//
// Returns (summary, true) when both strings were valid bounded JSON containers;
// returns (zero, false) otherwise so callers can fall back to scalar EvalPlace.
func (rpm *RequestPlaceMatcher) CompareJSONPlace(prefix, recordedJSON, liveJSON string) (PlacesSummary, bool) {
	places, ok := ExpandJSONPlaces(prefix, recordedJSON, liveJSON)
	if !ok {
		return PlacesSummary{}, false
	}
	return rpm.ComparePlaces(places), true
}

// CompareKeyAndBody compares a key-value request carrying both a key (or path
// / topic-key) and a body/value (e.g. Memcached, Couchbase, Kafka, Pulsar,
// ZooKeeper, Aerospike). When both bodies are valid bounded JSON containers,
// the body is automatically expanded per leaf and every leaf is evaluated with
// rpm's ClearPlaceJudge.
func (rpm *RequestPlaceMatcher) CompareKeyAndBody(keyPath, recKey, liveKey, bodyPath, recBody, liveBody string) PlacesSummary {
	return rpm.CompareKeyAndBodyWithJudge(keyPath, recKey, liveKey, bodyPath, recBody, liveBody, nil)
}

// CompareKeyAndBodyWithJudge is CompareKeyAndBody with an explicit per-call
// ClearPlaceJudge override applied to both the key and every expanded JSON leaf.
func (rpm *RequestPlaceMatcher) CompareKeyAndBodyWithJudge(keyPath, recKey, liveKey, bodyPath, recBody, liveBody string, judge ClearPlaceJudge) PlacesSummary {
	places := make([]RequestPlace, 0, 8)
	if keyPath != "" || recKey != "" || liveKey != "" {
		places = append(places, RequestPlace{
			Path:     keyPath,
			Recorded: recKey,
			Live:     liveKey,
		})
	}
	if subPlaces, ok := ExpandJSONPlaces(bodyPath, recBody, liveBody); ok {
		places = append(places, subPlaces...)
	} else if bodyPath != "" || recBody != "" || liveBody != "" {
		places = append(places, RequestPlace{
			Path:     bodyPath,
			Recorded: recBody,
			Live:     liveBody,
		})
	}
	return rpm.ComparePlacesIntoWithJudge(places, nil, judge)
}

// CompareCommandArgs compares positional command arguments (e.g. Redis RESP
// commands such as SET key value, HSET key field val, GET key). Each argument
// is evaluated at cmdPrefix+"."+index (or "arg."+index when cmdPrefix is
// empty); arguments that are valid bounded JSON containers are automatically
// expanded per leaf and evaluated with rpm's ClearPlaceJudge. Different
// argument counts produce an explicit PlaceDifferent entry (unless
// wholeReqUnclear).
func (rpm *RequestPlaceMatcher) CompareCommandArgs(cmdPrefix string, recArgs, liveArgs []string) PlacesSummary {
	return rpm.CompareCommandArgsWithJudge(cmdPrefix, recArgs, liveArgs, nil)
}

// CompareCommandArgsWithJudge is CompareCommandArgs with an explicit per-call
// ClearPlaceJudge override applied to every argument and expanded JSON leaf.
func (rpm *RequestPlaceMatcher) CompareCommandArgsWithJudge(cmdPrefix string, recArgs, liveArgs []string, judge ClearPlaceJudge) PlacesSummary {
	prefix := cmdPrefix
	if prefix == "" {
		prefix = "arg"
	}
	maxLen := len(recArgs)
	if len(liveArgs) > maxLen {
		maxLen = len(liveArgs)
	}
	places := make([]RequestPlace, 0, maxLen)
	for i := 0; i < maxLen; i++ {
		argPath := prefix + "." + strconv.Itoa(i)
		switch {
		case i < len(recArgs) && i < len(liveArgs):
			if subPlaces, ok := ExpandJSONPlaces(argPath, recArgs[i], liveArgs[i]); ok {
				places = append(places, subPlaces...)
			} else {
				places = append(places, RequestPlace{
					Path:     argPath,
					Recorded: recArgs[i],
					Live:     liveArgs[i],
				})
			}
		case i < len(recArgs):
			places = append(places, RequestPlace{
				Path:     argPath,
				Recorded: recArgs[i],
				Live:     missingJSONSentinel,
			})
		default:
			places = append(places, RequestPlace{
				Path:     argPath,
				Recorded: missingJSONSentinel,
				Live:     liveArgs[i],
			})
		}
	}
	return rpm.ComparePlacesIntoWithJudge(places, nil, judge)
}

// parsePlacePIIFields parses Spec.Metadata[keployPIIFields] into normalized
// side-agnostic field entries and reports whether any entry was truncated or
// dropped ("and more", ellipsis, empty path, or generic "a field").
func parsePlacePIIFields(raw string) ([]placePIIEntry, bool) {
	return parsePlacePIIFieldsForKind(raw, "")
}

func parsePlacePIIFieldsForKind(raw string, mockKind models.Kind) ([]placePIIEntry, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	parts := strings.Split(raw, ",")
	out := make([]placePIIEntry, 0, len(parts))
	truncated := false
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.EqualFold(p, "and more") {
			truncated = true
			continue
		}
		kind := "pii"
		path := p
		hasKind := false
		if k, rest, ok := strings.Cut(p, ":"); ok {
			kind = strings.ToLower(strings.TrimSpace(k))
			path = strings.TrimSpace(rest)
			hasKind = kind != ""
		}
		if path == "" || path == "a field" || strings.Contains(path, "...") || strings.Contains(path, "\u2026") {
			truncated = true
			continue
		}
		if hasKind && isBareMockKindLabel(path, mockKind) {
			out = append(out, placePIIEntry{
				kind:     kind,
				path:     strings.ToLower(path),
				bareKind: true,
			})
			continue
		}
		norm := normalizePlaceFieldPathForKind(path, mockKind)
		if norm == "" {
			truncated = true
			continue
		}
		out = append(out, placePIIEntry{
			kind:    kind,
			path:    norm,
			leaf:    lastPathSegment(norm),
			rawPath: path,
		})
	}
	return out, truncated
}

// HasTruncatedPIIFields reports whether keployPIIFields contained any
// truncated or prefix-only entry whose concrete field path could not be
// recovered (e.g. "and more", "...", "a field", "email: body.").
func (m *RequestPlaceMatcher) HasTruncatedPIIFields() bool {
	return m != nil && m.piiTruncated
}

// isAnchoredMaskNoisePattern reports whether pat is an anchored literal
// secret/mask regex ("^...$" or "(?i)^...$") emitted by secret redaction,
// rejecting unanchored patterns and wildcards such as "^.*$".
// HasBareKindPIIField reports whether rpm carries any bare-kind keployPIIFields
// entry (e.g. "email: mysql") whose match outcome depends on the recorded value.
func (rpm *RequestPlaceMatcher) HasBareKindPIIField() bool {
	if rpm == nil {
		return false
	}
	for _, entry := range rpm.piiFields {
		if entry.bareKind {
			return true
		}
	}
	return false
}

// HasDetectorFallback reports whether rpm can invoke a registered value
// detector during IsPlaceMasked.
func (rpm *RequestPlaceMatcher) HasDetectorFallback() bool {
	return rpm != nil && rpm.allowDetectorFall && rpm.detector != nil
}

// MatchesAnchoredNoiseLiterals reports whether recordedVal matches any anchored
// literal pattern ("^...$" or "(?i)^...$") in patterns using the exact same
// exact-match and word-bounded compound-span rules as RequestPlaceMatcher under
// IgnoreMockNoise: true, without allocating per-recording matchers for plain
// "^...$" literals.
func MatchesAnchoredNoiseLiterals(patterns []string, recordedVal string) bool {
	if len(patterns) == 0 || recordedVal == "" {
		return false
	}
	var stackBuf [192]byte
	for _, raw := range patterns {
		pat := strings.TrimSpace(raw)
		if len(pat) < 3 {
			continue
		}
		if pat[0] == '^' && pat[len(pat)-1] == '$' {
			lit, ok := extractAnchoredLiteralBuf(pat, stackBuf[:0])
			if !ok || len(lit) == 0 || len(lit) > len(recordedVal) {
				continue
			}
			if len(lit) == len(recordedVal) {
				if stringBytesEqual(recordedVal, lit) {
					return true
				}
				continue
			}
			if containsBoundedBytes(recordedVal, lit) {
				return true
			}
			continue
		}
		if strings.HasPrefix(pat, "(?i)^") && pat[len(pat)-1] == '$' {
			lit, ok := extractAnchoredLiteralBuf(pat[4:], stackBuf[:0])
			if !ok || len(lit) == 0 {
				continue
			}
			if isAllASCIIBytes(lit) && isAllASCIIString(recordedVal) {
				if len(lit) > len(recordedVal) {
					continue
				}
				if len(lit) == len(recordedVal) {
					if stringBytesEqualFoldASCII(recordedVal, lit) {
						return true
					}
					continue
				}
				if containsBoundedFoldASCII(recordedVal, lit) {
					return true
				}
				continue
			}
			litStr := string(lit)
			if strings.EqualFold(recordedVal, litStr) || containsBoundedFoldUnicode(recordedVal, litStr) {
				return true
			}
		}
	}
	return false
}

func isAllASCIIBytes(b []byte) bool {
	for i := 0; i < len(b); i++ {
		if b[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func isAllASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func foldASCIIByte(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

func stringBytesEqualFoldASCII(s string, b []byte) bool {
	if len(s) != len(b) {
		return false
	}
	for i := 0; i < len(b); i++ {
		if foldASCIIByte(s[i]) != foldASCIIByte(b[i]) {
			return false
		}
	}
	return true
}

func containsBoundedFoldASCII(recorded string, lit []byte) bool {
	n := len(lit)
	if n == 0 || n >= len(recorded) {
		return false
	}
	firstLo := foldASCIIByte(lit[0])
	limit := len(recorded) - n
	for s := 0; s <= limit; s++ {
		if foldASCIIByte(recorded[s]) != firstLo {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			if foldASCIIByte(recorded[s+j]) != foldASCIIByte(lit[j]) {
				match = false
				break
			}
		}
		if match && hasSpanWordBoundary(recorded, s, s+n) {
			return true
		}
	}
	return false
}

func containsBoundedFoldUnicode(recorded, lit string) bool {
	litRunes := utf8.RuneCountInString(lit)
	if litRunes == 0 {
		return false
	}
	for start := 0; start < len(recorded); {
		end := start
		count := 0
		for end < len(recorded) && count < litRunes {
			_, sz := utf8.DecodeRuneInString(recorded[end:])
			if sz <= 0 {
				break
			}
			end += sz
			count++
		}
		if count < litRunes {
			break
		}
		if (start != 0 || end != len(recorded)) && hasSpanWordBoundary(recorded, start, end) && strings.EqualFold(recorded[start:end], lit) {
			return true
		}
		_, sz := utf8.DecodeRuneInString(recorded[start:])
		if sz <= 0 {
			break
		}
		start += sz
	}
	return false
}

func extractAnchoredLiteralBuf(pat string, dst []byte) ([]byte, bool) {
	if len(pat) < 3 || pat[0] != '^' || pat[len(pat)-1] != '$' {
		return nil, false
	}
	bs := 0
	for i := len(pat) - 2; i >= 1 && pat[i] == '\\'; i-- {
		bs++
	}
	if bs%2 == 1 {
		return nil, false
	}
	inner := pat[1 : len(pat)-1]
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c == '\\' {
			if i+1 >= len(inner) {
				return nil, false
			}
			next := inner[i+1]
			if !isQuoteMetaByte(next) {
				return nil, false
			}
			dst = append(dst, next)
			i++
			continue
		}
		if isQuoteMetaByte(c) {
			return nil, false
		}
		dst = append(dst, c)
	}
	if len(dst) == 0 {
		return nil, false
	}
	return dst, true
}

func stringBytesEqual(s string, b []byte) bool {
	if len(s) != len(b) {
		return false
	}
	for i := 0; i < len(b); i++ {
		if s[i] != b[i] {
			return false
		}
	}
	return true
}

func containsBoundedBytes(recorded string, lit []byte) bool {
	n := len(lit)
	if n == 0 || n >= len(recorded) {
		return false
	}
	first := lit[0]
	limit := len(recorded) - n
	for off := 0; off <= limit; {
		idx := strings.IndexByte(recorded[off:limit+1], first)
		if idx < 0 {
			return false
		}
		s := off + idx
		match := true
		for j := 1; j < n; j++ {
			if recorded[s+j] != lit[j] {
				match = false
				break
			}
		}
		if match && hasSpanWordBoundary(recorded, s, s+n) {
			return true
		}
		off = s + 1
	}
	return false
}

func isAnchoredMaskNoisePattern(pat string) bool {
	p := strings.TrimPrefix(strings.TrimSpace(pat), "(?i)")
	_, ok := extractAnchoredLiteral(p)
	return ok
}

// IsAnchoredMaskNoisePattern reports whether pat is an anchored literal
// secret/mask regex ("^...$" or "(?i)^...$") emitted by masking/redaction,
// rejecting unanchored patterns, wildcards, capture groups, and escaped
// trailing-dollar patterns.
func IsAnchoredMaskNoisePattern(pat string) bool {
	return isAnchoredMaskNoisePattern(pat)
}

// HasAnchoredMaskNoisePattern reports whether at least one entry in patterns
// is an anchored literal mask pattern ("^...$" or "(?i)^...$") recognized by
// NewRequestPlaceMatcherWithOptions under IgnoreMockNoise: true.
func HasAnchoredMaskNoisePattern(patterns []string) bool {
	for _, pat := range patterns {
		if isAnchoredMaskNoisePattern(pat) {
			return true
		}
	}
	return false
}

// AllMockNoiseAnchoredLiterals reports whether every non-empty pattern in
// patterns is an anchored literal mask pattern ("^...$" or "(?i)^...$")
// handled directly by MatchesAnchoredNoiseLiterals without compiling a
// per-recording regex matcher.
func AllMockNoiseAnchoredLiterals(patterns []string) bool {
	for _, pat := range patterns {
		if strings.TrimSpace(pat) == "" {
			continue
		}
		if !isAnchoredMaskNoisePattern(pat) {
			return false
		}
	}
	return true
}

// normalizePlaceFieldPath strips side (request/response) and protocol envelope
// prefixes so a keployPIIFields entry matches a request place regardless of
// which side wrote the metadata label.
func normalizePlaceFieldPath(p string) string {
	return normalizePlaceFieldPathForKind(p, "")
}

func normalizePlaceFieldPathForKind(p string, mockKind models.Kind) string {
	p = strings.ToLower(strings.TrimSpace(p))
	kindPref := mockKindPrefix(mockKind)
	for {
		trimmed := p
		if kindPref != "" {
			trimmed = strings.TrimPrefix(trimmed, kindPref)
		}
		for _, prefix := range []string{
			"request.body.", "request.url.", "request.query.", "request.header.", "request.form.",
			"response.body.", "response.header.",
			"req.body.", "resp.body.",
			"httpreq.body.", "httpresp.body.", "http_req.body.", "http_resp.body.",
			"http2req.body.", "http2resp.body.", "http2_req.body.", "http2_resp.body.",
			"grpcreq.body.", "grpcresp.body.", "grpc_req.body.", "grpc_resp.body.",
			"request.", "response.", "req.", "resp.",
			"httpreq.", "httpresp.", "http_req.", "http_resp.",
			"http2req.", "http2resp.", "http2_req.", "http2_resp.",
			"grpcreq.", "grpcresp.", "grpc_req.", "grpc_resp.",
			"body.", "payload.", "payloaddata.", "messagebody.", "value.", "data.", "bins.",
			"mongo.", "mysql.", "postgres.", "postgresv2.", "postgresv3.",
			"http.", "http2.", "grpc.", "redis.", "kafka.",
			"pulsar.", "sqs.", "generic.", "memcached.", "couchbase.",
			"aerospike.", "zk.", "zookeeper.", "hbase.", "dns.",
		} {
			trimmed = strings.TrimPrefix(trimmed, prefix)
		}
		if trimmed == p {
			break
		}
		p = trimmed
	}
	return normalizeMaskedFieldPathForKind(p, mockKind)
}

func (rpm *RequestPlaceMatcher) matchPIIFieldByPath(fieldPath, recordedVal string) (string, bool) {
	if len(rpm.piiFields) == 0 || (fieldPath == "" && recordedVal == "") {
		return "", false
	}
	norm := ""
	leaf := ""
	if fieldPath != "" {
		norm = normalizePlaceFieldPathForKind(fieldPath, rpm.mockKind)
		leaf = lastPathSegment(norm)
	}
	isControl := norm != "" && isMongoQueryControlPathForKind(norm, rpm.mockKind)
	var normCollapsed string
	collapsedReady := false
	getCollapsed := func() string {
		if !collapsedReady {
			normCollapsed = collapseArrayDigits(norm)
			collapsedReady = true
		}
		return normCollapsed
	}
	for _, entry := range rpm.piiFields {
		if entry.bareKind {
			if !isControl && bareKindMatchesPlace(entry.kind, leaf, recordedVal) {
				return entry.kind, true
			}
			continue
		}
		if norm != "" && matchNormalizedPIIPath(entry.path, entry.leaf, norm, leaf, getCollapsed, isControl, isDirectPlaceBareFieldPath) {
			return entry.kind, true
		}
	}
	return "", false
}

func isDirectPlaceBareFieldPath(norm, leaf string) bool {
	if isDirectBareFieldPath(norm, leaf) {
		return true
	}
	// Positional/parameter-prefixed JSON leaves such as "p1.email",
	// "param[].email", or "filter.email".
	for _, prefix := range []string{"filter.", "p1.", "p2.", "p3.", "p4.", "arg.", "param.", "header.", "query.", "form.", "url."} {
		if norm == prefix+leaf {
			return true
		}
	}
	return false
}

// compileCompoundNoiseMatchers splits Mock.Noise patterns into an exact literal
// set, longest-first literal list, compiled unanchored non-literal regexes, and
// raw non-literal patterns (avoiding util.NoiseChecker's 1,024-entry unanchored
// cache for literal patterns).
func compileCompoundNoiseMatchers(patterns []string) (map[string]struct{}, []string, []*regexp.Regexp, []string) {
	var exactSet map[string]struct{}
	var lits []string
	var regexes []*regexp.Regexp
	var nonLitPatterns []string
	for _, pat := range patterns {
		if lit, ok := extractAnchoredLiteral(pat); ok {
			if lit != "" {
				if exactSet == nil {
					exactSet = make(map[string]struct{}, len(patterns))
				}
				if _, dup := exactSet[lit]; !dup {
					exactSet[lit] = struct{}{}
					lits = append(lits, lit)
				}
			}
			continue
		}
		nonLitPatterns = append(nonLitPatterns, pat)
		if re := compileUnanchoredPlaceRegexp(pat); re != nil {
			regexes = append(regexes, re)
		}
	}
	sort.Slice(lits, func(i, j int) bool {
		if len(lits[i]) != len(lits[j]) {
			return len(lits[i]) > len(lits[j])
		}
		return lits[i] < lits[j]
	})
	return exactSet, lits, regexes, nonLitPatterns
}

func compileUnanchoredPlaceRegexp(pat string) *regexp.Regexp {
	parsed, err := syntax.Parse(pat, syntax.Perl)
	if err != nil {
		return nil
	}
	dropped := dropPlaceEndAnchors(parsed)
	if dropped == nil || dropped.Op == syntax.OpEmptyMatch {
		return nil
	}
	re, err := regexp.Compile(dropped.String())
	if err != nil {
		return nil
	}
	return re
}

func dropPlaceEndAnchors(r *syntax.Regexp) *syntax.Regexp {
	if r == nil {
		return nil
	}
	cp := *r
	switch r.Op {
	case syntax.OpBeginLine, syntax.OpBeginText, syntax.OpEndLine, syntax.OpEndText:
		return &syntax.Regexp{Op: syntax.OpEmptyMatch}
	case syntax.OpConcat:
		subs := make([]*syntax.Regexp, 0, len(r.Sub))
		for _, sub := range r.Sub {
			if sub.Op == syntax.OpBeginLine || sub.Op == syntax.OpBeginText ||
				sub.Op == syntax.OpEndLine || sub.Op == syntax.OpEndText {
				continue
			}
			subs = append(subs, sub)
		}
		switch len(subs) {
		case 0:
			return &syntax.Regexp{Op: syntax.OpEmptyMatch}
		case 1:
			return subs[0]
		default:
			cp.Sub = subs
			return &cp
		}
	case syntax.OpAlternate:
		subs := make([]*syntax.Regexp, len(r.Sub))
		for i, sub := range r.Sub {
			subs[i] = dropPlaceEndAnchors(sub)
		}
		cp.Sub = subs
		return &cp
	case syntax.OpCapture:
		if len(r.Sub) == 1 {
			cp.Sub = []*syntax.Regexp{dropPlaceEndAnchors(r.Sub[0])}
			return &cp
		}
	}
	return r
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// hasSpanWordBoundary reports whether recorded[start:end] is NOT touched on
// either side by a letter or digit (e.g. "482" inside "1048213" returns false;
// "zqxk@wmbp.com" in "email=zqxk@wmbp.com" or "session:x9k2m7p4:cart" returns
// true).
func hasSpanWordBoundary(recorded string, start, end int) bool {
	if start > 0 {
		prev, _ := utf8.DecodeLastRuneInString(recorded[:start])
		if isWordRune(prev) {
			return false
		}
	}
	if end < len(recorded) {
		next, _ := utf8.DecodeRuneInString(recorded[end:])
		if isWordRune(next) {
			return false
		}
	}
	return true
}

func (rpm *RequestPlaceMatcher) findCompoundNoiseSpans(recorded string) []compoundSpan {
	if rpm == nil || recorded == "" {
		return nil
	}
	var raw []compoundSpan
	for _, lit := range rpm.noiseLiterals {
		if len(lit) >= len(recorded) {
			continue
		}
		off := 0
		for off <= len(recorded)-len(lit) {
			idx := strings.Index(recorded[off:], lit)
			if idx < 0 {
				break
			}
			s := off + idx
			e := s + len(lit)
			if hasSpanWordBoundary(recorded, s, e) {
				raw = append(raw, compoundSpan{start: s, end: e})
				off = e
			} else {
				off = s + 1
			}
		}
	}
	for _, re := range rpm.noiseUnanchored {
		locs := re.FindAllStringIndex(recorded, -1)
		for _, loc := range locs {
			if loc[1] > loc[0] && (loc[0] != 0 || loc[1] != len(recorded)) && hasSpanWordBoundary(recorded, loc[0], loc[1]) {
				raw = append(raw, compoundSpan{start: loc[0], end: loc[1]})
			}
		}
	}
	if len(raw) == 0 {
		return nil
	}
	sort.Slice(raw, func(i, j int) bool {
		if raw[i].start != raw[j].start {
			return raw[i].start < raw[j].start
		}
		return raw[i].end > raw[j].end
	})
	merged := raw[:0]
	for _, sp := range raw {
		if len(merged) == 0 {
			merged = append(merged, sp)
			continue
		}
		last := &merged[len(merged)-1]
		if sp.start <= last.end {
			if sp.end > last.end {
				last.end = sp.end
			}
			continue
		}
		merged = append(merged, sp)
	}
	return merged
}

func isStructuralSeparator(b byte) bool {
	switch b {
	case ':', '/', '?', '&', '=', ',', ';', ' ', '\t', '\n', '\r',
		'"', '\'', '{', '}', '[', ']', '(', ')', '<', '>', '|':
		return true
	default:
		return false
	}
}

func gapHasExtraSeparator(recSpan, liveGap string) bool {
	for i := 0; i < len(liveGap); i++ {
		b := liveGap[i]
		if isStructuralSeparator(b) && strings.IndexByte(recSpan, b) < 0 {
			return true
		}
	}
	return false
}

// matchCompoundSpansWithGaps verifies that:
//  1. Every clear literal segment of recorded outside spans (prefix, middle
//     segments in order, and suffix) matches non-overlappingly in live.
//  2. No live gap corresponding to a masked span contains a structural
//     separator byte that does not appear in the recorded fake span itself.
//  3. formOK is true iff every live gap matches its recorded fake span's
//     masked length and form (via SameMaskedFormForKind).
func matchCompoundSpansWithGaps(recorded, live string, spans []compoundSpan, fold bool) (matched, formOK bool) {
	prefix := recorded[:spans[0].start]
	suffix := recorded[spans[len(spans)-1].end:]
	if len(live) < len(prefix)+len(suffix) {
		return false, false
	}
	if prefix != "" && !clearValuesEqual(live[:len(prefix)], prefix, fold) {
		return false, false
	}
	endLimit := len(live) - len(suffix)
	if suffix != "" && !clearValuesEqual(live[endLimit:], suffix, fold) {
		return false, false
	}

	cur := len(prefix)
	allFormOK := true
	for i := 0; i < len(spans); i++ {
		recSpan := recorded[spans[i].start:spans[i].end]
		var gapEnd int
		var nextCur int
		if i == len(spans)-1 {
			gapEnd = endLimit
			nextCur = endLimit
		} else {
			mid := recorded[spans[i].end:spans[i+1].start]
			if mid == "" {
				gapEnd = cur
				nextCur = cur
			} else {
				idx := indexClearSegment(live[cur:endLimit], mid, fold)
				if idx < 0 {
					return false, false
				}
				gapEnd = cur + idx
				nextCur = gapEnd + len(mid)
			}
		}
		liveGap := live[cur:gapEnd]
		if gapHasExtraSeparator(recSpan, liveGap) {
			return false, false
		}
		if liveGap != recSpan && !SameMaskedFormForKind("", recSpan, liveGap) {
			allFormOK = false
		}
		cur = nextCur
	}
	return true, allFormOK
}

func indexClearSegment(haystack, needle string, fold bool) int {
	if !fold {
		return strings.Index(haystack, needle)
	}
	if len(needle) == 0 {
		return 0
	}
	if len(needle) > len(haystack) {
		return -1
	}
	lowerH := strings.ToLower(haystack)
	lowerN := strings.ToLower(needle)
	idx := strings.Index(lowerH, lowerN)
	if idx < 0 {
		return -1
	}
	if len(lowerH) == len(haystack) {
		return idx
	}
	for i := 0; i <= len(haystack)-len(needle); i++ {
		if strings.EqualFold(haystack[i:i+len(needle)], needle) {
			return i
		}
	}
	return -1
}

// piiEntriesCoveredByNoisePatterns reports whether every parsed keployPIIFields
// entry can be paired 1-to-1 with a distinct kind-compatible non-empty
// Mock.Noise pattern (and leaves room for at least one secret-redaction pattern
// when keployRedaction is also set).
func piiEntriesCoveredByNoisePatterns(entries []placePIIEntry, patterns []string, hasRedaction bool) bool {
	if len(entries) == 0 {
		return !hasRedaction || len(patterns) > 0
	}
	if len(patterns) < len(entries) {
		return false
	}
	if hasRedaction && len(patterns) <= len(entries) {
		return false
	}
	type patInfo struct {
		raw   string
		lit   string
		isLit bool
	}
	infos := make([]patInfo, len(patterns))
	for i, pat := range patterns {
		lit, isLit := extractAnchoredLiteral(pat)
		infos[i] = patInfo{raw: pat, lit: lit, isLit: isLit}
	}
	// Maximum bipartite matching (Kuhn's algorithm): entries <= 50.
	matchPat := make([]int, len(infos))
	for i := range matchPat {
		matchPat[i] = -1
	}
	var dfs func(ei int, visited []bool) bool
	dfs = func(ei int, visited []bool) bool {
		kind := entries[ei].kind
		for pi := range infos {
			if visited[pi] {
				continue
			}
			if !noisePatternCompatibleWithPIIKind(kind, infos[pi].raw, infos[pi].lit, infos[pi].isLit) {
				continue
			}
			visited[pi] = true
			if matchPat[pi] < 0 || dfs(matchPat[pi], visited) {
				matchPat[pi] = ei
				return true
			}
		}
		return false
	}
	for ei := range entries {
		visited := make([]bool, len(infos))
		if !dfs(ei, visited) {
			return false
		}
	}
	return true
}

func noisePatternCompatibleWithPIIKind(kind, _, lit string, isLit bool) bool {
	if !isLit || strings.TrimSpace(lit) == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "email", "e-mail":
		if strings.ContainsAny(lit, " \t\r\n") {
			return false
		}
		at := strings.IndexByte(lit, '@')
		return at > 0 && at < len(lit)-1 && strings.ContainsRune(lit[at+1:], '.')
	case "ip", "ipv4", "ipv6":
		if net.ParseIP(lit) != nil {
			return true
		}
		_, _, err := net.ParseCIDR(lit)
		return err == nil
	case "uuid":
		return isStrictUUIDLiteral(lit)
	default:
		// Without keployPIINoise, free-form or digit/word kinds (custom,
		// bank_account, passport, phone, ssn, card, pan, name, password, etc.)
		// cannot be unambiguously distinguished from a secret-only Mock.Noise
		// entry; fail closed so positional indexers use the shared pass.
		return false
	}
}

func isStrictUUIDLiteral(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func looksLikeJSONContainer(s string) bool {
	if len(s) < 2 {
		return false
	}
	return (s[0] == '{' && s[len(s)-1] == '}') || (s[0] == '[' && s[len(s)-1] == ']')
}

func decodeJSONUseNumber(s string) (any, bool) {
	dec := json.NewDecoder(bytes.NewBufferString(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	// Reject trailing garbage after the first JSON value.
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return nil, false
	}
	switch v.(type) {
	case map[string]any, []any:
		return v, true
	default:
		return nil, false
	}
}

func joinJSONPlacePath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

type jsonScalarKind uint8

const (
	jsonKindNull jsonScalarKind = iota
	jsonKindBool
	jsonKindNumber
	jsonKindString
	jsonKindContainer
)

func classifyJSONValueKind(v any) jsonScalarKind {
	switch v.(type) {
	case nil:
		return jsonKindNull
	case bool:
		return jsonKindBool
	case json.Number:
		return jsonKindNumber
	case string:
		return jsonKindString
	default:
		return jsonKindContainer
	}
}

func collectJSONPlaces(path string, rec, live any, depth int, out *[]RequestPlace) bool {
	if depth > maxJSONPlaceDepth || len(*out) >= maxJSONPlaceLeaves {
		return false
	}
	recMap, recIsMap := rec.(map[string]any)
	liveMap, liveIsMap := live.(map[string]any)
	if recIsMap && liveIsMap {
		if len(recMap) == 0 && len(liveMap) == 0 {
			*out = append(*out, RequestPlace{Path: path, Recorded: "{}", Live: "{}"})
			return true
		}
		keys := make([]string, 0, len(recMap)+len(liveMap))
		seen := make(map[string]struct{}, len(recMap)+len(liveMap))
		for k := range recMap {
			keys = append(keys, k)
			seen[k] = struct{}{}
		}
		for k := range liveMap {
			if _, ok := seen[k]; !ok {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			rv, rOK := recMap[k]
			lv, lOK := liveMap[k]
			childPath := joinJSONPlacePath(path, k)
			switch {
			case rOK && lOK:
				if !collectJSONPlaces(childPath, rv, lv, depth+1, out) {
					return false
				}
			case rOK:
				if !emitSingleSideJSONPlace(childPath, rv, true, depth+1, out) {
					return false
				}
			default:
				if !emitSingleSideJSONPlace(childPath, lv, false, depth+1, out) {
					return false
				}
			}
		}
		return true
	}

	recArr, recIsArr := rec.([]any)
	liveArr, liveIsArr := live.([]any)
	if recIsArr && liveIsArr {
		if len(recArr) == 0 && len(liveArr) == 0 {
			*out = append(*out, RequestPlace{Path: path, Recorded: "[]", Live: "[]"})
			return true
		}
		maxLen := len(recArr)
		if len(liveArr) > maxLen {
			maxLen = len(liveArr)
		}
		for i := 0; i < maxLen; i++ {
			elemPath := path + "[" + strconv.Itoa(i) + "]"
			switch {
			case i < len(recArr) && i < len(liveArr):
				if !collectJSONPlaces(elemPath, recArr[i], liveArr[i], depth+1, out) {
					return false
				}
			case i < len(recArr):
				if !emitSingleSideJSONPlace(elemPath, recArr[i], true, depth+1, out) {
					return false
				}
			default:
				if !emitSingleSideJSONPlace(elemPath, liveArr[i], false, depth+1, out) {
					return false
				}
			}
		}
		return true
	}

	if len(*out) >= maxJSONPlaceLeaves {
		return false
	}
	*out = append(*out, RequestPlace{
		Path:         path,
		Recorded:     jsonLeafScalarString(rec),
		Live:         jsonLeafScalarString(live),
		TypeMismatch: classifyJSONValueKind(rec) != classifyJSONValueKind(live),
	})
	return true
}

func emitSingleSideJSONPlace(path string, v any, isRecorded bool, depth int, out *[]RequestPlace) bool {
	if depth > maxJSONPlaceDepth || len(*out) >= maxJSONPlaceLeaves {
		return false
	}
	if m, ok := v.(map[string]any); ok {
		if len(m) == 0 {
			if isRecorded {
				*out = append(*out, RequestPlace{Path: path, Recorded: "{}", Live: missingJSONSentinel})
			} else {
				*out = append(*out, RequestPlace{Path: path, Recorded: missingJSONSentinel, Live: "{}"})
			}
			return true
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if !emitSingleSideJSONPlace(joinJSONPlacePath(path, k), m[k], isRecorded, depth+1, out) {
				return false
			}
		}
		return true
	}
	if arr, ok := v.([]any); ok {
		if len(arr) == 0 {
			if isRecorded {
				*out = append(*out, RequestPlace{Path: path, Recorded: "[]", Live: missingJSONSentinel})
			} else {
				*out = append(*out, RequestPlace{Path: path, Recorded: missingJSONSentinel, Live: "[]"})
			}
			return true
		}
		for i := range arr {
			if !emitSingleSideJSONPlace(path+"["+strconv.Itoa(i)+"]", arr[i], isRecorded, depth+1, out) {
				return false
			}
		}
		return true
	}
	s := jsonLeafScalarString(v)
	if isRecorded {
		*out = append(*out, RequestPlace{Path: path, Recorded: s, Live: missingJSONSentinel})
	} else {
		*out = append(*out, RequestPlace{Path: path, Recorded: missingJSONSentinel, Live: s})
	}
	return true
}

func jsonLeafScalarString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return ""
		}
		return string(b)
	}
}
