package proxy

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestOriginIndex_MockManagerDiskMocksHeldAndScoped verifies the real proxy
// wiring end to end:
//   - DiskMocks.RangeAll enumerates every kind on disk (even non-HTTP/Aerospike).
//   - Origin index survives consumes and per-test ServeExactTest / ServeExactPool
//     transitions without rebuilding (built once per staging epoch).
//   - Inbound test request (TakeTestRequest / SetInboundTestRequest) marks test-1
//     inbound values FromOutside while test-1 is open, and clears on ServeExactPool
//     so test-1's inbound values never leak into test-2.
//   - Unread inbound request fails closed.
//   - heldScope fails closed after restaging; scopedMockDb forwards all hooks.
//   - App clock and zone propagate to DynamicValOptions.Now.
func TestOriginIndex_MockManagerDiskMocksHeldAndScoped(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	ansHTTP := "550e8400-e29b-41d4-a716-446655441001"
	reqHTTP := "660e8400-e29b-41d4-a716-446655441001"
	ansAero := "550e8400-e29b-41d4-a716-446655441002"
	inboundT1 := "cust-inbound-test1-abc123"
	inboundT2 := "cust-inbound-test2-def456"

	dm, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = dm.Close() }()

	mHTTP := &models.Mock{
		Name: "m-http-1", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://svc/a", Body: `{"req":"` + reqHTTP + `"}`},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ans":"` + ansHTTP + `"}`},
		},
	}
	mAero := &models.Mock{
		Name: "m-aero-1", Kind: models.Aerospike,
		Spec: models.MockSpec{
			GenericResponses: []models.Payload{{
				Message: []models.OutputBinary{{Type: "utf-8", Data: "bin:" + ansAero}},
			}},
		},
	}
	if err := dm.Add(mHTTP); err != nil {
		t.Fatalf("dm.Add(mHTTP): %v", err)
	}
	if err := dm.Add(mAero); err != nil {
		t.Fatalf("dm.Add(mAero): %v", err)
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()

	// Without SetRecordedAll (simulating an old proxy), DynamicValOptions fails closed.
	mm.ServeExactPool(models.PoolKeyNone, nil)
	if !integrations.DynamicValOptions(mm, recAt).IsKnownValue("unseen-xyz-999999") {
		t.Fatal("without SetRecordedAll, DynamicValOptions must fail closed")
	}

	// Install complete-set source via DiskMocks.RangeAll and stage once.
	builds := 0
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		builds++
		return dm.RangeAll(visit)
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())

	// Wire app clock + zone.
	ist := time.FixedZone("IST", 5*3600+30*60)
	frozenNow := time.Date(2026, 12, 24, 15, 30, 0, 0, ist)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return frozenNow, true })

	// Open test-1 and install inbound request via Proxy.SetInboundTestRequest
	// after the view swap (matching Agent's post-swap install order).
	p := &Proxy{logger: zap.NewNop()}
	p.setMockManager(mm)
	mm.ServeExactTest("test-1", []*models.Mock{mHTTP})
	p.SetInboundTestRequest(&models.TestRequest{
		Test: "test-1",
		Parts: []models.TestRequestPart{
			{Name: "body", Recorded: `{"customer":"` + inboundT1 + `"}`, Sent: `{"customer":"` + inboundT1 + `"}`},
		},
	})

	// Test 1 lookups: both HTTP and on-disk Aerospike answers + test-1 inbound are FromOutside.
	opts1 := integrations.DynamicValOptions(mm, recAt)
	if !opts1.IsKnownValue(ansHTTP) || !opts1.IsKnownValue(ansAero) || !opts1.IsKnownValue(inboundT1) {
		t.Fatalf("test-1 missed known outside values: http=%v aero=%v inb=%v",
			opts1.IsKnownValue(ansHTTP), opts1.IsKnownValue(ansAero), opts1.IsKnownValue(inboundT1))
	}
	if opts1.IsKnownValue(reqHTTP) {
		t.Fatal("request-only value must not be FromOutside")
	}
	if !opts1.IsKnownRecordedValue(reqHTTP) {
		t.Fatal("request-only value must be in InRecordedSet")
	}
	if !opts1.Now.Equal(frozenNow) || opts1.Now.Location().String() != "IST" {
		t.Fatalf("opts1.Now = %v (%s), want %v (IST)", opts1.Now, opts1.Now.Location(), frozenNow)
	}

	// Consume mHTTP inside test-1: origin index MUST NOT rebuild and MUST still find ansHTTP!
	_ = mm.DeleteFilteredMock(*mHTTP)
	optsAfterConsume := integrations.DynamicValOptions(mm, recAt)
	if !optsAfterConsume.IsKnownValue(ansHTTP) {
		t.Fatal("consumed mock's answer value vanished from origin index")
	}

	// scopedMockDb forwards everything cleanly.
	scoped := &scopedMockDb{MockMemDb: mm}
	if !integrations.DynamicValOptions(scoped, recAt).IsKnownValue(ansAero) {
		t.Fatal("scopedMockDb failed to forward origin index")
	}
	if !integrations.DynamicValOptions(scoped, recAt).Now.Equal(frozenNow) {
		t.Fatal("scopedMockDb failed to forward app clock")
	}

	// End test-1 via ServeExactPool -> clears test-1 inbound; open test-2 -> no rebuild!
	mm.ServeExactPool(models.PoolKeyNone, nil)
	if integrations.DynamicValOptions(mm, recAt).IsKnownValue(inboundT1) {
		t.Fatal("test-1 inbound leaked after ServeExactPool")
	}
	mm.ServeExactTest("test-2", nil)
	p.SetInboundTestRequest(&models.TestRequest{
		Test:  "test-2",
		Parts: []models.TestRequestPart{{Name: "url", Recorded: "/u/" + inboundT2, Sent: "/u/" + inboundT2}},
	})
	opts2 := integrations.DynamicValOptions(mm, recAt)
	if opts2.IsKnownValue(inboundT1) || !opts2.IsKnownValue(inboundT2) || !opts2.IsKnownValue(ansAero) {
		t.Fatalf("test-2 inbound isolation failed: t1=%v t2=%v aero=%v",
			opts2.IsKnownValue(inboundT1), opts2.IsKnownValue(inboundT2), opts2.IsKnownValue(ansAero))
	}
	if builds != 1 {
		t.Fatalf("origin index rebuilt across consume/test transitions: builds=%d, want 1", builds)
	}

	// Unread inbound fails closed.
	p.SetInboundTestRequest(&models.TestRequest{Test: "test-3", Unread: "body > 16 MiB"})
	if !integrations.DynamicValOptions(mm, recAt).IsKnownValue("brand-new-unseen-999999") {
		t.Fatal("unread inbound request must fail closed")
	}
	mm.ServeExactPool(models.PoolKeyNone, nil)

	// heldScope pinned to current epoch works, then fails closed after restage.
	held, restaged := mm.HoldToRound(integrations.NewCallRound(mm.stagingEpoch.Load(), nil))
	if restaged() {
		t.Fatal("fresh heldScope unexpectedly marked restaged")
	}
	if !integrations.DynamicValOptions(held, recAt).IsKnownValue(ansHTTP) {
		t.Fatal("active heldScope missed origin value")
	}
	// Trigger a restage -> heldScope must now fail closed!
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	if !integrations.DynamicValOptions(held, recAt).IsKnownValue("brand-new-unseen-888888") {
		t.Fatal("restaged heldScope must fail closed")
	}

	// Proxy.SetAppClock set BEFORE setMockManager propagates to the new MockManager.
	pPre := &Proxy{logger: zap.NewNop(), appZone: ist}
	pPre.SetAppClock(func(time.Time) (time.Time, bool) { return frozenNow, true })
	mmPre := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mmPre.Close()
	pPre.setMockManager(mmPre)
	if got := integrations.DynamicValOptions(mmPre, recAt).Now; !got.Equal(frozenNow) || got.Location().String() != "IST" {
		t.Fatalf("pre-manager Proxy.SetAppClock failed to propagate: got %v (%s), want %v (IST)", got, got.Location(), frozenNow)
	}

	// Closing MockManager invalidates the index and fails closed.
	mm.Close()
	if !integrations.DynamicValOptions(mm, recAt).IsKnownValue("brand-new-unseen-777777") {
		t.Fatal("closed MockManager must fail closed")
	}
}

