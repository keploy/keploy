package replay

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestCase28a_ProdOutsideTestCallsPassWithOneNotice models a production
// recording where background workers fire before the first test, between
// tests, held across test windows, and after the last test while every
// recorded test passes on its own calls. Matching v3.13.23, calls made
// outside every test (BeforeSet, Between, Held, after-last-test) must:
//   - leave every test and the set PASSED (never failing or unjudged),
//   - be recorded in TestReport.OutsideTestMisses (never UnclaimedCalls),
//   - emit ONE clear Info notice summarizing all outside-of-test misses.
func TestCase28a_ProdOutsideTestCallsPassWithOneNotice(t *testing.T) {
	h := newPartialRunHarness(t, 3, 0)
	core, logs := observer.New(zap.InfoLevel)
	h.replayer.logger = zap.New(core)
	h.instr.mockErrorsFor = misses(
		func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{
				{Protocol: "Mongo", ActualSummary: "findAndModify usageBackfillCheckpoints", Destination: "mongo:27017", Kind: models.MissOutsideTest, BeforeSet: true},
				{Protocol: "Mongo", ActualSummary: "update loadTestRun", Destination: "mongo:27017", Kind: models.MissOutsideTest, BeforeSet: true},
			}, nil
		},
		func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{
				{Protocol: "Mongo", ActualSummary: "findAndModify ptw_endpoints", Destination: "mongo:27017", Kind: models.MissOutsideTest, Between: true},
			}, nil
		},
		nil,
		func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{
				{Protocol: "Kafka", ActualSummary: "Fetch orders", Destination: "kafka:9092", Kind: models.MissInTest, Held: true},
				{Protocol: "Mongo", ActualSummary: "endSessions", Destination: "mongo:27017", Kind: models.MissOutsideTest},
				{Protocol: "HTTP/2", ActualSummary: "POST /", Destination: "sqs.ap-south-1.amazonaws.com:443", Kind: models.MissOutsideTest},
			}, nil
		},
	)

	status := h.run(t)
	if status != models.TestSetStatusPassed {
		t.Fatalf("status = %s, want PASSED (reason: %q)", status, h.report.report.FailureReason)
	}
	rep := h.report.report
	if len(rep.UnclaimedCalls) != 0 {
		t.Fatalf("UnclaimedCalls = %+v, want empty", rep.UnclaimedCalls)
	}
	for _, r := range rep.Tests {
		if r.Status != models.TestStatusPassed || len(r.FailureInfo.UnmatchedCalls) != 0 {
			t.Fatalf("test %s = %s (unmatched %+v); want PASSED with 0 unmatched", r.TestCaseID, r.Status, r.FailureInfo.UnmatchedCalls)
		}
	}
	if len(rep.OutsideTestMisses) != 6 {
		t.Fatalf("OutsideTestMisses has %d entries (%+v), want 6", len(rep.OutsideTestMisses), rep.OutsideTestMisses)
	}
	wantWhen := []string{
		models.OutsideBeforeFirstTest,
		models.OutsideBeforeFirstTest,
		models.OutsideBetweenTests,
		models.OutsideHeld,
		models.OutsideAfterLastTest,
		models.OutsideAfterLastTest,
	}
	for i, w := range wantWhen {
		if rep.OutsideTestMisses[i].When != w {
			t.Errorf("OutsideTestMisses[%d].When = %q, want %q (%+v)", i, rep.OutsideTestMisses[i].When, w, rep.OutsideTestMisses[i])
		}
	}
	if n := logs.FilterMessageSnippet("6 calls outside every test got no recorded answer (fail nothing)").Len(); n != 1 {
		t.Fatalf("got %d Info outside-test summary notices, want exactly 1 (logs: %+v)", n, logs.All())
	}
}

