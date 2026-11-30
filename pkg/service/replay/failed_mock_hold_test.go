package replay

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type trackingConsumedHooks struct {
	prHooks
	lastTest     *atomic.Value
	extraForTest string
	extraState   models.MockState
}

func (h trackingConsumedHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
	h.lastTest.Store(tc.Name)
	return h.prHooks.SimulateRequest(ctx, tc, testSetID)
}

func (h trackingConsumedHooks) GetConsumedMocks(ctx context.Context) ([]models.MockState, error) {
	base, err := h.prHooks.GetConsumedMocks(ctx)
	if err != nil {
		return nil, err
	}
	if name, _ := h.lastTest.Load().(string); name == h.extraForTest {
		out := append([]models.MockState(nil), base...)
		return append(out, h.extraState), nil
	}
	return base, nil
}

type countingWalkReads struct {
	failingReads
	walks *atomic.Int64
}

func (c countingWalkReads) WalkTestSetMocks(ctx context.Context, set string, visit func(m *models.Mock, perTest, session bool)) error {
	c.walks.Add(1)
	return c.failingReads.WalkTestSetMocks(ctx, set, visit)
}

// TestRunTestSetPrunesAroundAFailedTestInStrictMode proves that on the
// PreserveFailedMocks=false path in strict mock-window mode, a test that fails
// on a response diff keeps every mock its next replay needs (its recorded
// window's mocks, in-flight call, carry-over call, mapping entry, and an
// out-of-window mock consumed solely by the failing test before it failed)
// while truly unused mocks outside any failing test's hold are still pruned,
// and logs the failing tests' held counts (capped at 20).
func TestRunTestSetPrunesAroundAFailedTestInStrictMode(t *testing.T) {
	for _, format := range []string{"yaml", "gob"} {
		t.Run(format, func(t *testing.T) {
			// Add an extra out-of-window mock consumed ONLY by failing test-7
			// to prove consumed-before-failing survival on disk.
			h, set, extras, _ := noAnswerHoldRun(t, format, func(at noAnswerAt) *models.Mock {
				return noAnswerHoldMock(models.GRPC_EXPORT, "Test7ConsumedOnly", at(5))
			})
			test7ConsumedOnly := extras[0]
			h.replayer.config.Test.PreserveFailedMocks = false
			h.replayer.instrumentation = sayingInstr{
				prInstr: h.instr,
				said:    models.MockWindowsSaid{Strict: true, Lookahead: true},
				ok:      true,
			}
			core, logs := observer.New(zap.InfoLevel)
			h.replayer.logger = zap.New(core)
			hooks := h.replayer.hookImpl.(prHooks)
			hooks.wrongBody = map[string]bool{"test-7": true}
			h.replayer.hookImpl = trackingConsumedHooks{
				prHooks:      hooks,
				lastTest:     &atomic.Value{},
				extraForTest: "test-7",
				extraState:   models.MockState{Name: test7ConsumedOnly.Name, Kind: models.GRPC_EXPORT},
			}

			_ = h.run(t)

			if rep := h.report.report; rep == nil || rep.Success != 7 || rep.Failure != 1 {
				t.Fatalf("precondition: want 7 passes and test-7 failed on diff, got %+v", rep)
			}
			left := storedMockNames(t, h)
			for what, m := range map[string]*models.Mock{
				"the passing tests' consumed mock":                    set.passed,
				"test-7's window's session-pool mock":                 set.inWindowSession,
				"test-7's window's per-test mock":                     set.inWindowPerTest,
				"the mock test-7's mapping entry lists (no window)":   set.mapped,
				"the call in flight when test-7's window began":       set.inFlight,
				"the carry-over call test-7's window releases":        set.carriedOver,
				"out-of-window mock consumed solely by failing test7": test7ConsumedOnly,
			} {
				if !left[m.Name] {
					t.Errorf("%s (%s) was pruned although test-7 failed; the file keeps %v", what, m.Name, sortedNames(left))
				}
			}
			if left[set.orphan.Name] {
				t.Errorf("orphan mock (%s) survived although strict failed-test hold should still prune unused mocks (keeps %v)",
					set.orphan.Name, sortedNames(left))
			}
			if warns := logs.FilterMessageSnippet("skipping mock pruning").All(); len(warns) != 0 {
				t.Errorf("prune ran and still logged skipping mock pruning: %v", warns[0].ContextMap())
			}
			infos := logs.FilterMessageSnippet("around failing/obsolete tests").All()
			if len(infos) != 1 || infos[0].Level != zap.InfoLevel {
				t.Fatalf("want one Info line naming the held failing tests, got %d", len(infos))
			}
			fields := infos[0].ContextMap()
			if got := fmt.Sprint(fields["failedHoldTests"]); got != "[test-7]" {
				t.Errorf("failedHoldTests = %s, want [test-7]", got)
			}
			if got := fmt.Sprint(fields["keptMocks"]); got != "[7]" {
				t.Errorf("keptMocks = %s, want [7] (5 unconsumed mocks + 2 mocks test-7 consumed before failing)", got)
			}
		})
	}
}

