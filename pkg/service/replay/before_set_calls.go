package replay

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// Calls a test set's application makes outside every test -- between two tests
// (Between), after its last test, held by a parser across test windows (Held),
// or started AFTER a test's response was received -- are reported as notices in
// TestReport.OutsideTestMisses with ONE Info summary line (matching the released version)
// and never fail a set whose tests passed on their own calls. A call made
// before the set's first test (BeforeSet, non-Held) fails the set when
// KEPLOY_PROVEN=1 (matching the released version and main) and is notice-only otherwise.
//
// Calls made INSIDE a test BEFORE that test's response was received that
// keploy decided only after that test's end was read (models.UnmatchedCall.Late,
// including TrailsOf calls carrying an earlier test's bound variable) stay red
// in setCalls.failing() and fail the set, named under the test they were made
// in (MadeIn). Classification follows the time the call was made relative to
// when the test's response was received, not which window decided the miss.
// A miss of the set's background (models.UnmatchedCall.Background) counts
// against no set.

// setCalls holds the set-level calls of the set RunTestSet is running:
// before-response Late in-test misses (and, when KEPLOY_PROVEN=1, BeforeSet
// startup misses) fail the set via failing(), while outside-of-test,
// post-response, and Held misses are reported via outside() in
// TestReport.OutsideTestMisses. Reset as each set begins.
type respTiming struct {
	at          time.Time
	uncertainty time.Duration
}

type setCalls struct {
	mu    sync.Mutex
	calls []models.UnmatchedCall
	// after are the calls the set's end read returned, made after its last
	// test, that no mock answered, kept for its report (outside), with the
	// proven switch on or off.
	after []models.UnmatchedCall
	// last is the test whose end was read last in the set (takeOf; "" after
	// the set's end read): the test a call made between two tests was made
	// after.
	last string
	// respAt records the instant keploy received each test's response (in agent
	// clock) along with the clock-offset uncertainty (half the best RTT), keyed
	// by test name. Calls with ArrivalAt proven strictly before respAt - unc
	// are before-response; calls after or inside the uncertainty window are
	// notice-only.
	respAt map[string]respTiming
	// reqSentAt records the instant keploy started sending each test's request
	// to the application (in agent clock) along with clock-offset uncertainty.
	// A miss arriving strictly before reqSentAt - unc occurred before the test
	// request reached the app and belongs to the preceding gap, never turning
	// the newly opened test red.
	reqSentAt map[string]respTiming
	// claimedIdx records indices in calls that RunTestSet claimed as
	// before-response Late recorded-value mismatches into TestReport.UnclaimedCalls
	// under default exact matching (!provenswitch.On()), so outside(false) omits
	// ONLY those exact calls while keeping every other late call (including calls
	// kept green by the exact plan gate).
	claimedIdx map[int]bool
	// reattributedIdx records indices in calls that were reattributed back onto
	// their owning test's TestResult.FailureInfo.UnmatchedCalls at set end on
	// the strength of a kernel receive timestamp inside that test's
	// [reqSentAt, respAt) window, so outside() omits them without losing them.
	reattributedIdx map[int]bool
	// order records test names in the order they ran during the current set so
	// kernel-proven straggler misses arriving in a later window can be matched
	// back to the exact test whose [reqSentAt, respAt) window contained them.
	order []string
	// piiRelaxedIdx records indices in calls whose owning test was already
	// PII-masked relaxed before a subsequent retry cycle cleared that test's
	// current-cycle relaxation, so a later unmasked retry cycle cannot
	// retroactively turn an earlier cycle's relaxed late call red.
	piiRelaxedIdx map[int]bool
	// piiRelaxedBefore records the agent-clock cutoff when a PII-relaxed test
	// cleared its relaxation for a fresh retry cycle, so late calls of that
	// earlier cycle that arrive after the cycle boundary (At < cutoff) are also
	// preserved as relaxed without excusing any call made in the new cycle.
	piiRelaxedBefore map[string]time.Time
}

// setsCall reports whether c is the set's, no test's: made before the set's
// first test (models.UnmatchedCall.BeforeSet), held by a parser for a later
// test's recording that none answered (models.UnmatchedCall.Held), made
// between two tests (models.UnmatchedCall.Between), or made in an earlier
// test and decided after its end was read (models.UnmatchedCall.Late).
func setsCall(c models.UnmatchedCall) bool {
	return c.BeforeSet || c.Held || c.Between || c.Late
}

// trailsAnotherTest reports whether c explicitly trails an earlier test via
// TrailsOf (naming a test other than the one whose end is currently being
// read). Such a call is attributed to that earlier test and never blamed on
// the following test.
func trailsAnotherTest(c models.UnmatchedCall, test string) bool {
	return c.TrailsOf != "" && c.TrailsOf != test
}

// agentTime translates a local wall-clock instant onto the agent's clock using
// the measured AgentClockOffset and returns its uncertainty (half the best
// round-trip time), or returns (local, 0) when running against an in-process
// harness or an agent that does not send X-Keploy-Agent-Clock-Ns.
func (r *Replayer) agentTime(local time.Time) (time.Time, time.Duration) {
	if r == nil || r.instrumentation == nil || local.IsZero() {
		return local, 0
	}
	if cr, ok := r.instrumentation.(pkg.AgentClockOffsetReader); ok {
		if off, unc, synced := cr.AgentClockOffset(); synced {
			if unc < 0 {
				unc = 0
			}
			return local.Add(off), unc
		}
	}
	return local, 0
}

