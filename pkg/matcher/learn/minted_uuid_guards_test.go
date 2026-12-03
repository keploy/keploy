package learn

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
)

const (
	guardRec  = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
	guardLive = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
)

func guardNotMinted(t *testing.T, what string, ds []Decision) {
	t.Helper()
	for _, d := range ds {
		if d.Format != "" || d.Outcome == OutcomeFresh {
			t.Errorf("%s: learned as made anew here: %s (Format %q)", what, oDescribe(ds), d.Format)
			return
		}
	}
}

func TestClientSuppliedV4UUIDIsBoundToRequestNotMinted(t *testing.T) {
	base := time.Date(2026, 11, 24, 6, 45, 0, 0, time.UTC)
	gap := 65 * time.Second
	for _, c := range []struct {
		what string
		req  func(id string, at time.Time) *models.HTTPReq
	}{
		{"query", func(id string, at time.Time) *models.HTTPReq {
			return &models.HTTPReq{Method: "GET", URL: "http://localhost:8083/apps/check?appId=" + id, Timestamp: at, Header: map[string]string{"Host": "localhost:8083"}}
		}},
		{"path", func(id string, at time.Time) *models.HTTPReq {
			return &models.HTTPReq{Method: "PUT", URL: "http://localhost:8083/apps/" + id, Timestamp: at, Header: map[string]string{"Host": "localhost:8083", "Content-Type": "application/json"}, Body: `{"name":"x"}`}
		}},
		{"json body", func(id string, at time.Time) *models.HTTPReq {
			return &models.HTTPReq{Method: "POST", URL: "http://localhost:8083/apps", Timestamp: at, Header: map[string]string{"Host": "localhost:8083", "Content-Type": "application/json"}, Body: `{"id":"` + id + `","name":"x"}`}
		}},
	} {
		t.Run(c.what, func(t *testing.T) {
			tr := NewTracker()
			tr.Begin()
			tr.SetCases([]ClientCase{{Name: "test-1", Req: c.req(guardRec, base.Add(5*time.Millisecond))}})
			if !tr.Incoming(c.req(guardLive, base.Add(gap+5*time.Millisecond)), "", base.Add(gap+5*time.Millisecond)) {
				t.Fatal("client request paired with none")
			}
			in := iCall("body.cmd.filter.appId", String, guardRec, guardLive, base.Add(60*time.Millisecond), base.Add(gap+60*time.Millisecond), nil, tr.Placed().Earlier, nil)
			in.Drifts = clockedDrifts()
			ds := Decide(in)
			guardNotMinted(t, "client-supplied id in the "+c.what, ds)
			if len(ds) != 1 || ds[0].Outcome != OutcomeValue || ds[0].From.Mock != "test case test-1" {
				t.Errorf("client-supplied id in the %s: %s; want one whole Value of test case test-1", c.what, oDescribe(ds))
			}
		})
	}
}

func TestTestGivenV4UUIDIsBoundToGivenNotMinted(t *testing.T) {
	ds := Decide(oInput("body.cmd.filter.appId", guardRec, guardLive, []Earlier{TestGiven("test o::TestApp", "given:app", guardRec, guardLive)}, nil))
	guardNotMinted(t, "test given", ds)
}

func TestEarlierAnswerV4UUIDIsBoundNotMinted(t *testing.T) {
	ds := Decide(oInput("body.cmd.filter.appId", guardRec, guardLive,
		oServed("mock-10", false, false, Response, oText("body.data.id", guardRec), guardLive, time.Second), nil))
	guardNotMinted(t, "an earlier answer's id", ds)
	if len(ds) != 1 || ds[0].Outcome != OutcomeValue || ds[0].From.Mock != "mock-10" {
		t.Errorf("an earlier answer's id: %s; want one whole Value of mock-10's answer", oDescribe(ds))
	}
}

func TestLiveReuseOfEarlierCallsV4UUIDIsNotMinted(t *testing.T) {
	const recOther = "0b1c2d3e-4f5a-4b6c-8d7e-9f0a1b2c3d4e"
	ds := Decide(oInput("body.docs.msgs.0.auditOf", guardRec, guardLive,
		oServed("mock-10", false, false, Request, oText("body.docs.msgs.0._id", recOther), guardLive, time.Second), nil))
	guardNotMinted(t, "live run reused an earlier call's id", ds)
}

