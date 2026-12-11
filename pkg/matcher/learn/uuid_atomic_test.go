package learn

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
)

// A minted RFC 4122 v4 UUID is one atomic 128-bit value, never five
// independent words. In api-server's test set (~7,000 UUIDs), 83% of all
// 4,096 values of a v4 UUID's 12-bit version group ("4xxx", word #2)
// already stand in earlier mocks, causing random RefusalUnknown failures
// on TestTestSuiteAssertionTypes (entity_id) and TestBranchList (appId)
// whenever both runs' 4-hex words appear in unrelated earlier mocks or an
// earlier mock's view is unstated.
func TestOutcomeOpaqueUUIDIsAtomicDespiteCollidingShortGroups(t *testing.T) {
	const (
		rec    = "ed35a78f-905c-48d1-bc3d-a07311678c73"
		live   = "3f0c9a12-7e6d-4b8a-9e21-5c6d7e8f9a0b"
		holdsR = "b0fd3b58-3ff5-48d1-a1b2-c3d4e5f60718"
		holdsF = "9e9e9e9e-77aa-4b8a-b2c3-d4e5f6071829"
	)

	// Repro 1 (TestTestSuiteAssertionTypes entity_id): both runs' 4-hex
	// word #2 collide at two unrelated earlier mocks from earlier tests.
	bothEarlier := append(
		oServed("mock-2624", true, false, Request, oText("body.docs.msgs.0.appId", holdsR), "aaaa1111-2222-4c00-8333-444455556666", 0),
		oServed("mock-2625", true, false, Request, oText("body.cmd.filter.appId", "c1ae4c69-77aa-4c00-82c3-d4e5f6071829"), holdsF, 0)...,
	)
	ds := Decide(oInput("body.cmd.query.entity_id", rec, live, bothEarlier, nil))
	if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != rec || ds[0].Full != live {
		t.Fatalf("api-server entity_id repro (both runs' word #2 in earlier mocks): %s; want one fresh atomic UUID at Word -1", oDescribe(ds))
	}

	// Repro 2 (TestBranchList appId): set recording served with two views
	// (ServedChanged, neither holding the whole UUID) holding R's 4-hex word #2
	// inside another UUID, plus an untimed set recording holding R's 4-hex word #2
	// beside a second recording holding F's 4-hex word #2.
	setRec := receiveOf("mock-31", holdsR, oAt.Add(-time.Minute))
	setRec.Spec.ResTimestampMock = time.Time{}
	setOther := receiveOf("mock-31", "0f1e2d3c-5b6a-4978-8a9b-cdef01234567", oAt.Add(-time.Minute))
	setOther.Spec.ResTimestampMock = time.Time{}
	setView2 := receiveOf("mock-31", "c0de0000-1111-4c00-8222-333344445555", oAt.Add(-time.Minute))
	setView2.Spec.ResTimestampMock = time.Time{}
	in := oInput("body.docs.msgs.0.appId", rec, live, nil, nil)
	in.Given = func() ([]GivenPlaces, error) {
		dc := clockedDrifts()
		x := dc.RawOf(setRec, true).ServedAs(1).ServedChanged(dc.RawOf(setOther, true), dc.RawOf(setView2, true))
		return []GivenPlaces{PlacesOf(x)}, nil
	}
	ds = Decide(in)
	if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != rec || ds[0].Full != live {
		t.Fatalf("api-server appId repro (set recording with two views holding word #2): %s; want one fresh atomic UUID at Word -1", oDescribe(ds))
	}

	// Earlier 4-hex value at body.code ("48d1" -> "4b8a") must NOT bind to
	// the version group of an opaque v4 UUID.
	shortCode := oCarried("mock-48", "body.code", "48d1", "4b8a", 2*time.Second, time.Second, 1)
	ds = Decide(oInput("body.docs.msgs.0.appId", rec, live, []Earlier{shortCode}, nil))
	if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 {
		t.Fatalf("earlier 4-hex body.code beside opaque v4 UUID: %s; want one fresh atomic UUID (must not bind word #2)", oDescribe(ds))
	}

	// >= 32-bit fail-closed guard: an earlier place holding the UUID's 32-bit
	// or 48-bit group without holding the whole UUID must still fail closed,
	// including when the long group appears on the recorded side only (which
	// must emit a refused-conflict word decision, never one whole-leaf fresh).
	for _, tc := range []struct {
		name, r, f   string
		wantConflict bool
		conflictWord int
	}{
		{"32-bit group in earlier exchange", "lead ed35a78f", "lead 3f0c9a12", false, -1},
		{"48-bit group in earlier exchange", "tail a07311678c73", "tail 5c6d7e8f9a0b", false, -1},
		{"32-bit group in earlier exchange (R only)", "lead ed35a78f", "lead 00000000", true, 0},
		{"48-bit group in earlier exchange (R only)", "tail a07311678c73", "tail 000000000000", true, 4},
	} {
		longPlace := oCarried("mock-50", "body.ref", tc.r, tc.f, 2*time.Second, time.Second, 1)
		ds := Decide(oInput("body.docs.msgs.0.appId", rec, live, []Earlier{longPlace}, nil))
		if len(ds) == 1 && ds[0].Outcome == OutcomeFresh && ds[0].At.Word == -1 {
			t.Errorf("%s: collapsed to atomic fresh %s; must fail closed to word rules", tc.name, oDescribe(ds))
			continue
		}
		if tc.wantConflict {
			var gotConflict bool
			for _, d := range ds {
				if d.At.Word == tc.conflictWord && d.Refusal != nil && d.Refusal.Kind == RefusalConflict {
					gotConflict = true
				}
			}
			if !gotConflict {
				t.Errorf("%s: got %s; want RefusalConflict at word %d", tc.name, oDescribe(ds), tc.conflictWord)
			}
		}
	}

	// >= 32-bit fail-closed guard in a set recording (outside mock).
	longSet := receiveOf("mock-51", "owner 3f0c9a12 "+holdsR, oAt.Add(-time.Minute))
	longSet.Spec.ResTimestampMock = time.Time{}
	inLong := oInput("body.docs.msgs.0.appId", rec, live, nil, nil)
	inLong.Given = func() ([]GivenPlaces, error) {
		return []GivenPlaces{PlacesOf(clockedDrifts().RawOf(longSet, true).ServedAs(1).ServedAsRecorded())}, nil
	}
	ds = Decide(inLong)
	if len(ds) == 1 && ds[0].Outcome == OutcomeFresh && ds[0].At.Word == -1 {
		t.Errorf("32-bit group in set recording: collapsed to atomic fresh %s; must fail closed", oDescribe(ds))
	}
}

// Silent 1-in-4096 freeze: when R and F happen to share word #2 ("48d1"),
// splitting the UUID into words leaves word #2 constant so the next replay
// fails. Treating the opaque v4 UUID atomically binds the whole UUID.
func TestOutcomeOpaqueUUIDSilentWord2FreezeAndUppercase(t *testing.T) {
	const (
		rec  = "1111aaaa-2222-48d1-9444-444455556666"
		live = "9999cccc-7777-48d1-8888-000011112222" // same word #2 "48d1"
	)
	ds := Decide(oInput("body.cmd.query.entity_id", rec, live, nil, nil))
	if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != rec || ds[0].Full != live {
		t.Fatalf("silent 1-in-4096 word #2 freeze: %s; want one fresh atomic UUID at Word -1", oDescribe(ds))
	}

	// Uppercase UUIDs with colliding word #2 in both runs.
	recUp, liveUp := strings.ToUpper(rec), strings.ToUpper("9999cccc-7777-4a2e-8888-000011112222")
	bothUp := append(
		oServed("mock-60", true, false, Request, oText("body.a", "B0FD3B58-3FF5-48D1-A1B2-C3D4E5F60718"), "AAAA1111-2222-4C00-8333-444455556666", 0),
		oServed("mock-61", true, false, Request, oText("body.b", "C1AE4C69-77AA-4C00-82C3-D4E5F6071829"), "9E9E9E9E-77AA-4A2E-B2C3-D4E5F6071829", 0)...,
	)
	ds = Decide(oInput("body.cmd.query.entity_id", recUp, liveUp, bothUp, nil))
	if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || ds[0].Recorded != recUp || ds[0].Full != liveUp {
		t.Fatalf("uppercase UUID beside colliding 4-hex groups: %s; want one fresh atomic UUID", oDescribe(ds))
	}
}