// reset forgets the previous set's calls and response timestamps.
func (s *setCalls) reset() {
	s.mu.Lock()
	s.calls, s.after, s.last, s.respAt, s.reqSentAt, s.claimedIdx, s.reattributedIdx, s.order, s.piiRelaxedIdx, s.piiRelaxedBefore = nil, nil, "", nil, nil, nil, nil, nil, nil, nil
	s.mu.Unlock()
}

func (s *setCalls) recordTestOrderLocked(test string) {
	if test == "" {
		return
	}
	if i := slices.Index(s.order, test); i >= 0 {
		s.order = append(s.order[:i], s.order[i+1:]...)
	}
	s.order = append(s.order, test)
}

// markPIIMaskedRelaxedFor preserves PII-masked relaxation on any already-filed
// late calls owned by test (and any prior-cycle call proven made before cutoff)
// before a subsequent retry cycle clears test's current-cycle relaxation.
func (s *setCalls) markPIIMaskedRelaxedFor(test string, cutoff time.Time) {
	if test == "" {
		return
	}
	s.mu.Lock()
	for i, c := range s.calls {
		if lateCallOwner(c) == test {
			if s.piiRelaxedIdx == nil {
				s.piiRelaxedIdx = make(map[int]bool)
			}
			s.piiRelaxedIdx[i] = true
		}
	}
	if !cutoff.IsZero() {
		if s.piiRelaxedBefore == nil {
			s.piiRelaxedBefore = make(map[string]time.Time)
		}
		if prev := s.piiRelaxedBefore[test]; prev.IsZero() || cutoff.After(prev) {
			s.piiRelaxedBefore[test] = cutoff
		}
	}
	s.mu.Unlock()
}

// clearResponseReceived removes any recorded response timestamp for test before
// a new execution (such as a retry cycle) starts so a previous cycle's
// timestamp can never excuse a call made during a retried run.
func (s *setCalls) clearResponseReceived(test string) {
	if test == "" {
		return
	}
	s.mu.Lock()
	delete(s.respAt, test)
	delete(s.reqSentAt, test)
	s.mu.Unlock()
}

// noteRequestSent records the instant keploy began sending test's request (and
// optional clock uncertainty) so calls proven to arrive before the request was
// handed to the application are classified as between-tests calls rather than
// blamed on test.
func (s *setCalls) noteRequestSent(test string, at time.Time, unc ...time.Duration) {
	if test == "" || at.IsZero() {
		return
	}
	var u time.Duration
	if len(unc) > 0 && unc[0] > 0 {
		u = unc[0]
	}
	s.mu.Lock()
	if s.reqSentAt == nil {
		s.reqSentAt = make(map[string]respTiming)
	}
	s.reqSentAt[test] = respTiming{at: at, uncertainty: u}
	s.recordTestOrderLocked(test)
	s.mu.Unlock()
}

// provenBeforeRequestSentLocked reports whether call c has a proven arrival
// timestamp (c.ArrivalAt) after the previously ended test's response and not
// proven after test's request was sent (before reqSentAt on a shared clock, or
// before reqSentAt + uncertainty when clock uncertainty is non-zero). A call
// arriving before reqSentAt or inside the clock uncertainty around reqSentAt
// becomes a between-tests notice rather than turning test red, matching
// provenBeforeResponseLocked on the response side.
func (s *setCalls) provenBeforeRequestSentLocked(c models.UnmatchedCall, test string) bool {
	if !c.ArrivalAt || test == "" || s.last == "" || c.At.IsZero() || s.reqSentAt == nil {
		return false
	}
	prevResp, ok := s.respAt[s.last]
	if !ok || prevResp.at.IsZero() {
		return false
	}
	if prevResp.uncertainty > 0 {
		if c.At.Before(prevResp.at.Add(-prevResp.uncertainty)) {
			return false
		}
	} else if c.At.Before(prevResp.at) {
		return false
	}
	rt, ok := s.reqSentAt[test]
	if !ok || rt.at.IsZero() {
		return false
	}
	if rt.uncertainty > 0 {
		return c.At.Before(rt.at.Add(rt.uncertainty))
	}
	return c.At.Before(rt.at)
}

// noteResponseReceived records the instant keploy received test's response (and
// optional clock uncertainty) so calls can be classified by whether they were
// proven made before response receipt minus clock uncertainty.
func (s *setCalls) noteResponseReceived(test string, at time.Time, unc ...time.Duration) {
	if test == "" || at.IsZero() {
		return
	}
	var u time.Duration
	if len(unc) > 0 && unc[0] > 0 {
		u = unc[0]
	}
	s.mu.Lock()
	if s.respAt == nil {
		s.respAt = make(map[string]respTiming)
	}
	s.respAt[test] = respTiming{at: at, uncertainty: u}
	if !slices.Contains(s.order, test) {
		s.order = append(s.order, test)
	}
	s.mu.Unlock()
}

// provenAfterResponseLocked reports whether call c has a kernel-proven
// call-arrival timestamp (c.ArrivalAt && c.KernelArrivalAt) strictly after
// test's response plus clock uncertainty. A timestamp taken in our own process
// is never proof that a call was sent after the response; without a kernel
// receive timestamp (non-Linux, wrapped or proxy-terminated TLS connection,
// Recvmsg error, or SO_TIMESTAMPNS unavailable), the miss stays in its test.
func (s *setCalls) provenAfterResponseLocked(c models.UnmatchedCall, test string) bool {
	if !c.ArrivalAt || !c.KernelArrivalAt || test == "" || c.At.IsZero() || s.respAt == nil {
		return false
	}
	rt, ok := s.respAt[test]
	if !ok || rt.at.IsZero() {
		return false
	}
	if rt.uncertainty > 0 {
		return c.At.After(rt.at.Add(rt.uncertainty))
	}
	return c.At.After(rt.at)
}

