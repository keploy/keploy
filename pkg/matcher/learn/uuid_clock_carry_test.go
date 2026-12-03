package learn

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
)

// ReadBack carries write-side Clock/Offset evidence and ClockReadsAt parses
// the recorded value at the declared resolution in client-test learning.
func TestReadBackKeepsTheWritesClockReadInAClientTest(t *testing.T) {
	recAudited := "1795500651" // 2026-11-24T06:10:51Z
	liveAudited := "1795500712"
	recCreated := "1795500650" // 2026-11-24T06:10:50Z
	liveCreated := "1795500711"

	eAudited := Named(Earlier{
		Mock: "mock-4963",
		Own:  true,
		Seen: []Seen{{
			Side:    Request,
			Leaf:    Leaf{Path: "docs.0.auditedAt", Type: Number, Value: recAudited},
			Live:    liveAudited,
			Place:   "body.docs.msgs.0.auditedAt.$numberLong",
			Written: true,
			Record:  "testSuiteEvents/s1",
		}},
	}, nil, map[string]models.ClockOffset{
		"docs.0.auditedAt": {Res: time.Second},
	})
	fromAudited, ok := ReadBack(Leaf{Path: "cursor.firstBatch.0.auditedAt", Type: Number, Value: recAudited}, "testSuiteEvents/s1", []Earlier{eAudited})
	if !ok {
		t.Fatal("ReadBack returned !ok for auditedAt")
	}
	if !fromAudited.Clock || fromAudited.Offset == nil || fromAudited.Offset.Res != time.Second {
		t.Fatalf("ReadBack dropped clock evidence: Clock=%v Offset=%+v; want Clock=true Res=1s", fromAudited.Clock, fromAudited.Offset)
	}

	tr := NewTracker()
	tr.SetClientTests(true)
	gotAudited := tr.Drifts().ClockReadsAt(fromAudited, recAudited, liveAudited)
	wantAudited := []models.ClockRead{{At: time.Unix(1795500651, 0).UTC(), Res: time.Second}}
	if !reflect.DeepEqual(gotAudited, wantAudited) {
		t.Fatalf("ClockReadsAt(auditedAt) = %+v; want %+v", gotAudited, wantAudited)
	}

	// Declared resolution coarser than the layout's (5s > 1s epoch layout) must
	// be preserved in the returned ClockRead.
	fromCoarse := fromAudited
	coarseOff := models.ClockOffset{Res: 5 * time.Second}
	fromCoarse.Offset = &coarseOff
	gotCoarse := tr.Drifts().ClockReadsAt(fromCoarse, recAudited, liveAudited)
	if len(gotCoarse) != 1 || gotCoarse[0].Res != 5*time.Second {
		t.Fatalf("ClockReadsAt(coarse 5s Res) = %+v; want Res=5s", gotCoarse)
	}

	// Non-plain offset (e.g. +59m..+61m expiry) must NOT produce plain ClockReadsAt.
	fromExpiry := fromAudited
	expiryOff := models.ClockOffset{Min: 59 * time.Minute, Max: 61 * time.Minute, Res: time.Second}
	fromExpiry.Offset = &expiryOff
	if got := tr.Drifts().ClockReadsAt(fromExpiry, recAudited, liveAudited); len(got) != 0 {
		t.Fatalf("ClockReadsAt(non-plain expiry offset) = %+v; want nil", got)
	}

	// Whole-value guard: an identifier that embeds an epoch alongside another
	// word must NOT count as a clock read.
	if got := tr.Drifts().ClockReadsAt(fromAudited, "order-"+recAudited, "order-"+liveAudited); len(got) != 0 {
		t.Fatalf("ClockReadsAt(prefixed id embedding epoch) = %+v; want nil", got)
	}

	eCreated := Named(Earlier{
		Mock: "mock-4955",
		Own:  true,
		Seen: []Seen{{
			Side:    Request,
			Leaf:    Leaf{Path: "docs.0.app.createdAt", Type: Number, Value: recCreated},
			Live:    liveCreated,
			Place:   "body.docs.msgs.0.app.createdAt.$numberLong",
			Written: true,
			Record:  "app_config_audits/a1",
		}},
	}, nil, map[string]models.ClockOffset{
		"docs.0.app.createdAt": {Res: time.Second},
	})
	fromCreated, ok := ReadBack(Leaf{Path: "cursor.firstBatch.0.app.createdAt", Type: Number, Value: recCreated}, "app_config_audits/a1", []Earlier{eCreated})
	if !ok || !fromCreated.Clock || fromCreated.Offset == nil || fromCreated.Offset.Res != time.Second {
		t.Fatalf("ReadBack(createdAt) = (%+v, %v); want Clock=true Res=1s", fromCreated, ok)
	}
	gotCreated := tr.Drifts().ClockReadsAt(fromCreated, recCreated, liveCreated)
	wantCreated := []models.ClockRead{{At: time.Unix(1795500650, 0).UTC(), Res: time.Second}}
	if !reflect.DeepEqual(gotCreated, wantCreated) {
		t.Fatalf("ClockReadsAt(createdAt) = %+v; want %+v", gotCreated, wantCreated)
	}

	bCreated := variables.Binding{
		Name:     "createdAt",
		Recorded: recCreated,
		Value:    "1795600000",
		Mock:     "mock-4955",
		Place:    fromCreated.Var,
		Clock:    gotCreated,
	}
	bAudited := variables.Binding{
		Name:     "auditedAt",
		Recorded: recAudited,
		Value:    "1795600000",
		Mock:     "mock-4963",
		Place:    fromAudited.Var,
		Clock:    gotAudited,
	}
	if variables.TwoValues(bCreated, bAudited) {
		t.Fatalf("TwoValues refused two clock-kind reads landing in the same second: createdAt=%+v auditedAt=%+v", bCreated, bAudited)
	}

	// Negative row 1: a harness-supplied value that moved by the 61s lead with
	// NO clocks entry in a client test must yield ClockReadsAt == nil and stay
	// refused by TwoValues.
	eHarness := Named(Earlier{
		Mock: "mock-5000",
		Own:  true,
		Seen: []Seen{{
			Side:    Request,
			Leaf:    Leaf{Path: "docs.0.harnessEpoch", Type: Number, Value: recAudited},
			Live:    liveAudited,
			Place:   "body.docs.msgs.0.harnessEpoch.$numberLong",
			Written: true,
			Record:  "harness/h1",
		}},
	}, nil, nil)
	fromHarness, ok := ReadBack(Leaf{Path: "cursor.firstBatch.0.harnessEpoch", Type: Number, Value: recAudited}, "harness/h1", []Earlier{eHarness})
	if !ok {
		t.Fatal("ReadBack returned !ok for harnessEpoch")
	}
	if fromHarness.Clock || fromHarness.Offset != nil {
		t.Fatalf("harness value with no clocks entry unexpectedly carried Clock=%v Offset=%+v", fromHarness.Clock, fromHarness.Offset)
	}
	if reads := tr.Drifts().ClockReadsAt(fromHarness, recAudited, liveAudited); len(reads) != 0 {
		t.Fatalf("client-test harness value got ClockReadsAt=%+v; want nil", reads)
	}
	bHarness := variables.Binding{
		Name:     "harnessEpoch",
		Recorded: recAudited,
		Value:    "1795600000",
		Mock:     "mock-5000",
		Place:    fromHarness.Var,
	}
	if !variables.TwoValues(bCreated, bHarness) {
		t.Fatalf("clock variable beside non-clock harness variable was not refused by TwoValues")
	}

	// Negative row 2: a clock variable beside a non-clock id variable sharing a
	// live value stays refused by TwoValues.
	bID := variables.Binding{
		Name:     "entityId",
		Recorded: "1795500999",
		Value:    "1795600000",
		Mock:     "mock-5001",
		Place:    "body.docs.msgs.0.entityId",
	}
	if !variables.TwoValues(bCreated, bID) {
		t.Fatalf("clock variable beside non-clock id variable was not refused by TwoValues")
	}
}

