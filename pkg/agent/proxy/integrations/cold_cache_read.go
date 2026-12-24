package integrations

import "go.keploy.io/server/v3/pkg/models"

// ColdCacheCandidate is one non-protocol-phase recording of kind from the
// staged set available to answer a cold-cache READ without consuming it.
type ColdCacheCandidate struct {
	Mock      *models.Mock
	OwnerTest string // "" for start-up / unowned recordings; owning test ID otherwise
	Index     int    // position in ColdCacheSet.Candidates (0..len-1, recorded order)
}

// ColdCacheSet is the immutable per-set view of non-protocol-phase recordings
// of a kind for cold-cache READ fallback inside an open test.
//
// Candidates is ordered once per staged set in recorded order (start-up first,
// then tests in recorded order) and is never mutated for a given Rev, so
// parsers build their lookup index once per test set (keyed by Rev) and reuse
// it across every test case in the set. Callers MUST treat Candidates and
// SkipNames as read-only and MUST NOT consume or mutate any returned mock.
type ColdCacheSet struct {
	// Candidates holds every non-protocol-phase recording of kind in the
	// staged set (start-up + all tests), immutable for a given Rev.
	Candidates []ColdCacheCandidate
	// Rev is a monotonic non-zero revision that advances only when recordings
	// are staged or added — never on consumes, cold-cache reads, or test
	// open/close transitions. A zero Rev indicates an uncacheable transient
	// snapshot under concurrent restaging that callers must not index-cache.
	Rev uint64
	// OpenTest is the currently open test ID; candidates with
	// OwnerTest == OpenTest are skipped because own-test matching already ran.
	OpenTest string
	// Pivot splits Candidates at the open test's recorded position:
	//   - indices [Pivot-1 down to 0] are strictly before the open test
	//     (nearest-before first, including start-up recordings);
	//   - indices [Pivot up to len-1] are strictly after the open test
	//     (nearest-after first).
	Pivot int
	// SkipNames optionally lists recording names to skip (in addition to
	// OwnerTest == OpenTest) without mutating Candidates or shifting indices,
	// preserving per-set Rev stability across worker scopes. Callers MUST
	// treat SkipNames as read-only and never mutate it.
	SkipNames map[string]struct{}
}

func (s ColdCacheSet) skips(c ColdCacheCandidate) bool {
	if c.Mock == nil {
		return true
	}
	if s.OpenTest != "" && c.OwnerTest == s.OpenTest {
		return true
	}
	if len(s.SkipNames) > 0 && c.Mock.Name != "" {
		if _, skip := s.SkipNames[c.Mock.Name]; skip {
			return true
		}
	}
	return false
}

// PickWinner selects the winning candidate index (into s.Candidates) among
// matchingIndices that matched the live READ equally, skipping any candidate
// owned by s.OpenTest: the highest index < s.Pivot (nearest before the open
// test) wins; if none exist before s.Pivot, the lowest index >= s.Pivot
// (nearest after the open test) wins. Returns -1 when no candidate qualifies.
func (s ColdCacheSet) PickWinner(matchingIndices []int) int {
	n := len(s.Candidates)
	if n == 0 || len(matchingIndices) == 0 {
		return -1
	}
	pivot := s.Pivot
	if pivot < 0 {
		pivot = 0
	} else if pivot > n {
		pivot = n
	}
	bestBefore := -1
	bestAfter := -1
	for _, idx := range matchingIndices {
		if idx < 0 || idx >= n {
			continue
		}
		c := s.Candidates[idx]
		if s.skips(c) {
			continue
		}
		if idx < pivot {
			if idx > bestBefore {
				bestBefore = idx
			}
		} else {
			if bestAfter == -1 || idx < bestAfter {
				bestAfter = idx
			}
		}
	}
	if bestBefore >= 0 {
		return bestBefore
	}
	return bestAfter
}

// ForEachOrdered visits every candidate not owned by s.OpenTest in priority
// order: nearest before the open test first (Pivot-1 down to 0), then nearest
// after the open test (Pivot up to len-1). Stops early when visit returns
// false.
func (s ColdCacheSet) ForEachOrdered(visit func(ColdCacheCandidate) bool) {
	n := len(s.Candidates)
	if n == 0 || visit == nil {
		return
	}
	pivot := s.Pivot
	if pivot < 0 {
		pivot = 0
	} else if pivot > n {
		pivot = n
	}
	for i := pivot - 1; i >= 0; i-- {
		c := s.Candidates[i]
		if s.skips(c) {
			continue
		}
		if !visit(c) {
			return
		}
	}
	for i := pivot; i < n; i++ {
		c := s.Candidates[i]
		if s.skips(c) {
			continue
		}
		if !visit(c) {
			return
		}
	}
}

// ColdCacheReadPoolReader is implemented by MockMemDb stores that expose the
// staged set's other-test and start-up recordings for cold-cache READ fallback
// inside an open test.
type ColdCacheReadPoolReader interface {
	ColdCacheReadPool(kind models.Kind) (ColdCacheSet, bool)
}

// ColdCacheReadPool returns the set's cold-cache READ pool for kind while an
// open test is served under exact matching. Returns (ColdCacheSet{}, false)
// outside a test (where OutsideTestPool applies) or when exact matching is off.
//
// WRITE-safety and non-consumption contract:
//   - Parsers MUST gate ColdCacheReadPool strictly on READ / idempotent live
//     calls — NEVER consult it for mutating / WRITE calls (writes must miss
//     cleanly rather than replay another test's mutation).
//   - Parsers MUST NOT consume, delete, or mark spent any recording returned
//     in ColdCacheSet.Candidates (never pass a cold-cache winner to
//     DeleteFilteredMock, DeleteUnFilteredMock, UpdateUnFilteredMock, or
//     MarkMockAsUsed), so the owning test still finds its own recording intact.
func ColdCacheReadPool(db MockMemDb, kind models.Kind) (ColdCacheSet, bool) {
	if db == nil {
		return ColdCacheSet{}, false
	}
	r, has := db.(ColdCacheReadPoolReader)
	if !has {
		return ColdCacheSet{}, false
	}
	return r.ColdCacheReadPool(kind)
}

// ColdCacheReadNotice is one deduplicated per-set report notice emitted when a
// cold-cache READ was answered from another test's or start-up's recording
// without consuming it.
type ColdCacheReadNotice = models.ColdCacheReadNotice

// FormatColdCacheReadMessage returns the user-facing report notice text for a
// cold-cache READ answered from ownerTest (or start-up when ownerTest == "").
func FormatColdCacheReadMessage(ownerTest string) string {
	if ownerTest == "" {
		return "answered from a start-up recording"
	}
	return "answered from the recording of test " + ownerTest
}

// ColdCacheReadRecorder is implemented by stores that collect once-per-set
// cold-cache read notices for the run report.
type ColdCacheReadRecorder interface {
	RecordColdCacheRead(kind models.Kind, callShape, ownerTest string) (first bool)
}

// RecordColdCacheRead notes that a cold-cache READ of callShape was answered
// from ownerTest's recording (or start-up when ownerTest == "") without
// consuming that recording. Returns true the first time (kind, callShape) is
// recorded in the current set so parsers can emit at most one log line per set
// and call shape.
func RecordColdCacheRead(db MockMemDb, kind models.Kind, callShape, ownerTest string) bool {
	if db == nil {
		return false
	}
	r, has := db.(ColdCacheReadRecorder)
	if !has {
		return false
	}
	return r.RecordColdCacheRead(kind, callShape, ownerTest)
}
