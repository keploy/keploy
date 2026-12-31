package integrations

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// FilterOutsideFieldOwners implements the shared Fits owner rule for
// outside-of-test and open-test changed-call matching across all protocol
// parsers.
//
// Precondition (parser-fit scope):
// Callers MUST pass only candidate recordings that ALREADY fit the live call
// under the parser's own matching rules. A recording that does not fit by the
// parser's rules (for example, another route/table/collection or a rejected
// worker name) must not be passed in and therefore can never claim ownership
// of any field.
//
// Wiring:
//
//	Fits(c) = parserFits(c) && (!decided || fits[i])
//
// Two-tier owner rule (no Pass 2):
//  1. STRONG fields: live value is a UUID (36-char 8-4-4-4-12 hex), 16 raw
//     binary bytes (len == 16 with at least one non-printable/non-ASCII byte),
//     or at least 16 hex digits (optional 0x prefix, all ASCII hex with at
//     least one a-f/A-F letter or 0x prefix so decimal numbers stay weak).
//     An equal strong value is proof: owners are ALL parser-fit candidates of
//     the shape (used, unused, every pause), and any candidate carrying a
//     different value (or omitting the path) does not fit. If two strong
//     owners contradict each other (zero survivors), the filter abstains
//     (decided=false, all fits true).
//  2. WEAK fields: numbers, plain words, short hex (< 16 hex digits), or
//     other non-strong values. Weak fields only ORDER: both owners and
//     excluded candidates are considered strictly among candidates that
//     survived STRONG and are currently servable (servable(c) == true: unused
//     and in the present pause, or inside a test the recordings the shared
//     function could serve now). If two weak owners contradict each other
//     (zero servable survivors), weak fields say nothing and STRONG's result
//     stands unchanged. A weak field never leaves a call without an unused
//     servable recording it would have had without the filter.
//
// Exempt fields (exempt(path) == true -- moved times, marked/noise fields,
// receipts) and fields in which no eligible owner equals the live call never
// exclude any candidate.
//
// Performance and safety:
// valueAt(cand, path) is queried only for the live call's non-exempt paths and
// only when len(candidates) >= 2 (weak fields only when >= 2 strong-surviving
// servable candidates exist). Zero maps, zero locks, and zero store hooks.
//
// Returns (fits, decided):
//   - When decided is true, len(fits) == len(candidates), at least one entry
//     is true, and at least one candidate was excluded.
//   - When decided is false, len(fits) == len(candidates) with every entry
//     true (or nil when len(candidates) == 0); the caller continues unchanged.
func FilterOutsideFieldOwners[T any](
	candidates []T,
	valueAt func(cand T, path string) (string, bool),
	servable func(cand T) bool,
	liveFields map[string]string,
	exempt func(path string) bool,
) ([]bool, bool) {
	n := len(candidates)
	if n == 0 {
		return nil, false
	}
	if n == 1 || valueAt == nil || len(liveFields) == 0 {
		return allTrueSlice(n), false
	}

	var strong []outsideActiveField
	var weak []outsideActiveField
	for p, v := range liveFields {
		if exempt != nil && exempt(p) {
			continue
		}
		if isStrongOutsideFieldValue(v) {
			strong = append(strong, outsideActiveField{path: p, val: v})
		} else {
			weak = append(weak, outsideActiveField{path: p, val: v})
		}
	}
	if len(strong) == 0 && len(weak) == 0 {
		return allTrueSlice(n), false
	}

	fits := allTrueSlice(n)
	strongNarrowed := false

	// Phase 1: STRONG fields across ALL parser-fit candidates (used + unused,
	// every pause).
	if len(strong) > 0 {
		strongFits, kept, decided := evalOutsideOwnerTierAll(candidates, valueAt, strong)
		if kept == 0 {
			// Two strong owners contradicted each other -> not decided.
			return allTrueSlice(n), false
		}
		if decided {
			fits = strongFits
			strongNarrowed = true
		}
	}

	// Phase 2: WEAK fields ONLY among strong-surviving, currently servable
	// candidates (unused and in the present pause).
	if len(weak) > 0 {
		servableIdxs := make([]int, 0, n)
		for i := 0; i < n; i++ {
			if !fits[i] {
				continue
			}
			if servable == nil || servable(candidates[i]) {
				servableIdxs = append(servableIdxs, i)
			}
		}
		if len(servableIdxs) == n && !strongNarrowed {
			weakFits, weakKept, weakDecided := evalOutsideOwnerTierAll(candidates, valueAt, weak)
			if weakDecided && weakKept > 0 {
				return weakFits, true
			}
			return fits, false
		}
		if len(servableIdxs) >= 2 {
			weakFits, weakKept, weakDecided := evalOutsideOwnerTierSubset(candidates, servableIdxs, valueAt, weak)
			// Only apply weak narrowing when at least one servable candidate
			// survives and at least one servable candidate is excluded.
			if weakDecided && weakKept > 0 {
				for pos, idx := range servableIdxs {
					if !weakFits[pos] {
						fits[idx] = false
					}
				}
				return fits, true
			}
		}
	}

	if strongNarrowed {
		return fits, true
	}
	return fits, false
}