// Fresh v4 UUID middle-group chance collisions and digit-only groups beside
// changed numbers.

const (
	uuidChancePath                   = "body.docs.msgs.0.appId"
	uuidChanceRec, uuidChanceLive    = "c5b1e2f4-6a7d-4e3b-9c8d-f0e1d2c3b4a5", "7a9d0c3e-1b2f-4c6a-8d5e-3f4a5b6c7d8e"
	uuidChanceR, uuidChanceF         = "4e3b", "4c6a"
	uuidChanceNoneR, uuidChanceNoneF = "d1e2f3a4-b5c6-4d7e-8f90-a1b2c3d4e5f6", "9f8e7d6c-5b4a-4d3c-b2a1-a0b1c2d3e4f5"
)

func uuidChanceServed(mock string, run bool, field, rec, live string, before time.Duration, first int) Earlier {
	m := &models.Mock{Name: mock, Spec: models.MockSpec{ReqTimestampMock: oAt.Add(-before), ResTimestampMock: oAt.Add(-before + 100*time.Millisecond)}}
	return Earlier{Mock: mock, At: oAt.Add(-before), Own: !run, Run: run, Payload: RawOf(m, true).ServedAs(first),
		Seen: []Seen{{Side: Request, Leaf: oText(field, rec), Live: live, Place: field}}}
}

