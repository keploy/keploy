package dynamicval

import (
	"crypto/sha256"
	"encoding/binary"
)

// RepeatRequestHash returns a 128-bit digest of raw request bytes for
// deduplicating byte-identical requests in RepeatValueTracker.
func RepeatRequestHash(data []byte) (hi, lo uint64) {
	sum := sha256.Sum256(data)
	return binary.BigEndian.Uint64(sum[0:8]), binary.BigEndian.Uint64(sum[8:16])
}

// DefaultRepeatValueMaxDistinct caps how many distinct keys RepeatValueTracker
// retains in memory while scanning recordings of a single write shape.
// 65,536 covers 30k-recording shapes without overflow while bounding worst-case
// build-time scratch memory.
const DefaultRepeatValueMaxDistinct = 65536

// RepeatValueKind classifies a write-shape field or slot from the values
// observed across all recordings of that shape.
type RepeatValueKind uint8

const (
	// RepeatValueUnclassified means no recorded values were observed for the
	// slot, so the repeat-value rule does not apply.
	RepeatValueUnclassified RepeatValueKind = iota

	// RepeatValueAnswerHasData means the shape's recorded answers carry data
	// rather than bare receipts. The app-made-per-start rule never confirms a
	// new live value when the answer carries data.
	RepeatValueAnswerHasData

	// RepeatValueAppMadePerStart means all recorded values belong to the
	// bare-receipt app-made identifier format list (IsAppMadePerStartValue) and
	// either only one distinct value appeared across all recordings (even once,
	// such as a single startup registration) OR every distinct recorded value
	// occurred at least twice across recordings (zero singletons: for example,
	// a repeating boot ID, two or more pods, or a restart during recording). A
	// new live value of an admitted app-made format may be confirmed where
	// bare-receipt write rules confirm.
	RepeatValueAppMadePerStart

	// RepeatValueCustomerRef means all recorded values belong to the app-made
	// identifier format list, multiple distinct values appeared across
	// recordings, at least one repeated across recordings, and at least one
	// other occurred only once (a singleton). The slot holds a
	// customer/reference value and a never-recorded live value must be refused.
	RepeatValueCustomerRef

	// RepeatValueAllDistinct means all recorded values belong to the app-made
	// identifier format list, multiple distinct values appeared across
	// recordings, and none of them repeated (every recording carried a
	// different value). The repeat-value guard does not refuse; callers fall
	// through to their existing per-call new-value write rules.
	RepeatValueAllDistinct

	// RepeatValueNonAppFormat means at least one recorded value is an ordinary
	// number, ordinary word, business value, or other format not on the
	// bare-receipt app-made identifier list (write_admit.go). Regardless of how
	// often it repeats, it never confirms via the repeat-value rule and returns
	// RepeatValueActionAsBefore.
	RepeatValueNonAppFormat
)

// String returns a short ASCII name for k.
func (k RepeatValueKind) String() string {
	switch k {
	case RepeatValueUnclassified:
		return "unclassified"
	case RepeatValueAnswerHasData:
		return "answer_has_data"
	case RepeatValueAppMadePerStart:
		return "app_made_per_start"
	case RepeatValueCustomerRef:
		return "customer_ref"
	case RepeatValueAllDistinct:
		return "all_distinct"
	case RepeatValueNonAppFormat:
		return "non_app_format"
	default:
		return "unknown"
	}
}

// RepeatValueAction is the replay decision for a live value against a
// write-shape slot's recorded value distribution.
type RepeatValueAction uint8

const (
	// RepeatValueActionAsBefore means the repeat-value rule does not intervene
	// for this differing/unclassified place (for example, an ordinary number or
	// business word, an all-distinct place with a new live value, a
	// data-bearing answer, an incomplete key set, or an unclassified slot).
	// Callers continue with their existing matching and bare-receipt write
	// rules.
	RepeatValueActionAsBefore RepeatValueAction = iota

	// RepeatValueActionConfirmAppMade means the bare-receipt slot carried
	// admitted app-made identifier format values (recorded and live) with only
	// one distinct value across all recordings (even once) or every distinct
	// recorded value occurring at least twice, so the new live value is
	// app-made per start and may be confirmed where bare-receipt write rules
	// confirm.
	RepeatValueActionConfirmAppMade

	// RepeatValueActionRefuse means the live value was never recorded at a
	// customer/reference slot (mixed repeating + singleton values) and must be
	// refused.
	RepeatValueActionRefuse

	// RepeatValueActionRecorded means the live value was already recorded at
	// this slot. It behaves as today on its own and does not count against
	// confirming other differing app-made places in CombineRepeatValueActions.
	RepeatValueActionRecorded
)

