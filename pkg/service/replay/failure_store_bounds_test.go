package replay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestMismatchBuilderToFailureStoreMissStorm drives the real
// mismatch.Builder.WithRenderedRequests -> models.UnmatchedCall ->
// TestFailureStore.AddUnmatchedCallForTest path under a 10,000-miss storm with
// 64 KiB UTF-8 payloads, verifying that:
//   - mismatch.Builder preserves full rendered requests on the report;
//   - TestFailureStore retains EVERY failure row (zero dropped rows for
//     downstream callers building per-test mock report files);
//   - past the console rendered-request budget, ONLY the two rendered request
//     strings are elided so FailureBytes() stays bounded <= defaultMaxFailureBytes.
func TestMismatchBuilderToFailureStoreMissStorm(t *testing.T) {
	store := NewTestFailureStore()
	const totalMisses = 10000

	// 64 KiB payloads containing multi-byte UTF-8 near the 8 KiB CLI cap boundary.
	mockBody := strings.Repeat("a", 8175) + strings.Repeat("\U0001f680", 16000)
	liveBody := strings.Repeat("b", 8174) + strings.Repeat("\u65e5\u672c\u8a9e", 8000)

	for i := 0; i < totalMisses; i++ {
		summary := fmt.Sprintf("POST /orders/%d", i)
		rep := mismatch.NewReport(mismatch.ProtocolHTTP, summary).
			WithDestination("payments.internal:443").
			WithPhase(models.MatchPhaseBody, 3).
			WithClosest(fmt.Sprintf("mock-%d", i), []models.MockFieldDiff{{
				Path:     "body.amount",
				Kind:     models.DiffKindValueChanged,
				Expected: "100",
				Actual:   fmt.Sprintf("%d", i),
			}}).
			WithRenderedRequests(mockBody, liveBody).
			Build()

		if rep.ClosestMockReq != mockBody || rep.ReceivedReq != liveBody {
			t.Fatalf("miss %d: mismatch.Builder truncated rendered requests on report", i)
		}

		call := models.UnmatchedCall{
			Protocol:         rep.Protocol,
			ActualSummary:    rep.ActualSummary,
			Destination:      rep.Destination,
			ClosestMock:      rep.ClosestMock,
			Diff:             rep.Diff,
			NextSteps:        rep.NextSteps,
			MatchPhase:       rep.MatchPhase,
			DestinationScope: rep.DestinationScope,
			CandidateCount:   rep.CandidateCount,
			FieldDiffs:       rep.FieldDiffs,
			ClosestMockReq:   rep.ClosestMockReq,
			ReceivedReq:      rep.ReceivedReq,
		}
		store.AddUnmatchedCallForTest("test-set-0", fmt.Sprintf("test-%d", i%50), call)
	}

	got := store.GetFailures()
	if len(got) != totalMisses {
		t.Fatalf("retained rows = %d, want all %d rows (must never drop rows)", len(got), totalMisses)
	}
	if store.FailureBytes() > defaultMaxFailureBytes {
		t.Fatalf("retained rendered bytes %d exceeds byte budget %d", store.FailureBytes(), defaultMaxFailureBytes)
	}
	if store.DroppedRenderedRequests() == 0 {
		t.Fatalf("expected non-zero DroppedRenderedRequests under %d-miss storm", totalMisses)
	}
	elided := 0
	for i, f := range got {
		if f.MismatchReport == nil {
			t.Fatalf("retained[%d].MismatchReport is nil", i)
		}
		if len(f.MismatchReport.ClosestMockReq) > maxFailureStoreRenderedBytes || !utf8.ValidString(f.MismatchReport.ClosestMockReq) {
			t.Fatalf("retained[%d].ClosestMockReq len=%d validUTF8=%v", i, len(f.MismatchReport.ClosestMockReq), utf8.ValidString(f.MismatchReport.ClosestMockReq))
		}
		if len(f.MismatchReport.ReceivedReq) > maxFailureStoreRenderedBytes || !utf8.ValidString(f.MismatchReport.ReceivedReq) {
			t.Fatalf("retained[%d].ReceivedReq len=%d validUTF8=%v", i, len(f.MismatchReport.ReceivedReq), utf8.ValidString(f.MismatchReport.ReceivedReq))
		}
		if f.MismatchReport.ClosestMockReq == "" && f.MismatchReport.ReceivedReq == "" {
			elided++
		}
	}
	if elided != store.DroppedRenderedRequests() {
		t.Fatalf("elided rendered rows (%d) != DroppedRenderedRequests (%d)", elided, store.DroppedRenderedRequests())
	}
}

