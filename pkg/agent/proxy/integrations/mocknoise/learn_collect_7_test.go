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

// TestCollectForLearn_SplitterAndMaskBoundaries verifies the (a)+(b)+(c) contract:
//   - S1: overlapping-start EdgeOwner, CurrentTestCase priority, gap-start zero-end
//   - (a): CollectForLearn trusts only req.Fields's own splitter (no custom decoder)
//   - (b) / S2: masked place strictly inside unsplit value -> skipped AND shape complete=false;
//     keployRedaction without proof skips all values from valOwners/fieldVals
//   - (c) / S3: ONE unified byte counter over valOwners + fieldVals + entries ->
//     over limit returns complete=false and drops everything; plus bounded cache
//     entries, stale SetGen non-eviction, negative caps, transient load/nil retry
//   - S4: EvaluateLearnGuard isJSONContainerValue refuses depth>3, uppercase
//     nested hex ("3742..."), and 2-byte base64 JSON ("e30=", "W10=")
func TestCollectForLearn6029883_FourS(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	t.Run("S1a_OverlappingStart_EdgeOwner_NotLeakedAsOwnScope", func(t *testing.T) {
		schedOverlap := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "t2", Start: t0.Add(10 * time.Second), End: t0.Add(25 * time.Second)},
		})
		mT2Edge := makeCollectTestMock("m-t2-edge", `{"k":"t2"}`, t0.Add(25*time.Second+50*time.Microsecond), models.LifetimePerTest)
		mT2Edge.Spec.ResTimestampMock = t0.Add(25*time.Second + 60*time.Microsecond)
		mT2Edge.TestModeInfo.LifetimeDerived = true

		_, ok := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: schedOverlap,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mT2Edge}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if ok {
			t.Fatalf("S1a/R5(b): edge-skew mock without recording test name must fail closed (complete=false), got ok=%v", ok)
		}
	})

	t.Run("S1b_OverlappingStart_CurrentTestCase_And_GapStartZeroEnd", func(t *testing.T) {
		schedOverlap := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "t2", Start: t0.Add(10 * time.Second), End: t0.Add(25 * time.Second)},
		})
		mT2Only := makeCollectTestMock("m-t2-only", `{"k":"t2"}`, t0.Add(22*time.Second), models.LifetimePerTest)
		recs, ok := CollectForLearn(LearnCollectRequest{
			Kind:            models.HTTP,
			Scope:           ScopeOpenTest,
			ShapeKey:        "POST:/items",
			WindowSchedule:  schedOverlap,
			CurrentTestCase: "t1",
			CurrentStart:    t0.Add(10 * time.Second),
			FirstTestStart:  t0.Add(10 * time.Second),
			Source:          sliceCollectSource([]*models.Mock{mT2Only}, true, nil),
			ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:          simpleJSONCollectFields,
		})
		if !ok || len(recs) != 1 || recs[0].placement != PlacementOtherTest {
			t.Fatalf("S1b: CurrentTestCase=t1 must resolve t1 [10s,20s], not t2 [10s,25s]; got ok=%v recs=%+v", ok, recs)
		}

		// Ambiguous overlapping Start without CurrentTestCase and without CurrentEnd must fail closed.
		_, okAmb := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: schedOverlap,
			CurrentStart:   t0.Add(10 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mT2Only}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if okAmb {
			t.Fatalf("S1b: ambiguous overlapping start without CurrentTestCase/CurrentEnd must fail closed")
		}

		schedDisjoint := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
			{TestCase: "t2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
		})
		mGap := makeCollectTestMock("m-gap", `{"k":"g"}`, t0.Add(15*time.Second), models.LifetimePerTest)
		_, okInv := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: schedDisjoint,
			CurrentStart:   t0.Add(25 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mGap}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if okInv {
			t.Fatalf("S1b: CurrentStart=25s with zero CurrentEnd must fail closed (not resolve inverted [25s,20s])")
		}
	})

	t.Run("S2_Inbox2111_MaskedInsideUnsplitValue_And_AllowsPerPlaceIndexing", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		})
		b64 := "base64:" + base64.StdEncoding.EncodeToString([]byte(`{"email":"alice@fake.example","ok":"clear-77"}`))

		// (b) Masked place strictly inside an unsplit value (keployPIIFields: body.blob.email
		// under unsplit body.blob): skip value from valOwners/fieldVals AND shape complete=false.
		mParent := makeCollectTestMock("m-parent", `{"blob":"`+b64+`","ok":"clear-1"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mParent.Spec.Metadata = map[string]string{PIIFieldsMetadataKey: "body.blob.email"}
		mOtherShape := makeCollectTestMock("m-other-shape", `{"tag":"other-ok"}`, t0.Add(12*time.Second), models.LifetimePerTest)

		recsParent, knownParent, okParent := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/masked-blob",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mParent, mOtherShape}, true, nil),
			ShapeOf: func(m *models.Mock) (string, bool) {
				if m.Name == "m-other-shape" {
					return "GET:/other", true
				}
				return "POST:/masked-blob", true
			},
			Fields: simpleJSONCollectFields,
		})
		if okParent || len(recsParent) != 0 {
			t.Fatalf("S2(b): masked place inside unsplit body.blob must make shape complete=false; got ok=%v len=%d", okParent, len(recsParent))
		}
		if k, comp := knownParent("other", b64); comp || k {
			t.Fatalf("S2(b)/R5(a): unsplit blob containing masked place must fail closed (k=false, comp=false); got k=%v comp=%v", k, comp)
		}
		if k, comp := knownParent("other", "alice@fake.example"); comp || k {
			t.Fatalf("S2(b)/R5(a): inner masked value must not enter valOwners and set must be incomplete; got k=%v comp=%v", k, comp)
		}

		// Same check even when keployPIINoise proof is present (m.Noise cannot match base64 outer blob).
		mParentProof := makeCollectTestMock("m-parent-proof", `{"blob":"`+b64+`"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mParentProof.Spec.Metadata = map[string]string{
			PIIFieldsMetadataKey: "body.blob.email",
			PIINoiseMetadataKey:  "v1",
		}
		mParentProof.Noise = []string{"^alice@fake.example$"}
		_, knownProof, okProof := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/masked-blob",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mParentProof}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/masked-blob", true },
			Fields:         simpleJSONCollectFields,
		})
		if okProof {
			t.Fatalf("S2(b) proof: masked place inside unsplit body.blob must still return complete=false")
		}
		if k, comp := knownProof("other", b64); comp || k {
			t.Fatalf("S2(b)/R5(a) proof: unsplit blob must fail closed (k=false, comp=false); got k=%v comp=%v", k, comp)
		}

		// ReqBodyNoise strictly inside unsplit body.blob also skips value and sets shape complete=false.
		mRBN := makeCollectTestMock("m-rbn", `{"blob":"`+b64+`"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mRBN.Spec.ReqBodyNoise = map[string][]string{"body.blob.email": {}}
		_, knownRBN, okRBN := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/masked-blob",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mRBN}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/masked-blob", true },
			Fields:         simpleJSONCollectFields,
		})
		if okRBN {
			t.Fatalf("S2(b) ReqBodyNoise: masked place inside unsplit body.blob must return complete=false")
		}
		if k, comp := knownRBN("other", b64); comp || k {
			t.Fatalf("S2(b)/R5(a) ReqBodyNoise: unsplit blob must fail closed (k=false, comp=false); got k=%v comp=%v", k, comp)
		}

		// S2c: keployRedaction without proof fails AllowsPerPlaceIndexing -> must skip all values and fail closed.
		mRed := makeCollectTestMock("m-red", `{"contact":"fake-999"}`, t0.Add(14*time.Second), models.LifetimePerTest)
		mRed.Spec.Metadata = map[string]string{"keployRedaction": "v1"}
		_, knownRed, okRed := CollectForLearnWithKnown(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source:         sliceCollectSource([]*models.Mock{mRed}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		})
		if okRed {
			t.Fatalf("S2c: unproofed keployRedaction must fail closed (complete=false)")
		}
		if k, comp := knownRed("other", "fake-999"); comp || k {
			t.Fatalf("S2c: keployRedaction without proof must not leak fake-999 and must report comp=false; got k=%v comp=%v", k, comp)
		}
	})

	t.Run("S3_Inbox2111_UnifiedByteBudget_DropsEverything_And_CacheBounds", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		})
		// (c) ONE unified byte counter over valOwners + fieldVals + entries:
		// exceeding MaxTotalBytes returns complete=false AND drops everything
		// (snap.buckets == nil && snap.valOwners == nil, halting scan).
		var visits atomic.Int32
		all := make([]*models.Mock, 20)
		for i := range all {
			all[i] = makeCollectTestMock(
				fmt.Sprintf("m-bud-%d", i),
				fmt.Sprintf(`{"k":"val-%02d-%s"}`, i, strings.Repeat("x", 64)),
				t0.Add(12*time.Second),
				models.LifetimePerTest,
			)
		}
		cache := NewLearnCollectCache()
		recs, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
			Cache:          cache,
			SetGen:         41,
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			MaxTotalBytes:  600,
			Source: func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				for _, m := range all {
					visits.Add(1)
					mm := m
					if !visit(mm.Name, func() (*models.Mock, error) { return mm, nil }) {
						return true, nil
					}
				}
				return true, nil
			},
			ShapeOf: func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:  simpleJSONCollectFields,
		})
		if ok || len(recs) != 0 {
			t.Fatalf("S3(c): unified byte cap overflow must return complete=false; got ok=%v len=%d", ok, len(recs))
		}
		if _, comp := known("other", "val-00-"+strings.Repeat("x", 64)); comp {
			t.Fatalf("S3(c): unified byte cap overflow must drop valOwners (known comp=false)")
		}
		if visits.Load() >= int32(len(all)) {
			t.Fatalf("S3(c): unified byte cap overflow must halt scan early; visited %d/%d", visits.Load(), len(all))
		}
		cache.mu.Lock()
		slot := cache.cur
		cache.mu.Unlock()
		if slot != nil {
			slot.mu.Lock()
			for _, de := range slot.derived {
				if de != nil && de.snap != nil && (de.snap.buckets != nil || de.snap.valOwners != nil) {
					slot.mu.Unlock()
					t.Fatalf("S3(c): unified byte cap overflow must drop snap.buckets and snap.valOwners to nil")
				}
			}
			slot.mu.Unlock()
		}

		// Bounded cache.entries per set: >maxLearnCollectCacheEntriesPerSet
		// distinct namespaces must fail closed without growing map past bound.
		mSmall := makeCollectTestMock("m-sm", `{"k":"v"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mSmallGen := makeCollectTestMock("m-sm-gen", `{"k":"v"}`, t0.Add(12*time.Second), models.LifetimePerTest)
		mSmallGen.Kind = models.GENERIC
		cacheCap := NewLearnCollectCache()
		for i := 0; i < maxLearnCollectCacheEntriesPerSet+6; i++ {
			recsC, okC := CollectForLearn(LearnCollectRequest{
				Cache:          cacheCap,
				SetGen:         50,
				Kind:           models.GENERIC,
				CacheNamespace: fmt.Sprintf("ns-%d", i),
				Scope:          ScopeOpenTest,
				ShapeKey:       "SHAPE",
				WindowSchedule: sched,
				CurrentStart:   t0.Add(10 * time.Second),
				CurrentEnd:     t0.Add(20 * time.Second),
				FirstTestStart: t0.Add(10 * time.Second),
				Source:         sliceCollectSource([]*models.Mock{mSmallGen}, true, nil),
				ShapeOf:        func(*models.Mock) (string, bool) { return "SHAPE", true },
				Fields:         simpleJSONCollectFields,
			})
			if i < maxLearnCollectCacheEntriesPerSet {
				if !okC || len(recsC) != 1 {
					t.Fatalf("cache cap run %d failed: ok=%v len=%d", i, okC, len(recsC))
				}
			} else if okC {
				t.Fatalf("cache cap overflow run %d must fail closed", i)
			}
		}
		cacheCap.mu.Lock()
		slotCap := cacheCap.cur
		cacheCap.mu.Unlock()
		var gotEntries, gotSetEntries int
		if slotCap != nil {
			slotCap.mu.Lock()
			gotEntries = len(slotCap.derived)
			sc := slotCap.setCache
			slotCap.mu.Unlock()
			gotSetEntries = sc.Stats().Entries
		}
		if gotEntries > maxLearnCollectCacheEntriesPerSet || gotSetEntries > maxLearnCollectCacheEntriesPerSet {
			t.Fatalf("cache entries grew past bound %d: derived=%d setCache=%d", maxLearnCollectCacheEntriesPerSet, gotEntries, gotSetEntries)
		}

		// Stale lower SetGen (< cache.setGen) must fail closed without evicting newer set's cached snapshot.
		var scans50 atomic.Int32
		cacheStale := NewLearnCollectCache()
		reqNew := LearnCollectRequest{
			Cache:          cacheStale,
			SetGen:         100,
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source: func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				scans50.Add(1)
				return sliceCollectSource([]*models.Mock{mSmall}, true, nil)(visit)
			},
			ShapeOf: func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:  simpleJSONCollectFields,
		}
		if _, ok1 := CollectForLearn(reqNew); !ok1 {
			t.Fatalf("SetGen=100 initial scan failed")
		}
		reqOld := reqNew
		reqOld.SetGen = 99
		reqOld.Source = sliceCollectSource([]*models.Mock{mSmall}, true, nil)
		if _, okOld := CollectForLearn(reqOld); okOld {
			t.Fatalf("stale SetGen=99 must fail closed")
		}
		if _, ok2 := CollectForLearn(reqNew); !ok2 || scans50.Load() != 1 {
			t.Fatalf("stale SetGen=99 must not evict SetGen=100 cache; ok=%v scans=%d", ok2, scans50.Load())
		}

		// Negative cap fails closed.
		if _, okNeg := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			MaxTotalBytes:  -1,
			Source:         sliceCollectSource([]*models.Mock{mSmall}, true, nil),
			ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:         simpleJSONCollectFields,
		}); okNeg {
			t.Fatalf("negative MaxTotalBytes must fail closed")
		}

		// Transient nil load / nil mock is NOT permanently cached.
		cacheRetry := NewLearnCollectCache()
		var attempt atomic.Int32
		reqRetry := LearnCollectRequest{
			Cache:          cacheRetry,
			SetGen:         77,
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10 * time.Second),
			CurrentEnd:     t0.Add(20 * time.Second),
			FirstTestStart: t0.Add(10 * time.Second),
			Source: func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				if attempt.Add(1) == 1 {
					visit("nil-loader", nil)
					return true, nil
				}
				return sliceCollectSource([]*models.Mock{mSmall}, true, nil)(visit)
			},
			ShapeOf: func(*models.Mock) (string, bool) { return "POST:/items", true },
			Fields:  simpleJSONCollectFields,
		}
		if _, okFirst := CollectForLearn(reqRetry); okFirst {
			t.Fatalf("nil load callback must fail closed")
		}
		if recsRetry, okSecond := CollectForLearn(reqRetry); !okSecond || len(recsRetry) != 1 {
			t.Fatalf("transient nil load failure must not poison cache; got ok=%v len=%d", okSecond, len(recsRetry))
		}
	})

	t.Run("S4_LearnGuard_DepthOver3_UppercaseNestedHex_And_TwoByteJSON", func(t *testing.T) {
		// S4a: 4-layer base64 JSON must be refused by isJSONContainerValue (fail-closed on depth>3).
		deep := `{"cust":"cust-deep"}`
		for i := 0; i < 4; i++ {
			deep = base64.StdEncoding.EncodeToString([]byte(deep))
		}
		if !isJSONContainerValue(deep) {
			t.Fatalf("S4a: 4-layer encoded opaque blob must be refused by isJSONContainerValue")
		}

		// S4b: uppercase nested hex (hex(UPPER_HEX(JSON)) -> starts with "3742" = "7B").
		upperInnerHex := strings.ToUpper(hex.EncodeToString([]byte(`{"user":"alice-upper-hex","note":"old"}`)))
		outerHex := hex.EncodeToString([]byte(upperInnerHex))
		if !isJSONContainerValue(outerHex) {
			t.Fatalf("S4b: uppercase nested hex %q must be refused by isJSONContainerValue", outerHex[:12])
		}

		// S4c: 2-byte base64 JSON containers "{}" ("e30=") and "[]" ("W10=").
		if !isJSONContainerValue(base64.StdEncoding.EncodeToString([]byte(`{}`))) {
			t.Fatalf("S4c: base64 '{}' (e30=) must be refused by isJSONContainerValue")
		}
		if !isJSONContainerValue(base64.StdEncoding.EncodeToString([]byte(`[]`))) {
			t.Fatalf("S4c: base64 '[]' (W10=) must be refused by isJSONContainerValue")
		}
	})
}