// TestRunTestSetRefusesPruneInLaxModeWhenTestFails verifies that on the
// PreserveFailedMocks=false path when the agent ran in lax mode (Strict=false),
// a failing test refuses pruning with reason "failed_unheld" (preserving all
// mocks including orphan) because lax mode promotes unstated out-of-window
// mocks that per-test window holds cannot name.
func TestRunTestSetRefusesPruneInLaxModeWhenTestFails(t *testing.T) {
	h, set, _, _ := noAnswerHoldRun(t, "yaml")
	h.replayer.config.Test.PreserveFailedMocks = false
	h.replayer.instrumentation = sayingInstr{
		prInstr: h.instr,
		said:    models.MockWindowsSaid{Strict: false, Lookahead: false},
		ok:      true,
	}
	core, logs := observer.New(zap.InfoLevel)
	h.replayer.logger = zap.New(core)
	hooks := h.replayer.hookImpl.(prHooks)
	hooks.wrongBody = map[string]bool{"test-7": true}
	h.replayer.hookImpl = hooks

	_ = h.run(t)

	left := storedMockNames(t, h)
	for _, m := range set.all() {
		if !left[m.Name] {
			t.Errorf("lax-mode failed_unheld refusal dropped mock %s (keeps %v)", m.Name, sortedNames(left))
		}
	}
	warns := logs.FilterMessageSnippet("skipping mock pruning").All()
	if len(warns) != 1 {
		t.Fatalf("want 1 skipping mock pruning warning, got %d", len(warns))
	}
	if got := fmt.Sprint(warns[0].ContextMap()["reason"]); got != "failed_unheld" {
		t.Errorf("skipping reason = %q, want %q", got, "failed_unheld")
	}
}