// Embedded opaque UUIDs in URL paths, Location headers, and JWT sub claims
// bind and learn atomically as one token (|urltoken.<n>, |token.<n>, |jwt.sub).
func TestOutcomeOpaqueUUIDEmbeddedInURLPathLocationAndJWTSub(t *testing.T) {
	const (
		rec    = "ed35a78f-905c-48d1-bc3d-a07311678c73"
		live   = "3f0c9a12-7e6d-4b8a-9e21-5c6d7e8f9a0b"
		holdsR = "b0fd3b58-3ff5-48d1-a1b2-c3d4e5f60718"
		holdsF = "9e9e9e9e-77aa-4b8a-b2c3-d4e5f6071829"
	)
	bothEarlier := append(
		oServed("mock-70", true, false, Request, oText("body.a", holdsR), "aaaa1111-2222-4c00-8333-444455556666", 0),
		oServed("mock-71", true, false, Request, oText("body.b", "c1ae4c69-77aa-4c00-82c3-d4e5f6071829"), holdsF, 0)...,
	)

	// 1. Fresh UUID embedded inside a URL path with colliding 4-hex words.
	ds := Decide(oInput("body.path", "/v1/suites/"+rec+"/versions", "/v1/suites/"+live+"/versions", bothEarlier, nil))
	if len(ds) != 1 || ds[0].Outcome != OutcomeFresh || ds[0].At.Word != -1 || addrSuffix(ds[0].At) != "|urltoken.2" || ds[0].Recorded != rec || ds[0].Full != live {
		t.Fatalf("fresh UUID in URL path: %s (suffix %q); want one fresh UUID at |urltoken.2", oDescribe(ds), func() string {
			if len(ds) > 0 {
				return addrSuffix(ds[0].At)
			}
			return ""
		}())
	}

	// 2. UUID copied from an earlier Location header into a whole-leaf field.
	locR := "https://app.keploy.io/suites/" + rec
	locF := "https://app.keploy.io/suites/" + live
	ds = Decide(oInput("body.cmd.query.entity_id", rec, live, oSent(locR, locF), nil))
	if len(ds) != 1 || ds[0].Outcome != OutcomeValue || ds[0].At.Word != -1 || ds[0].From.Mock != "mock-0" || addrSuffix(ds[0].FromAt) != "|urltoken.5" {
		t.Fatalf("UUID copied from Location header: %s (fromAt %q); want Value bound whole at mock-0 |urltoken.5", oDescribe(ds), func() string {
			if len(ds) > 0 {
				return ds[0].FromAt.String()
			}
			return ""
		}())
	}

	// 3. UUID copied from an earlier incoming client JWT sub claim.
	makeJWT := func(sub string) string {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
		p := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + sub + `","role":"admin"}`))
		return "Bearer " + h + "." + p + ".c2lnbmF0dXJlMTIzNDU2Nzg5MDEyMzQ1Njc4OTAxMjM"
	}
	jwtEarlier := []Earlier{{
		Mock:        "test-case-1",
		Own:         true,
		Given:       true,
		incoming:    true,
		arrivedRec:  oAt.Add(-time.Second),
		arrivedLive: oAt.Add(-time.Second),
		Seen: []Seen{{
			Side:  Request,
			Leaf:  oText("header.Authorization", makeJWT(rec)),
			Live:  makeJWT(live),
			Place: "header.Authorization",
		}},
	}}
	ds = Decide(oInput("body.cmd.query.entity_id", rec, live, jwtEarlier, nil))
	if len(ds) != 1 || ds[0].Outcome != OutcomeValue || ds[0].At.Word != -1 || ds[0].From.Mock != "test-case-1" || addrSuffix(ds[0].FromAt) != "|jwt.sub" {
		t.Fatalf("UUID copied from JWT sub claim: %s (fromAt %q); want Value bound whole at test-case-1 |jwt.sub", oDescribe(ds), func() string {
			if len(ds) > 0 {
				return ds[0].FromAt.String()
			}
			return ""
		}())
	}
}

// Time-ordered UUIDs (v1, v6, v7), nil/max UUIDs, non-RFC-variant UUIDs,
// and counter-style fake UUIDs must NOT be treated as opaque atomic UUIDs.
func TestOutcomeNonOpaqueUUIDsStayOnInstantOrWordRules(t *testing.T) {
	// 1. Time-ordered v1 and v7 stay on the instant path (not opaque fresh).
	for _, tc := range []struct {
		name, rec, live string
	}{
		{"UUID v1", "1ef8c1a2-5b3c-11ef-8def-0242ac120002", "20a0d2b3-5b3c-11ef-9abc-0242ac120003"},
		{"UUID v7", "01928f3e-5b3c-7abc-8def-0242ac120002", "01928f40-5b3c-7def-9abc-0242ac120003"},
	} {
		ds := Decide(oInput("body.id", tc.rec, tc.live, nil, nil))
		if len(ds) == 1 && ds[0].Outcome == OutcomeFresh && ds[0].At.Word == -1 && ds[0].Recorded == tc.rec {
			t.Errorf("%s was collapsed as opaque fresh %s; must stay on instant path", tc.name, oDescribe(ds))
		}
	}

	// 2. UUID v6, non-RFC variant, nil/max, and counter-style fake v4 UUIDs
	// must NOT bypass word-level refusal when earlier mocks hold colliding
	// 4-hex words in both runs.
	for _, tc := range []struct {
		name, rec, live, holdsR, holdsF string
	}{
		{
			"UUID v6",
			"1ef8c1a2-5b3c-68d1-8def-0242ac120002",
			"99a0d2b3-77aa-6b8a-9abc-5c6d7e8f9a0b",
			"b0fd3b58-3ff5-68d1-a1b2-c3d4e5f60718",
			"9e9e9e9e-77aa-6b8a-b2c3-d4e5f6071829",
		},
		{
			"non-RFC variant nibble 0",
			"ed35a78f-905c-48d1-0c3d-a07311678c73",
			"3f0c9a12-7e6d-4b8a-0e21-5c6d7e8f9a0b",
			"b0fd3b58-3ff5-48d1-a1b2-c3d4e5f60718",
			"9e9e9e9e-77aa-4b8a-b2c3-d4e5f6071829",
		},
		{
			"non-RFC variant nibble f",
			"ed35a78f-905c-48d1-fc3d-a07311678c73",
			"3f0c9a12-7e6d-4b8a-fe21-5c6d7e8f9a0b",
			"b0fd3b58-3ff5-48d1-a1b2-c3d4e5f60718",
			"9e9e9e9e-77aa-4b8a-b2c3-d4e5f6071829",
		},
		{
			"nil vs max UUID",
			"00000000-0000-0000-0000-000000000000",
			"ffffffff-ffff-ffff-ffff-ffffffffffff",
			"b0fd3b58-3ff5-0000-a1b2-c3d4e5f60718",
			"9e9e9e9e-77aa-ffff-b2c3-d4e5f6071829",
		},
		{
			"counter-style fake v4 UUID (single group)",
			"00000000-0000-4000-8000-000000000001",
			"00000000-0000-4000-8000-000000000002",
			"b0fd3b58-3ff5-4000-a1b2-000000000001",
			"9e9e9e9e-77aa-4000-b2c3-000000000002",
		},
		{
			"counter-style fake v4 UUID (multi-group low entropy)",
			"00000001-0000-48d1-8000-000000000001",
			"00000002-0000-4b8a-8000-000000000002",
			"b0fd3b58-3ff5-48d1-a1b2-c3d4e5f60718",
			"9e9e9e9e-77aa-4b8a-b2c3-d4e5f6071829",
		},
		{
			"counter-style fake v4 UUID (all five groups differ, 20 bits < 64)",
			"00000001-0001-48d1-8001-000000000001",
			"00000002-0002-4b8a-8002-000000000002",
			"b0fd3b58-3ff5-48d1-a1b2-c3d4e5f60718",
			"9e9e9e9e-77aa-4b8a-b2c3-d4e5f6071829",
		},
	} {
		both := append(
			oServed("mock-80", true, false, Request, oText("body.a", tc.holdsR), "aaaa1111-2222-4c00-8333-444455556666", 0),
			oServed("mock-81", true, false, Request, oText("body.b", "c1ae4c69-77aa-4c00-82c3-d4e5f6071829"), tc.holdsF, 0)...,
		)
		ds := Decide(oInput("body.id", tc.rec, tc.live, both, nil))
		if len(ds) == 1 && ds[0].Outcome == OutcomeFresh && ds[0].At.Word == -1 {
			t.Errorf("%s: collapsed to atomic fresh %s; must stay on word rules and refuse colliding words", tc.name, oDescribe(ds))
		}
	}
}

