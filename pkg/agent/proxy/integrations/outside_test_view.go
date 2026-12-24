package integrations

import "go.keploy.io/server/v3/pkg/models"

// TrackerAheadTeller is an optional MockMemDb extension implemented by
// heldScope (and forwarded by scopedMockDb) reporting whether the call was
// marked while the learn tracker had already opened the next test ahead of the
// store's exact view (CallRound.TrackerAhead).
type TrackerAheadTeller interface {
	TrackerAhead() bool
}

// OutsideTestViewer is an optional MockMemDb extension implemented by
// heldScope (and forwarded by scopedMockDb) that freezes the outside-of-test
// decision captured once at call start (HoldToRound) on its immutable held
// view, so a mid-call test open/close that triggers settled(false) cannot flip
// OutsideTestView mid-call.
type OutsideTestViewer interface {
	OutsideTestView() (outside, ok bool)
}

// OutsideTestPoolReader is implemented by MockMemDb stores that expose the
// released outside-of-test candidate pool separated from the next test's
// in-flight ("ahead") recordings.
type OutsideTestPoolReader interface {
	OutsideTestPool(kind models.Kind) (pool, ahead []*models.Mock, ok bool)
}

// OutsideTestPool returns the candidate pool and next-test in-flight ("ahead")
// recordings visible while db is outside any open test.
// When ok is true, parsers must check ahead ONLY for exact equality and must
// NEVER pass ahead into released/lenient selection or consume ahead on a
// non-exact match.
func OutsideTestPool(db MockMemDb, kind models.Kind) (pool, ahead []*models.Mock, ok bool) {
	if db == nil {
		return nil, nil, false
	}
	if t, has := db.(TrackerAheadTeller); has && t.TrackerAhead() {
		return nil, nil, false
	}
	r, has := db.(OutsideTestPoolReader)
	if !has {
		return nil, nil, false
	}
	return r.OutsideTestPool(kind)
}

// OutsideTestView reports whether db is currently serving NO test's view
// (before the first test, between tests, after the last test, or in a scoped
// SDK mock-replay suite outside any open test scope where OutsideTestPool
// returns ok=true).
//
// All parsers share this single predicate so outside-of-test fallback
// selection never fires while an open test's view is being served (sv.Test != ""),
// never fires when the call belongs to an opening test (TrackerAhead == true),
// never flips mid-call on a held scope (OutsideTestViewer), and never fires on
// an unscoped/non-exact store.
func OutsideTestView(db MockMemDb) bool {
	if db == nil {
		return false
	}
	if t, ok := db.(TrackerAheadTeller); ok && t.TrackerAhead() {
		return false
	}
	if v, ok := db.(OutsideTestViewer); ok {
		if outside, decided := v.OutsideTestView(); decided {
			return outside
		}
	}
	sv, exact := SequenceViewOf(db)
	if exact {
		return sv.Test == ""
	}
	_, _, ok := OutsideTestPool(db, "")
	return ok
}
