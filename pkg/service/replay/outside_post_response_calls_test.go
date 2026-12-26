package replay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestOutsideTestCallsPassWithOneNotice verifies that calls made outside every
// test (BeforeSet, Between, Held, after-last-test) leave every test and the
// set PASSED, are recorded in OutsideTestMisses (never UnclaimedCalls), and
// emit ONE Info notice.
func TestOutsideTestCallsPassWithOneNotice(t *testing.T) {
	h := newPartialRunHarness(t, 3, 0)
	core, logs := observer.New(zap.InfoLevel)
	h.replayer.logger = zap.New(core)
	h.instr.mockErrorsFor = misses(
		func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{
				{Protocol: "Mongo", ActualSummary: "findAndModify usageBackfillCheckpoints", Destination: "mongo:27017", ClosestMock: "mock-boot-1", Differs: []string{"body.ver"}, Kind: models.MissOutsideTest, BeforeSet: true},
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

// TestPostResponseCallsAreNoticeInEveryWindow proves that a call made AFTER a
// test's response was received (e.g. a fire-and-forget audit write or publish
// fired 0 ms or 5 ms after response receipt) ALWAYS yields ONE notice and
// leaves the set PASSED — whichever window decides it (the test's own read,
// a later test's read as Late/Between, or SetEndRead on the last test), and
// even when it has a ClosestMock counterpart.
func TestPostResponseCallsAreNoticeInEveryWindow(t *testing.T) {
	type windowCase struct {
		name      string
		delay     time.Duration
		delivered string // "own", "next-late", "set-end-late", "next-trails"
		wantWhen  string
	}
	cases := []windowCase{
		{name: "0ms-after-response-own-read", delay: 0, delivered: "own", wantWhen: models.OutsideBetweenTests},
		{name: "5ms-after-response-own-read", delay: 5 * time.Millisecond, delivered: "own", wantWhen: models.OutsideBetweenTests},
		{name: "0ms-after-response-late-in-next-read", delay: 0, delivered: "next-late", wantWhen: models.OutsideBetweenTests},
		{name: "5ms-after-response-late-in-next-read", delay: 5 * time.Millisecond, delivered: "next-late", wantWhen: models.OutsideBetweenTests},
		{name: "0ms-after-response-late-at-set-end", delay: 0, delivered: "set-end-late", wantWhen: models.OutsideAfterLastTest},
		{name: "5ms-after-response-late-at-set-end", delay: 5 * time.Millisecond, delivered: "set-end-late", wantWhen: models.OutsideAfterLastTest},
		{name: "5ms-after-response-trails-in-next-read", delay: 5 * time.Millisecond, delivered: "next-trails", wantWhen: models.OutsideBetweenTests},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for run := 0; run < 20; run++ {
				h := newPartialRunHarness(t, 2, 0)
				core, logs := observer.New(zap.InfoLevel)
				h.replayer.logger = zap.New(core)

				// Fire-and-forget call timestamp is captured AFTER SimulateRequest
				// returned (when GetMockErrors runs, noteResponseReceived has
				// already recorded test-1 or test-2's response receipt).
				var callAt time.Time
				postRespCall := func(owner string, late, between bool, trails string) models.UnmatchedCall {
					if tc.delay > 0 && run == 0 {
						time.Sleep(tc.delay)
					}
					d := tc.delay
					if d == 0 {
						d = time.Nanosecond
					}
					callAt = time.Now().Add(d)
					return models.UnmatchedCall{
						Protocol:        "HTTP",
						ActualSummary:   "POST /audit",
						Destination:     "audit:8080",
						ClosestMock:     "mock-audit-1",
						Differs:         []string{"body.ts"},
						Kind:            models.MissInTest,
						Marked:          models.MissMark{Known: true, Test: owner},
						Late:            late,
						MadeIn:          owner,
						Between:         between,
						TrailsOf:        trails,
						At:              callAt,
						ArrivalAt:       true,
						KernelArrivalAt: true,
					}
				}

				switch tc.delivered {
				case "own":
					h.instr.mockErrorsFor = misses(func() ([]models.UnmatchedCall, error) {
						c := postRespCall("test-1", false, false, "")
						c.MadeIn = ""
						return []models.UnmatchedCall{c}, nil
					})
				case "next-late":
					h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
						return []models.UnmatchedCall{postRespCall("test-1", true, false, "")}, nil
					})
				case "set-end-late":
					h.instr.mockErrorsFor = misses(nil, nil, func() ([]models.UnmatchedCall, error) {
						return []models.UnmatchedCall{postRespCall("test-2", true, false, "")}, nil
					})
				case "next-trails":
					h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
						c := postRespCall("test-1", false, true, "test-1")
						c.MadeIn = ""
						return []models.UnmatchedCall{c}, nil
					})
				}

				status := h.run(t)
				if status != models.TestSetStatusPassed {
					t.Fatalf("run %d: status = %s, want PASSED (reason: %q, unclaimed: %+v)", run, status, h.report.report.FailureReason, h.report.report.UnclaimedCalls)
				}
				rep := h.report.report
				if len(rep.UnclaimedCalls) != 0 {
					t.Fatalf("run %d: UnclaimedCalls = %+v, want empty", run, rep.UnclaimedCalls)
				}
				for _, r := range rep.Tests {
					if r.Status != models.TestStatusPassed || len(r.FailureInfo.UnmatchedCalls) != 0 {
						t.Fatalf("run %d: test %s = %s (unmatched %+v); want PASSED with 0 unmatched", run, r.TestCaseID, r.Status, r.FailureInfo.UnmatchedCalls)
					}
				}
				if len(rep.OutsideTestMisses) != 1 || rep.OutsideTestMisses[0].When != tc.wantWhen {
					t.Fatalf("run %d: OutsideTestMisses = %+v, want 1 entry with When=%q", run, rep.OutsideTestMisses, tc.wantWhen)
				}
				if n := logs.FilterMessageSnippet("1 call outside every test got no recorded answer (fail nothing)").Len(); n != 1 {
					t.Fatalf("run %d: got %d Info notices, want 1", run, n)
				}
			}
		})
	}
}

// TestBeforeResponseCallsStayRedInEveryWindow verifies that a call made BEFORE
// its test's response was received stays RED in every delivery window (the
// test's own read, late in a subsequent test's read, or at set-end read), and
// works under both the default exact-matching path and with the proven switch.
// seedOwnedHTTPMock attaches a real HTTP mock owned by testName in h's mock
// store and mappings so exact-plan counterpart verdicts run end-to-end.
func seedOwnedHTTPMock(h *prRun, testName, mockName, rawURL string) {
	h.mocks.filtered = append(h.mocks.filtered, &models.Mock{
		Version: models.GetVersion(),
		Name:    mockName,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "POST", URL: rawURL},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
		},
	})
	h.mappings.exists = true
	if h.mappings.onDisk == nil {
		h.mappings.onDisk = map[string][]models.MockEntry{}
	}
	h.mappings.onDisk[testName] = append(h.mappings.onDisk[testName], models.MockEntry{
		Name: mockName,
		Kind: string(models.HTTP),
	})
}

