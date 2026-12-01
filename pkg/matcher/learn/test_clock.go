package learn

import (
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
)

// SetTestClockShown makes the tracker read, through f, what the test process's
// patched clock showed between two real instants (agent.TestClockShownSetter):
// a span per offset in force between them, in order, or false where the test
// binary does not run on keploy's patched clock or the clock cannot be read
// between those instants. nil clears it.
func (t *Tracker) SetTestClockShown(f func(from, to time.Time) ([]Span, bool)) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.testClockShown = f
	t.mu.Unlock()
}

// TestClockBindForm reports the time-default form (TimeForm) of a whole scalar
// leaf (rec as recorded at recAt, live as sent at real instant liveAt) when
// keploy can prove it is a read of the test process's patched clock made during
// the running test in both runs. It returns "" whenever the test binary is not
// on keploy's patched clock (no SetTestClockShown callback or it returns
// false), either instant falls outside its run's test-clock span, the two runs
// disagree on type or format, the value is a UUID or not a clock instant, or
// the leaf is a key (boundKeyPlace: a URL path segment or an _id): a time the
// test sends as a key names what the call fetches or writes, so it stays a
// variable, bound exactly, at every use.
func (t *Tracker) TestClockBindForm(rec, live Leaf, recAt, liveAt time.Time) string {
	if t == nil || recAt.IsZero() || liveAt.IsZero() || boundKeyPlace(rec.Path) || boundKeyPlace(live.Path) {
		return ""
	}
	t.mu.Lock()
	shown := t.testClockShown
	beganAt := t.beganAt
	recBegan := t.recBegan
	zone := t.appZone
	t.mu.Unlock()

	upper := testClockUpper(beganAt, liveAt)
	if shown == nil || beganAt.IsZero() || upper.Before(beganAt) || recBegan.IsZero() || recBegan.After(recAt) {
		return ""
	}
	liveSpans, ok := shown(beganAt, upper)
	if !ok || len(liveSpans) == 0 {
		return ""
	}
	return testClockReadForm(rec, live, Span{From: recBegan, To: recAt}, liveSpans, zone)
}

// markTestClockLocked marks each whole scalar leaf of e (a paired incoming
// request of a client test that arrived at real instant at) with Seen.Clock =
// true when both its recorded and live values are proven reads of the test
// process's patched clock in the running test's spans. A key leaf (a URL path
// segment or an _id: boundKeyPlace) is never marked: a time the test sends as
// a key stays a variable (TestClockBindForm). t.mu is held.
func (t *Tracker) markTestClockLocked(e *Earlier, live *models.HTTPReq, at time.Time) {
	if e == nil || !e.incoming || e.Unread != "" || t.testClockShown == nil {
		return
	}
	recAt := e.arrivedRec
	upper := testClockUpper(t.beganAt, at)
	if t.beganAt.IsZero() || upper.IsZero() || upper.Before(t.beganAt) || t.recBegan.IsZero() || recAt.IsZero() || t.recBegan.After(recAt) {
		return
	}
	liveSpans, ok := t.testClockShown(t.beganAt, upper)
	if !ok || len(liveSpans) == 0 {
		return
	}
	recSpan := Span{From: t.recBegan, To: recAt}

	var liveJSON map[string]Leaf
	if live != nil && variables.IsJSONDoc(live.Body) {
		if lv, ok := DecodeJSON([]byte(live.Body)); ok {
			liveJSON = map[string]Leaf{}
			JSONLeaves("body", lv, liveJSON)
		}
	}

	for i := range e.Seen {
		s := &e.Seen[i]
		if s.Undeclared || s.Leaf.Unnamed || s.Leaf.Type == Keys || s.Leaf.Value == "" || s.Live == "" || boundKeyPlace(s.Leaf.Path) {
			continue
		}
		liveType := s.Leaf.Type
		if liveJSON != nil && (strings.HasPrefix(s.Leaf.Path, "body.") || strings.HasPrefix(s.Leaf.Path, "body[")) {
			jl, ok := liveJSON[s.Leaf.Path]
			if !ok {
				continue
			}
			liveType = jl.Type
		}
		liveLeaf := Leaf{Path: s.Leaf.Path, Type: liveType, Value: s.Live}
		if testClockReadForm(s.Leaf, liveLeaf, recSpan, liveSpans, t.appZone) != "" {
			s.Clock = true
		}
	}
}

