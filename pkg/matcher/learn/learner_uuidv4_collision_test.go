package learn

import (
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestUUIDv4BirthdayCollisionAndFreshHandling guards against UUIDv4 12-to-16-bit
// interior 4-hex birthday collisions (when a freshly-minted or copied canonical
// RFC 4122 UUIDv4 collides with earlier unrelated UUIDs in both record and
// round F) while preserving whole-UUID conflicts, whole-token piece holds,
// long-word holds, serve-order checks, and oneRun refusals on non-UUIDv4
// compound IDs.
func TestUUIDv4BirthdayCollisionAndFreshHandling(t *testing.T) {
	const (
		recUUID  = "5c0e9a7b-1f2d-48d1-9a3b-c4d5e6f70812"
		liveUUID = "0c1d2e3f-4a5b-4a2e-8e9f-a0b1c2d3e4f5"

		otherRecWord2  = "bb7ed9ee-670e-48d1-982f-b54b2b73982f"
		otherLiveWord2 = "e1f2a3b4-c5d6-4a2e-8a9b-0c1d2e3f4a5b"
		neutralUUID    = "aaaa1111-2222-4c00-8333-444455556666"
	)

	givenEntry := func(name, recID, liveID string) GivenPlaces {
		recM := receiveOf(name, recID, oAt.Add(-time.Minute))
		liveM := receiveOf(name, liveID, oAt.Add(-time.Minute))
		return PlacesOf(clockedDrifts().RawOf(recM, true).ServedAs(3).ServedLive(clockedDrifts().RawOf(liveM, true)))
	}

	assertAllFresh := func(t *testing.T, what string, ds []Decision) {
		t.Helper()
		if len(ds) != 5 {
			t.Fatalf("%s: got %d decisions (%s); want 5 UUIDv4 word decisions", what, len(ds), oDescribe(ds))
		}
		for _, d := range ds {
			if d.Outcome != OutcomeFresh {
				t.Fatalf("%s: got %s; want every UUIDv4 group OutcomeFresh", what, oDescribe(ds))
			}
		}
	}

	t.Run("fresh_uuidv4_ignores_earlier_two_place_evUnknown_collision", func(t *testing.T) {
		// Two earlier places hold rec's word 2 ("48d1") in R and live's word 2
		// ("4a2e") in F inside unrelated UUIDs -> evUnknown on both asked places.
		pR := oServed("mock-2624", true, false, Response, oText("body.appId", otherRecWord2), neutralUUID, 2*time.Second)
		pF := oServed("mock-2625", true, false, Response, oText("body.appId", neutralUUID), otherLiveWord2, time.Second)
		in := oInput("body.docs.msgs.0.appId", recUUID, liveUUID, append(pR, pF...), nil)
		assertAllFresh(t, "earlier two-place evUnknown collision", Decide(in))
	})

	t.Run("fresh_uuidv4_ignores_outside_set_evUnknown_and_evShown_collisions", func(t *testing.T) {
		// Outside set recordings (in.Given): split evUnknown across two mocks.
		inSplit := oInput("body.docs.msgs.0.appId", recUUID, liveUUID, nil, nil)
		inSplit.Given = func() ([]GivenPlaces, error) {
			return []GivenPlaces{
				givenEntry("mock-31", otherRecWord2, neutralUUID),
				givenEntry("mock-32", neutralUUID, otherLiveWord2),
			}, nil
		}
		assertAllFresh(t, "outside set split evUnknown collision", Decide(inSplit))

		// Outside set recording (in.Given): single mock holding rec's word 2
		// in its answer and live's word 2 in its live view -> outside evShown.
		inSame := oInput("body.docs.msgs.0.appId", recUUID, liveUUID, nil, nil)
		inSame.Given = func() ([]GivenPlaces, error) {
			return []GivenPlaces{givenEntry("mock-33", otherRecWord2, otherLiveWord2)}, nil
		}
		assertAllFresh(t, "outside set single-mock evShown collision", Decide(inSame))
	})

	t.Run("fresh_uuidv4_ignores_single_place_earlier_evShown_collision", func(t *testing.T) {
		sameTestNoise := oCarried("mock-2624", "body.otherAppId",
			otherRecWord2, otherLiveWord2, 2*time.Second, time.Second, 1)
		in := oInput("body.docs.msgs.0.appId", recUUID, liveUUID, []Earlier{sameTestNoise}, nil)
		assertAllFresh(t, "single-place earlier evShown collision", Decide(in))
	})

	t.Run("fresh_uuidv4_loop1_serve_order_not_polluted_or_masked_by_chance_uuid", func(t *testing.T) {
		// (a) Loop 1 evShown guard: mock-50 (aside, served 2nd) and mock-45
		// (whole-token "48d1", served 1st) were served in another order, which
		// must produce an "another order" refusal naming mock-50. An unrelated
		// colliding UUID at mock-2624 must NOT set shown=true in Loop 1 and
		// mask that orderUnknown refusal.
		aside := oCarried("mock-50", "body.ref", "ref 48d1 x", "ref zzzz x", 2*time.Second, time.Second, 2)
		m := &models.Mock{Name: "mock-45", Spec: models.MockSpec{ReqTimestampMock: oAt.Add(-900 * time.Millisecond), ResTimestampMock: oAt}}
		wholeOrder := Earlier{
			Mock: "mock-45", At: oAt.Add(-900 * time.Millisecond), Own: true,
			Payload: RawOf(m, true).ServedAs(1),
			Seen:    []Seen{{Side: Response, Leaf: oText("body.note", "owner 48d1"), Live: "owner none"}},
		}
		chanceShown := oCarried("mock-2624", "body.otherAppId", otherRecWord2, otherLiveWord2, 3*time.Second, time.Second, 3)
		d := oWord(t, Decide(oInput("body.docs.msgs.0.appId", recUUID, liveUUID, []Earlier{aside, wholeOrder, chanceShown}, nil)), "48d1", "4a2e")
		oRefused(t, "another-order whole-token refusal must not be masked by chance UUID", d, RefusalUnknown, "mock-50", "mock-45")
		if !strings.Contains(d.Line, "another order") {
			t.Fatalf("chance UUID masked orderUnknown in Loop 1: %q", d.Line)
		}

		// (b) Loop 1 evUnknown guard: mock-50 (aside, whole token "48d1", served
		// 2nd) beside an evUnknown chance UUID at mock-45 (servedAfter=true,
		// served 1st) and mock-46 (holds live word 2). Because mock-45 is chance
		// for a canonical UUIDv4, Loop 1 must NOT put mock-45 into cand and
		// falsely trigger an "another order" refusal on mock-50.
		lateChance := oCarried("mock-45", "body.note", "owner "+otherRecWord2, "owner "+neutralUUID, 900*time.Millisecond, 100*time.Millisecond, 1)
		lateChance.Payload.servedAfter = true
		otherF := oServed("mock-46", true, false, Response, oText("body.other", neutralUUID), otherLiveWord2, time.Second)
		inB := oInput("body.docs.msgs.0.appId", recUUID, liveUUID, append([]Earlier{aside, lateChance}, otherF...), nil)
		assertAllFresh(t, "evUnknown chance UUID must not pollute Loop 1 cand/orderUnknown", Decide(inB))
	})

	t.Run("copied_uuidv4_binds_to_whole_source_despite_earlier_unrelated_word2_collision", func(t *testing.T) {
		earlierNoise := oCarried("mock-2624", "body.otherAppId",
			otherRecWord2, otherLiveWord2, 3*time.Second, time.Second, 1)
		src := oCarried("mock-6165", "body.docs.msgs.0.appId", recUUID, liveUUID, 2*time.Second, time.Second, 2)
		in := oInput("body.docs.msgs.0.app._id", recUUID, liveUUID, []Earlier{earlierNoise, src}, nil)
		ds := Decide(in)
		if len(ds) != 5 {
			t.Fatalf("got %d decisions (%s); want 5 UUIDv4 word binds", len(ds), oDescribe(ds))
		}
		for _, d := range ds {
			if d.Outcome != OutcomeValue || d.From.Mock != "mock-6165" {
				t.Fatalf("got %s; want every group OutcomeValue bound to mock-6165", oDescribe(ds))
			}
		}

		// Negative guard on copiedUUIDv4Long's tokenShown check: if mock-6165
		// holds only the two long words separately ("lead <w0> tail <w4>") and
		// NOT the whole UUIDv4, an unrelated colliding mock-2624 must NOT turn
		// word 2 into OutcomeFresh.
		splitLong := oCarried("mock-6165", "body.ref",
			"lead 5c0e9a7b tail c4d5e6f70812",
			"lead 0c1d2e3f tail a0b1c2d3e4f5",
			2*time.Second, time.Second, 2)
		splitNoise := oCarried("mock-2624", "body.note",
			"owner "+otherRecWord2, "owner d4c3b2a1-6f5e-4c7d-8e9f-4a2e0b1c2d3e",
			3*time.Second, time.Second, 1)
		dsSplit := Decide(oInput("body.docs.msgs.0.app._id", recUUID, liveUUID, []Earlier{splitNoise, splitLong}, nil))
		if d := oWord(t, dsSplit, "48d1", "4a2e"); d.Outcome != OutcomeRefused {
			t.Fatalf("long words without whole UUIDv4 must stay refused for word 2: got %s", oDescribe([]Decision{d}))
		}
	})

	t.Run("copied_uuidv4_from_request_side_raw_answered_after_call_binds_cleanly", func(t *testing.T) {
		// Request sent before in.At carries the whole UUIDv4; response arrived
		// after in.At (so p.state != stateBefore, p.req.state == stateBefore).
		// placedFor(p, tok.Rec) must resolve the request-side state so
		// copiedUUIDv4Long recognizes mock-6165 and beats earlier mock-2624.
		reqMock := func(id string) *models.Mock {
			return &models.Mock{
				Name: "mock-6165",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: oAt.Add(-2 * time.Second),
					ResTimestampMock: oAt.Add(time.Second),
					HTTPReq: &models.HTTPReq{
						Method: "POST",
						URL:    "http://svc/apps",
						Header: map[string]string{"Content-Type": "application/json"},
						Body:   `{"appId":"` + id + `"}`,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "application/json"},
						Body:       `{"ok":true}`,
					},
				},
			}
		}
		earlierNoise := oCarried("mock-2624", "body.otherAppId",
			otherRecWord2, otherLiveWord2, 3*time.Second, time.Second, 1)
		rawSrc := RawOf(reqMock(recUUID), false).ServedAs(2).ServedLive(RawOf(reqMock(liveUUID), false))
		in := oInput("body.docs.msgs.0.app._id", recUUID, liveUUID, []Earlier{earlierNoise}, []Raw{rawSrc})
		ds := Decide(in)
		if len(ds) != 5 {
			t.Fatalf("got %d decisions (%s); want 5 UUIDv4 word binds", len(ds), oDescribe(ds))
		}
		for _, d := range ds {
			if d.Outcome != OutcomeValue || d.From.Mock != "mock-6165" {
				t.Fatalf("got %s; want every group OutcomeValue bound to request-side mock-6165", oDescribe(ds))
			}
		}
	})

	t.Run("all_decimal_word0_uuidv4_and_word3_variant_group_ignore_collisions", func(t *testing.T) {
		// Word 0 has all decimal digits (wordBits = 26.58 < 32), yet is still
		// the 32-bit group of a canonical RFC 4122 UUIDv4.
		decRec := "12345678-1f2d-48d1-9a3b-c4d5e6f70812"
		decLive := "87654321-4a5b-4a2e-8e9f-a0b1c2d3e4f5"
		pR := oServed("mock-2624", true, false, Response, oText("body.appId", otherRecWord2), neutralUUID, 2*time.Second)
		pF := oServed("mock-2625", true, false, Response, oText("body.appId", neutralUUID), otherLiveWord2, time.Second)
		assertAllFresh(t, "all-decimal word-0 UUIDv4 word-2 collision",
			Decide(oInput("body.docs.msgs.0.appId", decRec, decLive, append(pR, pF...), nil)))

		// Word 3 ([89ab]xxx, 14-bit variant group) colliding in both runs.
		w3R := oServed("mock-2626", true, false, Response,
			oText("body.appId", "bb7ed9ee-670e-4c00-9a3b-b54b2b73982f"), neutralUUID, 2*time.Second)
		w3F := oServed("mock-2627", true, false, Response,
			oText("body.appId", neutralUUID), "e1f2a3b4-c5d6-4c00-8e9f-0c1d2e3f4a5b", time.Second)
		assertAllFresh(t, "UUIDv4 word-3 variant group collision",
			Decide(oInput("body.docs.msgs.0.appId", recUUID, liveUUID, append(w3R, w3F...), nil)))

		// Unchanged long word (word 0 identical in rec and live -> only 1 long
		// word changed, len(long) < 2) must fail closed on both-runs collision.
		sameW0Live := "5c0e9a7b-4a5b-4a2e-8e9f-a0b1c2d3e4f5"
		d := oWord(t, Decide(oInput("body.docs.msgs.0.appId", recUUID, sameW0Live, append(pR, pF...), nil)), "48d1", "4a2e")
		if d.Outcome != OutcomeRefused {
			t.Fatalf("unchanged long word (len(long)<2) must fail closed: got %s", d.Line)
		}
	})

	t.Run("embedded_uuidv4_in_url_path_fresh_and_copied_without_word2_collision", func(t *testing.T) {
		pR := oServed("mock-2624", true, false, Response, oText("body.appId", otherRecWord2), neutralUUID, 2*time.Second)
		pF := oServed("mock-2625", true, false, Response, oText("body.appId", neutralUUID), otherLiveWord2, time.Second)
		in := oInput("url", "/v1/apps/"+recUUID+"/branches", "/v1/apps/"+liveUUID+"/branches", append(pR, pF...), nil)
		assertAllFresh(t, "embedded URL UUIDv4 fresh", Decide(in))

		earlierNoise := oCarried("mock-2624", "body.otherAppId",
			otherRecWord2, otherLiveWord2, 3*time.Second, time.Second, 1)
		src := oCarried("mock-6165", "body.appId", recUUID, liveUUID, 2*time.Second, time.Second, 2)
		inCopied := oInput("url", "/v1/apps/"+recUUID+"/branches", "/v1/apps/"+liveUUID+"/branches", []Earlier{earlierNoise, src}, nil)
		dsCopied := Decide(inCopied)
		if len(dsCopied) != 5 {
			t.Fatalf("got %d decisions (%s); want 5 UUIDv4 word binds in URL path", len(dsCopied), oDescribe(dsCopied))
		}
		for _, d := range dsCopied {
			if d.Outcome != OutcomeValue || d.From.Mock != "mock-6165" {
				t.Fatalf("got %s; want every URL UUIDv4 group OutcomeValue bound to mock-6165", oDescribe(dsCopied))
			}
		}
	})

	t.Run("whole_uuid_conflict_and_whole_token_4hex_stay_guarded", func(t *testing.T) {
		conflict := oAnswer("mock-2624", 2*time.Second, recUUID).ServedAs(1).ServedAsRecorded()
		ds := Decide(oInput("body.docs.msgs.0.appId", recUUID, liveUUID, nil, []Raw{conflict}))
		refused := false
		for _, d := range ds {
			if d.Outcome == OutcomeRefused && d.Refusal != nil && d.Refusal.Kind == RefusalConflict {
				refused = true
			}
		}
		if !refused {
			t.Fatalf("got %s; want RefusalConflict when earlier unchanged mock holds the entire recorded UUID", oDescribe(ds))
		}

		wholePiece := oServed("mock-2624", true, false, Response, oText("body.code", "48d1"), "9999", 2*time.Second)
		d := oWord(t, Decide(oInput("body.docs.msgs.0.appId", recUUID, liveUUID, wholePiece, nil)), "48d1", "4a2e")
		if d.Outcome != OutcomeRefused {
			t.Fatalf("got %s; want refusal when earlier mock holds 48d1 as a whole token", d.Line)
		}

		shownPiece := oCarried("mock-2625", "body.code", "48d1", "4a2e", 2*time.Second, time.Second, 1)
		d2 := oWord(t, Decide(oInput("body.docs.msgs.0.appId", recUUID, liveUUID, []Earlier{shownPiece}, nil)), "48d1", "4a2e")
		if d2.Outcome != OutcomeValue || d2.From.Mock != "mock-2625" {
			t.Fatalf("got %s; want OutcomeValue bound to mock-2625 when earlier mock holds 48d1/4a2e as a whole token", d2.Line)
		}
	})

	t.Run("non_uuidv4_compound_ids_and_bad_variant_keep_oneRun_refusal", func(t *testing.T) {
		bothV5 := oServed("mock-2624", true, false, Response,
			oText("body.id", "bb7ed9ee-670e-58d1-982f-b54b2b73982f"),
			"e1f2a3b4-c5d6-5a2e-8a9b-0c1d2e3f4a5b", 2*time.Second)
		dCustom := oWord(t, Decide(oInput("body.docs.msgs.0.code",
			"ord-5c0e9a7b-58d1-c4d5e6f70812", "ord-0c1d2e3f-5a2e-a0b1c2d3e4f5", bothV5, nil)), "58d1", "5a2e")
		if dCustom.Outcome != OutcomeRefused || dCustom.Refusal == nil || dCustom.Refusal.Kind != RefusalUnknown {
			t.Fatalf("got %s; want RefusalUnknown for non-UUIDv4 compound ID", dCustom.Line)
		}

		dV5 := oWord(t, Decide(oInput("body.docs.msgs.0.appId",
			"5c0e9a7b-1f2d-58d1-9a3b-c4d5e6f70812",
			"0c1d2e3f-4a5b-5a2e-8e9f-a0b1c2d3e4f5", bothV5, nil)), "58d1", "5a2e")
		if dV5.Outcome != OutcomeRefused || dV5.Refusal == nil || dV5.Refusal.Kind != RefusalUnknown {
			t.Fatalf("got %s; want RefusalUnknown for non-v4 UUID", dV5.Line)
		}

		// Invalid RFC 4122 variant nibble ('0' instead of [89ab]).
		bothV4 := oServed("mock-2624", true, false, Response, oText("body.id", otherRecWord2), otherLiveWord2, 2*time.Second)
		dBadVar := oWord(t, Decide(oInput("body.docs.msgs.0.appId",
			"5c0e9a7b-1f2d-48d1-0a3b-c4d5e6f70812",
			"0c1d2e3f-4a5b-4a2e-0e9f-a0b1c2d3e4f5", bothV4, nil)), "48d1", "4a2e")
		if dBadVar.Outcome != OutcomeRefused || dBadVar.Refusal == nil || dBadVar.Refusal.Kind != RefusalUnknown {
			t.Fatalf("got %s; want RefusalUnknown for non-RFC4122 variant nibble", dBadVar.Line)
		}
	})

	t.Run("uuidv4_glued_both_sides_and_case_mismatch_keeps_inner_run_bound", func(t *testing.T) {
		// An EMV QR / PIX payment code places a random v4 UUID directly
		// after its tag+length ("0136") and directly before the next tag
		// ("5204"), so neither long group stands as a word, yet all three
		// inner 4-hex groups (44 bits) stand together in both runs.
		pixCode := func(k, crc string) string {
			return "00020126580014br.gov.bcb.pix0136" + k + "5204000053039865802BR5913Fulano de Tal6008BRASILIA62070503***6304" + crc
		}
		assertInnerBound := func(t *testing.T, what string, ds []Decision, wantMock string) {
			t.Helper()
			for _, g := range [][2]string{{"1f2d", "4a5b"}, {"48d1", "4a2e"}, {"9a3b", "8e9f"}} {
				d := oWord(t, ds, g[0], g[1])
				if d.Outcome != OutcomeValue || d.From.Mock != wantMock {
					t.Fatalf("%s (%s->%s): got %s; want OutcomeValue from %s", what, g[0], g[1], oDescribe([]Decision{d}), wantMock)
				}
			}
		}

		// 1. PIX code in the test's own request (Given: true).
		givenQR := []Earlier{{
			Mock:  givenPlace("test-2"),
			Given: true,
			Seen:  []Seen{{Side: Request, Leaf: oText("body.qr", pixCode(recUUID, "1D3D")), Live: pixCode(liveUUID, "9A0F"), Place: "body.qr"}},
		}}
		assertInnerBound(t, "PIX in test's own request", Decide(oInput("body.key", recUUID, liveUUID, givenQR, nil)), givenPlace("test-2"))

		// 2. PIX code in a dependency's answer.
		pspQR := oServed("psp", false, false, Response, oText("body.qr", pixCode(recUUID, "1D3D")), pixCode(liveUUID, "9A0F"), time.Second)
		assertInnerBound(t, "PIX in dependency answer", Decide(oInput("body.key", recUUID, liveUUID, pspQR, nil)), "psp")

		// 3. PIX code in multiple served views of a dependency (p.t.views):
		// recording holds an unrelated body, round F's second view holds the
		// live PIX code -> must stay refused RefusalUnknown, not fresh.
		viewMock := func(body string) Raw {
			m := receiveOf("psp-views", body, oAt.Add(-time.Second))
			m.Spec.ResTimestampMock = oAt.Add(time.Second)
			return clockedDrifts().RawOf(m, true)
		}
		multiView := viewMock(neutralUUID).ServedAs(2).ServedChanged(viewMock(neutralUUID), viewMock(pixCode(liveUUID, "9A0F")))
		for _, g := range [][2]string{{"1f2d", "4a5b"}, {"48d1", "4a2e"}, {"9a3b", "8e9f"}} {
			d := oWord(t, Decide(oInput("body.key", recUUID, liveUUID, nil, []Raw{multiView})), g[0], g[1])
			oRefused(t, "PIX in second served view ("+g[0]+"->"+g[1]+")", d, RefusalUnknown, "psp-views")
		}

		// 4. PIX code in another test's outside recording (in.Given).
		inOutside := oInput("body.key", recUUID, liveUUID, nil, nil)
		inOutside.Given = func() ([]GivenPlaces, error) {
			return []GivenPlaces{givenEntry("mock-31", pixCode(recUUID, "1D3D"), pixCode(liveUUID, "9A0F"))}, nil
		}
		dsOutside := Decide(inOutside)
		for _, g := range [][2]string{{"1f2d", "4a5b"}, {"48d1", "4a2e"}, {"9a3b", "8e9f"}} {
			d := oWord(t, dsOutside, g[0], g[1])
			oRefused(t, "PIX in outside recording ("+g[0]+"->"+g[1]+")", d, RefusalAnotherScope, "mock-31")
		}

		// 5. Upper-cased UUID sent where source holds lower-case UUID and one
		// inner group is all digits ("4812"->"4903"): must stay bound to "low".
		const (
			lowRec, lowLive = "5c0e9a7b-1f2d-4812-9a3b-c4d5e6f70812", "0c1d2e3f-4a5b-4903-8e9f-a0b1c2d3e4f5"
			hiRec, hiLive   = "5C0E9A7B-1F2D-4812-9A3B-C4D5E6F70812", "0C1D2E3F-4A5B-4903-8E9F-A0B1C2D3E4F5"
		)
		lowSrc := oServed("low", false, false, Response, oText("body.id", lowRec), lowLive, time.Second)
		if d := oWord(t, Decide(oInput("body.key", hiRec, hiLive, lowSrc, nil)), "4812", "4903"); d.Outcome != OutcomeValue || d.From.Mock != "low" {
			t.Fatalf("upper-cased UUID with all-decimal inner group: got %s; want OutcomeValue from low", oDescribe([]Decision{d}))
		}

		// 6. Same case mismatch in another test's outside recording: lowercase
		// PIX code in mock-32, uppercase UUID sent -> all-decimal inner group
		// must stay RefusalAnotherScope, not fresh.
		inOutsideFold := oInput("body.key", hiRec, hiLive, nil, nil)
		inOutsideFold.Given = func() ([]GivenPlaces, error) {
			return []GivenPlaces{givenEntry("mock-32", pixCode(lowRec, "1D3D"), pixCode(lowLive, "9A0F"))}, nil
		}
		oRefused(t, "outside PIX case mismatch", oWord(t, Decide(inOutsideFold), "4812", "4903"), RefusalAnotherScope, "mock-32")
	})

	t.Run("outside_whole_token_and_mixed_v4_v5_guards", func(t *testing.T) {
		// Outside set recording holding "48d1" WHOLE in recording and "4a2e"
		// WHOLE in round F must stay RefusalAnotherScope (guards !idShows(j)
		// on outside evShown).
		inOutsideWhole := oInput("body.docs.msgs.0.appId", recUUID, liveUUID, nil, nil)
		inOutsideWhole.Given = func() ([]GivenPlaces, error) {
			return []GivenPlaces{givenEntry("mock-34", "ref 48d1 x", "ref 4a2e x")}, nil
		}
		oRefused(t, "outside whole-token 48d1/4a2e", oWord(t, Decide(inOutsideWhole), "48d1", "4a2e"), RefusalAnotherScope, "mock-34")

		// canonicalUUIDv4Token must require BOTH runs to be canonical v4:
		// v4 recorded + v5 round F (and vice versa) must stay RefusalUnknown
		// on a both-runs collision.
		recV4LiveV5 := oServed("mock-2624", true, false, Response,
			oText("body.id", otherRecWord2), "e1f2a3b4-c5d6-5a2e-8a9b-0c1d2e3f4a5b", 2*time.Second)
		oRefused(t, "v4 recorded with v5 round F",
			oWord(t, Decide(oInput("body.docs.msgs.0.appId", recUUID, "0c1d2e3f-4a5b-5a2e-8e9f-a0b1c2d3e4f5", recV4LiveV5, nil)), "48d1", "5a2e"),
			RefusalUnknown, "mock-2624")

		recV5LiveV4 := oServed("mock-2625", true, false, Response,
			oText("body.id", "bb7ed9ee-670e-58d1-982f-b54b2b73982f"), otherLiveWord2, 2*time.Second)
		oRefused(t, "v5 recorded with v4 round F",
			oWord(t, Decide(oInput("body.docs.msgs.0.appId", "5c0e9a7b-1f2d-58d1-9a3b-c4d5e6f70812", liveUUID, recV5LiveV4, nil)), "58d1", "4a2e"),
			RefusalUnknown, "mock-2625")
	})

	t.Run("uuidv4_replaces_oneRun_refusals_across_legacy_v4_shapes", func(t *testing.T) {
		// Companion v4 checks for the oneRun refusal shapes in
		// outcomes_fresh_id_test.go and set_served_after_test.go: for a
		// canonical RFC 4122 v4 UUID, interior 4-hex collisions against
		// unrelated earlier UUIDs are now decided OutcomeFresh across all of
		// those shapes (while non-v4 UUIDs keep their oneRun refusals).
		const (
			field = "body.cursor.firstBatch.0._id"
		)
		// Single place holding colliding group in both runs (no answer time).
		bothNoTime := oServed("mock-231", true, false, Response, oText(field, otherRecWord2), otherLiveWord2, 0)
		assertAllFresh(t, "v4 single place both runs no answer time",
			Decide(oInput("body.docs.msgs.0._id", recUUID, liveUUID, bothNoTime, nil)))

		// Recorded group at a place round F served only after the call.
		lateOwn := oServed("mock-51", false, false, Response, oText(field, otherRecWord2), neutralUUID, time.Second)
		lateOwn[0].Payload.servedAfter = true
		assertAllFresh(t, "v4 recorded group at place served after call",
			Decide(oInput("body.docs.msgs.0._id", recUUID, liveUUID, lateOwn, nil)))

		// Round F's group at a place the recording answered after the call.
		recAfter := oServed("mock-52", false, false, Response, oText(field, neutralUUID), otherLiveWord2, 3*time.Second)
		assertAllFresh(t, "v4 round F group at place answered after call",
			Decide(oInput("body.docs.msgs.0._id", recUUID, liveUUID, recAfter, nil)))

		// Round F's group in one of two views of a recording answered after call.
		viewRaw := func(held string) Raw {
			m := receiveOf("mock-61", held, oAt.Add(-time.Second))
			m.Spec.ResTimestampMock = oAt.Add(time.Second)
			return clockedDrifts().RawOf(m, true)
		}
		twoViews := viewRaw(neutralUUID).ServedAs(3).ServedChanged(viewRaw(neutralUUID), viewRaw(otherLiveWord2))
		assertAllFresh(t, "v4 round F group in one of two views answered after call",
			Decide(oInput("body.docs.msgs.0._id", recUUID, liveUUID, nil, []Raw{twoViews})))

		// Set recording served only after the call holding recorded group.
		mAfter := receiveOf("mock-31", otherRecWord2, oAt.Add(-time.Minute))
		mAfter.Spec.ResTimestampMock = oAt.Add(-time.Minute + time.Second)
		inSetAfter := oInput("body.docs.msgs.0._id", recUUID, liveUUID, nil, nil)
		inSetAfter.Given = func() ([]GivenPlaces, error) {
			return []GivenPlaces{givenRawAfter(mAfter, nil)}, nil
		}
		assertAllFresh(t, "v4 set recording served after call", Decide(inSetAfter))
	})
}

