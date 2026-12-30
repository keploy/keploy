package mocknoise

import (
	"net"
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
	// PIINoiseMetadataKey is the Spec.Metadata key written by modern PII
	// masking writers ("1") to prove that every PII-masked value in the
	// recording was also recorded into Mock.Noise.
	PIINoiseMetadataKey = "keployPIINoise"
	// PIIBlankedStamp is the Spec.Metadata[PIIMetadataKey] value written when
	// fail-closed masking blanked a recording.
	PIIBlankedStamp = "blanked"
	// RedactionMetadataKey is the Spec.Metadata key set by enterprise secret
	// redaction stamps.
	RedactionMetadataKey = "keployRedaction"
)

// MaskedValueRemasker deterministically re-masks a live value using the
// recording's masking configuration (e.g. keyed PII HMAC or unkeyed legacy
// obfuscator) when available at replay time. Returning ok=false means masking
// cannot be repeated for this recording/field (for example, the record-time
// key is absent in cloud replay), allowing Match to fall back to detector +
// strict form checking on provably masked recordings.
type MaskedValueRemasker func(m *models.Mock, fieldPath, kind, liveVal string) (masked string, ok bool)

// MaskedValueDetector reports whether the record-time masker would have masked
// liveVal at fieldPath on a provably masked recording when deterministic
// re-masking is unavailable (for example, when a keyed PII key is absent at
// replay). It returns the matched kind label and true only when liveVal at
// fieldPath would have been masked at record time.
type MaskedValueDetector func(m *models.Mock, fieldPath, recordedVal, liveVal string) (kind string, ok bool)

var (
	registeredRemasker atomic.Pointer[MaskedValueRemasker]
	registeredDetector atomic.Pointer[MaskedValueDetector]
	maskedWorkCounter  atomic.Int64
)

// RegisterMaskedValueRemasker installs (or clears, when fn is nil) the
// process-wide deterministic re-masker used by MaskedValueMatcher.
func RegisterMaskedValueRemasker(fn MaskedValueRemasker) {
	if fn == nil {
		registeredRemasker.Store(nil)
		return
	}
	registeredRemasker.Store(&fn)
}

// RegisterMaskedValueDetector installs (or clears, when fn is nil) the
// process-wide record-time detector fallback used by MaskedValueMatcher when
// deterministic re-masking is unavailable on provably masked recordings.
func RegisterMaskedValueDetector(fn MaskedValueDetector) {
	if fn == nil {
		registeredDetector.Store(nil)
		return
	}
	registeredDetector.Store(&fn)
}

// MaskedValueWorkCount returns the cumulative number of differing-leaf masked
// value checks performed after an exact lookup miss.
func MaskedValueWorkCount() int64 {
	return maskedWorkCounter.Load()
}

// ResetMaskedValueWorkCount resets the differing-leaf work counter (tests).
func ResetMaskedValueWorkCount() {
	maskedWorkCounter.Store(0)
}

// HasProvenMasks reports whether m carries explicit proof that at least one
// value in the recording was masked or blanked. A bare keployPII HMAC stamp
// written on an unmasked recording during a PII-masked run proves no mask and
// returns false.
func HasProvenMasks(m *models.Mock) bool {
	return HasMaskedValues(m)
}

// HasMaskedValues reports whether m carries evidence that at least one value
// anywhere in the recording (request or response) was actually masked or
// blanked:
//   - a non-empty Mock.Noise entry,
//   - a non-empty field entry in Spec.Metadata[PIIFieldsMetadataKey],
//   - the fail-closed "blanked" stamp in Spec.Metadata[PIIMetadataKey], or
//   - a non-empty redaction stamp in Spec.Metadata[RedactionMetadataKey]
//     (other than "none").
//
// A bare keployPII HMAC stamp ("v1:<mac>") written on an unmasked recording
// during a PII-masked run returns false. Callers deciding whether request-side
// indexes, guards, or fast-refusal paths may run should call
// HasMaskedRequestValues instead so response-only masks do not disable them.
//
// Limitation: PostgreSQL V3 secret redaction redacts bind/literal values
// without populating Mock.Noise or metadata, so HasMaskedValues and
// HasMaskedRequestValues return false for those recordings; PostgreSQL guards
// must still consult their registered redacted-bind equality callback
// (RegisterPostgresV3RedactedBindEqual) before refusing a bind mismatch.
func HasMaskedValues(m *models.Mock) bool {
	if m == nil {
		return false
	}
	if hasNonEmptyNoise(m.Noise) {
		return true
	}
	md := m.Spec.Metadata
	if len(md) == 0 {
		return false
	}
	if models.MockHasPIIMaskedValues(m) {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(md[PIIMetadataKey]), PIIBlankedStamp) {
		return true
	}
	if hasRedactionStamp(md) {
		return true
	}
	return false
}

func hasRedactionStamp(md map[string]string) bool {
	if len(md) == 0 {
		return false
	}
	red := strings.TrimSpace(md[RedactionMetadataKey])
	return red != "" && !strings.EqualFold(red, "none")
}

func hasNonEmptyNoise(noise []string) bool {
	for _, pat := range noise {
		if strings.TrimSpace(pat) != "" {
			return true
		}
	}
	return false
}