// provenInsideTestLocked reports whether call c has a kernel-proven receive
// timestamp strictly inside owner's [reqSentAt + unc, respAt - unc) execution
// window. Without a kernel receive timestamp, or when owner has no recorded
// request-send timestamp and c does not explicitly name owner, it returns
// false so genuine between-tests calls are never pulled into a test.
func (s *setCalls) provenInsideTestLocked(c models.UnmatchedCall, owner string) bool {
	if !c.ArrivalAt || !c.KernelArrivalAt || owner == "" || c.At.IsZero() || s.respAt == nil {
		return false
	}
	respT, ok := s.respAt[owner]
	if !ok || respT.at.IsZero() {
		return false
	}
	if !c.At.Before(respT.at.Add(-respT.uncertainty)) {
		return false
	}
	if s.reqSentAt != nil {
		if reqT, hasReq := s.reqSentAt[owner]; hasReq && !reqT.at.IsZero() {
			return !c.At.Before(reqT.at.Add(reqT.uncertainty))
		}
	}
	// When reqSentAt was not recorded (e.g. a synthetic unit test), never
	// infer an unnamed call; require c to explicitly name owner and fall
	// after any preceding test's response.
	if c.MadeIn != owner && c.TrailsOf != owner && c.Marked.Test != owner {
		return false
	}
	if idx := slices.Index(s.order, owner); idx > 0 {
		if prevResp, ok := s.respAt[s.order[idx-1]]; ok && !prevResp.at.IsZero() {
			if !c.At.After(prevResp.at.Add(prevResp.uncertainty)) {
				return false
			}
		}
	}
	return true
}

// kernelOwnerTestLocked returns the earlier completed test (never currentTest)
// whose [reqSentAt + unc, respAt - unc) execution window contains c's kernel
// receive timestamp. Returns "" when c has no kernel receive timestamp or does
// not fall strictly inside any earlier test's window.
func (s *setCalls) kernelOwnerTestLocked(c models.UnmatchedCall, currentTest string) string {
	if c.Answer != "" || c.BeforeSet || c.Held || !c.ArrivalAt || !c.KernelArrivalAt || c.At.IsZero() {
		return ""
	}
	if owner := lateCallOwner(c); owner != "" && owner != currentTest {
		if s.provenInsideTestLocked(c, owner) {
			return owner
		}
	}
	for i := len(s.order) - 1; i >= 0; i-- {
		cand := s.order[i]
		if cand == "" || cand == currentTest {
			continue
		}
		if s.reqSentAt == nil {
			continue
		}
		if reqT, ok := s.reqSentAt[cand]; !ok || reqT.at.IsZero() {
			continue
		}
		if s.provenInsideTestLocked(c, cand) {
			return cand
		}
	}
	return ""
}

// lateCallOwner returns the test that owns a late or trailing call.
func lateCallOwner(c models.UnmatchedCall) string {
	if c.MadeIn != "" {
		return c.MadeIn
	}
	if c.TrailsOf != "" {
		return c.TrailsOf
	}
	return c.Marked.Test
}

// provenBeforeResponseLocked reports whether call c has a proven call-arrival
// timestamp (c.ArrivalAt) strictly before its owner's response minus clock
// uncertainty. Anything missing ArrivalAt, missing a response timestamp, tied
// at respAt, or inside the clock uncertainty window returns false (unclear ->
// listed as a notice, never fails the set in default mode).
func (s *setCalls) provenBeforeResponseLocked(c models.UnmatchedCall) bool {
	if !c.ArrivalAt || c.At.IsZero() || s.respAt == nil {
		return false
	}
	owner := lateCallOwner(c)
	if owner == "" {
		return false
	}
	rt, ok := s.respAt[owner]
	if !ok || rt.at.IsZero() {
		return false
	}
	return c.At.Before(rt.at.Add(-rt.uncertainty))
}

// callOwner returns the single canonical test that owns a late or trailing
// call c: TrailsOf (when trailing another test than the reading test) always
// takes precedence over MadeIn and Marked.Test so a trailing call of test-1
// marked under test-2's view is never misattributed to test-2.
func callOwner(c models.UnmatchedCall, test, last string) string {
	if trailsAnotherTest(c, test) {
		return c.TrailsOf
	}
	if c.MadeIn != "" {
		return c.MadeIn
	}
	if c.Marked.Test != "" {
		return c.Marked.Test
	}
	if c.TrailsOf != "" {
		return c.TrailsOf
	}
	return last
}

// splitKeptOutside separates calls taken by setCalls into before-response Late
// in-test failures (counted under during_tests in keptInside) and true
// outside-of-test notices (counted under outside_tests).
func splitKeptOutside(calls []models.UnmatchedCall) (inTest, outside []models.UnmatchedCall) {
	for _, c := range calls {
		if c.Late && !c.Held {
			inTest = append(inTest, c)
		} else {
			outside = append(outside, c)
		}
	}
	return inTest, outside
}

// keepAfter keeps calls, those the set's end read returned as made after its
// last test, for the set's report, which names those that are misses and
// fail nothing (outside).
func (s *setCalls) keepAfter(calls []models.UnmatchedCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.after = append(s.after, calls...)
}

