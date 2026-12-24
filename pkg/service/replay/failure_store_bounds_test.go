package replay

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestMismatchBuilderToFailureStoreMissStorm drives the real
// mismatch.Builder.WithRenderedRequests -> models.UnmatchedCall ->
// TestFailureStore.AddUnmatchedCallForTest path under a 10,000-miss storm with
// 64 KiB UTF-8 payloads, verifying rune-safe 4 KiB render caps, bounded entry
// and byte budgets, exact dropped counts, and rendered table omission footers.
func TestMismatchBuilderToFailureStoreMissStorm(t *testing.T) {
	store := NewTestFailureStore()
	const totalMisses = 10000

	// 64 KiB payloads containing multi-byte UTF-8 near the 4 KiB truncation boundary.
	mockBody := strings.Repeat("a", 4081) + strings.Repeat("🚀", 16000)
	liveBody := strings.Repeat("b", 4080) + strings.Repeat("日本語", 8000)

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

		if len(rep.ClosestMockReq) > mismatch.MaxRenderedRequestBytes || !utf8.ValidString(rep.ClosestMockReq) {
			t.Fatalf("miss %d: ClosestMockReq len=%d validUTF8=%v", i, len(rep.ClosestMockReq), utf8.ValidString(rep.ClosestMockReq))
		}
		if len(rep.ReceivedReq) > mismatch.MaxRenderedRequestBytes || !utf8.ValidString(rep.ReceivedReq) {
			t.Fatalf("miss %d: ReceivedReq len=%d validUTF8=%v", i, len(rep.ReceivedReq), utf8.ValidString(rep.ReceivedReq))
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
	dropped := store.DroppedUnmatchedCalls()

	if len(got) == 0 {
		t.Fatal("expected retained failures > 0")
	}
	if len(got) > defaultMaxFailureEntries {
		t.Fatalf("retained failures %d exceeds max entries %d", len(got), defaultMaxFailureEntries)
	}
	if store.FailureBytes() > defaultMaxFailureBytes {
		t.Fatalf("retained bytes %d exceeds byte budget %d", store.FailureBytes(), defaultMaxFailureBytes)
	}
	if len(got)+dropped != totalMisses {
		t.Fatalf("retained (%d) + dropped (%d) = %d, want %d", len(got), dropped, len(got)+dropped, totalMisses)
	}
	if store.DroppedFailures() != dropped {
		t.Fatalf("DroppedFailures() = %d, want %d", store.DroppedFailures(), dropped)
	}
	if dropped == 0 {
		t.Fatalf("expected non-zero dropped count under %d-miss storm", totalMisses)
	}

	wantFailureNote := fmt.Sprintf("(%d additional failure(s) omitted due to in-memory store limit)", dropped)
	var failuresBuf bytes.Buffer
	store.PrintFailuresTable(&failuresBuf)
	if !strings.Contains(failuresBuf.String(), wantFailureNote) {
		t.Fatalf("PrintFailuresTable missing omission note %q", wantFailureNote)
	}

	wantOutgoingNote := fmt.Sprintf("(%d additional unmatched outgoing call(s) omitted due to in-memory store limit)", dropped)
	var outgoingBuf bytes.Buffer
	store.PrintOutgoingDiffTable(&outgoingBuf, got)
	if !strings.Contains(outgoingBuf.String(), wantOutgoingNote) {
		t.Fatalf("PrintOutgoingDiffTable missing omission note %q", wantOutgoingNote)
	}
}

func TestFailureStoreByteAndEntryLimits(t *testing.T) {
	t.Run("entry_cap_on_mapping_failures", func(t *testing.T) {
		store := NewBoundedTestFailureStore(3, 1<<20, 10, 1<<20)
		for i := 0; i < 10; i++ {
			store.AddFailure("set-0", fmt.Sprintf("tc-%d", i), []string{"mock-a"}, []string{"mock-b"})
		}
		if got := len(store.GetFailures()); got != 3 {
			t.Fatalf("retained = %d, want 3", got)
		}
		if dropped := store.DroppedFailures(); dropped != 7 {
			t.Fatalf("DroppedFailures = %d, want 7", dropped)
		}
		var mapBuf bytes.Buffer
		store.PrintMappingDiffs(&mapBuf, store.GetFailures())
		want := "(7 additional mapping failure(s) omitted due to in-memory store limit)"
		if !strings.Contains(mapBuf.String(), want) {
			t.Fatalf("PrintMappingDiffs missing %q:\n%s", want, mapBuf.String())
		}
	})

	t.Run("byte_cap_drops_oversized_unmatched_calls", func(t *testing.T) {
		// Allow many entries, tiny byte budget so byte budget triggers first.
		store := NewBoundedTestFailureStore(1000, 4096, 10, 1<<20)
		big := strings.Repeat("Z", 1500)
		for i := 0; i < 20; i++ {
			store.AddUnmatchedCallForTest("set-0", fmt.Sprintf("tc-%d", i), models.UnmatchedCall{
				Protocol:       "HTTP",
				ActualSummary:  "POST /pay",
				ClosestMockReq: big,
				ReceivedReq:    big,
			})
		}
		retained := len(store.GetFailures())
		dropped := store.DroppedUnmatchedCalls()
		if retained+dropped != 20 {
			t.Fatalf("retained (%d) + dropped (%d) != 20", retained, dropped)
		}
		if store.FailureBytes() > 4096 {
			t.Fatalf("FailureBytes = %d, want <= 4096", store.FailureBytes())
		}
		if dropped == 0 {
			t.Fatal("expected byte cap to drop calls")
		}
	})
}

func TestUnmadeCallsBoundedAndDeterministic(t *testing.T) {
	store := NewBoundedTestFailureStore(100, 1<<20, 5, 1<<20)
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

	// Insert out of sorted order across 12 distinct (set, test) keys.
	for i := 11; i >= 0; i-- {
		tc := fmt.Sprintf("test-%02d", i)
		store.SetUnmadeOutgoingCalls("set-0", tc, []TestFailure{
			makeRow("set-0", tc, fmt.Sprintf("mock-%02d-a", i)),
			makeRow("set-0", tc, fmt.Sprintf("mock-%02d-b", i)),
		})
	}

	got := store.GetUnmadeOutgoingCalls()
	if len(got) != 5 {
		t.Fatalf("retained unmade calls = %d, want 5", len(got))
	}
	if dropped := store.DroppedUnmadeOutgoingCalls(); dropped != 19 {
		t.Fatalf("DroppedUnmadeOutgoingCalls = %d, want 19", dropped)
	}
	// Verify deterministic (TestSetID, TestID) ascending order.
	for i := 1; i < len(got); i++ {
		if got[i-1].TestSetID > got[i].TestSetID ||
			(got[i-1].TestSetID == got[i].TestSetID && got[i-1].TestID > got[i].TestID) {
			t.Fatalf("unmade calls out of order at %d: %s/%s after %s/%s",
				i, got[i].TestSetID, got[i].TestID, got[i-1].TestSetID, got[i-1].TestID)
		}
	}
	// Verify unmadeDroppedByKey did not grow unboundedly across overflow keys.
	store.mu.Lock()
	droppedKeysLen := len(store.unmadeDroppedByKey)
	store.mu.Unlock()
	if droppedKeysLen > 5 {
		t.Fatalf("unmadeDroppedByKey grew to %d keys, want <= 5", droppedKeysLen)
	}

	// Verify PrintOutgoingDiffTable reports the exact omitted unmade count.
	var buf bytes.Buffer
	store.PrintOutgoingDiffTable(&buf, got)
	want := "(19 additional unmade outgoing call(s) omitted due to in-memory store limit)"
	if !strings.Contains(buf.String(), want) {
		t.Fatalf("PrintOutgoingDiffTable missing %q:\n%s", want, buf.String())
	}

	// Clearing a retained key on retry reclaims its slots and its per-key dropped count.
	firstKey := got[0].TestID
	store.SetUnmadeOutgoingCalls("set-0", firstKey, nil)
	if len(store.GetUnmadeOutgoingCalls()) >= 5 {
		t.Fatalf("expected clearing %s to reduce retained count below 5", firstKey)
	}

	// Pruning a consumed mock reduces retained count while never losing dropped count.
	beforeDrop := store.DroppedUnmadeOutgoingCalls()
	remaining := store.GetUnmadeOutgoingCalls()
	if len(remaining) == 0 {
		t.Fatal("expected remaining unmade rows")
	}
	consumed := map[string]models.MockState{
		remaining[0].MismatchReport.ClosestMock: {Name: remaining[0].MismatchReport.ClosestMock},
	}
	store.PruneConsumedUnmadeOutgoingCalls("set-0", consumed)
	if len(store.GetUnmadeOutgoingCalls()) != len(remaining)-1 {
		t.Fatalf("expected prune to remove 1 row, got %d want %d", len(store.GetUnmadeOutgoingCalls()), len(remaining)-1)
	}
	if store.DroppedUnmadeOutgoingCalls() != beforeDrop {
		t.Fatalf("prune altered dropped count: got %d want %d", store.DroppedUnmadeOutgoingCalls(), beforeDrop)
	}
}

// TestEmitRunMismatchesPrintsDroppedMappingFooterWhenUnmatchedSaturated
// verifies that when unmatched calls saturate tfs.failures so all subsequent
// mapping failures are dropped (leaving mappingOnly empty while
// DroppedMappingCount() > 0), emitRunMismatches still invokes PrintMappingDiffs
// and prints the mapping omission footer unless --disable-mapping is set.
func TestEmitRunMismatchesPrintsDroppedMappingFooterWhenUnmatchedSaturated(t *testing.T) {
	t.Run("emits_mapping_omission_footer", func(t *testing.T) {
		store := NewBoundedTestFailureStore(2, 1<<20, 10, 1<<20)
		for i := 0; i < 2; i++ {
			store.AddUnmatchedCallForTest("set-0", fmt.Sprintf("test-%d", i), models.UnmatchedCall{
				Protocol:      "HTTP",
				ActualSummary: fmt.Sprintf("GET /item/%d", i),
				MatchPhase:    models.MatchPhaseBody,
			})
		}
		for i := 0; i < 3; i++ {
			store.AddFailure("set-0", fmt.Sprintf("map-test-%d", i), []string{"mock-a"}, []string{"mock-b"})
		}
		if got := store.DroppedMappingCount(); got != 3 {
			t.Fatalf("DroppedMappingCount = %d, want 3", got)
		}

		var console bytes.Buffer
		r := &Replayer{
			logger:               zap.NewNop(),
			config:               &config.Config{},
			console:              &console,
			mockMismatchFailures: store,
			passedTCsBySetID:     map[string][]string{"set-0": {"test-0", "test-1"}},
			failedTCsBySetID:     map[string][]string{},
		}
		r.emitRunMismatches(true, 0)

		out := console.String()
		want := "(3 additional mapping failure(s) omitted due to in-memory store limit)"
		if !strings.Contains(out, "MOCK MAPPING DIFFS") || !strings.Contains(out, want) {
			t.Fatalf("expected MOCK MAPPING DIFFS omission footer %q in console output, got:\n%s", want, out)
		}
	})

	t.Run("suppressed_when_disable_mapping", func(t *testing.T) {
		store := NewBoundedTestFailureStore(1, 1<<20, 10, 1<<20)
		store.AddUnmatchedCallForTest("set-0", "test-0", models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "GET /item/0",
			MatchPhase:    models.MatchPhaseBody,
		})
		store.AddFailure("set-0", "map-test-0", []string{"mock-a"}, []string{"mock-b"})

		var console bytes.Buffer
		r := &Replayer{
			logger:               zap.NewNop(),
			config:               &config.Config{DisableMapping: true},
			console:              &console,
			mockMismatchFailures: store,
			passedTCsBySetID:     map[string][]string{"set-0": {"test-0"}},
			failedTCsBySetID:     map[string][]string{},
		}
		r.emitRunMismatches(true, 0)

		if strings.Contains(console.String(), "MOCK MAPPING DIFFS") {
			t.Fatalf("expected MOCK MAPPING DIFFS suppressed under DisableMapping, got:\n%s", console.String())
		}
	})
}

