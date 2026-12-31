package mocknoise

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestCollectForLearn_B2B3B4 verifies all four blocking findings from
// edge-case regressions for CollectForLearn:
//   - B1: unnamed keployPIIMasked / unanchored Noise fails closed; partial
//     keployPIINoise + non-empty Noise must NEVER skip keployPIIFields
//   - B2: isPlaceStrictlyInside catches deeper wildcard children under indexed
//     parents (body.blob[0] vs body.blob[].* / body.blob[*][*]), and unemitted
//     named masked places (e.g. opaque body.raw_payload vs body.user.email)
//     make the shape complete=false
//   - B3: NewDecodedJSONBody(val, nil) (body == nil, decoded value only) is
//     marshaled to immutable cached bytes and never silently dropped as nil
//   - B4: recordingTestCaseName never promotes startup or pause recordings into
//     PlacementOwnScope, and unnamed InFlightInto boundary mocks fail closed
func TestCollectForLearn_B2B3B4(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "t2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	})

	t.Run("B1_UnnamedPIIMasked_UnanchoredNoise_And_PartialPIINoise", func(t *testing.T) {
		// B1a: unnamed legacy keployPIIMasked: "1" with no keployPIIFields -> complete=false
		mLegacy := makeCollectTestMock("m-legacy", `{"email":"alice@fake.example","cust":"c1"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mLegacy.Spec.Metadata = map[string]string{
			"test_case":       "t1",
			"keployPIIMasked": "1",
		}
		_, knownLeg, okLeg := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mLegacy}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if okLeg {
			t.Fatalf("B1a: unnamed keployPIIMasked must fail closed (complete=false)")
		}
		if k, comp := knownLeg("other", "alice@fake.example"); k || comp {
			t.Fatalf("B1a: unnamed keployPIIMasked must drop valOwners; got k=%v comp=%v", k, comp)
		}

		// B1b: unanchored m.Noise with no named keployPIIFields -> complete=false
		mNoiseOnly := makeCollectTestMock("m-noise-only", `{"secret":"tok-1","cust":"c1"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mNoiseOnly.Spec.Metadata = map[string]string{"test_case": "t1"}
		mNoiseOnly.Noise = []string{"tok-.*"}
		_, knownNO, okNO := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mNoiseOnly}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if okNO {
			t.Fatalf("B1b: unanchored m.Noise with no named masked places must fail closed (complete=false)")
		}
		if k, comp := knownNO("other", "tok-1"); k || comp {
			t.Fatalf("B1b: unanchored m.Noise must drop valOwners; got k=%v comp=%v", k, comp)
		}

		// B1c: keployPIINoise + non-empty Noise covering ONLY email, while keployPIIFields
		// also names body.phone -> body.phone MUST remain masked (never enter valOwners).
		mPartial := makeCollectTestMock("m-partial", `{"email":"alice@fake.example","phone":"555-9999","cust":"cust-clear"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mPartial.Spec.Metadata = map[string]string{
			"test_case":          "t1",
			"keployPII":          "v1:k",
			PIINoiseMetadataKey:  "1",
			PIIFieldsMetadataKey: "email: body.email, phone: body.phone",
		}
		mPartial.Noise = []string{"^alice@fake.example$"}
		_, knownPart, okPart := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mPartial}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if !okPart {
			t.Fatalf("B1c: all masked places are named and emitted as leaves; expected complete=true")
		}
		if k, comp := knownPart("other", "555-9999"); !comp || k {
			t.Fatalf("B1c: body.phone named in keployPIIFields must NOT enter valOwners even when keployPIINoise has partial Noise; got k=%v comp=%v", k, comp)
		}
		if k, comp := knownPart("other", "cust-clear"); !comp || !k {
			t.Fatalf("B1c: clear sibling cust-clear must remain indexed; got k=%v comp=%v", k, comp)
		}
		// B1d: empty or whitespace-only ReqBodyNoise key -> complete=false
		for _, emptyKey := range []string{"", "   "} {
			mEmptyKey := makeCollectTestMock("m-empty-key", `{"cust":"c1"}`, t0.Add(12*time.Second), models.LifetimePerTest)
			mEmptyKey.Spec.Metadata = map[string]string{"test_case": "t1"}
			mEmptyKey.Spec.ReqBodyNoise = map[string][]string{emptyKey: {}}
			_, knownEK, okEK := CollectForLearnWithKnown(LearnCollectRequest{
				Kind:            models.HTTP,
				Scope:           ScopeOpenTest,
				ShapeKey:        "POST:/items",
				WindowSchedule:  sched,
				CurrentTestCase: "t1",
				CurrentStart:    t0.Add(10 * time.Second),
				CurrentEnd:      t0.Add(20 * time.Second),
				FirstTestStart:  t0.Add(10 * time.Second),
				Source:          sliceCollectSource([]*models.Mock{mEmptyKey}, true, nil),
				ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
				Fields:          simpleJSONCollectFields,
			})
			if okEK {
				t.Fatalf("S2: ReqBodyNoise key %q must fail closed (complete=false)", emptyKey)
			}
			if k, comp := knownEK("other", "c1"); k || comp {
				t.Fatalf("S2: ReqBodyNoise key %q must drop valOwners; got k=%v comp=%v", emptyKey, k, comp)
			}
		}
	})

	t.Run("B2_DeeperWildcardUnderIndexedParent_And_UnemittedMaskedPlace", func(t *testing.T) {
		// B2a / S3: body.blob[0] vs body.blob[].* / body.blob[][] / body.blob[*][*],
		// and body.items[0].blob vs body.items[0][1].blob
		if !isPlaceStrictlyInside("body.blob[0]", "body.blob[].*") {
			t.Fatalf("B2a: body.blob[].* must be strictly inside body.blob[0]")
		}
		if !isPlaceStrictlyInside("body.blob[0]", "body.blob[][]") {
			t.Fatalf("S3: body.blob[][] must be strictly inside body.blob[0]")
		}
		if !isPlaceStrictlyInside("body.blob[0]", "body.blob[*][*]") {
			t.Fatalf("B2a: body.blob[*][*] must be strictly inside body.blob[0]")
		}
		if !isPlaceStrictlyInside("body.items[0].blob", "body.items[0][1].blob") {
			t.Fatalf("S3: body.items[0][1].blob must be strictly inside body.items[0].blob")
		}
		if isPlaceStrictlyInside("body.blob[0]", "body.blob[]") {
			t.Fatalf("B2a: body.blob[] is same depth (not strictly inside body.blob[0])")
		}

		// B2b: recording names keployPIIFields: body.user.email, but parser's
		// splitter only emits opaque body.raw_payload -> complete=false.
		mOpaque := makeCollectTestMock("m-opaque", `{"raw_payload":"opaque-bytes"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mOpaque.Spec.Metadata = map[string]string{
			"test_case":          "t1",
			PIIFieldsMetadataKey: "email: body.user.email",
		}
		_, knownOp, okOp := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mOpaque}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if okOp {
			t.Fatalf("B2b: unemitted masked place body.user.email must make shape complete=false")
		}
		if k, comp := knownOp("other", "opaque-bytes"); k || comp {
			t.Fatalf("B2b: unemitted masked place must drop valOwners; got k=%v comp=%v", k, comp)
		}

		// B2c: ReqBodyNoise names body.user.email, splitter emits zero fields -> complete=false.
		mZero := makeCollectTestMock("m-zero", `{}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mZero.Spec.Metadata = map[string]string{"test_case": "t1"}
		mZero.Spec.ReqBodyNoise = map[string][]string{"body.user.email": {}}
		_, _, okZero := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mZero}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if okZero {
			t.Fatalf("B2c: ReqBodyNoise key not emitted by splitter must make shape complete=false")
		}
	})

	t.Run("B3_DecodedOnlyJSONBody_NotDroppedAsNil", func(t *testing.T) {
		mDec := makeCollectTestMock("m-dec", `{}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mDec.Spec.Metadata = map[string]string{"test_case": "t1"}
		cache := NewLearnCollectCache()
		var gotBodyLen int
		var gotJSONNotNil bool
		recs, ok := CollectForLearn(LearnCollectRequest{
			Cache:           cache,
			SetGen:          901,
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mDec}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields: func(_ *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				emit("body.k", "v1")
				return nil, NewDecodedJSONBody(map[string]any{"k": "v1"}, nil), false, true
			},
			MatchLive: func(_ *models.Mock, body []byte, jb *JSONBody) (bool, bool, map[string]string) {
				gotBodyLen = len(body)
				gotJSONNotNil = jb != nil
				return false, false, nil
			},
		})
		if !ok || len(recs) != 1 {
			t.Fatalf("B3: expected complete=true and 1 rec; got ok=%v len=%d", ok, len(recs))
		}
		if gotBodyLen == 0 || !gotJSONNotNil {
			t.Fatalf("B3: NewDecodedJSONBody(val, nil) must be preserved as immutable bytes + fresh JSONBody; got bodyLen=%d jsonNotNil=%v",
				gotBodyLen, gotJSONNotNil)
		}
	})

	t.Run("B4_StartupAndPauseWithTestCase_And_UnnamedInFlightInto", func(t *testing.T) {
		// B4a: startup recording (before FirstTestStart) carrying test_case="t1"
		// must NEVER become PlacementOwnScope.
		mStartup := makeCollectTestMock("m-startup", `{"k":"s"}`, t0.Add(2*time.Second), models.LifetimePerTest)
		mStartup.Spec.Metadata = map[string]string{"test_case": "t1"}
		recsStart, okStart := CollectForLearn(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mStartup}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if !okStart || len(recsStart) != 1 || recsStart[0].placement == PlacementOwnScope {
			t.Fatalf("B4a: startup recording carrying test_case=t1 must NOT become PlacementOwnScope; got ok=%v recs=%+v", okStart, recsStart)
		}

		// B4b: pause recording (25s, between t1 [10,20] and t2 [30,40]) carrying
		// test_case="t1" or test_case="t2" must stay PlacementOtherPause.
		mPauseOwn := makeCollectTestMock("m-pause-t1", `{"k":"p1"}`, t0.Add(25*time.Second), models.LifetimePerTest)
		mPauseOwn.Spec.Metadata = map[string]string{"test_case": "t1"}
		mPauseOther := makeCollectTestMock("m-pause-t2", `{"k":"p2"}`, t0.Add(26*time.Second), models.LifetimePerTest)
		mPauseOther.Spec.Metadata = map[string]string{"test_case": "t2"}
		recsPause, okPause := CollectForLearn(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mPauseOwn, mPauseOther}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if !okPause || len(recsPause) != 2 {
			t.Fatalf("B4b: expected complete=true and 2 pause recs; got ok=%v len=%d", okPause, len(recsPause))
		}
		for _, r := range recsPause {
			if r.placement != PlacementOtherPause {
				t.Fatalf("B4b: pause recording %s with test_case metadata must be PlacementOtherPause, got %v", r.mock.Name, r.placement)
			}
		}

		// B4c: unnamed InFlightInto boundary recording (reqTS in pause before t2.Start,
		// resTS inside t2) must fail closed (complete=false), never PlacementOwnScope.
		mInFlight := makeCollectTestMock("m-inflight", `{"k":"if"}`, t0.Add(29*time.Second), models.LifetimePerTest)
		mInFlight.Kind = models.GENERIC
		mInFlight.Spec.ReqTimestampMock = t0.Add(29 * time.Second)
		mInFlight.Spec.ResTimestampMock = t0.Add(31 * time.Second)
		_, okIF := CollectForLearn(LearnCollectRequest{
			Kind:            models.GENERIC,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t2",
			CurrentStart:    t0.Add(30 * time.Second),
			CurrentEnd:      t0.Add(40 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mInFlight}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if okIF {
			t.Fatalf("B4c: unnamed InFlightInto boundary recording must fail closed (complete=false)")
		}

		// B4d: recording inside the time window of more than one
		// test belongs to no test -> complete=false even if metadata names a test.
		schedMulti := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "t2", Start: t0.Add(10 * time.Second), End: t0.Add(25 * time.Second)},
		})
		mMultiWin := makeCollectTestMock("m-multi-win", `{"k":"m"}`, t0.Add(15*time.Second), models.LifetimePerTest)
		mMultiWin.Spec.Metadata = map[string]string{"test_case": "t1"}
		_, okMW := CollectForLearn(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  schedMulti,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mMultiWin}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if okMW {
			t.Fatalf("S4: recording in time window of >1 test must belong to no test (complete=false)")
		}
	})
}