// TestFailureStoreKeepsAllRowsAcrossMultipleSets verifies that 2,500 misses
// across two test sets keep EVERY row (including the last test of the last
// set) so downstream callers never miss per-test mock report files, while
// eliding only the two rendered request strings past the console budget.
func TestFailureStoreKeepsAllRowsAcrossMultipleSets(t *testing.T) {
	store := NewTestFailureStore()
	big := strings.Repeat("X", 4096)
	for i := 0; i < 2050; i++ {
		store.AddUnmatchedCallForTest("test-set-1", fmt.Sprintf("test-%d", i), models.UnmatchedCall{
			Protocol:       "HTTP",
			ActualSummary:  fmt.Sprintf("POST /set1/%d", i),
			ClosestMock:    fmt.Sprintf("mock-1-%d", i),
			ClosestMockReq: big,
			ReceivedReq:    big,
		})
	}
	for i := 0; i < 450; i++ {
		store.AddUnmatchedCallForTest("test-set-2", fmt.Sprintf("test-%d", i), models.UnmatchedCall{
			Protocol:       "HTTP",
			ActualSummary:  fmt.Sprintf("POST /set2/%d", i),
			ClosestMock:    fmt.Sprintf("mock-2-%d", i),
			ClosestMockReq: big,
			ReceivedReq:    big,
		})
	}

	got := store.GetFailures()
	if len(got) != 2500 {
		t.Fatalf("len(GetFailures()) = %d, want 2500", len(got))
	}
	last := got[len(got)-1]
	if last.TestSetID != "test-set-2" || last.TestID != "test-449" {
		t.Fatalf("last row = %s/%s, want test-set-2/test-449", last.TestSetID, last.TestID)
	}
	if last.MismatchReport == nil || last.MismatchReport.ClosestMock != "mock-2-449" {
		t.Fatalf("last row metadata lost: %+v", last.MismatchReport)
	}
	if last.MismatchReport.ClosestMockReq != "" || last.MismatchReport.ReceivedReq != "" {
		t.Fatal("expected rendered request strings past budget to be elided on last row")
	}
	if store.FailureBytes() > defaultMaxFailureBytes {
		t.Fatalf("FailureBytes = %d, want <= %d", store.FailureBytes(), defaultMaxFailureBytes)
	}
}

// TestFailureStoreComputesConsoleDiffBeforeCutting verifies that a 10 KiB JSON
// document differing ONLY in its last field (past byte 8,192) still shows the
// changed field in PrintFailuresTable rather than hiding it behind truncation.
func TestFailureStoreComputesConsoleDiffBeforeCutting(t *testing.T) {
	pad := strings.Repeat("p", 9500)
	mockDoc := fmt.Sprintf("FIND items\n\n{\"pad\":%q,\"tail_flag\":\"expected-tail\"}", pad)
	liveDoc := fmt.Sprintf("FIND items\n\n{\"pad\":%q,\"tail_flag\":\"actual-tail\"}", pad)
	if len(mockDoc) <= maxFailureStoreRenderedBytes {
		t.Fatalf("precondition failed: len(mockDoc)=%d <= %d", len(mockDoc), maxFailureStoreRenderedBytes)
	}

	store := NewTestFailureStore()
	store.AddUnmatchedCallForTest("test-set-0", "test-1", models.UnmatchedCall{
		Protocol:       "Mongo",
		ActualSummary:  "find items",
		ClosestMock:    "mock-mongo-1",
		ClosestMockReq: mockDoc,
		ReceivedReq:    liveDoc,
	})

	var out bytes.Buffer
	store.PrintFailuresTable(&out)
	rendered := out.String()
	if !strings.Contains(rendered, "expected-tail") || !strings.Contains(rendered, "actual-tail") {
		t.Fatalf("PrintFailuresTable lost field diff past 8 KiB cut:\n%s", rendered)
	}
}