// TestCase28a_InTestUnrecordedCallStillFails proves that making pure
// outside-of-test and Held calls notice-only NEVER weakens strict failure for
// calls inside a test:
//   - a test whose own response fails (e.g. from an unrecorded in-test call)
//     still fails the test and the set even alongside outside-of-test calls,
//   - a Late in-test call (decided after its test ended) still fails the set,
//   - a late in-test call arriving at the set-end read after the LAST test
//     (WG-1: MissInTest / Marked.Test with Late unset) still fails the set,
//   - a trailing call carrying an earlier test's bound variable (WG-2:
//     TrailsOf != "" with Between == true) still fails the set.
func TestCase28a_InTestUnrecordedCallStillFails(t *testing.T) {
	t.Run("in-test unrecorded call failing response stays red", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		h.replayer.hookImpl = prHooks{wrongBody: map[string]bool{"test-2": true}}
		h.instr.mockErrorsFor = misses(
			beforeFirst,
			func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{
					{Protocol: "Mongo", ActualSummary: "findAndModify orders", Destination: "mongo:27017", Kind: models.MissInTest},
				}, nil
			},
			afterLast,
		)
		status := h.run(t)
		if status != models.TestSetStatusFailed {
			t.Fatalf("status = %s, want FAILED", status)
		}
		rep := h.report.report
		if len(rep.Tests) != 2 || rep.Tests[0].Status != models.TestStatusPassed || rep.Tests[1].Status != models.TestStatusFailed {
			t.Fatalf("tests = %+v; want test-1 PASSED and test-2 FAILED", rep.Tests)
		}
		if len(rep.Tests[1].FailureInfo.UnmatchedCalls) != 1 || rep.Tests[1].FailureInfo.UnmatchedCalls[0].ActualSummary != "findAndModify orders" {
			t.Fatalf("test-2 unmatched = %+v; want in-test findAndModify orders", rep.Tests[1].FailureInfo.UnmatchedCalls)
		}
		if len(rep.OutsideTestMisses) != 2 {
			t.Fatalf("OutsideTestMisses = %+v; want before+after reported separately", rep.OutsideTestMisses)
		}
	})

	t.Run("late in-test unrecorded call still fails set", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{
				{Protocol: "Mongo", ActualSummary: "insert orders", Destination: "mongo:27017", Kind: models.MissInTest, Late: true, MadeIn: "test-1"},
			}, nil
		})
		if status := h.run(t); status != models.TestSetStatusFailed {
			t.Fatalf("status = %s, want FAILED for late in-test miss", status)
		}
		if len(h.report.report.UnclaimedCalls) != 1 || !h.report.report.UnclaimedCalls[0].Late {
			t.Fatalf("UnclaimedCalls = %+v, want late in-test miss", h.report.report.UnclaimedCalls)
		}
	})

	t.Run("WG-1 late in-test call arriving at set-end read after last test still fails set", func(t *testing.T) {
		h := newPartialRunHarness(t, 1, 0)
		h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{
				{Protocol: "Mongo", ActualSummary: "insert orders", Destination: "mongo:27017", Kind: models.MissInTest, Marked: models.MissMark{Test: "test-1", Known: true}},
			}, nil
		})
		if status := h.run(t); status != models.TestSetStatusFailed {
			t.Fatalf("status = %s, want FAILED for late in-test miss arriving at set-end read", status)
		}
		if len(h.report.report.UnclaimedCalls) != 1 || !h.report.report.UnclaimedCalls[0].Late || h.report.report.UnclaimedCalls[0].MadeIn != "test-1" {
			t.Fatalf("UnclaimedCalls = %+v, want late in-test miss attributed to test-1", h.report.report.UnclaimedCalls)
		}
	})

	t.Run("WG-2 TrailsOf call landing between two tests still fails set", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{
				{Protocol: "HTTP", ActualSummary: "POST /cleanup", Destination: "svc:8080", Kind: models.MissOutsideTest, Between: true, TrailsOf: "test-1"},
			}, nil
		})
		if status := h.run(t); status != models.TestSetStatusFailed {
			t.Fatalf("status = %s, want FAILED for TrailsOf call landing between tests", status)
		}
		if len(h.report.report.UnclaimedCalls) != 1 || !h.report.report.UnclaimedCalls[0].Late || h.report.report.UnclaimedCalls[0].MadeIn != "test-1" {
			t.Fatalf("UnclaimedCalls = %+v, want TrailsOf miss marked Late for test-1", h.report.report.UnclaimedCalls)
		}
		if reason := h.report.report.FailureReason; !strings.Contains(reason, "made in test test-1") || strings.Contains(reason, "between two tests") {
			t.Fatalf("FailureReason = %q; want late in-test attribution to test-1, not between two tests", reason)
		}
	})
}