// FilterOutsideFieldOwnersForDB applies FilterOutsideFieldOwners with pause
// awareness from db. Strictly before the first test (app start, pause 0), a
// recording that exists only in a later pause (pause > 0) never excludes a
// start-phase recording (pause 0).
func FilterOutsideFieldOwnersForDB[T any](
	db MockMemDb,
	candidates []T,
	mockOf func(cand T) *models.Mock,
	valueAt func(cand T, path string) (string, bool),
	servable func(cand T) bool,
	liveFields map[string]string,
	exempt func(path string) bool,
) ([]bool, bool) {
	atAppStart := false
	var sched *models.WindowSchedule
	hasSched := false
	if db != nil && !inOpenTestForOutsideGuard(db) {
		var curPause int
		curPause, sched, hasSched = CurrentPauseIndex(db)
		if hasSched {
			atAppStart = curPause == 0
		} else {
			atAppStart = beforeFirstTestForOutside(db)
		}
	}
	if !atAppStart {
		return FilterOutsideFieldOwners(candidates, valueAt, servable, liveFields, exempt)
	}
	n := len(candidates)
	if n == 0 {
		return nil, false
	}
	if n == 1 || valueAt == nil || len(liveFields) == 0 {
		return allTrueSlice(n), false
	}

	var strong []outsideActiveField
	var weak []outsideActiveField
	for p, v := range liveFields {
		if exempt != nil && exempt(p) {
			continue
		}
		if isStrongOutsideFieldValue(v) {
			strong = append(strong, outsideActiveField{path: p, val: v})
		} else {
			weak = append(weak, outsideActiveField{path: p, val: v})
		}
	}
	if len(strong) == 0 && len(weak) == 0 {
		return allTrueSlice(n), false
	}

	fits := allTrueSlice(n)
	strongNarrowed := false
	if len(strong) > 0 {
		strongFits, kept, decided := evalOutsideOwnerTierAll(candidates, valueAt, strong)
		if kept == 0 {
			return allTrueSlice(n), false
		}
		if decided {
			hasStart := false
			keptStart := false
			if hasSched && mockOf != nil {
				for i := 0; i < n; i++ {
					mk := mockOf(candidates[i])
					if mk == nil {
						continue
					}
					if recPause, ok := RecordingPauseIndex(sched, mk); ok && recPause == 0 {
						hasStart = true
						if strongFits[i] {
							keptStart = true
							break
						}
					}
				}
			} else if servable != nil {
				for i := 0; i < n; i++ {
					if servable(candidates[i]) {
						hasStart = true
						if strongFits[i] {
							keptStart = true
							break
						}
					}
				}
			}
			if !hasStart || keptStart {
				fits = strongFits
				strongNarrowed = true
			}
		}
	}

	if len(weak) > 0 {
		servableIdxs := make([]int, 0, n)
		for i := 0; i < n; i++ {
			if !fits[i] {
				continue
			}
			if servable == nil || servable(candidates[i]) {
				servableIdxs = append(servableIdxs, i)
			}
		}
		if len(servableIdxs) == n && !strongNarrowed {
			weakFits, weakKept, weakDecided := evalOutsideOwnerTierAll(candidates, valueAt, weak)
			if weakDecided && weakKept > 0 {
				return weakFits, true
			}
			return fits, false
		}
		if len(servableIdxs) >= 2 {
			weakFits, weakKept, weakDecided := evalOutsideOwnerTierSubset(candidates, servableIdxs, valueAt, weak)
			if weakDecided && weakKept > 0 {
				for pos, idx := range servableIdxs {
					if !weakFits[pos] {
						fits[idx] = false
					}
				}
				return fits, true
			}
		}
	}

	if strongNarrowed {
		return fits, true
	}
	return fits, false
}

