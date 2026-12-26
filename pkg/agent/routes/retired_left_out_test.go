package routes

import (
	"fmt"
	"strings"
	"testing"
	"time"

	syncmgr "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestHandleIncoming_SingleRetiredRecorderSummaryFormat(t *testing.T) {
	syncmgr.Get().SetWatermark(nil)
	core, logs := observer.New(zapcore.DebugLevel)
	tcs := make(chan *models.TestCase, 4)
	resp := openStreamLogged(t, tcs, zap.New(core))

	start := newStretch()
	if over, n := syncmgr.Get().WasMockOrphanedInWindow(start, start.Add(30*time.Second)); over {
		t.Fatalf("%d spans already cover test stretch", n)
	}
	src := syncmgr.OrphanSource{Protocol: "redis", Dest: "127.0.0.1:6379", Reason: "parser hung"}
	syncmgr.Get().RecordLabeledOrphanWindow(start, start.Add(2*time.Second), src)

	tcs <- httpCaseAt("tc-1", start.Add(100*time.Millisecond))
	tcs <- httpCaseAt("tc-2", start.Add(500*time.Millisecond))
	tcs <- httpCaseAt("clean", start.Add(20*time.Second))
	close(tcs)

	if got := streamedNames(t, resp); len(got) != 1 || got[0] != "clean" {
		t.Fatalf("streamed %v, want [clean]", got)
	}
	waitForSummary(t, logs)

	wantMsg := "agent: 2 tests were left out because the redis recorder for 127.0.0.1:6379 retired (parser hung)"
	said := logs.FilterMessage(wantMsg).All()
	if len(said) != 1 {
		t.Fatalf("got %d summary lines matching %q, want 1; all warns: %v", len(said), wantMsg, logs.FilterLevelExact(zapcore.WarnLevel).All())
	}
	e := said[0]
	if e.Level != zapcore.WarnLevel {
		t.Errorf("level=%v, want WARN", e.Level)
	}
	if strings.Contains(e.Message, "while traffic was active") {
		t.Errorf("summary must never claim 'while traffic was active': %q", e.Message)
	}
	f := e.ContextMap()
	if n, _ := f["test_cases_left_out"].(int64); n != 2 {
		t.Errorf("test_cases_left_out=%v, want 2", f["test_cases_left_out"])
	}
	if f["protocol"] != "redis" || f["destination"] != "127.0.0.1:6379" || f["reason"] != "parser hung" {
		t.Errorf("unexpected fields: %v", f)
	}
}

