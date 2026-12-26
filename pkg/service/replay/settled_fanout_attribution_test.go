package replay

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

type simTimingHook struct {
	TestHooks
	onSim func(tc *models.TestCase)
}

func (s simTimingHook) SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
	if s.onSim != nil {
		s.onSim(tc)
	}
	return s.TestHooks.SimulateRequest(ctx, tc, testSetID)
}

type settleHookInstr struct {
	*prInstr
	onUpdate func(params models.MockFilterParams)
	onClose  func(testName string)
}

func (s *settleHookInstr) UpdateMockParams(ctx context.Context, params models.MockFilterParams) error {
	if s.onUpdate != nil {
		s.onUpdate(params)
	}
	return s.prInstr.UpdateMockParams(ctx, params)
}

func (s *settleHookInstr) CloseActiveTestWindow(ctx context.Context, testName string) error {
	if s.onClose != nil {
		s.onClose(testName)
	}
	return nil
}

// TestPreResponseFanoutAndPostResponseSettleWindow proves both directions of
// call-arrival attribution during a test window's settle drain:
//  1. Pre-response fanout calls stamped at accept/first-read (At < respAt,
//     ArrivalAt=true) whose misses drain during serveExactPool settle stay in
//     test-1's UnmatchedCalls (16/16) and keep test-1 FAILED.
//  2. A genuine post-response call made right after response receipt
//     (At > respAt, ArrivalAt=true) whose miss drains inside the SAME
//     serveExactPool settle window before settle returns is classified as a
//     post-response OutsideTestMiss (notice-only) and never turns test-1 red.
func TestPreResponseFanoutAndPostResponseSettleWindow(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("16 pre-response fanout calls stay in test-1 while post-response call during settle goes to OutsideTestMisses", func(t *testing.T) {
				var (
					mu          sync.Mutex
					pendingMiss []models.UnmatchedCall
				)
				h := newPartialRunHarness(t, 1, 0)
				h.replayer.config.Test.StrictMockWindow = true
				seedOwnedHTTPMock(h, "test-1", "mock-fanout-0", "http://localhost:8096/fanout/0")
				valDiff := []models.MockFieldDiff{{Path: "body.id", Kind: models.DiffKindValueChanged}}
				preAt := time.Now()
				time.Sleep(3 * time.Millisecond)

				populateSettle := func() {
					// Inside settle window: simulate both the 16 pre-response
					// fanout misses (stamped before respAt) and a genuine
					// post-response call arriving right after HTTP 200 while
					// settle is still open.
					time.Sleep(3 * time.Millisecond)
					postAt := time.Now()
					mu.Lock()
					pendingMiss = make([]models.UnmatchedCall, 0, 17)
					for i := 0; i < 16; i++ {
						pendingMiss = append(pendingMiss, models.UnmatchedCall{
							Protocol:      "HTTP",
							ActualSummary: fmt.Sprintf("GET /fanout/%d", i),
							Destination:   "localhost:8096",
							ClosestMock:   "mock-fanout-0",
							MatchPhase:    models.MatchPhaseBody,
							Differs:       []string{"body.id"},
							FieldDiffs:    valDiff,
							Kind:          models.MissInTest,
							At:            preAt,
							ArrivalAt:     true,
							Marked:        models.MissMark{Known: true, Test: "test-1"},
						})
					}
					pendingMiss = append(pendingMiss, models.UnmatchedCall{
						Protocol:        "HTTP",
						ActualSummary:   "POST /audit-after-answer",
						Destination:     "localhost:8096",
						ClosestMock:     "mock-audit-1",
						Differs:         []string{"body.ts"},
						Kind:            models.MissInTest,
						At:              postAt,
						ArrivalAt:       true,
						KernelArrivalAt: true,
						Marked:          models.MissMark{Known: true, Test: "test-1"},
					})
					mu.Unlock()
					// Keep settle open slightly longer so postAt is strictly
					// inside (respAt, settledAt).
					time.Sleep(3 * time.Millisecond)
				}
				hook := &settleHookInstr{
					prInstr: h.instr,
					onUpdate: func(params models.MockFilterParams) {
						if params.Exact != nil && params.Exact.Test == "" {
							populateSettle()
						}
					},
					onClose: func(testName string) {
						if testName == "test-1" {
							populateSettle()
						}
					},
				}
				h.replayer.instrumentation = hook
				h.instr.mockErrorsFor = misses(func() ([]models.UnmatchedCall, error) {
					mu.Lock()
					out := append([]models.UnmatchedCall(nil), pendingMiss...)
					pendingMiss = nil
					mu.Unlock()
					return out, nil
				})

				status, err := h.replayer.RunTestSet(context.Background(), "test-set-0", "run-1", false)
				if err != nil {
					t.Fatalf("RunTestSet error: %v", err)
				}
				if status != models.TestSetStatusFailed {
					t.Fatalf("status = %s, want FAILED (pre-response fanout misses)", status)
				}
				if len(h.report.report.Tests) != 1 {
					t.Fatalf("tests = %d, want 1", len(h.report.report.Tests))
				}
				gotInTest := len(h.report.report.Tests[0].FailureInfo.UnmatchedCalls)
				if gotInTest != 16 {
					t.Fatalf("test-1 UnmatchedCalls = %d, want 16 (pre-response fanout only)", gotInTest)
				}
				gotOutside := len(h.report.report.OutsideTestMisses)
				if gotOutside != 1 {
					t.Fatalf("OutsideTestMisses = %d, want 1 (post-response call during settle): %+v", gotOutside, h.report.report.OutsideTestMisses)
				}
				if !strings.HasPrefix(h.report.report.OutsideTestMisses[0].Call, "POST /") || h.report.report.OutsideTestMisses[0].Count != 1 {
					t.Fatalf("OutsideTestMisses[0] = %+v, want Call prefix POST / with Count=1", h.report.report.OutsideTestMisses[0])
				}
			})

			t.Run("post-response-only call during settle keeps test-1 PASSED", func(t *testing.T) {
				var (
					mu          sync.Mutex
					pendingMiss []models.UnmatchedCall
				)
				h := newPartialRunHarness(t, 1, 0)
				h.replayer.config.Test.StrictMockWindow = true
				populatePost := func() {
					// Genuine post-response fire-and-forget call arriving right
					// after HTTP 200 inside the settle window, before settle returns.
					time.Sleep(3 * time.Millisecond)
					mu.Lock()
					pendingMiss = []models.UnmatchedCall{{
						Protocol:        "HTTP",
						ActualSummary:   "POST /afteranswer-audit",
						Destination:     "localhost:8096",
						ClosestMock:     "mock-audit-1",
						Differs:         []string{"body.ts"},
						Kind:            models.MissInTest,
						At:              time.Now(),
						ArrivalAt:       true,
						KernelArrivalAt: true,
						Marked:          models.MissMark{Known: true, Test: "test-1"},
					}}
					mu.Unlock()
					time.Sleep(3 * time.Millisecond)
				}
				hook := &settleHookInstr{
					prInstr: h.instr,
					onUpdate: func(params models.MockFilterParams) {
						if params.Exact != nil && params.Exact.Test == "" {
							populatePost()
						}
					},
					onClose: func(testName string) {
						if testName == "test-1" {
							populatePost()
						}
					},
				}
				h.replayer.instrumentation = hook
				h.instr.mockErrorsFor = misses(func() ([]models.UnmatchedCall, error) {
					mu.Lock()
					out := append([]models.UnmatchedCall(nil), pendingMiss...)
					pendingMiss = nil
					mu.Unlock()
					return out, nil
				})

				status, err := h.replayer.RunTestSet(context.Background(), "test-set-0", "run-1", false)
				if err != nil {
					t.Fatalf("RunTestSet error: %v", err)
				}
				if status != models.TestSetStatusPassed {
					t.Fatalf("status = %s, want PASSED (post-response call during settle must stay notice-only)", status)
				}
				if len(h.report.report.Tests[0].FailureInfo.UnmatchedCalls) != 0 {
					t.Fatalf("test-1 UnmatchedCalls = %d, want 0", len(h.report.report.Tests[0].FailureInfo.UnmatchedCalls))
				}
				if len(h.report.report.OutsideTestMisses) != 1 {
					t.Fatalf("OutsideTestMisses = %d, want 1", len(h.report.report.OutsideTestMisses))
				}
			})

			t.Run("userspace-only timestamp after respAt without KernelArrivalAt stays in test", func(t *testing.T) {
				h := newPartialRunHarness(t, 1, 0)
				h.replayer.config.Test.StrictMockWindow = true
				seedOwnedHTTPMock(h, "test-1", "mock-fanout-0", "http://localhost:8096/fanout/0")
				valDiff := []models.MockFieldDiff{{Path: "body.id", Kind: models.DiffKindValueChanged}}
				h.instr.mockErrorsFor = misses(func() ([]models.UnmatchedCall, error) {
					return []models.UnmatchedCall{{
						Protocol:        "HTTP",
						ActualSummary:   "GET /fanout/0",
						Destination:     "localhost:8096",
						ClosestMock:     "mock-fanout-0",
						MatchPhase:      models.MatchPhaseBody,
						Differs:         []string{"body.id"},
						FieldDiffs:      valDiff,
						Kind:            models.MissInTest,
						At:              time.Now().Add(50 * time.Millisecond),
						ArrivalAt:       true,
						KernelArrivalAt: false,
						Marked:          models.MissMark{Known: true, Test: "test-1"},
					}}, nil
				})
				status := h.run(t)
				if status != models.TestSetStatusFailed {
					t.Fatalf("status = %s, want FAILED (miss without kernel timestamp must stay in test)", status)
				}
				rep := h.report.report
				if len(rep.Tests) != 1 || len(rep.Tests[0].FailureInfo.UnmatchedCalls) != 1 {
					t.Fatalf("test-1 UnmatchedCalls = %+v, want 1", rep.Tests)
				}
				if len(rep.OutsideTestMisses) != 0 {
					t.Fatalf("OutsideTestMisses = %+v, want empty when KernelArrivalAt=false", rep.OutsideTestMisses)
				}
			})
		})
	}
}

