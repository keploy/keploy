package http

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

type testShapeScanDB struct {
	*mockMemDb
	mu      sync.Mutex
	kept    map[any]any
	restage []func()
	recGen  atomic.Uint64
	pause   atomic.Int64
	hasP    atomic.Bool
}

func newTestShapeScanDB(recGen uint64) *testShapeScanDB {
	d := &testShapeScanDB{
		mockMemDb: &mockMemDb{},
		kept:      make(map[any]any),
	}
	d.recGen.Store(recGen)
	d.pause.Store(1)
	d.hasP.Store(true)
	return d
}

func (d *testShapeScanDB) Keep(slot any, init func() any) (any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.kept[slot]; ok {
		return v, true
	}
	v := init()
	d.kept[slot] = v
	return v, true
}

func (d *testShapeScanDB) WhenRestaged(slot any, fn func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.restage = append(d.restage, fn)
}

func (d *testShapeScanDB) RecordedSetGen() uint64 { return d.recGen.Load() }

func (d *testShapeScanDB) CurrentPauseIndex() (int, bool, bool) {
	if !d.hasP.Load() {
		return -1, false, false
	}
	return int(d.pause.Load()), false, true
}

func TestHTTPRuleASecondLookShapeKey_CoalescesDynamicIDsAndIsolatesDimensions(t *testing.T) {
	// 200 distinct dynamic-ID paths under autoURLDynamic MUST share ONE Shape key
	// (Shape holds nothing that differs per call).
	k1 := buildHTTPRuleASecondLookShapeKey("POST", "/orders/8900001", idKey("POST", "/orders/8900001"), "", true, false, false, false, false, true)
	k2 := buildHTTPRuleASecondLookShapeKey("POST", "/orders/8900002", idKey("POST", "/orders/8900002"), "", true, false, false, false, false, true)
	if k1 != k2 {
		t.Fatalf("dynamic paths under autoURLDynamic produced different Shape keys:\n  k1=%q\n  k2=%q", k1, k2)
	}

	// Distinct X-Amz-Target, skipCoarseGiant, strictPoolOnly, provenOn MUST stay isolated.
	kPut := buildHTTPRuleASecondLookShapeKey("POST", "/", idKey("POST", "/"), "DynamoDB_20120810.PutItem", true, false, false, false, false, true)
	kUpd := buildHTTPRuleASecondLookShapeKey("POST", "/", idKey("POST", "/"), "DynamoDB_20120810.UpdateItem", true, false, false, false, false, true)
	if kPut == kUpd {
		t.Fatalf("distinct X-Amz-Target collided on same Shape key: %q", kPut)
	}
	kSkip := buildHTTPRuleASecondLookShapeKey("POST", "/orders/8900001", idKey("POST", "/orders/8900001"), "", true, true, false, false, false, true)
	if kSkip == k1 {
		t.Fatalf("skipCoarseGiant=true collided with skipCoarseGiant=false")
	}
	kExact1 := buildHTTPRuleASecondLookShapeKey("POST", "/orders/8900001", idKey("POST", "/orders/8900001"), "", false, false, false, false, false, true)
	kExact2 := buildHTTPRuleASecondLookShapeKey("POST", "/orders/8900002", idKey("POST", "/orders/8900002"), "", false, false, false, false, false, true)
	if kExact1 == kExact2 {
		t.Fatalf("autoURLDynamic=false must keep distinct exact paths isolated")
	}
}

func TestHTTPShapeScanLimits_UseStructuralOutsideRevisionOff(t *testing.T) {
	lim := httpShapeScanLimits(maxHTTPShapeScanCachedMocks)
	if lim.UseStructuralOutsideRevision {
		t.Fatal("UseStructuralOutsideRevision must remain false by default")
	}
	if lim.MaxItems != maxHTTPShapeScanCachedMocks || lim.MaxBytes != maxHTTPShapeScanCachedBytes || lim.MaxBuckets != maxHTTPShapeScanBuckets {
		t.Fatalf("unexpected limits: %+v", lim)
	}
}

func TestHTTPSharedShapeScan_200DistinctDynamicCallsOneScan(t *testing.T) {
	db := newTestShapeScanDB(101)
	var builds atomic.Int64
	const nCallers = 200
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for i := 0; i < nCallers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-gate
			path := "/orders/8900001"
			if idx > 0 {
				path = "/orders/8900" + string(rune('0'+(idx/100)%10)) + string(rune('0'+(idx/10)%10)) + string(rune('0'+idx%10))
			}
			shape := buildHTTPRuleASecondLookShapeKey("POST", normalizeExactPath(path), idKey("POST", path), "", true, false, false, false, false, true)
			res, _, err := integrations.RunSharedShapeScan[*models.Mock](
				context.Background(),
				db,
				integrations.ShapeScanKey{Kind: models.HTTP, SubKind: httpShapeScanKindRuleASecondLk, Shape: shape},
				httpShapeScanLimits(maxHTTPShapeScanCachedMocks),
				func(_ context.Context, emit func(*models.Mock, int64) bool) error {
					builds.Add(1)
					emit(&models.Mock{Name: "ord-1", Kind: models.HTTP}, integrations.ApproxMockBytes(&models.Mock{Name: "ord-1", Kind: models.HTTP}))
					return nil
				},
			)
			if err != nil || len(res.Items) != 1 || !res.Complete {
				t.Errorf("caller %d: err=%v len=%d complete=%v", idx, err, len(res.Items), res.Complete)
			}
		}(i)
	}
	close(gate)
	wg.Wait()
	if got := builds.Load(); got != 1 {
		t.Fatalf("expected exactly 1 shared scan across %d concurrent distinct dynamic calls, got %d", nCallers, got)
	}
}