func TestIsCanonicalUUIDv4(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"5c0e9a7b-1f2d-48d1-9a3b-c4d5e6f70812", true},
		{"5C0E9A7B-1F2D-48D1-8A3B-C4D5E6F70812", true},
		{"00000000-0000-4000-a000-000000000000", true},
		{"ffffffff-ffff-4fff-bfff-ffffffffffff", true},
		{"ffffffff-ffff-4fff-Bfff-ffffffffffff", true},
		{"5c0e9a7b-1f2d-58d1-9a3b-c4d5e6f70812", false},  // version 5, not 4
		{"5c0e9a7b-1f2d-78d1-9a3b-c4d5e6f70812", false},  // version 7, not 4
		{"5c0e9a7b-1f2d-48d1-0a3b-c4d5e6f70812", false},  // invalid variant 0
		{"5c0e9a7b-1f2d-48d1-ca3b-c4d5e6f70812", false},  // invalid variant c
		{"5c0e9a7b-1f2d-48d1-9a3b-c4d5e6f7081", false},   // too short
		{"5c0e9a7b-1f2d-48d1-9a3b-c4d5e6f708120", false}, // too long
		{"5c0e9a7b_1f2d-48d1-9a3b-c4d5e6f70812", false},  // bad separator
		{"5c0e9a7g-1f2d-48d1-9a3b-c4d5e6f70812", false},  // non-hex char
	}
	for _, tc := range cases {
		if got := isCanonicalUUIDv4(tc.in); got != tc.want {
			t.Errorf("isCanonicalUUIDv4(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