// TestFailureStoreDNSMissesDoNotUseBudgetOrPrintOnPassingRun verifies that
// 2,500 DNS misses (CountsAgainstTest() == false) consume zero rendered budget
// and produce zero console output or warnings on a passing run.
func TestFailureStoreDNSMissesDoNotUseBudgetOrPrintOnPassingRun(t *testing.T) {
	store := NewTestFailureStore()
	for i := 0; i < 2500; i++ {
		store.AddUnmatchedCallForTest("test-set-0", fmt.Sprintf("test-%d", i), models.UnmatchedCall{
			Protocol:       "DNS",
			ActualSummary:  fmt.Sprintf("A svc-%d.internal", i),
			ClosestMockReq: strings.Repeat("D", 1024),
			ReceivedReq:    strings.Repeat("E", 1024),
		})
	}
	if store.FailureBytes() != 0 {
		t.Fatalf("DNS misses consumed rendered budget: FailureBytes=%d, want 0", store.FailureBytes())
	}
	if store.DroppedRenderedRequests() != 0 {
		t.Fatalf("DNS misses incremented DroppedRenderedRequests: %d", store.DroppedRenderedRequests())
	}

	core, logs := observer.New(zapcore.InfoLevel)
	var console bytes.Buffer
	r := &Replayer{
		logger:               zap.New(core),
		config:               &config.Config{},
		console:              &console,
		mockMismatchFailures: store,
		passedTCsBySetID:     map[string][]string{"test-set-0": {"test-0"}},
		failedTCsBySetID:     map[string][]string{},
	}
	r.emitRunMismatches(true, 0, false)

	if console.Len() != 0 {
		t.Fatalf("passing run with DNS misses printed console output:\n%s", console.String())
	}
	if logs.Len() != 0 {
		t.Fatalf("passing run with DNS misses logged %d warning/info entries: %v", logs.Len(), logs.All())
	}
}

// TestFailureStoreLargeRenderedRequestDoesNotMutateReport verifies that
// mismatch.WithRenderedRequests keeps >4 KiB JSON intact on the report while
// TestFailureStore caps only its own CLI copy and stays bounded.
func TestFailureStoreLargeRenderedRequestDoesNotMutateReport(t *testing.T) {
	largeVal := strings.Repeat("mongo-\u00e9-\u65e5-", 2048)
	mockJSON := `{"find":"items","filter":{"val":"` + largeVal + `"}}`
	liveJSON := `{"find":"items","filter":{"val":"live-` + largeVal + `"}}`
	if len(mockJSON) <= 4096 || !json.Valid([]byte(mockJSON)) {
		t.Fatalf("precondition failed: mockJSON len=%d valid=%v", len(mockJSON), json.Valid([]byte(mockJSON)))
	}

	rep := mismatch.NewReport(mismatch.ProtocolMongo, "find items").
		WithRenderedRequests(mockJSON, liveJSON).
		Build()

	if rep.ClosestMockReq != mockJSON || rep.ReceivedReq != liveJSON {
		t.Fatal("WithRenderedRequests truncated >4 KiB JSON payload")
	}
	if !json.Valid([]byte(rep.ClosestMockReq)) || !json.Valid([]byte(rep.ReceivedReq)) {
		t.Fatal("report rendered JSON is not valid JSON")
	}

	store := NewTestFailureStore()
	store.AddUnmatchedCallForTest("set-0", "test-1", models.UnmatchedCall{
		Protocol:       rep.Protocol,
		ActualSummary:  rep.ActualSummary,
		ClosestMockReq: rep.ClosestMockReq,
		ReceivedReq:    rep.ReceivedReq,
	})
	store.mu.Lock()
	store.appendFailureLocked(TestFailure{
		TestSetID:      "set-0",
		TestID:         "test-2",
		FailureReason:  models.ErrMockNotFound,
		MismatchReport: rep,
	}, true)
	store.mu.Unlock()

	if rep.ClosestMockReq != mockJSON || rep.ReceivedReq != liveJSON {
		t.Fatal("TestFailureStore mutated caller's MockMismatchReport")
	}

	got := store.GetFailures()
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	for i, f := range got {
		if len(f.MismatchReport.ClosestMockReq) > maxFailureStoreRenderedBytes || !utf8.ValidString(f.MismatchReport.ClosestMockReq) {
			t.Fatalf("store[%d].ClosestMockReq len=%d validUTF8=%v", i, len(f.MismatchReport.ClosestMockReq), utf8.ValidString(f.MismatchReport.ClosestMockReq))
		}
		if len(f.MismatchReport.ReceivedReq) > maxFailureStoreRenderedBytes || !utf8.ValidString(f.MismatchReport.ReceivedReq) {
			t.Fatalf("store[%d].ReceivedReq len=%d validUTF8=%v", i, len(f.MismatchReport.ReceivedReq), utf8.ValidString(f.MismatchReport.ReceivedReq))
		}
	}
	if store.FailureBytes() > defaultMaxFailureBytes {
		t.Fatalf("FailureBytes = %d, want <= %d", store.FailureBytes(), defaultMaxFailureBytes)
	}
}