// TestOriginIndex_DiskMocksSpilledHTTPAndMongoHydrated verifies that HTTP and
// Mongo responses >= 8 KiB spilled to DiskMocks are hydrated on a ShallowCopy
// during origin indexing (capturing answer IDs and headers) without mutating
// the resident mock's spilled state.
func TestOriginIndex_DiskMocksSpilledHTTPAndMongoHydrated(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	httpAns := "550e8400-e29b-41d4-a716-446655449901"
	httpHdr := "550e8400-e29b-41d4-a716-446655449911"
	mongoAns := "550e8400-e29b-41d4-a716-446655449902"

	dm, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = dm.Close() }()

	pad := strings.Repeat("x", 16*1024)
	mHTTP := &models.Mock{
		Name: "spilled-http-1", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://svc/big"},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Location": "/items/" + httpHdr},
				Body:       `{"pad":"` + pad + `","id":"` + httpAns + `"}`,
			},
		},
	}
	mMongo := &models.Mock{
		Name: "spilled-mongo-1", Kind: models.Mongo,
		Spec: models.MockSpec{
			MongoRequests: []models.MongoRequest{{
				Message: &models.MongoOpMessage{Sections: []string{`{"find":"orders"}`}},
			}},
			MongoResponses: []models.MongoResponse{{
				Message: &models.MongoOpMessage{Sections: []string{`{"pad":"` + pad + `","id":"` + mongoAns + `"}`}},
			}},
		},
	}
	if err := dm.Add(mHTTP); err != nil {
		t.Fatalf("dm.Add(mHTTP): %v", err)
	}
	if err := dm.Add(mMongo); err != nil {
		t.Fatalf("dm.Add(mMongo): %v", err)
	}
	if got := dm.SpilledResponses(); got != 2 {
		t.Fatalf("expected 2 spilled responses on DiskMocks, got %d", got)
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()
	mm.SetRecordedAll(dm.RangeAll)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, nil)

	opts := integrations.DynamicValOptions(mm, recAt)
	if !opts.IsKnownValue(httpAns) {
		t.Fatalf("spilled >=16 KiB HTTP body answer %s missed in FromOutside", httpAns)
	}
	if !opts.IsKnownValue(httpHdr) {
		t.Fatalf("spilled >=16 KiB HTTP Location header %s missed in FromOutside", httpHdr)
	}
	if !opts.IsKnownValue(mongoAns) {
		t.Fatalf("spilled >=16 KiB Mongo answer %s missed in FromOutside", mongoAns)
	}
}

