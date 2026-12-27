package integrations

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

type outsideActiveField struct {
	path string
	val  string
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