// TestRunTestSetRefusesPruneWhenFailedTestHasNoWindowOrReadFails verifies that
// if a failing test lacks a recorded window or the mock-file hold read fails,
// pruning is refused with reason "failed_unheld" and zero mocks are deleted.
func TestRunTestSetRefusesPruneWhenFailedTestHasNoWindowOrReadFails(t *testing.T) {
	t.Run("missing recorded window", func(t *testing.T) {
		h, set, _, _ := noAnswerHoldRun(t, "yaml")
		h.replayer.config.Test.PreserveFailedMocks = false
		h.replayer.instrumentation = sayingInstr{
			prInstr: h.instr,
			said:    models.MockWindowsSaid{Strict: true, Lookahead: true},
			ok:      true,
		}
		// Wipe test-7's recorded timestamps so holdTestMocks cannot name its window.
		h.cases[6].HTTPReq.Timestamp = time.Time{}
		h.cases[6].HTTPResp.Timestamp = time.Time{}

		core, logs := observer.New(zap.InfoLevel)
		h.replayer.logger = zap.New(core)
		hooks := h.replayer.hookImpl.(prHooks)
		hooks.wrongBody = map[string]bool{"test-7": true}
		h.replayer.hookImpl = hooks

		_ = h.run(t)

		left := storedMockNames(t, h)
		for _, m := range set.all() {
			if !left[m.Name] {
				t.Errorf("missing-window refusal dropped mock %s", m.Name)
			}
		}
		warns := logs.FilterMessageSnippet("skipping mock pruning").All()
		if len(warns) != 1 || fmt.Sprint(warns[0].ContextMap()["reason"]) != "failed_unheld" {
			t.Fatalf("want skipping reason failed_unheld, got %+v", warns)
		}
	})

	t.Run("unreadable mock file", func(t *testing.T) {
		h, set, _, failReads := noAnswerHoldRun(t, "yaml")
		h.replayer.config.Test.PreserveFailedMocks = false
		h.replayer.instrumentation = sayingInstr{
			prInstr: h.instr,
			said:    models.MockWindowsSaid{Strict: true, Lookahead: true},
			ok:      true,
		}
		core, logs := observer.New(zap.InfoLevel)
		h.replayer.logger = zap.New(core)
		hooks := h.replayer.hookImpl.(prHooks)
		hooks.wrongBody = map[string]bool{"test-7": true}
		h.replayer.hookImpl = hooks
		// Flip failReads right as the report is read back, just before the hold walk.
		h.report.onRead = func() { failReads.Store(true) }

		_ = h.run(t)
		failReads.Store(false)

		left := storedMockNames(t, h)
		for _, m := range set.all() {
			if !left[m.Name] {
				t.Errorf("unreadable-file refusal dropped mock %s", m.Name)
			}
		}
		warns := logs.FilterMessageSnippet("skipping mock pruning").All()
		if len(warns) != 1 || fmt.Sprint(warns[0].ContextMap()["reason"]) != "failed_unheld" {
			t.Fatalf("want skipping reason failed_unheld, got %+v", warns)
		}
	})
}

// TestRunTestSetPreserveFailedMocksTrueKeepsWholeSetAbort ensures the explicit
// PreserveFailedMocks=true opt-in keeps its pre-existing whole-set abort
// (reason "preserve_failed_mocks") unchanged in strict mode.
func TestRunTestSetPreserveFailedMocksTrueKeepsWholeSetAbort(t *testing.T) {
	h, set, _, _ := noAnswerHoldRun(t, "yaml")
	h.replayer.config.Test.PreserveFailedMocks = true
	h.replayer.instrumentation = sayingInstr{
		prInstr: h.instr,
		said:    models.MockWindowsSaid{Strict: true, Lookahead: true},
		ok:      true,
	}
	core, logs := observer.New(zap.InfoLevel)
	h.replayer.logger = zap.New(core)
	hooks := h.replayer.hookImpl.(prHooks)
	hooks.wrongBody = map[string]bool{"test-7": true}
	h.replayer.hookImpl = hooks

	_ = h.run(t)

	left := storedMockNames(t, h)
	for _, m := range set.all() {
		if !left[m.Name] {
			t.Errorf("PreserveFailedMocks=true dropped mock %s", m.Name)
		}
	}
	warns := logs.FilterMessageSnippet("skipping mock pruning").All()
	if len(warns) != 1 || fmt.Sprint(warns[0].ContextMap()["reason"]) != "preserve_failed_mocks" {
		t.Fatalf("want skipping reason preserve_failed_mocks, got %+v", warns)
	}
}