// outside is the set's calls outside every test that no mock answered and that
// fail nothing (TestReport.OutsideTestMisses): calls made before the first
// test (BeforeSet, when !proven or non-data-plane), between two tests
// (Between), after the last test (keepAfter), held by a parser for a later
// test (Held, matching the released version), calls made after a test's response was
// received, and any non-data-plane call (DNS, background). Calls that fail the
// set via failing() (before-response Late in-test calls, and BeforeSet calls
// when proven) are excluded.
func (s *setCalls) outside(proven bool) []models.UnmatchedCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []models.UnmatchedCall
	for i, c := range s.calls {
		if c.Answer != "" || s.reattributedIdx[i] {
			continue
		}
		if c.Late && !c.Held {
			if proven && c.CountsAgainstTest() {
				continue
			}
			if !proven && s.claimedIdx[i] {
				continue
			}
		}
		if proven && c.BeforeSet && !c.Held && c.CountsAgainstTest() {
			continue
		}
		out = append(out, c)
	}
	for _, c := range s.after {
		if c.Answer != "" {
			continue
		}
		if c.Late && !c.Held && proven && c.CountsAgainstTest() {
			continue
		}
		out = append(out, c)
	}
	return out
}

// lateInTestCalls returns all unanswered Late (!Held) calls recorded across
// the set (both in s.calls and s.after), regardless of whether they were
// claimed, reattributed, or proven, so LearnCleanTracker can retroactively
// dirty their owning test even when a refusal arrived after the final test.
func (s *setCalls) lateInTestCalls() []models.UnmatchedCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []models.UnmatchedCall
	for _, c := range s.calls {
		if c.Answer == "" && c.Late && !c.Held {
			out = append(out, c)
		}
	}
	for _, c := range s.after {
		if c.Answer == "" && c.Late && !c.Held {
			out = append(out, c)
		}
	}
	return out
}

// take keeps the calls of read, a read that is no test's end (the set's end),
// that are the set's (setsCall), and returns the others.
func (s *setCalls) take(read []models.UnmatchedCall) []models.UnmatchedCall {
	return s.takeOf(read, "")
}

// takeOf keeps the calls of read, the read of test's end ("" for the set's
// end), that are the set's (setsCall), and returns the others: the test's
// own. A call made between two tests is named with the test read before it
// (MadeAfter) and test (MadeBefore); so is a call made in an earlier test
// (Late), and named under the test read before it when no mark named the
// test it was made in (MadeIn).
func (s *setCalls) takeOf(read []models.UnmatchedCall, test string) []models.UnmatchedCall {
	rest, _ := s.takeOfSplit(read, test)
	return rest
}

// takeOfSplit is takeOf returning both the test's own calls (rest) and the
// outside-test calls taken into s (taken). Calls are classified by when they
// were made relative to when the test's response was received, not by which
// window decided their miss:
//   - made BEFORE the test's response was received -> stays in-test / Late (red)
//   - made AFTER the test's response was received -> notice-only outside-test
func (s *setCalls) takeOfSplit(read []models.UnmatchedCall, test string) (rest, taken []models.UnmatchedCall) {
	return s.takeOfSplitAt(read, test, time.Time{})
}

