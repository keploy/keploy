package mocknoise

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestCollectForLearn104fe2 reproduces mirror prior revision
// S1, S2, S3, S4, S6, S7, S8 on unmodified fc104fe28950 (PROD_DIFF=0).
func TestCollectForLearn104fe2(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "t2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	})

	t.Run("S1a_MetadataLifetimeSession_NotOwnScope", func(t *testing.T) {
		m := &models.Mock{
			Name: "m-meta-sess",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(12 * time.Second),
				Metadata: map[string]string{
					"type":                     "mocks",
					models.MetadataLifetimeKey: "session",
				},
				HTTPReq: &models.HTTPReq{Body: `{"k":"s"}`},
			},
		}
		recs, ok := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{m}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if !ok || len(recs) != 1 || recs[0].placement != PlacementOtherTest {
			t.Fatalf("un-derived metadata lifetime=session must be PlacementOtherTest, got ok=%v recs=%+v", ok, recs)
		}
	})

	t.Run("S1b_WindowBoundConfig_IsPerTestOwnScope", func(t *testing.T) {
		m := &models.Mock{
			Name: "m-wb-cfg",
			Kind: models.ConnectionFailure,
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(12 * time.Second),
				Metadata:         map[string]string{"type": "config"},
				HTTPReq:          &models.HTTPReq{Body: `{"k":"f"}`},
			},
		}
		recs, ok := CollectForLearn(LearnCollectRequest{
			Kind:           models.ConnectionFailure,
			Scope:          ScopeOpenTest,
			ShapeKey:       "CONNFAIL",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{m}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "CONNFAIL", true },
			Fields:         simpleJSONCollectFields,
		})
		if !ok || len(recs) != 1 || recs[0].placement != PlacementOwnScope {
			t.Fatalf("WindowBound mock with type=config must remain PlacementOwnScope, got ok=%v recs=%+v", ok, recs)
		}
	})

	t.Run("S2b_ZeroReqTS_NonZeroResTS_FailsClosed", func(t *testing.T) {
		m := &models.Mock{
			Name: "m-no-req-ts",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ResTimestampMock: t0.Add(15 * time.Second),
				HTTPReq:          &models.HTTPReq{Body: `{"k":"v"}`},
			},
		}
		_, ok := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{m}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if ok {
			t.Fatalf("non-answer-placed mock with zero ReqTimestampMock must fail closed (complete=false)")
		}
	})

	t.Run("S3a_ZeroFirstTestStart_WithSchedule_StartupIsOtherTest", func(t *testing.T) {
		startup := makeCollectTestMock("m-start", `{"k":"st"}`, t0.Add(2*time.Second), models.LifetimePerTest)
		recs, ok := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{startup}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if !ok || len(recs) != 1 || recs[0].placement != PlacementOtherTest {
			t.Fatalf("startup mock before sched.Window(0).Start must be PlacementOtherTest, got ok=%v recs=%+v", ok, recs)
		}
	})

	t.Run("S3b_OpenTest_MissingEndAndSchedule_FailsClosed", func(t *testing.T) {
		m := makeCollectTestMock("m-t1", `{"k":"a"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		_, ok := CollectForLearn(LearnCollectRequest{
			Kind:         models.HTTP,
			Scope:        ScopeOpenTest,
			ShapeKey:     "POST:/items",
			CurrentStart: t0.Add(10 * time.Second),
			Source:       sliceCollectSource([]*models.Mock{m}, true, nil),
			ShapeOf:      func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:       simpleJSONCollectFields,
		})
		if ok {
			t.Fatalf("ScopeOpenTest with zero CurrentEnd and nil WindowSchedule must fail closed")
		}
	})

	t.Run("S3c_PresentPause_ZeroEndDuringIntermediatePause_FailsClosed", func(t *testing.T) {
		m := makeCollectTestMock("m-td", `{"k":"td"}`, t0.Add(45*time.Second), models.LifetimePerTest)
		_, ok := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopePresentPause,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(21 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{m}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if ok {
			t.Fatalf("ScopePresentPause with zero CurrentEnd during intermediate pause must fail closed")
		}
	})

	t.Run("S4_LoadError_KnownInOther_MustBeIncomplete", func(t *testing.T) {
		m1 := makeCollectTestMock("m1", `{"id":"cust-1"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		_, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source: func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				if !visit("m1", func() (*models.Mock, error) { return m1, nil }) {
					return true, nil
				}
				visit("m2", func() (*models.Mock, error) { return nil, errors.New("disk read failed") })
				return true, nil
			},
			ShapeOf: func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:  simpleJSONCollectFields,
		})
		if ok {
			t.Fatalf("load error must return complete=false")
		}
		if _, knownComplete := known("m1", "cust-2"); knownComplete {
			t.Fatalf("knownInOther must report complete=false after load error")
		}
	})

	t.Run("S6_ReducedCapCaller_MustNotPoisonDefaultCacheSlot", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		m1 := makeCollectTestMock("m1", `{"k":"a"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		m2 := makeCollectTestMock("m2", `{"k":"b"}`, t0.Add(13*time.Second), models.LifetimePerTest)
		_, okSmall := CollectForLearn(LearnCollectRequest{
			Engine:         eng,
			SetGen:         77,
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			MaxPerShape:    1,
			Source:         sliceCollectSource([]*models.Mock{m1, m2}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if okSmall {
			t.Fatalf("expected MaxPerShape=1 to return complete=false")
		}
		recsDefault, okDefault := CollectForLearn(LearnCollectRequest{
			Engine:         eng,
			SetGen:         77,
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{m1, m2}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if !okDefault || len(recsDefault) != 2 {
			t.Fatalf("default-cap caller must not be poisoned by reduced-cap caller; got ok=%v len=%d", okDefault, len(recsDefault))
		}
	})

	t.Run("S7_MaskedPlaceholders_NeverPolluteValOwners", func(t *testing.T) {
		// Truncated keployPIIFields without keployPIINoise proof triggers
		// wholeRecMasked -> fails closed (complete=false, known comp=false)
		// and never leaks fake-999 into valOwners.
		mTrunc := makeCollectTestMock("m-trunc", `{"email":"fake@example.com","alt":"fake-999"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mTrunc.Spec.Metadata = map[string]string{PIIFieldsMetadataKey: "body.email, and more"}
		_, knownTrunc, okTrunc := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mTrunc}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if okTrunc {
			t.Fatalf("S7a: truncated keployPIIFields without proof must fail closed (complete=false)")
		}
		if k, comp := knownTrunc("other", "fake-999"); k || comp {
			t.Fatalf("S7a: truncated keployPIIFields placeholder fake-999 must not enter valOwners and must report comp=false; got k=%v comp=%v", k, comp)
		}

		mWild := makeCollectTestMock("m-wild", `{"auth":"tok_fake123","clear":"cust-42"}`, t0.Add(13*time.Second), models.LifetimePerTest)
		mWild.Noise = []string{"tok_[a-z0-9]+"}

		b64Masked := "base64:" + base64.StdEncoding.EncodeToString([]byte(`{"email":"alice@fake.example","ok":"clear-77"}`))
		mEnc := makeCollectTestMock("m-enc", `{"blob":"`+b64Masked+`"}`, t0.Add(14*time.Second), models.LifetimePerTest)
		mEnc.Noise = []string{"^alice@fake.example$"}

		_, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mWild, mEnc}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		// (a) + (S1): recordings carrying m.Noise
		// without named masked places fail closed (complete=false, valOwners dropped).
		if ok {
			t.Fatalf("S7/R6(S1): recordings with m.Noise and no named masked places must fail closed (complete=false)")
		}
		if k, comp := known("other", "tok_fake123"); k || comp {
			t.Fatalf("S7b: unanchored Mock.Noise placeholder tok_fake123 must not enter valOwners and set must be incomplete; got k=%v comp=%v", k, comp)
		}
		if k, comp := known("other", "alice@fake.example"); k || comp {
			t.Fatalf("S7c: masked inner leaf alice@fake.example inside base64 JSON must not enter valOwners; got k=%v comp=%v", k, comp)
		}
	})

	t.Run("S8_EncodedJSON_MIME_SpacedHex_Double_PartialPad_NUL_Nested", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		rec := makeCollectTestMock("m-s8", `{"blob":"plain"}`, t0.Add(12*time.Second), models.LifetimePerTest)

		longJSON := `{"user":"alice","org":"acme","role":"admin","note":"hello world"}`
		b64Long := base64.StdEncoding.EncodeToString([]byte(longJSON))
		mimeB64 := b64Long[:76] + "\n" + b64Long[76:]

		rawHex := hex.EncodeToString([]byte(`{"a":"b"}`))
		spacedHex := "hex:" + rawHex[:2] + " " + rawHex[2:4] + " " + rawHex[4:]

		doubleB64 := base64.StdEncoding.EncodeToString([]byte(base64.StdEncoding.EncodeToString([]byte(`{"user":"alice","note":"old"}`))))
		partialPad := "eyJhIjoxfQ=" // {"a":1} missing second '='

		for _, tc := range []struct {
			name string
			val  string
		}{
			{"MIMEWrappedB64", mimeB64},
			{"SpacedHex", spacedHex},
			{"DoubleB64", doubleB64},
			{"PartialPadB64", partialPad},
		} {
			req := baseGuardReq(eng, ScopeOpenTest, `{"blob":"placeholder"}`, LearnCandidate{
				Mock:         rec,
				RecordedBody: []byte(`{"blob":"plain"}`),
			})
			req.Step2RefusesIDField = func(*models.Mock, string, string, string) bool { return false }
			req.ExtractLeafVals = func(body []byte, _ []string, add func(path, value string)) bool {
				if string(body) == `{"blob":"placeholder"}` {
					add("body.blob", tc.val)
					return true
				}
				add("body.blob", "plain")
				return true
			}
			dec := EvaluateLearnGuard(req)
			if dec.Allowed || dec.Reason != DenyUnsafePathOrValue {
				t.Fatalf("S8 %s: expected DenyUnsafePathOrValue, got allowed=%v reason=%s", tc.name, dec.Allowed, dec.Reason)
			}
		}

		// S8b: CollectForLearn trusts only req.Fields's own splitter (no custom
		// base64/hex decoder): NUL-joined scalar parts are indexed, while an
		// unsplit base64 blob is indexed as ONE value (not decoded).
		b64Blob := base64.StdEncoding.EncodeToString([]byte(`{"cust":"cust-nest-88"}`))
		nulScalar := "ok\x00part-nul-99"
		mBlob := makeCollectTestMock("m-blob", `{"outer":"`+b64Blob+`"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mNul := makeCollectTestMock("m-nul", `{"raw":"ignored"}`, t0.Add(13*time.Second), models.LifetimePerTest)

		_, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mBlob, mNul}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields: func(m *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				if m.Name == "m-nul" {
					emit("body.part", nulScalar)
					return []byte(`{"raw":"ignored"}`), nil, false, true
				}
				return simpleJSONCollectFields(m, emit)
			},
		})
		if !ok {
			t.Fatalf("expected complete=true")
		}
		if k, comp := known("other", "part-nul-99"); !comp || !k {
			t.Fatalf("S8b: NUL-joined scalar part-nul-99 must be in KnownInOther; got k=%v comp=%v", k, comp)
		}
		if k, comp := known("other", b64Blob); !comp || !k {
			t.Fatalf("S8b: unsplit base64 blob must be indexed as ONE value; got k=%v comp=%v", k, comp)
		}
		if k, comp := known("other", "cust-nest-88"); !comp || k {
			t.Fatalf("S8b: CollectForLearn must not run its own base64 decoder; got k=%v comp=%v", k, comp)
		}
	})

	t.Run("S5_FieldValsTotalBytesCap_FailsClosed", func(t *testing.T) {
		mA := makeCollectTestMock("m-fa", `{"a":"12345678901234567890"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mB := makeCollectTestMock("m-fb", `{"b":"12345678901234567890"}`, t0.Add(13*time.Second), models.LifetimePerTest)
		_, ok := CollectForLearn(LearnCollectRequest{
			Kind:               models.HTTP,
			Scope:              ScopeOpenTest,
			ShapeKey:           "POST:/items",
			WindowSchedule:     sched,
			CurrentStart:       t0.Add(10 * time.Second),
			CurrentEnd:         t0.Add(20 * time.Second),
			FirstTestStart:     t0.Add(10 * time.Second),
			MaxTotalFieldBytes: 30,
			Source:             sliceCollectSource([]*models.Mock{mA, mB}, true, nil),
			ShapeOf:            func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:             simpleJSONCollectFields,
		})
		if ok {
			t.Fatalf("S5: exceeding MaxTotalFieldBytes must return complete=false")
		}
	})

	t.Run("S6_CacheNamespace_IsolatesSharedGenericKind", func(t *testing.T) {
		eng := New(testJSONAdapter{}, true, false)
		mHBase := makeCollectTestMock("m-hb", `{"k":"hb"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mHBase.Kind = models.GENERIC
		mPulsar := makeCollectTestMock("m-pu", `{"k":"pu"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mPulsar.Kind = models.GENERIC

		recsHB, okHB := CollectForLearn(LearnCollectRequest{
			Engine:         eng,
			SetGen:         88,
			Kind:           models.GENERIC,
			CacheNamespace: "hbase",
			Scope:          ScopeOpenTest,
			ShapeKey:       "SHAPE",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mHBase}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "SHAPE", true },
			Fields:         simpleJSONCollectFields,
		})
		recsPU, okPU := CollectForLearn(LearnCollectRequest{
			Engine:         eng,
			SetGen:         88,
			Kind:           models.GENERIC,
			CacheNamespace: "pulsar",
			Scope:          ScopeOpenTest,
			ShapeKey:       "SHAPE",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mPulsar}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "SHAPE", true },
			Fields:         simpleJSONCollectFields,
		})
		if !okHB || len(recsHB) != 1 || recsHB[0].mock.Name != "m-hb" {
			t.Fatalf("S6 hbase namespace corrupted: ok=%v recs=%+v", okHB, recsHB)
		}
		if !okPU || len(recsPU) != 1 || recsPU[0].mock.Name != "m-pu" {
			t.Fatalf("S6 pulsar namespace collided with hbase: ok=%v recs=%+v", okPU, recsPU)
		}
	})

	t.Run("S9_KnownInOther_UsesLearnValueForms", func(t *testing.T) {
		m1 := makeCollectTestMock("m1", `{"id":"Cust-Alpha-99"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		_, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{m1}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if !ok {
			t.Fatalf("expected complete=true")
		}
		if k, comp := known("other", "  cust-alpha-99 "); !comp || !k {
			t.Fatalf("S9: KnownInOther must match trimmed/lowercased learnValueForms; got k=%v comp=%v", k, comp)
		}
	})

	t.Run("S10_NilScheduleInPresentPause_And_EdgeOwner", func(t *testing.T) {
		m := makeCollectTestMock("m-p", `{"k":"p"}`, t0.Add(25*time.Second), models.LifetimePerTest)
		_, okNil := CollectForLearn(LearnCollectRequest{
			Kind:         models.HTTP,
			Scope:        ScopePresentPause,
			ShapeKey:     "POST:/items",
			CurrentStart: t0.Add(21 * time.Second),
			CurrentEnd:   t0.Add(29 * time.Second),
			Source:       sliceCollectSource([]*models.Mock{m}, true, nil),
			ShapeOf:      func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:       simpleJSONCollectFields,
		})
		if okNil {
			t.Fatalf("S10: ScopePresentPause with nil WindowSchedule must fail closed (complete=false)")
		}

		// (b): edge-owned mock (outside [Start, End] with no recording test name)
		// must fail closed (complete=false) in both ScopeOpenTest and ScopePresentPause.
		edgeMock := makeCollectTestMock("m-edge", `{"k":"e"}`, t0.Add(20*time.Second+models.MockWindowEdgeSkew/2), models.LifetimePerTest)
		edgeMock.TestModeInfo.LifetimeDerived = true
		_, okOpen := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{edgeMock}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if okOpen {
			t.Fatalf("S10/R5(b): edge mock without recording test name must fail closed in ScopeOpenTest; got ok=%v", okOpen)
		}
		_, okPause := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopePresentPause,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(20*time.Second + time.Microsecond),
			CurrentEnd:     t0.Add(29 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{edgeMock}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if okPause {
			t.Fatalf("S10/R5(b): edge mock without recording test name must fail closed in ScopePresentPause; got ok=%v", okPause)
		}
	})
}
