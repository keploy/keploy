package record

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// watchThenFinal runs the watch over the reads in order: the base, then one
// per step, where a step is a test case's check (its name) or the final read
// (""). It returns whether the recording fails, whether it is incomplete, and
// its WARNs.
func watchThenFinal(t *testing.T, instr *countingInstr, steps ...string) (bool, bool, *observer.ObservedLogs) {
	t.Helper()
	origDelay := captureLossRetryDelay
	captureLossRetryDelay = time.Millisecond
	t.Cleanup(func() { captureLossRetryDelay = origDelay })
	core, logs := observer.New(zapcore.WarnLevel)
	w := watchCaptureLosses(context.Background(), zap.New(core), instr)
	for _, s := range steps {
		if s == "" {
			w.afterTestCases(context.Background())
			continue
		}
		w.afterTestCase(context.Background(), s)
	}
	fail, incomplete := w.finishRun("test-set-0", false, "")
	return fail, incomplete, logs
}

const afterLast = "after the last test case was recorded, and no test case holds"

// What the agent lost after the last test case was checked is charged to no
// test case: the final read says it at WARN, marks the recording incomplete,
// and standalone keploy record exits 0 (fail=false).
func TestARecordingThatLostACaptureAfterItsLastTestCaseWarnsAndExitsZero(t *testing.T) {

	// Nothing lost while the test cases ran; 2 after.
	failed, incomplete, logs := watchThenFinal(t, &countingInstr{answers: []models.CaptureLosses{pid(1), pid(1), pid(1), pid(3)}}, "test-1", "test-2", "")
	if failed || !incomplete || logs.FilterMessageSnippet(afterLast).Len() != 1 {
		t.Fatalf("failed=%v incomplete=%v, %d WARNs naming a loss after the last test case; want fail=false, incomplete=true, 1 WARN", failed, incomplete, logs.FilterMessageSnippet(afterLast).Len())
	}

	// A test case already charged with an earlier loss, and another after.
	failed, incomplete, logs = watchThenFinal(t, &countingInstr{answers: []models.CaptureLosses{pid(1), pid(1), pid(3), pid(5)}}, "test-1", "test-2", "")
	if failed || !incomplete || logs.FilterMessageSnippet("while these test cases were recorded").Len() != 1 || logs.FilterMessageSnippet(afterLast).Len() != 1 {
		t.Fatalf("failed=%v incomplete=%v; want test-2 tainted and the later loss said as no test case's", failed, incomplete)
	}

	// Nothing lost after the last test case: only the test cases' own.
	failed, incomplete, logs = watchThenFinal(t, &countingInstr{answers: []models.CaptureLosses{pid(1), pid(1), pid(3), pid(3)}}, "test-1", "test-2", "")
	if failed || !incomplete || logs.FilterMessageSnippet(afterLast).Len() != 0 {
		t.Fatalf("failed=%v incomplete=%v, %d WARNs naming a loss after the last test case; want none", failed, incomplete, logs.FilterMessageSnippet(afterLast).Len())
	}

	// A test case the drain saves after the final read is charged with what
	// it read: the final read's excess over it is no one's.
	failed, incomplete, logs = watchThenFinal(t, &countingInstr{answers: []models.CaptureLosses{pid(1), pid(1), pid(3), pid(3)}}, "test-1", "", "test-2")
	if failed || !incomplete || logs.FilterMessageSnippet(afterLast).Len() != 0 {
		t.Fatalf("failed=%v incomplete=%v, %d WARNs naming a loss after the last test case; want test-2's loss said only as test-2's", failed, incomplete, logs.FilterMessageSnippet(afterLast).Len())
	}

	// Nothing lost at all: the final read changes nothing.
	failed, incomplete, logs = watchThenFinal(t, &countingInstr{answers: []models.CaptureLosses{pid(1)}}, "test-1", "")
	if failed || incomplete || logs.Len() != 0 {
		t.Fatalf("failed=%v incomplete=%v, %d WARNs; want a clean recording", failed, incomplete, logs.Len())
	}
}

// A final read that fails (both initial read and retry) leaves what was lost
// after the last test case unknown: standalone keploy record logs one WARN,
// marks the recording incomplete, and exits 0.
func TestARecordingWhoseFinalCountCannotBeReadWarnsAndExitsZero(t *testing.T) {
	failed, incomplete, logs := watchThenFinal(t, &countingInstr{answers: []models.CaptureLosses{pid(1)}, errAt: map[int]error{3: errors.New("connection reset"), 4: errors.New("connection reset")}}, "test-1", "")
	if failed || !incomplete || logs.FilterMessageSnippet("after the last test case was recorded").Len() != 1 {
		t.Fatalf("failed=%v incomplete=%v; want fail=false, incomplete=true, 1 WARN for final read", failed, incomplete)
	}
}
