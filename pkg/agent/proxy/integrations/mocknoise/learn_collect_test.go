package mocknoise

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func makeCollectTestMock(name, body string, ts time.Time, lt models.Lifetime) *models.Mock {
	m := newTestMock(name, body, ts)
	m.Kind = models.HTTP
	m.TestModeInfo.Lifetime = lt
	return m
}

func sliceCollectSource(mocks []*models.Mock, whole bool, rangeErr error) LearnCollectSource {
	return func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
		for _, m := range mocks {
			mm := m
			if !visit(mm.Name, func() (*models.Mock, error) { return mm, nil }) {
				break
			}
		}
		return whole, rangeErr
	}
}

func simpleJSONCollectFields(m *models.Mock, emitField func(path, val string)) ([]byte, *JSONBody, bool, bool) {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil, nil, false, false
	}
	raw := []byte(m.Spec.HTTPReq.Body)
	idx, ok := extractJSONLeafIndex(raw)
	if !ok {
		return raw, nil, false, true
	}
	for k, leaf := range idx.concrete {
		emitField("body."+k, leaf.val)
	}
	for k, list := range idx.wildcard {
		for _, leaf := range list {
			emitField("body."+k, leaf.val)
		}
	}
	return raw, nil, false, true
}

func TestCollectForLearn_PlacementFromFacts(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	// Timeline:
	//   startup:  t0 - 10s
	//   test-1:   [t0, t0 + 10s]
	//   pause-1:  (t0 + 10s, t0 + 20s)
	//   test-2:   [t0 + 20s, t0 + 30s]
	//   pause-2:  (t0 + 30s, t0 + 40s)
	//   test-3:   [t0 + 40s, t0 + 50s]
	//   teardown: > t0 + 50s
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(10 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(20 * time.Second), End: t0.Add(30 * time.Second)},
		{TestCase: "test-3", Start: t0.Add(40 * time.Second), End: t0.Add(50 * time.Second)},
	})

	mStartup := makeCollectTestMock("startup", `{"tag":"s"}`, t0.Add(-10*time.Second), models.LifetimePerTest)
	mT1 := makeCollectTestMock("t1-rec", `{"tag":"t1"}`, t0.Add(5*time.Second), models.LifetimePerTest)
	mSessionInT1 := makeCollectTestMock("sess-in-t1", `{"tag":"sess"}`, t0.Add(6*time.Second), models.LifetimeSession)
	mConnInT1 := makeCollectTestMock("conn-in-t1", `{"tag":"conn"}`, t0.Add(7*time.Second), models.LifetimeConnection)
	mPause1 := makeCollectTestMock("p1-rec", `{"tag":"p1"}`, t0.Add(15*time.Second), models.LifetimePerTest)
	mInFlightT2 := makeCollectTestMock("inflight-t2", `{"tag":"if2"}`, t0.Add(18*time.Second), models.LifetimePerTest)
	mInFlightT2.Spec.ResTimestampMock = t0.Add(21 * time.Second)
	mT2 := makeCollectTestMock("t2-rec", `{"tag":"t2"}`, t0.Add(25*time.Second), models.LifetimePerTest)
	mPause2 := makeCollectTestMock("p2-rec", `{"tag":"p2"}`, t0.Add(35*time.Second), models.LifetimePerTest)
	mTeardown := makeCollectTestMock("td-rec", `{"tag":"td"}`, t0.Add(55*time.Second), models.LifetimePerTest)

	all := []*models.Mock{mStartup, mT1, mSessionInT1, mConnInT1, mPause1, mT2, mPause2, mTeardown}
	shapeAll := func(*models.Mock) (string, bool) { return "POST:/items", true }

	t.Run("ScopeBeforeFirstTest_FailsClosedZeroScans", func(t *testing.T) {
		var scans int
		recs, ok := CollectForLearn(LearnCollectRequest{
			Kind:     models.HTTP,
			Scope:    ScopeBeforeFirstTest,
			ShapeKey: "POST:/items",
			Source: func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				scans++
				return true, nil
			},
			ShapeOf: shapeAll,
			Fields:  simpleJSONCollectFields,
		})
		if ok || len(recs) != 0 || scans != 0 {
			t.Fatalf("ScopeBeforeFirstTest must return (nil, false) with 0 scans; got recs=%d ok=%v scans=%d", len(recs), ok, scans)
		}
	})

	t.Run("ScopeOpenTest_Write_NeverPromotesSessionOrMarksOtherPauseReusable", func(t *testing.T) {
		recs, ok := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(20 * time.Second),
			CurrentEnd:     t0.Add(30 * time.Second),
			FirstTestStart: t0,
			IsReadCall:     false,
			Source:         sliceCollectSource(all, true, nil),
			ShapeOf:        shapeAll,
			Fields:         simpleJSONCollectFields,
		})
		if !ok || len(recs) != len(all) {
			t.Fatalf("want complete=true and %d recs, got ok=%v len=%d", len(all), ok, len(recs))
		}
		got := make(map[string]LearnServeRecording, len(recs))
		for _, r := range recs {
			got[r.mock.Name] = r
		}
		wantPlace := map[string]LearnPlacement{
			"startup":    PlacementOtherTest,
			"t1-rec":     PlacementOtherTest,
			"sess-in-t1": PlacementOtherTest,
			"conn-in-t1": PlacementOtherTest,
			"p1-rec":     PlacementOtherPause,
			"t2-rec":     PlacementOwnScope,
			"p2-rec":     PlacementOtherPause,
			"td-rec":     PlacementOtherPause,
		}
		for name, wp := range wantPlace {
			r, exists := got[name]
			if !exists {
				t.Fatalf("missing recording %q", name)
			}
			if r.placement != wp {
				t.Fatalf("%s: placement=%v, want %v", name, r.placement, wp)
			}
			if r.reusable {
				t.Fatalf("%s: write call must NEVER mark reusable=true", name)
			}
		}
		// Verify session/connection mocks inside the active open test window are NEVER PlacementOwnScope.
		mSessInT2 := makeCollectTestMock("sess-in-t2", `{"tag":"s2"}`, t0.Add(25*time.Second), models.LifetimeSession)
		recs2, ok2 := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(20 * time.Second),
			CurrentEnd:     t0.Add(30 * time.Second),
			FirstTestStart: t0,
			Source:         sliceCollectSource([]*models.Mock{mSessInT2}, true, nil),
			ShapeOf:        shapeAll,
			Fields:         simpleJSONCollectFields,
		})
		if !ok2 || len(recs2) != 1 || recs2[0].placement == PlacementOwnScope {
			t.Fatalf("LifetimeSession inside open test must NEVER be PlacementOwnScope; got ok=%v recs=%+v", ok2, recs2)
		}
	})

	t.Run("ScopeOpenTest_Read_MarksReusable", func(t *testing.T) {
		recs, ok := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopeOpenTest,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0,
			CurrentEnd:     t0.Add(10 * time.Second),
			FirstTestStart: t0,
			IsReadCall:     true,
			Source:         sliceCollectSource([]*models.Mock{mT1, mPause1}, true, nil),
			ShapeOf:        shapeAll,
			Fields:         simpleJSONCollectFields,
		})
		if !ok || len(recs) != 2 {
			t.Fatalf("want ok=true len=2, got ok=%v len=%d", ok, len(recs))
		}
		if recs[0].placement != PlacementOwnScope || !recs[0].reusable {
			t.Fatalf("t1 read want OwnScope reusable=true, got %+v", recs[0])
		}
		if recs[1].placement != PlacementOtherPause || !recs[1].reusable {
			t.Fatalf("p1 read want OtherPause reusable=true, got %+v", recs[1])
		}
	})

	t.Run("ScopePresentPause_SeparatesThisPauseOtherPauseAndTests", func(t *testing.T) {
		recs, ok := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopePresentPause,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10*time.Second + time.Millisecond),
			CurrentEnd:     t0.Add(20*time.Second - time.Millisecond),
			FirstTestStart: t0,
			IsReadCall:     false,
			Source:         sliceCollectSource(all, true, nil),
			ShapeOf:        shapeAll,
			Fields:         simpleJSONCollectFields,
		})
		if !ok || len(recs) != len(all) {
			t.Fatalf("want ok=true len=%d, got ok=%v len=%d", len(all), ok, len(recs))
		}
		got := make(map[string]LearnServeRecording, len(recs))
		for _, r := range recs {
			got[r.mock.Name] = r
		}
		wantPlace := map[string]LearnPlacement{
			"startup":    PlacementOtherTest,
			"t1-rec":     PlacementOtherTest,
			"sess-in-t1": PlacementOtherTest,
			"conn-in-t1": PlacementOtherTest,
			"p1-rec":     PlacementOwnScope,
			"t2-rec":     PlacementOtherTest,
			"p2-rec":     PlacementOtherPause,
			"td-rec":     PlacementOtherPause,
		}
		// Boundary-crossing unnamed InFlightInto mock fails closed in ScopePresentPause ((b)).
		if _, okIF := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopePresentPause,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(10*time.Second + time.Millisecond),
			CurrentEnd:     t0.Add(20*time.Second - time.Millisecond),
			FirstTestStart: t0,
			Source:         sliceCollectSource([]*models.Mock{mInFlightT2}, true, nil),
			ShapeOf:        shapeAll,
			Fields:         simpleJSONCollectFields,
		}); okIF {
			t.Fatalf("pause-1: unnamed boundary InFlightInto mock must fail closed (complete=false)")
		}
		for name, wp := range wantPlace {
			if got[name].placement != wp {
				t.Fatalf("pause-1 %s: placement=%v, want %v", name, got[name].placement, wp)
			}
		}

		// Teardown pause after last test (CurrentEnd zero, schedule present).
		recsTD, okTD := CollectForLearn(LearnCollectRequest{
			Kind:           models.HTTP,
			Scope:          ScopePresentPause,
			ShapeKey:       "POST:/items",
			WindowSchedule: sched,
			CurrentStart:   t0.Add(50*time.Second + time.Millisecond),
			FirstTestStart: t0,
			Source:         sliceCollectSource([]*models.Mock{mPause1, mT2, mTeardown}, true, nil),
			ShapeOf:        shapeAll,
			Fields:         simpleJSONCollectFields,
		})
		if !okTD || len(recsTD) != 3 {
			t.Fatalf("teardown pause want ok=true len=3, got ok=%v len=%d", okTD, len(recsTD))
		}
		if recsTD[0].placement != PlacementOtherPause || recsTD[1].placement != PlacementOtherTest || recsTD[2].placement != PlacementOwnScope {
			t.Fatalf("teardown placements wrong: %v, %v, %v", recsTD[0].placement, recsTD[1].placement, recsTD[2].placement)
		}

		// Missing schedule + open-ended pause fails closed (complete=false).
		if _, okNil := CollectForLearn(LearnCollectRequest{
			Kind:         models.HTTP,
			Scope:        ScopePresentPause,
			ShapeKey:     "POST:/items",
			CurrentStart: t0.Add(50 * time.Second),
			Source:       sliceCollectSource([]*models.Mock{mTeardown}, true, nil),
			ShapeOf:      shapeAll,
			Fields:       simpleJSONCollectFields,
		}); okNil {
			t.Fatalf("ScopePresentPause without WindowSchedule and zero CurrentEnd must fail closed")
		}
	})
}