// takeOfSplitAt is takeOfSplit with answeredAt (when test's answer finished,
// before serveExactPool moved the agent off test's view): an unflagged
// MissOutsideTest recorded at or after answeredAt was made right after test's
// answer (MadeAfter = test, MadeBefore = ""), never before test.
func (s *setCalls) takeOfSplitAt(read []models.UnmatchedCall, test string, answeredAt time.Time) (rest, taken []models.UnmatchedCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range read {
		if c.BeforeSet || c.Held {
			s.calls = append(s.calls, c)
			taken = append(taken, c)
			continue
		}

		// A miss whose kernel SO_TIMESTAMPNS receive time falls strictly
		// inside an earlier completed test's [reqSentAt, respAt) window was
		// sent by that earlier test before it answered, even if parser
		// dispatch lagged past serveExactPool/GetMockErrors and caused the
		// proxy to label it MissOutsideTest/Between or let it land in the
		// next test's open window.
		if owner := s.kernelOwnerTestLocked(c, test); owner != "" {
			c.Between = false
			c.BeforeSet = false
			c.Late = true
			c.MadeIn = owner
			if c.Kind == models.MissOutsideTest && c.Recorded == 0 {
				c.Kind = models.MissInTest
			}
			if c.MadeAfter == "" {
				c.MadeAfter = s.last
			}
			if c.MadeBefore == "" {
				c.MadeBefore = test
			}
			s.calls = append(s.calls, c)
			taken = append(taken, c)
			continue
		}

		// An unflagged MissOutsideTest arriving during a test's end read
		// (test != "") was normally made outside every test. However, when
		// serveExactPool moves the agent off test's view right after HTTP 200
		// while a pre-response call is still entering parser dispatch,
		// MarkCallRound tags it MissOutsideTest even though it still lands in
		// test's own open capture window. When its Linux kernel SO_TIMESTAMPNS
		// timestamp proves it arrived inside [reqSentAt+unc, respAt-unc) of
		// test, keep it in test's own misses instead of evicting it as Between.
		if c.Answer == "" && !c.Between && !c.Late && !trailsAnotherTest(c, test) && c.Kind == models.MissOutsideTest {
			if test != "" && s.provenInsideTestLocked(c, test) {
				if c.Recorded == 0 {
					c.Kind = models.MissInTest
				}
				rest = append(rest, c)
				continue
			}
			if test == "" {
				c.Between = false
				rest = append(rest, c)
				continue
			}
			if !answeredAt.IsZero() && !c.At.IsZero() && !c.At.Before(answeredAt) {
				c.Between = true
				c.MadeAfter, c.MadeBefore = test, ""
			} else if s.last != "" {
				c.Between = true
				c.MadeAfter, c.MadeBefore = s.last, test
			} else {
				c.BeforeSet = true
			}
			s.calls = append(s.calls, c)
			taken = append(taken, c)
			continue
		}

		// A miss arriving at the set-end read (test == "") stamped under a
		// test's view (MissInTest / MissExtraCall / Marked.Test, never an
		// answered report): made before that test's response was received ->
		// Late (fails the set); proven after its response -> after-last-test notice.
		if test == "" && c.Answer == "" && !c.Between && !c.Late &&
			(c.Kind == models.MissInTest || c.Kind == models.MissExtraCall || c.Marked.Test != "") {
			owner := callOwner(c, test, s.last)
			if s.provenAfterResponseLocked(c, owner) {
				c.Kind = models.MissOutsideTest
				c.TrailsOf = ""
				rest = append(rest, c)
				continue
			}
			c.Late = true
			c.MadeIn = owner
		}

		// A miss arriving in test's own read (not already tagged Between/Late/
		// TrailsOf, and never an answered report) that has a proven call-arrival
		// timestamp strictly after test's response plus clock uncertainty is a
		// post-response notice, never charged to test.
		if test != "" && c.Answer == "" && !c.Between && !c.Late && !trailsAnotherTest(c, test) {
			if s.provenAfterResponseLocked(c, test) {
				c.Between = true
				c.Late = false
				c.TrailsOf = ""
				c.Kind = models.MissOutsideTest
				c.MadeAfter = test
				s.calls = append(s.calls, c)
				taken = append(taken, c)
				continue
			}
			if s.provenBeforeRequestSentLocked(c, test) {
				c.Late = false
				c.TrailsOf = ""
				c.Kind = models.MissOutsideTest
				if s.last != "" {
					c.Between = true
					c.MadeAfter, c.MadeBefore = s.last, test
				} else {
					c.BeforeSet = true
				}
				s.calls = append(s.calls, c)
				taken = append(taken, c)
				continue
			}
		}

		if setsCall(c) || (c.Answer == "" && trailsAnotherTest(c, test)) {
			if c.Answer == "" && (c.Late || (trailsAnotherTest(c, test) && (!c.Between || c.ArrivalAt))) {
				owner := callOwner(c, test, s.last)
				if s.provenAfterResponseLocked(c, owner) {
					c.Late = false
					c.TrailsOf = ""
					c.Kind = models.MissOutsideTest
					if test == "" {
						c.Between = false
						rest = append(rest, c)
						continue
					}
					c.Between = true
					c.MadeAfter = owner
					c.MadeBefore = test
					s.calls = append(s.calls, c)
					taken = append(taken, c)
					continue
				}
				c.Between = false
				c.Late = true
				c.MadeIn = owner
				if c.Kind == models.MissOutsideTest && c.Recorded == 0 {
					c.Kind = models.MissInTest
				}
				if c.MadeAfter == "" {
					c.MadeAfter = s.last
				}
				if c.MadeBefore == "" {
					c.MadeBefore = test
				}
			} else if c.Between {
				c.MadeAfter, c.MadeBefore = s.last, test
			}
			s.calls = append(s.calls, c)
			taken = append(taken, c)
			continue
		}
		rest = append(rest, c)
	}
	s.last = test
	return rest, taken
}

// failing is the set's calls that still fail it: before-response Late in-test
// calls (made inside a test before its response was received and decided after
// its end), and -- when KEPLOY_PROVEN=1 -- calls made before the set's first
// test (BeforeSet, non-Held), data-plane only. Without KEPLOY_PROVEN=1,
// BeforeSet calls are report-only in TestReport.OutsideTestMisses alongside
// Between, after-last-test, post-response, and Held calls.
func (s *setCalls) failing() []models.UnmatchedCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	proven := provenswitch.On()
	var fail []models.UnmatchedCall
	for i, c := range s.calls {
		if s.reattributedIdx[i] {
			continue
		}
		if (c.Late || (proven && c.BeforeSet)) && !c.Held {
			fail = append(fail, c)
		}
	}
	return dataPlaneCalls(fail)
}