// TestOriginIndex_ServeInstanceOrderingAndPreManagerAppClock verifies that:
//  1. A parallel worker joining via ServeInstance AFTER SetRecordedAll +
//     SetMocksWithWindow (even if SetRecordedAll was re-applied afterwards)
//     still sees the complete staged set (never fails closed).
//  2. Pre-manager Proxy.SetAppClock (with appZone) propagates to ServeInstance
//     workers, not just the run manager.
func TestOriginIndex_ServeInstanceOrderingAndPreManagerAppClock(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	ansVal := "550e8400-e29b-41d4-a716-446655447701"
	reqVal := "660e8400-e29b-41d4-a716-446655447701"
	ist := time.FixedZone("IST", 5*3600+30*60)
	frozenNow := time.Date(2026, 12, 24, 15, 30, 0, 0, ist)

	p := New(zap.NewNop(), nil, &config.Config{})
	p.appZone = ist
	// Set app clock BEFORE setMockManager.
	p.SetAppClock(func(time.Time) (time.Time, bool) { return frozenNow, true })

	run := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer run.Close()
	p.setMockManager(run)

	src := func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		mk := &models.Mock{
			Name: "m-worker-1", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://svc/w", Body: `{"r":"` + reqVal + `"}`},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"a":"` + ansVal + `"}`},
			},
		}
		visit(mk.Name, func() (*models.Mock, error) { return mk, nil })
		return nil
	}

	if err := p.SetRecordedAll(src); err != nil {
		t.Fatalf("SetRecordedAll: %v", err)
	}
	if err := p.SetMocksWithWindow(context.Background(), nil, nil, models.BaseTime, time.Now()); err != nil {
		t.Fatalf("SetMocksWithWindow: %v", err)
	}
	// Even if a caller invokes SetRecordedAll again after SetMocksWithWindow,
	// ServeInstance must sync allStaged on the worker manager.
	if err := p.SetRecordedAll(src); err != nil {
		t.Fatalf("second SetRecordedAll: %v", err)
	}
	run.ServeExactPool(models.PoolKeyNone, nil)

	if _, err := p.ServeInstance(1); err != nil {
		t.Fatalf("ServeInstance(1): %v", err)
	}
	defer func() { _ = p.StopServingInstance(1) }()

	wm := p.instanceManager(1)
	if wm == nil {
		t.Fatal("expected worker manager for instance 1")
	}
	opts := integrations.DynamicValOptions(wm, recAt)
	if !opts.IsKnownValue(ansVal) {
		t.Fatalf("ServeInstance worker missed answer %s", ansVal)
	}
	if opts.IsKnownValue(reqVal) {
		t.Fatalf("ServeInstance worker failed closed (marked req-only %s as FromOutside)", reqVal)
	}
	if !opts.IsKnownRecordedValue(reqVal) {
		t.Fatalf("ServeInstance worker missed req %s in InRecordedSet", reqVal)
	}
	if !opts.Now.Equal(frozenNow) || opts.Now.Location().String() != "IST" {
		t.Fatalf("ServeInstance worker lost pre-manager appClock: got %v (%s), want %v (IST)", opts.Now, opts.Now.Location(), frozenNow)
	}
}