func TestCollectForLearn_FailClosedCompleteness(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	m1 := makeCollectTestMock("m1", `{"a":"v1","b":"v2"}`, t0.Add(time.Second), models.LifetimePerTest)
	m2 := makeCollectTestMock("m2", `{"a":"v3","b":"v4"}`, t0.Add(2*time.Second), models.LifetimePerTest)
	shapeAll := func(*models.Mock) (string, bool) { return "POST:/x", true }
	baseReq := func(mocks []*models.Mock) LearnCollectRequest {
		return LearnCollectRequest{
			Kind:         models.HTTP,
			Scope:        ScopeOpenTest,
			ShapeKey:     "POST:/x",
			CurrentStart: t0,
			CurrentEnd:   t0.Add(10 * time.Second),
			Source:       sliceCollectSource(mocks, true, nil),
			ShapeOf:      shapeAll,
			Fields:       simpleJSONCollectFields,
		}
	}

	t.Run("OriginMissing_ReturnsFalseZeroScans", func(t *testing.T) {
		var scans int
		req := baseReq([]*models.Mock{m1})
		req.OriginMissing = true
		req.Source = func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
			scans++
			return true, nil
		}
		if recs, ok := CollectForLearn(req); ok || len(recs) != 0 || scans != 0 {
			t.Fatalf("OriginMissing must fail closed with 0 scans; got recs=%d ok=%v scans=%d", len(recs), ok, scans)
		}
	})

	t.Run("CapReached_TotalRecordings", func(t *testing.T) {
		req := baseReq([]*models.Mock{m1, m2})
		req.MaxTotalRecordings = 1
		if _, ok := CollectForLearn(req); ok {
			t.Fatalf("exceeding MaxTotalRecordings must return complete=false")
		}
	})

	t.Run("CapReached_PerShape", func(t *testing.T) {
		req := baseReq([]*models.Mock{m1, m2})
		req.MaxPerShape = 1
		if _, ok := CollectForLearn(req); ok {
			t.Fatalf("exceeding MaxPerShape must return complete=false")
		}
	})

	t.Run("CapReached_ValOwners", func(t *testing.T) {
		req := baseReq([]*models.Mock{m1, m2})
		req.MaxValOwners = 2
		if _, ok := CollectForLearn(req); ok {
			t.Fatalf("exceeding MaxValOwners must return complete=false")
		}
	})

	t.Run("CapReached_FieldsPerRec", func(t *testing.T) {
		req := baseReq([]*models.Mock{m1})
		req.MaxFieldsPerRec = 1
		if _, ok := CollectForLearn(req); ok {
			t.Fatalf("exceeding MaxFieldsPerRec must return complete=false")
		}
	})

	t.Run("CutValue_ExceedsMaxValueBytes", func(t *testing.T) {
		req := baseReq([]*models.Mock{m1})
		req.MaxValueBytes = 1 // "v1" is 2 bytes
		if _, ok := CollectForLearn(req); ok {
			t.Fatalf("value exceeding MaxValueBytes must return complete=false")
		}
	})

	t.Run("FieldsReturnsTruncatedOrNotOK", func(t *testing.T) {
		req := baseReq([]*models.Mock{m1})
		req.Fields = func(m *models.Mock, emit func(string, string)) ([]byte, *JSONBody, bool, bool) {
			return []byte(m.Spec.HTTPReq.Body), nil, true, true
		}
		if _, ok := CollectForLearn(req); ok {
			t.Fatalf("Fields truncated=true must return complete=false")
		}
		req.Fields = func(m *models.Mock, emit func(string, string)) ([]byte, *JSONBody, bool, bool) {
			return nil, nil, false, false
		}
		if _, ok := CollectForLearn(req); ok {
			t.Fatalf("Fields ok=false must return complete=false")
		}
	})

	t.Run("LoadError_NotCachedPermanently", func(t *testing.T) {
		cache := NewLearnCollectCache()
		var fail atomic.Bool
		fail.Store(true)
		req := baseReq([]*models.Mock{m1})
		req.Cache = cache
		req.SetGen = 42
		req.Source = func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
			visit(m1.Name, func() (*models.Mock, error) {
				if fail.Load() {
					return nil, errors.New("disk read failed")
				}
				return m1, nil
			})
			return true, nil
		}
		if _, ok := CollectForLearn(req); ok {
			t.Fatalf("load error must return complete=false")
		}
		// After transient error clears, the next call retries and succeeds.
		fail.Store(false)
		recs, ok := CollectForLearn(req)
		if !ok || len(recs) != 1 {
			t.Fatalf("after transient load error clears, retry must succeed; got ok=%v len=%d", ok, len(recs))
		}
	})

	t.Run("SourceWholeFalseOrErr", func(t *testing.T) {
		req := baseReq([]*models.Mock{m1})
		req.Source = sliceCollectSource([]*models.Mock{m1}, false, nil)
		if _, ok := CollectForLearn(req); ok {
			t.Fatalf("Source whole=false must return complete=false")
		}
		req.Source = sliceCollectSource([]*models.Mock{m1}, true, errors.New("range err"))
		if _, ok := CollectForLearn(req); ok {
			t.Fatalf("Source err!=nil must return complete=false")
		}
	})
}