// reattributeKernelCalls moves unclaimed, non-held Late misses whose kernel
// SO_TIMESTAMPNS receive timestamp proves they arrived strictly inside their
// owning test's [reqSentAt, respAt) execution window back onto that test's
// TestResult.FailureInfo.UnmatchedCalls and marks them reattributed so
// outside() does not also report them in TestReport.OutsideTestMisses.
func (s *setCalls) reattributeKernelCalls(testCaseResults []models.TestResult, onAttach func(owner string, c models.UnmatchedCall)) bool {
	if len(testCaseResults) == 0 {
		return false
	}
	idxByTest := make(map[string]int, len(testCaseResults))
	for i := range testCaseResults {
		if id := testCaseResults[i].TestCaseID; id != "" {
			idxByTest[id] = i
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	mutated := false
	for i, c := range s.calls {
		if c.Answer != "" || !c.Late || c.Held || s.claimedIdx[i] || s.reattributedIdx[i] {
			continue
		}
		if !c.ArrivalAt || !c.KernelArrivalAt {
			continue
		}
		owner := lateCallOwner(c)
		if !s.provenInsideTestLocked(c, owner) {
			continue
		}
		idx, ok := idxByTest[owner]
		if !ok {
			continue
		}
		attached := c
		attached.Late = false
		attached.Between = false
		attached.BeforeSet = false
		attached.MadeIn = ""
		attached.MadeAfter = ""
		attached.MadeBefore = ""
		testCaseResults[idx].FailureInfo.UnmatchedCalls = append(testCaseResults[idx].FailureInfo.UnmatchedCalls, attached)
		if onAttach != nil {
			onAttach(owner, attached)
		}
		if s.reattributedIdx == nil {
			s.reattributedIdx = make(map[int]bool)
		}
		s.reattributedIdx[i] = true
		mutated = true
	}
	return mutated
}

// hasLate reports whether any Late (non-Held) call has already been recorded
// for this set.
func (s *setCalls) hasLate() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.calls {
		if c.Late && !c.Held {
			return true
		}
	}
	return false
}

// failingBeforeResponseForPlan returns Late (non-Held) calls whose ArrivalAt
// is true and strictly before their owner's response minus clock uncertainty,
// AND that pass the set's exact-plan counterpart gate (same rule as in-test
// verdicts: owned by the test, not a worker mock, unconsumed, unique free
// same-call counterpart, non-concurrent test). When plan is nil, nothing is
// returned (unclear -> notice only). When claim is true, the returned calls'
// indices are marked claimed so outside(false) omits ONLY those exact calls.
func (s *setCalls) failingBeforeResponseForPlan(plan *exactPlan, totalConsumed map[string]models.MockState, lookup map[string]mockDisplayInfo, claim bool) []models.UnmatchedCall {
	if plan == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var fail []models.UnmatchedCall
	for i, c := range s.calls {
		if !c.Late || c.Held || s.piiRelaxedIdx[i] || !s.provenBeforeResponseLocked(c) {
			continue
		}
		owner := lateCallOwner(c)
		if owner == "" {
			continue
		}
		if cutoff := s.piiRelaxedBefore[owner]; !cutoff.IsZero() && c.ArrivalAt && c.At.Before(cutoff) {
			continue
		}
		if recordedValueMismatchCountForTest(plan, owner, []models.UnmatchedCall{c}, totalConsumed, lookup) == 0 {
			continue
		}
		fail = append(fail, c)
		if claim {
			if s.claimedIdx == nil {
				s.claimedIdx = make(map[int]bool)
			}
			s.claimedIdx[i] = true
		}
	}
	return fail
}

// answers is the set's calls that were answered (models.UnmatchedCall.Answer,
// proven switch), in the order they were read: the set's answers, which fail
// nothing (TestReport.SetAnswers).
func (s *setCalls) answers() []models.UnmatchedCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, answers := splitAnswers(s.calls)
	return answers
}

// setCallsWhy says why the set's calls fail it, naming each: those made
// before the set's first test, and those a parser held for a later test's
// recording that none answered (models.UnmatchedCall.Held), wherever they
// were made.
func setCallsWhy(calls []models.UnmatchedCall) string {
	var before, held, between, late []string
	for _, c := range calls {
		switch {
		case c.Held:
			held = append(held, describeUnclaimed(c))
		case c.Late:
			late = append(late, describeUnclaimed(c)+" ("+lateWhere(c)+")")
		case c.Between:
			between = append(between, describeUnclaimed(c)+" ("+betweenWhere(c)+")")
		default:
			before = append(before, describeUnclaimed(c))
		}
	}
	var why []string
	if len(before) > 0 {
		why = append(why, fmt.Sprintf("the application made %d call(s) before the set's first test that no mock answered: %s",
			len(before), strings.Join(before, "; ")))
	}
	if len(between) > 0 {
		why = append(why, fmt.Sprintf("the application made %d call(s) between two tests that no mock answered (%s): %s",
			len(between), models.KindOutsideEveryTest, strings.Join(between, "; ")))
	}
	if len(late) > 0 {
		why = append(why, fmt.Sprintf("the application made %d call(s) in a test that no mock answered and keploy decided only after that test ended, so no test is charged (%s): %s",
			len(late), models.KindOutsideEveryTest, strings.Join(late, "; ")))
	}
	if len(held) > 0 {
		why = append(why, fmt.Sprintf("the application made %d call(s) that keploy held for a later test's recording, which no test of the set answered: %s",
			len(held), strings.Join(held, "; ")))
	}
	return strings.Join(why, "; ")
}

// notOutsideEveryTest is the calls of calls the replay does not fail the set
// with as calls outside every test (models.UnmatchedCall.OutsideEveryTest),
// in order: made before the set's first test, or held for a later test's
// recording.
func notOutsideEveryTest(calls []models.UnmatchedCall) []models.UnmatchedCall {
	var rest []models.UnmatchedCall
	for _, c := range calls {
		if !c.OutsideEveryTest() {
			rest = append(rest, c)
		}
	}
	return rest
}

// joinWhy is why and more, each a reason the set fails for, joined as the
// set's reason joins them.
func joinWhy(why, more string) string {
	if why == "" {
		return more
	}
	return why + "; " + more
}