// testClockReadForm returns the shared TimeForm of recLeaf and liveLeaf when
// both are non-UUID clock instants of the same type and format whose readings
// fall within recSpan (recorded) and liveSpans (live), in UTC or (for wall
// clocks without an explicit zone) in zone. It returns "" otherwise.
func testClockReadForm(recLeaf, liveLeaf Leaf, recSpan Span, liveSpans []Span, zone *time.Location) string {
	if recLeaf.Value == "" || liveLeaf.Value == "" || uuidLeaf(recLeaf) || uuidLeaf(liveLeaf) {
		return ""
	}
	recForm, liveForm := TimeForm(recLeaf), TimeForm(liveLeaf)
	if recForm == "" || liveForm == "" || recForm != liveForm {
		return ""
	}
	rt, rres, rwall, rok := clockReadOf(recLeaf)
	lt, lres, lwall, lok := clockReadOf(liveLeaf)
	if !rok || !lok || rwall != lwall {
		return ""
	}
	if !rwall {
		if recSpan.holds(rt, rres) && holdsInSpans(liveSpans, lt, lres) {
			return recForm
		}
		return ""
	}
	if recSpan.holds(rt, rres) && holdsInSpans(liveSpans, lt, lres) {
		return recForm
	}
	if zone != nil && recSpan.holds(wallIn(rt.UnixNano(), zone), rres) && holdsInSpans(liveSpans, wallIn(lt.UnixNano(), zone), lres) {
		return recForm
	}
	return ""
}

func holdsInSpans(spans []Span, at time.Time, res time.Duration) bool {
	for _, s := range spans {
		if s.holds(at, res) {
			return true
		}
	}
	return false
}

// testClockUpper returns the upper real-time bound to pass to testClockShown.
// Ingress wire-arrival timestamps (wireTimeConn/aheadReader LastReadTime) are
// stored as Unix nanoseconds and reconstructed via time.Unix(0, n), which
// carries no monotonic reading, whereas Clock.ShownWithReason requires
// monotonic readings on both bounds. When beganAt has a monotonic reading
// (live runtime) and at does not, use time.Now() (taken synchronously before
// the request is forwarded to the application, so still a valid upper bound
// on any clock read the test made to build the request).
func testClockUpper(beganAt, at time.Time) time.Time {
	if !at.IsZero() && hasMonotonicReading(beganAt) && !hasMonotonicReading(at) {
		return time.Now()
	}
	return at
}

func hasMonotonicReading(t time.Time) bool {
	return t != t.Round(0)
}

// HoldsBoundClockForm reports whether live, the whole value a replay's call
// carries at place (whose recorded value at that place is rec), passes the T2
// type+format check for a variable bound to a test-process clock read
// (models.VariableBinding.ClockForm, non-empty). It holds only under the time
// default (timeForm), never at key places (_id or URL path segments), never
// for UUIDs, and only when rec and live both read as clock instants of the
// exact same TimeForm (same type, layout, and epoch magnitude s/ms/us/ns).
func HoldsBoundClockForm(clockForm, place string, rec, live Leaf, timeForm bool) bool {
	if !timeForm || clockForm == "" || boundKeyPlace(place) || uuidLeaf(rec) || uuidLeaf(live) {
		return false
	}
	want := TimeForm(rec)
	if want == "" {
		return false
	}
	return TimeForm(live) == want
}

// boundKeyPlace reports whether place (in either learn's leaf-path syntax or
// variables' place syntax) is a key place that must never fall back to a
// by-form check: a URL path segment (url.path.<n> or url.path[<n>]) or an _id
// field at any depth (including bracket-quoted body["_id"]).
func boundKeyPlace(place string) bool {
	if i := strings.IndexByte(place, '#'); i >= 0 {
		place = place[:i]
	}
	if keyPlace(place) || strings.HasPrefix(place, "url.path[") {
		return true
	}
	for _, e := range strings.FieldsFunc(place, func(r rune) bool {
		return r == '.' || r == '[' || r == ']' || r == '"'
	}) {
		if e == "_id" {
			return true
		}
	}
	return false
}
