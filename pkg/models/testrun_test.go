package models

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// What keploy cannot capture at all is written as cannot_capture in a test's
// failure info, in YAML and JSON: not_judged would read as the test's whole
// not-judged state (NotJudged), which covers more than this one reason.
func TestCannotCaptureIsWrittenAsCannotCapture(t *testing.T) {
	fi := FailureInfo{CannotCapture: CaptureLosses{{Kind: CaptureLossUnixSocket, Count: 1, What: "/run/app/db.sock"}}}
	y, err := yaml.Marshal(fi)
	if err != nil {
		t.Fatal(err)
	}
	j, err := json.Marshal(fi)
	if err != nil {
		t.Fatal(err)
	}
	for format, b := range map[string]string{"yaml": string(y), "json": string(j)} {
		if !strings.Contains(b, "cannot_capture") || strings.Contains(b, "not_judged") {
			t.Fatalf("%s: %s, want the losses under cannot_capture", format, b)
		}
	}
	var back FailureInfo
	if err := yaml.Unmarshal(y, &back); err != nil || len(back.CannotCapture) != 1 || back.CannotCapture[0].What != "/run/app/db.sock" {
		t.Fatalf("read back: %+v, %v", back, err)
	}
}

// MappingStale is a demoted wrong answer's reason for having no verdict: it
// counts on an OBSOLETE row only. A row a before-test-result hook relabelled
// since (PASSED, FAILED) says its own verdict, and nothing marks it not judged.
func TestMappingStaleCountsOnAnObsoleteRowOnly(t *testing.T) {
	stale := FailureInfo{MappingStale: "not judged: stale mapping"}
	if why := (TestResult{Status: TestStatusObsolete, FailureInfo: stale}).VerdictUnknown(); len(why) != 1 {
		t.Fatalf("an OBSOLETE row with MappingStale: VerdictUnknown %v, want its reason", why)
	}
	for _, st := range []TestStatus{TestStatusPassed, TestStatusFailed} {
		if why := (TestResult{Status: st, FailureInfo: stale}).VerdictUnknown(); len(why) != 0 {
			t.Fatalf("a %s row left with MappingStale: VerdictUnknown %v, want none", st, why)
		}
	}
	unread := FailureInfo{MappingStale: "not judged: stale mapping", TestMocksUnread: true}
	if why := (TestResult{Status: TestStatusPassed, FailureInfo: unread}).VerdictUnknown(); len(why) != 1 {
		t.Fatalf("a PASSED row with another reason too: VerdictUnknown %v, want that reason only", why)
	}
}

// A ConcurrentNote's Clone shares no list with it: the replay fills a copy
// of a parser's note, and the parser's is left as it was.
func TestConcurrentNoteCloneSharesNothing(t *testing.T) {
	n := &ConcurrentNote{With: []string{"a"}, MayBe: []string{"b"}, Class: []string{"c"}, Places: []string{"bind.$1"}, Unkept: 1, Case: ConcurrentCaseNotOwn}
	c := n.Clone()
	if !reflect.DeepEqual(c, n) {
		t.Fatalf("clone %+v of %+v", c, n)
	}
	c.With[0], c.MayBe[0], c.Class[0], c.Places[0] = "x", "x", "x", "x"
	if n.With[0] != "a" || n.MayBe[0] != "b" || n.Class[0] != "c" || n.Places[0] != "bind.$1" {
		t.Fatalf("the clone shares a list: %+v", n)
	}
	if (*ConcurrentNote)(nil).Clone() != nil {
		t.Fatal("a nil note clones to one")
	}
}