func TestUnmadeCallsRetainedDeterministicAndPrunable(t *testing.T) {
	store := NewTestFailureStore()
	makeRow := func(setID, tcID, mockName string) TestFailure {
		return TestFailure{
			TestSetID:     setID,
			TestID:        tcID,
			FailureReason: unmadeCallReason,
			MismatchReport: &models.MockMismatchReport{
				Protocol:      "HTTP",
				ActualSummary: "POST /emit/" + mockName,
				ClosestMock:   mockName,
			},
		}
	}

	for i := 11; i >= 0; i-- {
		tc := fmt.Sprintf("test-%02d", i)
		store.SetUnmadeOutgoingCalls("set-0", tc, []TestFailure{
			makeRow("set-0", tc, fmt.Sprintf("mock-%02d-a", i)),
			makeRow("set-0", tc, fmt.Sprintf("mock-%02d-b", i)),
		})
	}

	got := store.GetUnmadeOutgoingCalls()
	if len(got) != 24 {
		t.Fatalf("retained unmade calls = %d, want 24", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].TestSetID > got[i].TestSetID ||
			(got[i-1].TestSetID == got[i].TestSetID && got[i-1].TestID > got[i].TestID) {
			t.Fatalf("unmade calls out of order at %d: %s/%s after %s/%s",
				i, got[i].TestSetID, got[i].TestID, got[i-1].TestSetID, got[i-1].TestID)
		}
	}

	firstKey := got[0].TestID
	store.SetUnmadeOutgoingCalls("set-0", firstKey, nil)
	afterClear := store.GetUnmadeOutgoingCalls()
	if len(afterClear) != 22 {
		t.Fatalf("expected clearing %s to leave 22 rows, got %d", firstKey, len(afterClear))
	}

	consumed := map[string]models.MockState{
		afterClear[0].MismatchReport.ClosestMock: {Name: afterClear[0].MismatchReport.ClosestMock},
	}
	store.PruneConsumedUnmadeOutgoingCalls("set-0", consumed)
	if len(store.GetUnmadeOutgoingCalls()) != 21 {
		t.Fatalf("expected prune to remove 1 row, got %d want 21", len(store.GetUnmadeOutgoingCalls()))
	}
}

// TestUnmadeCalls_AppendSetNilAppendGetNoPanic verifies the multi-attempt
// sequence AppendUnmadeOutgoingCalls -> SetUnmadeOutgoingCalls(nil) ->
// AppendUnmadeOutgoingCalls -> GetUnmadeOutgoingCalls never panics and returns
// exact deterministic rows.
func TestUnmadeCalls_AppendSetNilAppendGetNoPanic(t *testing.T) {
	store := NewTestFailureStore()
	rowA := TestFailure{
		TestSetID:     "set-0",
		TestID:        "test-1",
		FailureReason: unmadeCallReason,
		MismatchReport: &models.MockMismatchReport{
			Protocol:      "HTTP",
			ActualSummary: "POST /shared/a",
			ClosestMock:   "mock-shared-a",
		},
	}
	rowB := TestFailure{
		TestSetID:     "set-0",
		TestID:        "test-1",
		FailureReason: unmadeCallReason,
		MismatchReport: &models.MockMismatchReport{
			Protocol:      "HTTP",
			ActualSummary: "POST /shared/b",
			ClosestMock:   "mock-shared-b",
		},
	}

	store.AppendUnmadeOutgoingCalls("set-0", "test-1", []TestFailure{rowA})
	store.SetUnmadeOutgoingCalls("set-0", "test-1", nil)
	store.AppendUnmadeOutgoingCalls("set-0", "test-1", []TestFailure{rowA})

	got := store.GetUnmadeOutgoingCalls()
	if len(got) != 1 || got[0].MismatchReport.ClosestMock != "mock-shared-a" {
		t.Fatalf("after Append/Set(nil)/Append/Get got %+v, want [mock-shared-a]", got)
	}

	// Verify Set + Append + Prune + Get preserves non-consumed rows cleanly.
	store.SetUnmadeOutgoingCalls("set-0", "test-1", []TestFailure{rowA})
	store.AppendUnmadeOutgoingCalls("set-0", "test-1", []TestFailure{rowB})
	store.PruneConsumedUnmadeOutgoingCalls("set-0", map[string]models.MockState{
		"mock-shared-a": {Name: "mock-shared-a"},
	})
	got = store.GetUnmadeOutgoingCalls()
	if len(got) != 1 || got[0].MismatchReport.ClosestMock != "mock-shared-b" {
		t.Fatalf("after Set/Append/Prune/Get got %+v, want [mock-shared-b]", got)
	}
}

