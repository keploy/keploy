package replay

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
)

// testHold is what the mock prune kept for one held test (unanswered,
// failing, or obsolete): the test name, and how many of the set's mocks it
// holds.
type testHold struct {
	test string
	kept int
}

// holdNoAnswerMocks adds to keep, the prune's keep-set, the mocks each test in
// unanswered is served on its next replay, so the prune can run around the
// tests that got no answer instead of keeping the whole set for them:
//
//   - its mapping entry's names (mapped), when it has one;
//   - every mock of the set's mock file, either pool, that the agent serves
//     in its recorded window (servedInWindow): placed in it, in flight when it
//     began, a carry-over mock it releases, or one with no recorded time. The
//     session-pool mocks recorded in it are held too: replay serves those to
//     every test, and a recording whose recorder stated no lifetime has its
//     HTTP, Postgres and MySQL calls there;
//   - what it consumed before the error: the mocks consumers names it for (a
//     streaming test's pre-stream drain records them before its body read
//     can fail). This run's mapping has no entry of its own for it: every
//     no-answer path files its row before the mapping step.
//
// Not held: a per-test mock recorded outside every window and stating no
// lifetime, which lax mode (KEPLOY_STRICT_MOCK_WINDOW=0) promotes to the
// session pool and so serves to every test. No test's window places it, so
// the prune keeps it only when a test consumed it, as for a test that failed
// on its answer.
//
// A test that got no answer consumed nothing for want of an answer, not for
// want of need: these are the mocks the prune would otherwise delete although
// it still needs them (#4662). The set's mock file is read once, whatever the
// number of tests, one mock at a time where the store can (eachSetMock): only
// each held mock's name and kind are kept. When that read fails, or a test has
// no recorded window to hold, keep is left as it was and the error says why:
// the caller then holds the whole set, as before.
//
// carry is the run's carryOverAttribution, over testCases' recorded windows:
// its schedule places the calls in flight and the carry-over mocks. agent is
// how the agent said it served the set's windows (agentMockWindowWithKnown): its
// strict mock window mode and whether its load ran the carry-over lookahead
// (serveWindowOf).
func (r *Replayer) holdNoAnswerMocks(ctx context.Context, testSetID string, unanswered []string, testCases []*models.TestCase, carry *carryOverAttribution, agent models.MockWindowsSaid, mapped map[string][]models.MockEntry, consumers map[string][]string, keep map[string]models.MockState) ([]testHold, error) {
	held, _, err := r.holdTestMocks(ctx, testSetID, unanswered, testCases, carry, agent, mapped, consumers, keep, "unanswered")
	return held, err
}

func validateHoldWindows(tests []string, byName map[string]*models.TestCase) ([]models.TestWindow, error) {
	windows := make([]models.TestWindow, 0, len(tests))
	seen := make(map[string]struct{}, len(tests))
	for _, name := range tests {
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		// A window with no end is one the agent hands every per-test mock
		// to, which no hold can name.
		start, end := testWindowOf(byName[name])
		if start.IsZero() || end.IsZero() {
			return nil, fmt.Errorf("test %q has no recorded window to hold its mocks by", name)
		}
		windows = append(windows, models.TestWindow{TestCase: name, Start: start, End: end})
	}
	return windows, nil
}

// holdTestMocks adds to keep the mocks each test in tests is served on its next
// replay (recorded window, in-flight, carry-over/server-push release, expected
// mapping entry, and mocks consumed before failing), in a single mock-file walk.
// Returns each test's hold summary and the number of unique mocks added to keep.
// label names the held class in error messages ("unanswered" or "failing/obsolete").
func (r *Replayer) holdTestMocks(ctx context.Context, testSetID string, tests []string, testCases []*models.TestCase, carry *carryOverAttribution, agent models.MockWindowsSaid, mapped map[string][]models.MockEntry, consumers map[string][]string, keep map[string]models.MockState, label string) ([]testHold, int, error) {
	if carry == nil {
		return nil, 0, fmt.Errorf("no recorded windows to hold the %s tests' mocks by", label)
	}
	byName := make(map[string]*models.TestCase, len(testCases))
	for _, tc := range testCases {
		if tc != nil {
			byName[tc.Name] = tc
		}
	}
	windows, err := validateHoldWindows(tests, byName)
	if err != nil {
		return nil, 0, err
	}
	if len(windows) == 0 {
		return nil, 0, nil
	}

	// names[i] is what windows[i]'s test holds; add, what the holds add to keep.
	names := make([]map[string]struct{}, len(windows))
	for i := range names {
		names[i] = map[string]struct{}{}
	}
	add := map[string]models.MockState{}
	hold := func(i int, name string, kind models.Kind) {
		if name == "" {
			return
		}
		names[i][name] = struct{}{}
		if _, kept := keep[name]; kept {
			return
		}
		if _, added := add[name]; !added {
			add[name] = models.MockState{Name: name, Kind: kind}
		}
	}

	serve := make([]pkg.ServeWindow, len(windows))
	for i, w := range windows {
		serve[i] = serveWindowOf(carry.sched, w, agent)
	}
	err = r.eachSetMock(ctx, testSetID, true, func(m *models.Mock, session bool) {
		for i := range serve {
			if heldFor(m, session, serve[i]) {
				hold(i, m.Name, m.Kind)
			}
		}
	})
	if err != nil {
		return nil, 0, fmt.Errorf("read the set's mocks to hold the %s tests' own: %w", label, err)
	}

	consumedBy := map[string][]string{}
	for mock, consumersOfMock := range consumers {
		for _, test := range consumersOfMock {
			consumedBy[test] = append(consumedBy[test], mock)
		}
	}

	held := make([]testHold, 0, len(windows))
	for i, w := range windows {
		for _, e := range mapped[w.TestCase] {
			hold(i, e.Name, models.Kind(e.Kind))
		}
		for _, name := range consumedBy[w.TestCase] {
			hold(i, name, "")
		}
		held = append(held, testHold{test: w.TestCase, kept: len(names[i])})
	}
	for name, st := range add {
		keep[name] = st
	}
	return held, len(add), nil
}