// String returns a short ASCII name for a.
func (a RepeatValueAction) String() string {
	switch a {
	case RepeatValueActionAsBefore:
		return "as_before"
	case RepeatValueActionConfirmAppMade:
		return "confirm_app_made"
	case RepeatValueActionRefuse:
		return "refuse"
	case RepeatValueActionRecorded:
		return "recorded"
	default:
		return "unknown"
	}
}

// IsAppMadePerStartValue reports whether val at field belongs to the
// bare-receipt app-made identifier format list (write_admit.go):
//   - Non-deterministic UUID (standard 36-char or 32-char dashless)
//   - ULID, ObjectID, or KSUID
//   - High-entropy mixed-hex identifier (16..128 hex chars, >=4 distinct hex digits)
//   - Host/container/pod owner shape on a known distributed lock-owner field
//     (e.g. locked_by, holder_identity, shedlock.owner, leases.spec.owner)
//
// Ordinary numbers (such as "1001" or "50"), ordinary words or business values
// (such as "active", "pending", or "order-42"), deterministic UUID v3/v5,
// IBANs, secrets, and denied digest fields return false.
func IsAppMadePerStartValue(field, val string) bool {
	if val == "" || len(val) > MaxJWTLen {
		return false
	}
	if isBareReceiptWriteSecretField(field) || IsDeniedDigestFieldName(field) {
		return false
	}
	if isValidIBAN(val) {
		return false
	}
	if (isAnyUUIDSyntax(val) && !IsUUID(val)) || isDeterministicUUIDNoDash(val) {
		return false
	}
	if IsUUID(val) || IsUUIDNoDash(val) || IsULID(val) || IsObjectID(val) || IsKSUID(val) {
		return true
	}
	if len(val) >= 16 && len(val) <= 128 && isMixedHex(val) && hasEnoughHexDistinct(val, 4) {
		return true
	}
	if field != "" && isKnownLockOwnerField(field) && isLockOwnerHostOrContainerShape(val) {
		return true
	}
	return false
}

// ClassifyRepeatValueSummary classifies a write-shape slot from its
// cross-recording value distribution of format-verified app-made identifier
// values:
//   - totalRecordings: number of recordings of the shape that carried a value
//     in this slot.
//   - distinctValues: number of distinct values seen across those recordings.
//   - repeatedDistinct: number of distinct values that appeared in at least
//     two recordings (so distinctValues - repeatedDistinct is the number of
//     values that appeared only once).
//   - answerHasData: true when the shape's recorded answers carry data rather
//     than bare receipts.
//
// Callers using this count-only entry point must pre-filter values with
// IsAppMadePerStartValue so ordinary numbers and business values never enter
// this rule.
//
// Rule (bare receipts only; answerHasData == true never confirms):
//   - Only ONE distinct value across all recordings (even if recorded just
//     once) OR every distinct value occurs at least twice (repeatedDistinct >=
//     distinctValues, zero singletons): RepeatValueAppMadePerStart (confirm).
//   - Multiple distinct values where none repeats (repeatedDistinct == 0):
//     RepeatValueAllDistinct (as before).
//   - Multiple distinct values where at least one repeats AND at least one
//     occurs only once: RepeatValueCustomerRef (refuse never-recorded live
//     values).
func ClassifyRepeatValueSummary(totalRecordings, distinctValues, repeatedDistinct int, answerHasData bool) RepeatValueKind {
	if answerHasData {
		return RepeatValueAnswerHasData
	}
	if totalRecordings <= 0 || distinctValues <= 0 {
		return RepeatValueUnclassified
	}
	if distinctValues == 1 || repeatedDistinct >= distinctValues {
		return RepeatValueAppMadePerStart
	}
	if repeatedDistinct <= 0 {
		return RepeatValueAllDistinct
	}
	return RepeatValueCustomerRef
}