// TestRunTestSetHoldsBothNoAnswerAndFailedTestsInOneWalk verifies that when a
// set has both a no-answer test (test-7) and a response-diff failing test
// (test-8) in strict mode with PreserveFailedMocks=false, both are held in a
// SINGLE WalkTestSetMocks pass while orphan mocks are pruned, and both hold
// summary Info lines are emitted.
func TestRunTestSetHoldsBothNoAnswerAndFailedTestsInOneWalk(t *testing.T) {
	timeout := prClientTimeoutErr(t)
	h, set, extras, _ := noAnswerHoldRun(t, "yaml", func(at noAnswerAt) *models.Mock {
		return noAnswerHoldMock(models.GRPC_EXPORT, "Test8Window", at(81.5))
	})
	test8Mock := extras[0]
	var walks atomic.Int64
	h.replayer.mockDB = countingWalkReads{
		failingReads: h.replayer.mockDB.(failingReads),
		walks:        &walks,
	}
	h.replayer.config.Test.PreserveFailedMocks = false
	h.replayer.instrumentation = sayingInstr{
		prInstr: h.instr,
		said:    models.MockWindowsSaid{Strict: true, Lookahead: true},
		ok:      true,
	}
	core, logs := observer.New(zap.InfoLevel)
	h.replayer.logger = zap.New(core)
	hooks := h.replayer.hookImpl.(prHooks)
	hooks.simErr = map[string]error{"test-7": timeout}
	hooks.wrongBody = map[string]bool{"test-8": true}
	h.replayer.hookImpl = hooks

	_ = h.run(t)

	if got := walks.Load(); got != 1 {
		t.Errorf("WalkTestSetMocks called %d times, want exactly 1 combined walk", got)
	}
	left := storedMockNames(t, h)
	for what, m := range map[string]*models.Mock{
		"test-7 window per-test mock": set.inWindowPerTest,
		"test-7 mapped mock":          set.mapped,
		"test-8 window per-test mock": test8Mock,
		"passing consumed mock":       set.passed,
	} {
		if !left[m.Name] {
			t.Errorf("%s (%s) was pruned; keeps %v", what, m.Name, sortedNames(left))
		}
	}
	if left[set.orphan.Name] {
		t.Errorf("orphan mock (%s) survived combined no-answer + failed hold", set.orphan.Name)
	}
	if got := len(logs.FilterMessageSnippet("around the tests that got no answer").All()); got != 1 {
		t.Errorf("want 1 no-answer hold Info line, got %d", got)
	}
	if got := len(logs.FilterMessageSnippet("around failing/obsolete tests").All()); got != 1 {
		t.Errorf("want 1 failing/obsolete hold Info line, got %d", got)
	}
}

// TestRunTestSetFailedHoldLogCappedAt20 verifies that when more than 20 tests
// fail in strict mode, failedHoldCount reports the full count while
// failedHoldTests and keptMocks are capped at 20 entries.
func TestRunTestSetFailedHoldLogCappedAt20(t *testing.T) {
	h := newPartialRunHarness(t, 26, 0)
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	wrongBody := make(map[string]bool, 25)
	for i, tc := range h.cases {
		start := base.Add(time.Duration(10*(i+1)) * time.Second)
		tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = start, start.Add(2*time.Second)
		if i >= 1 {
			wrongBody[tc.Name] = true
		}
	}
	passedMock := noAnswerHoldMock(models.HTTP, "passed", base.Add(11*time.Second))
	ys := mockdb.New(zap.NewNop(), h.replayer.config.Path, "mocks")
	if err := ys.InsertMock(context.Background(), passedMock, "test-set-0"); err != nil {
		t.Fatalf("InsertMock: %v", err)
	}
	if err := ys.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	h.replayer.mockDB = mockdb.New(zap.NewNop(), h.replayer.config.Path, "mocks")
	h.replayer.config.Test.RemoveUnusedMocks = true
	h.replayer.config.Test.StrictMockWindow = true
	h.replayer.config.Test.PreserveFailedMocks = false
	h.replayer.instrumentation = sayingInstr{
		prInstr: h.instr,
		said:    models.MockWindowsSaid{Strict: true, Lookahead: true},
		ok:      true,
	}
	core, logs := observer.New(zap.InfoLevel)
	h.replayer.logger = zap.New(core)
	h.replayer.hookImpl = prHooks{
		consumed:  []models.MockState{{Name: passedMock.Name, Kind: models.HTTP}},
		wrongBody: wrongBody,
	}

	_ = h.run(t)

	infos := logs.FilterMessageSnippet("around failing/obsolete tests").All()
	if len(infos) != 1 {
		t.Fatalf("want 1 failing/obsolete hold Info line, got %d", len(infos))
	}
	fields := infos[0].ContextMap()
	if got := fields["failedHoldCount"]; got != int64(25) {
		t.Errorf("failedHoldCount = %v (%T), want 25", got, got)
	}
	if names, ok := fields["failedHoldTests"].([]interface{}); !ok || len(names) != 20 {
		t.Errorf("len(failedHoldTests) = %v (%T), want 20", fields["failedHoldTests"], fields["failedHoldTests"])
	}
	if kept, ok := fields["keptMocks"].([]interface{}); !ok || len(kept) != 20 {
		t.Errorf("len(keptMocks) = %v (%T), want 20", fields["keptMocks"], fields["keptMocks"])
	}
}