// holdNoAnswerAndFailedMocks holds both unanswered tests and failing/obsolete
// tests in a single mock-file walk when both are present, while preserving
// distinct error attribution: a missing recorded window on an unanswered test
// reports noAnswerErr; a missing window on a failing/obsolete test reports
// failedErr. addedTotal is the number of unique mocks added to keep.
func (r *Replayer) holdNoAnswerAndFailedMocks(
	ctx context.Context,
	testSetID string,
	noAnswerTests, failedTests []string,
	testCases []*models.TestCase,
	carry *carryOverAttribution,
	agent models.MockWindowsSaid,
	mapped map[string][]models.MockEntry,
	consumers map[string][]string,
	keep map[string]models.MockState,
) (noAnswerHeld, failedHeld []testHold, addedTotal int, noAnswerErr, failedErr error) {
	if len(noAnswerTests) == 0 && len(failedTests) == 0 {
		return nil, nil, 0, nil, nil
	}
	if len(failedTests) == 0 {
		noAnswerHeld, addedTotal, noAnswerErr = r.holdTestMocks(ctx, testSetID, noAnswerTests, testCases, carry, agent, mapped, consumers, keep, "unanswered")
		return noAnswerHeld, nil, addedTotal, noAnswerErr, nil
	}
	if len(noAnswerTests) == 0 {
		failedHeld, addedTotal, failedErr = r.holdTestMocks(ctx, testSetID, failedTests, testCases, carry, agent, mapped, consumers, keep, "failing/obsolete")
		return nil, failedHeld, addedTotal, nil, failedErr
	}
	// Validate windows per group before running one combined mock-file walk so
	// missing-window errors attribute cleanly to no_answer vs failed_unheld.
	if carry == nil {
		return nil, nil, 0, fmt.Errorf("no recorded windows to hold the unanswered tests' mocks by"), nil
	}
	byName := make(map[string]*models.TestCase, len(testCases))
	for _, tc := range testCases {
		if tc != nil {
			byName[tc.Name] = tc
		}
	}
	noAnsWin, err := validateHoldWindows(noAnswerTests, byName)
	if err != nil {
		return nil, nil, 0, err, nil
	}
	if _, err := validateHoldWindows(failedTests, byName); err != nil {
		return nil, nil, 0, nil, err
	}
	noAnsSet := make(map[string]struct{}, len(noAnsWin))
	for _, w := range noAnsWin {
		noAnsSet[w.TestCase] = struct{}{}
	}
	combined := make([]string, 0, len(noAnswerTests)+len(failedTests))
	combined = append(combined, noAnswerTests...)
	combined = append(combined, failedTests...)
	allHeld, added, err := r.holdTestMocks(ctx, testSetID, combined, testCases, carry, agent, mapped, consumers, keep, "unanswered and failing/obsolete")
	if err != nil {
		return nil, nil, 0, err, nil
	}
	for _, h := range allHeld {
		if _, isNoAns := noAnsSet[h.test]; isNoAns {
			noAnswerHeld = append(noAnswerHeld, h)
		} else {
			failedHeld = append(failedHeld, h)
		}
	}
	return noAnswerHeld, failedHeld, added, nil, nil
}