type outsideActiveField struct {
	path string
	val  string
}

// IsStrongOutsideFieldValue reports whether v is a strong identity value:
//   - a 36-char hyphenated UUID (8-4-4-4-12 ASCII hex),
//   - 16 raw binary bytes (len == 16 with at least one non-printable/non-ASCII byte), or
//   - at least 16 ASCII hex digits (optional 0x/0X prefix; requires at least
//     one hex letter a-f/A-F or an explicit 0x/0X prefix so plain decimal
//     numbers and timestamps stay weak).
func IsStrongOutsideFieldValue(v string) bool {
	return isStrongOutsideFieldValue(v)
}

// OutsideOwnerField is one live (path, value) pair participating in a
// streaming outside-field owner evaluation.
type OutsideOwnerField struct {
	Path string
	Val  string
}

// SplitOutsideOwnerFields partitions liveFields into deterministic path-sorted
// STRONG and WEAK field slices using IsStrongOutsideFieldValue, skipping any
// exempt path.
func SplitOutsideOwnerFields(liveFields map[string]string, exempt func(path string) bool) (strong, weak []OutsideOwnerField) {
	if len(liveFields) == 0 {
		return nil, nil
	}
	for p, v := range liveFields {
		if exempt != nil && exempt(p) {
			continue
		}
		f := OutsideOwnerField{Path: p, Val: v}
		if isStrongOutsideFieldValue(v) {
			strong = append(strong, f)
		} else {
			weak = append(weak, f)
		}
	}
	cmpField := func(a, b OutsideOwnerField) int {
		return strings.Compare(a.Path, b.Path)
	}
	slices.SortFunc(strong, cmpField)
	slices.SortFunc(weak, cmpField)
	return strong, weak
}

// OutsideOwnerTierStream evaluates a single tier (STRONG or WEAK) of
// FilterOutsideFieldOwners in O(len(fields)/64) memory over a streaming
// sequence of parser-fit candidates, producing the exact same owner set,
// contradiction detection (Contradicted() == true when zero candidates match
// all active owning fields), and narrowing decision as
// evalOutsideOwnerTierAll / evalOutsideOwnerTierSubset.
type OutsideOwnerTierStream struct {
	fields       []OutsideOwnerField
	words        int
	count        int
	ownerMask    []uint64
	interMask    []uint64
	candMask     []uint64
	hasOwner     bool
	hasFullOwner bool
}

// NewOutsideOwnerTierStream constructs a streaming evaluator for one tier of
// owner fields. Returns nil when len(fields) == 0.
func NewOutsideOwnerTierStream(fields []OutsideOwnerField) *OutsideOwnerTierStream {
	if len(fields) == 0 {
		return nil
	}
	words := (len(fields) + 63) / 64
	return &OutsideOwnerTierStream{
		fields:    fields,
		words:     words,
		ownerMask: make([]uint64, words),
		interMask: make([]uint64, words),
		candMask:  make([]uint64, words),
	}
}

// Observe records one parser-fit candidate in the tier.
func (s *OutsideOwnerTierStream) Observe(valueAt func(path string) (string, bool)) {
	if s == nil || len(s.fields) == 0 || valueAt == nil {
		return
	}
	clear(s.candMask)
	anyBit := false
	for k, f := range s.fields {
		if rv, ok := valueAt(f.Path); ok && rv == f.Val {
			s.candMask[k/64] |= uint64(1) << uint(k%64)
			anyBit = true
		}
	}
	s.count++
	if s.count == 1 {
		copy(s.interMask, s.candMask)
		if anyBit {
			copy(s.ownerMask, s.candMask)
			s.hasOwner = true
			s.hasFullOwner = true
		}
		return
	}
	for w := 0; w < s.words; w++ {
		s.interMask[w] &= s.candMask[w]
	}
	if !anyBit {
		return
	}
	coversOwner := true
	addsNew := false
	for w := 0; w < s.words; w++ {
		cm := s.candMask[w]
		om := s.ownerMask[w]
		if (cm & om) != om {
			coversOwner = false
		}
		if (cm &^ om) != 0 {
			addsNew = true
		}
	}
	if coversOwner {
		copy(s.ownerMask, s.candMask)
		s.hasOwner = true
		s.hasFullOwner = true
	} else if addsNew {
		for w := 0; w < s.words; w++ {
			s.ownerMask[w] |= s.candMask[w]
		}
		s.hasOwner = true
		s.hasFullOwner = false
	}
}