func uuidChancePlaces(run bool, r, f string) []Earlier {
	holdsR := "0a1b2c3d-5e6f-" + r + "-a1b2-c3d4e5f60718"
	holdsF := "aa00bb11-cc22-" + f + "-9d33-ee44ff556677"
	return []Earlier{
		uuidChanceServed("mock-283", run, "body.docs.msgs.0._id", holdsR, uuidChanceNoneF, 3*time.Second, 1),
		uuidChanceServed("mock-284", run, "body.docs.msgs.0.bindingId", uuidChanceNoneR, holdsF, 2*time.Second, 2),
	}
}

func wantWholeFreshUUID4(t *testing.T, what string, ds []Decision) {
	t.Helper()
	if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Format != models.VariableFormatUUID4 {
		t.Fatalf("%s: got %s; want one whole OutcomeFresh Format=uuid4", what, oDescribe(ds))
	}
}

func TestFreshV4UUIDGroupHeldByChanceInBothRunsIsLearnedWhole(t *testing.T) {
	for _, run := range []bool{true, false} {
		wantWholeFreshUUID4(t, "chance holders, earlier test="+map[bool]string{true: "yes", false: "no"}[run],
			Decide(oInput(uuidChancePath, uuidChanceRec, uuidChanceLive, uuidChancePlaces(run, uuidChanceR, uuidChanceF), nil)))
	}
}

func TestFreshV4UUIDDigitGroupBesideChangedNumberIsLearnedWhole(t *testing.T) {
	const rec = "c5b1e2f4-6a7d-4317-9c8d-f0e1d2c3b4a5"
	e := append(uuidChancePlaces(true, "4317", uuidChanceF), uuidChanceServed("mock-287", true, "body.docs.msgs.0.duration_ms", "4317", "212", 1500*time.Millisecond, 3))
	wantWholeFreshUUID4(t, "digit group, a changed number holds it in R", Decide(oInput(uuidChancePath, rec, uuidChanceLive, e, nil)))
}

