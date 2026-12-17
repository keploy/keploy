package models

import (
	"sync"

	"go.keploy.io/server/v3/pkg/provenswitch"
)

// STABLE READS: A READ'S LIFETIME FROM WHAT THE RECORDING SHOWS.
//
// A recorder states each mock's lifetime as it records it, from that one
// call. A read it stated per-test (consumed by the test whose window holds
// it) may still be one whose answer is stable over the run: a database's
// catalog read recorded before the database's parser classified it a
// catalog read, or a read recorded in several tests that answered each of
// them the same. Sent at replay from a test whose window has no recording of
// it (a pool connection opened by a later test, a lazily loaded cache), such
// a read has no answer, although the recording holds one that is proven
// right for every test.
//
// A parser declares which of its kind's recordings are reads, and what each
// read and its answer are (RegisterStableRead). When a test set's mocks are
// loaded for a replay, ServeStableReadsAsSession groups the per-test reads
// by what they read and serves a group session-wide when the recording shows
// its answer is stable:
//
//   - the read was recorded in two or more test windows or on two or more
//     connections, and every recording answered it alike: proven stable;
//   - it was recorded more than once and the answers differ: it stays per
//     test, each test keeps its own answer;
//   - otherwise (one recording, or several from one window on one
//     connection, all alike): the parser's verdict from the call alone
//     (StableRead.Stable).
//
// No recording is served from another test by a guess at replay: the
// decision is made once, from the recording, before the first test runs. A
// write is never a read, so never served session-wide by this. The stored
// lifetime is not rewritten: the promotion is the replay's (a copy of the
// mock, as ServeAsSession makes one).

// StableRead is what a parser says of one recorded read (RegisterStableRead).
type StableRead struct {
	// Read identifies what the call read: two recordings with the same Read
	// (and kind) sent the same read, statement and arguments.
	Read string
	// Answer identifies the answer the call was given: two recordings with
	// the same Answer were answered alike, byte for byte.
	Answer string
	// Stable is the parser's verdict from the call alone: its answer cannot
	// change between the tests of a run (a database catalog's read), so one
	// recording of it may answer every test.
	Stable bool
}

// RegisterStableRead declares how kind's parser reads its recordings as
// reads: of returns what m read and was answered, and false for a recording
// that is no read (a write, a locking read, a statement with side effects),
// which is never served session-wide by ServeStableReadsAsSession. of must
// read the mock alone and keep no pointer to it. One per kind; a later
// registration replaces an earlier one. Call it from an init function. The
// returned function puts back what was there (tests).
func RegisterStableRead(kind Kind, of func(*Mock) (StableRead, bool)) (unregister func()) {
	stableReads.mu.Lock()
	defer stableReads.mu.Unlock()
	defer mockRulesChanged()
	if stableReads.byKind == nil {
		stableReads.byKind = map[Kind]func(*Mock) (StableRead, bool){}
	}
	prev, had := stableReads.byKind[kind]
	stableReads.byKind[kind] = of
	return func() {
		stableReads.mu.Lock()
		defer stableReads.mu.Unlock()
		defer mockRulesChanged()
		if had {
			stableReads.byKind[kind] = prev
		} else {
			delete(stableReads.byKind, kind)
		}
	}
}

var stableReads struct {
	mu     sync.RWMutex
	byKind map[Kind]func(*Mock) (StableRead, bool)
}

// stableReadOf is m's StableRead, worked out from its payload, which must be
// in memory: false when its kind declares none or m is no read.
func stableReadOf(m *Mock) (StableRead, bool) {
	if m == nil {
		return StableRead{}, false
	}
	stableReads.mu.RLock()
	of := stableReads.byKind[m.Kind]
	stableReads.mu.RUnlock()
	if of == nil {
		return StableRead{}, false
	}
	return of(m)
}

// StableReadOf is m's StableRead as its kind's parser declares it
// (RegisterStableRead): false when none is declared or m is no read. A mock
// whose payload is on disk keeps the one worked out before its payload was
// left there.
func StableReadOf(m *Mock) (StableRead, bool) {
	if m == nil {
		return StableRead{}, false
	}
	if m.onDisk != nil {
		if m.onDisk.stableRead == nil {
			return StableRead{}, false
		}
		return *m.onDisk.stableRead, true
	}
	return stableReadOf(m)
}