// failedOutsideOnly reports whether the replay failed a set it ended status,
// with the calls unclaimed charged to the set, for its calls outside every
// test alone (models.TestReport.OutsideOnly): the set is FAILED, one of
// unclaimed is such a call, whyWithout (the set's reason with those calls
// left out) is empty, and without them the set ends as its tests' verdicts
// end it (endsAsTests: those calls turned a PASSED set FAILED, or a test of
// it failed).
func failedOutsideOnly(status models.TestSetStatus, unclaimed []models.UnmatchedCall, endsAsTests bool, whyWithout string) bool {
	return status == models.TestSetStatusFailed && endsAsTests && whyWithout == "" &&
		slices.ContainsFunc(unclaimed, models.UnmatchedCall.OutsideEveryTest)
}

// betweenWhere says between which tests c, a call made Between two, was
// made.
func betweenWhere(c models.UnmatchedCall) string {
	if c.MadeAfter == "" {
		return "made before test " + c.MadeBefore + " began"
	}
	if c.MadeBefore == "" {
		return "made after test " + c.MadeAfter + " ended"
	}
	return "made after test " + c.MadeAfter + " ended and before test " + c.MadeBefore + " began"
}

// lateWhere says where c, a call made in a test and decided after its end
// (Late), was made, and which test's read took it.
func lateWhere(c models.UnmatchedCall) string {
	where := "made in a test of the set"
	if c.MadeIn != "" {
		where = "made in test " + c.MadeIn
	}
	where += ", decided after that test ended"
	if c.MadeBefore != "" {
		where += ", read at test " + c.MadeBefore + "'s end"
	}
	return where
}

// withSetRecordings is calls, each a call that fails the run outside every
// test (a set's own, or one an earlier set made), with what their set's
// recordings hold of the shape of each that names no closest recording and
// whose match phase compared no recording of its shape
// (models.UnmatchedCall.NeedsSetRecorded, into SetRecorded). Such a call's matcher read one test's
// window and the session's, less what was spent: a call whose shape the set
// recorded only in another test's window found none there. So the set's
// every recording is read (eachSetMock: each test's and the session's, as
// recorded, one at a time), once, and only when such a call is there. A read
// that fails sets nothing: no call then says the set has none.
func (r *Replayer) withSetRecordings(ctx context.Context, testSetID string, calls []models.UnmatchedCall) []models.UnmatchedCall {
	needs := models.UnmatchedCall.NeedsSetRecorded
	if !slices.ContainsFunc(calls, needs) {
		return calls
	}
	seen := map[models.RecordedCall]bool{}
	var recorded []models.RecordedCall
	err := r.eachSetMock(ctx, testSetID, true, func(m *models.Mock, _ bool) {
		if m == nil || (m.Kind != models.HTTP && m.Kind != models.Mongo) {
			return
		}
		if rc := models.RecordedCallOf(m); !seen[rc] {
			seen[rc] = true
			recorded = append(recorded, rc)
		}
	})
	if err != nil {
		r.logger.Debug("keploy could not read the test set's recordings, so a call outside every test does not say whether the set has one of its shape",
			zap.String("test-set", testSetID), zap.Error(err))
		return calls
	}
	out := slices.Clone(calls)
	for i := range out {
		if needs(out[i]) {
			out[i].SetRecorded = models.SetShapeRecordings(out[i], recorded)
		}
	}
	return out
}

// betweenFacts is what keploy knows of the recording closest to c, a call
// made Between two tests: its name and the fields c differs from it in, each
// in its shape (models.FieldShapes, never a value); with none named, what
// keploy knows of the set's recordings of its shape
// (UnmatchedCall.ShapeRecordings): that it has some and c matches none, that
// it has none, or, when keploy cannot tell, only that none came close.
func betweenFacts(c models.UnmatchedCall) string {
	differs := models.FieldShapes(c.Differs)
	switch {
	case c.ClosestMock != "" && len(differs) > 0:
		return "the closest recording is " + c.ClosestMock + ", which it differs from in " + strings.Join(differs, ", ")
	case c.ClosestMock != "":
		return "the closest recording is " + c.ClosestMock + ", which it does not match"
	}
	switch c.ShapeRecordings() {
	case models.RecordedShape:
		return "the set has recordings of this call's shape, and it matches none of them"
	case models.RecordedNone:
		return "no recording of this call in the set"
	}
	return "no recording came close to this call, and keploy cannot tell whether the set has one of its shape"
}

// betweenNextStep is the one next step for c, a call outside every test,
// chosen from its facts (betweenFacts): the set is recorded again with no
// condition only when keploy knows it has no recording of c's shape
// (models.RecordedNone); with one that came close, recordings of its shape,
// or a phase that says neither, it is recorded again if the application
// changed the call on purpose. set is the test set whose call it is, ""
// for an earlier set's call in a run that ran no such set, and record the
// command that records set again in its place (recordAgainCommand), with
// where it moves the set's recordings. record has no command when keploy
// cannot print one: for set "", the set that made the call
// is recorded again with the command that recorded it, which keploy cannot
// name; for a set the hooks say is recorded again with no command the user
// runs (SetRecordAgainer), it is their step in words (record.Say); for a set
// whose name keploy record would not record under, set is recorded again
// under its own name with the command that recorded it.
func betweenNextStep(c models.UnmatchedCall, set string, record utils.RecordAgain) string {
	if record.Command == "" && set == "" {
		return "record the earlier test set that made this call again, with the command that recorded it; keploy cannot name that set, and recording this set again does not hold the call"
	}
	again := "record the test set again in its place: " + record.StepText()
	switch {
	case record.Command == "" && record.Say != "":
		again = record.Say
	case record.Command == "":
		again = "record the test set " + set + " again under its own name, with the command that recorded it; keploy cannot print a command that records it in its place"
	}
	if c.ClosestMock != "" || c.ShapeRecordings() != models.RecordedNone {
		return "if the application changed this call on purpose, " + again
	}
	return again
}