// ClassifyFollowing (HTTP / Postgres learner) parity: an opaque RFC 4122 v4
// UUID whose 4-hex word #2 collides in both runs' earlier served mocks is
// learned as noise, while a >= 32-bit collision still fails closed.
func TestClassifyFollowingOpaqueUUIDIgnoresShortWordCollisions(t *testing.T) {
	const (
		p      = "body.appId"
		rec    = "ed35a78f-905c-48d1-bc3d-a07311678c73"
		live   = "3f0c9a12-7e6d-4b8a-9e21-5c6d7e8f9a0b"
		holdsR = "b0fd3b58-3ff5-48d1-a1b2-c3d4e5f60718"
		holdsF = "9e9e9e9e-77aa-4b8a-b2c3-d4e5f6071829"
	)
	before := r1Insert.Add(-time.Minute)
	src := func(name, id string) Raw {
		m := receiveOf(name, id, before)
		m.Spec.ResTimestampMock = before.Add(time.Second)
		return clockedDrifts().RawOf(m, true).ServedAs(1).ServedAsRecorded()
	}
	dc := clockedDrifts()
	ln := ClassifyFollowing(dc, []string{p}, strLeaf(p, live), strLeaf(p, rec), r1Insert, nil,
		[]Raw{src("mock-90", holdsR).OfAnotherTest(), src("mock-91", holdsF).OfAnotherTest()}, nil, nil, nil)[0]
	if ln.Kind != KindNoise {
		t.Fatalf("ClassifyFollowing opaque v4 UUID with both runs' word #2 in earlier mocks: %s (%s); want KindNoise", ln.Kind, ln.Why)
	}

	// >= 32-bit group collision in both runs still fails closed in ClassifyFollowing.
	lnLong := ClassifyFollowing(clockedDrifts(), []string{p}, strLeaf(p, live), strLeaf(p, rec), r1Insert, nil,
		[]Raw{src("mock-92", "owner ed35a78f").OfAnotherTest(), src("mock-93", "owner 3f0c9a12").OfAnotherTest()}, nil, nil, nil)[0]
	if lnLong.Kind != KindUnaccounted {
		t.Fatalf("ClassifyFollowing opaque v4 UUID with 32-bit group in earlier mocks: %s (%s); want KindUnaccounted", lnLong.Kind, lnLong.Why)
	}

	// ServedChanged and earlier co-drifting field holding only the 4-hex short
	// words ("48d1" -> "4b8a") must not trigger piece-based false refusals in
	// ClassifyFollowing or ClassifyGiven, while a >= 32-bit co-drift still
	// fails closed.
	changedMock := func(name, recVal, liveVal string) Raw {
		m := receiveOf(name, recVal, before)
		m.Spec.ResTimestampMock = before.Add(time.Second)
		liveM := receiveOf(name, liveVal, before)
		liveM.Spec.ResTimestampMock = before.Add(time.Second)
		return clockedDrifts().RawOf(m, true).ServedAs(1).ServedChanged(clockedDrifts().RawOf(liveM, true))
	}
	lnChanged := ClassifyFollowing(clockedDrifts(), []string{p}, strLeaf(p, live), strLeaf(p, rec), r1Insert, nil,
		[]Raw{changedMock("mock-94", holdsR, holdsF)}, nil, nil, nil)[0]
	if lnChanged.Kind != KindNoise {
		t.Fatalf("ClassifyFollowing with ServedChanged unrelated UUID sharing word #2: %s (%s); want KindNoise", lnChanged.Kind, lnChanged.Why)
	}
	earlierShort := []Earlier{{
		Mock:    "mock-95",
		At:      before,
		Payload: payloadOf("mock-95", before),
		Own:     true,
		Seen:    []Seen{{Side: Request, Leaf: Leaf{Path: "body.code", Type: String, Value: "48d1"}, Live: "4b8a"}},
	}}
	lnPiece := ClassifyFollowing(clockedDrifts(), []string{p}, strLeaf(p, live), strLeaf(p, rec), r1Insert, earlierShort, nil, nil, nil, nil)[0]
	if lnPiece.Kind != KindNoise {
		t.Fatalf("ClassifyFollowing with earlier body.code 48d1->4b8a matching UUID word #2: %s (%s); want KindNoise", lnPiece.Kind, lnPiece.Why)
	}
	lnGiven := ClassifyGiven(clockedDrifts(), []string{p}, strLeaf(p, live), strLeaf(p, rec), r1Insert, earlierShort, nil, nil, nil, nil)[0]
	if lnGiven.Kind != KindNoise {
		t.Fatalf("ClassifyGiven with earlier body.code 48d1->4b8a matching UUID word #2: %s (%s); want KindNoise", lnGiven.Kind, lnGiven.Why)
	}
	earlierLong := []Earlier{{
		Mock:    "mock-96",
		At:      before,
		Payload: payloadOf("mock-96", before),
		Own:     true,
		Seen:    []Seen{{Side: Request, Leaf: Leaf{Path: "body.owner", Type: String, Value: "ed35a78f"}, Live: "3f0c9a12"}},
	}}
	lnPieceLong := ClassifyFollowing(clockedDrifts(), []string{p}, strLeaf(p, live), strLeaf(p, rec), r1Insert, earlierLong, nil, nil, nil, nil)[0]
	if lnPieceLong.Kind != KindVariable || lnPieceLong.From.Path != "body.owner" {
		t.Fatalf("ClassifyFollowing with earlier 32-bit group co-drift: %s from %s (%s); want KindVariable from body.owner", lnPieceLong.Kind, lnPieceLong.From.Path, lnPieceLong.Why)
	}
}

// Duplicate embedded opaque UUIDs in one text get distinct token steps
// (|urltoken.1 and |urltoken.3) rather than both collapsing onto the first
// occurrence, so the second occurrence binds to the first and replay rewrites
// both positions cleanly.
func TestOutcomeDuplicateEmbeddedOpaqueUUIDGetsDistinctTokenSteps(t *testing.T) {
	const (
		recU  = "ed35a78f-905c-48d1-bc3d-a07311678c73"
		liveU = "3f0c9a12-7e6d-4b8a-9e21-5c6d7e8f9a0b"
	)
	recPath := "/users/" + recU + "/members/" + recU
	livePath := "/users/" + liveU + "/members/" + liveU
	in := oInput("body.path", recPath, livePath, nil, nil)
	in.PlaceOf = func(l Leaf, _ bool) (string, bool) { return VarPlace(l, true) }
	ds := Decide(in)
	if len(ds) != 2 {
		t.Fatalf("duplicate embedded UUID: got %d decisions (%s); want 2", len(ds), oDescribe(ds))
	}
	if ds[0].Outcome != OutcomeFresh || ds[0].At.String() != "body.path|urltoken.1" {
		t.Fatalf("first occurrence: got %v (%s); want OutcomeFresh at body.path|urltoken.1", ds[0].Outcome, ds[0].At)
	}
	if ds[1].Outcome != OutcomeValue || ds[1].At.String() != "body.path|urltoken.3" || ds[1].FromAt.String() != "body.path|urltoken.1" {
		t.Fatalf("second occurrence: got %v at %s from %s; want OutcomeValue at body.path|urltoken.3 from body.path|urltoken.1", ds[1].Outcome, ds[1].At, ds[1].FromAt)
	}
	out, ok := ds[0].At.ReplaceWord(livePath, recU)
	if !ok {
		t.Fatalf("ReplaceWord on first occurrence failed")
	}
	out, ok = ds[1].At.ReplaceWord(out, recU)
	if !ok || out != recPath {
		t.Fatalf("ReplaceWord on both occurrences = %q (ok=%v); want %q", out, ok, recPath)
	}
}