// ServeStableReadsAsSession moves the per-test reads of filtered whose
// recording proves them stable (see STABLE READS above) into unfiltered, the
// session pool, as copies stated and derived session lifetime, as
// ServeAsSession moves a named mock. all is every per-test mock the test set
// recorded, before a mapping prune left some out of filtered (filtered may
// hold copies of them: a mock is the same mock by name): the evidence is
// read from all of them, and a proven read a prune left out is served too
// (its lifetime is the recording's, not one test's). nil all reads filtered
// alone. session is the set's session pool before any mapping prune (nil:
// unfiltered): a read it also holds is promoted only if its answers there
// are the same. windows are the recorded windows of the set's tests. A mock
// unfiltered already holds by name (a worker-rule mock ServeAsSession moved)
// is not served twice, and a name two of all's mocks share is not served at
// all. A mock already session or connection lifetime, or of
// a kind that declares no reads, is left as it is. The stored mocks are not
// written. Not under the proven switch, where a test is answered only from
// what it owns: filtered and unfiltered are returned as they are.
func ServeStableReadsAsSession(filtered, unfiltered, all, session []*Mock, windows []TestWindow) ([]*Mock, []*Mock) {
	if provenswitch.On() {
		return filtered, unfiltered
	}
	if all == nil {
		all = filtered
	}
	if session == nil {
		session = unfiltered
	}
	// A mock is the same mock by name, so a name two of the set's mocks
	// share (a file can hold a name twice) names no proven read: neither is
	// moved.
	seen := make(map[string]int, len(all))
	for _, m := range all {
		if m != nil {
			seen[m.Name]++
		}
	}
	promote := map[string]bool{}
	for m := range StableReads(all, session, windows) {
		if seen[m.Name] == 1 {
			promote[m.Name] = true
		}
	}
	if len(promote) == 0 {
		return filtered, unfiltered
	}
	served := make(map[string]bool, len(unfiltered)+len(promote))
	for _, m := range unfiltered {
		if m != nil {
			served[m.Name] = true
		}
	}
	kept := make([]*Mock, 0, len(filtered))
	for _, m := range filtered {
		if m == nil || !promote[m.Name] {
			kept = append(kept, m)
			continue
		}
		if !served[m.Name] {
			served[m.Name] = true
			unfiltered = append(unfiltered, servedStable(m))
		}
	}
	// A proven read the mapping prune left out of filtered.
	for _, m := range all {
		if m != nil && promote[m.Name] && !served[m.Name] {
			served[m.Name] = true
			unfiltered = append(unfiltered, servedStable(m))
		}
	}
	return kept, unfiltered
}

// servedStable is a copy of m served session-wide (ServeStableReadsAsSession).
func servedStable(m *Mock) *Mock {
	c := m.ShallowCopy()
	c.TestModeInfo.Lifetime = LifetimeSession
	c.TestModeInfo.LifetimeDerived = true
	c.TestModeInfo.IsFiltered = false
	return c
}

// StableReads is the per-test reads of perTest whose recording proves them
// stable (see STABLE READS above), by pointer. session and windows are
// ServeStableReadsAsSession's. A recording belongs to the window the replay
// gives it to (stableWindowOf); one in none counts as one window more.
func StableReads(perTest, session []*Mock, windows []TestWindow) map[*Mock]bool {
	type key struct {
		kind Kind
		read string
	}
	type group struct {
		mocks   []*Mock
		answer  string
		differ  bool
		stable  bool
		windows map[int]bool
		conns   map[string]bool
	}
	groups := map[key]*group{}
	var order []key
	sched := NewWindowSchedule(windows)
	for _, m := range perTest {
		if m == nil || m.Kind == ConnectionFailure || lifetimeOf(m) != LifetimePerTest {
			continue
		}
		r, ok := StableReadOf(m)
		if !ok || r.Read == "" {
			continue
		}
		k := key{m.Kind, r.Read}
		g := groups[k]
		if g == nil {
			g = &group{answer: r.Answer, stable: r.Stable, windows: map[int]bool{}, conns: map[string]bool{}}
			groups[k] = g
			order = append(order, k)
		}
		if r.Answer != g.answer {
			g.differ = true
		}
		g.stable = g.stable && r.Stable
		g.mocks = append(g.mocks, m)
		g.windows[stableWindowOf(sched, m)] = true
		g.conns[connOf(m)] = true
	}
	if len(groups) == 0 {
		return nil
	}
	// A read the session pool also holds is proven only if it was answered
	// there as the per-test recordings were.
	for _, m := range session {
		if m == nil {
			continue
		}
		r, ok := StableReadOf(m)
		if !ok {
			continue
		}
		if g := groups[key{m.Kind, r.Read}]; g != nil && r.Answer != g.answer {
			g.differ = true
		}
	}
	out := map[*Mock]bool{}
	for _, k := range order {
		g := groups[k]
		if g.differ {
			continue
		}
		if len(g.windows) < 2 && len(g.conns) < 2 && !g.stable {
			continue
		}
		for _, m := range g.mocks {
			out[m] = true
		}
	}
	return out
}

// stableWindowOf is the index of the window the replay gives m to, as it
// gives a per-test mock to a test (PlaceOf): the earliest-starting window m
// is inside, overlapping windows included (WindowSchedule.IndexOf); else the
// window whose edge it is within MockWindowEdgeSkew of, or the window it is
// in flight into (EdgeDecision); -1 for none (a recording before, between
// or after the tests, or with no time).
func stableWindowOf(s *WindowSchedule, m *Mock) int {
	if s.Len() == 0 {
		return -1
	}
	place := PlaceOf(m)
	if place.IsZero() {
		return -1
	}
	if i := s.IndexOf(place); i >= 0 {
		return i
	}
	switch i, outcome := s.EdgeDecision(m); outcome {
	case EdgeOwned:
		return i
	case EdgeLeftInFlight:
		return s.CurrentIndex(place) + 1
	}
	if next := s.CurrentIndex(place) + 1; next < s.Len() && s.InFlightInto(m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock, s.Window(next).Start) {
		return next
	}
	return -1
}

// connOf is the connection m was recorded on: its connID metadata, else its
// ConnectionID.
func connOf(m *Mock) string {
	if c := m.Spec.Metadata["connID"]; c != "" {
		return c
	}
	return m.ConnectionID
}