func TestFreshV4UUIDChanceCollisionControls(t *testing.T) {
	// v5 UUID stays on word-by-word path.
	const v5Rec, v5Live = "c5b1e2f4-6a7d-5e3b-9c8d-f0e1d2c3b4a5", "7a9d0c3e-1b2f-5c6a-8d5e-3f4a5b6c7d8e"
	d := oWord(t, Decide(oInput(uuidChancePath, v5Rec, v5Live, uuidChancePlaces(true, "5e3b", "5c6a"), nil)), "5e3b", "5c6a")
	oRefused(t, "a v5 UUID's group each run holds by chance", d, RefusalUnknown, "mock-284")

	// Recorded 32-bit group held earlier: must not learn whole fresh.
	long := append(uuidChancePlaces(true, uuidChanceR, uuidChanceF), uuidChanceServed("mock-285", true, "body.note", "ref c5b1e2f4 x", "ref zzzz x", 1500*time.Millisecond, 3))
	ds := Decide(oInput(uuidChancePath, uuidChanceRec, uuidChanceLive, long, nil))
	for _, d := range ds {
		if d.Outcome == OutcomeFresh && d.At.Word < 0 {
			t.Errorf("the recorded id's 32-bit group at an earlier place: %s; want no whole fresh id", oDescribe([]Decision{d}))
		}
	}
	if d := oWord(t, ds, "c5b1e2f4", "7a9d0c3e"); d.Outcome == OutcomeFresh {
		t.Errorf("the recorded id's 32-bit group at an earlier place: %s; want not fresh", oDescribe([]Decision{d}))
	}

	// Whole UUID sent earlier in both runs binds there as OutcomeValue.
	copied := oCarried("mock-286", "body.cmd.filter.appId", uuidChanceRec, uuidChanceLive, 1200*time.Millisecond, 100*time.Millisecond, 3)
	ds = Decide(oInput(uuidChancePath, uuidChanceRec, uuidChanceLive, append(uuidChancePlaces(false, uuidChanceR, uuidChanceF), copied), nil))
	if len(ds) != 1 || ds[0].Outcome != OutcomeValue || ds[0].From.Mock != "mock-286" {
		t.Errorf("the whole id at an earlier place in both runs: %s; want one OutcomeValue bound at mock-286", oDescribe(ds))
	}
}

func TestFreshV4UUIDRepeatedAcrossThreeFieldsBindsOnceAndUsesOthers(t *testing.T) {
	const (
		pID   = "body.docs.msgs.0.delta.steps.0.id"
		pStep = "body.docs.msgs.0.delta.steps.0.headers.X-Keploy-Test-Step-ID"
		pName = "body.docs.msgs.0.delta.steps.0.headers.Keploy-Test-Name"
	)
	rec := Shape{Leaves: map[string]Leaf{
		pID:   oText(pID, uuidChanceRec),
		pStep: oText(pStep, uuidChanceRec),
		pName: oText(pName, uuidChanceRec),
	}}
	live := Shape{Leaves: map[string]Leaf{
		pID:   oText(pID, uuidChanceLive),
		pStep: oText(pStep, uuidChanceLive),
		pName: oText(pName, uuidChanceLive),
	}}
	in := Input{
		Drifts:  oDrifts(),
		Drift:   []string{pID, pName, pStep},
		Rec:     rec,
		Live:    live,
		At:      oAt,
		Arrived: oAt,
		Earlier: uuidChancePlaces(true, uuidChanceR, uuidChanceF),
		Test:    "test-2",
		Mock:    "mock-5492",
		PlaceOf: func(l Leaf, _ bool) (string, bool) { return l.Path, true },
		Caps:    Caps{BindAtWord: true, AnswerAtWord: true, FViewStated: true},
	}
	ds := Decide(in)
	if len(ds) != 3 {
		t.Fatalf("three-field step UUID = %d decisions (%s); want 1 bind + 2 uses", len(ds), oDescribe(ds))
	}
	if ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Format != models.VariableFormatUUID4 ||
		!strings.Contains(ds[0].Line, "whole UUID bound at first appearance mock-5492 "+pID) {
		t.Fatalf("first decision = %+v; want whole fresh Format=uuid4 at %s", ds[0], pID)
	}
	for i := 1; i < 3; i++ {
		if ds[i].Outcome != OutcomeValue || ds[i].At.Word != -1 || ds[i].From.Mock != "mock-5492" || ds[i].From.Path != pID {
			t.Fatalf("copy %d = %+v; want whole OutcomeValue referencing mock-5492 %s", i, ds[i], pID)
		}
	}
}