func guardTwoFields(a, b, recA, livA, recB, livB string) Input {
	rec := Shape{Leaves: map[string]Leaf{
		a: {Path: a, Noise: a, Type: String, Value: recA},
		b: {Path: b, Noise: b, Type: String, Value: recB},
	}}
	live := Shape{Leaves: map[string]Leaf{
		a: {Path: a, Noise: a, Type: String, Value: livA},
		b: {Path: b, Noise: b, Type: String, Value: livB},
	}}
	return Input{
		Mock:    "mock-insert",
		Rec:     rec,
		Live:    live,
		Drift:   []string{a, b},
		PlaceOf: func(l Leaf, _ bool) (string, bool) { return l.Path, true },
		Caps:    Caps{BindAtWord: true, AnswerAtWord: true, FViewStated: true},
	}
}

// Every decision produced by whole-UUID minting and copy linking must carry a
// non-empty legible Line and never leave an unchecked word beside a keploy.yml
// minted rule.
func TestAutoMintedDecisionsAreLegible(t *testing.T) {
	const other = "11111111-2222-4333-8444-555555555555"
	cases := []struct {
		name string
		in   Input
	}{
		{"bare first, apps/ copy", guardTwoFields("body._id", "body.ref", guardRec, guardLive, "apps/"+guardRec, "apps/"+guardLive)},
		{"apps/ first, bare copy", guardTwoFields("body._id", "body.ref", "apps/"+guardRec, "apps/"+guardLive, guardRec, guardLive)},
		{"x-prefixed first, bare copy", guardTwoFields("body._id", "body.ref", "x"+guardRec, "x"+guardLive, guardRec, guardLive)},
		{"apps/ first, bare copy of another live value", guardTwoFields("body._id", "body.ref", "apps/"+guardRec, "apps/"+guardLive, guardRec, other)},
		{"bare first, apps/ copy of another live value", guardTwoFields("body._id", "body.ref", guardRec, guardLive, "apps/"+guardRec, "apps/"+other)},
	}
	ruled := guardTwoFields("body._id", "body.ref", "apps/"+guardRec, "apps/"+guardLive, guardRec, guardLive)
	ruled.Source = mMintedAs("body._id", models.MintedForm{})
	cases = append(cases, struct {
		name string
		in   Input
	}{"minted rule on apps/ field, bare copy", ruled})
	ruledOther := guardTwoFields("body._id", "body.ref", "apps/"+guardRec, "apps/"+guardLive, guardRec, other)
	ruledOther.Source = mMintedAs("body._id", models.MintedForm{})
	cases = append(cases, struct {
		name string
		in   Input
	}{"minted rule on apps/ field, bare copy of another live value", ruledOther})
	for _, c := range cases {
		ds := Decide(c.in)
		for i, d := range ds {
			if strings.TrimSpace(d.Line) == "" {
				t.Errorf("ILLEGIBLE %s: decision %d has no line: outcome=%v at=%+v rec=%q live=%q from=%+v", c.name, i, d.Outcome, d.At, d.Recorded, d.Full, d.From)
			}
			if d.Outcome == OutcomeFresh && d.At.Word >= 0 && d.Minted == nil && d.Format == "" && strings.Contains(c.name, "minted rule") {
				t.Errorf("UNCHECKED %s: decision %d is a word made anew with neither a rule nor a format: %+v", c.name, i, d)
			}
		}
	}
}

// A keploy.yml minted rule on a v4 UUID decides the field via the rule
// (Minted != nil, Format == ""), not auto-learned uuid4.
func TestMintedRuleTakesPrecedenceOverAutoUUID4(t *testing.T) {
	in := oInput(mPath, mRec, mLiv, nil, nil)
	in.Source = mMinted(mPath)
	ds := Decide(in)
	mFresh(t, "every word made anew, real v4", ds, mRec, mLiv, mForm)
	for _, d := range ds {
		if d.Format != "" {
			t.Errorf("rule decision also carries auto format %q: %+v", d.Format, d)
		}
	}
}