func TestCollectForLearn_200ColdCallersSingleScanAndSetDrop(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	eng := New(testJSONAdapter{}, true, false)

	set1Mocks := make([]*models.Mock, 0, 20)
	for i := 0; i < 20; i++ {
		set1Mocks = append(set1Mocks, makeCollectTestMock(
			fmt.Sprintf("s1-m-%d", i),
			fmt.Sprintf(`{"note":"set1-val-%d"}`, i),
			t0.Add(time.Duration(i+1)*time.Millisecond),
			models.LifetimePerTest,
		))
	}
	set2Mocks := []*models.Mock{
		makeCollectTestMock("s2-m-0", `{"note":"set2-only"}`, t0.Add(time.Millisecond), models.LifetimePerTest),
	}

	var scans atomic.Int32
	var activeSet atomic.Int32
	activeSet.Store(1)

	source := func(visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
		scans.Add(1)
		time.Sleep(5 * time.Millisecond)
		var list []*models.Mock
		if activeSet.Load() == 1 {
			list = set1Mocks
		} else {
			list = set2Mocks
		}
		for _, m := range list {
			mm := m
			if !visit(mm.Name, func() (*models.Mock, error) { return mm, nil }) {
				break
			}
		}
		return true, nil
	}

	const callers = 200
	var wg sync.WaitGroup
	start := make(chan struct{})
	errCh := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			recs, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
				Engine:       eng,
				SetGen:       1,
				Kind:         models.HTTP,
				Scope:        ScopeOpenTest,
				ShapeKey:     "POST:/items",
				CurrentStart: t0,
				CurrentEnd:   t0.Add(time.Second),
				Source:       source,
				ShapeOf:      func(*models.Mock) (string, bool) { return "POST:/items", true },
				Fields:       simpleJSONCollectFields,
			})
			if !ok || len(recs) != 20 {
				errCh <- fmt.Errorf("want ok=true len=20, got ok=%v len=%d", ok, len(recs))
				return
			}
			if k, comp := known("s1-m-0", "set1-val-5"); !comp || !k {
				errCh <- fmt.Errorf("want known=true comp=true for other rec value, got k=%v comp=%v", k, comp)
				return
			}
			if k, comp := known("s1-m-5", "set1-val-5"); !comp || k {
				errCh <- fmt.Errorf("want known=false comp=true for own sole value, got k=%v comp=%v", k, comp)
				return
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if gotScans := scans.Load(); gotScans != 1 {
		t.Fatalf("200 concurrent cold callers MUST trigger exactly 1 scan; got %d", gotScans)
	}

	// Advance SetGen 1 -> 2: old set snapshot MUST be dropped immediately.
	activeSet.Store(2)
	recs2, known2, ok2 := CollectForLearnWithKnown(LearnCollectRequest{
		Engine:       eng,
		SetGen:       2,
		Kind:         models.HTTP,
		Scope:        ScopeOpenTest,
		ShapeKey:     "POST:/items",
		CurrentStart: t0,
		CurrentEnd:   t0.Add(time.Second),
		Source:       source,
		ShapeOf:      func(*models.Mock) (string, bool) { return "POST:/items", true },
		Fields:       simpleJSONCollectFields,
	})
	if !ok2 || len(recs2) != 1 || scans.Load() != 2 {
		t.Fatalf("setGen transition must drop old set and scan once; ok=%v len=%d scans=%d", ok2, len(recs2), scans.Load())
	}
	if k, comp := known2("s2-m-0", "set1-val-5"); !comp || k {
		t.Fatalf("dropped set-1 value must NOT remain in set-2 KnownInOther; got k=%v comp=%v", k, comp)
	}
}