// DecideRepeatValueFromKind maps a slot's RepeatValueKind and whether the live
// value appeared in the shape's recordings to a RepeatValueAction.
//
// An answer with data (RepeatValueAnswerHasData) or a non-app format
// (RepeatValueNonAppFormat) is never confirmed via this rule and returns
// RepeatValueActionAsBefore so existing read/write matching continues
// unchanged.
func DecideRepeatValueFromKind(kind RepeatValueKind, liveInRecorded bool) RepeatValueAction {
	if kind == RepeatValueAnswerHasData || kind == RepeatValueNonAppFormat {
		return RepeatValueActionAsBefore
	}
	if liveInRecorded {
		return RepeatValueActionRecorded
	}
	switch kind {
	case RepeatValueAppMadePerStart:
		return RepeatValueActionConfirmAppMade
	case RepeatValueCustomerRef:
		return RepeatValueActionRefuse
	default:
		return RepeatValueActionAsBefore
	}
}

// CombineRepeatValueActions combines per-slot RepeatValueAction results for a
// single multi-field write.
//
// Precedence:
//  1. Any RepeatValueActionRefuse refuses the write.
//  2. Otherwise, RepeatValueActionConfirmAppMade is returned ONLY when at least
//     one place is RepeatValueActionConfirmAppMade AND no differing place is
//     RepeatValueActionAsBefore (a place whose live value was already recorded,
//     RepeatValueActionRecorded, does not count against confirming).
//  3. Otherwise, RepeatValueActionAsBefore (for example, a new pod ID beside a
//     new unrecorded order ID, business value, request ID, or timestamp stays
//     AsBefore).
//
// Caller contract on combined RepeatValueActionAsBefore: keep every slot whose
// individual action is RepeatValueActionConfirmAppMade as satisfied, and run
// existing bare-receipt write rules only on the remaining slots whose action
// is RepeatValueActionAsBefore. For example, on a heartbeat carrying a 12-hex
// container ID on a lock-owner field (ConfirmAppMade) and a clock timestamp
// (AsBefore), the container ID stays confirmed and only the timestamp runs the
// existing write admit rule; on a business write carrying a differing amount
// or customer number alongside a pod ID, the differing business slot keeps the
// whole call AsBefore.
func CombineRepeatValueActions(actions ...RepeatValueAction) RepeatValueAction {
	hasConfirm := false
	hasAsBefore := false
	for _, a := range actions {
		switch a {
		case RepeatValueActionRefuse:
			return RepeatValueActionRefuse
		case RepeatValueActionConfirmAppMade:
			hasConfirm = true
		case RepeatValueActionAsBefore:
			hasAsBefore = true
		case RepeatValueActionRecorded:
			// Already-recorded slot value does not count against confirming.
		}
	}
	if hasConfirm && !hasAsBefore {
		return RepeatValueActionConfirmAppMade
	}
	return RepeatValueActionAsBefore
}

// ClassifyRepeatValues classifies a write-shape slot from the slice of values
// recorded across all recordings of the shape (one element per recording) with
// no field-name context.
func ClassifyRepeatValues(recorded []string, answerHasData bool) RepeatValueKind {
	return ClassifyRepeatValuesForField("", recorded, answerHasData)
}

// ClassifyRepeatValuesForField is like ClassifyRepeatValues and supplies field
// so lock-owner field formats (such as locked_by) are recognized via
// IsAppMadePerStartValue.
func ClassifyRepeatValuesForField(field string, recorded []string, answerHasData bool) RepeatValueKind {
	kind, _ := classifyRepeatValuesWithKnown(field, recorded, "", false, answerHasData)
	return kind
}

// DecideRepeatValue classifies a write-shape slot from recorded (one element
// per recording) and returns the replay action for live with no field-name
// context.
func DecideRepeatValue(recorded []string, live string, answerHasData bool) RepeatValueAction {
	return DecideRepeatValueForField("", recorded, live, answerHasData)
}