// A place of unknown state holding a 4-hex middle group standalone must still
// fail closed (refused), while a group inside another UUID is chance.
func TestUnknownStatePlaceRealV4StandaloneRefused(t *testing.T) {
	const (
		p     = "body.docs.msgs.0._id"
		rec   = "ed35a78f-905c-48d1-bc3d-a07311678c73"
		live  = "3f0c9a12-7e6d-4b8a-9e21-5c6d7e8f9a0b"
		other = "b0fd3b58-3ff5-48d1-a1b2-c3d4e5f60718"
	)
	code := oText("body.cursor.firstBatch.0.code", "48d1")
	for _, tc := range []struct {
		what    string
		earlier []Earlier
	}{
		{"standalone group, no answer time", oServed("mock-231", true, false, Response, code, "48d1", 0)},
		{"standalone group, answered at call", oServed("mock-231", true, false, Response, code, "48d1", 2*time.Second)},
	} {
		ds := Decide(oInput(p, rec, live, tc.earlier, nil))
		refused := false
		for _, d := range ds {
			if d.Outcome == OutcomeRefused {
				refused = true
			}
		}
		if !refused {
			t.Errorf("%s: %s; want refused (unknown)", tc.what, oDescribe(ds))
		}
	}
	id := oText("body.cursor.firstBatch.0._id", other)
	ds := Decide(oInput(p, rec, live, oServed("mock-231", true, false, Response, id, other, 0), nil))
	if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].Format != models.VariableFormatUUID4 {
		t.Errorf("group inside another id: %s; want whole uuid4 fresh", oDescribe(ds))
	}
}

// Middle-group guards: a changed field holding R's group in R and F's group in
// F at one spot (even embedded) must fall back to word-by-word so derivation
// is bound/caught across all three middle groups, test givens (even when only
// one run's group is embedded), and standalone-in-both-runs fields even when
// another field in the same recording also holds the other run's group.
func TestOneMintedID_MiddleGroupDerivationAndGivenGuards(t *testing.T) {
	const (
		rec  = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		live = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
	)
	for _, tc := range []struct {
		name string
		r, l string
	}{
		{"word 1 embedded in one changed field", "prefix-e2c5-suffix", "prefix-8b2d-suffix"},
		{"word 2 embedded in one changed field", "prefix-4c0e-suffix", "prefix-4f19-suffix"},
		{"word 3 embedded in one changed field", "prefix-a656-suffix", "prefix-9e01-suffix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			earlier := oServed("mock-prev", false, false, Response, oText("body.data.tag", tc.r), tc.l, time.Second)
			ds := Decide(oInput("body.id", rec, live, earlier, nil))
			for _, d := range ds {
				if d.Format == models.VariableFormatUUID4 && d.At.Word == -1 {
					t.Errorf("%s: learned whole uuid4 instead of falling back to words: %s", tc.name, oDescribe(ds))
				}
			}
		})
	}

	// Test given holding only R's middle group embedded (not standalone and not
	// holding F's group) still falls back via the given guard.
	t.Run("test given holds embedded middle group in recorded run only", func(t *testing.T) {
		ds := Decide(oInput("body.id", rec, live, []Earlier{TestGiven("test t1", "given:tag", "prefix-e2c5-end", "prefix-0000-end")}, nil))
		for _, d := range ds {
			if d.Format == models.VariableFormatUUID4 && d.At.Word == -1 {
				t.Errorf("test given middle group: learned whole uuid4 instead of falling back: %s", oDescribe(ds))
			}
		}
	})

	// Standalone middle group in both runs at one field of a Raw recording that
	// also holds F's group in another unchanged cell (so !evHolds(rec, l) is
	// false and only the standalone-in-both-runs branch catches it).
	t.Run("standalone middle group in both runs alongside unrelated occurrence of live group", func(t *testing.T) {
		rMock := oPgMock("mock-46", time.Second, "SELECT a, b", []models.PostgresV3Cells{
			{{Value: rec[9:13]}, {Value: "note-" + live[9:13]}},
		}, "SELECT 1")
		lMock := oPgMock("mock-46", time.Second, "SELECT a, b", []models.PostgresV3Cells{
			{{Value: live[9:13]}, {Value: "note-" + live[9:13]}},
		}, "SELECT 1")
		raw := RawOf(rMock, true).ServedAs(1).ServedLive(RawOf(lMock, true))
		ds := Decide(oInput("body.id", rec, live, nil, []Raw{raw}))
		for _, d := range ds {
			if d.Format == models.VariableFormatUUID4 && d.At.Word == -1 {
				t.Errorf("standalone-in-both-runs raw: learned whole uuid4 instead of falling back: %s", oDescribe(ds))
			}
		}
	})
}

