package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

func TestUncertainAnswerReplayCollectAndSummary(t *testing.T) {
	// Verify per-test collection caps entries at 64 while preserving accurate total count (200).
	var notices []models.UncertainAnswerNotice
	for i := 0; i < models.MaxUncertainAnswersPerTest; i++ {
		notices = append(notices, models.UncertainAnswerNotice{
			Protocol: "http",
			Kind:     "unclear_value",
			MockName: "mock-1",
			Field:    fmt.Sprintf("body.k_%d", i),
			Recorded: fmt.Sprintf("r_%d", i),
			Live:     fmt.Sprintf("l_%d", i),
			Reason:   "unclear dynamic request value",
		})
	}
	collected, total := collectUncertainAnswersFromConsumed([]models.MockState{
		{
			Name:                 "mock-1",
			Kind:                 models.HTTP,
			UncertainAnswers:     notices,
			UncertainAnswerCount: 200,
		},
	})
	if len(collected) != models.MaxUncertainAnswersPerTest {
		t.Fatalf("len(collected) = %d, want %d", len(collected), models.MaxUncertainAnswersPerTest)
	}
	if total != 200 {
		t.Fatalf("total = %d, want 200", total)
	}

	// Verify grand summary renders uncertain answers in BOTH plain and ANSI modes.
	for _, disableANSI := range []bool{true, false} {
		for _, count := range []int{0, 1, 3} {
			var buf bytes.Buffer
			cfg := config.New()
			cfg.DisableANSI = disableANSI
			r := &Replayer{
				logger:                zap.NewNop(),
				config:                cfg,
				console:               &buf,
				totalTests:            2,
				totalTestPassed:       2,
				totalUncertainAnswers: count,
				totalTestTimeTaken:    time.Second,
				completeTestReport: map[string]TestReportVerdict{
					"test-set-0": {
						total:            2,
						passed:           2,
						uncertainAnswers: count,
						status:           true,
						duration:         time.Second,
					},
				},
			}
			r.printSummary(context.Background(), false)
			got := buf.String()
			switch count {
			case 0:
				if strings.Contains(got, "certain") {
					t.Fatalf("disableANSI=%v count=0 unexpectedly mentioned certain:\n%s", disableANSI, got)
				}
			case 1:
				if !strings.Contains(got, "1 answer wasn't certain") {
					t.Fatalf("disableANSI=%v count=1 missing phrasing:\n%s", disableANSI, got)
				}
			case 3:
				if !strings.Contains(got, "3 answers weren't certain") {
					t.Fatalf("disableANSI=%v count=3 missing phrasing:\n%s", disableANSI, got)
				}
			}
		}
	}
}

