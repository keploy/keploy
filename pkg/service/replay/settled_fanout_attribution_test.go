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
						Protocol:      "HTTP",
						ActualSummary: "POST /audit-after-answer",
						Destination:   "localhost:8096",
						ClosestMock:   "mock-audit-1",
						Differs:       []string{"body.ts"},
						Kind:          models.MissInTest,
						At:            postAt,
						ArrivalAt:     true,
						Marked:        models.MissMark{Known: true, Test: "test-1"},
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
						Protocol:      "HTTP",
						ActualSummary: "POST /afteranswer-audit",
						Destination:   "localhost:8096",
						ClosestMock:   "mock-audit-1",
						Differs:       []string{"body.ts"},
						Kind:          models.MissInTest,
						At:            time.Now(),
						ArrivalAt:     true,
						Marked:        models.MissMark{Known: true, Test: "test-1"},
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
		})
	}
}