// DecideRepeatValueForField is like DecideRepeatValue and supplies field so
// lock-owner field formats are recognized via IsAppMadePerStartValue. Both
// recorded and live values must satisfy IsAppMadePerStartValue for
// RepeatValueActionConfirmAppMade.
func DecideRepeatValueForField(field string, recorded []string, live string, answerHasData bool) RepeatValueAction {
	kind, liveKnown := classifyRepeatValuesWithKnown(field, recorded, live, true, answerHasData)
	if kind == RepeatValueAppMadePerStart && !liveKnown && !IsAppMadePerStartValue(field, live) {
		return RepeatValueActionAsBefore
	}
	return DecideRepeatValueFromKind(kind, liveKnown)
}

func classifyRepeatValuesWithKnown(field string, recorded []string, live string, checkLive bool, answerHasData bool) (RepeatValueKind, bool) {
	if answerHasData {
		return RepeatValueAnswerHasData, false
	}
	n := len(recorded)
	if n == 0 {
		return RepeatValueUnclassified, false
	}
	// Format decides first: if any recorded value is not on the bare-receipt
	// app-made identifier format list, this slot is RepeatValueNonAppFormat
	// (AsBefore), however often it repeats.
	first := recorded[0]
	if !IsAppMadePerStartValue(field, first) {
		return RepeatValueNonAppFormat, false
	}
	// Fast path for the common single-value case (zero heap allocations).
	liveKnown := checkLive && first == live
	allSame := true
	for i := 1; i < n; i++ {
		v := recorded[i]
		if checkLive && v == live {
			liveKnown = true
		}
		if v != first {
			allSame = false
			break
		}
	}
	if allSame {
		repeated := 0
		if n >= 2 {
			repeated = 1
		}
		return ClassifyRepeatValueSummary(n, 1, repeated, false), liveKnown
	}

	counts := make(map[string]uint8, min(n, 64))
	repeated := 0
	for _, v := range recorded {
		if !IsAppMadePerStartValue(field, v) {
			return RepeatValueNonAppFormat, false
		}
		if checkLive && v == live {
			liveKnown = true
		}
		switch counts[v] {
		case 0:
			counts[v] = 1
		case 1:
			counts[v] = 2
			repeated++
		}
	}
	return ClassifyRepeatValueSummary(n, len(counts), repeated, false), liveKnown
}

type repeatValueKey struct {
	hi uint64
	lo uint64
}

func repeatValueStringKey(s string) repeatValueKey {
	const (
		fnvOffset64 uint64 = 14695981039346656037
		fnvPrime64  uint64 = 1099511628211
		altOffset64 uint64 = 0x9e3779b97f4a7c15
	)
	hi := fnvOffset64
	lo := altOffset64 ^ uint64(len(s))
	for i := 0; i < len(s); i++ {
		hi ^= uint64(s[i])
		hi *= fnvPrime64
		lo ^= uint64(s[len(s)-1-i])
		lo *= fnvPrime64
	}
	return repeatValueKey{hi: hi, lo: lo}
}

func repeatValueHashKey(h uint64) repeatValueKey {
	return repeatValueKey{hi: h}
}

// RepeatValueTracker streams slot values across all recordings of a write shape
// without retaining raw strings in memory. The zero value is ready to use with
// DefaultRepeatValueMaxDistinct and performs zero heap allocations when all
// recordings carry a single scalar value.
//
// String methods (Observe / ObserveRecording) enforce IsAppMadePerStartValue
// automatically. Callers using pre-hashed methods (ObserveHash /
// ObserveRecordingHashes) must pre-filter recorded and live values with
// IsAppMadePerStartValue. A tracker instance must use either the string
// methods or the hash methods consistently.
type RepeatValueTracker struct {
	field            string
	maxDistinct      int
	totalRecordings  int
	distinctValues   int
	repeatedDistinct int
	hasFirst         bool
	firstKey         repeatValueKey
	firstCount       uint8
	overflow         bool
	sawNonAppFormat  bool
	counts           map[repeatValueKey]uint8
	hasFirstReqHash  bool
	firstReqKey      repeatValueKey
	seenReqKeys      map[repeatValueKey]struct{}
}

// NewRepeatValueTracker returns a tracker with distinct-key tracking capped at
// maxDistinct (defaulting to DefaultRepeatValueMaxDistinct when <= 0).
func NewRepeatValueTracker(maxDistinct int) *RepeatValueTracker {
	return NewRepeatValueTrackerForField("", maxDistinct)
}

