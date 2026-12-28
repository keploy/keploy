package replay

import (
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"go.keploy.io/server/v3/config"
	httpMatcher "go.keploy.io/server/v3/pkg/matcher/http"
	"go.keploy.io/server/v3/pkg/models"
)

// additiveResult is the shape the auto-pass exists for: only new response
// fields, graded Low by AssessJSON.
func additiveResult() *models.Result {
	return &models.Result{
		FailureInfo: models.FailureInfo{
			Category:   []models.FailureCategory{models.SchemaAdded},
			Risk:       models.Low,
			Assessment: &models.FailureAssessment{Risk: models.Low},
		},
	}
}

// On a NEWER build a backward-compatible addition is a real API evolution and
// is waved through — today's behaviour, unchanged.
func TestAdditiveAutoPassStillAppliesWhenBuildsMayDiffer(t *testing.T) {
	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}}
	if !qualifiesForHTTPResponseSchemaAdditionPass(additiveResult()) {
		t.Fatal("fixture must qualify for the additive pass, else this test proves nothing")
	}
	if got := r.autoPassHTTPResponseSchemaAddition(&models.TestCase{Name: "t"}, &models.HTTPResp{}, "set", nil, additiveResult()); !got {
		t.Fatal("a newer build that added a response field must still auto-pass")
	}
}

// Auto-replay replays the binary it just recorded, so the app CANNOT have
// gained a response field. An addition is nondeterminism and must reach the
// caller as a failure to be graded, not be auto-passed.
func TestAdditiveAutoPassDisabledDuringAutoReplay(t *testing.T) {
	cfg := &config.Config{}
	cfg.Test.AutoReplay = true
	r := &Replayer{logger: zap.NewNop(), config: cfg}
	if got := r.autoPassHTTPResponseSchemaAddition(&models.TestCase{Name: "t"}, &models.HTTPResp{}, "set", nil, additiveResult()); got {
		t.Fatal("auto-replay must NOT auto-pass an additive schema change — it replays the binary it just recorded")
	}
}

// additiveTestCase / additiveActual are a genuinely additive HTTP diff: same
// status, same existing field, one NEW response field. Driven through the real
// matcher so the Result the gate reads is produced rather than hand-built.
func additiveTestCase() *models.TestCase {
	return &models.TestCase{
		Name: "additive-tc",
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body:       `{"id":1}`,
		},
	}
}

func additiveActual() *models.HTTPResp {
	return &models.HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "application/json"},
		Body:       `{"id":1,"newField":"x"}`,
	}
}

// compareHTTPRespForReplay calls the auto-pass helper TWICE when
// emitFailureLogs is true — once on a quiet pre-match, once on the real one.
// Under auto-replay the pre-match call can never succeed, so it is skipped
// outright; this pins that the skip is logged once per test case, not twice.
// Both directions of the verdict are asserted at this level too, because the
// helper-level tests cannot see the emitFailureLogs=true path at all.
func TestCompareHTTPRespForReplay_AutoReplayLogsSkipOnce(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)

	cfg := &config.Config{}
	cfg.Test.AutoReplay = true
	r := &Replayer{logger: zap.New(core), config: cfg}

	pass, result := r.compareHTTPRespForReplay(additiveTestCase(), additiveActual(), "set", true)
	if pass {
		t.Fatal("auto-replay must not auto-pass an additive response-schema change")
	}
	if !qualifiesForHTTPResponseSchemaAdditionPass(result) {
		t.Fatalf("fixture must be an additive Low-risk diff, else this test proves nothing: risk=%v categories=%v", result.FailureInfo.Risk, result.FailureInfo.Category)
	}

	const msg = "skipping additive response-schema auto-pass during auto-replay"
	if got := logs.FilterMessage(msg).Len(); got != 1 {
		t.Fatalf("skip must be logged exactly once per test case, got %d", got)
	}
}

// The same path with AutoReplay off still auto-passes — the emitFailureLogs=true
// branch is the one real replays take, and this change must not touch it.
func TestCompareHTTPRespForReplay_AdditivePassesWhenNotAutoReplay(t *testing.T) {
	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}}

	pass, _ := r.compareHTTPRespForReplay(additiveTestCase(), additiveActual(), "set", true)
	if !pass {
		t.Fatal("a non-auto-replay run must still auto-pass a purely additive response-schema change")
	}
}

// THE ADDITIVE AUTO-PASS PASSES ONLY A RESPONSE THAT CONTAINS THE RECORDING,
// ELEMENT BY ELEMENT. It trusted a grade built from path maps that fold an
// array's elements into one path where the last element's value wins, so a
// price changed in an earlier element beside an added field passed, with or
// without ignoreOrdering. Each recorded element must pair with a distinct
// element of the answer that contains it: by index, or, under ignoreOrdering,
// by a matching of the elements, so a reordered array that only gained
// fields still passes.
func TestCompareHTTPRespForReplay_AnArrayChangeBesideAnAddedFieldIsNotAutoPassed(t *testing.T) {
	const twoItems = `{"items":[{"price":10,"n":"a"},{"price":20,"n":"b"}]}`
	for _, c := range []struct {
		name           string
		recorded, act  string
		ignoreOrdering bool
		pass           bool
	}{
		{"an earlier element's price changed, a field added", twoItems, `{"items":[{"price":99,"n":"a","x":1},{"price":20,"n":"b","x":1}]}`, false, false},
		{"the same under ignoreOrdering", twoItems, `{"items":[{"price":99,"n":"a","x":1},{"price":20,"n":"b","x":1}]}`, true, false},
		{"the last element's price changed, a field added", twoItems, `{"items":[{"price":10,"n":"a","x":1},{"price":99,"n":"b","x":1}]}`, false, false},
		{"an element dropped, a field added", twoItems, `{"items":[{"price":10,"n":"a"}],"x":1}`, true, false},
		{"a field added to every element", twoItems, `{"items":[{"price":10,"n":"a","x":1},{"price":20,"n":"b","x":1}]}`, false, true},
		{"a field added to every element, reordered, under ignoreOrdering", twoItems, `{"items":[{"price":20,"n":"b","x":1},{"price":10,"n":"a","x":1}]}`, true, true},
		{"the same without ignoreOrdering", twoItems, `{"items":[{"price":20,"n":"b","x":1},{"price":10,"n":"a","x":1}]}`, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Test.IgnoreOrdering = c.ignoreOrdering
			r := &Replayer{logger: zap.NewNop(), config: cfg}
			tc := &models.TestCase{Name: "t", HTTPResp: models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: c.recorded}}
			for _, emit := range []bool{false, true} {
				act := &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: c.act}
				if pass, _ := r.compareHTTPRespForReplay(tc, act, "set", emit); pass != c.pass {
					t.Errorf("emitFailureLogs=%v: pass=%v, want %v", emit, pass, c.pass)
				}
			}
		})
	}
}

