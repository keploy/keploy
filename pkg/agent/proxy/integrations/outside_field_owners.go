package integrations

// FilterOutsideFieldOwners implements the shared Fits owner rule for
// outside-of-test and open-test changed-call matching across all protocol
// parsers.
//
// Precondition (parser-fit scope):
// Callers MUST pass only candidate recordings that ALREADY fit the live call
// under the parser's own matching rules. A recording that does not fit by the
// parser's rules (for example, a recording belonging to another worker name or
// another route/table/collection) must not be passed in and therefore can
// never claim ownership of a shared field such as a counter.
//
// Rule:
//  1. Pass 1: a candidate c does NOT fit when ANOTHER candidate in candidates
//     carries the live call's exact value in a non-exempt field path p where c
//     carries a different value (or omits p). Exempt fields (exempt(p) == true,
//     such as moved times, marked/noise fields, or receipts) and fields in
//     which no candidate equals the live call never exclude any candidate.
//     Raw binary values (e.g. 16-byte IDs) are compared losslessly as Go
//     strings (string(rawBytes)).
//  2. Pass 2 (counter/sequence fallback): if Pass 1 leaves zero fitting
//     candidates, re-run without any owning field in which all candidates have
//     pairwise-different values from each other (such as per-call counters or
//     sequence numbers).
//  3. Safe abstain: if Pass 2 still leaves zero fitting candidates (or no
//     distinguishing field remains), the filter says nothing and returns
//     decided=false with all fits entries true. Callers proceed unchanged as
//     without the filter. This filter alone never leads to a refusal.
//
// Performance and safety:
// valueAt(cand, path) is queried only for the live call's non-exempt paths and
// only when len(candidates) >= 2. No locks and no store hooks are invoked.
//
// Returns (fits, decided):
//   - When decided is true, len(fits) == len(candidates), at least one entry is
//     true, and at least one candidate was excluded.
//   - When decided is false, len(fits) == len(candidates) with every entry true
//     (or nil when len(candidates) == 0); the caller continues unchanged.
func FilterOutsideFieldOwners[T any](
	candidates []T,
	valueAt func(cand T, path string) (string, bool),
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

	active := make([]outsideActiveField, 0, len(liveFields))
	for p, v := range liveFields {
		if exempt != nil && exempt(p) {
			continue
		}
		active = append(active, outsideActiveField{path: p, val: v})
	}
	m := len(active)
	if m == 0 {
		return allTrueSlice(n), false
	}

	if m <= 64 {
		return filterOutsideFieldOwners64(candidates, valueAt, active)
	}
	return filterOutsideFieldOwnersWide(candidates, valueAt, active)
}

type outsideActiveField struct {
	path string
	val  string
}

func filterOutsideFieldOwners64[T any](
	candidates []T,
	valueAt func(cand T, path string) (string, bool),
	active []outsideActiveField,
) ([]bool, bool) {
	n := len(candidates)
	m := len(active)
	masks := make([]uint64, n)
	var ownerMask uint64

	for k := 0; k < m; k++ {
		path := active[k].path
		want := active[k].val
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
		return allTrueSlice(n), false
	}

	fits := make([]bool, n)
	kept := 0
	for i, cm := range masks {
		if cm == ownerMask {
			fits[i] = true
			kept++
		}
	}
	if kept == n {
		return fits, false
	}
	if kept > 0 {
		return fits, true
	}

	// Pass 2: drop owning fields in which all candidates have pairwise-different
	// values from each other (counters, sequence numbers).
	reducedMask := ownerMask
	for k := 0; k < m; k++ {
		bit := uint64(1) << uint(k)
		if ownerMask&bit == 0 {
			continue
		}
		if fieldValuesAllDistinct(candidates, valueAt, active[k].path) {
			reducedMask &^= bit
		}
	}
	if reducedMask == 0 {
		return allTrueSlice(n), false
	}

	kept = 0
	for i, cm := range masks {
		if (cm & reducedMask) == reducedMask {
			fits[i] = true
			kept++
		}
	}
	if kept == 0 || kept == n {
		return allTrueSlice(n), false
	}
	return fits, true
}

func filterOutsideFieldOwnersWide[T any](
	candidates []T,
	valueAt func(cand T, path string) (string, bool),
	active []outsideActiveField,
) ([]bool, bool) {
	n := len(candidates)
	m := len(active)
	words := (m + 63) / 64
	masks := make([]uint64, n*words)
	ownerMask := make([]uint64, words)
	anyOwner := false

	for k := 0; k < m; k++ {
		path := active[k].path
		want := active[k].val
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
		return allTrueSlice(n), false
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
	if kept == n {
		return fits, false
	}
	if kept > 0 {
		return fits, true
	}

	reducedMask := make([]uint64, words)
	copy(reducedMask, ownerMask)
	anyReduced := false
	for k := 0; k < m; k++ {
		w := k / 64
		bit := uint64(1) << uint(k%64)
		if ownerMask[w]&bit == 0 {
			continue
		}
		if fieldValuesAllDistinct(candidates, valueAt, active[k].path) {
			reducedMask[w] &^= bit
		} else {
			anyReduced = true
		}
	}
	if !anyReduced {
		return allTrueSlice(n), false
	}

	kept = 0
	for i := 0; i < n; i++ {
		base := i * words
		match := true
		for w := 0; w < words; w++ {
			if (masks[base+w] & reducedMask[w]) != reducedMask[w] {
				match = false
				break
			}
		}
		if match {
			fits[i] = true
			kept++
		}
	}
	if kept == 0 || kept == n {
		return allTrueSlice(n), false
	}
	return fits, true
}

// fieldValuesAllDistinct reports whether every candidate in candidates has a
// distinct value at path (two candidates that both omit path count as equal,
// not distinct). It probes a small prefix first so low-cardinality identity
// fields (like partition or worker) stop immediately without a large map.
func fieldValuesAllDistinct[T any](
	candidates []T,
	valueAt func(cand T, path string) (string, bool),
	path string,
) bool {
	n := len(candidates)
	if n <= 1 {
		return false
	}
	initCap := n
	if initCap > 32 {
		initCap = 32
	}
	seen := make(map[string]struct{}, initCap)
	seenAbsent := false
	const probeLimit = 32
	limit := n
	if limit > probeLimit {
		limit = probeLimit
	}
	for i := 0; i < limit; i++ {
		rv, ok := valueAt(candidates[i], path)
		if !ok {
			if seenAbsent {
				return false
			}
			seenAbsent = true
			continue
		}
		if _, dup := seen[rv]; dup {
			return false
		}
		seen[rv] = struct{}{}
	}
	if limit == n {
		return true
	}
	full := make(map[string]struct{}, n)
	for v := range seen {
		full[v] = struct{}{}
	}
	for i := limit; i < n; i++ {
		rv, ok := valueAt(candidates[i], path)
		if !ok {
			if seenAbsent {
				return false
			}
			seenAbsent = true
			continue
		}
		if _, dup := full[rv]; dup {
			return false
		}
		full[rv] = struct{}{}
	}
	return true
}

func allTrueSlice(n int) []bool {
	fits := make([]bool, n)
	for i := range fits {
		fits[i] = true
	}
	return fits
}