// High-entropy cross-run guard, served-views guard, and outside-set guards
// prevent minting whole when a high-entropy word or standalone middle group
// appears in an earlier run, multi-view raw, or outside set recording.
func TestOneMintedID_HighEntropyAndOutsideGuards(t *testing.T) {
	const (
		rec  = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		live = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
	)

	// Cross-run: R's word 0 appears in F's earlier value.
	t.Run("cross-run high-entropy word in live of earlier call", func(t *testing.T) {
		earlier := oServed("mock-prev", false, false, Response, oText("body.data.k", "other"), "key-"+rec[0:8], time.Second)
		ds := Decide(oInput("body.id", rec, live, earlier, nil))
		for _, d := range ds {
			if d.Format == models.VariableFormatUUID4 && d.At.Word == -1 {
				t.Errorf("cross-run word0: learned whole uuid4 instead of falling back: %s", oDescribe(ds))
			}
		}
	})

	// ServedChanged view holds F's word 4.
	t.Run("multi-view raw holds live high-entropy word", func(t *testing.T) {
		baseMock := oPgMock("mock-40", time.Second, "SELECT id", []models.PostgresV3Cells{{{Value: "unrelated"}}}, "SELECT 1")
		view1 := oPgMock("mock-40", time.Second, "SELECT id", []models.PostgresV3Cells{{{Value: "v1"}}}, "SELECT 1")
		view2 := oPgMock("mock-40", time.Second, "SELECT id", []models.PostgresV3Cells{{{Value: "ref-" + live[24:36]}}}, "SELECT 1")
		raw := RawOf(baseMock, true).ServedIn(1, 2).ServedChanged(RawOf(view1, true), RawOf(view2, true))
		ds := Decide(oInput("body.id", rec, live, nil, []Raw{raw}))
		for _, d := range ds {
			if d.Format == models.VariableFormatUUID4 && d.At.Word == -1 {
				t.Errorf("ServedChanged view word4: learned whole uuid4 instead of falling back: %s", oDescribe(ds))
			}
		}
	})

	// Outside set recording (GivenEarlier, not in dc.ps) holds R's word 0.
	t.Run("outside set recording holds high-entropy word", func(t *testing.T) {
		otherMock := oPgMock("mock-other-set", time.Second, "SELECT id", []models.PostgresV3Cells{{{Value: "other-" + rec[0:8]}}}, "SELECT 1")
		raw := RawOf(otherMock, true).ServedAs(1).ServedAsRecorded()
		in := oInput("body.id", rec, live, nil, nil)
		in.Given = func() ([]GivenPlaces, error) { return []GivenPlaces{PlacesOf(raw)}, nil }
		ds := Decide(in)
		for _, d := range ds {
			if d.Format == models.VariableFormatUUID4 && d.At.Word == -1 {
				t.Errorf("outside set word0: learned whole uuid4 instead of falling back: %s", oDescribe(ds))
			}
		}
	})

	// Outside set recording (GivenEarlier, not in dc.ps) holds standalone middle
	// group in both runs.
	t.Run("outside set recording holds standalone middle group in both runs", func(t *testing.T) {
		otherRec := oPgMock("mock-outside-mid", time.Second, "SELECT code", []models.PostgresV3Cells{{{Value: rec[9:13]}}}, "SELECT 1")
		otherLive := oPgMock("mock-outside-mid", time.Second, "SELECT code", []models.PostgresV3Cells{{{Value: live[9:13]}}}, "SELECT 1")
		raw := RawOf(otherRec, true).ServedAs(1).ServedLive(RawOf(otherLive, true))
		in := oInput("body.id", rec, live, nil, nil)
		in.Given = func() ([]GivenPlaces, error) { return []GivenPlaces{PlacesOf(raw)}, nil }
		ds := Decide(in)
		for _, d := range ds {
			if d.Format == models.VariableFormatUUID4 && d.At.Word == -1 {
				t.Errorf("outside set standalone middle group: learned whole uuid4 instead of falling back: %s", oDescribe(ds))
			}
		}
	})
}