func TestBeforeResponseCallsStayRedInEveryWindow(t *testing.T) {
	valDiff := []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}}

	t.Run("before-response call in own read fails test", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		seedOwnedHTTPMock(h, "test-1", "mock-charge-1", "http://pay:8080/charge")
		beforeResp := time.Now().Add(-time.Second)
		h.instr.mockErrorsFor = misses(func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /charge",
				Destination:   "pay:8080",
				ClosestMock:   "mock-charge-1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.amount"},
				FieldDiffs:    valDiff,
				Kind:          models.MissInTest,
				Marked:        models.MissMark{Known: true, Test: "test-1"},
				At:            beforeResp,
				ArrivalAt:     true,
			}}, nil
		})
		_ = h.run(t)
		if len(h.report.report.Tests) == 0 || h.report.report.Tests[0].Status != models.TestStatusFailed {
			t.Fatalf("test-1 = %+v, want FAILED", h.report.report.Tests)
		}
		if len(h.report.report.Tests[0].FailureInfo.UnmatchedCalls) != 1 {
			t.Fatalf("test-1 UnmatchedCalls = %+v, want 1", h.report.report.Tests[0].FailureInfo.UnmatchedCalls)
		}
		if len(h.report.report.OutsideTestMisses) != 0 {
			t.Fatalf("OutsideTestMisses = %+v, want empty for before-response in-test miss", h.report.report.OutsideTestMisses)
		}
	})

	t.Run("before-response call decided late in next read fails set", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		seedOwnedHTTPMock(h, "test-1", "mock-charge-1", "http://pay:8080/charge")
		beforeResp := time.Now().Add(-time.Second)
		h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /charge",
				Destination:   "pay:8080",
				ClosestMock:   "mock-charge-1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.amount"},
				FieldDiffs:    valDiff,
				Kind:          models.MissInTest,
				Marked:        models.MissMark{Known: true, Test: "test-1"},
				Late:          true,
				MadeIn:        "test-1",
				At:            beforeResp,
				ArrivalAt:     true,
			}}, nil
		})
		status := h.run(t)
		if status != models.TestSetStatusFailed {
			t.Fatalf("status = %s, want FAILED (reason: %q)", status, h.report.report.FailureReason)
		}
		if len(h.report.report.UnclaimedCalls) != 1 || !h.report.report.UnclaimedCalls[0].Late || h.report.report.UnclaimedCalls[0].MadeIn != "test-1" {
			t.Fatalf("UnclaimedCalls = %+v, want before-response Late call attributed to test-1", h.report.report.UnclaimedCalls)
		}
		if len(h.report.report.OutsideTestMisses) != 0 {
			t.Fatalf("OutsideTestMisses = %+v, want empty", h.report.report.OutsideTestMisses)
		}
	})

	t.Run("before-response call arriving at set-end read fails set", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		seedOwnedHTTPMock(h, "test-2", "mock-charge-1", "http://pay:8080/charge")
		beforeResp := time.Now().Add(-time.Second)
		h.instr.mockErrorsFor = misses(nil, nil, func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /charge",
				Destination:   "pay:8080",
				ClosestMock:   "mock-charge-1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.amount"},
				FieldDiffs:    valDiff,
				Kind:          models.MissInTest,
				Marked:        models.MissMark{Known: true, Test: "test-2"},
				At:            beforeResp,
				ArrivalAt:     true,
			}}, nil
		})
		if status := h.run(t); status != models.TestSetStatusFailed {
			t.Fatalf("status = %s, want FAILED for before-response call at set-end read", status)
		}
		if len(h.report.report.UnclaimedCalls) != 1 || !h.report.report.UnclaimedCalls[0].Late || h.report.report.UnclaimedCalls[0].MadeIn != "test-2" {
			t.Fatalf("UnclaimedCalls = %+v, want Late call attributed to test-2", h.report.report.UnclaimedCalls)
		}
	})

	t.Run("before-response TrailsOf call landing between tests fails set", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		seedOwnedHTTPMock(h, "test-1", "mock-cleanup-1", "http://svc:8080/cleanup")
		beforeResp := time.Now().Add(-time.Second)
		h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /cleanup",
				Destination:   "svc:8080",
				ClosestMock:   "mock-cleanup-1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.id"},
				FieldDiffs:    []models.MockFieldDiff{{Path: "body.id", Kind: models.DiffKindValueChanged}},
				Kind:          models.MissOutsideTest,
				Between:       true,
				TrailsOf:      "test-1",
				At:            beforeResp,
				ArrivalAt:     true,
			}}, nil
		})
		if status := h.run(t); status != models.TestSetStatusFailed {
			t.Fatalf("status = %s, want FAILED for before-response TrailsOf call", status)
		}
		if len(h.report.report.UnclaimedCalls) != 1 || !h.report.report.UnclaimedCalls[0].Late || h.report.report.UnclaimedCalls[0].Between || h.report.report.UnclaimedCalls[0].MadeIn != "test-1" {
			t.Fatalf("UnclaimedCalls = %+v, want TrailsOf miss marked Late=true Between=false for test-1", h.report.report.UnclaimedCalls)
		}
		if reason := h.report.report.FailureReason; !strings.Contains(reason, "made in test test-1") || strings.Contains(reason, "between two tests") {
			t.Fatalf("FailureReason = %q; want late attribution to test-1, not between two tests", reason)
		}
	})

	t.Run("in-test unrecorded call failing response stays red alongside outside calls", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		h.replayer.hookImpl = prHooks{wrongBody: map[string]bool{"test-2": true}}
		h.instr.mockErrorsFor = misses(
			beforeFirst,
			func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{{
					Protocol:      "Mongo",
					ActualSummary: "findAndModify orders",
					Destination:   "mongo:27017",
					Kind:          models.MissInTest,
					At:            time.Now().Add(-time.Second),
				}}, nil
			},
			afterLast,
		)
		if status := h.run(t); status != models.TestSetStatusFailed {
			t.Fatalf("status = %s, want FAILED", status)
		}
	})
}

// TestDecisionTimeWithoutArrivalAtFailsClosed verifies that an in-test miss
// whose At was NOT stamped at call arrival (ArrivalAt == false) NEVER gets
// excused as a post-response notice even if its decision timestamp is after
// respAt, while MissOutsideTest is taken as a notice without asking the clock.
func TestDecisionTimeWithoutArrivalAtFailsClosed(t *testing.T) {
	t.Run("in-test decision-time At after respAt without ArrivalAt stays red", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		h.mocks.filtered = []*models.Mock{{
			Name: "mock-charge-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://pay:8080/charge"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		}}
		h.mappings.exists = true
		h.mappings.onDisk = map[string][]models.MockEntry{
			"test-1": {{Name: "mock-charge-1", Kind: string(models.HTTP)}},
		}
		h.instr.mockErrorsFor = misses(func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /charge",
				Destination:   "pay:8080",
				ClosestMock:   "mock-charge-1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.amount"},
				FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}},
				Kind:          models.MissInTest,
				Marked:        models.MissMark{Known: true, Test: "test-1"},
				At:            time.Now().Add(time.Minute),
				ArrivalAt:     false,
			}}, nil
		})
		status := h.run(t)
		if status != models.TestSetStatusFailed {
			t.Fatalf("set status = %s, want FAILED when in-test ArrivalAt is false", status)
		}
		if len(h.report.report.Tests) == 0 || h.report.report.Tests[0].Status != models.TestStatusFailed {
			t.Fatalf("test-1 status = %+v, want FAILED when in-test ArrivalAt is false", h.report.report.Tests)
		}
		if len(h.report.report.OutsideTestMisses) != 0 {
			t.Fatalf("OutsideTestMisses = %+v, want empty", h.report.report.OutsideTestMisses)
		}
	})

	t.Run("MissOutsideTest is taken as notice without asking clock", func(t *testing.T) {
		var sc setCalls
		tResp := time.Now()
		sc.noteResponseReceived("test-1", tResp)
		sc.takeOfSplit(nil, "test-1")

		call := models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /charge",
			ClosestMock:   "mock-charge-1",
			Kind:          models.MissOutsideTest,
			Marked:        models.MissMark{Known: true, Test: ""},
			At:            tResp.Add(-5 * time.Millisecond),
			ArrivalAt:     true,
		}
		rest, taken := sc.takeOfSplit([]models.UnmatchedCall{call}, "test-2")
		if len(rest) != 0 || len(taken) != 1 || !taken[0].Between {
			t.Fatalf("MissOutsideTest: rest=%+v taken=%+v; want taken as Between notice without asking clock", rest, taken)
		}
	})
}