// A non-zero sub-slice reading (e.g. text trailing an opened JWT in the same
// leaf) never computes token indices relative to the sub-slice and attaches
// them to the leaf address.
func TestOutcomeOpaqueUUIDAfterOpenedSpanNeverMisindexesLeaf(t *testing.T) {
	const (
		recU  = "ed35a78f-905c-48d1-bc3d-a07311678c73"
		liveU = "3f0c9a12-7e6d-4b8a-9e21-5c6d7e8f9a0b"
	)
	mkJWT := func(sub, sig string) string {
		enc := base64.RawURLEncoding.EncodeToString
		return enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc([]byte(`{"sub":"`+sub+`"}`)) + "." + sig
	}
	recLeaf := mkJWT("alice", "sigAAAAAAAAAAAAAAAAAA") + " " + recU
	liveLeaf := mkJWT("alice", "sigBBBBBBBBBBBBBBBBBB") + " " + liveU
	ds := Decide(oInput("header.X-Auth", recLeaf, liveLeaf, nil, nil))
	for _, d := range ds {
		if d.At.Word < 0 && len(d.At.Steps) > 0 && d.At.Steps[len(d.At.Steps)-1] != variables.StepJWTSig {
			gotR, okR := d.At.WordOf(recLeaf)
			gotL, okL := d.At.WordOf(liveLeaf)
			if !okR || !okL || gotR != d.Recorded || gotL != d.Full {
				t.Fatalf("misindexed sub-slice decision %s: WordOf(rec)=%q(%v) WordOf(live)=%q(%v), want (%q, %q)",
					d.At, gotR, okR, gotL, okL, d.Recorded, d.Full)
			}
		}
	}
}

// A prefixed minted RFC 4122 v4 UUID ("apps/<uuid>") copied as a bare UUID
// ("<uuid>") in another field of the same call binds to the minted field's
// |urltoken.1 step rather than staying an independent fresh variable, and
// refuses as RefusalTwoSources if round F sends a different UUID at the copy.
func TestMintedPrefixedOpaqueUUIDBindsBareCopy(t *testing.T) {
	const (
		uRec   = "ed35a78f-905c-48d1-bc3d-a07311678c73"
		uLive  = "3f0c9a12-7e6d-4b8a-9e21-5c6d7e8f9a0b"
		uOther = "9b1d6c2e-41f0-4a7b-8c3d-2e5f6a7b8c9d"
		pRec   = "apps/" + uRec
		pLive  = "apps/" + uLive
	)
	f := models.MintedForm{Prefix: "apps/", MinLen: 41, MaxLen: 41}
	for _, refFirst := range []bool{false, true} {
		in, ref := mCopyInput(pRec, pLive, uRec, uLive, refFirst)
		in.PlaceOf = func(l Leaf, _ bool) (string, bool) { return VarPlace(l, true) }
		in.Source = mMintedAs(mPath, f)
		ds := Decide(in)
		var found bool
		for _, d := range ds {
			if mAtPath(d) != ref {
				continue
			}
			found = true
			if d.Outcome != OutcomeValue || d.FromAt.String() != mPath+"|urltoken.1" || d.From.Whole {
				t.Fatalf("refFirst=%v matching copy: got %v from %s whole=%v; want OutcomeValue from %s|urltoken.1 whole=false",
					refFirst, d.Outcome, d.FromAt, d.From.Whole, mPath)
			}
		}
		if !found {
			t.Fatalf("refFirst=%v matching copy: no decision at %s (%s)", refFirst, ref, oDescribe(ds))
		}

		inBad, refBad := mCopyInput(pRec, pLive, uRec, uOther, refFirst)
		inBad.PlaceOf = func(l Leaf, _ bool) (string, bool) { return VarPlace(l, true) }
		inBad.Source = mMintedAs(mPath, f)
		dsBad := Decide(inBad)
		var refused bool
		for _, d := range dsBad {
			if mAtPath(d) != refBad {
				continue
			}
			if d.Refusal == nil || d.Refusal.Kind != RefusalTwoSources {
				t.Fatalf("FALSE GREEN: refFirst=%v diverging copy: got %s; want RefusalTwoSources", refFirst, oDescribe([]Decision{d}))
			}
			refused = true
		}
		if !refused {
			t.Fatalf("refFirst=%v diverging copy: no refusal at %s (%s)", refFirst, refBad, oDescribe(dsBad))
		}
	}
}

// Direct unit checks on opaqueUUIDPair covering RFC 4122 versions, variant
// nibbles, entropy floor, case folding, and non-UUID shapes.
func TestOpaqueUUIDPair(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rec, live string
		want      bool
	}{
		{"v4 random lowercase", "ed35a78f-905c-48d1-bc3d-a07311678c73", "3f0c9a12-7e6d-4b8a-9e21-5c6d7e8f9a0b", true},
		{"v4 random uppercase", "ED35A78F-905C-48D1-BC3D-A07311678C73", "3F0C9A12-7E6D-4B8A-9E21-5C6D7E8F9A0B", true},
		{"v4 shared word 2 (1-in-4096 freeze)", "1111aaaa-2222-48d1-9444-444455556666", "9999cccc-7777-48d1-8888-000011112222", true},
		{"v3 MD5 hash", "ed35a78f-905c-38d1-8c3d-a07311678c73", "3f0c9a12-7e6d-3b8a-9e21-5c6d7e8f9a0b", true},
		{"v5 SHA-1 hash", "ed35a78f-905c-58d1-ac3d-a07311678c73", "3f0c9a12-7e6d-5b8a-be21-5c6d7e8f9a0b", true},
		{"v8 custom RFC 9562", "ed35a78f-905c-88d1-8c3d-a07311678c73", "3f0c9a12-7e6d-8b8a-9e21-5c6d7e8f9a0b", true},
		{"v1 time-ordered rejected", "1ef8c1a2-5b3c-11ef-8def-0242ac120002", "99a0d2b3-77aa-12ab-9abc-5c6d7e8f9a0b", false},
		{"v6 time-ordered rejected", "1ef8c1a2-5b3c-61ef-8def-0242ac120002", "99a0d2b3-77aa-62ab-9abc-5c6d7e8f9a0b", false},
		{"v7 time-ordered rejected", "01928f3e-5b3c-7abc-8def-0242ac120002", "99a0d2b3-77aa-7def-9abc-5c6d7e8f9a0b", false},
		{"non-RFC variant 0 rejected", "ed35a78f-905c-48d1-0c3d-a07311678c73", "3f0c9a12-7e6d-4b8a-0e21-5c6d7e8f9a0b", false},
		{"non-RFC variant c rejected", "ed35a78f-905c-48d1-cc3d-a07311678c73", "3f0c9a12-7e6d-4b8a-ce21-5c6d7e8f9a0b", false},
		{"nil vs max rejected", "00000000-0000-0000-0000-000000000000", "ffffffff-ffff-ffff-ffff-ffffffffffff", false},
		{"counter-style fake v4 rejected", "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", false},
		{"multi-group counter v4 rejected", "00000001-0000-48d1-8000-000000000001", "00000002-0000-4b8a-8000-000000000002", false},
		{"all-groups low-entropy counter v4 rejected (20 bits)", "00000001-0001-4001-8001-000000000001", "00000002-0002-4002-8002-000000000002", false},
		{"below 64-bit floor rejected (60 bits, all 5 groups differ)", "0000aaaa-00aa-40aa-80aa-0000000aaaaa", "0000bbbb-00bb-40bb-80bb-0000000bbbbb", false},
		{"at 64-bit floor accepted (64 bits, all 5 groups differ)", "0000aaaa-00aa-40aa-80aa-000000aaaaaa", "0000bbbb-00bb-40bb-80bb-000000bbbbbb", true},
		{"case-only flip rejected (0 entropy)", "ed35a78f-905c-48d1-bc3d-a07311678c73", "ED35A78F-905C-48D1-BC3D-A07311678C73", false},
		{"v4 kept 32-bit group 0 rejected", "ed35a78f-905c-48d1-bc3d-a07311678c73", "ed35a78f-7e6d-4b8a-9e21-5c6d7e8f9a0b", false},
		{"v4 kept 48-bit group 4 rejected", "ed35a78f-905c-48d1-bc3d-a07311678c73", "3f0c9a12-7e6d-4b8a-9e21-a07311678c73", false},
		{"version mismatch v4 vs v5 rejected", "ed35a78f-905c-48d1-bc3d-a07311678c73", "3f0c9a12-7e6d-5b8a-9e21-5c6d7e8f9a0b", false},
		// Constant middle 48 bits (3 equal short groups) or 32 bits (2 equal short groups) rejected.
		{"v4 constant middle 48 bits zeros rejected", "1a2b3c4d-0000-4000-8000-5e6f7a8b9c0d", "9f8e7d6c-0000-4000-8000-0a1b2c3d4e5f", false},
		{"v4 constant middle 48 bits non-zero rejected", "1a2b3c4d-7e6d-48d1-bc3d-5e6f7a8b9c0d", "9f8e7d6c-7e6d-48d1-bc3d-0a1b2c3d4e5f", false},
		{"v4 two equal short groups (1 and 2) rejected", "1a2b3c4d-7e6d-48d1-bc3d-5e6f7a8b9c0d", "9f8e7d6c-7e6d-48d1-9e21-0a1b2c3d4e5f", false},
		{"v4 two equal short groups (1 and 3) rejected", "1a2b3c4d-7e6d-48d1-bc3d-5e6f7a8b9c0d", "9f8e7d6c-7e6d-4b8a-bc3d-0a1b2c3d4e5f", false},
		{"v4 two equal short groups (2 and 3, mixed case) rejected", "1a2b3c4d-905c-48d1-bc3d-5e6f7a8b9c0d", "9f8e7d6c-7e6d-48D1-BC3D-0a1b2c3d4e5f", false},
		// Non-canonical separators and wrappers rejected.
		{"underscore separators rejected", "ed35a78f_905c_48d1_bc3d_a07311678c73", "3f0c9a12_7e6d_4b8a_9e21_5c6d7e8f9a0b", false},
		{"colon separators rejected", "ed35a78f:905c:48d1:bc3d:a07311678c73", "3f0c9a12:7e6d:4b8a:9e21:5c6d7e8f9a0b", false},
		{"space separators rejected", "ed35a78f 905c 48d1 bc3d a07311678c73", "3f0c9a12 7e6d 4b8a 9e21 5c6d7e8f9a0b", false},
		{"32-hex without dashes rejected", "ed35a78f905c48d1bc3da07311678c73", "3f0c9a127e6d4b8a9e215c6d7e8f9a0b", false},
		{"braces-wrapped 38-byte form rejected", "{ed35a78f-905c-48d1-bc3d-a07311678c73}", "{3f0c9a12-7e6d-4b8a-9e21-5c6d7e8f9a0b}", false},
		{"urn prefix form rejected", "urn:uuid:ed35a78f-905c-48d1-bc3d-a07311678c73", "urn:uuid:3f0c9a12-7e6d-4b8a-9e21-5c6d7e8f9a0b", false},
	} {
		if got := opaqueUUIDPair(tc.rec, tc.live); got != tc.want {
			t.Errorf("%s: opaqueUUIDPair(%q, %q) = %v, want %v", tc.name, tc.rec, tc.live, got, tc.want)
		}
	}
}