// A protobuf response that only gained a field auto-passes as a JSON one does,
// and still says which field; one that also changed a value does not.
func TestAdditiveAutoPassOfAProtobufResponse(t *testing.T) {
	answer := func(body string) models.HTTPResp {
		return models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/x-protobuf"}, Body: body}
	}
	core, logs := observer.New(zapcore.InfoLevel)
	r := &Replayer{logger: zap.New(core), config: &config.Config{}}
	for live, want := range map[string]bool{"\x08\x01\x10\x02": true, "\x08\x03\x10\x02": false} {
		tc, actual := &models.TestCase{Name: "t", HTTPResp: answer("\x08\x01")}, answer(live)
		pass, result := httpMatcher.Match(tc, &actual, nil, false, true, zap.NewNop(), false)
		if pass {
			t.Fatalf("%q: compareAll passed a changed body, so this proves nothing", live)
		}
		if got := r.autoPassHTTPResponseSchemaAddition(tc, &actual, "set", nil, result); got != want {
			t.Errorf("%q: auto-passed %v, want %v", live, got, want)
		}
		if d := result.BodyResult[0].FieldDiff; d == nil || len(d.Added) != 1 || d.Added[0] != "2" {
			t.Errorf("%q: difference %+v, want field 2 added", live, d)
		}
	}
	said := logs.FilterMessageSnippet("Additive response").All()
	if len(said) != 1 || said[0].ContextMap()["added_fields"] == nil || said[0].ContextMap()["assessment_error"] != nil {
		t.Errorf("the pass said %v, want the added field and no error", said)
	}
}

// A pass prints no diff, so the replayer says a protobuf difference itself.
func TestAPassingTestSaysItsProtobufDifference(t *testing.T) {
	answer := func(body string) models.HTTPResp {
		return models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/x-protobuf"}, Body: body}
	}
	core, logs := observer.New(zapcore.WarnLevel)
	r := &Replayer{logger: zap.New(core), config: &config.Config{}}
	actual := answer("\x08\x02")
	pass, _ := r.compareHTTPRespForReplay(&models.TestCase{Name: "t", HTTPResp: answer("\x08\x01")}, &actual, "set", true)
	if said := logs.FilterMessageSnippet("protobuf response").Len(); !pass || said != 1 {
		t.Errorf("passed %v and said the difference %d times, want once", pass, said)
	}
}

// Every result built from a comparison, and from no answer or half of one,
// carries its protobuf bodies as text: the report cannot show the bytes.
func TestResultsCarryTheirProtobufBodiesAsText(t *testing.T) {
	header := map[string]string{"Content-Type": "application/x-protobuf"}
	answer := func(status int, body string) *models.HTTPResp {
		return &models.HTTPResp{StatusCode: status, Header: header, Body: body}
	}
	tc := &models.TestCase{Kind: models.HTTP, Name: "t", HTTPResp: *answer(200, "\x08\xc8\x01"),
		HTTPReq: models.HTTPReq{Header: header, BodyRaw: []byte("\x08\xc9\x01"), BodyUndecoded: true}}
	whole := models.ProtobufText{Request: "1: 201", Expected: "1: 200", Actual: "1: 202"}
	for _, compareAll := range []bool{false, true} {
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{Test: config.Test{CompareAll: compareAll}}}
		_, plain := r.compareHTTPResp(tc, answer(200, "\x08\xca\x01"), "set", false)
		_, forReplay := r.compareHTTPRespForReplay(tc, answer(200, "\x08\xca\x01"), "set", true)
		noAnswer := r.CreateFailedTestResult(tc, "set", time.Now(), errors.New("no answer"))
		// The answer began, and stopped before a whole body came.
		started, _ := r.startFailedRow(nil, tc, tc, answer(500, "\x08\xca"), "set", time.Now())
		if started == nil {
			t.Fatal("a 500 for the recorded 200 made no failed row")
		}
		for name, c := range map[string]struct {
			got  *models.ProtobufText
			want models.ProtobufText
		}{
			"compareHTTPResp":          {plain.ProtobufText, whole},
			"compareHTTPRespForReplay": {forReplay.ProtobufText, whole},
			"no answer":                {noAnswer.Result.ProtobufText, models.ProtobufText{Request: "1: 201", Expected: "1: 200"}},
			"half an answer":           {started.Result.ProtobufText, models.ProtobufText{Request: "1: 201", Expected: "1: 200"}},
		} {
			if c.got == nil || *c.got != c.want {
				t.Errorf("%s, compareAll %v: %+v, want %+v", name, compareAll, c.got, c.want)
			}
		}
	}
}