// TestNotOwnedOutsideCallReachesSetCallsHookAndResetsPerSet verifies that an
// unpaired NotOwned outside call still reaches SetCallsHook without failing
// the set, and a subsequent NO_TESTS_TO_RUN set never inherits stale calls.
func TestNotOwnedOutsideCallReachesSetCallsHookAndResetsPerSet(t *testing.T) {
	h := newPartialRunHarness(t, 2, 0)
	rec := &setCallsRecorder{TestHooks: h.replayer.GetTestHooks()}
	h.replayer.SetTestHooks(rec)
	h.instr.mockErrorsFor = misses(func() ([]models.UnmatchedCall, error) {
		return []models.UnmatchedCall{
			{Protocol: "HTTP", ActualSummary: "DELETE /msg", Destination: "sqs:4566", Kind: models.MissOutsideTest, BeforeSet: true, ClosestMock: "mock-6", NotOwned: true},
			{Protocol: "HTTP", ActualSummary: "POST /async", Destination: "svc:8080", Kind: models.MissInTest, Late: true, MadeIn: "test-1", ClosestMock: "mock-7", MatchPhase: models.MatchPhaseNoMocks, NotOwned: true},
		}, nil
	})

	status := h.run(t)
	if status != models.TestSetStatusPassed {
		t.Fatalf("status = %s, want PASSED", status)
	}
	h.replayer.tellSetEnd("test-set-0", status, nil)
	got := rec.last()
	if len(got) != 2 || got[0].ClosestMock != "mock-6" || !got[0].NotOwned || !got[0].BeforeSet || !got[1].Late {
		t.Fatalf("SetCallsHook got %+v, want unpaired NotOwned BeforeSet and non-value-mismatch Late calls", got)
	}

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

// TestClearResponseReceivedPreventsStaleRetryExcuse verifies that clearing
// respAt before a retry prevents an earlier cycle's response timestamp from
// excusing an in-test miss on a subsequent cycle.
func TestClearResponseReceivedPreventsStaleRetryExcuse(t *testing.T) {
	var sc setCalls
	t1 := time.Now()
	sc.noteResponseReceived("test-1", t1)
	sc.clearResponseReceived("test-1")

	call := models.UnmatchedCall{
		Protocol:        "HTTP",
		ActualSummary:   "POST /charge",
		ClosestMock:     "mock-charge-1",
		Kind:            models.MissInTest,
		Marked:          models.MissMark{Known: true, Test: "test-1"},
		At:              t1.Add(10 * time.Millisecond),
		ArrivalAt:       true,
		KernelArrivalAt: true,
	}
	rest, taken := sc.takeOfSplit([]models.UnmatchedCall{call}, "test-1")
	if len(rest) != 1 || len(taken) != 0 {
		t.Fatalf("after clearResponseReceived: rest=%+v taken=%+v; want miss charged to test-1", rest, taken)
	}

	// Boundary tie (At == respAt with ArrivalAt == true) must also fail closed.
	sc.noteResponseReceived("test-1", t1)
	tieCall := call
	tieCall.At = t1
	restTie, takenTie := sc.takeOfSplit([]models.UnmatchedCall{tieCall}, "test-1")
	if len(restTie) != 1 || len(takenTie) != 0 {
		t.Fatalf("tie At == respAt: rest=%+v taken=%+v; want fail-closed charged to test-1", restTie, takenTie)
	}
}

// TestTrailsOfPrecedenceOverMarkedTest verifies that a trailing call carrying
// test-1's bound variable (TrailsOf="test-1") arriving while test-2's view is
// open (Marked.Test="test-2") is classified against test-1's response time,
// never test-2's.
func TestTrailsOfPrecedenceOverMarkedTest(t *testing.T) {
	t.Run("before test-1 response stays red attributed to test-1", func(t *testing.T) {
		var sc setCalls
		t1Resp := time.Now()
		t2Resp := t1Resp.Add(100 * time.Millisecond)
		sc.noteResponseReceived("test-1", t1Resp)
		sc.noteResponseReceived("test-2", t2Resp)

		call := models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /cleanup",
			ClosestMock:   "mock-cleanup-1",
			Kind:          models.MissInTest,
			Marked:        models.MissMark{Known: true, Test: "test-2"},
			MadeIn:        "test-2", // even if pre-filled with Marked.Test, TrailsOf must win
			Late:          true,
			TrailsOf:      "test-1",
			At:            t1Resp.Add(-5 * time.Millisecond),
			ArrivalAt:     true,
		}
		rest, taken := sc.takeOfSplit([]models.UnmatchedCall{call}, "test-2")
		if len(rest) != 0 || len(taken) != 1 || !taken[0].Late || taken[0].MadeIn != "test-1" {
			t.Fatalf("before test-1 resp: rest=%+v taken=%+v; want Late attributed to test-1", rest, taken)
		}
		if failing := sc.failing(); len(failing) != 1 || failing[0].MadeIn != "test-1" {
			t.Fatalf("failing() = %+v, want 1 Late call attributed to test-1", failing)
		}
	})

	t.Run("older agent Between+TrailsOf without ArrivalAt stays Between notice", func(t *testing.T) {
		var sc setCalls
		t1Resp := time.Now()
		sc.noteResponseReceived("test-1", t1Resp)

		call := models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /audit",
			ClosestMock:   "mock-audit-1",
			Differs:       []string{"body.seq"},
			Kind:          models.MissOutsideTest,
			Between:       true,
			TrailsOf:      "test-1",
			At:            t1Resp.Add(5 * time.Millisecond),
			ArrivalAt:     false, // older agent does not stamp ArrivalAt
		}
		rest, taken := sc.takeOfSplit([]models.UnmatchedCall{call}, "test-2")
		if len(rest) != 0 || len(taken) != 1 || taken[0].Late || !taken[0].Between {
			t.Fatalf("older agent Between+TrailsOf: rest=%+v taken=%+v; want Between notice (Late=false)", rest, taken)
		}
		if failing := sc.failing(); len(failing) != 0 {
			t.Fatalf("failing() = %+v, want empty for older-agent Between call", failing)
		}
	})

	t.Run("after test-1 response while test-2 runs becomes notice even at set-end", func(t *testing.T) {
		var sc setCalls
		t1Resp := time.Now()
		t2Resp := t1Resp.Add(100 * time.Millisecond)
		sc.noteResponseReceived("test-1", t1Resp)
		sc.noteResponseReceived("test-2", t2Resp)

		call := models.UnmatchedCall{
			Protocol:        "HTTP",
			ActualSummary:   "POST /audit",
			ClosestMock:     "mock-audit-1",
			Kind:            models.MissInTest,
			Marked:          models.MissMark{Known: true, Test: "test-2"},
			MadeIn:          "test-2",
			Late:            true,
			TrailsOf:        "test-1",
			At:              t1Resp.Add(50 * time.Millisecond), // after test-1, before test-2!
			ArrivalAt:       true,
			KernelArrivalAt: true,
		}
		rest, taken := sc.takeOfSplit([]models.UnmatchedCall{call}, "test-2")
		if len(rest) != 0 || len(taken) != 1 || taken[0].Late || !taken[0].Between || taken[0].MadeAfter != "test-1" {
			t.Fatalf("after test-1 resp: rest=%+v taken=%+v; want Between notice after test-1", rest, taken)
		}
		if failing := sc.failing(); len(failing) != 0 {
			t.Fatalf("failing() = %+v, want empty for post-response TrailsOf call", failing)
		}
		// Same call arriving at SetEndRead (test == "") must also classify against test-1.
		callSetEnd := call
		callSetEnd.Late = false
		callSetEnd.MadeIn = ""
		restEnd, takenEnd := sc.takeOfSplit([]models.UnmatchedCall{callSetEnd}, "")
		if len(restEnd) != 1 || len(takenEnd) != 0 || restEnd[0].Late {
			t.Fatalf("set-end after test-1 resp: rest=%+v taken=%+v; want after_last_test notice", restEnd, takenEnd)
		}
	})
}

type skewedClockInstr struct {
	*prInstr
	offset      time.Duration
	uncertainty time.Duration
}

func (s *skewedClockInstr) AgentClockOffset() (time.Duration, time.Duration, bool) {
	return s.offset, s.uncertainty, true
}

// TestRemoteAgentClockSkewClassification verifies that cross-host clock skew
// (+10s or -10s between agent and replayer) does not flip before-response
// calls green or after-response calls red when AgentClockOffset is known.
func TestRemoteAgentClockSkewClassification(t *testing.T) {
	valDiff := []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}}
	for _, skew := range []time.Duration{10 * time.Second, -10 * time.Second} {
		t.Run("skew="+skew.String(), func(t *testing.T) {
			// Before-response on agent clock must stay RED even with +10s skew.
			hBefore := newPartialRunHarness(t, 2, 0)
			seedOwnedHTTPMock(hBefore, "test-1", "mock-charge-1", "http://pay:8080/charge")
			hBefore.replayer.instrumentation = &skewedClockInstr{prInstr: hBefore.instr, offset: skew}
			agentBefore := time.Now().Add(skew).Add(-500 * time.Millisecond)
			hBefore.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{{
					Protocol:      "HTTP",
					ActualSummary: "POST /charge",
					Destination:   "pay:8080",
					ClosestMock:   "mock-charge-1",
					MatchPhase:    models.MatchPhaseBody,
					Differs:       []string{"body.amount"},
					FieldDiffs:    valDiff,
					Kind:          models.MissInTest,
					Marked:        models.MissMark{Known: true, Test: "test-1"},
					Late:          true,
					MadeIn:        "test-1",
					At:            agentBefore,
					ArrivalAt:     true,
				}}, nil
			})
			if status := hBefore.run(t); status != models.TestSetStatusFailed {
				t.Fatalf("skew=%v before-response: status = %s, want FAILED", skew, status)
			}

			// After-response on agent clock must stay GREEN even with -10s skew.
			hAfter := newPartialRunHarness(t, 2, 0)
			seedOwnedHTTPMock(hAfter, "test-1", "mock-audit-1", "http://audit:8080/audit")
			hAfter.replayer.instrumentation = &skewedClockInstr{prInstr: hAfter.instr, offset: skew}
			hAfter.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
				agentAfter := time.Now().Add(skew).Add(5 * time.Millisecond)
				return []models.UnmatchedCall{{
					Protocol:        "HTTP",
					ActualSummary:   "POST /audit",
					Destination:     "audit:8080",
					ClosestMock:     "mock-audit-1",
					MatchPhase:      models.MatchPhaseBody,
					Differs:         []string{"body.ts"},
					FieldDiffs:      []models.MockFieldDiff{{Path: "body.ts", Kind: models.DiffKindValueChanged}},
					Kind:            models.MissInTest,
					Marked:          models.MissMark{Known: true, Test: "test-1"},
					Late:            true,
					MadeIn:          "test-1",
					At:              agentAfter,
					ArrivalAt:       true,
					KernelArrivalAt: true,
				}}, nil
			})
			if status := hAfter.run(t); status != models.TestSetStatusPassed {
				t.Fatalf("skew=%v after-response: status = %s, want PASSED (reason: %q)", skew, status, hAfter.report.report.FailureReason)
			}
		})
	}
}

type droppedMocksTestSetConf struct {
	prTestSetConf
	conf *models.TestSet
}

func (c droppedMocksTestSetConf) Read(context.Context, string) (*models.TestSet, error) {
	return c.conf, nil
}

