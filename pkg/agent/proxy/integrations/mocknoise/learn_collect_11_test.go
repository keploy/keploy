package mocknoise

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestCollectForLearn_1ToS6AndParity verifies all six blocking
// findings from prior revision (S1-S6) plus Row 29 parity (L1, L3, L4) and
// empty keployPIIFields entries (T1):
//   - S1: unnamed m.Noise must fail closed even when Spec.ReqBodyNoise or
//     keployPIIFields is non-empty, and whole-body ReqBodyNoise ("*"/"body")
//     must fail closed (L1).
//   - S2: isPlaceStrictlyInside / pathListStats must strip Kafka/envelope
//     prefixes identically to parseMaybePlace.
//   - S3: ScopePresentPause must fail closed when a recording lies in >1 test
//     window (matching ScopeOpenTest).
//   - S4: ScopeOpenTest must fail closed when recordingTestCaseName matches
//     CurrentTestCase while recTS lies strictly inside another test's window.
//   - S5: InFlightInto must fail closed even when two following test windows
//     share the same Start timestamp (both ScopeOpenTest and ScopePresentPause).
//   - S6: NewDecodedJSONBody(val, nil) must use bounded non-HTML-escaping
//     encoding (no >MaxBodyBytes allocation on \x00/&/<>/[]byte, no HTML
//     escaping drift, depth-guarded, exact raw-body parity for null/non-JSON/budget).
func TestCollectForLearn_1ToS6AndParity(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "t2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	})

	t.Run("S1_UnnamedNoiseWithReqBodyNoiseOrPIIFields_AndWholeBodyAndEmptyPII", func(t *testing.T) {
		// S1a: m.Noise + unrelated Spec.ReqBodyNoise -> complete=false.
		m1 := makeCollectTestMock("m-noise-rbn", `{"ts":"123","secret":"sk-live-secret-999","cust":"c1"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		m1.Spec.Metadata = map[string]string{"test_case": "t1"}
		m1.Spec.ReqBodyNoise = map[string][]string{"body.ts": {}}
		m1.Noise = []string{"^sk-live-secret-999$"}
		_, known1, ok1 := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{m1}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if ok1 {
			t.Fatalf("S1a: unnamed m.Noise alongside Spec.ReqBodyNoise must fail closed (complete=false)")
		}
		if k, comp := known1("other", "sk-live-secret-999"); k || comp {
			t.Fatalf("S1a: valOwners must be dropped; got k=%v comp=%v", k, comp)
		}

		// S1b: extra unnamed m.Noise pattern alongside keployPIIFields -> complete=false.
		m2 := makeCollectTestMock("m-noise-extra-pii", `{"email":"alice@fake.example","auth":"tok_fake123","cust":"c1"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		m2.Spec.Metadata = map[string]string{
			"test_case":          "t1",
			"keployPII":          "v1:k",
			PIIFieldsMetadataKey: "email: body.email",
		}
		m2.Noise = []string{"^alice@fake.example$", "tok_.*"}
		_, known2, ok2 := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{m2}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if ok2 {
			t.Fatalf("S1b: extra unnamed m.Noise pattern alongside keployPIIFields must fail closed (complete=false)")
		}
		if k, comp := known2("other", "tok_fake123"); k || comp {
			t.Fatalf("S1b: valOwners must be dropped; got k=%v comp=%v", k, comp)
		}

		// L1: whole-body mask "*" or "body" in ReqBodyNoise -> complete=false.
		for _, wholeKey := range []string{"*", "body", "request.body"} {
			mw := makeCollectTestMock("m-whole-"+wholeKey, `{"cust":"c1"}`, t0.Add(12*time.Second), models.LifetimePerTest)
			mw.Spec.Metadata = map[string]string{"test_case": "t1"}
			mw.Spec.ReqBodyNoise = map[string][]string{wholeKey: {}}
			if _, okW := CollectForLearn(LearnCollectRequest{
				Kind:            models.HTTP,
				Scope:           ScopeOpenTest,
				ShapeKey:        "POST:/items",
				WindowSchedule:  sched,
				CurrentTestCase: "t1",
				CurrentStart:    t0.Add(10 * time.Second),
				CurrentEnd:      t0.Add(20 * time.Second),
				FirstTestStart:  t0.Add(10 * time.Second),
				Source:          sliceCollectSource([]*models.Mock{mw}, true, nil),
				ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
				Fields:          simpleJSONCollectFields,
			}); okW {
				t.Fatalf("L1: whole-body ReqBodyNoise key %q must fail closed (complete=false)", wholeKey)
			}
		}

		// T1: empty / whitespace keployPIIFields entries -> complete=false.
		for _, badPII := range []string{"", "   ", "email: ", "email: body.email, ", ","} {
			mp := makeCollectTestMock("m-bad-pii", `{"email":"a@b.c","cust":"c1"}`, t0.Add(12*time.Second), models.LifetimePerTest)
			mp.Spec.Metadata = map[string]string{
				"test_case":          "t1",
				PIIFieldsMetadataKey: badPII,
			}
			if _, okP := CollectForLearn(LearnCollectRequest{
				Kind:            models.HTTP,
				Scope:           ScopeOpenTest,
				ShapeKey:        "POST:/items",
				WindowSchedule:  sched,
				CurrentTestCase: "t1",
				CurrentStart:    t0.Add(10 * time.Second),
				CurrentEnd:      t0.Add(20 * time.Second),
				FirstTestStart:  t0.Add(10 * time.Second),
				Source:          sliceCollectSource([]*models.Mock{mp}, true, nil),
				ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
				Fields:          simpleJSONCollectFields,
			}); okP {
				t.Fatalf("T1: empty keployPIIFields %q must fail closed (complete=false)", badPII)
			}
		}
	})

	t.Run("S2_KafkaPrefixedPathListStatsParity", func(t *testing.T) {
		// S2a: Kafka-prefixed unsplit parent with deeper child blob[0] -> strictly inside (true).
		if !isPlaceStrictlyInside("topics[0].partitions[0].records[0].value.blob", "blob[0]") {
			t.Fatalf("S2a: blob[0] must be strictly inside topics[0].partitions[0].records[0].value.blob")
		}
		// S2b: Identical leaf with Kafka prefix on child -> NOT strictly inside (false).
		if isPlaceStrictlyInside("body.blob[0]", "topics[0].partitions[0].records[0].value.blob[0]") {
			t.Fatalf("S2b: Kafka-prefixed identical leaf must NOT be strictly inside body.blob[0]")
		}
		// End-to-end CollectForLearn check for S2a.
		mKafka := makeCollectTestMock("m-kafka-blob", `{"blob":"secret-in-list"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mKafka.Kind = models.GENERIC
		mKafka.Spec.Metadata = map[string]string{
			"test_case":          "t1",
			PIIFieldsMetadataKey: "email: blob[0]",
		}
		_, okK := CollectForLearn(LearnCollectRequest{
			Kind:            models.GENERIC,
			Scope:           ScopeOpenTest,
			ShapeKey:        "kafka:produce",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mKafka}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "kafka:produce", true },
			Fields: func(m *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				emit("topics[0].partitions[0].records[0].value.blob", "unsplit-blob")
				return []byte(m.Spec.HTTPReq.Body), nil, false, true
			},
		})
		if okK {
			t.Fatalf("S2a e2e: unsplit Kafka parent with child mask blob[0] must fail closed (complete=false)")
		}
		// S2b e2e: identical leaf emitted as body.blob[0] with Kafka-prefixed mask -> complete=true.
		mKafkaSame := makeCollectTestMock("m-kafka-same", `{"blob":["secret"]}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mKafkaSame.Kind = models.GENERIC
		mKafkaSame.Spec.Metadata = map[string]string{
			"test_case":          "t1",
			PIIFieldsMetadataKey: "email: topics[0].partitions[0].records[0].value.blob[0]",
		}
		_, okKSame := CollectForLearn(LearnCollectRequest{
			Kind:            models.GENERIC,
			Scope:           ScopeOpenTest,
			ShapeKey:        "kafka:produce",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mKafkaSame}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "kafka:produce", true },
			Fields: func(m *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				emit("body.blob[0]", "secret")
				return []byte(m.Spec.HTTPReq.Body), nil, false, true
			},
		})
		if !okKSame {
			t.Fatalf("S2b e2e: identical leaf body.blob[0] with Kafka-prefixed mask must stay complete=true")
		}
	})

	t.Run("S3_ScopePresentPause_OverlappingTestWindowsFailsClosed", func(t *testing.T) {
		schedOverlap := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "t2", Start: t0.Add(10 * time.Second), End: t0.Add(25 * time.Second)},
			{TestCase: "t3", Start: t0.Add(35 * time.Second), End: t0.Add(45 * time.Second)},
		})
		mOverlap := makeCollectTestMock("m-overlap", `{"k":"v"}`, t0.Add(15*time.Second), models.LifetimePerTest)
		mOverlap.Spec.Metadata = map[string]string{"test_case": "t1"}
		_, okPause := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopePresentPause,
			ShapeKey:       "POST:/items",
			WindowSchedule: schedOverlap,
			CurrentStart:   t0.Add(26 * time.Second),
			CurrentEnd:     t0.Add(34 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mOverlap}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if okPause {
			t.Fatalf("S3: ScopePresentPause must fail closed when a recording lies in >1 test window")
		}
		// Startup recording with test_case in ScopePresentPause -> PlacementOtherTest (never PlacementOwnScope).
		mStartPause := makeCollectTestMock("m-startup-pause", `{"k":"s"}`, t0.Add(5*time.Second), models.LifetimePerTest)
		mStartPause.Spec.Metadata = map[string]string{"test_case": "t1"}
		recsSP, okSP := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopePresentPause,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(21 * time.Second),
			CurrentEnd:     t0.Add(29 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mStartPause}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if !okSP || len(recsSP) != 1 || recsSP[0].placement != PlacementOtherTest {
			t.Fatalf("S3/T2: startup mock with test_case in ScopePresentPause must be PlacementOtherTest; got ok=%v recs=%+v", okSP, recsSP)
		}
	})

	t.Run("S4_ScopeOpenTest_OtherTestWindowWithOwnTestCaseFailsClosed", func(t *testing.T) {
		mWrongWin := makeCollectTestMock("m-in-t2-labeled-t1", `{"k":"from-t2"}`, t0.Add(35*time.Second), models.LifetimePerTest)
		mWrongWin.Spec.Metadata = map[string]string{"test_case": "t1"}
		_, ok := CollectForLearn(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mWrongWin}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if ok {
			t.Fatalf("S4: recording strictly inside t2 window carrying test_case=t1 must fail closed (complete=false), never PlacementOwnScope")
		}
	})

	t.Run("S5_TiedStartWindows_InFlightIntoFailsClosedInBothScopes", func(t *testing.T) {
		schedTied := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "t2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
			{TestCase: "t3", Start: t0.Add(30 * time.Second), End: t0.Add(45 * time.Second)},
		})
		mTiedIF := makeCollectTestMock("m-tied-inflight", `{"k":"if"}`, t0.Add(25*time.Second), models.LifetimePerTest)
		mTiedIF.Kind = models.GENERIC
		mTiedIF.Spec.ReqTimestampMock = t0.Add(25 * time.Second)
		mTiedIF.Spec.ResTimestampMock = t0.Add(32 * time.Second)

		if _, okPause := CollectForLearn(LearnCollectRequest{
			Kind:           models.GENERIC,
			Scope:          ScopePresentPause,
			ShapeKey:       "POST:/items",
			WindowSchedule: schedTied,
			CurrentStart:   t0.Add(21 * time.Second),
			CurrentEnd:     t0.Add(29 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mTiedIF}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		}); okPause {
			t.Fatalf("S5 pause: InFlightInto tied-start windows must fail closed (complete=false)")
		}

		if _, okOpen := CollectForLearn(LearnCollectRequest{
			Kind:            models.GENERIC,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  schedTied,
			CurrentTestCase: "t2",
			CurrentStart:    t0.Add(30 * time.Second),
			CurrentEnd:      t0.Add(40 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mTiedIF}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		}); okOpen {
			t.Fatalf("S5 open: InFlightInto tied-start windows must fail closed (complete=false)")
		}
	})

	t.Run("S6_DecodedJSONBody_BoundedNonHTMLEscapingAndRawParity", func(t *testing.T) {
		// S6a: HTML chars (&, <, >) must NOT be HTML-escaped (raw-body parity).
		mHTML := makeCollectTestMock("m-html", "", t0.Add(12*time.Second), models.LifetimePerTest)
		mHTML.Spec.Metadata = map[string]string{"test_case": "t1"}
		recsHTML, okHTML := CollectForLearn(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mHTML}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields: func(_ *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				emit("body.u", "a&b<c>d")
				return nil, NewDecodedJSONBody(map[string]any{"u": "a&b<c>d"}, nil), false, true
			},
		})
		if !okHTML || len(recsHTML) != 1 {
			t.Fatalf("S6a: expected ok=true and 1 rec; got ok=%v len=%d", okHTML, len(recsHTML))
		}
		if !bytes.Equal(recsHTML[0].recordedBody, []byte(`{"u":"a&b<c>d"}`)) {
			t.Fatalf("S6a: decoded JSONBody must not HTML-escape &/<>; got %q", string(recsHTML[0].recordedBody))
		}

		// S6b: JSON null parity (NewDecodedJSONBody(nil, nil) == raw "null").
		mNull := makeCollectTestMock("m-null", "", t0.Add(12*time.Second), models.LifetimePerTest)
		mNull.Spec.Metadata = map[string]string{"test_case": "t1"}
		recsNull, okNull := CollectForLearn(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mNull}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields: func(_ *models.Mock, _ func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				return nil, NewDecodedJSONBody(nil, nil), false, true
			},
		})
		if !okNull || len(recsNull) != 1 || string(recsNull[0].recordedBody) != "null" || recsNull[0].recordedJSON == nil {
			t.Fatalf("S6b: NewDecodedJSONBody(nil, nil) must match raw null parity; got ok=%v recs=%+v", okNull, recsNull)
		}

		// S6c: 6x NUL expansion rejected cleanly by bounded encoder + deep value rejected without stack overflow.
		mNUL := makeCollectTestMock("m-nul", "", t0.Add(12*time.Second), models.LifetimePerTest)
		mNUL.Spec.Metadata = map[string]string{"test_case": "t1"}
		if _, okNUL := CollectForLearn(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			MaxBodyBytes:    1024,
			Source:          sliceCollectSource([]*models.Mock{mNUL}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields: func(_ *models.Mock, _ func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				return nil, NewDecodedJSONBody(map[string]any{"k": strings.Repeat("\x00", 300)}, nil), false, true
			},
		}); okNUL {
			t.Fatalf("S6c: 6x expanded NUL payload exceeding MaxBodyBytes must fail closed (complete=false)")
		}

		// S6d: Cyclic map in NewDecodedJSONBody must fail closed without panicking/stack overflow.
		cyclic := map[string]any{}
		cyclic["self"] = cyclic
		mCyc := makeCollectTestMock("m-cyclic", "", t0.Add(12*time.Second), models.LifetimePerTest)
		mCyc.Spec.Metadata = map[string]string{"test_case": "t1"}
		if _, okCyc := CollectForLearn(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mCyc}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields: func(_ *models.Mock, _ func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				return nil, NewDecodedJSONBody(cyclic, nil), false, true
			},
		}); okCyc {
			t.Fatalf("S6d: cyclic decoded JSONBody must fail closed cleanly (complete=false)")
		}

		// L4: NewJSONBody(nonJSON) must match raw non-JSON parity (recJSON == nil).
		mNonJSON := makeCollectTestMock("m-nonjson", "", t0.Add(12*time.Second), models.LifetimePerTest)
		mNonJSON.Spec.Metadata = map[string]string{"test_case": "t1"}
		recsNJ, okNJ := CollectForLearn(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mNonJSON}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields: func(_ *models.Mock, _ func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				return nil, NewJSONBody([]byte("not-json-plain-text")), false, true
			},
		})
		if !okNJ || len(recsNJ) != 1 || recsNJ[0].recordedJSON != nil {
			t.Fatalf("L4: NewJSONBody(nonJSON) must match raw non-JSON parity (recordedJSON==nil); got ok=%v recs=%+v", okNJ, recsNJ)
		}

		// L3: Exact MaxTotalBytes parity between raw JSON body and NewDecodedJSONBody(val, nil).
		rawBytes := []byte(`{"a":"1","b":"2","c":"3","d":"4","e":"5"}`)
		var decodedVal any
		if err := json.Unmarshal(rawBytes, &decodedVal); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		mRaw := makeCollectTestMock("m-raw-budget", "", t0.Add(12*time.Second), models.LifetimePerTest)
		mRaw.Spec.Metadata = map[string]string{"test_case": "t1"}
		mDec := makeCollectTestMock("m-dec-budget", "", t0.Add(12*time.Second), models.LifetimePerTest)
		mDec.Spec.Metadata = map[string]string{"test_case": "t1"}
		const tightBudget = 300 // fits len(rawBytes)=41 + rec overhead 128 + name + shape (~257B), fails old ~450B overcharge
		_, okRaw := CollectForLearn(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			MaxTotalBytes:   tightBudget,
			Source:          sliceCollectSource([]*models.Mock{mRaw}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields: func(_ *models.Mock, _ func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				return rawBytes, nil, false, true
			},
		})
		_, okDec := CollectForLearn(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  sched,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			MaxTotalBytes:   tightBudget,
			Source:          sliceCollectSource([]*models.Mock{mDec}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields: func(_ *models.Mock, _ func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				return nil, NewDecodedJSONBody(decodedVal, nil), false, true
			},
		})
		if okRaw != okDec || !okDec {
			t.Fatalf("L3: raw vs NewDecodedJSONBody budget parity mismatch: okRaw=%v okDec=%v", okRaw, okDec)
		}
	})
}
