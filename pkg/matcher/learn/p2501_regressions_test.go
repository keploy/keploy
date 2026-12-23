package learn

import (
	"testing"
	"time"
)

func TestInConstantOffsetClockSpan_ChecksFromTestBeginAndSinceBegin(t *testing.T) {
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	w := &Window{
		Rec: Span{From: base.Add(40 * time.Millisecond), To: base.Add(60 * time.Millisecond), TestFrom: base, Began: base},
		F:   Span{From: base.Add(FullRoundLead + 40*time.Millisecond), To: base.Add(FullRoundLead + 60*time.Millisecond), TestFrom: base.Add(FullRoundLead), Began: base.Add(FullRoundLead)},
	}
	// Timestamp stamped at test begin (before the narrow call span Rec.From..Rec.To).
	recTS := base.Add(5 * time.Millisecond).Format(time.RFC3339Nano)
	liveTS := base.Add(FullRoundLead + 5*time.Millisecond).Format(time.RFC3339Nano)
	if !inConstantOffsetClockSpan(recTS, liveTS, true, 0, len(recTS), w) {
		t.Fatalf("expected timestamp stamped at test begin to match constant-offset clock span via fromTestBegin()")
	}
}

func TestDecide_EchoClockAllowsExactTypedClockEchoOnlyWhenCapEnabled(t *testing.T) {
	ms := time.Millisecond
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	recT := base.Add(5 * ms)
	liveT := base.Add(FullRoundLead + 5*ms)
	reqPath := "body.cmd.update.$set.lastChecked.$date.$numberLong"
	respPath := "body.value.lastChecked.$date.$numberLong"

	makeInput := func(echoCap bool) Input {
		recLeaf := InstantLeaf(reqPath, "body.cmd.update.$set.lastChecked", recT, ms)
		liveLeaf := InstantLeaf(reqPath, "body.cmd.update.$set.lastChecked", liveT, ms)
		respLeaf := InstantLeaf(respPath, "body.value.lastChecked", recT, ms)
		return Input{
			Drifts: clockedDrifts(),
			Drift:  []string{reqPath},
			Test:   "test-1",
			Mock:   "mock-find-and-modify",
			At:     base.Add(20 * ms),
			Rec:    Shape{Leaves: map[string]Leaf{reqPath: recLeaf}},
			Live:   Shape{Leaves: map[string]Leaf{reqPath: liveLeaf}},
			Resp:   []Leaf{respLeaf},
			Window: (&Window{
				Rec: Span{From: base, To: base.Add(20 * ms)},
				F:   Span{From: base.Add(FullRoundLead), To: base.Add(FullRoundLead + 20*ms)},
			}).ComparesOffsets(),
			Caps: Caps{BindAtWord: true, AnswerAtWord: true, FViewStated: true, ClaimByForm: true, EchoClock: echoCap},
		}
	}

	dsOff := Decide(makeInput(false))
	if len(dsOff) != 1 || dsOff[0].Outcome != OutcomeRefused {
		t.Fatalf("EchoClock=false: got %+v, want single OutcomeRefused", dsOff)
	}

	dsOn := Decide(makeInput(true))
	if len(dsOn) != 1 || dsOn[0].Outcome != OutcomeClock || dsOn[0].Clock == nil || len(dsOn[0].Echo) != 1 {
		t.Fatalf("EchoClock=true: got %+v, want single OutcomeClock with Clock and 1 Echo", dsOn)
	}
	if dsOn[0].Echo[0].Place.String() != respPath {
		t.Fatalf("Echo[0] = %q, want %q", dsOn[0].Echo[0].Place.String(), respPath)
	}
}

func TestSameWords_IgnoresRequestFieldsWhenAnswerApart(t *testing.T) {
	dc := NewDriftCache()
	rec := "alpha-123\nrow-777"
	live := "beta-456\nrow-777"
	reqPath := postgresV3Query + "binds.0"
	respPath := postgresV3Query + "response.rows.0"
	liveRaw := &Raw{
		mock:  "mock-pg-1",
		rRead: true,
		rText: live,
		rFields: []rawField{
			{start: 0, end: 8, path: reqPath},
			{start: 9, end: 16, path: respPath},
		},
	}
	x := Raw{
		mock:   "mock-pg-1",
		served: true,
		rRead:  true,
		rText:  rec,
		rFields: []rawField{
			{start: 0, end: 9, path: reqPath},
			{start: 10, end: 17, path: respPath},
		},
		live: liveRaw,
	}
	if !answerApart(x.payload().fields) {
		t.Fatalf("test fixture must trigger answerApart (reqPath=%q respPath=%q)", reqPath, respPath)
	}
	words := []map[string]bool{{"row": true, "777": true, "alpha": true}}
	got := dc.sameWords(x, words)
	if !got[0]["row"] || !got[0]["777"] {
		t.Fatalf("expected unchanged answer words to remain in sameWords, got %+v", got[0])
	}
	if got[0]["alpha"] {
		t.Fatalf("expected request-only word not to appear in answer-only sameWords, got %+v", got[0])
	}
}