// IsLegacyMaskedRecording reports whether m was produced by an older
// PII-masking version that recorded masked field names in keployPIIFields
// without writing Mock.Noise entries. A bare keployPII stamp with no
// keployPIIFields and no Mock.Noise indicates zero masked values and returns
// false. Newer versions record every masked value in Mock.Noise, so legacy
// map-key / truncated-field rules never activate on modern recordings.
func IsLegacyMaskedRecording(m *models.Mock) bool {
	return m != nil && m.Spec.Metadata[PIIMetadataKey] != "" && !hasNonEmptyNoise(m.Noise) && models.MockHasPIIMaskedValues(m)
}

// SameMaskedMapKey reports whether an unmatched recorded object key recKey
// and an unmatched live object key liveKey can be paired 1:1 on a legacy
// masked recording: same byte length, exact same separator positions, exact
// same per-byte character classes, and at least one ASCII letter (e.g.
// "yeo_ys" <-> "app_id", "jkyiikh_hj" <-> "session_id"). Operator keys
// ("$...") and reserved "_id" are never paired.
func SameMaskedMapKey(recKey, liveKey string) bool {
	if len(recKey) < 2 || len(recKey) != len(liveKey) || recKey == liveKey {
		return false
	}
	if recKey[0] == '$' || liveKey[0] == '$' || recKey == "_id" || liveKey == "_id" {
		return false
	}
	hasLetter := false
	for i := 0; i < len(recKey); i++ {
		if (recKey[i] >= 'a' && recKey[i] <= 'z') || (recKey[i] >= 'A' && recKey[i] <= 'Z') {
			hasLetter = true
			break
		}
	}
	if !hasLetter {
		return false
	}
	return SameMaskedFormForKind("", recKey, liveKey)
}

// MaskedMatchResult describes the outcome of comparing one recorded scalar
// value against a live scalar value under the shared masked-value policy.
type MaskedMatchResult struct {
	// Matched reports whether the live value satisfies the recorded value.
	Matched bool
	// Masked reports whether the field/value was recognized as masked for this
	// recording (via deterministic re-mask, Mock.Noise, keployPIIFields, or
	// record-time detector on a provably masked recording).
	Masked bool
	// UsedRemask reports that deterministic re-masking decided the result
	// (whether Matched is true or false). Equal remask is an exact match with
	// no notice.
	UsedRemask bool
	// UsedFormFallback reports that deterministic re-masking was unavailable
	// and strict form equivalence matched on a provably masked recording.
	// Callers must require an unambiguous single candidate and emit at most one
	// notice per test set.
	UsedFormFallback bool
	// Kind is the PII/mask kind label when matched via PII metadata or detector,
	// or "noise" when matched via Mock.Noise.
	Kind string
}

type piiFieldEntry struct {
	kind     string
	path     string // lowercased, normalized
	leaf     string // lowercased last dot-segment
	bareKind bool   // true for bare "<pii_kind>: <mock_kind>" (e.g. "phone: zookeeper")
}

// MaskedValueMatcher caches parsed Mock.Noise regexes and Spec.Metadata
// keployPIIFields entries for a single recording so callers can compare many
// differing leaves without recompiling regexes or resplitting metadata.
type MaskedValueMatcher struct {
	mock           *models.Mock
	mockKind       models.Kind
	nc             *util.NoiseChecker
	piiFields      []piiFieldEntry
	hasProvenMasks bool
	remask         MaskedValueRemasker
	detector       MaskedValueDetector
}

// NewMaskedValueMatcher builds a per-recording matcher for m. It returns nil
// when m carries no proven mask metadata and no process-wide remasker is
// installed, so callers pay zero overhead on plain unmasked recordings.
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
	if remask == nil {
		if p := registeredRemasker.Load(); p != nil {
			remask = *p
		}
	}
	var det MaskedValueDetector
	if p := registeredDetector.Load(); p != nil {
		det = *p
	}
	var nc *util.NoiseChecker
	if len(m.Noise) > 0 {
		nc = util.NewNoiseChecker(m.Noise)
	}
	piiEntries := parsePIIFieldsForKind(m.Spec.Metadata[PIIFieldsMetadataKey], m.Kind)
	proven := HasProvenMasks(m)
	if !proven && remask == nil {
		return nil
	}
	return &MaskedValueMatcher{
		mock:           m,
		mockKind:       m.Kind,
		nc:             nc,
		piiFields:      piiEntries,
		hasProvenMasks: proven,
		remask:         remask,
		detector:       det,
	}
}