// When another drifted leaf of the same call embeds the UUID inside a longer
// word ("x<uuid>"), oneUUID fails closed to word-by-word decisions so sameCall
// still links words 1..4 of the copy to the UUID instead of leaving the copy's
// words as independent fresh values. Conversely, a clean token-bounded copy
// ("apps/<uuid>") keeps both sides atomic.
func TestOutcomeSameCallLongerWordCopyFailsClosedToWords(t *testing.T) {
	const (
		uRec  = "6f1c0a8e-4b0a-41b2-8c3d-4e5f6a7b8c9d"
		uLive = "a2b3c4d5-e6f7-4a8b-9c0d-1e2f3a4b5c6d"
	)
	for _, refFirst := range []bool{false, true} {
		in, ref := mCopyInput(uRec, uLive, "x"+uRec, "x"+uLive, refFirst)
		in.PlaceOf = func(l Leaf, _ bool) (string, bool) { return VarPlace(l, true) }
		ds := Decide(in)
		firstPath, secondPath := mPath, ref
		if refFirst {
			firstPath, secondPath = ref, mPath
		}
		linkedUses := 0
		for _, d := range ds {
			if mAtPath(d) != secondPath {
				continue
			}
			if d.At.Word == 0 {
				if d.Outcome != OutcomeFresh {
					t.Fatalf("refFirst=%v %s#0: got %v; want OutcomeFresh", refFirst, secondPath, d.Outcome)
				}
				continue
			}
			if d.Outcome != OutcomeValue || d.From.Path != firstPath || d.FromAt.Word != d.At.Word {
				t.Fatalf("refFirst=%v %s#%d: got %v from %s#%d; want OutcomeValue from %s#%d",
					refFirst, secondPath, d.At.Word, d.Outcome, d.From.Path, d.FromAt.Word, firstPath, d.At.Word)
			}
			linkedUses++
		}
		if linkedUses != 4 {
			t.Fatalf("refFirst=%v: got %d word uses at %s; want 4 (%s)", refFirst, linkedUses, secondPath, oDescribe(ds))
		}

		// Clean token-bounded copy ("apps/<uuid>") stays atomic on both sides.
		inClean, refClean := mCopyInput(uRec, uLive, "apps/"+uRec, "apps/"+uLive, refFirst)
		inClean.PlaceOf = func(l Leaf, _ bool) (string, bool) { return VarPlace(l, true) }
		dsClean := Decide(inClean)
		var cleanUses int
		for _, d := range dsClean {
			if !refFirst && mAtPath(d) == refClean && d.Outcome == OutcomeValue && d.At.String() == refClean+"|urltoken.1" && d.From.Path == mPath && d.FromAt.Whole() {
				cleanUses++
			}
			if refFirst && mAtPath(d) == mPath && d.Outcome == OutcomeValue && d.At.Whole() && d.From.Path == refClean && d.FromAt.String() == refClean+"|urltoken.1" {
				cleanUses++
			}
		}
		if cleanUses != 1 {
			t.Fatalf("refFirst=%v clean apps/<uuid>: got %d atomic uses; want 1 (%s)", refFirst, cleanUses, oDescribe(dsClean))
		}
	}
}

// Constant middle groups (2 or 3 equal 16-bit groups) keep word-level learning
// so the constant middle stays literal and enforced at replay; non-canonical
// separators ('_', ':', ' ') also stay on word-level rules.
func TestOutcomeConstantMiddleAndNonCanonicalSeparatorsStayWordSplit(t *testing.T) {
	// Constant middle 48 bits (zeros and non-zero) and 32 bits (2 equal groups):
	// Decide must emit fresh decisions only for the differing groups, leaving
	// the shared middle groups literal (never one whole-leaf OutcomeFresh).
	for _, tc := range []struct {
		name      string
		rec, live string
		wantWords int
	}{
		{"constant middle zeros", "1a2b3c4d-0000-4000-8000-5e6f7a8b9c0d", "9f8e7d6c-0000-4000-8000-0a1b2c3d4e5f", 2},
		{"constant middle non-zero", "1a2b3c4d-7e6d-48d1-bc3d-5e6f7a8b9c0d", "9f8e7d6c-7e6d-48d1-bc3d-0a1b2c3d4e5f", 2},
		{"two equal short groups", "1a2b3c4d-7e6d-48d1-bc3d-5e6f7a8b9c0d", "9f8e7d6c-7e6d-48d1-9e21-0a1b2c3d4e5f", 3},
	} {
		ds := Decide(oInput("body.id", tc.rec, tc.live, nil, nil))
		if len(ds) != tc.wantWords {
			t.Fatalf("%s: got %d decisions (%s); want %d word-level decisions keeping shared middle literal", tc.name, len(ds), oDescribe(ds), tc.wantWords)
		}
		for _, d := range ds {
			if d.At.Word < 0 {
				t.Fatalf("%s: collapsed to whole-leaf decision %s; must stay word-split", tc.name, oDescribe(ds))
			}
		}
	}

	// Non-canonical separators ('_', ':', ' ') with colliding 4-hex words must
	// stay on word-level rules (never atomic fresh).
	const (
		holdsR = "b0fd3b58-3ff5-48d1-a1b2-c3d4e5f60718"
		holdsF = "9e9e9e9e-77aa-4b8a-b2c3-d4e5f6071829"
	)
	both := append(
		oServed("mock-82", true, false, Request, oText("body.a", holdsR), "aaaa1111-2222-4c00-8333-444455556666", 0),
		oServed("mock-83", true, false, Request, oText("body.b", "c1ae4c69-77aa-4c00-82c3-d4e5f6071829"), holdsF, 0)...,
	)
	for _, tc := range []struct {
		name, rec, live string
	}{
		{"underscore", "ed35a78f_905c_48d1_bc3d_a07311678c73", "3f0c9a12_7e6d_4b8a_9e21_5c6d7e8f9a0b"},
		{"colon", "ed35a78f:905c:48d1:bc3d:a07311678c73", "3f0c9a12:7e6d:4b8a:9e21:5c6d7e8f9a0b"},
		{"space", "ed35a78f 905c 48d1 bc3d a07311678c73", "3f0c9a12 7e6d 4b8a 9e21 5c6d7e8f9a0b"},
	} {
		ds := Decide(oInput("body.id", tc.rec, tc.live, both, nil))
		if len(ds) == 1 && ds[0].Outcome == OutcomeFresh && ds[0].At.Word == -1 {
			t.Errorf("%s separator: collapsed to atomic fresh %s; must stay word-split", tc.name, oDescribe(ds))
		}
	}
}

