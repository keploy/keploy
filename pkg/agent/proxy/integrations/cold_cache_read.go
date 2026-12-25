package integrations

import (
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// ColdCacheBetweenTests is the ColdCacheCandidate.OwnerTest sentinel for
// recordings that no test owns and whose recorded timestamp falls at or after
// the first test (for example a background refresh recorded between tests).
// Recordings before the first test carry OwnerTest == "" (start-up).
const ColdCacheBetweenTests = "<between-tests>"

// ColdCacheCandidate is lightweight metadata for one eligible recording of
// kind matching the live call's request key. It never retains a decoded body;
// callers decode a candidate on demand via Load only when evaluating it.
type ColdCacheCandidate struct {
	// Name is the recording's unique name in the staged set (used for
	// SkipNames filtering and passed to RecordColdCacheRead so
	// --remove-unused-mocks retains recordings that answered a cold read).
	Name string
	// OwnerTest is "" for start-up recordings (before the first test),
	// ColdCacheBetweenTests for unowned recordings made between tests, or
	// the owning test ID.
	OwnerTest string
	// RecordedAt is the recording's request timestamp used to order
	// candidates and place unowned recordings among test windows.
	RecordedAt time.Time
	// Key is the request key (from models.RequestKeys) under which this
	// candidate was indexed.
	Key string
	// Index is this candidate's position in ColdCacheSet.Candidates
	// (0..len-1, recorded order).
	Index int
	// Load decodes this single recording from the backing store on demand
	// without keeping the decoded body in the pool. Callers MUST NOT retain
	// the returned *models.Mock across calls, and MUST NOT mutate or pass it
	// to any consume/delete/update door. If Load returns an error, callers
	// MUST NOT silently fall through to a lower-priority candidate.
	Load func() (*models.Mock, error)
}

// ColdCacheSet is the per-key view of eligible recordings of kind available to
// answer a cold-cache READ inside an open test without consuming them.
//
// Candidates contains ONLY recordings indexed under the requested key(s)
// (never the full kind), ordered in recorded order: start-up first, then tests
// and between-test recordings in recorded order. Callers MUST treat Candidates
// and SkipNames as read-only.
type ColdCacheSet struct {
	// Candidates holds the eligible recordings matching the requested key(s)
	// in recorded order.
	Candidates []ColdCacheCandidate
	// Rev identifies the staged-set generation for this view and stays
	// constant across consumes and test switches within a set. Rev == 0 means
	// the snapshot is uncached and callers must not cache metadata derived
	// from it.
	Rev uint64
	// OpenTest is the currently open test ID ("" when unnamed).
	OpenTest string
	// Pivot is the first index in Candidates at or after the open test:
	// indices [0..Pivot-1] lie strictly before the open test and
	// [Pivot..len-1] lie at or after it.
	Pivot int
	// SkipNames optionally lists recording names owned by the open test
	// (including spent own recordings) that must never be returned as
	// cold-cache fallbacks.
	SkipNames map[string]struct{}
	// AllowNames optionally lists recording names already claimed by another
	// test in the current staging (overlapping recorded tests) that remain
	// eligible as read-only cold-cache repeat answers even when OwnerTest
	// matches OpenTest.
	AllowNames map[string]struct{}
	// FirstRecordedFirst, when true (keploy mock replay), orders PickWinner
	// and ForEachOrdered strictly first-recorded-first (0..len-1) to match
	// released replay behavior instead of pivot-nearest ordering.
	FirstRecordedFirst bool
}

func (s ColdCacheSet) skips(c ColdCacheCandidate) bool {
	if c.Load == nil {
		return true
	}
	if len(s.AllowNames) > 0 && c.Name != "" {
		if _, allow := s.AllowNames[c.Name]; allow {
			return false
		}
	}
	if s.OpenTest != "" && c.OwnerTest == s.OpenTest {
		return true
	}
	if len(s.SkipNames) > 0 && c.Name != "" {
		if _, skip := s.SkipNames[c.Name]; skip {
			return true
		}
	}
	return false
}

// PickWinner selects the winning candidate index (into s.Candidates) among
// matchingIndices that matched the live READ equally (including credentials),
// skipping any candidate owned by s.OpenTest or listed in s.SkipNames.
//
// When s.FirstRecordedFirst is true (keploy mock replay), the lowest eligible
// index wins. Otherwise (keploy test), the highest eligible index < s.Pivot
// (nearest before the open test) wins, and if none exists before s.Pivot, the
// lowest eligible index >= s.Pivot (nearest after the open test) wins.
// Returns -1 when no candidate qualifies.
func (s ColdCacheSet) PickWinner(matchingIndices []int) int {
	n := len(s.Candidates)
	if n == 0 || len(matchingIndices) == 0 {
		return -1
	}
	if s.FirstRecordedFirst {
		best := -1
		for _, idx := range matchingIndices {
			if idx < 0 || idx >= n {
				continue
			}
			if s.skips(s.Candidates[idx]) {
				continue
			}
			if best == -1 || idx < best {
				best = idx
			}
		}
		return best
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
		if s.skips(s.Candidates[idx]) {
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

// ForEachOrdered visits every eligible candidate (not owned by s.OpenTest and
// not in s.SkipNames) in priority order:
//   - when s.FirstRecordedFirst is true: 0 up to len-1 (first recorded first);
//   - otherwise: Pivot-1 down to 0 (nearest before open test), then Pivot up
//     to len-1 (nearest after open test).
//
// Stops early when visit returns false. Callers should call c.Load() lazily
// inside visit and stop as soon as a matching candidate is found (or fail
// closed on a load error).
func (s ColdCacheSet) ForEachOrdered(visit func(ColdCacheCandidate) bool) {
	n := len(s.Candidates)
	if n == 0 || visit == nil {
		return
	}
	if s.FirstRecordedFirst {
		for i := 0; i < n; i++ {
			c := s.Candidates[i]
			if s.skips(c) {
				continue
			}
			if !visit(c) {
				return
			}
		}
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

// IsColdCacheDisallowedKind reports whether kind is excluded from cold-cache
// READ fallback (gRPC, Kafka, and Pulsar never use ColdCacheReadPool).
func IsColdCacheDisallowedKind(kind models.Kind) bool {
	switch kind {
	case models.GRPC_EXPORT, models.KAFKA:
		return true
	}
	k := string(kind)
	return strings.EqualFold(k, "grpc") ||
		strings.EqualFold(k, "kafka") ||
		strings.EqualFold(k, "pulsar")
}

// ColdCacheReadPoolReader is implemented by MockMemDb stores that expose
// request-keyed cold-cache READ candidates from other tests, between-test
// windows, or start-up inside an open test.
type ColdCacheReadPoolReader interface {
	ColdCacheReadPool(kind models.Kind, keys []string) (ColdCacheSet, bool)
}

// ColdCacheReadPool returns the cold-cache READ candidates of kind matching
// any of keys (from models.RequestKeys) while an open test is served under
// exact matching. Returns (ColdCacheSet{}, false) when db is nil, when keys is
// empty, for disallowed kinds (gRPC, Kafka, Pulsar), outside a test (where
// OutsideTestPool applies), when exact matching is off, when ExactServing
// Owners are absent, or when the backing store cannot read the key index.
//
// Parser contract (all four rules are mandatory):
//  1. READ-only: gate strictly on READ / idempotent live calls; NEVER consult
//     ColdCacheReadPool for mutating / WRITE calls.
//  2. Non-consumption & body lifetime: NEVER pass a cold-cache winner to
//     DeleteFilteredMock, DeleteUnFilteredMock, UpdateUnFilteredMock, or
//     MarkMockAsUsed, and NEVER retain the *models.Mock returned by c.Load()
//     across calls.
//  3. Login / tenant / credential isolation: a different or unknown login,
//     credential header (Authorization, Cookie, API key), or database user
//     MUST be refused — NEVER answer one user/tenant from another user's
//     recording even when auth headers are masked or marked as noise. Every
//     parser calling ColdCacheReadPool MUST include a two-user test proving
//     cross-user cold-cache reads are refused.
//  4. Notice & prune keep-set: after answering from candidate c, call
//     RecordColdCacheRead(db, kind, callShape, c.OwnerTest, c.Name) so the
//     report names the origin and --remove-unused-mocks keeps c.Name.
func ColdCacheReadPool(db MockMemDb, kind models.Kind, keys []string) (ColdCacheSet, bool) {
	if db == nil || len(keys) == 0 || IsColdCacheDisallowedKind(kind) {
		return ColdCacheSet{}, false
	}
	r, ok := db.(ColdCacheReadPoolReader)
	if !ok {
		return ColdCacheSet{}, false
	}
	return r.ColdCacheReadPool(kind, keys)
}

// FormatColdCacheReadMessage returns the user-facing notice text for a
// cold-cache READ answered from ownerTest:
//   - "" -> start-up recording (before the first test)
//   - ColdCacheBetweenTests -> unowned recording made between tests
//   - otherwise -> owning test ID.
func FormatColdCacheReadMessage(ownerTest string) string {
	switch ownerTest {
	case "":
		return "answered from a start-up recording"
	case ColdCacheBetweenTests:
		return "answered from a recording recorded between tests"
	default:
		return "answered from the recording of test " + ownerTest
	}
}

// ColdCacheReadRecorder is implemented by stores that collect once-per-set
// cold-cache read notices for the run report and preserve every answered
// recording name for --remove-unused-mocks without counting it as used.
type ColdCacheReadRecorder interface {
	RecordColdCacheRead(kind models.Kind, callShape, ownerTest, mockName string) (first bool)
}

// RecordColdCacheRead notes that a cold-cache READ of callShape was answered
// from mockName (owned by ownerTest, "" for start-up, or ColdCacheBetweenTests
// for between-test recordings) without consuming that recording.
//
// Passing mockName adds the recording to the --remove-unused-mocks keep set
// (unbounded by any notice cardinality cap) without counting it as used.
// Returns true the first time (kind, callShape) is recorded in the current set
// so parsers can emit at most one log line per set and call shape.
func RecordColdCacheRead(db MockMemDb, kind models.Kind, callShape, ownerTest, mockName string) bool {
	if db == nil || (callShape == "" && mockName == "") {
		return false
	}
	r, ok := db.(ColdCacheReadRecorder)
	if !ok {
		return false
	}
	return r.RecordColdCacheRead(kind, callShape, ownerTest, mockName)
}