// TestHandleIncoming_RetiredRecorderSummaryNamesProtoDestReasonAndCountsOnce
// proves that:
//   - a test overlapping two retired recorders is counted ONCE;
//   - a test overlapping an unlabeled orphan span (capture hole / left-out
//     exchange) is NOT counted in the retired-recorder summary;
//   - a test already named as a stop cut is excluded from the retired-recorder
//     summary and named only by stopCutLeftOut.
func TestHandleIncoming_RetiredRecorderSummaryNamesProtoDestReasonAndCountsOnce(t *testing.T) {
	syncmgr.Get().SetWatermark(nil)
	core, logs := observer.New(zapcore.DebugLevel)
	tcs := make(chan *models.TestCase, 8)
	resp := openStreamLogged(t, tcs, zap.New(core))

	start := newStretch()
	if over, n := syncmgr.Get().WasMockOrphanedInWindow(start, start.Add(30*time.Second)); over {
		t.Fatalf("%d spans already cover test stretch", n)
	}

	http2Src := syncmgr.OrphanSource{Protocol: "http2", Dest: "127.0.0.1:50051", Reason: "parser hung"}
	redisSrc := syncmgr.OrphanSource{Protocol: "redis", Dest: "127.0.0.1:6379", Reason: "parser hung"}

	// Unlabeled capture hole: [start, start+500ms]
	syncmgr.Get().RecordOrphanWindow(start, start.Add(500*time.Millisecond))
	// Retired http2: [start+2s, start+6s]
	syncmgr.Get().RecordLabeledOrphanWindow(start.Add(2*time.Second), start.Add(6*time.Second), http2Src)
	// Retired redis overlapping http2: [start+4s, start+7s]
	syncmgr.Get().RecordLabeledOrphanWindow(start.Add(4*time.Second), start.Add(7*time.Second), redisSrc)
	// Stop cut also overlapping redis: [start+6.5s, start+7s]
	syncmgr.Get().RecordStopCutWindow(start.Add(6500*time.Millisecond), start.Add(7*time.Second))

	tcs <- httpCaseAt("hole-only", start.Add(100*time.Millisecond))
	tcs <- httpCaseAt("http2-only-1", start.Add(2500*time.Millisecond))
	tcs <- httpCaseAt("http2-only-2", start.Add(3000*time.Millisecond))
	tcs <- httpCaseAt("both-retired", start.Add(5000*time.Millisecond))
	tcs <- httpCaseAt("stop-cut-tc", start.Add(6600*time.Millisecond))
	tcs <- httpCaseAt("clean", start.Add(20*time.Second))
	close(tcs)

	if got := streamedNames(t, resp); len(got) != 1 || got[0] != "clean" {
		t.Fatalf("streamed %v, want [clean]", got)
	}
	waitForSummary(t, logs)

	// Stop-cut WARN names only stop-cut-tc.
	cutLogs := logs.FilterMessage(stopCutLeftOutMsg).All()
	if len(cutLogs) != 1 {
		t.Fatalf("got %d stop-cut WARNs, want 1", len(cutLogs))
	}
	if n, _ := cutLogs[0].ContextMap()["test_cases_left_out"].(int64); n != 1 {
		t.Fatalf("stop-cut count=%v, want 1", cutLogs[0].ContextMap()["test_cases_left_out"])
	}

	// Retired-recorder WARN counts the 3 retired tests once (excludes hole-only and stop-cut-tc).
	retLogs := logs.FilterMessageSnippet("left out because recorders retired").All()
	if len(retLogs) != 1 {
		t.Fatalf("got %d retired-recorder WARNs, want 1; all warns: %v", len(retLogs), logs.FilterLevelExact(zapcore.WarnLevel).All())
	}
	e := retLogs[0]
	if e.Level != zapcore.WarnLevel {
		t.Errorf("level=%v, want WARN", e.Level)
	}
	for _, wantSub := range []string{
		"3 tests were left out",
		"http2 recorder for 127.0.0.1:50051 (parser hung)",
		"redis recorder for 127.0.0.1:6379 (parser hung)",
	} {
		if !strings.Contains(e.Message, wantSub) {
			t.Errorf("summary %q missing %q", e.Message, wantSub)
		}
	}
	if strings.Contains(e.Message, "while traffic was active") {
		t.Errorf("summary must never claim 'while traffic was active': %q", e.Message)
	}
	f := e.ContextMap()
	if n, _ := f["test_cases_left_out"].(int64); n != 3 {
		t.Errorf("test_cases_left_out=%v, want 3", f["test_cases_left_out"])
	}
	if got := fmt.Sprint(f["test_cases"]); got != "[http2-only-1 http2-only-2 both-retired]" {
		t.Errorf("test_cases=%s, want [http2-only-1 http2-only-2 both-retired]", got)
	}
}

func TestHandleIncoming_NoRetiredSummaryForUnlabeledOrphanOrStopCut(t *testing.T) {
	syncmgr.Get().SetWatermark(nil)
	core, logs := observer.New(zapcore.DebugLevel)
	tcs := make(chan *models.TestCase, 4)
	resp := openStreamLogged(t, tcs, zap.New(core))

	start := newStretch()
	if over, n := syncmgr.Get().WasMockOrphanedInWindow(start, start.Add(30*time.Second)); over {
		t.Fatalf("%d spans already cover test stretch", n)
	}
	syncmgr.Get().RecordOrphanWindow(start, start.Add(time.Second))
	syncmgr.Get().RecordStopCutWindow(start.Add(2*time.Second), start.Add(3*time.Second))

	tcs <- httpCaseAt("over-hole", start.Add(100*time.Millisecond))
	tcs <- httpCaseAt("over-cut", start.Add(2100*time.Millisecond))
	tcs <- httpCaseAt("clean", start.Add(20*time.Second))
	close(tcs)

	if got := streamedNames(t, resp); len(got) != 1 || got[0] != "clean" {
		t.Fatalf("streamed %v, want [clean]", got)
	}
	waitForSummary(t, logs)

	if n := logs.FilterMessageSnippet("recorder for").Len(); n != 0 {
		t.Errorf("got %d retired-recorder lines for unlabeled/stop-cut spans, want 0", n)
	}
	if n := logs.FilterMessageSnippet("recorders retired").Len(); n != 0 {
		t.Errorf("got %d multi-retired-recorder lines for unlabeled/stop-cut spans, want 0", n)
	}
}