// TestFailedTestsExcludingNoAnswer pins deduplication, obsolete inclusion,
// empty TestCaseID handling, and quarantined noAnswerTests fail-closed counting.
func TestFailedTestsExcludingNoAnswer(t *testing.T) {
	tests := []struct {
		name             string
		results          []models.TestResult
		noAnswerTests    []string
		failure          int
		obsolete         int
		wantOut          []string
		wantIdentifiable int
		wantUnaccounted  bool
	}{
		{
			name: "failed and obsolete excluding unanswered",
			results: []models.TestResult{
				{TestCaseID: "t1", Status: models.TestStatusPassed},
				{TestCaseID: "t2", Status: models.TestStatusFailed},
				{TestCaseID: "t3", Status: models.TestStatusObsolete},
				{TestCaseID: "t4", Status: models.TestStatusFailed},
			},
			noAnswerTests:    []string{"t2"},
			failure:          2,
			obsolete:         1,
			wantOut:          []string{"t3", "t4"},
			wantIdentifiable: 3,
			wantUnaccounted:  false,
		},
		{
			name: "duplicate noAnswerTests and duplicate results do not inflate identifiable count",
			results: []models.TestResult{
				{TestCaseID: "t1", Status: models.TestStatusFailed},
				{TestCaseID: "t1", Status: models.TestStatusFailed},
				{TestCaseID: "", Status: models.TestStatusFailed},
			},
			noAnswerTests:    []string{"t1", "t1", ""},
			failure:          2,
			obsolete:         0,
			wantOut:          nil,
			wantIdentifiable: 1,
			wantUnaccounted:  true,
		},
		{
			name: "quarantined noAnswer test ignored in verdicts does not mask an unidentifiable failure",
			results: []models.TestResult{
				{TestCaseID: "t1", Status: models.TestStatusIgnored},
				{TestCaseID: "", Status: models.TestStatusFailed},
			},
			noAnswerTests:    []string{"t1"},
			failure:          1,
			obsolete:         0,
			wantOut:          nil,
			wantIdentifiable: 0,
			wantUnaccounted:  true,
		},
		{
			name: "pending verdict counted in failure without FAILED/OBSOLETE row fails closed",
			results: []models.TestResult{
				{TestCaseID: "t1", Status: models.TestStatusIgnored},
				{TestCaseID: "t2", Status: models.TestStatusPending},
			},
			noAnswerTests:    []string{"t1"},
			failure:          1,
			obsolete:         0,
			wantOut:          nil,
			wantIdentifiable: 0,
			wantUnaccounted:  true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, identifiable, unaccounted := failedTestsExcludingNoAnswer(tc.results, tc.noAnswerTests, tc.failure, tc.obsolete)
			if !reflect.DeepEqual(out, tc.wantOut) {
				t.Errorf("out = %v, want %v", out, tc.wantOut)
			}
			if identifiable != tc.wantIdentifiable {
				t.Errorf("identifiable = %d, want %d", identifiable, tc.wantIdentifiable)
			}
			if unaccounted != tc.wantUnaccounted {
				t.Errorf("unaccounted = %v, want %v", unaccounted, tc.wantUnaccounted)
			}
		})
	}
}