// Match compares recordedVal and liveVal at fieldPath in exact ruling order:
//
//	(a) recordedVal == liveVal -> exact match (unmasked, no notice).
//	(b) Deterministic re-masking (when available): run the same record-time
//	    masking on liveVal at fieldPath and compare to recordedVal. Equal is an
//	    exact match with no notice, whether the field was listed or not. If the
//	    field is listed and deterministic re-masking ran and disagreed, refuse
//	    hard (never fall back to form matching).
//	(c) Only when deterministic re-masking cannot run (e.g. key unavailable at
//	    replay) AND this recording provably contains masks: allow strict form
//	    matching ONLY if the field/value is explicitly listed (Mock.Noise or
//	    keployPIIFields) OR the registered record-time detector confirms
//	    liveVal at fieldPath would have been masked at record time.
//
// An unmasked recording never matches differing values via form fallback.
func (mm *MaskedValueMatcher) Match(fieldPath, recordedVal, liveVal string) MaskedMatchResult {
	if recordedVal == liveVal {
		return MaskedMatchResult{Matched: true}
	}
	if mm == nil {
		return MaskedMatchResult{}
	}
	maskedWorkCounter.Add(1)

	kind, listed := mm.listedAsMasked(fieldPath, recordedVal)

	// Step (b): deterministic re-masking runs first (whether listed or not).
	if mm.remask != nil {
		if maskedLive, ok := mm.remask(mm.mock, fieldPath, kind, liveVal); ok {
			if maskedLive == recordedVal {
				return MaskedMatchResult{
					Matched:    true,
					Masked:     true,
					UsedRemask: true,
					Kind:       kind,
				}
			}
			// Listed field disagreed under deterministic re-masking -> hard refusal.
			if listed {
				return MaskedMatchResult{
					Matched:    false,
					Masked:     true,
					UsedRemask: true,
					Kind:       kind,
				}
			}
			// Unlisted field disagreed under deterministic re-masking -> refuse.
			return MaskedMatchResult{
				Matched:    false,
				Masked:     false,
				UsedRemask: true,
				Kind:       kind,
			}
		}
	}

	// Step (c): key unavailable / remask declined -> only recordings with proven
	// masked values may use listed or legacy-fallback strict form matching.
	if !mm.hasProvenMasks {
		return MaskedMatchResult{}
	}
	if !listed {
		// On modern recordings carrying Mock.Noise, every masked value is
		// explicitly listed in Mock.Noise or keployPIIFields; never excuse an
		// unlisted clear-text value (such as a customer ID) merely because
		// another field elsewhere in the recording was masked.
		//
		// Older recordings without Mock.Noise (keployPIIFields-only legacy PII
		// recordings and keployRedaction-stamped recordings without Mock.Noise)
		// still allow the registered record-time detector as before; bare
		// keployPII stamps and blanked recordings never enter here.
		if !hasNonEmptyNoise(mm.mock.Noise) && (models.MockHasPIIMaskedValues(mm.mock) || hasRedactionStamp(mm.mock.Spec.Metadata)) {
			if mm.detector != nil {
				if detKind, ok := mm.detector(mm.mock, fieldPath, recordedVal, liveVal); ok {
					kind = detKind
					listed = true
				}
			}
		}
		if !listed && IsLegacyMaskedRecording(mm.mock) {
			if legacyKind, ok := mm.legacyPIIFieldFallback(fieldPath, recordedVal, liveVal); ok {
				kind = legacyKind
				listed = true
			}
		}
	}
	if !listed {
		return MaskedMatchResult{}
	}
	if SameMaskedFormForKind(kind, recordedVal, liveVal) {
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
// as masked for this recording in Spec.Metadata["keployPIIFields"] or Mock.Noise.
func (mm *MaskedValueMatcher) IsFieldListed(fieldPath, recordedVal string) bool {
	if mm == nil {
		return false
	}
	_, ok := mm.listedAsMasked(fieldPath, recordedVal)
	return ok
}

// listedAsMasked checks keployPIIFields BEFORE Mock.Noise so concrete PII kind
// labels ("email", "phone", "custom", etc.) are preserved instead of being
// shadowed by the generic "noise" label.
func (mm *MaskedValueMatcher) listedAsMasked(fieldPath, recordedVal string) (string, bool) {
	if len(mm.piiFields) > 0 && (fieldPath != "" || recordedVal != "") {
		norm := normalizeMaskedFieldPathForKind(fieldPath, mm.mockKind)
		leaf := lastPathSegment(norm)
		isControl := norm != "" && isMongoQueryControlPathForKind(norm, mm.mockKind)
		var normCollapsed string
		collapsedReady := false
		getCollapsed := func() string {
			if !collapsedReady {
				normCollapsed = collapseArrayDigits(norm)
				collapsedReady = true
			}
			return normCollapsed
		}
		for _, entry := range mm.piiFields {
			if entry.bareKind {
				if !isControl && bareKindMatchesPlace(entry.kind, leaf, recordedVal) {
					return entry.kind, true
				}
				continue
			}
			if norm != "" && matchNormalizedPIIPath(entry.path, entry.leaf, norm, leaf, getCollapsed, isControl, isDirectBareFieldPath) {
				return entry.kind, true
			}
		}
	}
	if mm.nc != nil && recordedVal != "" && mm.nc.IsNoisy(recordedVal) {
		return "noise", true
	}
	return "", false
}

// matchNormalizedPIIPath matches a normalized live field path against one
// normalized keployPIIFields entry. Numeric segments collapse to "[]" ONLY
// when the recorded keployPIIFields entry itself contains "[]" (meaning the
// recorder wrote a JSON/BSON array wildcard for that path) or for a named
// bare leaf (never a bare digit). Concrete positional paths ("key.seg.1",
// "parameters.1.value", "args.1", "bind.1", "path.1", "bin.1", "2.3") keep
// their exact indices so masking place N never hides clear neighbour N+1.
func matchNormalizedPIIPath(
	entryPath, entryLeaf, norm, normLeaf string,
	getCollapsed func() string,
	isControl bool,
	directBare func(normPath, leaf string) bool,
) bool {
	if entryPath == "" || norm == "" {
		return false
	}
	if entryPath == norm {
		return true
	}
	if strings.Contains(entryPath, "[]") {
		collapsed := getCollapsed()
		if entryPath == collapsed {
			return true
		}
		if strings.HasSuffix(collapsed, "."+entryPath) {
			return true
		}
		if strings.HasPrefix(entryPath, "[].") && strings.HasSuffix(collapsed, entryPath) {
			return true
		}
		return false
	}
	if strings.Contains(entryPath, ".") {
		return strings.HasSuffix(norm, "."+entryPath)
	}
	if !isControl && entryLeaf != "" && entryLeaf == normLeaf {
		if directBare(norm, entryLeaf) {
			return true
		}
		if !isAllDigits(entryLeaf) && directBare(getCollapsed(), entryLeaf) {
			return true
		}
	}
	return false
}

// legacyPIIFieldFallback handles pre-fix PII-stamped recordings (which carry
// keployPII metadata but no Mock.Noise and may have truncated keployPIIFields
// or mutated MongoDB projection/sort integer flags such as 1 -> 2 when a
// custom field name matched). It never fires on unmasked mocks.
func (mm *MaskedValueMatcher) legacyPIIFieldFallback(fieldPath, recordedVal, liveVal string) (string, bool) {
	if !IsLegacyMaskedRecording(mm.mock) {
		return "", false
	}
	norm := normalizeMaskedFieldPathForKind(fieldPath, mm.mockKind)
	leaf := lastPathSegment(norm)
	if leaf == "" {
		return "", false
	}
	rawFields := strings.TrimSpace(mm.mock.Spec.Metadata[PIIFieldsMetadataKey])
	fieldsTruncatedOrAbsent := rawFields == "" || strings.Contains(rawFields, "and more")
	// Legacy MongoDB projection/sort control integer mutation on a PII-stamped
	// recording whose keployPIIFields metadata was absent or truncated past the
	// 50-field cap (when present and untruncated, projection.name / sort.name
	// are matched directly via listedAsMasked).
	if fieldsTruncatedOrAbsent && isMongoProjectionOrSortLeaf(norm) && isLegacyMutatedMongoControlFlag(norm, recordedVal, liveVal) {
		return "custom", true
	}
	// If keployPIIFields records a custom-masked field with this exact leaf on
	// a PII-stamped recording whose field list used a different query container
	// (such as docs.msgs[].q.name or u.$set.name), confirm the leaf matches a
	// custom-masked leaf on this recording (never MongoDB query-control paths
	// or arbitrary unlisted fields).
	if !isMongoQueryControlPath(norm) {
		for _, entry := range mm.piiFields {
			if entry.kind == "custom" && entry.leaf == leaf {
				return entry.kind, true
			}
		}
		// When keployPIIFields was truncated ("and more") or omitted on an old
		// PII-stamped recording (len(m.Noise)==0), allow strict form matching on
		// known domain-masked scalars (matching known TLD such as "jhmjmi.io"
		// vs "keploy.io" or "jhmjmi.io:..." composite IDs), explicit legacy
		// PII-masked leaf names (cid, name, cluster_name, idempotency_key,
		// app_id, session_id, email, phone, company_id, user_id, org_id), or
		// non-_id 24-hex ObjectID fields such as update.$set.mark_id.$oid.
		// Arbitrary unlisted fields ("order_id", "status") are never excused.
		if fieldsTruncatedOrAbsent {
			rawLower := strings.ToLower(strings.TrimSpace(fieldPath))
			if strings.HasSuffix(rawLower, ".$oid") && leaf != "_id" && isHex24(recordedVal) && isHex24(liveVal) {
				return "oid", true
			}
			if isLegacyTruncatedMaskedScalar(leaf, recordedVal, liveVal) {
				return "custom", true
			}
		}
	}
	return "", false
}

func isHex24(s string) bool {
	if len(s) != 24 {
		return false
	}
	for i := 0; i < 24; i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

var legacyTruncatedPIILeaves = map[string]bool{
	"cid":             true,
	"name":            true,
	"cluster_name":    true,
	"idempotency_key": true,
	"app_id":          true,
	"session_id":      true,
	"email":           true,
	"phone":           true,
	"company_id":      true,
	"user_id":         true,
	"org_id":          true,
}

func hasKnownTLDSuffix(s string) bool {
	dot := strings.LastIndexByte(s, '.')
	if dot <= 0 || dot >= len(s)-1 {
		return false
	}
	return knownDomainTLDs[strings.ToLower(s[dot+1:])]
}

func isLegacyTruncatedMaskedScalar(leaf, recordedVal, liveVal string) bool {
	if len(recordedVal) < 4 || len(recordedVal) != len(liveVal) {
		return false
	}
	// Domain or domain-prefixed composite scalar ("jhmjmi.io" vs "keploy.io",
	// "jhmjmi.io:key" vs "keploy.io:key") whose TLD matches.
	if hasKnownTLDSuffix(recordedVal) {
		return SameMaskedFormForKind("", recordedVal, liveVal)
	}
	if prefix, _, ok := strings.Cut(recordedVal, ":"); ok && hasKnownTLDSuffix(prefix) {
		livePrefix, _, liveOK := strings.Cut(liveVal, ":")
		if liveOK && SameMaskedFormForKind("", prefix, livePrefix) {
			return SameMaskedFormForKind("", recordedVal, liveVal)
		}
	}
	if !legacyTruncatedPIILeaves[leaf] {
		return false
	}
	return SameMaskedFormForKind("", recordedVal, liveVal)
}

func isMongoQueryControlPathForKind(norm string, mockKind models.Kind) bool {
	if mockKind != "" && mockKind != models.Mongo {
		return false
	}
	if strings.HasPrefix(norm, "key.seg.") {
		return false
	}
	return isMongoQueryControlPath(norm)
}

func isMongoQueryControlPath(norm string) bool {
	for _, seg := range []string{
		".projection.", ".sort.", ".hint.", ".fields.", ".$project.", ".$sort.", ".key.",
	} {
		if strings.Contains("."+norm, seg) {
			return true
		}
	}
	return strings.HasPrefix(norm, "projection.") ||
		strings.HasPrefix(norm, "sort.") ||
		strings.HasPrefix(norm, "hint.") ||
		strings.HasPrefix(norm, "fields.")
}

func isMongoProjectionOrSortLeaf(norm string) bool {
	check := "." + norm
	for _, seg := range []string{".projection.", ".sort.", ".fields.", ".$project.", ".$sort."} {
		if idx := strings.Index(check, seg); idx >= 0 {
			rest := check[idx+len(seg):]
			return rest != "" && !strings.Contains(rest, "$")
		}
	}
	return false
}

func isLegacyMutatedMongoControlFlag(norm, recordedVal, liveVal string) bool {
	check := "." + norm
	isSort := strings.Contains(check, ".sort.") || strings.Contains(check, ".$sort.")
	if isSort {
		if liveVal != "1" && liveVal != "-1" {
			return false
		}
		if strings.HasPrefix(liveVal, "-") {
			return len(recordedVal) == 2 && recordedVal[0] == '-' && recordedVal[1] >= '2' && recordedVal[1] <= '9'
		}
		return len(recordedVal) == 1 && recordedVal[0] >= '2' && recordedVal[0] <= '9'
	}
	if liveVal != "1" && liveVal != "0" {
		return false
	}
	return len(recordedVal) == 1 && recordedVal[0] >= '2' && recordedVal[0] <= '9'
}

func isDirectBareFieldPath(norm, leaf string) bool {
	if norm == leaf {
		return true
	}
	for _, prefix := range []string{"cmd.", "query.", "header.", "form.", "url.", "cmd.filter.", "cmd.query."} {
		if norm == prefix+leaf {
			return true
		}
	}
	for _, suffix := range []string{"[]." + leaf, ".q." + leaf, ".$set." + leaf} {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	return false
}

func parsePIIFields(raw string) []piiFieldEntry {
	return parsePIIFieldsForKind(raw, "")
}

func parsePIIFieldsForKind(raw string, mockKind models.Kind) []piiFieldEntry {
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
		hasKind := false
		if k, rest, ok := strings.Cut(p, ":"); ok {
			kind = strings.ToLower(strings.TrimSpace(k))
			path = strings.TrimSpace(rest)
			hasKind = kind != ""
		}
		// Generic empty/placeholder entries ("a field", ellipsis) carry no
		// specific field path and must never act as a wildcard.
		if path == "" || path == "a field" || strings.Contains(path, "…") {
			continue
		}
		if hasKind && isBareMockKindLabel(path, mockKind) {
			out = append(out, piiFieldEntry{
				kind:     kind,
				path:     strings.ToLower(path),
				bareKind: true,
			})
			continue
		}
		norm := normalizeMaskedFieldPathForKind(path, mockKind)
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

var knownBareMockKindLabels = map[string]bool{
	"http":       true,
	"http2":      true,
	"grpc":       true,
	"generic":    true,
	"mysql":      true,
	"mongo":      true,
	"postgres":   true,
	"postgresv2": true,
	"postgresv3": true,
	"redis":      true,
	"kafka":      true,
	"pulsar":     true,
	"sqs":        true,
	"memcached":  true,
	"couchbase":  true,
	"aerospike":  true,
	"zk":         true,
	"zookeeper":  true,
	"hbase":      true,
	"dns":        true,
}

// isBareMockKindLabel reports whether rawPath is a bare protocol/mock kind
// label with no sub-path (as written by v3.13.23 PII masking on binary or flat
// requests, e.g. "phone: zookeeper" or "email: mysql").
func isBareMockKindLabel(rawPath string, mockKind models.Kind) bool {
	lp := strings.ToLower(strings.TrimSpace(rawPath))
	if lp == "" || strings.ContainsAny(lp, ".[]/") {
		return false
	}
	if knownBareMockKindLabels[lp] {
		return true
	}
	mk := strings.ToLower(strings.TrimSpace(string(mockKind)))
	return mk != "" && lp == mk
}

// bareKindMatchesPlace matches a bare-kind keployPIIFields entry
// ("<pii_kind>: <mock_kind>", e.g. "phone: zookeeper", "email: mysql") against
// one request place WITHOUT ever wildcarding unrelated clear sibling fields
// such as customer IDs or numeric IDs. It matches iff either:
//  1. normLeaf explicitly names the PII kind (e.g. "phone", "work_phone",
//     "email", "ip_address"), OR
//  2. recordedVal strictly matches an unambiguous structural format for that
//     PII kind (email, IP, formatted phone, SSN, formatted card, IBAN) that
//     never collides with clear customer IDs, plain integers, or ISO dates.
func bareKindMatchesPlace(entryKind, normLeaf, recordedVal string) bool {
	k := strings.ToLower(strings.TrimSpace(entryKind))
	if k == "" || k == "pii" || k == "custom" {
		return false
	}
	if normLeaf != "" && !isAllDigits(normLeaf) && bareKindLeafMatches(k, normLeaf) {
		return true
	}
	if recordedVal != "" && bareKindValueMatches(k, recordedVal) {
		return true
	}
	return false
}

func hasWordToken(leaf, token string) bool {
	if leaf == token {
		return true
	}
	start := 0
	for i := 0; i <= len(leaf); i++ {
		if i == len(leaf) || leaf[i] == '_' || leaf[i] == '-' {
			if leaf[start:i] == token {
				return true
			}
			start = i + 1
		}
	}
	return false
}

func bareKindLeafMatches(kind, leaf string) bool {
	switch kind {
	case "phone", "phone_number", "telephone", "mobile":
		switch leaf {
		case "phone", "phone_number", "phonenumber", "phone_no", "phoneno",
			"mobile", "mobile_number", "mobilenumber", "tel", "telephone", "cell", "fax":
			return true
		}
		return hasWordToken(leaf, "phone") || hasWordToken(leaf, "mobile")
	case "email", "e-mail", "e_mail":
		switch leaf {
		case "email", "e_mail", "e-mail", "email_address", "emailaddress", "mail":
			return true
		}
		return hasWordToken(leaf, "email")
	case "ssn", "social_security", "social_security_number":
		switch leaf {
		case "ssn", "social_security", "social_security_number":
			return true
		}
		return hasWordToken(leaf, "ssn")
	case "card", "credit_card", "creditcard", "cc", "debit_card":
		switch leaf {
		case "card", "card_number", "cardnumber", "credit_card", "creditcard", "debit_card", "cc", "cc_number":
			return true
		}
		return hasWordToken(leaf, "card")
	case "ip", "ipv4", "ipv6", "ip_address":
		switch leaf {
		case "ip", "ipv4", "ipv6", "ip_address", "ipaddress":
			return true
		}
		return hasWordToken(leaf, "ip")
	case "iban":
		return leaf == "iban" || hasWordToken(leaf, "iban")
	case "pan":
		switch leaf {
		case "pan", "pan_number", "pannumber":
			return true
		}
		return hasWordToken(leaf, "pan")
	case "aadhaar", "aadhar":
		switch leaf {
		case "aadhaar", "aadhar", "aadhaar_number", "aadhar_number":
			return true
		}
		return hasWordToken(leaf, "aadhaar") || hasWordToken(leaf, "aadhar")
	case "passport":
		switch leaf {
		case "passport", "passport_number", "passportnumber":
			return true
		}
		return hasWordToken(leaf, "passport")
	case "dob", "date_of_birth":
		switch leaf {
		case "dob", "date_of_birth", "birth_date", "birthdate":
			return true
		}
		return hasWordToken(leaf, "dob")
	case "upi", "vpa":
		switch leaf {
		case "upi", "upi_id", "vpa":
			return true
		}
		return hasWordToken(leaf, "upi")
	case "uuid", "guid":
		return leaf == "uuid" || leaf == "guid"
	default:
		return leaf == kind
	}
}

func bareKindValueMatches(kind, val string) bool {
	val = strings.TrimSpace(val)
	if val == "" {
		return false
	}
	switch kind {
	case "email", "e-mail", "e_mail":
		return isStrictEmailValue(val)
	case "ip", "ipv4", "ipv6", "ip_address":
		return net.ParseIP(val) != nil
	case "phone", "phone_number", "telephone", "mobile":
		return isStrictFormattedPhoneValue(val)
	case "ssn", "social_security", "social_security_number":
		return isStrictSSNValue(val)
	case "card", "credit_card", "creditcard", "cc", "debit_card":
		return isStrictFormattedCardValue(val)
	case "iban":
		return isStrictIBANValue(val)
	default:
		return false
	}
}

func isStrictEmailValue(s string) bool {
	if strings.ContainsAny(s, " \t\r\n/=&?") {
		return false
	}
	at := strings.IndexByte(s, '@')
	if at <= 0 || at >= len(s)-1 || strings.LastIndexByte(s, '@') != at {
		return false
	}
	domain := s[at+1:]
	dot := strings.IndexByte(domain, '.')
	return dot > 0 && dot < len(domain)-1
}

func isStrictSSNValue(s string) bool {
	if len(s) != 11 || s[3] != '-' || s[6] != '-' {
		return false
	}
	for i := 0; i < 11; i++ {
		if i == 3 || i == 6 {
			continue
		}
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isStrictFormattedPhoneValue(s string) bool {
	if len(s) < 8 || len(s) > 25 {
		return false
	}
	// Reject ISO dates (YYYY-MM-DD), SSNs (DDD-DD-DDDD), and IPv4 addresses.
	if len(s) == 10 && s[4] == '-' && s[7] == '-' {
		return false
	}
	if isStrictSSNValue(s) || net.ParseIP(s) != nil {
		return false
	}
	digits := 0
	nonDotSep := 0
	dots := 0
	for i := 0; i < len(s); i++ {
		b := s[i]
		switch {
		case b >= '0' && b <= '9':
			digits++
		case b == '+':
			if i != 0 {
				return false
			}
			nonDotSep++
		case b == '-' || b == ' ' || b == '(' || b == ')':
			nonDotSep++
		case b == '.':
			dots++
		default:
			return false
		}
	}
	if digits < 7 || digits > 15 {
		return false
	}
	// Require explicit phone formatting (never match plain integer IDs like
	// "9876543210" or plain decimal numbers like "123456.78").
	return nonDotSep > 0 || dots >= 2
}

func isStrictFormattedCardValue(s string) bool {
	if len(s) < 15 || len(s) > 25 {
		return false
	}
	digits := 0
	seps := 0
	for i := 0; i < len(s); i++ {
		b := s[i]
		switch {
		case b >= '0' && b <= '9':
			digits++
		case b == '-' || b == ' ':
			seps++
		default:
			return false
		}
	}
	return digits >= 13 && digits <= 19 && seps >= 2
}

func isStrictIBANValue(s string) bool {
	if len(s) < 15 || len(s) > 34 {
		return false
	}
	if s[0] < 'A' || s[0] > 'Z' || s[1] < 'A' || s[1] > 'Z' {
		return false
	}
	if s[2] < '0' || s[2] > '9' || s[3] < '0' || s[3] > '9' {
		return false
	}
	for i := 4; i < len(s); i++ {
		b := s[i]
		if (b < '0' || b > '9') && (b < 'A' || b > 'Z') {
			return false
		}
	}
	return true
}

func mockKindPrefix(mockKind models.Kind) string {
	k := strings.ToLower(strings.TrimSpace(string(mockKind)))
	if k == "" {
		return ""
	}
	return k + "."
}

var maskedFieldPathStaticPrefixes = []string{
	"request.body.", "request.url.", "request.query.", "request.header.", "request.form.",
	"response.body.", "response.header.", "body.",
	"payloaddata.", "messagebody.",
	"http.", "http2.", "grpc.", "generic.",
	"mysql.", "mongo.", "postgres.", "postgresv2.", "postgresv3.",
	"redis.", "kafka.", "pulsar.", "sqs.",
	"memcached.", "couchbase.", "aerospike.", "zk.", "zookeeper.",
	"hbase.", "dns.",
}

var maskedEnvelopeWrapperPrefixes = []string{
	"payloaddata.",
	"messagebody.",
	"body.",
}

// stripKafkaProduceEnvelope strips the fixed Kafka Produce record-batch wrapper
// ("topics[N].partitions[N].recordbatches[N].records[N].{value,key,headers[N].value}.")
// while preserving exact positional digits in any inner field path after it.
func stripKafkaProduceEnvelope(norm string) string {
	if !strings.HasPrefix(norm, "topics.") && !strings.HasPrefix(norm, "topics[]") {
		return norm
	}
	segs := strings.Split(norm, ".")
	i := 0
	matchStep := func(name string) bool {
		if i >= len(segs) {
			return false
		}
		if segs[i] == name+"[]" {
			i++
			return true
		}
		if segs[i] != name {
			return false
		}
		i++
		if i < len(segs) && isAllDigits(segs[i]) {
			i++
		}
		return true
	}
	if !matchStep("topics") || !matchStep("partitions") || !matchStep("recordbatches") || !matchStep("records") {
		return norm
	}
	if i >= len(segs) {
		return norm
	}
	if segs[i] == "value" || segs[i] == "key" {
		i++
	} else if matchStep("headers") && i < len(segs) && segs[i] == "value" {
		i++
	} else {
		return norm
	}
	if i >= len(segs) {
		return norm
	}
	return strings.Join(segs[i:], ".")
}

// collapseArrayDigits collapses mid-path numeric segments ("docs.msgs.0.q.name"
// -> "docs.msgs[].q.name") ONLY when matching against a keployPIIFields entry
// where the recorder itself wrote "[]" (or a named bare leaf).
func collapseArrayDigits(norm string) string {
	if norm == "" {
		return ""
	}
	segs := strings.Split(norm, ".")
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		if s == "" {
			continue
		}
		if isAllDigits(s) && len(out) > 0 {
			if !strings.HasSuffix(out[len(out)-1], "[]") {
				out[len(out)-1] += "[]"
			}
			continue
		}
		out = append(out, s)
	}
	return strings.Join(out, ".")
}

// normalizeMaskedFieldPath canonicalizes dotted/bracketed field paths while
// preserving concrete numeric positions ("key.seg.1", "parameters.1.value",
// "args.1", "grpc.body.2") and keeping literal "[]" where written by the
// recorder.
func normalizeMaskedFieldPath(p string) string {
	return normalizeMaskedFieldPathForKind(p, "")
}

func normalizeMaskedFieldPathForKind(p string, mockKind models.Kind) string {
	p = strings.ToLower(strings.TrimSpace(p))
	kindPref := mockKindPrefix(mockKind)
	for {
		trimmed := p
		if kindPref != "" {
			trimmed = strings.TrimPrefix(trimmed, kindPref)
		}
		for _, prefix := range maskedFieldPathStaticPrefixes {
			trimmed = strings.TrimPrefix(trimmed, prefix)
		}
		if trimmed == p {
			break
		}
		p = trimmed
	}
	// Strip BSON extended-JSON scalar wrapper suffixes (".$numberint", ".$oid", etc.).
	for {
		trimmed := p
		for _, w := range []string{".$numberint", ".$numberlong", ".$numberdouble", ".$numberdecimal", ".$date", ".$oid"} {
			trimmed = strings.TrimSuffix(trimmed, w)
		}
		if trimmed == p {
			break
		}
		p = trimmed
	}
	if p == "" {
		return ""
	}
	// Canonicalize bracketed concrete indices ("items[3]" -> "items", "3")
	// while keeping literal "[]" ("items[]") untouched and preserving concrete
	// positional digits ("key.seg.1", "parameters.1.value", "grpc.body.2").
	segs := strings.Split(p, ".")
	out := make([]string, 0, len(segs))
	allDigitPath := true
	for _, s := range segs {
		if s == "" {
			continue
		}
		if lb := strings.IndexByte(s, '['); lb > 0 && strings.HasSuffix(s, "]") {
			inner := s[lb+1 : len(s)-1]
			if inner != "" && isAllDigits(inner) {
				out = append(out, s[:lb], inner)
				allDigitPath = false
				continue
			}
		}
		if !isAllDigits(s) {
			allDigitPath = false
		}
		out = append(out, s)
	}
	// Strip a leading numeric JSON array index ("0.email" -> "email") without
	// touching pure-digit protobuf wire-tag paths ("2", "2.3").
	if !allDigitPath && len(out) > 1 && isAllDigits(out[0]) {
		out = out[1:]
	}
	norm := strings.Join(out, ".")
	// Strip protocol record-envelope wrappers (Kafka recordBatches, Pulsar
	// payloadData, SQS MessageBody).
	for {
		trimmed := stripKafkaProduceEnvelope(norm)
		if kindPref != "" {
			trimmed = strings.TrimPrefix(trimmed, kindPref)
		}
		for _, wrapper := range maskedEnvelopeWrapperPrefixes {
			trimmed = strings.TrimPrefix(trimmed, wrapper)
		}
		if trimmed == norm {
			break
		}
		norm = trimmed
	}
	return norm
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

// knownDomainTLDs limits TLD-equality enforcement on non-email strings to real
// top-level domain suffixes so dotted non-domain fakes (e.g. "zhjpl.lsgdmd" vs
// "priya.sharma") are not falsely rejected while domain fakes ("jhmjmi.io" vs
// "keploy.co") still refuse mismatched TLDs.
var knownDomainTLDs = map[string]bool{
	"io": true, "com": true, "org": true, "net": true, "dev": true,
	"app": true, "ai": true, "co": true, "in": true, "us": true,
	"uk": true, "de": true, "eu": true, "edu": true, "gov": true,
	"cloud": true, "tech": true, "xyz": true, "me": true, "tv": true,
	"gg": true, "sh": true, "ca": true, "au": true, "fr": true,
	"jp": true, "sg": true, "nl": true, "se": true, "ch": true,
	"info": true, "biz": true, "site": true, "online": true, "local": true,
}

// SameMaskedForm checks whether liveVal has the exact byte length, character-
// class skeleton, separator positions, and preserved domain TLD suffix of a
// length- and format-preserving masked value recordedVal.
func SameMaskedForm(recordedVal, liveVal string) bool {
	return SameMaskedFormForKind("", recordedVal, liveVal)
}

// SameMaskedFormForKind applies SameMaskedForm with kind-aware domain rules:
// for emails ("email"), the full @domain suffix must match case-insensitively
// (matching Keploy's PII email faker which preserves the full domain).
func SameMaskedFormForKind(kind, recordedVal, liveVal string) bool {
	if strings.EqualFold(kind, "oid") {
		return isHex24(recordedVal) && isHex24(liveVal)
	}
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
	if strings.EqualFold(kind, "email") {
		if at := strings.LastIndexByte(recordedVal, '@'); at > 0 && at < len(recordedVal)-1 {
			return strings.EqualFold(recordedVal[at+1:], liveVal[at+1:])
		}
	}
	// If recordedVal ends with a known domain TLD suffix (".io", ".com", etc.),
	// require the exact same TLD suffix (case-insensitive) on liveVal so
	// "jhmjmi.io" matches "keploy.io" and refuses "keploy.co", while dotted
	// non-domain values like "zhjpl.lsgdmd" vs "priya.sharma" still match.
	if dot := strings.LastIndexByte(recordedVal, '.'); dot > 0 && dot < len(recordedVal)-1 {
		recTLD := strings.ToLower(recordedVal[dot+1:])
		if knownDomainTLDs[recTLD] {
			if strings.ToLower(liveVal[dot+1:]) != recTLD {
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