func TestCollectForLearn_MaskedEncodedJSONDuplicateNamesAndLearnServe(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	eng := New(testJSONAdapter{}, true, false)

	// 1. Masked recording is STILL listed, its clear sibling is indexed, and its
	//    masked placeholder is NOT indexed into valOwners.
	mMasked := makeCollectTestMock("m-masked", `{"secret":"REDACTED","clear":"cust-42"}`, t0.Add(time.Second), models.LifetimePerTest)
	mMasked.Spec.Metadata = map[string]string{PIIFieldsMetadataKey: "body.secret"}
	mMasked.TestModeInfo.Concurrent = true

	// 2. CollectForLearn uses only req.Fields's own splitter (no custom
	//    base64/hex decoder): unsplit blobs stay ONE value in KnownInOther.
	hexBlob := "hex:" + hex.EncodeToString([]byte(`{"customer":"cust-hex-99"}`))
	b64Blob := "base64:" + base64.StdEncoding.EncodeToString([]byte(`{"customer":"cust-b64-88"}`))
	mHex := makeCollectTestMock("m-hex", fmt.Sprintf(`{"blob":%q}`, hexBlob), t0.Add(2*time.Second), models.LifetimePerTest)
	mB64 := makeCollectTestMock("m-b64", fmt.Sprintf(`{"blob":%q}`, b64Blob), t0.Add(3*time.Second), models.LifetimePerTest)

	// 3. Duplicate recording names sharing a value mark multi=true so
	//    KnownInOther("dup", "shared-tok") == true.
	mDup1 := makeCollectTestMock("dup", `{"note":"shared-tok"}`, t0.Add(4*time.Second), models.LifetimePerTest)
	mDup2 := makeCollectTestMock("dup", `{"note":"shared-tok"}`, t0.Add(5*time.Second), models.LifetimePerTest)

	// 3b. Different-kind mock (e.g. Postgres in a multi-protocol set) must be
	//     skipped cleanly without flipping complete=false.
	mOtherKind := &models.Mock{Name: "pg-rec", Kind: models.Postgres}

	all := []*models.Mock{mMasked, mHex, mB64, mDup1, mDup2, mOtherKind}
	recs, known, ok := CollectForLearnWithKnown(LearnCollectRequest{
		Engine:       eng,
		SetGen:       9,
		Kind:         models.HTTP,
		Scope:        ScopeOpenTest,
		ShapeKey:     "POST:/items",
		CurrentStart: t0,
		CurrentEnd:   t0.Add(10 * time.Second),
		Source:       sliceCollectSource(all, true, nil),
		ShapeOf:      func(*models.Mock) (string, bool) { return "POST:/items", true },
		Fields:       simpleJSONCollectFields,
	})
	if !ok || len(recs) != 5 {
		t.Fatalf("want ok=true and all 5 HTTP recordings (incl. masked, skipping pg-rec), got ok=%v len=%d", ok, len(recs))
	}
	if !recs[0].concurrent {
		t.Fatalf("masked recording's Concurrent flag must be preserved")
	}
	if k, comp := known("other", "REDACTED"); !comp || k {
		t.Fatalf("masked placeholder must not pollute KnownInOther; got k=%v comp=%v", k, comp)
	}
	if k, comp := known("other", "cust-42"); !comp || !k {
		t.Fatalf("clear sibling on masked recording must be in KnownInOther; got k=%v comp=%v", k, comp)
	}
	if k, comp := known("other", hexBlob); !comp || !k {
		t.Fatalf("unsplit hex value must be indexed as ONE value in KnownInOther; got k=%v comp=%v", k, comp)
	}
	if k, comp := known("other", b64Blob); !comp || !k {
		t.Fatalf("unsplit base64 value must be indexed as ONE value in KnownInOther; got k=%v comp=%v", k, comp)
	}
	if k, comp := known("other", "cust-hex-99"); !comp || k {
		t.Fatalf("CollectForLearn must not run its own hex decoder; got k=%v comp=%v", k, comp)
	}
	if k, comp := known("other", "cust-b64-88"); !comp || k {
		t.Fatalf("CollectForLearn must not run its own base64 decoder; got k=%v comp=%v", k, comp)
	}
	if k, comp := known("dup", "shared-tok"); !comp || !k {
		t.Fatalf("duplicate recording names with same value must report known=true; got k=%v comp=%v", k, comp)
	}

	// 4. Suffix path isolation: body.meta.tag in ReqBodyNoise MUST NOT hide body.tag.
	mTag := makeCollectTestMock("m-tag", `{"meta":{"tag":"a"},"tag":"old"}`, t0.Add(time.Second), models.LifetimePerTest)
	mTag.Spec.ReqBodyNoise = map[string][]string{"body.meta.tag": {}}
	reqTag := baseGuardReq(eng, ScopeOpenTest, `{"meta":{"tag":"a"},"tag":"new"}`, LearnCandidate{Mock: mTag})
	decTag := EvaluateLearnGuard(reqTag)
	if !decTag.Allowed || len(decTag.Drift) != 1 {
		t.Fatalf("body.meta.tag must not hide body.tag drift; got allowed=%v reason=%s drift=%v", decTag.Allowed, decTag.Reason, decTag.Drift)
	}
	if _, hasBodyTag := decTag.Drift["body.tag"]; !hasBodyTag {
		t.Fatalf("expected body.tag in Drift, got %v", decTag.Drift)
	}

	// 5. End-to-end CollectForLearnWithKnown -> LearnServe with OriginMissing returns LearnServeNotMine (never Refuse).
	recsMiss, knownMiss, okMiss := CollectForLearnWithKnown(LearnCollectRequest{
		Engine:        eng,
		SetGen:        10,
		Kind:          models.HTTP,
		Scope:         ScopeOpenTest,
		ShapeKey:      "POST:/items",
		CurrentStart:  t0,
		CurrentEnd:    t0.Add(10 * time.Second),
		OriginMissing: true,
		Source:        sliceCollectSource([]*models.Mock{mTag}, true, nil),
		ShapeOf:       func(*models.Mock) (string, bool) { return "POST:/items", true },
		Fields:        simpleJSONCollectFields,
	})
	adp := newDefaultLearnServeAdapter()
	adp.knownInOther = knownMiss
	res := LearnServe(eng, models.HTTP, ScopeOpenTest, "POST:/items", 10, false, false,
		[]byte(`{"meta":{"tag":"a"},"tag":"new"}`), nil, nil, dynamicval.Options{}, nil, recsMiss, okMiss, adp)
	if res.Outcome != LearnServeNotMine || res.DenyReason != DenyIncompleteList {
		t.Fatalf("OriginMissing -> CollectForLearn complete=false -> LearnServe must return LearnServeNotMine/DenyIncompleteList, got %+v", res)
	}
}