// TestHoldNoAnswerAndFailedMocksErrorsAndNonMutation pins combined error
// attribution (unanswered missing window -> noAnswerErr, failed missing window
// -> failedErr, walk error -> noAnswerErr) and verifies keep is untouched on
// any error.
func TestHoldNoAnswerAndFailedMocksErrorsAndNonMutation(t *testing.T) {
	base := time.Unix(1_700_000_000, 0).UTC()
	mkCase := func(name string, valid bool) *models.TestCase {
		tc := &models.TestCase{Name: name, Kind: models.HTTP}
		if valid {
			tc.HTTPReq.Timestamp = base.Add(10 * time.Second)
			tc.HTTPResp.Timestamp = base.Add(12 * time.Second)
		}
		return tc
	}
	strict := models.MockWindowsSaid{Strict: true, Lookahead: true}
	carry := newCarryOverAttribution(nil)
	errWalk := errors.New("walk failed")

	t.Run("missing window on failed attributes to failedErr and keeps keep clean", func(t *testing.T) {
		r := &Replayer{
			mockDB: walkedSet{prMockDB: &prMockDB{}},
			logger: zap.NewNop(),
		}
		keep := map[string]models.MockState{"passed-mock": {Name: "passed-mock"}}
		_, _, noAnsErr, failErr := r.holdNoAnswerAndFailedMocks(
			context.Background(), "set-0",
			[]string{"t-noans"}, []string{"t-fail"},
			[]*models.TestCase{mkCase("t-noans", true), mkCase("t-fail", false)},
			carry, strict, nil, nil, keep,
		)
		if noAnsErr != nil {
			t.Fatalf("noAnsErr = %v, want nil", noAnsErr)
		}
		if failErr == nil {
			t.Fatal("failErr = nil, want non-nil for missing failed test window")
		}
		if len(keep) != 1 || keep["passed-mock"].Name != "passed-mock" {
			t.Errorf("keep mutated on error: %+v", keep)
		}
	})

	t.Run("missing window on unanswered attributes to noAnswerErr and keeps keep clean", func(t *testing.T) {
		r := &Replayer{
			mockDB: walkedSet{prMockDB: &prMockDB{}},
			logger: zap.NewNop(),
		}
		keep := map[string]models.MockState{"passed-mock": {Name: "passed-mock"}}
		_, _, noAnsErr, failErr := r.holdNoAnswerAndFailedMocks(
			context.Background(), "set-0",
			[]string{"t-noans"}, []string{"t-fail"},
			[]*models.TestCase{mkCase("t-noans", false), mkCase("t-fail", true)},
			carry, strict, nil, nil, keep,
		)
		if noAnsErr == nil {
			t.Fatal("noAnsErr = nil, want non-nil for missing unanswered test window")
		}
		if failErr != nil {
			t.Fatalf("failErr = %v, want nil", failErr)
		}
		if len(keep) != 1 || keep["passed-mock"].Name != "passed-mock" {
			t.Errorf("keep mutated on error: %+v", keep)
		}
	})

	t.Run("shared walk error attributes to noAnswerErr and keeps keep clean", func(t *testing.T) {
		var fail atomic.Bool
		fail.Store(true)
		r := &Replayer{
			mockDB: failingWalkOnly{prMockDB: &prMockDB{}, err: errWalk},
			logger: zap.NewNop(),
		}
		keep := map[string]models.MockState{"passed-mock": {Name: "passed-mock"}}
		_, _, noAnsErr, failErr := r.holdNoAnswerAndFailedMocks(
			context.Background(), "set-0",
			[]string{"t-noans"}, []string{"t-fail"},
			[]*models.TestCase{mkCase("t-noans", true), mkCase("t-fail", true)},
			carry, strict, nil, nil, keep,
		)
		if !errors.Is(noAnsErr, errWalk) {
			t.Fatalf("noAnsErr = %v, want %v", noAnsErr, errWalk)
		}
		if failErr != nil {
			t.Fatalf("failErr = %v, want nil", failErr)
		}
		if len(keep) != 1 || keep["passed-mock"].Name != "passed-mock" {
			t.Errorf("keep mutated on error: %+v", keep)
		}
	})
}

type failingWalkOnly struct {
	*prMockDB
	err error
}

func (f failingWalkOnly) WalkTestSetMocks(_ context.Context, _ string, _ func(m *models.Mock, perTest, session bool)) error {
	return f.err
}