// Multi-short-group evidence (>= 32 bits spread over 2 or 3 short groups at one
// earlier place) fails closed in Decide and agrees with ClassifyFollowing /
// ClassifyGiven (Decide vs Classify parity).
func TestOutcomeMultiShortGroupEvidenceFailsClosedWithClassifyParity(t *testing.T) {
	const (
		rec  = "ed35a78f-905c-48d1-bc3d-a07311678c73"
		live = "3f0c9a12-7e6d-4b8a-9e21-5c6d7e8f9a0b"
	)
	before := r1Insert.Add(-time.Minute)
	for _, tc := range []struct {
		name       string
		earlierRec string
		earlierLiv string
		wantBound  int
	}{
		{"two contiguous short groups (32 bits)", "905c-48d1", "7e6d-4b8a", 2},
		{"two separated short groups (g1 and g3, 32 bits)", "x 905c y bc3d", "x 7e6d y 9e21", 2},
		{"three contiguous short groups (48 bits)", "905c-48d1-bc3d", "7e6d-4b8a-9e21", 3},
		{"three separated short groups at one place", "a 905c b 48d1 c bc3d", "a 7e6d b 4b8a c 9e21", 3},
	} {
		ev := oCarried("mock-48", "body.code", tc.earlierRec, tc.earlierLiv, 2*time.Second, time.Second, 1)
		in := oInput("body.docs.msgs.0.appId", rec, live, []Earlier{ev}, nil)
		dcSet := clockedDrifts()
		dcSet.set = newSetDerived()
		in.Drifts = dcSet
		ds := Decide(in)
		if len(ds) != 5 {
			t.Fatalf("%s Decide: got %d decisions (%s); want 5 word decisions", tc.name, len(ds), oDescribe(ds))
		}
		boundCount := 0
		for _, d := range ds {
			if d.Outcome == OutcomeValue && d.From.Mock == "mock-48" && d.From.Path == "body.code" {
				boundCount++
			}
		}
		if boundCount != tc.wantBound {
			t.Fatalf("%s Decide: bound %d words to mock-48 body.code (%s); want %d", tc.name, boundCount, oDescribe(ds), tc.wantBound)
		}

		// Parity with ClassifyFollowing and ClassifyGiven on the same evidence.
		earlierCF := []Earlier{{
			Mock:    "mock-48",
			At:      before,
			Payload: payloadOf("mock-48", before),
			Own:     true,
			Seen:    []Seen{{Side: Request, Leaf: Leaf{Path: "body.code", Type: String, Value: tc.earlierRec}, Live: tc.earlierLiv}},
		}}
		cf := ClassifyFollowing(clockedDrifts(), []string{"body.appId"}, strLeaf("body.appId", live), strLeaf("body.appId", rec), r1Insert, earlierCF, nil, nil, nil, nil)[0]
		if cf.Kind != KindVariable || cf.From.Path != "body.code" {
			t.Fatalf("%s ClassifyFollowing: got %s from %s (%s); want KindVariable from body.code (Decide parity)", tc.name, cf.Kind, cf.From.Path, cf.Why)
		}
		cg := ClassifyGiven(clockedDrifts(), []string{"body.appId"}, strLeaf("body.appId", live), strLeaf("body.appId", rec), r1Insert, earlierCF, nil, nil, nil, nil)[0]
		if cg.Kind != KindVariable || cg.From.Path != "body.code" {
			t.Fatalf("%s ClassifyGiven: got %s from %s (%s); want KindVariable from body.code (Decide parity)", tc.name, cg.Kind, cg.From.Path, cg.Why)
		}
	}

	// Standalone 2-short-group evidence in a Given set recording (no long
	// groups) must also fail closed via heldPartial.
	setShortRec := receiveOf("mock-set-short", "x 7e6d y 4b8a", oAt.Add(-time.Minute))
	setShortRec.Spec.ResTimestampMock = time.Time{}
	inSetShort := oInput("body.docs.msgs.0.appId", rec, live, nil, nil)
	dcSetShort := clockedDrifts()
	dcSetShort.set = newSetDerived()
	inSetShort.Drifts = dcSetShort
	inSetShort.Given = func() ([]GivenPlaces, error) {
		return []GivenPlaces{PlacesOf(dcSetShort.RawOf(setShortRec, true).ServedAs(1).ServedAsRecorded())}, nil
	}
	dsSetShort := Decide(inSetShort)
	if len(dsSetShort) == 1 && dsSetShort[0].Outcome == OutcomeFresh && dsSetShort[0].At.Word == -1 {
		t.Fatalf("set recording holding two standalone short groups: collapsed to atomic fresh %s; must fail closed", oDescribe(dsSetShort))
	}

	// Standalone 2-short-group evidence in a Given set recording's served view
	// (inView via ServedLive / single-view ServedChanged) or one of multiple
	// served views (inViews via multi-view ServedChanged) must also fail closed
	// via heldPartial, while a view holding the two shorts only inside unrelated
	// canonical UUIDs still collapses to one atomic fresh UUID.
	const (
		unrelatedOwnUUID   = "0f1e2d3c-5b6a-4978-8a9b-cdef01234567"
		unrelatedOtherUUID = "a0b1c2d3-1111-4222-8333-444444444444"
	)
	for _, vc := range []struct {
		name      string
		buildRaw  func(dc *DriftCache, own *models.Mock) Raw
		wantFresh bool
	}{
		{
			name: "Given set recording ServedLive view holding live g1+g2 standalone (inView)",
			buildRaw: func(dc *DriftCache, own *models.Mock) Raw {
				vm := receiveOf("mock-set-view", "x 7e6d y 4b8a", oAt.Add(-time.Minute))
				vm.Spec.ResTimestampMock = time.Time{}
				return dc.RawOf(own, true).ServedAs(1).ServedLive(dc.RawOf(vm, true))
			},
			wantFresh: false,
		},
		{
			name: "Given set recording ServedChanged single view holding live g1+g2 standalone (inView)",
			buildRaw: func(dc *DriftCache, own *models.Mock) Raw {
				vm := receiveOf("mock-set-view", "x 7e6d y 4b8a", oAt.Add(-time.Minute))
				vm.Spec.ResTimestampMock = time.Time{}
				return dc.RawOf(own, true).ServedAs(1).ServedChanged(dc.RawOf(vm, true))
			},
			wantFresh: false,
		},
		{
			name: "Given set recording ServedChanged two views with second holding live g1+g2 standalone (inViews)",
			buildRaw: func(dc *DriftCache, own *models.Mock) Raw {
				v1 := receiveOf("mock-set-view", unrelatedOtherUUID, oAt.Add(-time.Minute))
				v1.Spec.ResTimestampMock = time.Time{}
				v2 := receiveOf("mock-set-view", "x 7e6d y 4b8a", oAt.Add(-time.Minute))
				v2.Spec.ResTimestampMock = time.Time{}
				return dc.RawOf(own, true).ServedAs(1).ServedChanged(dc.RawOf(v1, true), dc.RawOf(v2, true))
			},
			wantFresh: false,
		},
		{
			name: "Given set recording ServedChanged view holding live g1+g2 inside unrelated canonical UUIDs",
			buildRaw: func(dc *DriftCache, own *models.Mock) Raw {
				vm := receiveOf("mock-set-view", "b0fd3b58-7e6d-4aaa-a1b2-c3d4e5f60718 c0ffee00-1111-4b8a-8222-333344445555", oAt.Add(-time.Minute))
				vm.Spec.ResTimestampMock = time.Time{}
				return dc.RawOf(own, true).ServedAs(1).ServedChanged(dc.RawOf(vm, true))
			},
			wantFresh: true,
		},
	} {
		ownM := receiveOf("mock-set-view", unrelatedOwnUUID, oAt.Add(-time.Minute))
		ownM.Spec.ResTimestampMock = time.Time{}
		inV := oInput("body.docs.msgs.0.appId", rec, live, nil, nil)
		dcV := clockedDrifts()
		dcV.set = newSetDerived()
		inV.Drifts = dcV
		buildRaw := vc.buildRaw
		inV.Given = func() ([]GivenPlaces, error) {
			return []GivenPlaces{PlacesOf(buildRaw(dcV, ownM))}, nil
		}
		dsV := Decide(inV)
		isWholeFresh := len(dsV) == 1 && dsV[0].Outcome == OutcomeFresh && dsV[0].At.Word == -1
		if vc.wantFresh && !isWholeFresh {
			t.Fatalf("%s: got %s; want one fresh atomic UUID at Word -1", vc.name, oDescribe(dsV))
		}
		if !vc.wantFresh && isWholeFresh {
			t.Fatalf("%s: collapsed to atomic fresh %s; must fail closed", vc.name, oDescribe(dsV))
		}
	}

	// Standalone 2-short-group evidence carried only in a derived/decoded form
	// (base64-encoded payload in an earlier leaf, absent from the raw text)
	// must still fail closed via holdsShortOutsideUUID's declared-forms scan.
	encodedLiveShorts := base64.StdEncoding.EncodeToString([]byte("x 7e6d y 4b8a"))
	evEncoded := oCarried("mock-set-b64", "body.payload", "unrelated", encodedLiveShorts, 2*time.Second, time.Second, 1)
	inEncoded := oInput("body.docs.msgs.0.appId", rec, live, []Earlier{evEncoded}, nil)
	dcEncoded := clockedDrifts()
	dcEncoded.set = newSetDerived()
	inEncoded.Drifts = dcEncoded
	if dsEnc := Decide(inEncoded); len(dsEnc) == 1 && dsEnc[0].Outcome == OutcomeFresh && dsEnc[0].At.Word == -1 {
		t.Fatalf("earlier leaf with base64-encoded standalone live g1+g2: collapsed to atomic fresh %s; must fail closed", oDescribe(dsEnc))
	}

	// Unrelated canonical UUIDs elsewhere in one recording that happen to hold
	// two of the target UUID's 16-bit short groups must NOT trip the
	// multi-short-group guard: Decide stays atomic fresh (never RefusalUnknown)
	// and agrees with ClassifyFollowing (KindNoise). Substring appearances inside
	// longer non-UUID hex words (no word boundary) must likewise be ignored.
	const (
		unrelatedLiveShorts = "b0fd3b58-7e6d-4aaa-a1b2-c3d4e5f60718 c0ffee00-1111-4b8a-8222-333344445555"
		unrelatedRecShorts  = "d4e5f607-905c-4111-9222-112233445566 e7f8091a-2233-48d1-a444-66778899aabb"
		unrelatedWithSubstr = unrelatedLiveShorts + " aa7e6dbb cc4b8add"
	)
	for _, tc := range []struct {
		name, body string
	}{
		{"Given set recording holding live g1+g2 in unrelated UUIDs", unrelatedLiveShorts},
		{"Given set recording holding rec g1+g2 in unrelated UUIDs", unrelatedRecShorts},
		{"Given set recording holding live g1+g2 in unrelated UUIDs plus mid-word substrings", unrelatedWithSubstr},
	} {
		recM := receiveOf("mock-31", tc.body, oAt.Add(-time.Minute))
		recM.Spec.ResTimestampMock = time.Time{}
		inU := oInput("body.docs.msgs.0.appId", rec, live, nil, nil)
		dcU := clockedDrifts()
		dcU.set = newSetDerived()
		inU.Drifts = dcU
		inU.Given = func() ([]GivenPlaces, error) {
			return []GivenPlaces{PlacesOf(dcU.RawOf(recM, true).ServedAs(1).ServedAsRecorded())}, nil
		}
		dsU := Decide(inU)
		if len(dsU) != 1 || dsU[0].Outcome != OutcomeFresh || dsU[0].At.Word != -1 || dsU[0].Recorded != rec || dsU[0].Full != live {
			t.Fatalf("%s: got %s; want one fresh atomic UUID at Word -1", tc.name, oDescribe(dsU))
		}
	}
	// Same unrelated-UUID pair in an in-scope Raw and in an earlier exchange leaf,
	// plus ClassifyFollowing parity (KindNoise).
	rawUnrel := receiveOf("mock-32", unrelatedLiveShorts, oAt.Add(-time.Minute))
	rawUnrel.Spec.ResTimestampMock = time.Time{}
	dcRaw := clockedDrifts()
	dcRaw.set = newSetDerived()
	inRaw := oInput("body.docs.msgs.0.appId", rec, live, nil, []Raw{dcRaw.RawOf(rawUnrel, true).ServedAs(1).ServedAsRecorded()})
	inRaw.Drifts = dcRaw
	if dsRaw := Decide(inRaw); len(dsRaw) != 1 || dsRaw[0].Outcome != OutcomeFresh || dsRaw[0].At.Word != -1 {
		t.Fatalf("in-scope Raw holding live g1+g2 in unrelated UUIDs: got %s; want one fresh atomic UUID", oDescribe(dsRaw))
	}
	evUnrel := oCarried("mock-33", "body.items", unrelatedRecShorts, unrelatedLiveShorts, 2*time.Second, time.Second, 1)
	inLeaf := oInput("body.docs.msgs.0.appId", rec, live, []Earlier{evUnrel}, nil)
	dcLeaf := clockedDrifts()
	dcLeaf.set = newSetDerived()
	inLeaf.Drifts = dcLeaf
	if dsLeaf := Decide(inLeaf); len(dsLeaf) != 1 || dsLeaf[0].Outcome != OutcomeFresh || dsLeaf[0].At.Word != -1 {
		t.Fatalf("earlier leaf holding rec+live g1+g2 in unrelated UUIDs: got %s; want one fresh atomic UUID", oDescribe(dsLeaf))
	}
	earlierUnrelCF := []Earlier{{
		Mock:    "mock-31",
		At:      before,
		Payload: payloadOf("mock-31", before),
		Own:     true,
		Seen:    []Seen{{Side: Request, Leaf: Leaf{Path: "body.items", Type: String, Value: unrelatedRecShorts}, Live: unrelatedLiveShorts}},
	}}
	if cfU := ClassifyFollowing(clockedDrifts(), []string{"body.appId"}, strLeaf("body.appId", live), strLeaf("body.appId", rec), r1Insert, earlierUnrelCF, nil, nil, nil, nil)[0]; cfU.Kind != KindNoise {
		t.Fatalf("ClassifyFollowing with unrelated UUIDs holding g1+g2: got %s (%s); want KindNoise (Decide parity)", cfU.Kind, cfU.Why)
	}
	// Same-call sibling leaf holding two unrelated canonical UUIDs sharing g1+g2
	// also stays atomic fresh.
	inSib, _ := mCopyInput(rec, live, unrelatedRecShorts, unrelatedLiveShorts, false)
	var sibAtPath []Decision
	for _, d := range Decide(inSib) {
		if mAtPath(d) == mPath {
			sibAtPath = append(sibAtPath, d)
		}
	}
	if len(sibAtPath) != 1 || sibAtPath[0].Outcome != OutcomeFresh || sibAtPath[0].At.Word != -1 || sibAtPath[0].Recorded != rec {
		t.Fatalf("same-call sibling holding unrelated UUIDs with g1+g2: got %s at %s; want 1 atomic fresh", oDescribe(sibAtPath), mPath)
	}
}