// recordAgainCommand is how testSetID is recorded again in its place
// (utils.RecordSetAgain): the command moves the set's folder out of the
// run's keploy folder, into the run's own folder of keploy-replaced beside it
// (named by the run's id, so nothing is removed or overwritten), then keploy
// record records under the set's name with the application's command and the
// keploy folder and keploy.yml the run read, each word quoted for a POSIX
// shell. No command when keploy cannot name the set's folder, or when no set
// is running (no run id to name the folder by). For a set the run names, the
// hooks' answer stands in place of that command when they give one
// (SetRecordAgainer): a set kept where the replay runs is recorded again
// there, never by a command for the folder the replay read.
func (r *Replayer) recordAgainCommand(testSetID string) utils.RecordAgain {
	if a, ok := r.hookImpl.(SetRecordAgainer); ok && testSetID != "" {
		if record, says := a.RecordSetAgain(testSetID); says {
			return record
		}
	}
	if r.config == nil {
		return utils.RecordAgain{}
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	return utils.RecordSetAgain(r.config.Path, r.config.ConfigPath, cwd, testSetID, r.setRunID, utils.RedactCommandLine(r.config.Command))
}

// logSetCalls says, at ERROR, each of the set's calls that fails it. A call
// made between two tests is said in the documented form of a call outside
// every test (keploy's docs, "outside every test"): kind, the call's shape,
// between which tests, what keploy knows of its closest recording and the
// one next step, each a field of the line. So is a call made in a test and
// decided after its end (Late), with the test it was made in (made_in); a
// held one is said as held. Hooks that say calls outside every test
// themselves (OutsideCallsLogger) are handed those first, all at once, and
// the replay says none of them when the hooks said them.
func (r *Replayer) logSetCalls(testSetID string, calls []models.UnmatchedCall) {
	said := false
	if sayer, ok := r.hookImpl.(OutsideCallsLogger); ok {
		outside := slices.DeleteFunc(slices.Clone(calls), func(c models.UnmatchedCall) bool { return !c.OutsideEveryTest() })
		if len(outside) > 0 {
			said = sayer.LogOutsideCalls(testSetID, outside, r.recordAgainCommand(testSetID))
		}
	}
	for _, c := range calls {
		if c.OutsideEveryTest() && said {
			continue
		}
		if c.OutsideEveryTest() {
			suffix := ""
			if provenswitch.On() {
				suffix = " (" + provenswitch.Env + "=1)"
			}
			msg := "test-set failed: the application made a call between two tests that no mock answered; it is outside every test, so it fails the set and no test" + suffix
			if c.Late || !c.Between {
				msg = "test-set failed: the application made a call in a test that no mock answered, and keploy decided it only after that test ended; it is charged to no test, so it fails the set and no test" + suffix
			}
			r.logger.Error(msg, r.outsideFields(testSetID, c.MadeIn, c)...)
			continue
		}
		msg := "test-set failed: the application made a call before its first test that no mock answered (KEPLOY_PROVEN=1)"
		next := "a call the application makes before the set's first test (as it starts, or while it waits for the set) is no test's; it changed or is new since the recording: fix the application, or re-record if the change is intended"
		if c.Held {
			msg = "test-set failed: keploy held a call of the application for a later test's recording, and no test of the set answered it (KEPLOY_PROVEN=1)"
			next = "a call held for a later test (a consumer's poll whose recorded answer came in a later test) found no recording there: the application's calls changed since the recording; fix the application, or re-record if the change is intended"
		}
		r.logger.Error(msg,
			zap.String("test-set", testSetID),
			zap.String("protocol", c.Protocol),
			zap.String("call", models.UnmatchedCallLogShape(c)),
			utils.PathTagField(c.PathTag),
			zap.String("destination", models.HostShape(c.Destination)), utils.HostTagField(c.HostTag),
			zap.Strings("differs", models.FieldShapes(c.Differs)),
			zap.String("next_step", next))
	}
}

// outsideFields is c, a call outside every test, in its documented form
// (keploy's docs, "outside every test"), as the fields of its ERROR line:
// kind, the test set whose call it is (testSetID), the call's shape, the test
// it was made in (madeIn) or between which tests, what keploy knows of its
// closest recording, what its match phase says of the set's recordings of
// its shape (recorded: models.RecordedShape, models.RecordedNone, or "") and
// the one next step.
func (r *Replayer) outsideFields(testSetID, madeIn string, c models.UnmatchedCall) []zap.Field {
	return []zap.Field{
		zap.String("kind", models.KindOutsideEveryTest),
		zap.String("test-set", testSetID),
		zap.String("protocol", c.Protocol),
		zap.String("call", models.UnmatchedCallLogShape(c)),
		utils.PathTagField(c.PathTag),
		zap.String("destination", models.HostShape(c.Destination)),
		utils.HostTagField(c.HostTag),
		zap.String("made_in", madeIn),
		zap.String("after", c.MadeAfter),
		zap.String("before", c.MadeBefore),
		zap.Time("at", c.At),
		zap.String("closest", c.ClosestMock),
		zap.Strings("differs", models.FieldShapes(c.Differs)),
		zap.String("recorded", c.ShapeRecordings()),
		zap.String("facts", betweenFacts(c)),
		zap.String("next_step", betweenNextStep(c, testSetID, r.recordAgainCommand(testSetID))),
	}
}