// A test whose learning record's full round did not keep (its agent did not
// say it read the test case's request) has no verdict, saying why, unless it
// failed: what was not kept can only add to why it failed.
func TestALearningNotKeptLeavesATestWithNoVerdict(t *testing.T) {
	why := "keploy did not keep what its agent learned on the mocks this test consumed (mock-1 body.at (noise))"
	fi := FailureInfo{LearningNotKept: why}
	if got := fi.NotJudged(); len(got) != 1 || got[0] != why {
		t.Fatalf("NotJudged %v; want the reason", got)
	}
	if got := (TestResult{Status: TestStatusPassed, FailureInfo: fi}).VerdictUnknown(); len(got) != 1 || got[0] != why {
		t.Fatalf("a passed row: VerdictUnknown %v; want the reason", got)
	}
	if got := (TestResult{Status: TestStatusFailed, FailureInfo: fi}).VerdictUnknown(); got != nil {
		t.Fatalf("a failed row: VerdictUnknown %v; want none", got)
	}
	if got := (FailureInfo{}).NotJudged(); got != nil {
		t.Fatalf("no reason: NotJudged %v", got)
	}
}

// FieldReasonShapes keeps, once each, the reasons a reason may name: those
// whose field is its own shape (FieldShape). One whose field may name a
// value (an object key the app sent) is left out, as its why may quote that
// field; so are an empty field or why. A miss's field_reasons are written
// in YAML and JSON as field and why, and a miss without any writes none.
// A Postgres call's reason survives FieldReasonShapes: its field is an SQL
// place name (bind.$N, literal.N), a position keploy counts, which is its own
// shape; a key of that look anywhere else may be a value and is still left
// out.
func TestFieldReasonShapesKeepSQLPlaces(t *testing.T) {
	bind := "bind.$1 was learned as clock, a read of the application's clock, and the call sends no value there: it changed"
	lit := "literal.2 was learned as clock, a read of the application's clock, and the call's SQL text carries no value there: it changed"
	got := FieldReasonShapes([]FieldReason{
		{Field: "bind.$1", Why: bind},
		{Field: "literal.2", Why: lit},
		{Field: "body.bind.$1", Why: "body.bind.$1 was learned as a read of the application's clock"},
		{Field: "bind.$123456", Why: "bind.$123456 was learned as a read of the application's clock"},
		{Field: "bind.$1", Why: bind},
	})
	want := []FieldReason{{Field: "bind.$1", Why: bind}, {Field: "literal.2", Why: lit}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FieldReasonShapes = %+v; want %+v", got, want)
	}
}

func TestFieldReasonShapesKeepOnlyFieldsThatNameNoValue(t *testing.T) {
	why := "body.since was learned as a read of the application's clock: it changed"
	got := FieldReasonShapes([]FieldReason{
		{Field: "body.since", Why: why},
		{Field: "body.users.kqzx9w.since", Why: "body.users.kqzx9w.since was learned as a read of the application's clock"},
		{Field: "body.users.{}.since", Why: "body.users.{}.since was learned as a read of the application's clock"},
		{Field: "body.since", Why: why},
		{Field: "", Why: why},
		{Field: "body.until"},
	})
	want := []FieldReason{{Field: "body.since", Why: why}, {Field: "body.users.{}.since", Why: "body.users.{}.since was learned as a read of the application's clock"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FieldReasonShapes = %+v; want %+v", got, want)
	}
	if FieldReasonShapes(nil) != nil {
		t.Fatal("no reasons gave some")
	}

	miss := UnmatchedCall{Protocol: "HTTP", FieldReasons: []FieldReason{{Field: "body.since", Why: why}}}
	y, err := yaml.Marshal(miss)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(y), "field_reasons:\n") || !strings.Contains(string(y), "- field: body.since\n") || !strings.Contains(string(y), "  why: ") {
		t.Fatalf("the YAML miss is\n%s", y)
	}
	j, err := json.Marshal(miss)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(j), `"field_reasons":[{"field":"body.since","why":"`+why+`"}]`) {
		t.Fatalf("the JSON miss is %s", j)
	}
	var back UnmatchedCall
	if err := yaml.Unmarshal(y, &back); err != nil || !reflect.DeepEqual(back.FieldReasons, miss.FieldReasons) {
		t.Fatalf("the YAML miss read back as %+v (%v)", back.FieldReasons, err)
	}
	for _, none := range []UnmatchedCall{{Protocol: "HTTP"}} {
		y, _ := yaml.Marshal(none)
		j, _ := json.Marshal(none)
		if strings.Contains(string(y), "field_reasons") || strings.Contains(string(j), "field_reasons") {
			t.Fatalf("a miss with no field reasons writes them: %s / %s", y, j)
		}
	}
}

