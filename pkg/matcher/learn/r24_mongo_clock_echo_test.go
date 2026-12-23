package learn

import (
	"strings"
	"testing"
	"time"
)

// TestR24_Decide_ExactTypedClockEchoMapsMongoRespPathViaPlaceOf verifies that
// exactTypedClockEcho resolves protocol-raw response leaf paths (such as Mongo
// findAndModify's "resp.0.0.value._updated_at.$date.$numberLong") through
// Input.PlaceOf instead of parsing the raw path directly with variables.Parse.
func TestR24_Decide_ExactTypedClockEchoMapsMongoRespPathViaPlaceOf(t *testing.T) {
	ms := time.Millisecond
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	recT := base.Add(5 * ms)
	liveT := base.Add(FullRoundLead + 5*ms)
	reqPath := "req.0.update.$set._updated_at.$date.$numberLong"
	rawRespPath := "resp.0.0.value._updated_at.$date.$numberLong"
	wantRespPlace := "body.value._updated_at.$date.$numberLong"

	placeOf := func(l Leaf, answer bool) (string, bool) {
		if answer {
			if rest, ok := strings.CutPrefix(l.Path, "resp.0.0."); ok {
				return "body." + rest, true
			}
			return "", false
		}
		if rest, ok := strings.CutPrefix(l.Path, "req.0."); ok {
			return "body." + rest, true
		}
		return "", false
	}

	recLeaf := InstantLeaf(reqPath, reqPath, recT, ms)
	liveLeaf := InstantLeaf(reqPath, reqPath, liveT, ms)
	respLeaf := InstantLeaf(rawRespPath, rawRespPath, recT, ms)

	ds := Decide(Input{
		Drifts:  clockedDrifts(),
		Drift:   []string{reqPath},
		Test:    "test-1",
		Mock:    "mock-find-and-modify",
		At:      base.Add(20 * ms),
		Rec:     Shape{Leaves: map[string]Leaf{reqPath: recLeaf}},
		Live:    Shape{Leaves: map[string]Leaf{reqPath: liveLeaf}},
		Resp:    []Leaf{respLeaf},
		PlaceOf: placeOf,
		Window: (&Window{
			Rec: Span{From: base, To: base.Add(20 * ms)},
			F:   Span{From: base.Add(FullRoundLead), To: base.Add(FullRoundLead + 20*ms)},
		}).ComparesOffsets(),
		Caps: Caps{BindAtWord: true, AnswerAtWord: true, FViewStated: true, ClaimByForm: true, EchoClock: true},
	})

	if len(ds) != 1 {
		t.Fatalf("got %d decisions (%+v), want 1", len(ds), ds)
	}
	if ds[0].Outcome != OutcomeClock || ds[0].Clock == nil || len(ds[0].Echo) != 1 {
		t.Fatalf("got %+v, want OutcomeClock with Clock and 1 Echo", ds[0])
	}
	if got := ds[0].Echo[0].Place.String(); got != wantRespPlace {
		t.Fatalf("Echo[0].Place = %q, want %q", got, wantRespPlace)
	}
}