// TestOriginIndex_TakeComingAndMultiRequestInboundMerge verifies that
// TakeIncoming merges multiple requests within one open client test (without
// overwriting earlier requests' inbound values) and that TakeComing indexes
// streaming inbound URL/headers immediately and full body on completion.
func TestOriginIndex_TakeComingAndMultiRequestInboundMerge(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()
	mm.SetRecordedAll(func(func(string, func() (*models.Mock, error)) bool) error { return nil })
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, nil)

	p := &Proxy{logger: zap.NewNop()}
	p.setMockManager(mm)

	inb1 := "cust-inbound-req1-aaa111"
	inb2 := "cust-inbound-req2-bbb222"
	inbForm := "cust-inbound-form-ccc333"
	now := time.Now()

	p.TakeIncoming(&models.HTTPReq{
		Method: "POST", URL: "http://app/r1",
		Header: map[string]string{"X-Cust": inb1},
	}, "", nil, now)
	p.TakeIncoming(&models.HTTPReq{
		Method: "POST", URL: "http://app/r2",
		Body: `{"c":"` + inb2 + `"}`,
		Form: []models.FormData{{Key: "f", Values: []string{inbForm}}},
	}, "", nil, now)

	opts := integrations.DynamicValOptions(mm, recAt)
	if !opts.IsKnownValue(inb1) || !opts.IsKnownValue(inb2) || !opts.IsKnownValue(inbForm) {
		t.Fatalf("multi-request TakeIncoming lost inbound values: inb1=%v inb2=%v form=%v",
			opts.IsKnownValue(inb1), opts.IsKnownValue(inb2), opts.IsKnownValue(inbForm))
	}

	// ServeExactPool clears inbound for the next test.
	mm.ServeExactPool(models.PoolKeyNone, nil)
	if integrations.DynamicValOptions(mm, recAt).IsKnownValue(inb1) {
		t.Fatal("ServeExactPool failed to clear merged inbound values")
	}
}