// A next step names a few reasons of the fields a replay refused, the
// first three, and counts the rest: it stays small however many fields
// there are. Three or fewer are named whole, and a reason the advice says
// already is not counted.
func TestTheNextStepNamesAFewFieldReasons(t *testing.T) {
	whys := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "header.x-f" + strconv.Itoa(i) + " is outside its patterns"
		}
		return out
	}
	reasons := func(ws []string) []FieldReason {
		out := make([]FieldReason, len(ws))
		for i, w := range ws {
			out[i] = FieldReason{Field: "header.x-f" + strconv.Itoa(i), Why: w}
		}
		return out
	}
	for _, c := range []struct {
		n    int
		want []string
	}{
		{0, []string{}},
		{3, whys(3)},
		{4, append(whys(3), "and 1 more reason")},
		{5, append(whys(3), "and 2 more reasons")},
		{3000, append(whys(3), "and 2997 more reasons")},
	} {
		if got := NamedWhys(whys(c.n)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("NamedWhys of %d = %q; want %q", c.n, got, c.want)
		}
	}
	all := whys(3000)
	next := UnmatchedCall{Protocol: "HTTP", NextSteps: "re-record the test", FieldReasons: reasons(all)}.SanitizedNextStep()
	if want := "re-record the test (" + strings.Join(all[:3], "; ") + "; and 2997 more reasons)"; next != want {
		t.Errorf("the next step is %q; want %q", next, want)
	}
	said := UnmatchedCall{Protocol: "HTTP", NextSteps: all[0], FieldReasons: reasons(all[:5])}.SanitizedNextStep()
	if want := all[0] + " (" + strings.Join(all[1:4], "; ") + "; and 1 more reason)"; said != want {
		t.Errorf("the next step is %q; want %q", said, want)
	}
}

// The run summary's next step names no value of the call where a hint names
// a keploy.yml entry by a run of a field's path, or an entry written by hand
// whose fields beside its id key ({id}) may be values; it keeps the words
// that only hold a run (a count, a longer name) and a header's name.
func TestTheNextStepShapesTheRunsOfAFieldsPath(t *testing.T) {
	u := "00000001-0000-4000-8000-000000000001"
	for _, c := range []struct {
		name, path, hint, want string
	}{
		{"a run of a field's path", "body.sessions." + u + ".token",
			"widen the patterns of keploy.yml's entries for " + u + ".token (\"^s\") so they match",
			"widen the patterns of keploy.yml's entries for {}.token (\"{}\") so they match"},
		{"a value alone", "body.sessions." + u + ".token", "entries for " + u + ": widen them", "entries for {}: widen them"},
		{"a run ending at an index", "body.series.1700000000.tags[0]", "entries for 1700000000.tags[] and 1700000000.tags.", "entries for {}.tags[] and {}.tags."},
		{"a run beside fields the path does not hold", "body.sessions." + u + ".token", "entries for app." + u + ".other", "entries for app.{}.other"},
		{"a key with a space", "body.users.John Smith.age", "entries for John Smith.age differ", "entries for {}.age differ"},
		{"a body object named header", "body.header.X-Trace2", "header.X-Trace2 differs", "header.{} differs"},
		{"a value-like key beside {id}", "body.accounts." + u + ".jane@example.com",
			"entries for accounts.{id}.jane@example.com (\"^s\")", "entries for accounts.{id}.{}.com (\"{}\")"},
		{"a run inside a longer name is that name's", "body.address.line1", "the headline1 and line1s fields; line1 differs", "the headline1 and line1s fields; {} differs"},
		{"a number alone is a count", "body.docs.1.q", "docs.1 differs, and 1 more reason", "docs.{} differs, and 1 more reason"},
		// A field that is only an index ("[0]", a key so written) has no
		// name to keep without its indexes, so no run ends before it: a
		// number alone ending a sentence ("7.") stays a count.
		{"a field that is only an index", "body.docs.7.[0]", "docs.7.[0] differs, in 7 of 7.", "docs.{}.[0] differs, in 7 of 7."},
		{"a header's name is kept", "header.X-Trace2", "X-Trace2 differs", "X-Trace2 differs"},
		{"a header's name that is no name, fields after it", "body.header.a:b.c.d." + u, "entries for header.a:b.c.d differ", "entries for header.{}.c.d differ"},
	} {
		m := UnmatchedCall{Protocol: "HTTP", NextSteps: c.hint, FieldDiffs: []MockFieldDiff{{Path: c.path, Kind: DiffKindValueChanged}}}
		if got := m.SanitizedNextStep(); got != c.want {
			t.Errorf("%s: next step %q; want %q", c.name, got, c.want)
		}
	}
	// An entry written with {id} is shaped with no field diff to read: a log
	// line's words name no call.
	// The id key with its indexes ({id}[1]) is that key too: the fields
	// beside it are shaped.
	if got, want := AdviceLogText("entries for accounts.{id}.jane@example.com, and {id}[1].tags[0], {id}[2].bob@example.org."), "entries for accounts.{id}.{}.com, and {id}[1].tags[0], {id}[2].{}.org."; got != want {
		t.Errorf("AdviceLogText = %q; want %q", got, want)
	}
}