// Decode-step guard, other-test inText scope guard, and direct unread
// fail-closed check in oneMintedID.
func TestOneMintedID_DecodeStepScopeAndUnreadGuards(t *testing.T) {
	const (
		rec  = "fff805f2-e2c5-4c0e-a656-6ac238c8b5c9"
		live = "7a91c304-8b2d-4f19-9e01-2c4b8a7d6e5f"
	)

	// A field whose adapter address carries a decode step (rd.At.Steps non-empty)
	// must not be collapsed into a bare whole uuid4 decision that drops the step.
	t.Run("adapter decode step prevents bare whole uuid4", func(t *testing.T) {
		in := oInput("body.id", rec, live, nil, nil)
		in.PlaceOf = func(l Leaf, _ bool) (string, bool) {
			return l.Path + "|pct", true
		}
		ds := Decide(in)
		for _, d := range ds {
			if d.Format == models.VariableFormatUUID4 && d.At.Word == -1 && len(d.At.Steps) == 0 {
				t.Errorf("decode step dropped by whole uuid4 bind: %+v", d)
			}
		}
	})

	// A v4 UUID embedded in another test's client-request JWT claim must be
	// refused as another scope rather than bound across test scopes or minted.
	t.Run("embedded JWT claim in another test is refused as another scope", func(t *testing.T) {
		mkJWT := func(id string) string {
			hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
			pay := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + id + `"}`))
			return hdr + "." + pay + ".AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		}
		jwtRec, jwtLive := mkJWT(rec), mkJWT(live)
		otherMock := &models.Mock{Name: "mock-other-test", Spec: models.MockSpec{ReqTimestampMock: oAt.Add(-time.Second), ResTimestampMock: oAt.Add(-900 * time.Millisecond)}}
		otherTest := Earlier{
			Mock:        "mock-other-test",
			At:          oAt.Add(-time.Second),
			Own:         false,
			Run:         true,
			incoming:    true,
			arrivedRec:  oAt.Add(-time.Second),
			arrivedLive: oAt.Add(-time.Second),
			Payload:     RawOf(otherMock, true).ServedAs(1),
			Seen:        []Seen{{Side: Request, Leaf: oText("header.Authorization", "Bearer "+jwtRec), Live: "Bearer " + jwtLive, Place: "header.Authorization"}},
		}
		ds := Decide(oInput("body.id", rec, live, []Earlier{otherTest}, nil))
		if len(ds) != 1 || ds[0].Outcome != OutcomeRefused || ds[0].Refusal == nil || ds[0].Refusal.Kind != RefusalAnotherScope {
			t.Fatalf("another test's JWT claim = %s; want RefusalAnotherScope", oDescribe(ds))
		}
	})

	// Direct unread fail-closed guard on oneMintedID: when a middle-group
	// holdsToken read reports unread (!rOk || !lOk), oneMintedID must refuse
	// with RefusalUnread rather than returning OutcomeFresh.
	t.Run("unread middle-group read returns RefusalUnread directly", func(t *testing.T) {
		in := oInput("body.id", rec, live, nil, nil)
		x := newReaderIndex(in.Drifts)
		dc := &decider{
			in:        in,
			x:         x,
			dr:        in.Drifts,
			pi:        &placeIndex{fs: &setFilters{}},
			encoded:   func() (string, *evPlace) { return "", nil },
			unchecked: func() string { return "" },
			ps: []evPlace{{
				mock:      "mock-unread",
				name:      "mock-unread",
				state:     stateBefore,
				otherTest: true,
				t:         &placeText{rec: x.textOf(Raw{mock: "mock-unread"}), live: x.textOf(Raw{mock: "mock-unread"})},
			}},
		}
		bare, _ := variables.ParseAddress("body.id")
		d, ok := dc.oneMintedID("body.id", bare, rec, live, textReading{At: bare, Rec: rec, Live: live})
		if !ok || d.Outcome != OutcomeRefused || d.Refusal == nil || d.Refusal.Kind != RefusalUnread {
			t.Fatalf("oneMintedID with unread recording = (%+v, %v); want RefusalUnread", d, ok)
		}
	})

	// Dashless 32-hex earlier answer must not be learned as minted fresh whole.
	t.Run("dashless 32-hex earlier answer is not minted whole", func(t *testing.T) {
		recDashless := strings.ReplaceAll(rec, "-", "")
		liveDashless := strings.ReplaceAll(live, "-", "")
		ds := Decide(oInput("body.id", rec, live,
			oServed("mock-dashless", false, false, Response, oText("body.data.id", recDashless), liveDashless, time.Second), nil))
		for _, d := range ds {
			if d.Outcome == OutcomeFresh && d.At.Word < 0 {
				t.Fatalf("UUID from dashless 32-hex earlier answer was learned as minted whole: %s", oDescribe(ds))
			}
		}
	})

	// Round F served views holding a middle group standalone in both runs must
	// prevent whole-UUID minting, and an unread view must fail closed with
	// RefusalUnread.
	t.Run("served views standalone middle group and unread view fail closed", func(t *testing.T) {
		recMid, liveMid := rec[9:13], live[9:13]
		in := oInput("body.id", rec, live, nil, nil)
		x := newReaderIndex(in.Drifts)
		bare, _ := variables.ParseAddress("body.id")

		dcStandalone := &decider{
			in:        in,
			x:         x,
			dr:        in.Drifts,
			pi:        &placeIndex{fs: &setFilters{}},
			encoded:   func() (string, *evPlace) { return "", nil },
			unchecked: func() string { return "" },
			ps: []evPlace{{
				mock:      "mock-view",
				name:      "mock-view body.code",
				state:     stateBefore,
				otherTest: true,
				t: &placeText{
					rec:   &readerText{x: x, text: recMid + " note-" + liveMid},
					live:  &readerText{x: x, text: "other"},
					views: []*readerText{{x: x, text: liveMid}},
				},
			}},
		}
		if d, ok := dcStandalone.oneMintedID("body.id", bare, rec, live, textReading{At: bare, Rec: rec, Live: live}); ok && d.Outcome == OutcomeFresh {
			t.Fatalf("served view holding standalone middle group in both runs was minted whole: %+v", d)
		}

		dcUnreadView := &decider{
			in:        in,
			x:         x,
			dr:        in.Drifts,
			pi:        &placeIndex{fs: &setFilters{}},
			encoded:   func() (string, *evPlace) { return "", nil },
			unchecked: func() string { return "" },
			ps: []evPlace{{
				mock:      "mock-view-unread",
				name:      "mock-view-unread",
				state:     stateBefore,
				otherTest: true,
				t: &placeText{
					rec:   &readerText{x: x, text: "clean"},
					live:  &readerText{x: x, text: "clean"},
					views: []*readerText{x.textOf(Raw{mock: "mock-view-unread"})},
				},
			}},
		}
		d, ok := dcUnreadView.oneMintedID("body.id", bare, rec, live, textReading{At: bare, Rec: rec, Live: live})
		if !ok || d.Outcome != OutcomeRefused || d.Refusal == nil || d.Refusal.Kind != RefusalUnread {
			t.Fatalf("oneMintedID with unread view = (%+v, %v); want RefusalUnread", d, ok)
		}
	})
}

// MergeVariable preserves Format from the binding side.
func TestMergeVariable_PreservesFormat(t *testing.T) {
	useOnly := models.MockVariable{
		Recorded: guardRec,
		Use:      []string{"body.ref"},
	}
	bindSide := models.MockVariable{
		Recorded: guardRec,
		Bind:     "body.id",
		Format:   models.VariableFormatUUID4,
	}
	merged := MergeVariable(useOnly, bindSide)
	if merged.Format != models.VariableFormatUUID4 || merged.Bind != "body.id" {
		t.Fatalf("MergeVariable dropped Format: %+v", merged)
	}
}