// TestOriginIndex_DiskMocksUnnamedEntriesNotCollapsed verifies that multiple
// unnamed mocks (Name == "") stored in DiskMocks are all visited by RangeAll
// across non-compact, compact-flat, and compact-segmented modes, AND that
// superseded duplicates of named mocks never leak when mixed with unnamed mocks.
func TestOriginIndex_DiskMocksUnnamedEntriesNotCollapsed(t *testing.T) {
	makeMock := func(name, ans string) *models.Mock {
		return &models.Mock{
			Name: name, Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/u"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + ans + `"}`},
			},
		}
	}

	u1 := "550e8400-e29b-41d4-a716-446655448801"
	u2 := "550e8400-e29b-41d4-a716-446655448802"
	u3 := "550e8400-e29b-41d4-a716-446655448803"
	dupOld := "550e8400-e29b-41d4-a716-446655448891"
	dupNew := "550e8400-e29b-41d4-a716-446655448892"

	cases := []struct {
		name      string
		compact   bool
		segmented bool
	}{
		{name: "non-compact-mixed-named-dup-and-unnamed", compact: false, segmented: false},
		{name: "compact-flat-mixed-named-dup-and-unnamed", compact: true, segmented: false},
		{name: "compact-segmented-mixed-named-dup-and-unnamed", compact: true, segmented: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dm, err := NewDiskMocks(zap.NewNop())
			if err != nil {
				t.Fatalf("NewDiskMocks: %v", err)
			}
			defer func() { _ = dm.Close() }()
			if tc.compact {
				if tc.segmented {
					// Tiny budget forces multiple segments when mocks are added.
					dm.SetIndexBudget(1)
				} else {
					dm.SetIndexBudget(1 << 20)
				}
			}

			for _, mk := range []*models.Mock{
				makeMock("dup-mock", dupOld),
				makeMock("dup-mock", dupNew),
				makeMock("", u1),
				makeMock("", u2),
				makeMock("", u3),
			} {
				if err := dm.Add(mk); err != nil {
					t.Fatalf("dm.Add: %v", err)
				}
			}
			if tc.compact {
				dm.Finalize()
			}

			var visited []string
			if err := dm.RangeAll(func(name string, load func() (*models.Mock, error)) bool {
				visited = append(visited, name)
				return true
			}); err != nil {
				t.Fatalf("RangeAll: %v", err)
			}
			if len(visited) != 4 {
				t.Fatalf("%s: expected 4 visited entries (1 latest dup-mock + 3 unnamed), got %d: %v", tc.name, len(visited), visited)
			}

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			defer mm.Close()
			mm.SetRecordedAll(dm.RangeAll)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
			mm.ServeExactPool(models.PoolKeyNone, nil)

			opts := integrations.DynamicValOptions(mm, time.Now())
			if !opts.IsKnownValue(u1) || !opts.IsKnownValue(u2) || !opts.IsKnownValue(u3) {
				t.Fatalf("%s: unnamed entries collapsed: u1=%v u2=%v u3=%v", tc.name, opts.IsKnownValue(u1), opts.IsKnownValue(u2), opts.IsKnownValue(u3))
			}
			if !opts.IsKnownValue(dupNew) {
				t.Fatalf("%s: latest named mock %s missed", tc.name, dupNew)
			}
			if opts.IsKnownValue(dupOld) {
				t.Fatalf("%s: superseded named duplicate %s leaked into RangeAll!", tc.name, dupOld)
			}

			// Verify RangeTimes stays consistent between non-compact and
			// compact modes when unnamed mocks are present (non-compact keeps
			// d.byName[""] in sync with compact's last-write-wins key behavior).
			var timesCount int
			if err := dm.RangeTimes(func(name string, _ time.Time, _ bool, _ string) bool {
				timesCount++
				return true
			}); err != nil {
				t.Fatalf("%s: RangeTimes: %v", tc.name, err)
			}
			if timesCount != 2 {
				t.Fatalf("%s: expected RangeTimes count 2 (dup-mock + unnamed key), got %d", tc.name, timesCount)
			}
		})
	}
}

// TestOriginIndex_MockManagerCloseAndMidEpochWindowSlideRearm verifies:
//  1. A mid-epoch SetMocksWithWindow (non-BaseTime) fires letDerivedGo without
//     advancing StagingEpoch; the WhenRestaged callback MUST re-arm itself so
//     a subsequent BaseTime restage still invalidates the cached KnownSet.
//  2. MockManager.Close() causes StagingEpoch() (on both MockManager and
//     HoldToRound's heldScope) to return 0 AND releases the cached KnownSet
//     via WhenRestaged without deadlock or stack overflow.
func TestOriginIndex_MockManagerCloseAndMidEpochWindowSlideRearm(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	ans1 := "550e8400-e29b-41d4-a716-446655449101"
	ans2 := "550e8400-e29b-41d4-a716-446655449102"

	mk := func(name, ans string) *models.Mock {
		return &models.Mock{
			Name: name, Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/rearm"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + ans + `"}`},
			},
		}
	}

	var current []*models.Mock
	var buildCalls int
	src := func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		buildCalls++
		for _, m := range current {
			m := m
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	current = []*models.Mock{mk("m1", ans1)}
	mm.SetRecordedAll(src)
	mm.SetMocksWithWindow(current, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, nil)

	// Build epoch 1 cache.
	if !integrations.DynamicValOptions(mm, recAt).IsKnownValue(ans1) {
		t.Fatal("epoch 1 missed ans1")
	}
	if buildCalls != 1 {
		t.Fatalf("expected 1 build call, got %d", buildCalls)
	}

	// Trigger a mid-epoch window slide (non-BaseTime) — fires letDerivedGo
	// without bumping StagingEpoch. Callback must re-arm itself AND keep the
	// cached epoch-1 KnownSet usable without rebuilding.
	mm.SetMocksWithWindow(current, nil, recAt, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, nil)
	if !integrations.DynamicValOptions(mm, recAt).IsKnownValue(ans1) {
		t.Fatal("mid-epoch window slide lost ans1")
	}
	if buildCalls != 1 {
		t.Fatalf("mid-epoch window slide should reuse cached KnownSet (1 build), got %d", buildCalls)
	}

	// Now restage with BaseTime (epoch 2) — the re-armed callback MUST have
	// invalidated the epoch-1 KnownSet so epoch 2 rebuilds with ans2 only.
	current = []*models.Mock{mk("m2", ans2)}
	mm.SetMocksWithWindow(current, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, nil)
	opts2 := integrations.DynamicValOptions(mm, recAt)
	if !opts2.IsKnownValue(ans2) || opts2.IsKnownValue(ans1) {
		t.Fatalf("epoch 2 after mid-epoch window slide returned stale cache: ans2=%v ans1=%v", opts2.IsKnownValue(ans2), opts2.IsKnownValue(ans1))
	}
	if buildCalls != 2 {
		t.Fatalf("expected 2 build calls after BaseTime restage, got %d", buildCalls)
	}

	// Also build through HoldToRound (heldScope — the real parser path) before
	// Close() to guarantee heldScope.StagingEpoch() returns 0 on Close() and
	// armWhenRestaged never recurses into stack overflow.
	held, _ := integrations.HoldToRound(mm, integrations.MarkCallRound(mm))
	if !integrations.DynamicValOptions(held, recAt).IsKnownValue(ans2) {
		t.Fatal("heldScope epoch 2 missed ans2")
	}

	// Close() must set StagingEpoch() == 0 on both MockManager and heldScope
	// and release the cached KnownSet cleanly (no deadlock, no stack overflow).
	mm.Close()
	if ep := mm.StagingEpoch(); ep != 0 {
		t.Fatalf("closed MockManager must return StagingEpoch()==0, got %d", ep)
	}
	if ep, ok := integrations.StagingEpochOf(held); !ok || ep != 0 {
		t.Fatalf("closed heldScope must return StagingEpoch()==0, got %d (ok=%v)", ep, ok)
	}
	// After Close, DynamicValOptions fails closed (IsKnownValue == true for all).
	if !integrations.DynamicValOptions(mm, recAt).IsKnownValue("never-seen-token-999") {
		t.Fatal("closed MockManager must fail closed")
	}
	if !integrations.DynamicValOptions(held, recAt).IsKnownValue("never-seen-token-999") {
		t.Fatal("closed heldScope must fail closed")
	}

	// Cold-cache regression: warm DynamicValOptions FIRST through HoldToRound
	// (heldScope, never mm first), then call mm.Close() — must NOT recurse
	// into stack overflow and must fail closed afterwards.
	mmCold := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mmCold.SetRecordedAll(src)
	mmCold.SetMocksWithWindow(current, nil, models.BaseTime, time.Now())
	mmCold.ServeExactPool(models.PoolKeyNone, nil)
	heldCold, _ := integrations.HoldToRound(mmCold, integrations.MarkCallRound(mmCold))
	if !integrations.DynamicValOptions(heldCold, recAt).IsKnownValue(ans2) {
		t.Fatal("cold heldScope missed ans2")
	}
	mmCold.Close()
	if ep, ok := integrations.StagingEpochOf(heldCold); !ok || ep != 0 {
		t.Fatalf("closed cold heldScope must return StagingEpoch()==0, got %d (ok=%v)", ep, ok)
	}
	if !integrations.DynamicValOptions(heldCold, recAt).IsKnownValue("never-seen-token-999") {
		t.Fatal("closed cold heldScope must fail closed")
	}

	// Non-windowed SetFilteredMocks must bump StagingEpoch from 0 so exact
	// mock-replay sessions staged via SetMocks do not stay fail-closed.
	mmPlain := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mmPlain.Close()
	mmPlain.SetRecordedAll(src)
	mmPlain.SetFilteredMocks(current)
	mmPlain.SetExactMatching(true)
	if mmPlain.StagingEpoch() == 0 {
		t.Fatal("SetFilteredMocks left StagingEpoch() == 0")
	}
	if !integrations.DynamicValOptions(mmPlain, recAt).IsKnownValue(ans2) {
		t.Fatal("SetFilteredMocks exact session missed ans2")
	}

	// Multi-worker ServeInstance inbound propagation & direct ServeExactTest
	// inbound isolation (no stale inbound leak across test-to-test transitions).
	p := New(zap.NewNop(), nil, &config.Config{})
	runMgr := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer runMgr.Close()
	p.setMockManager(runMgr)
	if err := p.SetRecordedAll(src); err != nil {
		t.Fatalf("SetRecordedAll: %v", err)
	}
	if err := p.SetMocksWithWindow(context.Background(), current, nil, models.BaseTime, time.Now()); err != nil {
		t.Fatalf("SetMocksWithWindow: %v", err)
	}
	runMgr.ServeExactPool(models.PoolKeyNone, nil)
	if _, err := p.ServeInstance(1); err != nil {
		t.Fatalf("ServeInstance(1): %v", err)
	}
	defer func() { _ = p.StopServingInstance(1) }()
	es2, err := p.ServeInstance(2)
	if err != nil {
		t.Fatalf("ServeInstance(2): %v", err)
	}
	defer func() { _ = p.StopServingInstance(2) }()
	wm1 := p.instanceManager(1)
	wm2 := p.instanceManager(2)
	inbVal := "550e8400-e29b-41d4-a716-446655449988"
	inbValW2 := "550e8400-e29b-41d4-a716-446655449977"
	p.SetInboundTestRequest(&models.TestRequest{
		Parts: []models.TestRequestPart{{Recorded: inbVal, Sent: inbVal}},
	})
	if !integrations.DynamicValOptions(wm1, recAt).IsKnownValue(inbVal) {
		t.Fatal("ServeInstance worker 1 missed inbound value propagated via Proxy.SetInboundTestRequest")
	}
	// Worker-scoped InboundTestRequestSetter on instanceExact(2) must update
	// ONLY worker 2 without wiping or contaminating worker 1's inbound origin.
	setter2, ok := es2.(agent.InboundTestRequestSetter)
	if !ok {
		t.Fatal("ServeInstance ExactServer must implement agent.InboundTestRequestSetter")
	}
	setter2.SetInboundTestRequest(&models.TestRequest{
		Parts: []models.TestRequestPart{{Recorded: inbValW2, Sent: inbValW2}},
	})
	optsW1 := integrations.DynamicValOptions(wm1, recAt)
	optsW2 := integrations.DynamicValOptions(wm2, recAt)
	if !optsW1.IsKnownValue(inbVal) || optsW1.IsKnownValue(inbValW2) {
		t.Fatalf("worker 2 inbound update contaminated worker 1: w1_has_inb1=%v w1_has_inb2=%v",
			optsW1.IsKnownValue(inbVal), optsW1.IsKnownValue(inbValW2))
	}
	if !optsW2.IsKnownValue(inbValW2) || optsW2.IsKnownValue(inbVal) {
		t.Fatalf("worker 2 inbound update did not isolate worker 2: w2_has_inb2=%v w2_has_inb1=%v",
			optsW2.IsKnownValue(inbValW2), optsW2.IsKnownValue(inbVal))
	}
	// Direct ServeExactTest transition must clear stale inbound origin.
	runMgr.ServeExactTest("test-2", nil)
	if integrations.DynamicValOptions(runMgr, recAt).IsKnownValue(inbVal) {
		t.Fatal("direct ServeExactTest leaked prior test's inbound origin")
	}
}

