package integrations

// FilterOutsideFieldOwners implements the shared Fits rule for outside-of-test
// and open-test changed-call matching across all protocol parsers:
//
// A candidate recording c does NOT fit when ANOTHER candidate recording in
// candidates carries the live call's exact value in a non-exempt field path p
// where c carries a different value (or omits p).
//
// Exempt fields (exempt(path) == true -- moved times/timestamps, marked/noise
// fields, counters, server receipts) and fields in which NO candidate carries
// the live call's exact value (a new ID, a counter nobody recorded) never
// exclude any candidate. Raw binary values (such as 16-byte binary UUIDs or
// digests) are compared losslessly as Go strings (string(rawBytes)).
//
// Complexity is linear in len(candidates) * len(activeLiveFields). Each
// candidate's fields are read at most once via fieldsOf(c). No locks and no
// store hooks are invoked.
//
// Returns a slice of len(candidates) where fits[i] is true iff candidates[i]
// passes the exact-field-owner rule.
func FilterOutsideFieldOwners[T any](
	candidates []T,
	fieldsOf func(T) map[string]string,
	liveFields map[string]string,
	exempt func(path string) bool,
) []bool {
	n := len(candidates)
	if n == 0 {
		return nil
	}
	fits := make([]bool, n)
	for i := range fits {
		fits[i] = true
	}
	if n == 1 || fieldsOf == nil || len(liveFields) == 0 {
		return fits
	}

	type activeField struct {
		path string
		val  string
	}
	active := make([]activeField, 0, len(liveFields))
	for p, v := range liveFields {
		if exempt != nil && exempt(p) {
			continue
		}
		active = append(active, activeField{path: p, val: v})
	}
	if len(active) == 0 {
		return fits
	}

	m := len(active)
	hasExactOwner := make([]bool, m)
	nonMatching := make([][]int, m)

	for i := range candidates {
		rec := fieldsOf(candidates[i])
		for k := 0; k < m; k++ {
			ap := active[k]
			if rv, ok := rec[ap.path]; ok && rv == ap.val {
				hasExactOwner[k] = true
			} else if hasExactOwner[k] {
				fits[i] = false
			} else {
				nonMatching[k] = append(nonMatching[k], i)
			}
		}
	}

	for k := 0; k < m; k++ {
		if !hasExactOwner[k] {
			continue
		}
		for _, idx := range nonMatching[k] {
			fits[idx] = false
		}
	}
	return fits
}