// TestPrintFailuresTableRowsReportsOmittedRequestDiffs verifies that when
// failed-test rows had their rendered requests elided by the console budget,
// PrintFailuresTableRows prints one summary line with the exact omitted count
// for the printed rows, and prints no such line when none of the printed rows
// were elided.
func TestPrintFailuresTableRowsReportsOmittedRequestDiffs(t *testing.T) {
	store := NewBoundedTestFailureStore(2, 1<<20)
	for i := 0; i < 5; i++ {
		store.AddUnmatchedCallForTest("test-set-0", fmt.Sprintf("test-%d", i), models.UnmatchedCall{
			Protocol:       "HTTP",
			ActualSummary:  fmt.Sprintf("POST /items/%d", i),
			ClosestMock:    fmt.Sprintf("mock-%d", i),
			ClosestMockReq: "POST /items\n\n{\"v\":1}",
			ReceivedReq:    "POST /items\n\n{\"v\":2}",
		})
	}
	if store.DroppedRenderedRequests() != 3 {
		t.Fatalf("DroppedRenderedRequests = %d, want 3", store.DroppedRenderedRequests())
	}

	allRows := store.GetFailures()
	var withOmitted bytes.Buffer
	store.PrintFailuresTableRows(&withOmitted, allRows)
	wantLine := "... (3 additional request diff(s) omitted due to in-memory console limit)"
	if !strings.Contains(withOmitted.String(), wantLine) {
		t.Fatalf("PrintFailuresTableRows missing %q:\n%s", wantLine, withOmitted.String())
	}

	// Printing only the first two non-elided rows must not claim omitted diffs.
	var withoutOmitted bytes.Buffer
	store.PrintFailuresTableRows(&withoutOmitted, allRows[:2])
	if strings.Contains(withoutOmitted.String(), "omitted due to in-memory console limit") {
		t.Fatalf("PrintFailuresTableRows printed omitted line for non-elided rows:\n%s", withoutOmitted.String())
	}
}

// TestUnmadeCalls_3000PassingTestsLateKafkaProduceNoFalseWarning verifies that
// 3,000 passing tests, each with one recorded Kafka Produce sent only after
// the test response (so all 3,000 mocks are pruned as consumed at end of set),
// emit ZERO warnings and ZERO console diff output.
func TestUnmadeCalls_3000PassingTestsLateKafkaProduceNoFalseWarning(t *testing.T) {
	store := NewTestFailureStore()
	passedIDs := make([]string, 0, 3000)
	consumed := make(map[string]models.MockState, 3000)
	for i := 0; i < 3000; i++ {
		tcID := fmt.Sprintf("test-%04d", i)
		mockName := fmt.Sprintf("mock-kafka-produce-%04d", i)
		passedIDs = append(passedIDs, tcID)
		consumed[mockName] = models.MockState{Name: mockName}
		store.SetUnmadeOutgoingCalls("test-set-0", tcID, []TestFailure{{
			TestSetID:     "test-set-0",
			TestID:        tcID,
			FailureReason: unmadeCallReason,
			MismatchReport: &models.MockMismatchReport{
				Protocol:      "KAFKA",
				ActualSummary: "Produce events",
				Destination:   "kafka.internal:9092",
				ClosestMock:   mockName,
			},
		}})
	}

	store.PruneConsumedUnmadeOutgoingCalls("test-set-0", consumed)
	if got := store.GetUnmadeOutgoingCalls(); len(got) != 0 {
		t.Fatalf("expected 0 unmade rows after pruning all 3000 consumed mocks, got %d", len(got))
	}

	core, logs := observer.New(zapcore.InfoLevel)
	var console bytes.Buffer
	r := &Replayer{
		logger:               zap.New(core),
		config:               &config.Config{},
		console:              &console,
		mockMismatchFailures: store,
		passedTCsBySetID:     map[string][]string{"test-set-0": passedIDs},
		failedTCsBySetID:     map[string][]string{},
	}
	r.emitRunMismatches(true, 0, false)

	if logs.Len() != 0 {
		t.Fatalf("passing run with 3000 late-consumed Kafka produces logged %d warning(s): %v", logs.Len(), logs.All())
	}
	if console.Len() != 0 {
		t.Fatalf("passing run with 3000 late-consumed Kafka produces printed console output:\n%s", console.String())
	}
}