// Raw start-up list with ServedLive holding R/F middle groups inside unrelated
// UUIDs vs a changed single cell that swapped R's group for F's group.
func TestFreshV4UUIDGroupInChangedStartupListRaw(t *testing.T) {
	const (
		path      = "body.docs.msgs.0.delta.steps.0.headers.Keploy-Test-Name"
		rec, live = "294e693b-0963-42b8-a8ba-8cdf7fb6d3f1", "22ee59fa-7c10-412d-b6e2-90ad3f5c7e18"
		withR     = "d4927bdf-978e-42b8-86de-eeb6c761151c"
		withF     = "35cd9af2-dc5d-412d-a1c4-3e21b56315a6"
		moved     = "d4927bdf-978e-412d-86de-eeb6c761151c"
		other     = "ab4e1a5f-ccca-48d0-8fb3-144c278387a7"
	)
	list := func(session string, ids ...string) *models.Mock {
		rows := []models.PostgresV3Cells{{{Value: session}}}
		for _, id := range ids {
			rows = append(rows, models.PostgresV3Cells{{Value: id}})
		}
		return oPgMock("mock-45", 97*time.Second, "SELECT id FROM suites", rows, "SELECT 4")
	}
	// Unchanged suite IDs in a startup list whose session changed between runs:
	// withR holds 42b8 and withF holds 412d in both runs -> chance overlap,
	// learned whole as uuid4.
	raw := RawOf(list("s-1", withR, withF, other), true).ServedAs(1).ServedLive(RawOf(list("s-2", withR, withF, other), true))
	ds := Decide(oInput(path, rec, live, nil, []Raw{raw}))
	for _, d := range ds {
		if d.Outcome == OutcomeValue && d.From.Mock == "mock-45" {
			t.Errorf("piece of fresh v4 id bound to start-up list by chance: %s", d.Line)
		}
		if d.Outcome == OutcomeRefused {
			t.Errorf("refused: %s", d.Line)
		}
	}
	if len(ds) != 1 || ds[0].At.Word != -1 || ds[0].Outcome != OutcomeFresh || ds[0].Format != models.VariableFormatUUID4 {
		t.Errorf("want one whole fresh uuid4 decision, got %d: %s", len(ds), oDescribe(ds))
	}

	// Multi-id text cell changed elsewhere (its session).
	cell := func(session string) string {
		return session + " " + withR + " " + withF + " " + other
	}
	raw2 := RawOf(list("s-0", cell("s-1")), true).ServedAs(1).ServedLive(RawOf(list("s-0", cell("s-2")), true))
	ds2 := Decide(oInput(path, rec, live, nil, []Raw{raw2}))
	for _, d := range ds2 {
		if d.Outcome == OutcomeValue && d.From.Mock == "mock-45" || d.Outcome == OutcomeRefused {
			t.Errorf("one changed field: %s", d.Line)
		}
	}
	if len(ds2) != 1 || ds2[0].At.Word != -1 || ds2[0].Outcome != OutcomeFresh || ds2[0].Format != models.VariableFormatUUID4 {
		t.Errorf("one changed field: want one whole fresh uuid4 decision, got %d: %s", len(ds2), oDescribe(ds2))
	}

	// Counter-case: one field genuinely changed its 4-hex group at one spot
	// from R's group (42b8) to F's group (412d), indicating derivation; must
	// fall back to words rather than learning whole uuid4.
	rawDerived := RawOf(list("s-1", withR, other), true).ServedAs(1).ServedLive(RawOf(list("s-2", moved, other), true))
	dsDerived := Decide(oInput(path, rec, live, nil, []Raw{rawDerived}))
	for _, d := range dsDerived {
		if d.Format == models.VariableFormatUUID4 && d.At.Word == -1 {
			t.Errorf("changed field holding R's group in R and F's group in F at one spot learned whole uuid4: %s", oDescribe(dsDerived))
		}
	}
}