// failedTestsExcludingNoAnswer collects unique test case IDs to hold on the
// PreserveFailedMocks=false path from the union of preHook (the loop's own
// verdicts before BeforeTestResult can rescue or quarantine a row) and
// postHook (the rows after BeforeTestResult, catching any test a hook failed
// or left without a verdict). Rows with FailureInfo.NotFound != "" name tests
// not on disk (no recorded window or mocks to hold), and rows with
// FailureInfo.DecodeError != "" name undecodable files that have no recorded
// window to hold (pruning for any set with load failures is refused upfront by
// shouldPrune via test_case_undecodable); both are counted as accounted without
// being added to out. Returns out (excluding noAnswerTests),
// the total identifiable/accounted count, and whether any failure is
// unaccounted (an unnamed non-NotFound/non-DecodeError row with empty TestCaseID,
// or (failure+obsolete) exceeding the accounted count).
func failedTestsExcludingNoAnswer(preHook, postHook []models.TestResult, noAnswerTests []string, failure, obsolete int) ([]string, int, bool) {
	unanswered := make(map[string]struct{}, len(noAnswerTests))
	for _, name := range noAnswerTests {
		if name != "" {
			unanswered[name] = struct{}{}
		}
	}
	accounted := make(map[string]struct{})
	seen := make(map[string]struct{})
	var out []string
	hasUnnamedFailure := false

	record := func(rows []models.TestResult) int {
		unnamedNotFound := 0
		for _, tr := range rows {
			if tr.Status == models.TestStatusPassed || tr.Status == models.TestStatusIgnored {
				continue
			}
			if tr.FailureInfo.NotFound != "" || tr.FailureInfo.DecodeError != "" {
				if tr.TestCaseID != "" {
					accounted[tr.TestCaseID] = struct{}{}
				} else {
					unnamedNotFound++
				}
				continue
			}
			if tr.TestCaseID == "" {
				hasUnnamedFailure = true
				continue
			}
			accounted[tr.TestCaseID] = struct{}{}
			if _, isNoAns := unanswered[tr.TestCaseID]; isNoAns {
				continue
			}
			if _, dup := seen[tr.TestCaseID]; dup {
				continue
			}
			seen[tr.TestCaseID] = struct{}{}
			out = append(out, tr.TestCaseID)
		}
		return unnamedNotFound
	}
	preUnnamedNF := record(preHook)
	postUnnamedNF := record(postHook)

	identifiable := len(accounted) + max(preUnnamedNF, postUnnamedNF)
	unaccounted := hasUnnamedFailure || (failure+obsolete) > identifiable
	return out, identifiable, unaccounted
}

// heldFor reports whether the hold keeps m, a mock of the set's per-test pool
// (session false) or its session pool, for the unanswered test whose window w
// is. It asks the agent's own decision (pkg.ServeInWindow), and keeps:
//
//   - what the window's per-test pool gets: placed in it, in flight when it
//     began, with no recorded time, a window-bound mock recorded in it, and
//     under the strict window a plain per-test mock the edge rule gives it;
//   - what it releases first: a carry-over mock the carry-over tier reaches
//     from it, a server push the push hub delivers from it;
//   - of what the session pool hands every window, a mock placed in the
//     window or with no recorded time. One placed outside it is held only
//     when some test consumed it, as for a test that failed on its answer:
//     holding every such mock would be the whole-set rule again. So is a
//     per-test mock lax mode promotes to the session pool, which is outside
//     the window, and the startup tier.
func heldFor(m *models.Mock, session bool, w pkg.ServeWindow) bool {
	switch pkg.ServeInWindow(m, session, w) {
	case pkg.ServedPerTest, pkg.ServedReleased:
		return true
	case pkg.ServedSession:
		return pkg.RecordedInWindow(m, w)
	}
	return false
}

// serveWindowOf is the window the agent opens for the test whose recorded
// window w is, one of sched's, as the replayer asks it to
// (pkg.FilterPerTestAndLaxPromotedInFlightAware's arguments on a windowed
// proxy): the first recorded window starts the startup band, the gap before
// w's start says which calls were in flight, and the filter is not strict
// per call, the mock manager filtering what it is handed.
//
// The window mode is the agent's, as it said it (agent, agentMockWindowWithKnown),
// with its own KEPLOY_STRICT_MOCK_WINDOW folded in (pkg.ServeWindow.Resolved),
// never this process's env, which the agent's need not share. Its load runs
// the carry-over lookahead (pkg.ServeWindow.Lookahead) when it said a load by
// the test's mapping or by the strict window, as long as its on-disk store
// holds the per-test mocks. Whether it does the replayer cannot tell (the
// agent keeps them resident when it cannot make the store), so the hold asks
// for the disk's: it holds the carry-over mocks the tier reaches first at w,
// where the resident filter would promote them to the session pool, which
// every window is served and the hold keeps only when recorded in w. It asks
// the edge rule by sched (pkg.ServeWindow.Windows) under the strict window,
// which the agent does not apply under exact serving (KEPLOY_PROVEN=1, where
// the test's mapping says what it owns) and has not said whether it does:
// there the hold keeps, beside what the agent serves, the mocks the edge rule
// gives w. Holding one more mock is safe; deleting one the agent serves
// is not.
func serveWindowOf(sched *models.WindowSchedule, w models.TestWindow, agent models.MockWindowsSaid) pkg.ServeWindow {
	sw := pkg.ServeWindow{Start: w.Start, End: w.End, StrictWindow: agent.Strict, Resolved: true, Recorded: sched, Windows: sched, Lookahead: agent.Lookahead}
	if sched.Len() > 0 {
		sw.FirstStart = sched.Window(0).Start
	}
	if from, ok := sched.GapBefore(w.Start); ok {
		sw.InFlightFrom = from
	}
	return sw
}