// TestCase28a_NotOwnedOutsideCallStillReachesSetCallsHook proves CR-2: an
// unpaired NotOwned call recorded in another test that fires before the first
// test leaves the set PASSED (never failing it) while still reaching
// SetCallsHook so keploy record's worker-scope baking can move it to worker:.
func TestCase28a_NotOwnedOutsideCallStillReachesSetCallsHook(t *testing.T) {
	h := newPartialRunHarness(t, 2, 0)
	rec := &setCallsRecorder{TestHooks: h.replayer.GetTestHooks()}
	h.replayer.SetTestHooks(rec)
	h.instr.mockErrorsFor = misses(func() ([]models.UnmatchedCall, error) {
		return []models.UnmatchedCall{
			{Protocol: "HTTP", ActualSummary: "DELETE /msg", Destination: "sqs:4566", Kind: models.MissOutsideTest, BeforeSet: true, ClosestMock: "mock-6", NotOwned: true},
		}, nil
	})

	status := h.run(t)
	if status != models.TestSetStatusPassed {
		t.Fatalf("status = %s, want PASSED", status)
	}
	h.replayer.tellSetEnd("test-set-0", status, nil)
	got := rec.last()
	if len(got) != 1 || got[0].ClosestMock != "mock-6" || !got[0].NotOwned || !got[0].BeforeSet {
		t.Fatalf("SetCallsHook got %+v, want unpaired NotOwned BeforeSet call for worker-scope baking", got)
	}

	// Verify a subsequent early-return set (NO_TESTS_TO_RUN) never inherits
	// test-set-0's stale outside-of-test NotOwned calls.
	h.cases = nil
	h.replayer.testDB = &prTestDB{}
	status2 := h.run(t)
	if status2 != models.TestSetStatusNoTestsToRun {
		t.Fatalf("second set status = %s, want NO_TESTS_TO_RUN", status2)
	}
	h.replayer.tellSetEnd("test-set-1", status2, nil)
	if stale := rec.last(); len(stale) != 0 {
		t.Fatalf("early-return set inherited stale SetCallsHook calls: %+v", stale)
	}
}

// TestCase28a_AppNeverReadyBecauseOfOutsideCallStillFails proves that if a
// startup call outside every test causes the application to exit before it
// ever accepts a connection, RunTestSet MUST fail (APP_HALTED with non-nil
// error and zero test results), never pass.
func TestCase28a_AppNeverReadyBecauseOfOutsideCallStillFails(t *testing.T) {
	refusing := net.JoinHostPort("127.0.0.1", strconv.Itoa(testnet.SharedPort(t)))
	h := newPartialRunHarness(t, 2, 0)
	for _, tc := range h.cases {
		tc.HTTPReq.URL = "http://" + refusing + "/x"
	}
	h.instr.mockErrorsFor = misses(beforeFirst)
	var exit sync.Once
	core, _ := observer.New(zapcore.InfoLevel)
	h.replayer.logger = zap.New(core, zap.Hooks(func(e zapcore.Entry) error {
		if strings.Contains(e.Message, "waiting for the application to accept a connection on "+refusing) ||
			strings.Contains(e.Message, "the first test's address taking a connect decides") {
			exit.Do(func() { close(h.instr.appStopped) })
		}
		return nil
	}))
	ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
	defer cancel()
	status, err := h.replayer.RunTestSet(ctx, "test-set-0", "test-run-0", false)
	if status == models.TestSetStatusPassed {
		t.Fatalf("status = %s; an app that exited before readiness must NEVER pass", status)
	}
	if status != models.TestSetStatusAppHalted {
		t.Fatalf("status = %s, want APP_HALTED", status)
	}
	if err == nil || !strings.Contains(err.Error(), "exited before it accepted a connection") {
		t.Fatalf("err = %v, want exited before it accepted a connection", err)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v reads as user abort instead of app halt", err)
	}
	if len(h.report.results) != 0 {
		t.Fatalf("results = %d, want 0 when app never got ready", len(h.report.results))
	}
}