// TestLateFailLogTagAndDroppedMocksWarning verifies that under default strict
// mode (proven switch off), a late before-response failure does not print a
// misleading proven-switch tag, and still emits the dropped-mocks warning.
func TestLateFailLogTagAndDroppedMocksWarning(t *testing.T) {
	h := newPartialRunHarness(t, 2, 0)
	seedOwnedHTTPMock(h, "test-1", "mock-charge-1", "http://pay:8080/charge")
	core, logs := observer.New(zap.WarnLevel)
	h.replayer.logger = zap.New(core)
	h.replayer.testSetConf = droppedMocksTestSetConf{conf: &models.TestSet{
		RecordMocksDropped: &models.MockDropSummary{
			ByPressure: 3,
		},
	}}
	beforeResp := time.Now().Add(-time.Second)
	h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
		return []models.UnmatchedCall{{
			Protocol:      "HTTP",
			ActualSummary: "POST /charge",
			Destination:   "pay:8080",
			ClosestMock:   "mock-charge-1",
			MatchPhase:    models.MatchPhaseBody,
			Differs:       []string{"body.amount"},
			FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}},
			Kind:          models.MissInTest,
			Marked:        models.MissMark{Known: true, Test: "test-1"},
			Late:          true,
			MadeIn:        "test-1",
			At:            beforeResp,
			ArrivalAt:     true,
		}}, nil
	})
	if status := h.run(t); status != models.TestSetStatusFailed {
		t.Fatalf("status = %s, want FAILED", status)
	}
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "=1)") {
			t.Fatalf("unexpected proven-switch tag in default strict log: %q", entry.Message)
		}
	}
	if logs.FilterMessageSnippet("dropped").Len() == 0 {
		t.Fatalf("expected dropped-mocks warning beside lateFail, got logs: %+v", logs.All())
	}
}

// TestAppNeverReadyBecauseOfOutsideCallFails verifies that an application that
// exits before accepting any connection fails with APP_HALTED even when
// startup calls are outside every test.
func TestAppNeverReadyBecauseOfOutsideCallFails(t *testing.T) {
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

// TestSetEndAnsweredCallUntouchedByTakeOfSplit verifies that an answered report
// (c.Answer != "") arriving at set-end (test == "") with Marked.Test set is
// never mutated into MissOutsideTest or Late and stays in rest for answeredAfter.
func TestSetEndAnsweredCallUntouchedByTakeOfSplit(t *testing.T) {
	var sc setCalls
	tResp := time.Now()
	sc.noteResponseReceived("test-1", tResp)

	answeredBefore := models.UnmatchedCall{
		Protocol:      "HTTP",
		ActualSummary: "POST /charge",
		Answer:        "mock-charge-1",
		Kind:          models.MissInTest,
		Marked:        models.MissMark{Known: true, Test: "test-1"},
		At:            tResp.Add(-5 * time.Millisecond),
		ArrivalAt:     true,
	}
	answeredAfter := answeredBefore
	answeredAfter.At = tResp.Add(5 * time.Millisecond)

	rest, taken := sc.takeOfSplit([]models.UnmatchedCall{answeredBefore, answeredAfter}, "")
	if len(taken) != 0 || len(rest) != 2 {
		t.Fatalf("set-end answered calls: rest=%+v taken=%+v; want both kept in rest", rest, taken)
	}
	for i, c := range rest {
		if c.Late || c.Kind != models.MissInTest || c.Answer != "mock-charge-1" {
			t.Fatalf("rest[%d] corrupted: %+v", i, c)
		}
	}
}

// TestExactLateClaimedDeduplication verifies that claiming before-response
// recorded-value Late calls via failingBeforeResponseForPlan suppresses
// duplicate listing in outside(false) ONLY for the exact calls claimed into
// UnclaimedCalls, while keeping unclaimed ClosestMock=="" calls and late calls
// excluded by the exact plan gate (e.g. worker mocks) in outside(false).
func TestExactLateClaimedDeduplication(t *testing.T) {
	var sc setCalls
	tResp := time.Now()
	sc.noteResponseReceived("test-1", tResp)

	plan := &exactPlan{
		owned:  map[string][]string{"test-1": {"mock-charge-1"}},
		worker: []models.MockEntry{{Name: "mock-shedlock"}},
	}
	lookup := map[string]mockDisplayInfo{
		"mock-charge-1": {protocol: "HTTP", summary: "POST /charge", target: "pay:8080", callKey: "http|pay:8080|POST|/charge"},
		"mock-shedlock": {protocol: "HTTP", summary: "POST /lock", target: "lock:8080", callKey: "http|lock:8080|POST|/lock"},
	}
	valDiff := []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}}

	valueMiss := models.UnmatchedCall{
		Protocol:      "HTTP",
		ActualSummary: "POST /charge",
		ClosestMock:   "mock-charge-1",
		MatchPhase:    models.MatchPhaseBody,
		Differs:       []string{"body.amount"},
		FieldDiffs:    valDiff,
		Kind:          models.MissInTest,
		Marked:        models.MissMark{Known: true, Test: "test-1"},
		Late:          true,
		MadeIn:        "test-1",
		At:            tResp.Add(-5 * time.Millisecond),
		ArrivalAt:     true,
	}
	workerMiss := models.UnmatchedCall{
		Protocol:      "HTTP",
		ActualSummary: "POST /lock",
		ClosestMock:   "mock-shedlock",
		MatchPhase:    models.MatchPhaseBody,
		Differs:       []string{"body.host"},
		FieldDiffs:    []models.MockFieldDiff{{Path: "body.host", Kind: models.DiffKindValueChanged}},
		Kind:          models.MissInTest,
		Marked:        models.MissMark{Known: true, Test: "test-1"},
		Late:          true,
		MadeIn:        "test-1",
		At:            tResp.Add(-5 * time.Millisecond),
		ArrivalAt:     true,
	}
	noCounterpart := models.UnmatchedCall{
		Protocol:      "HTTP",
		ActualSummary: "POST /unknown",
		Kind:          models.MissInTest,
		Marked:        models.MissMark{Known: true, Test: "test-1"},
		Late:          true,
		MadeIn:        "test-1",
		At:            tResp.Add(-5 * time.Millisecond),
		ArrivalAt:     true,
	}
	_, _ = sc.takeOfSplit([]models.UnmatchedCall{valueMiss, workerMiss, noCounterpart}, "test-2")

	// Before claim (e.g. non-judged set): outside(false) keeps all three.
	if out := sc.outside(false); len(out) != 3 {
		t.Fatalf("outside(false) before claim = %+v, want 3", out)
	}
	// Claim through the plan-backed gate: only valueMiss is claimed; both
	// workerMiss (kept green by plan gate) and noCounterpart stay in outside(false).
	claimed := sc.failingBeforeResponseForPlan(plan, nil, lookup, true)
	if len(claimed) != 1 || claimed[0].ActualSummary != "POST /charge" {
		t.Fatalf("claimed = %+v, want only POST /charge", claimed)
	}
	out := sc.outside(false)
	if len(out) != 2 || out[0].ActualSummary != "POST /lock" || out[1].ActualSummary != "POST /unknown" {
		t.Fatalf("outside(false) after claim = %+v, want POST /lock and POST /unknown", out)
	}
}

// TestLateFailHoldsPruningAndMappingUpdate verifies that when default-strict
// lateFail flips a set with passing test rows from PASSED to FAILED, neither
// --remove-unused-mocks (with PreserveFailedMocks true or false) deletes the
// missed recording, nor does mappings.yaml treat the owning test as passing.
func TestLateFailHoldsPruningAndMappingUpdate(t *testing.T) {
	for _, preserveFailed := range []bool{true, false} {
		name := "preserveFailed=false"
		if preserveFailed {
			name = "preserveFailed=true"
		}
		t.Run(name, func(t *testing.T) {
			h := newPartialRunHarness(t, 2, 0)
			h.replayer.config.Test.RemoveUnusedMocks = true
			h.replayer.config.Test.PreserveFailedMocks = preserveFailed
			h.replayer.config.Test.UpdateTestMapping = true
			seedOwnedHTTPMock(h, "test-1", "mock-charge-1", "http://pay:8080/charge")
			beforeResp := time.Now().Add(-time.Second)
			h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{{
					Protocol:      "HTTP",
					ActualSummary: "POST /charge",
					Destination:   "pay:8080",
					ClosestMock:   "mock-charge-1",
					MatchPhase:    models.MatchPhaseBody,
					Differs:       []string{"body.amount"},
					FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}},
					Kind:          models.MissInTest,
					Marked:        models.MissMark{Known: true, Test: "test-1"},
					Late:          true,
					MadeIn:        "test-1",
					At:            beforeResp,
					ArrivalAt:     true,
				}}, nil
			})
			status := h.run(t)
			if status != models.TestSetStatusFailed {
				t.Fatalf("status = %s, want FAILED", status)
			}
			if got := h.mocks.pruneCalls(); got != 0 {
				t.Fatalf("UpdateMocks called %d times on lateFail FAILED set, want 0 (must never delete missed mock)", got)
			}
			if h.mappings.last != nil {
				for _, tm := range h.mappings.last.TestCases {
					if tm.ID == "test-1" {
						t.Fatalf("mappings.yaml wrote passing entry for test-1 despite lateFail: %+v", tm)
					}
				}
			}
		})
	}
}