// Contradicted reports whether two or more owning fields in this tier pointed
// to disjoint candidates so zero observed candidates matched all active
// owning fields. In FilterOutsideFieldOwners, a STRONG contradiction leaves
// the entire call undecided (skipping WEAK as well).
func (s *OutsideOwnerTierStream) Contradicted() bool {
	return s != nil && s.count >= 2 && s.hasOwner && !s.hasFullOwner
}

// RequiredFields returns the exact active owner fields that narrowed this tier
// and decided == true iff count >= 2, at least one field had an owner, no two
// owners contradicted each other, and at least one candidate missed an active
// field. Otherwise returns (nil, false).
func (s *OutsideOwnerTierStream) RequiredFields() ([]OutsideOwnerField, bool) {
	if s == nil || s.count < 2 || !s.hasOwner || !s.hasFullOwner {
		return nil, false
	}
	allMatched := true
	for w := 0; w < s.words; w++ {
		if (s.interMask[w] & s.ownerMask[w]) != s.ownerMask[w] {
			allMatched = false
			break
		}
	}
	if allMatched {
		return nil, false
	}
	req := make([]OutsideOwnerField, 0, len(s.fields))
	for k, f := range s.fields {
		if (s.ownerMask[k/64] & (uint64(1) << uint(k%64))) != 0 {
			req = append(req, f)
		}
	}
	return req, len(req) > 0
}

// isStrongOutsideFieldValue reports whether v is a strong identity value:
//   - a 36-char hyphenated UUID (8-4-4-4-12 ASCII hex),
//   - 16 raw binary bytes (len == 16 with at least one non-printable/non-ASCII byte), or
//   - at least 16 ASCII hex digits (optional 0x/0X prefix; requires at least
//     one hex letter a-f/A-F or an explicit 0x/0X prefix so plain decimal
//     numbers and timestamps stay weak).
func isStrongOutsideFieldValue(v string) bool {
	if isUUIDString(v) {
		return true
	}
	if len(v) == 16 && hasNonPrintableByte(v) {
		return true
	}
	return isLongHexOutsideValue(v)
}

func isUUIDString(s string) bool {
	if len(s) != 36 {
		return false
	}
	if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if !isASCIIHexByte(s[i]) {
			return false
		}
	}
	return true
}

func hasNonPrintableByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] >= 0x7f {
			return true
		}
	}
	return false
}

func isLongHexOutsideValue(s string) bool {
	hasPrefix := false
	if len(s) >= 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		hasPrefix = true
		s = s[2:]
	}
	if len(s) < 16 {
		return false
	}
	hasAlpha := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			continue
		}
		if (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			hasAlpha = true
			continue
		}
		return false
	}
	return hasAlpha || hasPrefix
}

func isASCIIHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// evalOutsideOwnerTierAll evaluates a single tier of fields across all
// candidates. Returns (fits, kept, decided) where kept == 0 signals a
// contradiction between two owning fields, kept == n signals no narrowing,
// and 1 <= kept < n signals decided == true.
func evalOutsideOwnerTierAll[T any](
	candidates []T,
	valueAt func(cand T, path string) (string, bool),
	fields []outsideActiveField,
) ([]bool, int, bool) {
	n := len(candidates)
	m := len(fields)
	if m <= 64 {
		masks := make([]uint64, n)
		var ownerMask uint64
		for k := 0; k < m; k++ {
			path := fields[k].path
			want := fields[k].val
			bit := uint64(1) << uint(k)
			hasOwner := false
			for i := range candidates {
				if rv, ok := valueAt(candidates[i], path); ok && rv == want {
					masks[i] |= bit
					hasOwner = true
				}
			}
			if hasOwner {
				ownerMask |= bit
			}
		}
		if ownerMask == 0 {
			return nil, n, false
		}
		fits := make([]bool, n)
		kept := 0
		for i, cm := range masks {
			if cm == ownerMask {
				fits[i] = true
				kept++
			}
		}
		return fits, kept, kept > 0 && kept < n
	}

	words := (m + 63) / 64
	masks := make([]uint64, n*words)
	ownerMask := make([]uint64, words)
	anyOwner := false
	for k := 0; k < m; k++ {
		path := fields[k].path
		want := fields[k].val
		w := k / 64
		bit := uint64(1) << uint(k%64)
		hasOwner := false
		for i := range candidates {
			if rv, ok := valueAt(candidates[i], path); ok && rv == want {
				masks[i*words+w] |= bit
				hasOwner = true
			}
		}
		if hasOwner {
			ownerMask[w] |= bit
			anyOwner = true
		}
	}
	if !anyOwner {
		return nil, n, false
	}
	fits := make([]bool, n)
	kept := 0
	for i := 0; i < n; i++ {
		base := i * words
		match := true
		for w := 0; w < words; w++ {
			if masks[base+w] != ownerMask[w] {
				match = false
				break
			}
		}
		if match {
			fits[i] = true
			kept++
		}
	}
	return fits, kept, kept > 0 && kept < n
}

// evalOutsideOwnerTierSubset evaluates a single tier of fields across only
// candidates[idxs[pos]] (0 <= pos < len(idxs)). Returns (fitsOverIdxs, kept, decided).
func evalOutsideOwnerTierSubset[T any](
	candidates []T,
	idxs []int,
	valueAt func(cand T, path string) (string, bool),
	fields []outsideActiveField,
) ([]bool, int, bool) {
	kCount := len(idxs)
	m := len(fields)
	if m <= 64 {
		masks := make([]uint64, kCount)
		var ownerMask uint64
		for k := 0; k < m; k++ {
			path := fields[k].path
			want := fields[k].val
			bit := uint64(1) << uint(k)
			hasOwner := false
			for pos, idx := range idxs {
				if rv, ok := valueAt(candidates[idx], path); ok && rv == want {
					masks[pos] |= bit
					hasOwner = true
				}
			}
			if hasOwner {
				ownerMask |= bit
			}
		}
		if ownerMask == 0 {
			return nil, kCount, false
		}
		fits := make([]bool, kCount)
		kept := 0
		for pos, cm := range masks {
			if cm == ownerMask {
				fits[pos] = true
				kept++
			}
		}
		return fits, kept, kept > 0 && kept < kCount
	}

	words := (m + 63) / 64
	masks := make([]uint64, kCount*words)
	ownerMask := make([]uint64, words)
	anyOwner := false
	for k := 0; k < m; k++ {
		path := fields[k].path
		want := fields[k].val
		w := k / 64
		bit := uint64(1) << uint(k%64)
		hasOwner := false
		for pos, idx := range idxs {
			if rv, ok := valueAt(candidates[idx], path); ok && rv == want {
				masks[pos*words+w] |= bit
				hasOwner = true
			}
		}
		if hasOwner {
			ownerMask[w] |= bit
			anyOwner = true
		}
	}
	if !anyOwner {
		return nil, kCount, false
	}
	fits := make([]bool, kCount)
	kept := 0
	for pos := 0; pos < kCount; pos++ {
		base := pos * words
		match := true
		for w := 0; w < words; w++ {
			if masks[base+w] != ownerMask[w] {
				match = false
				break
			}
		}
		if match {
			fits[pos] = true
			kept++
		}
	}
	return fits, kept, kept > 0 && kept < kCount
}

func allTrueSlice(n int) []bool {
	fits := make([]bool, n)
	for i := range fits {
		fits[i] = true
	}
	return fits
}

const outsideOwnerClockHorizon = 48 * time.Hour

var (
	outsideOwnerClockZonedLayouts = []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999-0700",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999-0700",
		"2006-01-02 15:04:05.999999999-07",
		"2006-01-02T15:04:05.999999999-07",
		time.RFC1123,
		time.RFC1123Z,
		time.RFC822,
		time.RFC822Z,
		time.RFC850,
		time.UnixDate,
		time.RubyDate,
	}
	outsideOwnerClockNaiveLayouts = []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
		time.ANSIC,
		"2006-01-02",
		"2006/01/02",
	}
)

