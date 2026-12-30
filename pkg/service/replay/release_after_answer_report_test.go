package replay

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// Release mode (KEPLOY_PROVEN unset) report naming for the three outside-test
// cases matching proven-after-answer-linux.sh checks 7, 9, and 13:
//   - check 7 (changed shutdown publish, refused 502): set PASSED, named in
//     TestReport.OutsideTestMisses (when: after_last_test) + misses file.
//   - check 9 (bg shutdown publish): set PASSED; named in OutsideTestMisses if
//     the call arrives before set-end read, empty if the app exits first.
//   - check 13 (changed startup publish answered as v3.13.23): set PASSED,
//     named in TestReport.SetAnswers as "answered from the recording before the
//     first test" (and logged once at Info), without invoking SetAnswersHook.
func TestRunTestSet_ReleaseModeOutsideReportNaming_Checks7_9_13(t *testing.T) {
	t.Run("check7_shutdown_changed_refused_named_after_last_test", func(t *testing.T) {
		provenOn(t, false)
		h := newPartialRunHarness(t, 2, 0)
		withSetDir(t, h)
		core, logs := observer.New(zap.InfoLevel)
		h.replayer.logger = zap.New(core)
		h.instr.mockErrorsFor = misses(nil, nil, afterLast)

		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusPassed || rep.Status != string(models.TestSetStatusPassed) {
			t.Fatalf("status %s (report %s); want PASSED in release mode", status, rep.Status)
		}
		if len(rep.UnclaimedCalls) != 0 {
			t.Fatalf("unclaimed calls %+v; want none in release mode", rep.UnclaimedCalls)
		}
		if got := rep.OutsideTestMisses; len(got) != 1 || got[0].Protocol != "HTTP" || got[0].Call != "POST /{}" || got[0].When != models.OutsideAfterLastTest {
			t.Fatalf("outsideTestMisses %+v; want HTTP POST /{} after_last_test", got)
		}
		if got := calledWhole(readTestMisses(t, h)); got != "HTTP POST /publish broker:9099;" {
			t.Fatalf("misses file = %q; want HTTP POST /publish broker:9099;", got)
		}
		if n := logs.FilterMessageSnippet("1 call outside every test got no recorded answer (fail nothing)").Len(); n != 1 {
			t.Fatalf("got %d Info outside-test notices, want 1", n)
		}
		if h.replayer.notJudged("test-set-0") {
			t.Fatal("set is marked not judged; want judged PASSED")
		}
	})

	t.Run("check9_bg_shutdown_passes_and_names_if_arrived", func(t *testing.T) {
		for _, arrived := range []bool{false, true} {
			name := "not_arrived"
			if arrived {
				name = "arrived"
			}
			t.Run(name, func(t *testing.T) {
				provenOn(t, false)
				h := newPartialRunHarness(t, 2, 0)
				if arrived {
					h.instr.mockErrorsFor = misses(nil, nil, afterLast)
				} else {
					h.instr.mockErrorsFor = misses(nil, nil, nil)
				}

				status := h.run(t)
				rep := h.report.report
				if status != models.TestSetStatusPassed || rep.Status != string(models.TestSetStatusPassed) {
					t.Fatalf("status %s (report %s); want PASSED", status, rep.Status)
				}
				if len(rep.UnclaimedCalls) != 0 {
					t.Fatalf("unclaimed calls %+v; want none", rep.UnclaimedCalls)
				}
				if arrived {
					if got := rep.OutsideTestMisses; len(got) != 1 || got[0].When != models.OutsideAfterLastTest {
						t.Fatalf("outsideTestMisses %+v; want after_last_test notice when call arrived", got)
					}
				} else if len(rep.OutsideTestMisses) != 0 {
					t.Fatalf("outsideTestMisses %+v; want empty when call did not arrive", rep.OutsideTestMisses)
				}
			})
		}
	})

	t.Run("check13_startup_answered_named_before_first_test", func(t *testing.T) {
		provenOn(t, false)
		h := newPartialRunHarness(t, 2, 0)
		core, logs := observer.New(zap.InfoLevel)
		h.replayer.logger = zap.New(core)
		rec := &setAnswersRecorder{TestHooks: h.replayer.GetTestHooks()}
		h.replayer.SetTestHooks(rec)

		startupAns := models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /publish",
			Destination:   "127.0.0.1:9099",
			ClosestMock:   "mock-0",
			Answer:        models.AnswerClosestBody,
			Differs:       []string{"body"},
			BeforeSet:     true,
			Kind:          models.MissOutsideTest,
		}
		h.instr.mockErrorsFor = misses(reads(startupAns), nil, nil)

		status := h.run(t)
		h.replayer.tellSetEnd("test-set-0", status, nil)
		rep := h.report.report
		if status != models.TestSetStatusPassed || rep.Status != string(models.TestSetStatusPassed) {
			t.Fatalf("status %s (report %s); want PASSED in release mode", status, rep.Status)
		}
		if len(rep.UnclaimedCalls) != 0 {
			t.Fatalf("unclaimed calls %+v; want none", rep.UnclaimedCalls)
		}
		if len(rep.OutsideTestMisses) != 0 {
			t.Fatalf("outsideTestMisses %+v; want none for answered startup call", rep.OutsideTestMisses)
		}
		if len(rep.SetAnswers) != 1 {
			t.Fatalf("setAnswers %+v; want the startup answer named in report", rep.SetAnswers)
		}
		got := rep.SetAnswers[0]
		if !got.BeforeSet || got.ActualSummary != "POST /publish" || got.ClosestMock != "mock-0" {
			t.Fatalf("setAnswers[0] = %+v; want BeforeSet POST /publish answered by mock-0", got)
		}
		if !strings.Contains(got.Diff, "answered from the recording before the first test") {
			t.Fatalf("setAnswers[0].Diff = %q; want \"answered from the recording before the first test\"", got.Diff)
		}
		if n := logs.FilterMessageSnippet("answered from the recording before the first test").Len(); n != 1 {
			t.Fatalf("got %d Info startup-answer log lines, want 1 (logs: %+v)", n, logs.All())
		}
		if len(rec.sets) != 0 {
			t.Fatalf("SetAnswersHook was told %d times; with KEPLOY_PROVEN unset the hook must not be told", len(rec.sets))
		}
	})
}