// NewRepeatValueTrackerForField returns a tracker scoped to field (for
// lock-owner field format checks) with distinct-key tracking capped at
// maxDistinct (defaulting to DefaultRepeatValueMaxDistinct when <= 0).
func NewRepeatValueTrackerForField(field string, maxDistinct int) *RepeatValueTracker {
	if maxDistinct <= 0 {
		maxDistinct = DefaultRepeatValueMaxDistinct
	}
	return &RepeatValueTracker{field: field, maxDistinct: maxDistinct}
}

func (t *RepeatValueTracker) limit() int {
	if t.maxDistinct <= 0 {
		return DefaultRepeatValueMaxDistinct
	}
	return t.maxDistinct
}

func (t *RepeatValueTracker) markRequestSeen(hi, lo uint64) bool {
	k := repeatValueKey{hi: hi, lo: lo}
	if !t.hasFirstReqHash {
		t.hasFirstReqHash = true
		t.firstReqKey = k
		return false
	}
	if t.seenReqKeys == nil {
		if k == t.firstReqKey {
			return true
		}
		if t.limit() < 2 {
			t.overflow = true
			return false
		}
		t.seenReqKeys = make(map[repeatValueKey]struct{}, 4)
		t.seenReqKeys[t.firstReqKey] = struct{}{}
		t.seenReqKeys[k] = struct{}{}
		return false
	}
	if _, dup := t.seenReqKeys[k]; dup {
		return true
	}
	if len(t.seenReqKeys) < t.limit() {
		t.seenReqKeys[k] = struct{}{}
		return false
	}
	t.overflow = true
	return false
}

// ObserveWithRequestHash is like Observe and counts byte-identical requests
// (identified by reqHi, reqLo from RepeatRequestHash) once in the statistic.
func (t *RepeatValueTracker) ObserveWithRequestHash(val string, reqHi, reqLo uint64) {
	if t.sawNonAppFormat {
		t.totalRecordings++
		return
	}
	if t.markRequestSeen(reqHi, reqLo) {
		return
	}
	t.Observe(val)
}

// ObserveHashWithRequestHash is like ObserveHash and counts byte-identical
// requests (identified by reqHi, reqLo from RepeatRequestHash) once.
func (t *RepeatValueTracker) ObserveHashWithRequestHash(h uint64, reqHi, reqLo uint64) {
	if t.markRequestSeen(reqHi, reqLo) {
		return
	}
	t.ObserveHash(h)
}

// ObserveRecordingWithRequestHash is like ObserveRecording and counts
// byte-identical requests once in the statistic.
func (t *RepeatValueTracker) ObserveRecordingWithRequestHash(reqHi, reqLo uint64, vals ...string) {
	if len(vals) == 0 {
		return
	}
	if t.sawNonAppFormat {
		t.totalRecordings++
		return
	}
	if t.markRequestSeen(reqHi, reqLo) {
		return
	}
	t.ObserveRecording(vals...)
}

// ObserveRecordingHashesWithRequestHash is like ObserveRecordingHashes and
// counts byte-identical requests once in the statistic.
func (t *RepeatValueTracker) ObserveRecordingHashesWithRequestHash(reqHi, reqLo uint64, hashes ...uint64) {
	if len(hashes) == 0 {
		return
	}
	if t.markRequestSeen(reqHi, reqLo) {
		return
	}
	t.ObserveRecordingHashes(hashes...)
}

// Observe records a single scalar value from one recording of the shape.
func (t *RepeatValueTracker) Observe(val string) {
	t.totalRecordings++
	if t.sawNonAppFormat {
		return
	}
	if !IsAppMadePerStartValue(t.field, val) {
		t.sawNonAppFormat = true
		t.counts = nil
		t.seenReqKeys = nil
		return
	}
	t.observeKey(repeatValueStringKey(val))
}

// ObserveHash records a single pre-hashed scalar value from one recording of
// the shape. Callers must pre-filter values with IsAppMadePerStartValue.
func (t *RepeatValueTracker) ObserveHash(h uint64) {
	t.totalRecordings++
	t.observeKey(repeatValueHashKey(h))
}