// TestPlainModeMid16FanoutStragglersReattributedByKernelRxTimestamp reproduces
// plain `keploy test` (KEPLOY_PROVEN=0, SettleReads=false) with 3 tests
// (test-1, test-2 fanout of 16 unrecorded calls, test-3) where 4 of the 16
// pre-response calls finish parsing after test-2's window closes and arrive in
// test-3's read as between_tests, trailing_earlier_test, or unflagged calls.
// Every call whose kernel SO_TIMESTAMPNS arrival lies inside [reqSentAt, respAt)
// of test-2 must be reattributed to test-2's FailureInfo.UnmatchedCalls with
// KernelArrivalAt=true and never appear in OutsideTestMisses or test-3, while
// a genuine post-response between-tests call stays in OutsideTestMisses.
func TestPlainModeMid16FanoutStragglersReattributedByKernelRxTimestamp(t *testing.T) {
	t.Setenv(provenswitch.Env, "0")

	t.Run("mid_set_fanout_16_reattributed_to_test2_and_genuine_between_stays_outside", func(t *testing.T) {
		var (
			mu          sync.Mutex
			callNum     int
			t2InWindow  time.Time
			t2PostGapAt time.Time
		)
		h := newPartialRunHarness(t, 3, 0)
		h.replayer.hookImpl = simTimingHook{
			TestHooks: h.replayer.hookImpl,
			onSim: func(tc *models.TestCase) {
				if tc.Name == "test-2" {
					time.Sleep(2 * time.Millisecond)
					mu.Lock()
					t2InWindow = time.Now()
					mu.Unlock()
					time.Sleep(2 * time.Millisecond)
				}
			},
		}
		h.instr.mockErrorsFor = func() ([]models.UnmatchedCall, error) {
			mu.Lock()
			callNum++
			n := callNum
			mu.Unlock()
			switch n {
			case 1:
				// test-1 has no misses.
				return nil, nil
			case 2:
				// test-2 (GET /fanout): 12 of 16 misses arrived before test-2's
				// GetMockErrors returned.
				mu.Lock()
				inAt := t2InWindow
				mu.Unlock()
				out := make([]models.UnmatchedCall, 0, 12)
				for i := 0; i < 12; i++ {
					// Half of the in-window calls (6..11) reached MarkCallRound
					// after serveExactPool switched off test-2's view, so they
					// arrive in test-2's own read tagged Kind=MissOutsideTest
					// while carrying a kernel SO_TIMESTAMPNS inside test-2.
					kind := models.MissInTest
					marked := models.MissMark{Known: true, Test: "test-2"}
					if i >= 6 {
						kind = models.MissOutsideTest
						marked = models.MissMark{}
					}
					out = append(out, models.UnmatchedCall{
						Protocol:        "HTTP",
						ActualSummary:   fmt.Sprintf("GET /fanout/%d", i),
						Destination:     "127.0.0.1:18096",
						Kind:            kind,
						At:              inAt,
						ArrivalAt:       true,
						KernelArrivalAt: true,
						Marked:          marked,
					})
				}
				return out, nil
			case 3:
				// test-3's read picks up the 4 remaining stragglers of test-2
				// (2 wrapped Between after serveExactPool, 1 wrapped Late,
				// 1 unflagged in test-3) PLUS 1 genuine post-response
				// between-tests call made after test-2 answered HTTP 200.
				mu.Lock()
				inAt := t2InWindow
				gapAt := t2PostGapAt
				mu.Unlock()
				return []models.UnmatchedCall{
					{
						Protocol:        "HTTP",
						ActualSummary:   "GET /fanout/12",
						Destination:     "127.0.0.1:18096",
						Kind:            models.MissOutsideTest,
						Between:         true,
						At:              inAt,
						ArrivalAt:       true,
						KernelArrivalAt: true,
					},
					{
						Protocol:        "HTTP",
						ActualSummary:   "GET /fanout/13",
						Destination:     "127.0.0.1:18096",
						Kind:            models.MissOutsideTest,
						Between:         true,
						At:              inAt,
						ArrivalAt:       true,
						KernelArrivalAt: true,
					},
					{
						Protocol:        "HTTP",
						ActualSummary:   "GET /fanout/14",
						Destination:     "127.0.0.1:18096",
						Kind:            models.MissInTest,
						Late:            true,
						MadeIn:          "test-2",
						At:              inAt,
						ArrivalAt:       true,
						KernelArrivalAt: true,
						Marked:          models.MissMark{Known: true, Test: "test-2"},
					},
					{
						Protocol:        "HTTP",
						ActualSummary:   "GET /fanout/15",
						Destination:     "127.0.0.1:18096",
						Kind:            models.MissInTest,
						At:              inAt,
						ArrivalAt:       true,
						KernelArrivalAt: true,
						Marked:          models.MissMark{Known: true, Test: "test-3"},
					},
					{
						Protocol:        "HTTP",
						ActualSummary:   "POST /genuine-between",
						Destination:     "127.0.0.1:18096",
						Kind:            models.MissOutsideTest,
						Between:         true,
						At:              gapAt,
						ArrivalAt:       true,
						KernelArrivalAt: true,
					},
				}, nil
			default:
				return nil, nil
			}
		}
		hook := &settleHookInstr{
			prInstr: h.instr,
			onUpdate: func(params models.MockFilterParams) {
				if params.Exact != nil && params.Exact.Test == "" {
					mu.Lock()
					if !t2InWindow.IsZero() && t2PostGapAt.IsZero() {
						time.Sleep(2 * time.Millisecond)
						t2PostGapAt = time.Now()
						time.Sleep(2 * time.Millisecond)
					}
					mu.Unlock()
				}
			},
			onClose: func(testName string) {
				if testName == "test-2" {
					mu.Lock()
					time.Sleep(2 * time.Millisecond)
					t2PostGapAt = time.Now()
					time.Sleep(2 * time.Millisecond)
					mu.Unlock()
				}
			},
		}
		h.replayer.instrumentation = hook

		status, err := h.replayer.RunTestSet(context.Background(), "test-set-0", "run-1", false)
		if err != nil {
			t.Fatalf("RunTestSet error: %v", err)
		}
		if status != models.TestSetStatusPassed {
			t.Fatalf("status = %s, want PASSED (unrecorded misses in plain mode)", status)
		}
		rep := h.report.report
		if len(rep.Tests) != 3 {
			t.Fatalf("tests = %d, want 3", len(rep.Tests))
		}
		if got := len(rep.Tests[0].FailureInfo.UnmatchedCalls); got != 0 {
			t.Fatalf("test-1 UnmatchedCalls = %d, want 0", got)
		}
		if got := len(rep.Tests[2].FailureInfo.UnmatchedCalls); got != 0 {
			t.Fatalf("test-3 UnmatchedCalls = %d, want 0 (no bleed from test-2)", got)
		}
		t2Calls := rep.Tests[1].FailureInfo.UnmatchedCalls
		if len(t2Calls) != 16 {
			t.Fatalf("test-2 UnmatchedCalls = %d, want 16 (12 in-window + 4 kernel-reattributed stragglers); outside=%+v", len(t2Calls), rep.OutsideTestMisses)
		}
		for i, c := range t2Calls {
			if !c.KernelArrivalAt || c.At.IsZero() {
				t.Fatalf("test-2 call[%d] (%s): KernelArrivalAt=%v At=%v, want true + non-zero", i, c.ActualSummary, c.KernelArrivalAt, c.At)
			}
			if c.Between || c.Late || c.BeforeSet {
				t.Fatalf("test-2 call[%d] (%s): flags Between=%v Late=%v BeforeSet=%v, want all false", i, c.ActualSummary, c.Between, c.Late, c.BeforeSet)
			}
		}
		if len(rep.OutsideTestMisses) != 1 || rep.OutsideTestMisses[0].When != models.OutsideBetweenTests || rep.OutsideTestMisses[0].Count != 1 {
			t.Fatalf("OutsideTestMisses = %+v, want 1 genuine between_tests notice only", rep.OutsideTestMisses)
		}
	})

	t.Run("last_test_fanout_straggler_from_set_end_read_reattributed_to_last_test", func(t *testing.T) {
		var (
			mu      sync.Mutex
			callNum int
			t1InAt  time.Time
		)
		h := newPartialRunHarness(t, 1, 0)
		h.replayer.hookImpl = simTimingHook{
			TestHooks: h.replayer.hookImpl,
			onSim: func(tc *models.TestCase) {
				if tc.Name == "test-1" {
					time.Sleep(2 * time.Millisecond)
					mu.Lock()
					t1InAt = time.Now()
					mu.Unlock()
					time.Sleep(2 * time.Millisecond)
				}
			},
		}
		h.instr.mockErrorsFor = func() ([]models.UnmatchedCall, error) {
			mu.Lock()
			callNum++
			n := callNum
			inAt := t1InAt
			mu.Unlock()
			switch n {
			case 1:
				return []models.UnmatchedCall{{
					Protocol:        "HTTP",
					ActualSummary:   "GET /fanout/0",
					Destination:     "127.0.0.1:18096",
					Kind:            models.MissInTest,
					At:              inAt,
					ArrivalAt:       true,
					KernelArrivalAt: true,
					Marked:          models.MissMark{Known: true, Test: "test-1"},
				}}, nil
			case 2:
				// readAfterLastTest picks up the straggler marked MissOutsideTest
				// after serveExactPool moved off test-1's view.
				return []models.UnmatchedCall{{
					Protocol:        "HTTP",
					ActualSummary:   "GET /fanout/1",
					Destination:     "127.0.0.1:18096",
					Kind:            models.MissOutsideTest,
					At:              inAt,
					ArrivalAt:       true,
					KernelArrivalAt: true,
				}}, nil
			default:
				return nil, nil
			}
		}

		status, err := h.replayer.RunTestSet(context.Background(), "test-set-0", "run-1", false)
		if err != nil {
			t.Fatalf("RunTestSet error: %v", err)
		}
		if status != models.TestSetStatusPassed {
			t.Fatalf("status = %s, want PASSED", status)
		}
		rep := h.report.report
		if len(rep.Tests) != 1 || len(rep.Tests[0].FailureInfo.UnmatchedCalls) != 2 {
			t.Fatalf("test-1 UnmatchedCalls = %+v, want 2; outside=%+v", rep.Tests, rep.OutsideTestMisses)
		}
		if len(rep.OutsideTestMisses) != 0 {
			t.Fatalf("OutsideTestMisses = %+v, want empty", rep.OutsideTestMisses)
		}
	})

	t.Run("without_KernelArrivalAt_between_straggler_stays_outside", func(t *testing.T) {
		var (
			mu      sync.Mutex
			callNum int
			t2InAt  time.Time
		)
		h := newPartialRunHarness(t, 3, 0)
		h.replayer.hookImpl = simTimingHook{
			TestHooks: h.replayer.hookImpl,
			onSim: func(tc *models.TestCase) {
				if tc.Name == "test-2" {
					time.Sleep(2 * time.Millisecond)
					mu.Lock()
					t2InAt = time.Now()
					mu.Unlock()
					time.Sleep(2 * time.Millisecond)
				}
			},
		}
		h.instr.mockErrorsFor = func() ([]models.UnmatchedCall, error) {
			mu.Lock()
			callNum++
			n := callNum
			inAt := t2InAt
			mu.Unlock()
			if n == 3 {
				return []models.UnmatchedCall{{
					Protocol:        "HTTP",
					ActualSummary:   "GET /fanout/no-kernel",
					Destination:     "127.0.0.1:18096",
					Kind:            models.MissOutsideTest,
					Between:         true,
					At:              inAt,
					ArrivalAt:       true,
					KernelArrivalAt: false,
				}}, nil
			}
			return nil, nil
		}
		status, err := h.replayer.RunTestSet(context.Background(), "test-set-0", "run-1", false)
		if err != nil {
			t.Fatalf("RunTestSet error: %v", err)
		}
		if status != models.TestSetStatusPassed {
			t.Fatalf("status = %s, want PASSED", status)
		}
		rep := h.report.report
		if got := len(rep.Tests[1].FailureInfo.UnmatchedCalls); got != 0 {
			t.Fatalf("test-2 UnmatchedCalls = %d, want 0 when KernelArrivalAt=false", got)
		}
		if len(rep.OutsideTestMisses) != 1 || rep.OutsideTestMisses[0].When != models.OutsideBetweenTests {
			t.Fatalf("OutsideTestMisses = %+v, want 1 between_tests when KernelArrivalAt=false", rep.OutsideTestMisses)
		}
	})
}
