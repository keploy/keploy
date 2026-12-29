package replay

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// nonExactCloseSpyInstr wraps prInstr to record the exact ordering of
// Begin/Continue, UpdateMockParams, CloseActiveTestWindow, and GetMockErrors,
// and coordinates with a SimulateRequest hook wrapper.
type nonExactCloseSpyInstr struct {
	*prInstr
	mu     sync.Mutex
	events []string
}

func (s *nonExactCloseSpyInstr) note(ev string) {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
}

func (s *nonExactCloseSpyInstr) BeginTestErrorCapture(_ context.Context) error {
	s.note("begin")
	return nil
}

func (s *nonExactCloseSpyInstr) ContinueTestErrorCapture(_ context.Context) error {
	s.note("continue")
	return nil
}

func (s *nonExactCloseSpyInstr) UpdateMockParams(ctx context.Context, params models.MockFilterParams) error {
	if !params.AfterTime.Equal(models.BaseTime) {
		s.note("stage")
	}
	return s.prInstr.UpdateMockParams(ctx, params)
}

func (s *nonExactCloseSpyInstr) CloseActiveTestWindow(_ context.Context, testName string) error {
	s.note("close:" + testName)
	return nil
}

func (s *nonExactCloseSpyInstr) GetMockErrors(ctx context.Context) ([]models.UnmatchedCall, error) {
	if test, ok := models.TestEndRead(ctx); ok {
		s.note("errors:" + test)
	}
	return s.prInstr.GetMockErrors(ctx)
}

type nonExactCloseSpyHooks struct {
	TestHooks
	onSim func(name string)
}

func (h *nonExactCloseSpyHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
	resp, err := h.TestHooks.SimulateRequest(ctx, tc, testSetID)
	if h.onSim != nil {
		h.onSim(tc.Name)
	}
	return resp, err
}

// In non-exact mode (KEPLOY_PROVEN unset), test N's active mock window must be
// closed immediately when SimulateRequest returns (before GetMockErrors and
// before test N+1 opens), never retrying test N.
func TestNonExactReplayClosesWindowOnSimulateReturnBeforeNextTestOpens(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	h := newPartialRunHarness(t, 2, 0)
	spy := &nonExactCloseSpyInstr{prInstr: h.instr}
	h.replayer.instrumentation = spy
	h.replayer.hookImpl = &nonExactCloseSpyHooks{
		TestHooks: h.replayer.hookImpl,
		onSim:     func(name string) { spy.note("simulate:" + name) },
	}

	status := h.run(t)
	if status != models.TestSetStatusPassed {
		t.Fatalf("status = %s; want PASSED", status)
	}

	// With ExactMatching on by default, exact serving returns to the pool
	// ("stage") after each test's SimulateRequest instead of calling the
	// non-exact CloseActiveTestWindow hook.
	want := []string{
		"begin", "stage", "simulate:test-1", "stage", "errors:test-1",
		"continue", "stage", "simulate:test-2", "stage", "errors:test-2",
	}
	spy.mu.Lock()
	got := slices.Clone(spy.events)
	spy.mu.Unlock()
	if !slices.Equal(got, want) {
		t.Fatalf("event order = %v\nwant          %v", got, want)
	}
}

// Unbound post-response tails and TrailsOf misses from an earlier test must
// never be blamed on test N+1 in non-exact mode: TrailsOf is attributed to the
// earlier test it trails, and a between-tests gap miss is reported as
// cut-off-tail contamination in OutsideTestMisses while test N+1 stays clean.
func TestNonExactPostResponseTailAttributedNeverBlamedOnNextTest(t *testing.T) {
	t.Run("TrailsOf miss is attributed to earlier test and never blamed on N+1", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		h := newPartialRunHarness(t, 2, 0)
		h.instr.mockErrorsFor = misses(
			nil,
			func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{
					{
						Protocol:      "MongoDB",
						ActualSummary: "insert on eventsV2",
						Destination:   "mongo:27017",
						TrailsOf:      "test-1",
					},
				}, nil
			},
		)

		status := h.run(t)
		if status != models.TestSetStatusPassed {
			t.Fatalf("status = %s; want PASSED", status)
		}
		rep := h.report.report
		for _, tr := range rep.Tests {
			if len(tr.FailureInfo.UnmatchedCalls) != 0 {
				t.Fatalf("test %s blamed with TrailsOf miss: %+v", tr.TestCaseID, tr.FailureInfo.UnmatchedCalls)
			}
		}
		if len(rep.OutsideTestMisses) != 1 {
			t.Fatalf("OutsideTestMisses = %+v; want 1 trailing-test entry", rep.OutsideTestMisses)
		}
		got := rep.OutsideTestMisses[0]
		if got.When != "trailing_earlier_test" {
			t.Fatalf("OutsideTestMiss.When = %q; want %q", got.When, "trailing_earlier_test")
		}
	})

	t.Run("unbound cut-off-tail between N and N+1 is never blamed on N+1", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		h := newPartialRunHarness(t, 2, 0)
		h.instr.mockErrorsFor = misses(
			nil,
			func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{
					{
						Protocol:      "MongoDB",
						ActualSummary: "insert on eventsV2",
						Destination:   "mongo:27017",
						Kind:          models.MissOutsideTest,
						Between:       true,
					},
				}, nil
			},
		)

		status := h.run(t)
		if status != models.TestSetStatusPassed {
			t.Fatalf("status = %s; want PASSED", status)
		}
		rep := h.report.report
		for _, tr := range rep.Tests {
			if len(tr.FailureInfo.UnmatchedCalls) != 0 {
				t.Fatalf("test %s blamed with cut-off-tail miss: %+v", tr.TestCaseID, tr.FailureInfo.UnmatchedCalls)
			}
		}
		if len(rep.OutsideTestMisses) != 1 {
			t.Fatalf("OutsideTestMisses = %+v; want 1 between-tests cut-off-tail entry", rep.OutsideTestMisses)
		}
		got := rep.OutsideTestMisses[0]
		if got.When != "between_tests" {
			t.Fatalf("OutsideTestMiss.When = %q; want %q", got.When, "between_tests")
		}
		if !strings.Contains(strings.ToLower(got.NextStep), "tail") && !strings.Contains(strings.ToLower(got.NextStep), "between") {
			t.Fatalf("OutsideTestMiss.NextStep = %q; want cut-off-tail / between-tests guidance", got.NextStep)
		}
	})

	t.Run("real miss belonging to N+1 itself still attaches to N+1", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		h := newPartialRunHarness(t, 2, 0)
		h.instr.mockErrorsFor = misses(
			nil,
			func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{
					{
						Protocol:      "MongoDB",
						ActualSummary: "insert on eventsV2",
						Destination:   "mongo:27017",
					},
				}, nil
			},
		)

		_ = h.run(t)
		rep := h.report.report
		if len(rep.Tests) < 2 || len(rep.Tests[1].FailureInfo.UnmatchedCalls) != 1 {
			t.Fatalf("test-1 UnmatchedCalls = %+v; want its own miss attached", rep.Tests)
		}
	})
}