// ObserveRecording records a list of values from a single recording of the
// shape, deduplicating values that appear multiple times inside the same
// recording so only cross-recording repetition counts. An empty call is a
// no-op.
func (t *RepeatValueTracker) ObserveRecording(vals ...string) {
	if len(vals) == 0 {
		return
	}
	if len(vals) == 1 {
		t.Observe(vals[0])
		return
	}
	t.totalRecordings++
	if t.sawNonAppFormat {
		return
	}
	if len(vals) <= 8 {
		var seen [8]repeatValueKey
		n := 0
		for _, v := range vals {
			if !IsAppMadePerStartValue(t.field, v) {
				t.sawNonAppFormat = true
				t.counts = nil
				t.seenReqKeys = nil
				return
			}
			k := repeatValueStringKey(v)
			dup := false
			for i := 0; i < n; i++ {
				if seen[i] == k {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			seen[n] = k
			n++
			t.observeKey(k)
		}
		return
	}
	seen := make(map[repeatValueKey]struct{}, len(vals))
	for _, v := range vals {
		if !IsAppMadePerStartValue(t.field, v) {
			t.sawNonAppFormat = true
			t.counts = nil
			t.seenReqKeys = nil
			return
		}
		k := repeatValueStringKey(v)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		t.observeKey(k)
	}
}

// ObserveRecordingHashes is the pre-hashed equivalent of ObserveRecording.
// Callers must pre-filter values with IsAppMadePerStartValue.
func (t *RepeatValueTracker) ObserveRecordingHashes(hashes ...uint64) {
	if len(hashes) == 0 {
		return
	}
	if len(hashes) == 1 {
		t.ObserveHash(hashes[0])
		return
	}
	t.totalRecordings++
	if len(hashes) <= 8 {
		var seen [8]repeatValueKey
		n := 0
		for _, h := range hashes {
			k := repeatValueHashKey(h)
			dup := false
			for i := 0; i < n; i++ {
				if seen[i] == k {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			seen[n] = k
			n++
			t.observeKey(k)
		}
		return
	}
	seen := make(map[repeatValueKey]struct{}, len(hashes))
	for _, h := range hashes {
		k := repeatValueHashKey(h)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		t.observeKey(k)
	}
}

func (t *RepeatValueTracker) observeKey(k repeatValueKey) {
	if !t.hasFirst {
		t.hasFirst = true
		t.firstKey = k
		t.firstCount = 1
		t.distinctValues = 1
		return
	}
	if t.counts == nil {
		if k == t.firstKey {
			if t.firstCount == 1 {
				t.firstCount = 2
				t.repeatedDistinct = 1
			}
			return
		}
		lim := t.limit()
		if lim < 2 {
			t.overflow = true
			t.distinctValues++
			return
		}
		t.counts = make(map[repeatValueKey]uint8, 4)
		t.counts[t.firstKey] = t.firstCount
		t.counts[k] = 1
		t.distinctValues = 2
		return
	}
	if c, exists := t.counts[k]; exists {
		if c == 1 {
			t.counts[k] = 2
			t.repeatedDistinct++
		}
		return
	}
	if len(t.counts) < t.limit() {
		t.counts[k] = 1
		t.distinctValues++
		return
	}
	t.overflow = true
	t.distinctValues++
}

// Classify returns the RepeatValueKind for all recordings observed so far
// without allocating a known-value snapshot.
func (t *RepeatValueTracker) Classify(answerHasData bool) RepeatValueKind {
	if t == nil {
		return ClassifyRepeatValueSummary(0, 0, 0, answerHasData)
	}
	if answerHasData {
		return RepeatValueAnswerHasData
	}
	if t.sawNonAppFormat {
		return RepeatValueNonAppFormat
	}
	return ClassifyRepeatValueSummary(t.totalRecordings, t.distinctValues, t.repeatedDistinct, false)
}

// Summary freezes the tracker's current classification into an immutable
// RepeatValueSummary safe for concurrent read-only replay queries. Scratch maps
// for data-bearing, non-app-format, or unclassified shapes are not retained.
func (t *RepeatValueTracker) Summary(answerHasData bool) RepeatValueSummary {
	if t == nil {
		return RepeatValueSummary{
			Kind: ClassifyRepeatValueSummary(0, 0, 0, answerHasData),
		}
	}
	kind := t.Classify(answerHasData)
	s := RepeatValueSummary{
		Kind:               kind,
		TotalRecordings:    t.totalRecordings,
		DistinctValues:     t.distinctValues,
		RepeatedDistinct:   t.repeatedDistinct,
		KnownSetIncomplete: t.overflow,
		field:              t.field,
	}
	if !t.hasFirst || kind == RepeatValueAnswerHasData || kind == RepeatValueNonAppFormat || kind == RepeatValueUnclassified {
		if t.counts != nil {
			s.KnownSetIncomplete = true
		}
		return s
	}
	if t.counts == nil {
		s.hasKnownFirst = true
		s.knownFirst = t.firstKey
		return s
	}
	known := make(map[repeatValueKey]struct{}, len(t.counts))
	for k := range t.counts {
		known[k] = struct{}{}
	}
	s.knownSet = known
	return s
}

// RepeatValueSummary is an immutable, concurrency-safe snapshot produced by
// RepeatValueTracker.Summary.
type RepeatValueSummary struct {
	Kind               RepeatValueKind
	TotalRecordings    int
	DistinctValues     int
	RepeatedDistinct   int
	KnownSetIncomplete bool

	field         string
	hasKnownFirst bool
	knownFirst    repeatValueKey
	knownSet      map[repeatValueKey]struct{}
}

// Known reports whether live appeared in the retained recorded keys, and
// whether the answer is authoritative (complete == true). When known is true,
// the value was definitely recorded even if KnownSetIncomplete is true.
func (s RepeatValueSummary) Known(live string) (known bool, complete bool) {
	return s.knownKey(repeatValueStringKey(live))
}

// KnownHash is the pre-hashed equivalent of Known.
func (s RepeatValueSummary) KnownHash(h uint64) (known bool, complete bool) {
	return s.knownKey(repeatValueHashKey(h))
}

func (s RepeatValueSummary) knownKey(k repeatValueKey) (known bool, complete bool) {
	if s.hasKnownFirst {
		if k == s.knownFirst {
			return true, true
		}
		return false, !s.KnownSetIncomplete
	}
	if s.knownSet != nil {
		if _, ok := s.knownSet[k]; ok {
			return true, true
		}
		return false, !s.KnownSetIncomplete
	}
	return false, !s.KnownSetIncomplete && s.TotalRecordings == 0
}

// DecideLiveKnown returns the replay action when the caller already determined
// whether the live value exists in the shape's recorded set (for example, via a
// protocol-level recorded-value index).
func (s RepeatValueSummary) DecideLiveKnown(liveInRecorded bool) RepeatValueAction {
	return DecideRepeatValueFromKind(s.Kind, liveInRecorded)
}

// DecideLive returns the replay action for live using the summary's retained
// recorded keys. When live is not in the retained set and the recorded key set
// is incomplete (cap overflow), it returns RepeatValueActionAsBefore so an
// incomplete list never refuses a value recorded past the cap; callers with a
// full disk/index lookup may check KnownSetIncomplete and call DecideLiveKnown
// instead. When Kind is RepeatValueAppMadePerStart and live is not recorded,
// live must also satisfy IsAppMadePerStartValue to confirm.
func (s RepeatValueSummary) DecideLive(live string) RepeatValueAction {
	if s.Kind == RepeatValueAnswerHasData || s.Kind == RepeatValueNonAppFormat || s.Kind == RepeatValueUnclassified {
		return RepeatValueActionAsBefore
	}
	known, complete := s.Known(live)
	if !known && !complete {
		return RepeatValueActionAsBefore
	}
	if s.Kind == RepeatValueAppMadePerStart && !known && !IsAppMadePerStartValue(s.field, live) {
		return RepeatValueActionAsBefore
	}
	return DecideRepeatValueFromKind(s.Kind, known)
}

// DecideLiveHash is the pre-hashed equivalent of DecideLive. Callers must
// pre-filter live values with IsAppMadePerStartValue.
func (s RepeatValueSummary) DecideLiveHash(h uint64) RepeatValueAction {
	if s.Kind == RepeatValueAnswerHasData || s.Kind == RepeatValueNonAppFormat || s.Kind == RepeatValueUnclassified {
		return RepeatValueActionAsBefore
	}
	known, complete := s.KnownHash(h)
	if !known && !complete {
		return RepeatValueActionAsBefore
	}
	return DecideRepeatValueFromKind(s.Kind, known)
}
