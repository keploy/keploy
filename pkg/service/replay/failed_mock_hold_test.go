package replay

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestFailedTestsExcludingNoAnswer pins deduplication, obsolete inclusion,
// empty TestCaseID handling, and quarantined noAnswerTests fail-closed counting.
func TestFailedTestsExcludingNoAnswer(t *testing.T) {
	tests := []struct {
		name             string
		preHook          []models.TestResult
		postHook         []models.TestResult
		noAnswerTests    []string
		failure          int
		obsolete         int
		wantOut          []string
		wantIdentifiable int
		wantUnaccounted  bool
	}{
		{
			name: "failed and obsolete excluding unanswered",
			preHook: []models.TestResult{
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
			preHook: []models.TestResult{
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
			name: "NotFound selected test is skipped from hold and counted as accounted",
			preHook: []models.TestResult{
				{TestCaseID: "t1", Status: models.TestStatusPassed},
				{TestCaseID: "t-missing", Status: models.TestStatusFailed, FailureInfo: models.FailureInfo{NotFound: "not found"}},
			},
			failure:          1,
			obsolete:         0,
			wantOut:          nil,
			wantIdentifiable: 1,
			wantUnaccounted:  false,
		},
		{
			name: "hook rescues FAILED to PASSED: preHook preserves hold without failed_unheld",
			preHook: []models.TestResult{
				{TestCaseID: "t7", Status: models.TestStatusFailed},
				{TestCaseID: "t8", Status: models.TestStatusFailed},
			},
			postHook: []models.TestResult{
				{TestCaseID: "t7", Status: models.TestStatusPassed},
				{TestCaseID: "t8", Status: models.TestStatusFailed},
			},
			failure:          2,
			obsolete:         0,
			wantOut:          []string{"t7", "t8"},
			wantIdentifiable: 2,
			wantUnaccounted:  false,
		},
		{
			name: "hook quarantines FAILED to IGNORED: preHook holds its mocks without failed_unheld",
			preHook: []models.TestResult{
				{TestCaseID: "t7", Status: models.TestStatusFailed},
			},
			postHook: []models.TestResult{
				{TestCaseID: "t7", Status: models.TestStatusIgnored},
			},
			failure:          1,
			obsolete:         0,
			wantOut:          []string{"t7"},
			wantIdentifiable: 1,
			wantUnaccounted:  false,
		},
		{
			name: "quarantined pre-existing IGNORED noAnswer test does not mask an unidentifiable failure",
			preHook: []models.TestResult{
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
			name: "pending row with TestCaseID is held as non-PASSED",
			preHook: []models.TestResult{
				{TestCaseID: "t1", Status: models.TestStatusIgnored},
				{TestCaseID: "t2", Status: models.TestStatusPending},
			},
			noAnswerTests:    []string{"t1"},
			failure:          1,
			obsolete:         0,
			wantOut:          []string{"t2"},
			wantIdentifiable: 1,
			wantUnaccounted:  false,
		},
		{
			name: "unnamed NotFound across preHook and postHook does not double-count or mask a real unnamed failure",
			preHook: []models.TestResult{
				{TestCaseID: "", Status: models.TestStatusFailed, FailureInfo: models.FailureInfo{NotFound: "missing"}},
				{TestCaseID: "", Status: models.TestStatusFailed},
			},
			failure:          2,
			obsolete:         0,
			wantOut:          nil,
			wantIdentifiable: 1,
			wantUnaccounted:  true,
		},
		{
			name: "mixed named NotFound plus real failure holds only the real failure",
			preHook: []models.TestResult{
				{TestCaseID: "t-missing", Status: models.TestStatusFailed, FailureInfo: models.FailureInfo{NotFound: "missing"}},
				{TestCaseID: "t-real", Status: models.TestStatusFailed},
			},
			failure:          2,
			obsolete:         0,
			wantOut:          []string{"t-real"},
			wantIdentifiable: 2,
			wantUnaccounted:  false,
		},
		{
			name: "hook flips PASSED to FAILED with loop counters at 0 still holds the test",
			preHook: []models.TestResult{
				{TestCaseID: "t1", Status: models.TestStatusPassed},
			},
			postHook: []models.TestResult{
				{TestCaseID: "t1", Status: models.TestStatusFailed},
			},
			failure:          0,
			obsolete:         0,
			wantOut:          []string{"t1"},
			wantIdentifiable: 1,
			wantUnaccounted:  false,
		},
		{
			name: "unnamed real failure is not masked by another hook-failed row",
			preHook: []models.TestResult{
				{TestCaseID: "", Status: models.TestStatusFailed},
				{TestCaseID: "t2", Status: models.TestStatusPassed},
			},
			postHook: []models.TestResult{
				{TestCaseID: "", Status: models.TestStatusFailed},
				{TestCaseID: "t2", Status: models.TestStatusFailed},
			},
			failure:          1,
			obsolete:         0,
			wantOut:          []string{"t2"},
			wantIdentifiable: 1,
			wantUnaccounted:  true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			post := tc.postHook
			if post == nil {
				post = tc.preHook
			}
			out, identifiable, unaccounted := failedTestsExcludingNoAnswer(tc.preHook, post, tc.noAnswerTests, tc.failure, tc.obsolete)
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
		_, _, _, noAnsErr, failErr := r.holdNoAnswerAndFailedMocks(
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
		_, _, _, noAnsErr, failErr := r.holdNoAnswerAndFailedMocks(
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
		r := &Replayer{
			mockDB: failingWalkOnly{prMockDB: &prMockDB{}, err: errWalk},
			logger: zap.NewNop(),
		}
		keep := map[string]models.MockState{"passed-mock": {Name: "passed-mock"}}
		_, _, _, noAnsErr, failErr := r.holdNoAnswerAndFailedMocks(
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

// TestRunTestSetSkipsPruningUnderProvenSwitch documents S3: with KEPLOY_PROVEN=1
// enabled via t.Setenv (the package TestMain clears the env), removeUnusedMocks
// is false so pruning does not run and all mocks remain untouched.
func TestRunTestSetSkipsPruningUnderProvenSwitch(t *testing.T) {
	h, set, _, _ := noAnswerHoldRun(t, "yaml")
	h.replayer.config.Test.PreserveFailedMocks = false
	h.replayer.instrumentation = sayingInstr{
		prInstr: h.instr,
		said:    models.MockWindowsSaid{Strict: true, Lookahead: true},
		ok:      true,
	}
	hooks := h.replayer.hookImpl.(prHooks)
	hooks.wrongBody = map[string]bool{"test-7": true}
	h.replayer.hookImpl = hooks

	_ = h.run(t)

	left := storedMockNames(t, h)
	if !left[set.orphan.Name] {
		t.Errorf("orphan %s pruned under KEPLOY_PROVEN=1; removeUnusedMocks must stay off under the proven switch", set.orphan.Name)
	}
}