// Covers the guard's set-view check, prunedShort AND semantics on mixed
// short/long pieces, outside-UUID short-word exemption, reverse sourcesBy
// short-piece suppression, and mintedCopy with differing prefix word counts.
func TestOpaqueUUIDGuardViewsPrunedShortAndMintedPrefixDiff(t *testing.T) {
	const (
		rec  = "ed35a78f-905c-48d1-bc3d-a07311678c73"
		live = "3f0c9a12-7e6d-4b8a-9e21-5c6d7e8f9a0b"
	)
	before := r1Insert.Add(-time.Minute)

	// 1. Set-view check (p.t.views on in-scope Raw): earlier served recording
	// whose alternate view holds the 32-bit live group 0 ("3f0c9a12") without
	// holding the whole UUID must trip the guard.
	viewRec := receiveOf("mock-v1", "owner aaaa1111", oAt.Add(-time.Minute))
	viewRec.Spec.ResTimestampMock = time.Time{}
	viewLive := receiveOf("mock-v1", "owner 3f0c9a12", oAt.Add(-time.Minute))
	viewLive.Spec.ResTimestampMock = time.Time{}
	viewDC := clockedDrifts()
	viewRaw := viewDC.RawOf(viewRec, true).ServedAs(1).ServedChanged(viewDC.RawOf(viewLive, true))
	inView := oInput("body.docs.msgs.0.appId", rec, live, nil, []Raw{viewRaw})
	dsView := Decide(inView)
	if len(dsView) == 1 && dsView[0].Outcome == OutcomeFresh && dsView[0].At.Word == -1 {
		t.Fatalf("set-view holding 32-bit group: collapsed to atomic fresh %s; must fail closed", oDescribe(dsView))
	}

	// 2. Mixed short/long piece in ClassifyFollowing (sourcesBy AND vs OR):
	// earlier body.x drifts from a short group of R to a long group of F (or
	// vice versa); ClassifyFollowing must keep the variable binding.
	for _, tc := range []struct {
		name, rVal, fVal string
	}{
		{"short rec to long live", "48d1", "3f0c9a12"},
		{"long rec to short live", "a07311678c73", "4b8a"},
	} {
		earlierMix := []Earlier{{
			Mock:    "mock-mix",
			At:      before,
			Payload: payloadOf("mock-mix", before),
			Own:     true,
			Seen:    []Seen{{Side: Request, Leaf: Leaf{Path: "body.x", Type: String, Value: tc.rVal}, Live: tc.fVal}},
		}}
		ln := ClassifyFollowing(clockedDrifts(), []string{"body.appId"}, strLeaf("body.appId", live), strLeaf("body.appId", rec), r1Insert, earlierMix, nil, nil, nil, nil)[0]
		if ln.Kind != KindVariable || ln.From.Path != "body.x" {
			t.Fatalf("mixed piece %s: got %s from %s (%s); want KindVariable from body.x", tc.name, ln.Kind, ln.From.Path, ln.Why)
		}
	}

	// 3. Outside-UUID exemption in pruneOpaqueUUIDShortWords: when an earlier
	// leaf carries both an opaque UUID AND a separate token holding one of its
	// 4-hex short words (on both sides or either side alone), that short word
	// is NOT pruned on that side and a later bare echo still binds to the
	// earlier leaf.
	for _, tc := range []struct {
		name, recMeta, liveMeta string
	}{
		{"both sides outside", "tag-48d1 id=" + rec, "tag-4b8a id=" + live},
		{"rec side outside only", "tag-48d1 id=" + rec, "tag-0000 id=" + live},
		{"live side outside only", "tag-0000 id=" + rec, "tag-4b8a id=" + live},
	} {
		earlierBoth := []Earlier{{
			Mock:    "mock-out",
			At:      before,
			Payload: payloadOf("mock-out", before),
			Own:     true,
			Seen: []Seen{{
				Side: Request,
				Leaf: Leaf{Path: "body.meta", Type: String, Value: tc.recMeta},
				Live: tc.liveMeta,
			}},
		}}
		lnOut := ClassifyFollowing(clockedDrifts(), []string{"body.tag"}, strLeaf("body.tag", "4b8a"), strLeaf("body.tag", "48d1"), r1Insert, earlierBoth, nil, nil, nil, nil)[0]
		if lnOut.Kind != KindVariable || lnOut.From.Path != "body.meta" {
			t.Fatalf("outside-UUID short word (%s): got %s from %s (%s); want KindVariable from body.meta", tc.name, lnOut.Kind, lnOut.From.Path, lnOut.Why)
		}
	}

	// 4. Reverse direction in sourcesBy (e holds only an opaque UUID, v holds
	// a bare or embedded 4-hex short group "48d1" -> "4b8a"): e.prunedShort
	// must prevent both whole and piece matching from falsely binding to the
	// unrelated earlier UUID, while a mixed short/long piece still binds.
	earlierUUIDOnly := []Earlier{{
		Mock:    "mock-uonly",
		At:      before,
		Payload: payloadOf("mock-uonly", before),
		Own:     true,
		Seen:    []Seen{{Side: Request, Leaf: Leaf{Path: "body.uuid", Type: String, Value: rec}, Live: live}},
	}}
	for _, tc := range []struct{ name, rVal, fVal string }{
		{"bare 4-hex field", "48d1", "4b8a"},
		{"embedded 4-hex piece", "code=48d1", "code=4b8a"},
	} {
		lnRev := ClassifyFollowing(clockedDrifts(), []string{"body.code"}, strLeaf("body.code", tc.fVal), strLeaf("body.code", tc.rVal), r1Insert, earlierUUIDOnly, nil, nil, nil, nil)[0]
		if lnRev.Kind == KindVariable && lnRev.From.Path == "body.uuid" {
			t.Fatalf("%s falsely bound to unrelated earlier UUID's short group: %s (%s)", tc.name, lnRev.Kind, lnRev.Why)
		}
	}
	lnRevMix := ClassifyFollowing(clockedDrifts(), []string{"body.mix"}, strLeaf("body.mix", "x=3f0c9a12"), strLeaf("body.mix", "x=48d1"), r1Insert, earlierUUIDOnly, nil, nil, nil, nil)[0]
	if lnRevMix.Kind != KindVariable || lnRevMix.From.Path != "body.uuid" {
		t.Fatalf("reverse mixed short/long piece: got %s from %s (%s); want KindVariable from body.uuid", lnRevMix.Kind, lnRevMix.From.Path, lnRevMix.Why)
	}

	// 5. mintedCopy opaqueUUIDPair branch: when the minted field's prefix has
	// different word counts between R and F ("v1/<uuid>" vs "v1-rc1/<uuid>"),
	// shows(m) is skipped (len(m.rw) != len(m.lw)), and opaqueUUIDPair binds
	// the bare UUID copy to |urltoken.1.
	f := models.MintedForm{Prefix: "v1", MinLen: 39, MaxLen: 46}
	inMint, refMint := mCopyInput("v1/"+rec, "v1-rc1/"+live, rec, live, true)
	inMint.PlaceOf = func(l Leaf, _ bool) (string, bool) { return VarPlace(l, true) }
	inMint.Source = mMintedAs(mPath, f)
	dsMint := Decide(inMint)
	var mintBound bool
	for _, d := range dsMint {
		if mAtPath(d) == refMint && d.Outcome == OutcomeValue && d.FromAt.String() == mPath+"|urltoken.1" {
			mintBound = true
		}
	}
	if !mintBound {
		t.Fatalf("minted prefixed UUID with differing prefix word count did not bind bare copy: %s", oDescribe(dsMint))
	}

	// 6. mintedCopy word-count guard: for a non-UUID, non-randomToken whole
	// decision (Word -1) whose minted source has more recorded words than live
	// words (len(m.rw) > len(m.lw)), mintedCopy must NOT call shows(m) (which
	// indexes m.lw[b] inside shownIn and would panic).
	mvDiffLen := mintedValue{
		rec:  "v1-rc1/alpha",
		live: "v2/beta",
		rw:   wordTexts("v1-rc1/alpha"),
		lw:   wordTexts("v2/beta"),
	}
	dNonUUID := Decision{
		At:       variables.Address{Word: -1},
		Recorded: "alpha",
		Full:     "beta",
		Outcome:  OutcomeFresh,
	}
	gotCopy := mintedCopy(
		dNonUUID,
		[]mintedValue{mvDiffLen},
		func(mv mintedValue) bool { return mv.shownIn("alpha") },
		func(mv mintedValue, word int) Decision { t.Fatalf("unexpected word bind %d", word); return dNonUUID },
		func(mv mintedValue, step variables.Step, there string) Decision {
			t.Fatalf("unexpected token bind at %s (%q)", step, there)
			return dNonUUID
		},
	)
	if gotCopy.Outcome != OutcomeFresh {
		t.Fatalf("mintedCopy on non-UUID with len(m.rw) != len(m.lw): got %v; want OutcomeFresh unchanged", gotCopy.Outcome)
	}
}