// TestEarlierTestLateCallArrivingDuringNextTestStaysGreen verifies that an
// audit call recorded in test-1 that arrives while test-2 is open
// (Marked.Test="test-2", no TrailsOf) stays green on BOTH tests, is listed in
// test-2's report, and preserves its recordings under --remove-unused-mocks —
// both when identical (NotOwned=true) and when a field value differs and
// test-2's own owned mock is the closest match (Earlier naming test-1's
// unspent recording, NotOwned=false).
func TestEarlierTestLateCallArrivingDuringNextTestStaysGreen(t *testing.T) {
	valDiff := []models.MockFieldDiff{{Path: "body.userId", Kind: models.DiffKindValueChanged}}
	for _, tc := range []struct {
		name string
		call models.UnmatchedCall
	}{
		{
			name: "identical late call of test-1 marked NotOwned under test-2",
			call: models.UnmatchedCall{
				Protocol:      "HTTP",
				ActualSummary: "POST /audit",
				Destination:   "audit:8080",
				ClosestMock:   "mock-audit-test1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.userId"},
				FieldDiffs:    valDiff,
				NotOwned:      true,
				Kind:          models.MissInTest,
				Marked:        models.MissMark{Known: true, Test: "test-2"},
				At:            time.Now().Add(-time.Second),
				ArrivalAt:     true,
			},
		},
		{
			name: "changed-value late call of test-1 matching test-2 owned mock with Earlier set",
			call: models.UnmatchedCall{
				Protocol:      "HTTP",
				ActualSummary: "POST /audit",
				Destination:   "audit:8080",
				ClosestMock:   "mock-audit-test2",
				Earlier:       "mock-audit-test1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.userId"},
				FieldDiffs:    valDiff,
				NotOwned:      false,
				Kind:          models.MissInTest,
				Marked:        models.MissMark{Known: true, Test: "test-2"},
				At:            time.Now().Add(-time.Second),
				ArrivalAt:     true,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPartialRunHarness(t, 2, 0)
			h.replayer.config.Test.RemoveUnusedMocks = true
			seedOwnedHTTPMock(h, "test-1", "mock-audit-test1", "http://audit:8080/audit")
			seedOwnedHTTPMock(h, "test-2", "mock-audit-test2", "http://audit:8080/audit")
			h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
				return []models.UnmatchedCall{tc.call}, nil
			})
			status := h.run(t)
			rep := h.report.report
			if status != models.TestSetStatusPassed || rep.Status != string(models.TestSetStatusPassed) {
				t.Fatalf("status = %s (report %s, reason %q), want PASSED", status, rep.Status, rep.FailureReason)
			}
			listed := false
			for _, r := range rep.Tests {
				if r.Status != models.TestStatusPassed {
					t.Fatalf("test %s = %s, want PASSED", r.TestCaseID, r.Status)
				}
				if r.TestCaseID == "test-2" && len(r.FailureInfo.UnmatchedCalls) == 1 && r.FailureInfo.UnmatchedCalls[0].ActualSummary == "POST /audit" {
					listed = true
				}
			}
			if !listed {
				t.Fatalf("expected late audit call listed in test-2 UnmatchedCalls, got report: %+v", rep.Tests)
			}
			h.mocks.mu.Lock()
			_, kept1 := h.mocks.kept["mock-audit-test1"]
			h.mocks.mu.Unlock()
			if !kept1 {
				t.Fatalf("UpdateMocks keep list = %+v, want mock-audit-test1 preserved", h.mocks.kept)
			}
		})
	}
}

// TestLateCallWithoutArrivalAtOrInsideClockUncertaintyIsNoticeOnly verifies
// that in default mode, a late call fails the set ONLY when ArrivalAt is true
// AND At is strictly before respAt - uncertainty AND the exact plan confirms a
// single owned free non-concurrent counterpart. Unstamped calls, calls inside
// clock uncertainty, and MissOutsideTest calls stay PASSED and are listed in
// OutsideTestMisses.
func TestLateCallWithoutArrivalAtOrInsideClockUncertaintyIsNoticeOnly(t *testing.T) {
	t.Run("unstamped late call (ArrivalAt=false) is listed only", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		seedOwnedHTTPMock(h, "test-1", "mock-charge-1", "http://pay:8080/charge")
		h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /charge",
				Destination:   "pay:8080",
				ClosestMock:   "mock-charge-1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.amount"},
				FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}},
				Kind:          models.MissInTest,
				Marked:        models.MissMark{Known: true, Test: "test-1"},
				Late:          true,
				MadeIn:        "test-1",
				At:            time.Now().Add(-time.Second),
				ArrivalAt:     false,
			}}, nil
		})
		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusPassed {
			t.Fatalf("unstamped late call: status = %s (reason %q), want PASSED", status, rep.FailureReason)
		}
		if len(rep.OutsideTestMisses) != 1 || rep.OutsideTestMisses[0].Protocol != "HTTP" {
			t.Fatalf("expected unstamped late call listed in OutsideTestMisses, got %+v", rep.OutsideTestMisses)
		}
	})

	t.Run("late call inside clock uncertainty window is listed only", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		seedOwnedHTTPMock(h, "test-1", "mock-charge-1", "http://pay:8080/charge")
		h.replayer.instrumentation = &skewedClockInstr{
			prInstr:     h.instr,
			offset:      15 * time.Millisecond,
			uncertainty: 500 * time.Millisecond,
		}
		h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
			// Arrival is 10ms before respAt on agent clock, well inside 500ms uncertainty.
			at := time.Now().Add(15 * time.Millisecond).Add(-10 * time.Millisecond)
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /charge",
				Destination:   "pay:8080",
				ClosestMock:   "mock-charge-1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.amount"},
				FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}},
				Kind:          models.MissInTest,
				Marked:        models.MissMark{Known: true, Test: "test-1"},
				Late:          true,
				MadeIn:        "test-1",
				At:            at,
				ArrivalAt:     true,
			}}, nil
		})
		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusPassed {
			t.Fatalf("inside-uncertainty late call: status = %s (reason %q), want PASSED", status, rep.FailureReason)
		}
		if len(rep.OutsideTestMisses) != 1 || rep.OutsideTestMisses[0].Protocol != "HTTP" {
			t.Fatalf("expected inside-uncertainty call in OutsideTestMisses, got %+v", rep.OutsideTestMisses)
		}
	})

	t.Run("late call proven before respAt minus uncertainty fails set and notes no single test counted", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		seedOwnedHTTPMock(h, "test-1", "mock-charge-1", "http://pay:8080/charge")
		h.replayer.instrumentation = &skewedClockInstr{
			prInstr:     h.instr,
			offset:      15 * time.Millisecond,
			uncertainty: 40 * time.Millisecond,
		}
		h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
			at := time.Now().Add(15 * time.Millisecond).Add(-500 * time.Millisecond)
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /charge",
				Destination:   "pay:8080",
				ClosestMock:   "mock-charge-1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.amount"},
				FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}},
				Kind:          models.MissInTest,
				Marked:        models.MissMark{Known: true, Test: "test-1"},
				Late:          true,
				MadeIn:        "test-1",
				At:            at,
				ArrivalAt:     true,
			}}, nil
		})
		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusFailed {
			t.Fatalf("proven-before late call: status = %s, want FAILED", status)
		}
		if !strings.Contains(rep.FailureReason, "no single test is counted") {
			t.Fatalf("FailureReason = %q, want note that no single test is counted", rep.FailureReason)
		}
	})

	t.Run("MissOutsideTest is notice without asking clock", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		seedOwnedHTTPMock(h, "test-1", "mock-audit-1", "http://audit:8080/outside-agent")
		h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /outside-agent",
				Destination:   "audit:8080",
				ClosestMock:   "mock-audit-1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.ts"},
				FieldDiffs:    []models.MockFieldDiff{{Path: "body.ts", Kind: models.DiffKindValueChanged}},
				Kind:          models.MissOutsideTest,
				At:            time.Now().Add(-time.Hour),
				ArrivalAt:     true,
			}}, nil
		})
		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusPassed {
			t.Fatalf("MissOutsideTest: status = %s (reason %q), want PASSED", status, rep.FailureReason)
		}
		if len(rep.OutsideTestMisses) != 1 || rep.OutsideTestMisses[0].Protocol != "HTTP" {
			t.Fatalf("expected MissOutsideTest in OutsideTestMisses, got %+v", rep.OutsideTestMisses)
		}
	})
}

