package mocknoise

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestCollectForLearn25f0cf5f_AndB1B4 reproduces every [S]
// finding from R3 (B1-B4) and mirror prior revision (S1-S6).
func TestCollectForLearn25f0cf5f_AndB1B4(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
	})

	t.Run("B1_S1_HasMaskedPlaceInside_ArrayNumericWildcardAndEmptyPath", func(t *testing.T) {
		cases := []struct {
			name         string
			emitPath     string
			piiMeta      string
			reqBodyNoise map[string][]string
		}{
			{"blob_vs_array_index", "body.blob", "email: body.blob[0]", nil},
			{"blob_vs_reqbodynoise_index", "body.blob", "", map[string][]string{"body.blob[0]": {}}},
			{"nested_array_index", "body.blob[0]", "email: body.blob[0][1]", nil},
			{"protobuf_numeric_child", "body.1", "email: body.1.2", nil},
			{"grpc_numeric_child", "body.2", "email: grpc.body.2.3", nil},
			{"wildcard_child", "body.blob", "email: body.blob.*", nil},
			{"empty_path_with_pii", "", "email: body.email", nil},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := makeCollectTestMock("m-"+tc.name, `{"blob":"opaque"}`, t0.Add(12*time.Second), models.LifetimePerTest)
				if tc.piiMeta != "" {
					m.Spec.Metadata = map[string]string{
						PIIFieldsMetadataKey: tc.piiMeta,
						PIINoiseMetadataKey:  "v1",
					}
					m.Noise = []string{"^alice@fake.example$"}
				}
				if tc.reqBodyNoise != nil {
					m.Spec.ReqBodyNoise = tc.reqBodyNoise
				}
				_, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
					Kind:           models.HTTP,
					Scope:          ScopeOpenTest,
					ShapeKey:       "POST:/items",
					WindowSchedule: sched,
					CurrentStart:   t0.Add(10 * time.Second),
					CurrentEnd:     t0.Add(20 * time.Second),
					FirstTestStart: t0.Add(10 * time.Second),
					Source:         sliceCollectSource([]*models.Mock{m}, true, nil),
					ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
					Fields: func(_ *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
						emit(tc.emitPath, "opaque-secret-blob")
						return []byte(`{"blob":"opaque"}`), nil, false, true
					},
				})
				if ok {
					t.Fatalf("%s: masked place strictly inside unsplit %q must return complete=false", tc.name, tc.emitPath)
				}
				if k, _ := known("other", "opaque-secret-blob"); k {
					t.Fatalf("%s: unsplit blob containing masked place must not enter valOwners", tc.name)
				}
			})
		}
	})

	t.Run("S2_ReqBodyNoise_ActiveInMaybeMaskedPlace", func(t *testing.T) {
		m := makeCollectTestMock("m-rbn-only", `{"items":[{"secret":"s1"}]}`, t0.Add(12*time.Second), models.LifetimePerTest)
		m.Spec.ReqBodyNoise = map[string][]string{"body.items[0].secret": {}}
		rpm := NewRequestPlaceMatcher(m)
		if !rpm.maybeMaskedPlace("body.items[].secret") {
			t.Fatalf("S2: RequestPlaceMatcher.maybeMaskedPlace must recognize ReqBodyNoise even when Metadata and Noise are nil")
		}
	})

	t.Run("B2_S5_WholeRecMasked_PIINoiseProof_And_EmptyPathReqBodyNoise", func(t *testing.T) {
		// B2: unproofed keployRedaction skips values -> must fail closed (valOwnersComplete=false, ok=false)
		mUnproofed := makeCollectTestMock("m-unproofed", `{"customer_id":"cust-A","phone":"fake-999"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mUnproofed.Spec.Metadata = map[string]string{"keployRedaction": "v1"}
		_, knownUnp, okUnp := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mUnproofed}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if okUnp {
			t.Fatalf("B2: wholeRecMasked recording must fail closed (complete=false)")
		}
		if _, comp := knownUnp("m2", "cust-A"); comp {
			t.Fatalf("B2: wholeRecMasked recording must mark valOwnersComplete=false so knownInOther never returns (false, true)")
		}

		// S5a/R5(a): keployRedaction has no named-place proof -> must fail closed (complete=false),
		// while named PIIFields + keployPIINoise + non-empty Noise (WITHOUT keployRedaction) keeps
		// clear sibling cust-other-99 in valOwners and excludes masked phone.
		mProofRed := makeCollectTestMock("m-proof-red", `{"phone":"555-0100","secret":"sk-fake-1","customer":"cust-other-99"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mProofRed.Spec.Metadata = map[string]string{
			"keployPII":          "v1:k",
			PIIFieldsMetadataKey: "phone: body.phone",
			PIINoiseMetadataKey:  "v1",
			"keployRedaction":    "v1",
		}
		mProofRed.Noise = []string{"^555-0100$", "^sk-fake-1$"}
		_, knownProofRed, okProofRed := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mProofRed}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if okProofRed {
			t.Fatalf("S5a/R5(a): keployRedaction must fail closed (complete=false), no proof from keployRedaction")
		}
		if k, comp := knownProofRed("m-t1", "cust-other-99"); comp || k {
			t.Fatalf("S5a/R5(a): keployRedaction must drop valOwners and mark incomplete; got k=%v comp=%v", k, comp)
		}

		mNamedPII := makeCollectTestMock("m-named-pii", `{"phone":"555-0100","customer":"cust-other-99"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mNamedPII.Spec.Metadata = map[string]string{
			"keployPII":          "v1:k",
			PIIFieldsMetadataKey: "phone: body.phone",
			PIINoiseMetadataKey:  "v1",
		}
		mNamedPII.Noise = []string{"^555-0100$"}
		_, knownNamed, okNamed := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mNamedPII}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if !okNamed {
			t.Fatalf("S5a/R5(a): named PIIFields with matching leaf and non-empty Noise must stay complete=true")
		}
		if k, comp := knownNamed("m-t1", "cust-other-99"); !comp || !k {
			t.Fatalf("S5a/R5(a): clear sibling cust-other-99 must remain indexed in valOwners; got k=%v comp=%v", k, comp)
		}
		if k, comp := knownNamed("m-t1", "555-0100"); !comp || k {
			t.Fatalf("S5a/R5(a): masked phone 555-0100 must not enter valOwners; got k=%v comp=%v", k, comp)
		}

		// L4 non-regression: same leaf depth with array wildcard vs concrete index
		// (body.items[].email vs body.items[0].email) is NOT strictly inside.
		if isPlaceStrictlyInside("body.items[].email", "body.items[0].email") {
			t.Fatalf("L4: body.items[].email must NOT be strictly inside body.items[0].email (same leaf depth)")
		}

		// S5b: ReqBodyNoise with positional path == "" must not leak secret-val into valOwners
		mPosRBN := makeCollectTestMock("m-pos-rbn", `{"secret":"secret-val"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mPosRBN.Spec.ReqBodyNoise = map[string][]string{"body.secret": {}}
		_, knownPos, okPos := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mPosRBN}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields: func(_ *models.Mock, emit func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				emit("", "secret-val")
				return []byte(`{"secret":"secret-val"}`), nil, false, true
			},
		})
		if okPos {
			t.Fatalf("S5b: positional path=\"\" with ReqBodyNoise must fail closed (complete=false)")
		}
		if k, _ := knownPos("other", "secret-val"); k {
			t.Fatalf("S5b: secret-val under ReqBodyNoise with path=\"\" leaked into valOwners")
		}
	})

	t.Run("B3_CapEarlyStop_WholeFalse_CachedNotTransient", func(t *testing.T) {
		var scans atomic.Int32
		all := make([]*models.Mock, 20)
		for i := range all {
			all[i] = makeCollectTestMock(
				fmt.Sprintf("m-cap-%d", i),
				fmt.Sprintf(`{"k":"v-%02d-%s"}`, i, strings.Repeat("a", 80)),
				t0.Add(12*time.Second),
				models.LifetimePerTest,
			)
		}
		cache := NewLearnCollectCache()
		req := LearnCollectRequest{
			Cache:          cache,
			SetGen:         201,
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			MaxTotalBytes:  400,
			Source: func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				scans.Add(1)
				for _, m := range all {
					mm := m
					if !visit(mm.Name, func() (*models.Mock, error) { return mm, nil }) {
						return false, nil // Standard source returns whole=false on early stop
					}
				}
				return true, nil
			},
			ShapeOf: func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:  simpleJSONCollectFields,
		}
		for i := 0; i < 5; i++ {
			if _, ok := CollectForLearn(req); ok {
				t.Fatalf("B3 call %d: expected complete=false on budget overflow", i)
			}
		}
		if scans.Load() != 1 {
			t.Fatalf("B3: deterministic budget early-stop must be cached for SetGen (scans=1), got scans=%d", scans.Load())
		}
	})

	t.Run("B4_S3_JSONBodyChargedToBudget_And_NoScanStormOnCacheCapOrStaleSetGen", func(t *testing.T) {
		bigRaw := []byte(fmt.Sprintf(`{"payload":"%s"}`, strings.Repeat("z", 4096)))
		all := []*models.Mock{
			makeCollectTestMock("m-jb-1", `{}`, t0.Add(12*time.Second), models.LifetimePerTest),
			makeCollectTestMock("m-jb-2", `{}`, t0.Add(13*time.Second), models.LifetimePerTest),
		}
		_, okJB := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			MaxTotalBytes:  2048,
			Source:         sliceCollectSource(all, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields: func(_ *models.Mock, _ func(path, val string)) ([]byte, *JSONBody, bool, bool) {
				return nil, NewJSONBody(bigRaw), false, true
			},
		})
		if okJB {
			t.Fatalf("B4/S3a: jsonBody-only Fields returning 4096B must exceed MaxTotalBytes=2048 and return complete=false")
		}

		// S3b: stale SetGen (< cache.setGen) must fail closed without launching uncoalesced scans
		var staleScans atomic.Int32
		mSm := makeCollectTestMock("m-sm", `{"k":"v"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		cache := NewLearnCollectCache()
		req100 := LearnCollectRequest{
			Cache:          cache,
			SetGen:         100,
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mSm}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		}
		if _, ok100 := CollectForLearn(req100); !ok100 {
			t.Fatalf("initial SetGen=100 failed")
		}
		req99 := req100
		req99.SetGen = 99
		req99.Source = func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
			staleScans.Add(1)
			return sliceCollectSource([]*models.Mock{mSm}, true, nil)(visit)
		}
		if _, ok99 := CollectForLearn(req99); ok99 || staleScans.Load() != 0 {
			t.Fatalf("S3b: stale SetGen=99 must fail closed with 0 scans; got ok=%v scans=%d", ok99, staleScans.Load())
		}
	})

	t.Run("S4_HexNested_Base64Array_EmptyContainers_TripleHex", func(t *testing.T) {
		mustRefuse := []struct {
			name string
			val  string
		}{
			{"hex_b64_array", hex.EncodeToString([]byte(base64.StdEncoding.EncodeToString([]byte(`[{"cust":"c1"}]`))))},
			{"hex_b64_empty_obj", hex.EncodeToString([]byte(base64.StdEncoding.EncodeToString([]byte(`{}`))))},
			{"hex_b64_empty_arr", hex.EncodeToString([]byte(base64.StdEncoding.EncodeToString([]byte(`[]`))))},
			{"hex_b64_int_arr", hex.EncodeToString([]byte(base64.StdEncoding.EncodeToString([]byte(`[1]`))))},
			{"hex_b64_newline_obj", hex.EncodeToString([]byte(base64.StdEncoding.EncodeToString([]byte("{\n\"a\":1}"))))},
			{"hex_b64_space_obj", hex.EncodeToString([]byte(base64.StdEncoding.EncodeToString([]byte(` {"a":1}`))))},
			{"hex_space_hex_obj", hex.EncodeToString([]byte(" 7b7d"))},
			{"triple_hex_obj", hex.EncodeToString([]byte(hex.EncodeToString([]byte(hex.EncodeToString([]byte(`{"u":"a"}`))))))},
		}
		for _, tc := range mustRefuse {
			if !isJSONContainerValue(tc.val) {
				t.Fatalf("S4 %s (%q): expected isJSONContainerValue=true", tc.name, tc.val)
			}
		}
		for _, plain := range []string{"deadbeef12345678", "61626364", "0123456789abcdef"} {
			if isJSONContainerValue(plain) {
				t.Fatalf("S4 plain hex ID %q must NOT be refused as JSON container", plain)
			}
		}
	})

	t.Run("S6_IdenticalStartEnd_CurrentTestCase_EdgeOwner", func(t *testing.T) {
		schedSame := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "t2", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		})
		mEdge := makeCollectTestMock("m-t1-edge", `{"k":"t1"}`, t0.Add(20*time.Second+50*time.Microsecond), models.LifetimePerTest)
		mEdge.Spec.ResTimestampMock = t0.Add(20*time.Second + 60*time.Microsecond)
		mEdge.TestModeInfo.LifetimeDerived = true

		_, ok := CollectForLearn(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  schedSame,
			CurrentTestCase: "t2",
			CurrentStart:    t0.Add(10 * time.Second),
			CurrentEnd:      t0.Add(20 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mEdge}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if ok {
			t.Fatalf("S6/R5(b): identical [Start,End] + edge mock without recording test name must fail closed (complete=false); got ok=%v", ok)
		}
	})
}
