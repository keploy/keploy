package proxy

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestUncertainAnswerMockManagerReuseCapAndRepeatRead(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())

	reusedMock := &models.Mock{
		Name: "mock-keepword",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "config"},
		},
	}

	// Test 1: open test-1, serve reusedMock with an uncertain answer (non-date
	// values are always omitted, field name + plain reason preserved).
	mm.SetOpenTestAbsentHeaderNames("test-1", nil, nil, nil, nil)
	if !mm.MarkMockAsUsed(*reusedMock) {
		t.Fatalf("expected MarkMockAsUsed to succeed in test-1")
	}
	integrations.RecordUncertainAnswer(mm, models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     "unclear_value",
		MockName: reusedMock.Name,
		Field:    "body.keepword",
		Recorded: "mailorderold",
		Live:     "mailordernew",
		Reason:   "unclear dynamic request value",
	})

	consumed1 := mm.GetConsumedMocks()
	if len(consumed1) != 1 {
		t.Fatalf("len(consumed1) = %d, want 1", len(consumed1))
	}
	if consumed1[0].UncertainAnswerCount != 1 || len(consumed1[0].UncertainAnswers) != 1 {
		t.Fatalf("test-1 consumed uncertain = %+v (count=%d), want 1", consumed1[0].UncertainAnswers, consumed1[0].UncertainAnswerCount)
	}
	if consumed1[0].UncertainAnswers[0].TestName != "test-1" ||
		consumed1[0].UncertainAnswers[0].Field != "body.keepword" ||
		consumed1[0].UncertainAnswers[0].Recorded != "" ||
		consumed1[0].UncertainAnswers[0].Live != "" ||
		consumed1[0].UncertainAnswers[0].Reason != integrations.UncertainReasonChangingValue {
		t.Fatalf("unexpected test-1 uncertain notice: %+v", consumed1[0].UncertainAnswers[0])
	}
	if consumed1[0].UncertainAnswerCounts["test-1"] != 1 {
		t.Fatalf("UncertainAnswerCounts[test-1] = %d, want 1", consumed1[0].UncertainAnswerCounts["test-1"])
	}

	// Test 2: reuse the exact same mock cleanly -> ZERO uncertain answers must bleed over.
	mm.SetOpenTestAbsentHeaderNames("test-2", nil, nil, nil, nil)
	if !mm.MarkMockAsUsed(*reusedMock) {
		t.Fatalf("expected MarkMockAsUsed to succeed in test-2")
	}
	consumed2 := mm.GetConsumedMocks()
	if len(consumed2) != 1 {
		t.Fatalf("len(consumed2) = %d, want 1", len(consumed2))
	}
	if consumed2[0].UncertainAnswerCount != 0 || len(consumed2[0].UncertainAnswers) != 0 || len(consumed2[0].UncertainAnswerCounts) != 0 {
		t.Fatalf("test-2 reused mock leaked uncertain answers: %+v (count=%d)", consumed2[0].UncertainAnswers, consumed2[0].UncertainAnswerCount)
	}

	// Test 3: 200 distinct uncertain fields in one test -> capped at 64 grouped entries, accurate total 200.
	mm.SetOpenTestAbsentHeaderNames("test-3", nil, nil, nil, nil)
	if !mm.MarkMockAsUsed(*reusedMock) {
		t.Fatalf("expected MarkMockAsUsed to succeed in test-3")
	}
	for i := 0; i < 200; i++ {
		integrations.RecordUncertainAnswer(mm, models.UncertainAnswerNotice{
			Protocol: "http",
			Kind:     "unclear_value",
			MockName: reusedMock.Name,
			Field:    fmt.Sprintf("body.field_%d", i),
			Recorded: fmt.Sprintf("rec_%d", i),
			Live:     fmt.Sprintf("live_%d", i),
			Reason:   "unclear dynamic request value",
		})
	}
	consumed3 := mm.GetConsumedMocks()
	if len(consumed3) != 1 {
		t.Fatalf("len(consumed3) = %d, want 1", len(consumed3))
	}
	if len(consumed3[0].UncertainAnswers) != models.MaxUncertainAnswersPerTest {
		t.Fatalf("len(consumed3[0].UncertainAnswers) = %d, want %d", len(consumed3[0].UncertainAnswers), models.MaxUncertainAnswersPerTest)
	}
	if consumed3[0].UncertainAnswerCount != 200 || consumed3[0].UncertainAnswerCounts["test-3"] != 200 {
		t.Fatalf("consumed3 count = %d / map=%v, want 200", consumed3[0].UncertainAnswerCount, consumed3[0].UncertainAnswerCounts)
	}

	// Test 3b (Fix 2): 50 calls on the SAME field (body.ref) collapse into ONE grouped notice with Count=50.
	mm.SetOpenTestAbsentHeaderNames("test-group", nil, nil, nil, nil)
	if !mm.MarkMockAsUsed(*reusedMock) {
		t.Fatalf("expected MarkMockAsUsed to succeed in test-group")
	}
	for i := 0; i < 50; i++ {
		integrations.RecordUncertainAnswer(mm, models.UncertainAnswerNotice{
			Protocol: "http",
			Kind:     integrations.UncertainKindChangedValue,
			MockName: reusedMock.Name,
			Field:    "body.ref",
		})
	}
	consumedGroup := mm.GetConsumedMocks()
	if len(consumedGroup) != 1 || len(consumedGroup[0].UncertainAnswers) != 1 ||
		consumedGroup[0].UncertainAnswers[0].Count != 50 || consumedGroup[0].UncertainAnswerCount != 50 {
		t.Fatalf("50 calls on body.ref must collapse into 1 grouped entry (Count=50), got %+v", consumedGroup)
	}

	// Test 4: repeat-read notice when consumedList is empty produces a NoticeOnly carrier.
	mm.SetOpenTestAbsentHeaderNames("test-repeat", nil, nil, nil, nil)
	integrations.RecordUncertainAnswer(mm, models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     integrations.UncertainKindChangedValue,
		MockName: reusedMock.Name,
		Field:    "body.repeat_note",
	})
	consumedRepeat := mm.GetConsumedMocks()
	if len(consumedRepeat) != 1 || !consumedRepeat[0].NoticeOnly || consumedRepeat[0].Name != reusedMock.Name ||
		len(consumedRepeat[0].UncertainAnswers) != 1 || consumedRepeat[0].UncertainAnswers[0].TestName != "test-repeat" {
		t.Fatalf("repeat-read notice with empty consumedList must be a NoticeOnly carrier: %+v", consumedRepeat)
	}

	// Test 5: heldScope attributes notice to h.heldIn even after
	// MockManager's live open test moves to test-next.
	recentPrev := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	recentNow := time.Now().UTC().Format("2006-01-02")
	held := &heldScope{
		roundScope: roundScope{MockManager: mm},
		heldIn:     &exactView{test: "test-origin"},
	}
	mm.SetOpenTestAbsentHeaderNames("test-next", nil, nil, nil, nil)
	held.RecordUncertainAnswer(models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     integrations.UncertainKindDateChoice,
		MockName: reusedMock.Name,
		Field:    "query.day",
		Recorded: recentPrev,
		Live:     recentNow,
		Reason:   "clock distance matched another recording",
	})
	consumedHeld := mm.GetConsumedMocks()
	if len(consumedHeld) != 1 || len(consumedHeld[0].UncertainAnswers) != 1 ||
		consumedHeld[0].UncertainAnswers[0].TestName != "test-origin" ||
		consumedHeld[0].UncertainAnswers[0].Recorded != recentPrev {
		t.Fatalf("heldScope must attribute date notice to test-origin, not test-next: %+v", consumedHeld)
	}

	// Test 5b: real MockManager + scopedMockDb preserve a historical recording's
	// date when within 400d of refTimes, while still dropping birth dates (>400d).
	scoped := &scopedMockDb{MockMemDb: mm}
	recClock := time.Date(2022, 5, 10, 12, 0, 0, 0, time.UTC)
	mm.SetOpenTestAbsentHeaderNames("test-hist-ref", nil, nil, nil, nil)
	integrations.RecordUncertainAnswerWithRefTimes(scoped, models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     integrations.UncertainKindChangedValue,
		MockName: reusedMock.Name,
		Field:    "query.from",
		Recorded: "2022-05-01",
		Live:     "1990-05-12",
		Reason:   "unrecognized date or time value",
	}, []time.Time{recClock})
	consumedHist := mm.GetConsumedMocks()
	if len(consumedHist) != 1 || len(consumedHist[0].UncertainAnswers) != 1 ||
		consumedHist[0].UncertainAnswers[0].Recorded != "2022-05-01" ||
		consumedHist[0].UncertainAnswers[0].Live != "" {
		t.Fatalf("MockManager+scopedMockDb must preserve refTime-proximal 2022-05-01 and drop 1990-05-12: %+v", consumedHist)
	}

	// Test 6 (Fix 7 — older runner safety): Proxy.GetConsumedMocks strips
	// NoticeOnly carriers when ctx has models.WithSuppressNoticeOnly(ctx).
	p := &Proxy{mockManager: mm}
	mm.SetOpenTestAbsentHeaderNames("test-old-runner", nil, nil, nil, nil)
	integrations.RecordUncertainAnswer(mm, models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     integrations.UncertainKindChangedValue,
		MockName: reusedMock.Name,
		Field:    "body.ref",
	})
	oldRunnerOut, err := p.GetConsumedMocks(models.WithSuppressNoticeOnly(context.Background()))
	if err != nil {
		t.Fatalf("Proxy.GetConsumedMocks failed: %v", err)
	}
	if len(oldRunnerOut) != 0 {
		t.Fatalf("older runner without notice_only=1 must receive 0 NoticeOnly carriers, got %+v", oldRunnerOut)
	}
}