// TestInTestSynchronousCallInsideClockUncertaintyStaysRed verifies that a
// synchronous broken dependency call arriving in a test's own read before
// respAt stays RED even when remote clock uncertainty exceeds the call's
// margin before respAt (both default mode and proven-switch mode).
func TestInTestSynchronousCallInsideClockUncertaintyStaysRed(t *testing.T) {
	for _, proven := range []bool{false, true} {
		name := "default"
		if proven {
			name = "proven"
		}
		t.Run(name, func(t *testing.T) {
			provenOn(t, proven)
			h := newPartialRunHarness(t, 2, 0)
			seedOwnedHTTPMock(h, "test-1", "mock-charge-1", "http://pay:8080/charge")
			h.replayer.instrumentation = &skewedClockInstr{
				prInstr:     h.instr,
				offset:      15 * time.Millisecond,
				uncertainty: 200 * time.Millisecond,
			}
			h.instr.mockErrorsFor = misses(func() ([]models.UnmatchedCall, error) {
				// 2ms before respAt on agent clock, well inside 200ms uncertainty.
				at := time.Now().Add(15 * time.Millisecond).Add(-2 * time.Millisecond)
				return []models.UnmatchedCall{{
					Protocol:      "HTTP",
					ActualSummary: "POST /charge",
					Destination:   "pay:8080",
					ClosestMock:   "mock-charge-1",
					MatchPhase:    models.MatchPhaseBody,
					Differs:       []string{"body.amount"},
					FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}},
					Kind:          models.MissInTest,
					Marked:        models.MissMark{Known: true, Test: "test-1"},
					At:            at,
					ArrivalAt:     true,
				}}, nil
			})
			status := h.run(t)
			if status != models.TestSetStatusFailed {
				t.Fatalf("in-test call inside clock uncertainty: status = %s, want FAILED", status)
			}
			if len(h.report.report.Tests) == 0 || h.report.report.Tests[0].Status != models.TestStatusFailed {
				t.Fatalf("test-1 = %+v, want FAILED", h.report.report.Tests)
			}
			if len(h.report.report.OutsideTestMisses) != 0 {
				t.Fatalf("OutsideTestMisses = %+v, want empty", h.report.report.OutsideTestMisses)
			}
		})
	}
}

// TestLateBeforeResponseRespectsExactPlanGate verifies that late before-response
// calls apply the same exact-plan counterpart gate as in-test verdicts:
// worker/background mocks, already-consumed mocks, ambiguous duplicate owned
// mocks, concurrent overlapping tests, and recordings without mappings all stay
// PASSED as notices in OutsideTestMisses.
func TestLateBeforeResponseRespectsExactPlanGate(t *testing.T) {
	valDiff := []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}}
	beforeResp := time.Now().Add(-time.Second)

	t.Run("old recording without mappings stays green", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		// Deliberately leave h.mappings.exists = false (r.exact == nil).
		h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /charge",
				Destination:   "pay:8080",
				ClosestMock:   "mock-charge-1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.amount"},
				FieldDiffs:    valDiff,
				Kind:          models.MissInTest,
				Marked:        models.MissMark{Known: true, Test: "test-1"},
				Late:          true,
				MadeIn:        "test-1",
				At:            beforeResp,
				ArrivalAt:     true,
			}}, nil
		})
		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("no-mappings late call: status = %s (reason %q), want PASSED", status, h.report.report.FailureReason)
		}
		if len(h.report.report.OutsideTestMisses) != 1 {
			t.Fatalf("OutsideTestMisses = %+v, want 1 notice", h.report.report.OutsideTestMisses)
		}
	})

	t.Run("two free owned recordings of same call stay green", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		seedOwnedHTTPMock(h, "test-1", "mock-charge-1", "http://pay:8080/charge")
		seedOwnedHTTPMock(h, "test-1", "mock-charge-2", "http://pay:8080/charge")
		h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /charge",
				Destination:   "pay:8080",
				ClosestMock:   "mock-charge-1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.amount"},
				FieldDiffs:    valDiff,
				Kind:          models.MissInTest,
				Marked:        models.MissMark{Known: true, Test: "test-1"},
				Late:          true,
				MadeIn:        "test-1",
				At:            beforeResp,
				ArrivalAt:     true,
			}}, nil
		})
		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("two-free-recordings late call: status = %s (reason %q), want PASSED", status, h.report.report.FailureReason)
		}
		if len(h.report.report.OutsideTestMisses) != 1 {
			t.Fatalf("OutsideTestMisses = %+v, want 1 notice", h.report.report.OutsideTestMisses)
		}
	})

	t.Run("already-consumed owned mock stays green", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		seedOwnedHTTPMock(h, "test-1", "mock-charge-1", "http://pay:8080/charge")
		h.replayer.hookImpl = prHooks{consumed: []models.MockState{{Name: "mock-charge-1"}}}
		h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
			return []models.UnmatchedCall{{
				Protocol:      "HTTP",
				ActualSummary: "POST /charge",
				Destination:   "pay:8080",
				ClosestMock:   "mock-charge-1",
				MatchPhase:    models.MatchPhaseBody,
				Differs:       []string{"body.amount"},
				FieldDiffs:    valDiff,
				Kind:          models.MissInTest,
				Marked:        models.MissMark{Known: true, Test: "test-1"},
				Late:          true,
				MadeIn:        "test-1",
				At:            beforeResp,
				ArrivalAt:     true,
			}}, nil
		})
		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("consumed-mock late call: status = %s (reason %q), want PASSED", status, h.report.report.FailureReason)
		}
		if len(h.report.report.OutsideTestMisses) != 1 {
			t.Fatalf("OutsideTestMisses = %+v, want 1 notice", h.report.report.OutsideTestMisses)
		}
	})

	t.Run("worker mock and concurrent test stay green", func(t *testing.T) {
		var sc setCalls
		tResp := time.Now()
		sc.noteResponseReceived("test-1", tResp)
		sc.noteResponseReceived("test-2", tResp)
		plan := &exactPlan{
			owned: map[string][]string{
				"test-1": {"mock-shedlock"},
				"test-2": {"mock-concurrent"},
			},
			worker: []models.MockEntry{{Name: "mock-shedlock"}},
			windowOverlap: map[string]bool{
				"test-2": true,
			},
		}
		lookup := map[string]mockDisplayInfo{
			"mock-shedlock":   {protocol: "HTTP", summary: "POST /lock", target: "lock:8080", callKey: "http|lock:8080|POST|/lock"},
			"mock-concurrent": {protocol: "HTTP", summary: "POST /charge", target: "pay:8080", callKey: "http|pay:8080|POST|/charge"},
		}
		_, _ = sc.takeOfSplit([]models.UnmatchedCall{
			{
				Protocol: "HTTP", ActualSummary: "POST /lock", ClosestMock: "mock-shedlock",
				MatchPhase: models.MatchPhaseBody, Differs: []string{"body.host"}, FieldDiffs: valDiff,
				Kind: models.MissInTest, Marked: models.MissMark{Known: true, Test: "test-1"},
				Late: true, MadeIn: "test-1", At: tResp.Add(-5 * time.Millisecond), ArrivalAt: true,
			},
			{
				Protocol: "HTTP", ActualSummary: "POST /charge", ClosestMock: "mock-concurrent",
				MatchPhase: models.MatchPhaseBody, Differs: []string{"body.amount"}, FieldDiffs: valDiff,
				Kind: models.MissInTest, Marked: models.MissMark{Known: true, Test: "test-2"},
				Late: true, MadeIn: "test-2", At: tResp.Add(-5 * time.Millisecond), ArrivalAt: true,
			},
		}, "test-3")
		if got := sc.failingBeforeResponseForPlan(plan, nil, lookup, true); len(got) != 0 {
			t.Fatalf("worker/concurrent late calls failed plan gate: %+v", got)
		}
		if out := sc.outside(false); len(out) != 2 {
			t.Fatalf("outside(false) = %+v, want both worker & concurrent calls preserved as notices", out)
		}
	})
}

// TestPruneKeepsClosestMockOfRefusedPostResponseCall verifies that when a
// post-response call misses with a ClosestMock and the set passes with pruning
// enabled (--remove-unused-mocks), UpdateMocks keeps that recording on disk.
func TestPruneKeepsClosestMockOfRefusedPostResponseCall(t *testing.T) {
	h := newPartialRunHarness(t, 2, 0)
	h.replayer.config.Test.RemoveUnusedMocks = true
	h.mocks.filtered = []*models.Mock{{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "mock-audit-1",
	}}
	h.instr.mockErrorsFor = misses(nil, func() ([]models.UnmatchedCall, error) {
		return []models.UnmatchedCall{{
			Protocol:        "HTTP",
			ActualSummary:   "POST /audit",
			Destination:     "audit:8080",
			ClosestMock:     "mock-audit-1",
			Differs:         []string{"body.ts"},
			Kind:            models.MissInTest,
			Marked:          models.MissMark{Known: true, Test: "test-1"},
			Late:            true,
			MadeIn:          "test-1",
			At:              time.Now().Add(time.Minute),
			ArrivalAt:       true,
			KernelArrivalAt: true,
		}}, nil
	})
	status := h.run(t)
	if status != models.TestSetStatusPassed {
		t.Fatalf("status = %s (reason %q), want PASSED", status, h.report.report.FailureReason)
	}
	if got := h.mocks.pruneCalls(); got != 1 {
		t.Fatalf("UpdateMocks called %d times, want 1", got)
	}
	h.mocks.mu.Lock()
	_, kept := h.mocks.kept["mock-audit-1"]
	h.mocks.mu.Unlock()
	if !kept {
		t.Fatalf("UpdateMocks keep list = %+v, want mock-audit-1 preserved", h.mocks.kept)
	}
}