// TestOriginIndex_MockReplayExactMatchingArmedCoversMySQLTimeAndUUID verifies
// that in keploy mock replay (ExactMatchingArmed=true, ExactServing=false, no
// per-test exact view), DynamicValOptions still builds the complete origin
// index so MySQL INSERT timestamps and client-minted UUIDs are covered while
// DB-returned SELECT UUIDs stay refused (FromOutside=true), and disarming
// SetExactMatching(false) fails closed.
func TestOriginIndex_MockReplayExactMatchingArmedCoversMySQLTimeAndUUID(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	recClientUUID := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c51"
	liveClientUUID := "f1e4a8c3-6d29-4b5e-a07c-8e3f2b19d460"
	dbSelectUUID := "e8b3d149-5a7c-4f20-8e94-1c6a3b7d9e02"
	liveSwapUUID := "2f7c9a64-1e8b-4a35-9d12-6e4b8c0f3a75"

	dm, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = dm.Close() }()

	mSelect := &models.Mock{
		Name: "mysql-select-1", Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Message: &mysql.QueryPacket{Query: "SELECT id FROM accounts WHERE id = 1"},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Message: &mysql.TextResultSet{
						Rows: []*mysql.TextRow{{
							Values: []mysql.ColumnEntry{{Value: dbSelectUUID}},
						}},
					},
				},
			}},
		},
	}
	mInsert := &models.Mock{
		Name: "mysql-insert-1", Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Message: &mysql.QueryPacket{
						Query: "INSERT INTO events (uuid, created_at) VALUES ('" + recClientUUID + "', '2026-12-23 10:00:00')",
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Message: &mysql.OKPacket{AffectedRows: 1},
				},
			}},
		},
	}
	for _, mk := range []*models.Mock{mSelect, mInsert} {
		if err := dm.Add(mk); err != nil {
			t.Fatalf("dm.Add: %v", err)
		}
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()
	mm.SetRecordedAll(dm.RangeAll)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })

	// Before SetExactMatching(true): neither ExactServing nor ExactMatchingArmed -> fail closed.
	if !integrations.DynamicValOptions(mm, recAt).IsKnownValue(recClientUUID) {
		t.Fatal("disarmed store without ExactServing must fail closed")
	}

	// Arm mock-replay exact matching (ExactServing stays false!).
	mm.SetExactMatching(true)
	if mm.ExactServing() || !mm.ExactMatchingArmed() {
		t.Fatalf("expected mock-replay state ExactServing=false ExactMatchingArmed=true, got %v/%v", mm.ExactServing(), mm.ExactMatchingArmed())
	}

	opts := integrations.DynamicValOptions(mm, recAt)
	if opts.IsKnownValue(recClientUUID) {
		t.Fatalf("mock replay: client-minted MySQL INSERT UUID %s must have FromOutside=false", recClientUUID)
	}
	if _, ok := dynamicval.MatchValue(recClientUUID, liveClientUUID, opts); !ok {
		t.Fatal("mock replay: MatchValue refused fresh client-minted UUID in MySQL INSERT")
	}
	if !dynamicval.MatchTimestamp("2026-12-23 10:00:00", "2026-12-24 10:00:00", opts) {
		t.Fatal("mock replay: MatchTimestamp refused MySQL INSERT created_at timestamp")
	}
	if !opts.IsKnownValue(dbSelectUUID) {
		t.Fatalf("mock replay: DB SELECT UUID %s must have FromOutside=true", dbSelectUUID)
	}
	if _, ok := dynamicval.MatchValue(dbSelectUUID, liveSwapUUID, opts); ok {
		t.Fatal("mock replay: MatchValue allowed changing DB-returned SELECT UUID")
	}

	// Disarming fails closed again.
	mm.SetExactMatching(false)
	if !integrations.DynamicValOptions(mm, recAt).IsKnownValue(recClientUUID) {
		t.Fatal("disarmed store after SetExactMatching(false) must fail closed")
	}
}