// IsOutsideOwnerClockValue reports whether the entire trimmed string val parses
// as a date, timestamp, or Unix epoch (10/13/16/19 digits or fractional Unix
// seconds, YYYYMMDD, ISO-8601/RFC3339 with or without timezone, SQL date-time,
// HTTP/RFC1123 date, or YYYY-MM-DD / YYYY/MM/DD) AND lies within 48 hours of
// refTime.
//
// Callers pass AppClockNow(db, time.Now()) for live values and the recording's
// request timestamp for recorded values. A zero refTime always returns false so
// values without a reference clock are never dropped as clocks. Prefixed IDs
// (such as "acct-1987654321"), UUIDs, birthdays, far-future expiries, and
// 10/13/19-digit account or Snowflake IDs outside the 48-hour horizon return
// false and stay eligible as owner fields.
func IsOutsideOwnerClockValue(val string, refTime time.Time) bool {
	if refTime.IsZero() {
		return false
	}
	s := strings.TrimSpace(val)
	if len(s) < 8 || len(s) > 64 {
		return false
	}
	if hasNonPrintableByte(s) {
		return false
	}
	if isStrongOutsideFieldValue(s) {
		return false
	}
	if allASCIIDigits(s) {
		if s[0] == '0' {
			return false
		}
		if len(s) == 8 {
			t, err := time.Parse("20060102", s)
			if err != nil {
				return false
			}
			return matchesOutsideOwnerClockNaive(t, "20060102", s, refTime)
		}
		t, ok := parseOutsideOwnerEpochDigits(s)
		return ok && withinOutsideOwnerClockHorizon(t, refTime)
	}
	if t, ok := parseOutsideOwnerEpochFloat(s); ok {
		return withinOutsideOwnerClockHorizon(t, refTime)
	}
	for _, layout := range outsideOwnerClockZonedLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return withinOutsideOwnerClockHorizon(t, refTime)
		}
	}
	for _, layout := range outsideOwnerClockNaiveLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return matchesOutsideOwnerClockNaive(t, layout, s, refTime)
		}
	}
	return false
}

func matchesOutsideOwnerClockNaive(utcParsed time.Time, layout, s string, refTime time.Time) bool {
	if withinOutsideOwnerClockHorizon(utcParsed, refTime) {
		return true
	}
	if loc := refTime.Location(); loc != nil && loc != time.UTC {
		if locParsed, err := time.ParseInLocation(layout, s, loc); err == nil {
			return withinOutsideOwnerClockHorizon(locParsed, refTime)
		}
	}
	return false
}

func withinOutsideOwnerClockHorizon(parsed, ref time.Time) bool {
	return !parsed.Before(ref.Add(-outsideOwnerClockHorizon)) && !parsed.After(ref.Add(outsideOwnerClockHorizon))
}

func allASCIIDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseOutsideOwnerEpochDigits(s string) (time.Time, bool) {
	switch len(s) {
	case 10, 13, 16, 19:
	default:
		return time.Time{}, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return time.Time{}, false
	}
	switch len(s) {
	case 10:
		return time.Unix(n, 0).UTC(), true
	case 13:
		return time.UnixMilli(n).UTC(), true
	case 16:
		return time.UnixMicro(n).UTC(), true
	case 19:
		return time.Unix(0, n).UTC(), true
	default:
		return time.Time{}, false
	}
}

func parseOutsideOwnerEpochFloat(s string) (time.Time, bool) {
	dot := strings.IndexByte(s, '.')
	if dot != 10 || s[0] == '0' {
		return time.Time{}, false
	}
	frac := s[dot+1:]
	if len(frac) == 0 || len(frac) > 9 || !allASCIIDigits(s[:dot]) || !allASCIIDigits(frac) {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(s[:dot], 10, 64)
	if err != nil || sec < 0 {
		return time.Time{}, false
	}
	fval, err := strconv.ParseInt(frac, 10, 64)
	if err != nil || fval < 0 {
		return time.Time{}, false
	}
	for i := len(frac); i < 9; i++ {
		fval *= 10
	}
	return time.Unix(sec, fval).UTC(), true
}