func TestHTTPShapeStreamSlot_RespectsContextCancel(t *testing.T) {
	db := newTestShapeScanDB(102)
	releases := make([]func(), 0, maxHTTPShapeScanStreamConcur)
	for i := 0; i < maxHTTPShapeScanStreamConcur; i++ {
		rel, ok := acquireHTTPShapeStreamSlot(context.Background(), db)
		if !ok {
			t.Fatalf("failed to acquire slot %d", i)
		}
		releases = append(releases, rel)
	}
	defer func() {
		for _, r := range releases {
			r()
		}
	}()
	cCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := acquireHTTPShapeStreamSlot(cCtx, db); ok {
		t.Fatal("acquireHTTPShapeStreamSlot succeeded on cancelled ctx while all slots full")
	}
}

func TestHTTPCanonicalPlainBodyHash_ScalarTypeTagging(t *testing.T) {
	_, kNum1, ok1 := canonicalPlainBodyHash([]byte(`{"id":2000001}`))
	_, kNum2, ok2 := canonicalPlainBodyHash([]byte(`{"id":8900100}`))
	_, kStr, ok3 := canonicalPlainBodyHash([]byte(`{"id":"8900100"}`))
	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("expected all plain JSON objects accepted, got %v %v %v", ok1, ok2, ok3)
	}
	if kNum1 != kNum2 {
		t.Fatalf("same scalar types should share keyOrderSig: %x vs %x", kNum1, kNum2)
	}
	if kNum1 == kStr {
		t.Fatalf("numeric vs string scalar must NOT share keyOrderSig: both %x", kNum1)
	}
	for _, bad := range []string{
		`{"id":1,"id":2}`,
		`{"id":-0}`,
		`{"id":01}`,
		`{"id":+1}`,
		`{"id":1.0}`,
	} {
		if _, _, ok := canonicalPlainBodyHash([]byte(bad)); ok {
			t.Fatalf("expected canonicalPlainBodyHash(%s) to fail closed (ok=false)", bad)
		}
	}
}

func TestHTTPCompactHomogeneousEvalSample_SingleFieldOnly(t *testing.T) {
	h := &HTTP{}
	db := newTestShapeScanDB(1)
	sample := make([]*models.Mock, 10)
	for i := range sample {
		sample[i] = &models.Mock{
			Name: fmt.Sprintf("m-%d", i),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://127.0.0.1:8097/own",
					Body:   fmt.Sprintf(`{"id":%d}`, 500001+i),
				},
			},
		}
	}
	singleIn := &req{method: "POST", body: []byte(`{"id":8900109}`)}
	if got := h.compactHomogeneousEvalSample(db, singleIn, sample, 4); len(got) != 4 {
		t.Fatalf("single-field plain JSON should narrow to 4 mocks, got %d", len(got))
	}
	multiIn := &req{method: "POST", body: []byte(`{"tenant":"acme","id":8900109}`)}
	if got := h.compactHomogeneousEvalSample(db, multiIn, sample, 4); len(got) != len(sample) {
		t.Fatalf("multi-field JSON must keep full sample (%d), got %d", len(sample), len(got))
	}
}

func TestHTTPRespBodyEchoesPlainReq(t *testing.T) {
	mk := func(respBody string) *models.Mock {
		return &models.Mock{
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: models.Method("POST"), URL: "http://127.0.0.1/audit"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: respBody},
			},
		}
	}
	yes := [][2]string{
		{`{"id":1000001}`, `{"wrote":1000001}`},
		{`{"id":1000001}`, `{"wrote":"1000001"}`},
		{`{"id":1000001}`, `wrote-1000001`},
		{`{"id":"abc-42"}`, `{"saved":"abc-42"}`},
	}
	for _, tc := range yes {
		if ok, _ := httpRespBodyEchoesPlainReq([]byte(tc[0]), mk(tc[1])); !ok {
			t.Fatalf("expected echo=true for req=%s resp=%s", tc[0], tc[1])
		}
	}
	no := [][2]string{
		{`{"id":1}`, `{"status":"queued"}`},
		{`{"id":1,"active":true}`, `{"received":true}`},
		{`{"id":1}`, `{"receipt_id":"rcpt-1"}`},
		{`{"id":1}`, `code=100`},
		{`{"id":1}`, `queued`},
		{`{"id":1}`, ``},
	}
	for _, tc := range no {
		if ok, _ := httpRespBodyEchoesPlainReq([]byte(tc[0]), mk(tc[1])); ok {
			t.Fatalf("expected echo=false for req=%s resp=%s", tc[0], tc[1])
		}
	}
	// Constant field echoed across distinct requests must flag httpCohortHasNonEchoingResp.
	acc := newHTTPWindowMetaAccumulator()
	for i := 1; i <= 2; i++ {
		acc.Add(&models.Mock{
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://127.0.0.1/audit",
					Body:   fmt.Sprintf(`{"id":%d,"status":"queued"}`, i),
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"status":"queued"}`},
			},
		})
	}
	cm := acc.meta.cohorts[httpWindowCoarseKey("POST", "/audit")]
	if cm == nil || (cm.flags&httpCohortHasNonEchoingResp) == 0 {
		t.Fatalf("expected httpCohortHasNonEchoingResp for constant response across distinct requests")
	}
}