// agentMockWindowWithKnown returns how the agent said it served the set's
// windows (pkg.MockWindowReader, models.MockWindowHeader): its strict mock
// window mode (with its own KEPLOY_STRICT_MOCK_WINDOW folded in), whether its
// per-test load ran the carry-over lookahead, and whether the agent actually
// reported the header (ok == true). Never this process's env: sudo drops it on
// the way to a native agent, a docker agent's container is not given it, and a
// k8s-proxy agent runs in its own pod.
//
// Where the agent has not said (ok == false, as an agent older than the header
// or an instrumentation that cannot ask), it returns the mode that holds the
// most for unanswered tests (strict with lookahead), while the failed-test hold
// path checks ok == false and fails closed rather than assuming strict so a lax
// agent that did not send the header cannot lose lax-promoted out-of-window
// mocks.
func (r *Replayer) agentMockWindowWithKnown() (models.MockWindowsSaid, bool) {
	if mr, ok := r.instrumentation.(pkg.MockWindowReader); ok {
		if said, ok := mr.AgentMockWindow(); ok {
			return said, true
		}
	}
	return models.MockWindowsSaid{Strict: true, Lookahead: true}, false
}

// eachSetMock hands visit every mock of the set's mock file before the mapping
// prune and the window filter, with its pool (session: the session pool, else
// the per-test one): TestSetMocks.AllPerTest, then AllSession. A mock in both,
// which the gob store's PostgresV2 mocks of session lifetime are, comes once
// for each.
//
// With stream, a store that can hands them over one at a time as it decodes
// them, in file order (pkg.TestSetMockWalker), so that a reader that keeps a
// few fields of each never holds the set's mocks; visit must not keep m. Else
// the set is read in one read when the store can, the index read
// (pkg.TestSetMockIndexReader, each payload left in the file) unless stream,
// whose reader places mocks by what their payloads say, then GetTestSetMocks;
// else in one read per pool, the per-test one with no window, so that it
// filters nothing out.
//
// The error says which read failed; a pool read before it was visited.
func (r *Replayer) eachSetMock(ctx context.Context, testSetID string, stream bool, visit func(m *models.Mock, session bool)) error {
	if r.mockDB == nil {
		return fmt.Errorf("no mock store")
	}
	visitPool := func(mocks []*models.Mock, session bool) {
		for _, m := range mocks {
			visit(m, session)
		}
	}
	if stream {
		if walker, ok := r.mockDB.(pkg.TestSetMockWalker); ok {
			return walker.WalkTestSetMocks(ctx, testSetID, func(m *models.Mock, perTest, session bool) {
				if perTest {
					visit(m, false)
				}
				if session {
					visit(m, true)
				}
			})
		}
	} else if reader, ok := r.mockDB.(pkg.TestSetMockIndexReader); ok {
		set, err := reader.IndexTestSetMocks(ctx, testSetID, models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			return fmt.Errorf("read the per-test and session mocks: %w", err)
		}
		visitPool(set.AllPerTest, false)
		visitPool(set.AllSession, true)
		return nil
	}
	if reader, ok := r.mockDB.(pkg.TestSetMocksReader); ok {
		set, err := reader.GetTestSetMocks(ctx, testSetID, models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			return fmt.Errorf("read the per-test and session mocks: %w", err)
		}
		visitPool(set.AllPerTest, false)
		visitPool(set.AllSession, true)
		return nil
	}
	var errs []error
	if perTest, err := r.mockDB.GetFilteredMocks(ctx, testSetID, time.Time{}, time.Time{}, nil, nil); err != nil {
		errs = append(errs, fmt.Errorf("read the per-test mocks: %w", err))
	} else {
		visitPool(perTest, false)
	}
	if session, err := r.mockDB.GetUnFilteredMocks(ctx, testSetID, models.BaseTime, time.Now(), nil, nil); err != nil {
		errs = append(errs, fmt.Errorf("read the session mocks: %w", err))
	} else {
		visitPool(session, true)
	}
	return errors.Join(errs...)
}