// A report shows each protobuf body that has a text by that text, and any
// other as it is; the result it came from keeps its bytes.
func TestWithProtobufText(t *testing.T) {
	result := func(text *ProtobufText) TestResult {
		return TestResult{
			Req: HTTPReq{Method: "POST", BodyRaw: []byte("\x08\xc9\x01"), BodyUndecoded: true},
			Res: HTTPResp{StatusCode: 200, Body: "\x08\xca\x01", BodyRaw: []byte("\x08\xca\x01"), BodyUndecoded: true},
			Result: Result{ProtobufText: text, BodyResult: []BodyResult{
				{Type: Protobuf, Expected: "\x08\xc8\x01", Actual: "\x08\xca\x01", FieldDiff: &FieldDiff{Changed: []string{"1"}}},
				{Type: Plain, Expected: "Frame 1", Actual: "Frame 2"},
			}},
		}
	}
	whole := result(&ProtobufText{Request: "1: 201", Expected: "1: 200", Actual: "1: 202"})
	got := whole.WithProtobufText()
	want := result(whole.Result.ProtobufText)
	want.Req.Body, want.Req.BodyRaw, want.Req.BodyUndecoded = "1: 201", nil, false
	want.Res.Body, want.Res.BodyRaw, want.Res.BodyUndecoded = "1: 202", nil, false
	want.Result.BodyResult[0].Expected, want.Result.BodyResult[0].Actual = "1: 200", "1: 202"
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	if !reflect.DeepEqual(whole, result(whole.Result.ProtobufText)) {
		t.Errorf("the result itself changed: %+v", whole)
	}

	damaged := result(&ProtobufText{Actual: "1: 202"})
	if got := damaged.WithProtobufText(); got.Result.BodyResult[0].Expected != "\x08\xc8\x01" || got.Result.BodyResult[0].Actual != "1: 202" || !got.Req.BodyUndecoded {
		t.Errorf("a body with no text did not stay as it is: %+v", got)
	}
	noAnswer := result(&ProtobufText{Request: "1: 201"})
	noAnswer.Result.BodyResult = nil
	if got := noAnswer.WithProtobufText(); got.Req.Body != "1: 201" || got.Res.Body != "\x08\xca\x01" || got.Result.BodyResult != nil {
		t.Errorf("no answer: %+v", got)
	}
	if none := result(nil); !reflect.DeepEqual(none.WithProtobufText(), none) {
		t.Error("a result with no text changed")
	}
}

func TestProtobufTextMap(t *testing.T) {
	whole := &ProtobufText{Request: "a", Expected: "b", Actual: "c"}
	if got := whole.Map(strings.ToUpper); *got != (ProtobufText{Request: "A", Expected: "B", Actual: "C"}) || whole.Actual != "c" {
		t.Errorf("got %+v, from %+v", got, whole)
	}
	if got := (*ProtobufText)(nil).Map(strings.ToUpper); got != nil {
		t.Errorf("nil: %+v", got)
	}
}