// TestAddUnmatchedCallForTestZeroAllocWhenSaturated verifies that once
// TestFailureStore reaches its entry or byte limit, AddUnmatchedCallForTest
// increments DroppedUnmatchedCalls without allocating MockMismatchReport or
// cloning slices.
func TestAddUnmatchedCallForTestZeroAllocWhenSaturated(t *testing.T) {
	sampleCall := models.UnmatchedCall{
		Protocol:       "HTTP",
		ActualSummary:  "POST /orders",
		ClosestMockReq: strings.Repeat("a", 4096),
		ReceivedReq:    strings.Repeat("b", 4096),
		BoundIn:        []string{"test-1", "test-2"},
		BackgroundBound: []models.BackgroundBinding{{
			Recording: "mock-1",
			Place:     "header",
			Variable:  "token",
		}},
		Repeat: &models.RepeatNote{Mock: "mock-1", Test: "test-0"},
	}

	t.Run("entry_cap_saturated", func(t *testing.T) {
		store := NewBoundedTestFailureStore(2, 1<<20, 10, 1<<20)
		store.AddUnmatchedCallForTest("set-0", "test-1", sampleCall)
		store.AddUnmatchedCallForTest("set-0", "test-2", sampleCall)

		allocs := testing.AllocsPerRun(20, func() {
			store.AddUnmatchedCallForTest("set-0", "test-overflow", sampleCall)
		})
		if allocs != 0 {
			t.Fatalf("entry-saturated AddUnmatchedCallForTest allocated %.1f allocs/op, want 0", allocs)
		}
		if store.DroppedUnmatchedCalls() == 0 {
			t.Fatal("expected DroppedUnmatchedCalls > 0")
		}
	})

	t.Run("byte_cap_saturated", func(t *testing.T) {
		// Allow 1000 entries, byte budget allows only 1 sampleCall (~8.5 KiB).
		store := NewBoundedTestFailureStore(1000, 10000, 10, 1<<20)
		store.AddUnmatchedCallForTest("set-0", "test-1", sampleCall)
		if len(store.GetFailures()) != 1 {
			t.Fatalf("expected 1 retained failure, got %d", len(store.GetFailures()))
		}

		allocs := testing.AllocsPerRun(20, func() {
			store.AddUnmatchedCallForTest("set-0", "test-overflow", sampleCall)
		})
		if allocs != 0 {
			t.Fatalf("byte-saturated AddUnmatchedCallForTest allocated %.1f allocs/op, want 0", allocs)
		}
		if store.DroppedUnmatchedCalls() == 0 {
			t.Fatal("expected DroppedUnmatchedCalls > 0")
		}
	})
}