// TestEarlierSetCallsDefaultModeFollowsLateCallRule verifies that in default
// mode (!provenswitch.On()), earlier_set_calls.go requires the earlier set's
// exact plan and lists unstamped, post-response, inside-uncertainty,
// NotOwned/Earlier, and no-plan calls without failing the run or printing
// KEPLOY_PROVEN, failing only on a proven before-response recorded-value
// mismatch (without KEPLOY_PROVEN in the log text).
func TestEarlierSetCallsDefaultModeFollowsLateCallRule(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	r := &Replayer{logger: zap.New(core)}
	t0 := time.Now()
	diff := []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}}

	// Set without an exact plan (old recording without mappings): stays green.
	r.earlierSetCalls.begin("test-set-no-plan")
	r.earlierSetCalls.noteSpan("test-set-no-plan", "test-1", testSpan{began: t0.Add(-time.Second), ended: t0, unc: 20 * time.Millisecond})
	r.earlierSetCalls.begin("test-set-a")
	r.takeEarlierSetCalls([]models.UnmatchedCall{
		{Protocol: "HTTP", ActualSummary: "POST /legacy", ClosestMock: "m-legacy", Kind: models.MissOutsideTest, MatchPhase: models.MatchPhaseBody, Differs: []string{"body.amount"}, FieldDiffs: diff, EarlierSet: 1, EarlierSetTest: "test-1", At: t0.Add(-500 * time.Millisecond), ArrivalAt: true},
	})
	if !r.passesEarlierSetCalls(true) {
		t.Fatalf("no-plan earlier-set call failed default run: %+v", r.earlierSetCalls.failing())
	}

	// Set with a real exact plan:
	planA := &exactPlan{
		owned: map[string][]string{"test-1": {"m1", "m2", "m3", "m4", "m5", "m6", "m-charge"}},
	}
	lookupA := map[string]mockDisplayInfo{
		"m1":       {protocol: "HTTP", summary: "POST /unstamped", target: "pay:8080", callKey: "http|pay:8080|POST|/unstamped"},
		"m2":       {protocol: "HTTP", summary: "POST /after", target: "pay:8080", callKey: "http|pay:8080|POST|/after"},
		"m3":       {protocol: "HTTP", summary: "POST /unclear", target: "pay:8080", callKey: "http|pay:8080|POST|/unclear"},
		"m4":       {protocol: "HTTP", summary: "POST /notowned", target: "pay:8080", callKey: "http|pay:8080|POST|/notowned"},
		"m5":       {protocol: "HTTP", summary: "POST /earlier", target: "pay:8080", callKey: "http|pay:8080|POST|/earlier"},
		"m6":       {protocol: "HTTP", summary: "POST /extra", target: "pay:8080", callKey: "http|pay:8080|POST|/extra"},
		"m-charge": {protocol: "HTTP", summary: "POST /charge", target: "pay:8080", callKey: "http|pay:8080|POST|/charge"},
	}
	r.earlierSetCalls.noteSpan("test-set-a", "test-1", testSpan{began: t0.Add(-time.Second), ended: t0, unc: 20 * time.Millisecond})
	r.earlierSetCalls.noteSetPlan("test-set-a", planA, nil, lookupA)
	r.earlierSetCalls.begin("test-set-b")

	// Unstamped, post-response, inside-uncertainty, NotOwned, Earlier, and extra (Recorded>0)
	// calls all carry real proxy Kind=MissOutsideTest and list without failing.
	r.takeEarlierSetCalls([]models.UnmatchedCall{
		{Protocol: "HTTP", ActualSummary: "POST /unstamped", ClosestMock: "m1", Kind: models.MissOutsideTest, MatchPhase: models.MatchPhaseBody, Differs: []string{"body.amount"}, FieldDiffs: diff, EarlierSet: 1, EarlierSetTest: "test-1", At: t0.Add(-500 * time.Millisecond), ArrivalAt: false},
		{Protocol: "HTTP", ActualSummary: "POST /after", ClosestMock: "m2", Kind: models.MissOutsideTest, MatchPhase: models.MatchPhaseBody, Differs: []string{"body.amount"}, FieldDiffs: diff, EarlierSet: 1, EarlierSetTest: "test-1", At: t0.Add(10 * time.Millisecond), ArrivalAt: true},
		{Protocol: "HTTP", ActualSummary: "POST /unclear", ClosestMock: "m3", Kind: models.MissOutsideTest, MatchPhase: models.MatchPhaseBody, Differs: []string{"body.amount"}, FieldDiffs: diff, EarlierSet: 1, EarlierSetTest: "test-1", At: t0.Add(-5 * time.Millisecond), ArrivalAt: true},
		{Protocol: "HTTP", ActualSummary: "POST /notowned", ClosestMock: "m4", Kind: models.MissOutsideTest, MatchPhase: models.MatchPhaseBody, Differs: []string{"body.amount"}, FieldDiffs: diff, NotOwned: true, EarlierSet: 1, EarlierSetTest: "test-1", At: t0.Add(-500 * time.Millisecond), ArrivalAt: true},
		{Protocol: "HTTP", ActualSummary: "POST /earlier", ClosestMock: "m5", Kind: models.MissOutsideTest, MatchPhase: models.MatchPhaseBody, Differs: []string{"body.amount"}, FieldDiffs: diff, Earlier: "m5", EarlierSet: 1, EarlierSetTest: "test-1", At: t0.Add(-500 * time.Millisecond), ArrivalAt: true},
		{Protocol: "HTTP", ActualSummary: "POST /extra", ClosestMock: "m6", Kind: models.MissOutsideTest, Recorded: 1, MatchPhase: models.MatchPhaseBody, Differs: []string{"body.amount"}, FieldDiffs: diff, EarlierSet: 1, EarlierSetTest: "test-1", At: t0.Add(-500 * time.Millisecond), ArrivalAt: true},
	})
	if !r.passesEarlierSetCalls(true) {
		t.Fatalf("non-failing earlier-set calls failed default run: %+v", r.earlierSetCalls.failing())
	}

	// Proven before-response recorded-value mismatch (with real proxy Kind=MissOutsideTest)
	// fails the run, without KEPLOY_PROVEN tag.
	r.takeEarlierSetCalls([]models.UnmatchedCall{
		{Protocol: "HTTP", ActualSummary: "POST /charge", ClosestMock: "m-charge", Kind: models.MissOutsideTest, MatchPhase: models.MatchPhaseBody, Differs: []string{"body.amount"}, FieldDiffs: diff, EarlierSet: 1, EarlierSetTest: "test-1", At: t0.Add(-500 * time.Millisecond), ArrivalAt: true},
	})
	if r.passesEarlierSetCalls(true) {
		t.Fatal("proven before-response recorded-value mismatch in earlier set did not fail default run")
	}
	for _, e := range logs.All() {
		if strings.Contains(e.Message, "KEPLOY_PROVEN") {
			t.Fatalf("unexpected KEPLOY_PROVEN tag in default mode earlier-set log: %q", e.Message)
		}
	}
}