func TestUncertainAnswerPreConsumeUnattachedAndDirectRedaction(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetOpenTestAbsentHeaderNames("test-mysql", nil, nil, nil, nil)

	// Record before consume (MySQL-style unattached notice) + direct secret call.
	mm.RecordUncertainAnswer(models.UncertainAnswerNotice{
		Protocol: "mysql",
		Kind:     "unclear_value",
		Field:    "header.Authorization",
		Recorded: "Bearer " + strings.Repeat("x", 300),
		Live:     "Bearer " + strings.Repeat("y", 300),
		Reason:   "origin index is incomplete",
	})
	mysqlMock := &models.Mock{Name: "mock-mysql-1", Kind: models.MySQL}
	if !mm.MarkMockAsUsed(*mysqlMock) {
		t.Fatalf("expected MarkMockAsUsed to succeed")
	}

	consumed := mm.GetConsumedMocks()
	if len(consumed) != 1 {
		t.Fatalf("len(consumed) = %d, want 1", len(consumed))
	}
	if consumed[0].UncertainAnswerCount != 1 || len(consumed[0].UncertainAnswers) != 1 {
		t.Fatalf("expected unattached notice delivered via GetConsumedMocks, got %+v", consumed[0])
	}
	got := consumed[0].UncertainAnswers[0]
	if got.Recorded != "" || got.Live != "" || got.Reason != integrations.UncertainReasonChangingValue {
		t.Fatalf("expected omitted secret values and plain reason, got %+v", got)
	}
}