func TestUncertainAnswerAttributionSharedMockLateAnswerRetryAndSerialization(t *testing.T) {
	// Blocker 4 red tests:
	// 1. One shared recording serving TWO tests (test-1 and test-2): each notice
	//    carries its exact TestName and lands ONLY on its own test, once.
	p := &exactPlan{
		owned: map[string][]string{
			"test-1": {"mock-t1-only"},
			"test-2": {"mock-t2-only"},
		},
		ownedSet: map[string]map[string]bool{
			"test-1": {"mock-t1-only": true},
			"test-2": {"mock-t2-only": true},
		},
	}

	sharedState := models.MockState{
		Name: "mock-shared",
		Kind: models.HTTP,
		UncertainAnswers: []models.UncertainAnswerNotice{
			{TestName: "test-1", Protocol: "http", Kind: "date_choice", MockName: "mock-shared", Field: "query.since", Recorded: "2026-12-24", Live: "2026-12-25", Reason: "date choice t1"},
			{TestName: "test-2", Protocol: "http", Kind: "date_choice", MockName: "mock-shared", Field: "query.since", Recorded: "2026-12-24", Live: "2026-12-26", Reason: "date choice t2"},
		},
		UncertainAnswerCount:  2,
		UncertainAnswerCounts: map[string]int{"test-1": 1, "test-2": 1},
	}
	p.noteUncertainAnswers("test-1", []models.MockState{sharedState})

	t1Notices, t1Cnt := p.uncertainAnswersForTest("test-1")
	t2Notices, t2Cnt := p.uncertainAnswersForTest("test-2")
	if len(t1Notices) != 1 || t1Cnt != 1 || t1Notices[0].Live != "2026-12-25" || t1Notices[0].TestName != "test-1" {
		t.Fatalf("test-1 notices = %+v (cnt=%d); want exactly 1 notice & count=1 for test-1", t1Notices, t1Cnt)
	}
	if len(t2Notices) != 1 || t2Cnt != 1 || t2Notices[0].Live != "2026-12-26" || t2Notices[0].TestName != "test-2" {
		t.Fatalf("test-2 notices = %+v (cnt=%d); want exactly 1 notice & count=1 for test-2", t2Notices, t2Cnt)
	}

	// 1b: multi-mock & multi-drain additive counting (40+40=80, 100+100=200, 5+5=10)
	//     and non-exact shared-mock overflow attribution + NoticeOnly stripping.
	pMulti := &exactPlan{}
	mkBatch := func(mockName, prefix string, n int) models.MockState {
		var ns []models.UncertainAnswerNotice
		for i := 0; i < n && i < models.MaxUncertainAnswersPerTest; i++ {
			ns = append(ns, models.UncertainAnswerNotice{
				TestName: "test-m",
				Protocol: "http",
				Kind:     "unclear_value",
				MockName: mockName,
				Field:    fmt.Sprintf("body.%s_%d", prefix, i),
				Reason:   "unclear changing request value",
			})
		}
		return models.MockState{
			Name:                  mockName,
			Kind:                  models.HTTP,
			UncertainAnswers:      ns,
			UncertainAnswerCount:  n,
			UncertainAnswerCounts: map[string]int{"test-m": n},
		}
	}
	// 40 + 40 across two drains = 80 (capped slice = 64).
	pMulti.noteUncertainAnswers("test-m", []models.MockState{mkBatch("mock-a", "a", 40)})
	pMulti.noteUncertainAnswers("test-m", []models.MockState{mkBatch("mock-b", "b", 40)})
	if ns, cnt := pMulti.uncertainAnswersForTest("test-m"); len(ns) != models.MaxUncertainAnswersPerTest || cnt != 80 {
		t.Fatalf("40+40 across drains: got len=%d cnt=%d, want len=%d cnt=80", len(ns), cnt, models.MaxUncertainAnswersPerTest)
	}

	// 100 + 100 overflowing mocks = 200.
	pOvf2 := &exactPlan{}
	pOvf2.noteUncertainAnswers("test-m", []models.MockState{mkBatch("mock-a", "a", 100), mkBatch("mock-b", "b", 100)})
	if _, cnt := pOvf2.uncertainAnswersForTest("test-m"); cnt != 200 {
		t.Fatalf("100+100 overflowing mocks: got cnt=%d, want 200", cnt)
	}

	// 5 + 5 repeated identical notices across two drains = 10 (1 deduped notice).
	pDup := &exactPlan{}
	dupState := models.MockState{
		Name: "mock-dup",
		Kind: models.HTTP,
		UncertainAnswers: []models.UncertainAnswerNotice{
			{TestName: "test-dup", Protocol: "http", Kind: "unclear_value", MockName: "mock-dup", Field: "body.x", Reason: "same"},
		},
		UncertainAnswerCount:  5,
		UncertainAnswerCounts: map[string]int{"test-dup": 5},
	}
	pDup.noteUncertainAnswers("test-dup", []models.MockState{dupState})
	pDup.noteUncertainAnswers("test-dup", []models.MockState{dupState})
	if ns, cnt := pDup.uncertainAnswersForTest("test-dup"); len(ns) != 1 || cnt != 10 {
		t.Fatalf("5+5 repeated drains: got len=%d cnt=%d, want len=1 cnt=10", len(ns), cnt)
	}

	// Non-exact shared-mock overflow (collectUncertainAnswersFromConsumedForTest) honors UncertainAnswerCounts.
	sharedNonExact := []models.MockState{
		{
			Name:       "mock-shared-ne",
			NoticeOnly: true,
			UncertainAnswers: []models.UncertainAnswerNotice{
				{TestName: "test-a", Protocol: "http", Kind: "unclear_value", MockName: "mock-shared-ne", Field: "body.a", Reason: "ovf"},
				{TestName: "test-b", Protocol: "http", Kind: "unclear_value", MockName: "mock-shared-ne", Field: "body.b", Reason: "ovf"},
			},
			UncertainAnswerCount:  150,
			UncertainAnswerCounts: map[string]int{"test-a": 80, "test-b": 70},
		},
	}
	if _, ca := collectUncertainAnswersFromConsumedForTest("test-a", sharedNonExact); ca != 80 {
		t.Fatalf("non-exact test-a overflow = %d, want 80", ca)
	}
	if _, cb := collectUncertainAnswersFromConsumedForTest("test-b", sharedNonExact); cb != 70 {
		t.Fatalf("non-exact test-b overflow = %d, want 70", cb)
	}

	// stripNoticeOnlyMocks removes synthetic NoticeOnly entries while keeping real consumed mocks.
	mixed := []models.MockState{
		{Name: "real-1", Usage: models.Deleted},
		{Name: "real-1", Usage: models.Updated, NoticeOnly: true},
		{Name: "", Usage: models.Updated, NoticeOnly: true},
	}
	stripped := stripNoticeOnlyMocks(mixed)
	if len(stripped) != 1 || stripped[0].Name != "real-1" || stripped[0].Usage != models.Deleted {
		t.Fatalf("stripNoticeOnlyMocks must drop NoticeOnly carriers without touching real mocks: got %+v", stripped)
	}

	// 1c: multi-test overflow (>64 on one shared mock) attributes
	// exact per-test counts via UncertainAnswerCounts in noteUncertainAnswersNamed.
	pOverflow := &exactPlan{}
	overflowState := models.MockState{
		Name: "mock-shared-ovf",
		Kind: models.HTTP,
		UncertainAnswers: []models.UncertainAnswerNotice{
			{TestName: "test-a", Protocol: "http", Kind: "unclear_value", MockName: "mock-shared-ovf", Field: "body.a", Recorded: "1", Live: "2", Reason: "ovf"},
			{TestName: "test-b", Protocol: "http", Kind: "unclear_value", MockName: "mock-shared-ovf", Field: "body.b", Recorded: "3", Live: "4", Reason: "ovf"},
		},
		UncertainAnswerCount:  150,
		UncertainAnswerCounts: map[string]int{"test-a": 80, "test-b": 70},
	}
	pOverflow.noteUncertainAnswersNamed([]models.MockState{overflowState})
	if _, ca := pOverflow.uncertainAnswersForTest("test-a"); ca != 80 {
		t.Fatalf("test-a overflow count = %d, want 80", ca)
	}
	if _, cb := pOverflow.uncertainAnswersForTest("test-b"); cb != 70 {
		t.Fatalf("test-b overflow count = %d, want 70", cb)
	}

	// 2. Late answer drained AFTER test-1 closed (set-end named-only drain):
	//    still lands on test-1, NOT vanished and NOT on test-2!
	lateState := models.MockState{
		Name: "mock-late",
		Kind: models.HTTP,
		UncertainAnswers: []models.UncertainAnswerNotice{
			{TestName: "test-1", Protocol: "http", Kind: "unclear_value", MockName: "mock-late", Field: "body.note", Recorded: "a", Live: "b", Reason: "late answer"},
		},
		UncertainAnswerCount: 1,
	}
	p.noteUncertainAnswersNamed([]models.MockState{lateState})
	t1Notices, _ = p.uncertainAnswersForTest("test-1")
	t2Notices, _ = p.uncertainAnswersForTest("test-2")
	if len(t1Notices) != 2 {
		t.Fatalf("expected late notice on test-1 (len=2), got %+v", t1Notices)
	}
	if len(t2Notices) != 1 {
		t.Fatalf("late notice for test-1 must not bleed into test-2, got %+v", t2Notices)
	}

	// 3. Retry clears stale cycle-1 notices so only cycle-2 notices appear, once.
	p.clearUncertainAnswers("test-1")
	if cleared, cnt := p.uncertainAnswersForTest("test-1"); len(cleared) != 0 || cnt != 0 {
		t.Fatalf("clearUncertainAnswers must wipe stale cycle-1 notices: got (%+v, %d)", cleared, cnt)
	}
	retryState := models.MockState{
		Name: "mock-t1-only",
		Kind: models.HTTP,
		UncertainAnswers: []models.UncertainAnswerNotice{
			{TestName: "test-1", Protocol: "http", Kind: "date_choice", MockName: "mock-t1-only", Field: "query.day", Recorded: "2026-12-24", Live: "2026-12-25", Reason: "cycle 2"},
		},
		UncertainAnswerCount: 1,
	}
	p.noteUncertainAnswers("test-1", []models.MockState{retryState})
	t1Notices, _ = p.uncertainAnswersForTest("test-1")
	if len(t1Notices) != 1 || t1Notices[0].Reason != "cycle 2" {
		t.Fatalf("retry must leave only cycle-2 notice once, got %+v", t1Notices)
	}

	// 4. Blocker 5 serialization check: positional MySQL and Generic passwords
	//    ("hunter2") MUST be absent from YAML and JSON report output.
	mysqlNotice := integrations.SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
		TestName: "test-1",
		Protocol: "mysql",
		Kind:     "unclear_value",
		MockName: "mysql-1",
		Field:    "?",
		Recorded: "hunter2",
		Live:     "hunter3",
		Reason:   "unclear positional param",
	})
	genericNotice := integrations.SanitizeUncertainAnswerNotice(models.UncertainAnswerNotice{
		TestName: "test-1",
		Protocol: "generic",
		Kind:     "unclear_value",
		MockName: "redis-1",
		Field:    "cmd.args[1]",
		Recorded: "hunter2",
		Live:     "hunter3",
		Reason:   "unclear command arg",
	})
	rep := models.TestReport{
		TestSet:              "test-set-0",
		Status:               string(models.TestSetStatusPassed),
		UncertainAnswerCount: 2,
		Tests: []models.TestResult{
			{
				Name:             "test-1",
				TestCaseID:       "test-1",
				Status:           models.TestStatusPassed,
				UncertainAnswers: []models.UncertainAnswerNotice{mysqlNotice, genericNotice},
			},
		},
	}
	yamlBytes, err := yaml.Marshal(rep)
	if err != nil {
		t.Fatalf("yaml.Marshal failed: %v", err)
	}
	jsonBytes, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	for label, blob := range map[string]string{"YAML": string(yamlBytes), "JSON": string(jsonBytes)} {
		if strings.Contains(blob, "hunter2") || strings.Contains(blob, "hunter3") {
			t.Fatalf("%s report leaked positional password:\n%s", label, blob)
		}
		if !strings.Contains(blob, "(redacted)") {
			t.Fatalf("%s report missing (redacted) marker:\n%s", label, blob)
		}
	}
}