// TestEarlierSetCallsRetainsAtMostOnePlanAcrossFiveSets verifies that
// earlierSetCalls keeps plans/consumed/lookup only for the set that ended
// last (so memory does not grow with the number of sets), does not clone the
// lookup map, preserves a failing verdict evaluated while the immediately
// preceding set's plan was live, and treats calls from older sets whose plan
// was already evicted as notices.
func TestEarlierSetCallsRetainsAtMostOnePlanAcrossFiveSets(t *testing.T) {
	core, _ := observer.New(zap.InfoLevel)
	r := &Replayer{logger: zap.New(core)}
	t0 := time.Now()
	diff := []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}}

	lookups := make([]map[string]mockDisplayInfo, 5)
	for i := 0; i < 5; i++ {
		setName := fmt.Sprintf("test-set-%d", i)
		mockName := fmt.Sprintf("m-%d", i)
		plan := &exactPlan{owned: map[string][]string{"test-1": {mockName}}}
		lookups[i] = map[string]mockDisplayInfo{
			mockName: {protocol: "HTTP", summary: "POST /pay", target: "pay:8080", callKey: "http|pay:8080|POST|/pay"},
		}
		r.earlierSetCalls.begin(setName)
		// During test-set-1, take a genuine failing call from test-set-0
		// while test-set-0 is still the set that ended last.
		if i == 1 {
			r.takeEarlierSetCalls([]models.UnmatchedCall{{
				Protocol: "HTTP", ActualSummary: "POST /pay", ClosestMock: "m-0",
				Kind: models.MissOutsideTest, MatchPhase: models.MatchPhaseBody,
				Differs: []string{"body.amount"}, FieldDiffs: diff,
				EarlierSet: 1, EarlierSetTest: "test-1",
				At: t0.Add(-500 * time.Millisecond), ArrivalAt: true,
			}})
		}
		// During test-set-3, take a stale call from test-set-1 (EarlierSet=2):
		// test-set-1's plan was already released -> must stay notice-only.
		if i == 3 {
			r.takeEarlierSetCalls([]models.UnmatchedCall{{
				Protocol: "HTTP", ActualSummary: "POST /pay", ClosestMock: "m-1",
				Kind: models.MissOutsideTest, MatchPhase: models.MatchPhaseBody,
				Differs: []string{"body.amount"}, FieldDiffs: diff,
				EarlierSet: 2, EarlierSetTest: "test-1",
				At: t0.Add(-500 * time.Millisecond), ArrivalAt: true,
			}})
		}
		r.earlierSetCalls.noteSpan(setName, "test-1", testSpan{began: t0.Add(-time.Second), ended: t0, unc: 20 * time.Millisecond})
		r.earlierSetCalls.noteSetPlan(setName, plan, map[string]models.MockState{}, lookups[i])
	}

	// After 5 sets, at most ONE plan (test-set-4) is held in memory.
	heldPlans := 0
	for idx, ep := range r.earlierSetCalls.plans {
		if ep.plan != nil || ep.consumed != nil || ep.lookup != nil {
			heldPlans++
			if idx != 4 {
				t.Fatalf("plans[%d] still held after 5 sets, want only plans[4]", idx)
			}
		}
	}
	if heldPlans != 1 {
		t.Fatalf("heldPlans = %d after 5 sets, want 1", heldPlans)
	}
	// Verify lookup is referenced directly (not cloned): mutating lookups[4]
	// is visible through plans[4].lookup.
	lookups[4]["probe"] = mockDisplayInfo{summary: "direct-ref"}
	if _, ok := r.earlierSetCalls.plans[4].lookup["probe"]; !ok {
		t.Fatal("noteSetPlan cloned lookup map; want direct reference without cloning")
	}

	// The genuine failing call from test-set-0 (taken during test-set-1) must
	// still fail at run end, while the older test-set-1 call (EarlierSet=2)
	// taken during test-set-3 stays notice-only.
	failing := r.earlierSetCalls.failing()
	if len(failing) != 1 || failing[0].set != "test-set-0" {
		t.Fatalf("failing() = %+v, want exactly 1 failure from test-set-0", failing)
	}

	// Verify begin() itself evicts plans[k-1] when intermediate set k ends
	// without calling noteSetPlan (e.g. old recording with r.exact == nil or
	// consumed-fetch error), so an EarlierSet=2 call from set k-1 stays notice.
	t.Run("begin_evicts_older_plan_when_intermediate_set_has_no_plan", func(t *testing.T) {
		core2, _ := observer.New(zap.InfoLevel)
		r2 := &Replayer{logger: zap.New(core2)}
		plan0 := &exactPlan{owned: map[string][]string{"test-1": {"m-0"}}}
		lookup0 := map[string]mockDisplayInfo{
			"m-0": {protocol: "HTTP", summary: "POST /pay", target: "pay:8080", callKey: "http|pay:8080|POST|/pay"},
		}
		r2.earlierSetCalls.begin("test-set-0")
		r2.earlierSetCalls.noteSpan("test-set-0", "test-1", testSpan{began: t0.Add(-time.Second), ended: t0, unc: 20 * time.Millisecond})
		r2.earlierSetCalls.noteSetPlan("test-set-0", plan0, map[string]models.MockState{}, lookup0)

		// test-set-1 begins and ends WITHOUT calling noteSetPlan.
		r2.earlierSetCalls.begin("test-set-1")

		// test-set-2 begins: begin() must evict plans[0] immediately.
		r2.earlierSetCalls.begin("test-set-2")
		ep0 := r2.earlierSetCalls.plans[0]
		if ep0.plan != nil || ep0.consumed != nil || ep0.lookup != nil {
			t.Fatalf("plans[0] was not evicted by begin(test-set-2) after plan-less test-set-1: %+v", ep0)
		}
		r2.takeEarlierSetCalls([]models.UnmatchedCall{{
			Protocol: "HTTP", ActualSummary: "POST /pay", ClosestMock: "m-0",
			Kind: models.MissOutsideTest, MatchPhase: models.MatchPhaseBody,
			Differs: []string{"body.amount"}, FieldDiffs: diff,
			EarlierSet: 2, EarlierSetTest: "test-1",
			At: t0.Add(-500 * time.Millisecond), ArrivalAt: true,
		}})
		if failing2 := r2.earlierSetCalls.failing(); len(failing2) != 0 {
			t.Fatalf("EarlierSet=2 call after plan-less intermediate set failed default run: %+v", failing2)
		}
	})
}

// TestLateFailReportCarriesAppLogsOrExplainsAbsence verifies that a set turned
// FAILED only by a late call (in default mode) carries pre-stop app logs across
// container stop when a Late call was already queued before stop, explains that
// the app was stopped before the set-end read found the late call when the late
// call arrives only at the set-end read, and emits a neutral unavailable notice
// when logs were empty before stop.
func TestLateFailReportCarriesAppLogsOrExplainsAbsence(t *testing.T) {
	valDiff := []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged}}
	beforeResp := time.Now().Add(-time.Second)
	lateCall := func() ([]models.UnmatchedCall, error) {
		return []models.UnmatchedCall{{
			Protocol:      "HTTP",
			ActualSummary: "POST /charge",
			Destination:   "pay:8080",
			ClosestMock:   "mock-charge-1",
			MatchPhase:    models.MatchPhaseBody,
			Differs:       []string{"body.amount"},
			FieldDiffs:    valDiff,
			Kind:          models.MissInTest,
			Marked:        models.MissMark{Known: true, Test: "test-1"},
			Late:          true,
			MadeIn:        "test-1",
			At:            beforeResp,
			ArrivalAt:     true,
		}}, nil
	}

	t.Run("hasLate_distinguishes_late_from_held_and_outside", func(t *testing.T) {
		var sc setCalls
		if sc.hasLate() {
			t.Fatal("empty setCalls.hasLate() = true, want false")
		}
		_, _ = sc.takeOfSplit([]models.UnmatchedCall{
			{Protocol: "HTTP", ActualSummary: "GET /bg", Kind: models.MissOutsideTest},
			{Protocol: "HTTP", ActualSummary: "POST /held", Kind: models.MissInTest, Late: true, Held: true, MadeIn: "test-1"},
		}, "test-2")
		if sc.hasLate() {
			t.Fatal("held/outside-only setCalls.hasLate() = true, want false")
		}
		_, _ = sc.takeOfSplit([]models.UnmatchedCall{
			{Protocol: "HTTP", ActualSummary: "POST /late", Kind: models.MissInTest, Late: true, MadeIn: "test-1"},
		}, "test-2")
		if !sc.hasLate() {
			t.Fatal("setCalls with Late call: hasLate() = false, want true")
		}
	})

	t.Run("pre_stop_late_call_preserves_app_logs_across_container_stop", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		h.instr.recentAppLogs = "ERROR payment worker: charge rejected\n"
		h.replayer.instrumentation = &stoppedAppLogs{prInstr: h.instr}
		seedOwnedHTTPMock(h, "test-1", "mock-charge-1", "http://pay:8080/charge")
		// Late call arrives during test-2's read (BEFORE stopBeforeSetEndRead).
		// stoppedAppLogs drops logs after stop, so the report can only carry
		// them if replay.go captured appLogsBeforeStop when hasLate() was true.
		h.instr.mockErrorsFor = misses(nil, lateCall)
		if status := h.run(t); status != models.TestSetStatusFailed {
			t.Fatalf("status = %s, want FAILED", status)
		}
		if h.report.report.AppLogs != "ERROR payment worker: charge rejected\n" {
			t.Fatalf("AppLogs = %q, want pre-stop app logs preserved across container stop", h.report.report.AppLogs)
		}
	})

	t.Run("set_end_read_late_call_notes_stopped_container_when_logs_gone", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		h.instr.recentAppLogs = "ERROR payment worker: charge rejected\n"
		h.replayer.instrumentation = &stoppedAppLogs{prInstr: h.instr}
		seedOwnedHTTPMock(h, "test-1", "mock-charge-1", "http://pay:8080/charge")
		// Late call arrives ONLY in the set-end read (AFTER stopBeforeSetEndRead).
		// Container is already gone when set-end read discovers the late call.
		h.instr.mockErrorsFor = misses(nil, nil, lateCall)
		if status := h.run(t); status != models.TestSetStatusFailed {
			t.Fatalf("status = %s, want FAILED", status)
		}
		want := "application logs unavailable: the application was stopped before the set-end read found this late call"
		if h.report.report.AppLogs != want {
			t.Fatalf("AppLogs = %q, want %q", h.report.report.AppLogs, want)
		}
	})

	t.Run("pre_stop_late_call_with_empty_logs_uses_neutral_unavailable_note", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		h.replayer.instrumentation = &stoppedAppLogs{prInstr: h.instr}
		seedOwnedHTTPMock(h, "test-1", "mock-charge-1", "http://pay:8080/charge")
		// Late call arrives before stop, but the app produced no logs.
		h.instr.mockErrorsFor = misses(nil, lateCall)
		if status := h.run(t); status != models.TestSetStatusFailed {
			t.Fatalf("status = %s, want FAILED", status)
		}
		want := "application logs unavailable: no recent application logs were captured"
		if h.report.report.AppLogs != want {
			t.Fatalf("AppLogs = %q, want %q", h.report.report.AppLogs, want)
		}
	})
}