func TestCollectForLearn_HardeningEdgeCases(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "t2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	})

	// 1. LifetimeSession recorded during present pause MUST NOT become PlacementOwnScope.
	sessInPause := makeCollectTestMock("sess-in-pause", `{"k":"s"}`, t0.Add(25*time.Second), models.LifetimeSession)
	recsPause, okPause := CollectForLearn(LearnCollectRequest{
		Kind:           models.HTTP,
		Scope:          ScopePresentPause,
		ShapeKey:       "POST:/items",
		WindowSchedule: sched,
		CurrentStart:   t0.Add(21 * time.Second),
		CurrentEnd:     t0.Add(29 * time.Second),
		FirstTestStart: t0.Add(10 * time.Second),
		Source:         sliceCollectSource([]*models.Mock{sessInPause}, true, nil),
		ShapeOf:        func(*models.Mock) (string, bool) { return "POST:/items", true },
		Fields:         simpleJSONCollectFields,
	})
	if !okPause || len(recsPause) != 1 || recsPause[0].placement != PlacementOtherTest {
		t.Fatalf("session mock inside pause must be PlacementOtherTest; got ok=%v recs=%+v", okPause, recsPause)
	}

	// 2. Unnamed boundary-crossing InFlightInto call sent in pause-1 and
	// answered inside T2 fails closed (complete=false) (b).
	inFlightT2 := makeCollectTestMock("inflight-t2", `{"k":"f"}`, t0.Add(25*time.Second), models.LifetimePerTest)
	inFlightT2.Spec.ResTimestampMock = t0.Add(32 * time.Second)
	_, okT1 := CollectForLearn(LearnCollectRequest{
		Kind:            models.HTTP,
		Scope:           ScopeOpenTest,
		ShapeKey:        "POST:/items",
		WindowSchedule:  sched,
		CurrentStart:    t0.Add(10 * time.Second),
		CurrentEnd:      t0.Add(20 * time.Second),
		FirstTestStart:  t0.Add(10 * time.Second),
		CurrentTestCase: "t1",
		Source:          sliceCollectSource([]*models.Mock{inFlightT2}, true, nil),
		ShapeOf:         func(*models.Mock) (string, bool) { return "POST:/items", true },
		Fields:          simpleJSONCollectFields,
	})
	if okT1 {
		t.Fatalf("unnamed boundary InFlightInto mock must fail closed (complete=false); got ok=%v", okT1)
	}

	// 3. Total cached body bytes cap returns complete=false (never unbounded RAM).
	mA := makeCollectTestMock("mA", `{"a":"12345678901234567890"}`, t0.Add(12*time.Second), models.LifetimePerTest)
	mB := makeCollectTestMock("mB", `{"b":"12345678901234567890"}`, t0.Add(13*time.Second), models.LifetimePerTest)
	_, okCap := CollectForLearn(LearnCollectRequest{
		Kind:              models.HTTP,
		Scope:             ScopeOpenTest,
		ShapeKey:          "POST:/items",
		WindowSchedule:    sched,
		CurrentStart:      t0.Add(10 * time.Second),
		CurrentEnd:        t0.Add(20 * time.Second),
		FirstTestStart:    t0.Add(10 * time.Second),
		MaxTotalBodyBytes: 32,
		Source:            sliceCollectSource([]*models.Mock{mA, mB}, true, nil),
		ShapeOf:           func(*models.Mock) (string, bool) { return "POST:/items", true },
		Fields:            simpleJSONCollectFields,
	})
	if okCap {
		t.Fatalf("exceeding MaxTotalBodyBytes must return complete=false")
	}
}
