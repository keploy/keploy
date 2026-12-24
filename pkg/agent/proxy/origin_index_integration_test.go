package proxy

import (
	"context"
	"encoding/base64"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query/rowscols"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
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

	// Without SetRecordedAll (simulating an old proxy), DynamicValOptions marks IndexIncomplete.
	mm.ServeExactPool(models.PoolKeyNone, nil)
	if !integrations.DynamicValOptions(mm, recAt).IndexIncomplete {
		t.Fatal("without SetRecordedAll, DynamicValOptions must report IndexIncomplete=true")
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

	// Unread inbound marks IndexIncomplete while retaining set-wide known values.
	p.SetInboundTestRequest(&models.TestRequest{Test: "test-3", Unread: "body > 16 MiB"})
	unreadOpts := integrations.DynamicValOptions(mm, recAt)
	if !unreadOpts.IndexIncomplete {
		t.Fatal("unread inbound request must mark IndexIncomplete=true")
	}
	if !unreadOpts.IsKnownValue(ansHTTP) {
		t.Fatal("unread inbound request must still preserve set-wide known answer values")
	}
	mm.ServeExactPool(models.PoolKeyNone, nil)

	// heldScope pinned to current epoch works, then marks IndexIncomplete after restage.
	held, restaged := mm.HoldToRound(integrations.NewCallRound(mm.stagingEpoch.Load(), nil))
	if restaged() {
		t.Fatal("fresh heldScope unexpectedly marked restaged")
	}
	if !integrations.DynamicValOptions(held, recAt).IsKnownValue(ansHTTP) {
		t.Fatal("active heldScope missed origin value")
	}
	// Trigger a restage -> heldScope must now report IndexIncomplete=true!
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	if !integrations.DynamicValOptions(held, recAt).IndexIncomplete {
		t.Fatal("restaged heldScope must report IndexIncomplete=true")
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

	// Closing MockManager invalidates the index and reports IndexIncomplete=true.
	mm.Close()
	if !integrations.DynamicValOptions(mm, recAt).IndexIncomplete {
		t.Fatal("closed MockManager must report IndexIncomplete=true")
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
	// After Close, DynamicValOptions reports IndexIncomplete=true.
	if !integrations.DynamicValOptions(mm, recAt).IndexIncomplete {
		t.Fatal("closed MockManager must report IndexIncomplete=true")
	}
	if !integrations.DynamicValOptions(held, recAt).IndexIncomplete {
		t.Fatal("closed heldScope must report IndexIncomplete=true")
	}

	// Cold-cache regression: warm DynamicValOptions FIRST through HoldToRound
	// (heldScope, never mm first), then call mm.Close() — must NOT recurse
	// into stack overflow and must report IndexIncomplete=true afterwards.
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
	if !integrations.DynamicValOptions(heldCold, recAt).IndexIncomplete {
		t.Fatal("closed cold heldScope must report IndexIncomplete=true")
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

	// Before SetExactMatching(true): neither ExactServing nor ExactMatchingArmed -> IndexIncomplete.
	if !integrations.DynamicValOptions(mm, recAt).IndexIncomplete {
		t.Fatal("disarmed store without ExactServing must report IndexIncomplete=true")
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

	// Disarming reports IndexIncomplete again.
	mm.SetExactMatching(false)
	if !integrations.DynamicValOptions(mm, recAt).IndexIncomplete {
		t.Fatal("disarmed store after SetExactMatching(false) must report IndexIncomplete=true")
	}
}

// TestOriginIndex_MockReplay3ScopesBuildsOnce proves Point 5:
// In keploy mock replay, opening and closing 3 test scopes via
// SetScopeMocksWithReplaced moves StagingEpoch on every begin and end, but
// RecordedSetGen stays unchanged so the set-wide origin index is built ONCE
// (builds == 1). ResetForReplaySession clears recordedAll, bumps RecordedSetGen,
// and releases the cached origin index.
func TestOriginIndex_MockReplay3ScopesBuildsOnce(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	ans1 := "550e8400-e29b-41d4-a716-446655443001"
	ans2 := "550e8400-e29b-41d4-a716-446655443002"
	ans3 := "550e8400-e29b-41d4-a716-446655443003"
	req1 := "660e8400-e29b-41d4-a716-446655443001"

	mk := func(name, reqID, ansID string) *models.Mock {
		return &models.Mock{
			Name: name, Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://svc/" + name, Body: `{"r":"` + reqID + `"}`},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"a":"` + ansID + `"}`},
			},
		}
	}
	allMocks := []*models.Mock{
		mk("scope-1", req1, ans1),
		mk("scope-2", req1, ans2),
		mk("scope-3", req1, ans3),
	}

	var builds atomic.Int64
	src := func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		builds.Add(1)
		for _, m := range allMocks {
			m := m
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()
	mm.SetRecordedAll(src)
	mm.SetMocksWithWindow(allMocks, nil, models.BaseTime, time.Now())
	mm.SetExactMatching(true)

	initialGen := mm.RecordedSetGen()
	if initialGen == 0 {
		t.Fatal("initial SetMocksWithWindow(BaseTime) must bump RecordedSetGen > 0")
	}

	// Warm index before scope 1.
	if !integrations.DynamicValOptions(mm, recAt).IsKnownValue(ans1) {
		t.Fatal("pre-scope lookup missed ans1")
	}

	// Open & close 3 mock-replay scopes: StagingEpoch advances on every begin/end,
	// RecordedSetGen MUST NOT move, and builds MUST remain 1.
	startEpoch := mm.StagingEpoch()
	for i, m := range allMocks {
		mm.SetScopeMocksWithReplaced([]*models.Mock{m.DeepCopy()}, nil, true, nil)
		optsOpen := integrations.DynamicValOptions(mm, recAt)
		if optsOpen.IndexIncomplete || !optsOpen.IsKnownValue(ans1) || !optsOpen.IsKnownValue(ans2) || !optsOpen.IsKnownValue(ans3) {
			t.Fatalf("scope %d open: lost set-wide answer values", i+1)
		}
		if optsOpen.IsKnownValue(req1) || !optsOpen.IsKnownRecordedValue(req1) {
			t.Fatalf("scope %d open: wrong req1 classification", i+1)
		}

		mm.SetScopeMocksWithReplaced(allMocks, nil, false, nil)
		optsClosed := integrations.DynamicValOptions(mm, recAt)
		if optsClosed.IndexIncomplete || !optsClosed.IsKnownValue(ans3) {
			t.Fatalf("scope %d close: lost set-wide answer values", i+1)
		}
	}
	if mm.StagingEpoch() <= startEpoch {
		t.Fatalf("expected StagingEpoch to advance across 3 scopes: start=%d end=%d", startEpoch, mm.StagingEpoch())
	}
	if mm.RecordedSetGen() != initialGen {
		t.Fatalf("RecordedSetGen moved across mock-replay scopes: start=%d end=%d", initialGen, mm.RecordedSetGen())
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("origin index rebuilt across 3 mock-replay scopes: builds=%d, want 1", got)
	}

	// ResetForReplaySession clears recordedAll, bumps RecordedSetGen, and releases
	// the cached origin index immediately.
	mm.ResetForReplaySession()
	if mm.RecordedSetGen() <= initialGen {
		t.Fatalf("ResetForReplaySession did not bump RecordedSetGen: got %d, prev %d", mm.RecordedSetGen(), initialGen)
	}
	if !integrations.DynamicValOptions(mm, recAt).IndexIncomplete {
		t.Fatal("after ResetForReplaySession (recordedAll cleared), DynamicValOptions must report IndexIncomplete=true")
	}
}

// TestOriginIndex_HeldScopeViewEndKeepsFinishedBuild verifies Point 7:
// when a call is held via HoldToRound and the open test's view ends (moving
// heldScope into elsewhere() while the underlying set's RecordedSetGen has NOT
// changed), heldScope.RecordedSetGen() keeps returning the set's generation so
// a finished set-wide origin index build is NOT thrown away.
func TestOriginIndex_HeldScopeViewEndKeepsFinishedBuild(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	ansVal := "550e8400-e29b-41d4-a716-446655447901"

	started := make(chan struct{})
	release := make(chan struct{})
	var builds atomic.Int64

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		if builds.Add(1) == 1 {
			close(started)
			<-release
		}
		mk := &models.Mock{
			Name: "m-view-end", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/v"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + ansVal + `"}`},
			},
		}
		visit(mk.Name, func() (*models.Mock, error) { return mk, nil })
		return nil
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mm.ServeExactTest("test-1", nil)

	held, _ := mm.HoldToRound(integrations.MarkCallRound(mm))
	done := make(chan dynamicval.Options, 1)
	go func() {
		done <- integrations.DynamicValOptions(held, recAt)
	}()
	<-started
	// End test-1's view while the origin index build is still running (same set,
	// no restaging!): held.elsewhere() becomes true, but RecordedSetGen stays constant.
	mm.ServeExactPool(models.PoolKeyNone, nil)
	close(release)

	opts := <-done
	if opts.IndexIncomplete || !opts.IsKnownValue(ansVal) {
		t.Fatalf("finished build was thrown away when only the test view ended: incomplete=%v known=%v",
			opts.IndexIncomplete, opts.IsKnownValue(ansVal))
	}
	// A subsequent lookup on mm MUST reuse the cached build (builds == 1).
	if !integrations.DynamicValOptions(mm, recAt).IsKnownValue(ansVal) {
		t.Fatal("subsequent lookup on mm missed ansVal")
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("expected finished build to be cached and reused (builds=1), got %d", got)
	}
}

// TestOriginIndex_DiskMocks20kRealistic2KB_SpeedAndPeakMemory benchmarks the
// real DiskMocks path with 20,000 recordings each having realistic ~2 KB JSON
// request and response bodies, comparing baseline DiskMocks reads (v3.8.9 path)
// against DynamicValOriginIndex build + 100 lookups and logging DISK_20K_2KB_ROW.
func TestOriginIndex_DiskMocks20kRealistic2KB_SpeedAndPeakMemory(t *testing.T) {
	const total = 20_000
	baseTime := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	dm, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = dm.Close() }()

	// Realistic ~2 KB e-commerce order JSON template with repeated schema keys
	// and per-recording unique UUIDs + timestamps.
	const itemsPad = `[{"sku":"SKU-ALPHA-001","name":"Wireless Ergonomic Mechanical Keyboard","qty":2,"unit_price_cents":12999,"category":"peripherals","warehouse":"us-east-1a"},{"sku":"SKU-BETA-002","name":"UltraWide 34 Inch Curved Monitor","qty":1,"unit_price_cents":54900,"category":"displays","warehouse":"us-east-1b"},{"sku":"SKU-GAMMA-003","name":"USB-C Thunderbolt 4 Docking Station","qty":1,"unit_price_cents":24950,"category":"accessories","warehouse":"us-west-2a"},{"sku":"SKU-DELTA-004","name":"Noise Cancelling Studio Headphones","qty":3,"unit_price_cents":19900,"category":"audio","warehouse":"eu-west-1a"},{"sku":"SKU-EPSILON-005","name":"Adjustable Aluminum Laptop Stand","qty":2,"unit_price_cents":5900,"category":"furniture","warehouse":"us-east-1a"},{"sku":"SKU-ZETA-006","name":"Braided USB-C 240W Charging Cable 2m","qty":4,"unit_price_cents":1999,"category":"cables","warehouse":"us-east-1a"}]`
	const metaPad = `{"shipping_address":{"line1":"742 Evergreen Terrace Suite 400","city":"Springfield","state":"IL","postal_code":"62704","country":"US"},"billing_address":{"line1":"742 Evergreen Terrace Suite 400","city":"Springfield","state":"IL","postal_code":"62704","country":"US"},"payment_method":{"type":"card","brand":"visa","last4":"4242","exp_month":12,"exp_year":2029},"currency":"USD","subtotal_cents":160344,"tax_cents":12827,"shipping_cents":0,"total_cents":173171,"channel":"web","locale":"en-US","notes":"leave package at front reception desk during business hours"}`

	for i := 0; i < total; i++ {
		ts := baseTime.Add(time.Duration(i) * time.Millisecond)
		reqUUID := fmt.Sprintf("660e8400-e29b-41d4-a716-%012d", i)
		ansUUID := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i)
		traceUUID := fmt.Sprintf("770e8400-e29b-41d4-a716-%012d", i)
		reqBody := fmt.Sprintf(`{"client_order_id":"%s","trace_id":"%s","customer_tier":"enterprise","items":%s,"meta":%s}`, reqUUID, traceUUID, itemsPad, metaPad)
		respBody := fmt.Sprintf(`{"server_order_id":"%s","status":"confirmed","fulfillment_center":"us-east-1","items":%s,"meta":%s}`, ansUUID, itemsPad, metaPad)
		mk := &models.Mock{
			Name: fmt.Sprintf("disk-order-%05d", i),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(500 * time.Microsecond),
				HTTPReq: &models.HTTPReq{
					Method: "POST",
					URL:    "https://orders.internal/v1/orders",
					Header: map[string]string{"Content-Type": "application/json", "X-Request-Id": traceUUID},
					Body:   reqBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 201,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       respBody,
				},
			},
		}
		if err := dm.Add(mk); err != nil {
			t.Fatalf("dm.Add(%d): %v", i, err)
		}
	}
	dm.Finalize()

	samplePeak := func(fn func()) (dur time.Duration, peakAlloc, peakInuse, afterAlloc uint64) {
		runtime.GC()
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		peakAlloc = ms.HeapAlloc
		peakInuse = ms.HeapInuse

		stop := make(chan struct{})
		sampled := make(chan struct{})
		go func() {
			defer close(sampled)
			var cur runtime.MemStats
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					runtime.ReadMemStats(&cur)
					if cur.HeapAlloc > peakAlloc {
						peakAlloc = cur.HeapAlloc
					}
					if cur.HeapInuse > peakInuse {
						peakInuse = cur.HeapInuse
					}
				}
			}
		}()

		start := time.Now()
		fn()
		dur = time.Since(start)
		close(stop)
		<-sampled

		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc > peakAlloc {
			peakAlloc = ms.HeapAlloc
		}
		if ms.HeapInuse > peakInuse {
			peakInuse = ms.HeapInuse
		}
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&ms)
		afterAlloc = ms.HeapAlloc
		return dur, peakAlloc, peakInuse, afterAlloc
	}

	// 1. Baseline (simulating v3.8.9): stream/decode all 20,000 recordings from DiskMocks.
	var baseCount int
	baseDur, basePeakAlloc, basePeakInuse, baseAfterAlloc := samplePeak(func() {
		if err := dm.RangeAll(func(_ string, load func() (*models.Mock, error)) bool {
			m, lerr := load()
			if lerr != nil {
				t.Errorf("baseline load: %v", lerr)
				return false
			}
			if m != nil && m.HasSpilledResponse() {
				cp := m.ShallowCopy()
				if herr := cp.HydrateResponse(); herr != nil {
					t.Errorf("baseline hydrate: %v", herr)
					return false
				}
			}
			baseCount++
			return true
		}); err != nil {
			t.Errorf("baseline RangeAll: %v", err)
		}
	})
	if baseCount != total {
		t.Fatalf("baseline read %d mocks, want %d", baseCount, total)
	}

	// 2. Origin index build + 100 lookups through real MockManager + DiskMocks.
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()
	mm.SetRecordedAll(dm.RangeAll)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, nil)

	var setIdx *dynamicval.KnownSet
	originDur, originPeakAlloc, originPeakInuse, retainedAlloc := samplePeak(func() {
		var complete bool
		setIdx, _, complete = integrations.DynamicValOriginIndex(mm)
		if !complete || setIdx == nil {
			t.Errorf("DynamicValOriginIndex failed: complete=%v setIdx=%v", complete, setIdx != nil)
			return
		}
		// 100 lookups across first, middle, and last recordings.
		for k := 0; k < 100; k++ {
			idx := (k * (total - 1)) / 99
			ansUUID := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", idx)
			reqUUID := fmt.Sprintf("660e8400-e29b-41d4-a716-%012d", idx)
			if !setIdx.FromOutside(ansUUID) {
				t.Errorf("lookup %d: missed ansUUID %s", k, ansUUID)
			}
			if setIdx.FromOutside(reqUUID) {
				t.Errorf("lookup %d: reqUUID %s wrongly marked FromOutside", k, reqUUID)
			}
			if !setIdx.InRecordedSet(reqUUID) {
				t.Errorf("lookup %d: missed reqUUID %s in InRecordedSet", k, reqUUID)
			}
		}
	})

	if setIdx == nil {
		t.Fatal("DynamicValOriginIndex returned nil setIdx")
	}
	outsideHashes, recordedHashes := setIdx.HashCount()
	toMiB := func(b uint64) float64 { return float64(b) / (1 << 20) }
	peakAllocRatio := float64(originPeakAlloc) / float64(max(basePeakAlloc, 1))
	peakInuseRatio := float64(originPeakInuse) / float64(max(basePeakInuse, 1))
	var indexRetained uint64
	if retainedAlloc > baseAfterAlloc {
		indexRetained = retainedAlloc - baseAfterAlloc
	}
	t.Logf("DISK_20K_2KB_ROW mocks=%d base_wall=%v origin_wall=%v base_peak_alloc=%.2fMiB origin_peak_alloc=%.2fMiB alloc_ratio=%.2fx base_peak_inuse=%.2fMiB origin_peak_inuse=%.2fMiB inuse_ratio=%.2fx index_retained=%.2fMiB outside_hashes=%d recorded_hashes=%d",
		total, baseDur, originDur,
		toMiB(basePeakAlloc), toMiB(originPeakAlloc), peakAllocRatio,
		toMiB(basePeakInuse), toMiB(originPeakInuse), peakInuseRatio,
		toMiB(indexRetained), outsideHashes, recordedHashes)

	const maxPeakRatio = 1.10
	if peakAllocRatio > maxPeakRatio || peakInuseRatio > maxPeakRatio {
		t.Fatalf("origin index peak memory exceeded %.2fx ceiling: alloc_ratio=%.2fx inuse_ratio=%.2fx (base_alloc=%.2fMiB origin_alloc=%.2fMiB base_inuse=%.2fMiB origin_inuse=%.2fMiB)",
			maxPeakRatio, peakAllocRatio, peakInuseRatio,
			toMiB(basePeakAlloc), toMiB(originPeakAlloc), toMiB(basePeakInuse), toMiB(originPeakInuse))
	}

	// Verify per-set cache drops old entry when the set ends (ResetForReplaySession).
	genBeforeReset := mm.RecordedSetGen()
	mm.ResetForReplaySession()
	if mm.RecordedSetGen() == genBeforeReset {
		t.Fatalf("ResetForReplaySession did not bump RecordedSetGen (%d)", genBeforeReset)
	}
	if droppedIdx, _, droppedOK := integrations.DynamicValOriginIndex(mm); droppedIdx != nil || droppedOK {
		t.Fatalf("ResetForReplaySession did not drop cached origin index (idx=%v ok=%v)", droppedIdx != nil, droppedOK)
	}
}

// roundTripYAMLToDiskMocksAndManager writes mocks to real YAML on disk via
// mockdb.New, reads them back via GetTestSetMocks, loads them into DiskMocks,
// and stages them onto a real MockManager so tests prove recorder -> YAML ->
// DiskMocks -> MockManager without test doubles.
func roundTripYAMLToDiskMocksAndManager(t *testing.T, mocks []*models.Mock) (*MockManager, []*models.Mock, func()) {
	t.Helper()
	ctx := context.Background()
	logger := zap.NewNop()
	dir := t.TempDir()
	ym := mockdb.New(logger, dir, "mocks")
	for _, mk := range mocks {
		if mk.Version == "" {
			mk.Version = models.Version("api.keploy.io/v1beta2")
		}
		if err := ym.InsertMock(ctx, mk, "test-set-real"); err != nil {
			t.Fatalf("InsertMock(%s): %v", mk.Name, err)
		}
	}
	reloaded, err := ym.GetTestSetMocks(ctx, "test-set-real", time.Time{}, time.Time{}, nil, nil)
	if err != nil {
		t.Fatalf("GetTestSetMocks: %v", err)
	}
	all := append(reloaded.Filtered, reloaded.Unfiltered...)
	if len(all) != len(mocks) {
		t.Fatalf("YAML round-trip count mismatch: got %d, want %d", len(all), len(mocks))
	}
	dm, err := NewDiskMocks(logger)
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	for _, mk := range all {
		if err := dm.Add(mk); err != nil {
			_ = dm.Close()
			t.Fatalf("dm.Add(%s): %v", mk.Name, err)
		}
	}
	dm.Finalize()
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), logger)
	mm.SetRecordedAll(dm.RangeAll)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mm.ServeExactPool(models.PoolKeyNone, nil)
	return mm, all, func() {
		mm.Close()
		_ = dm.Close()
	}
}

// TestOriginIndex_RealStore_Point2_TimeOrder_CreateListUse_AndStreamOverlap
// proves Point 2 + Decisions 4 & 5 through real YAML -> DiskMocks -> MockManager.
func TestOriginIndex_RealStore_Point2_TimeOrder_CreateListUse_AndStreamOverlap(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	u1 := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c11"
	u1Live := "b4f9d32f-8a3c-4f6b-9d2e-3e7f0b1c5d22"
	u2 := "c5a0e43a-7b2d-4e5c-a13f-4f8a1c2d6e33"
	u2Live := "d6b1f54b-6c1e-4d4d-b24a-5a9b2d3e7f44"
	uStream := "e7c2065c-5d0f-4c3e-935b-6bac3e4f8055"

	mocks := []*models.Mock{
		// POST-then-GET (U1 minted at T+1s, listed by GET at T+10s, reused in POST /pay at T+11s).
		{
			Name: "http-t1-create-u1", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(1 * time.Second),
				ResTimestampMock: t0.Add(1*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/orders", Body: `{"id":"` + u1 + `"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 201, Body: `{"id":"` + u1 + `"}`},
			},
		},
		{
			Name: "http-t10-list-u1", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(10 * time.Second),
				ResTimestampMock: t0.Add(10*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/orders"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"items":[{"id":"` + u1 + `"}]}`},
			},
		},
		{
			Name: "http-t11-pay-u1", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(11 * time.Second),
				ResTimestampMock: t0.Add(11*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/pay", Body: `{"order_id":"` + u1 + `"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		},
		// GET-then-POST (U2 returned by GET at T+1s, sent by POST at T+10s -> FromOutside=true).
		{
			Name: "http-t1-get-u2", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(1 * time.Second),
				ResTimestampMock: t0.Add(1*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/accounts"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"acct":"` + u2 + `"}`},
			},
		},
		{
			Name: "http-t10-post-u2", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(10 * time.Second),
				ResTimestampMock: t0.Add(10*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/charge", Body: `{"acct":"` + u2 + `"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		},
		// SSE stream overlap (T+0s..T+30s emits U_stream; HTTP POST at T+5s forwards it).
		{
			Name: "http-sse-stream", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(30 * time.Second),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/stream"},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "text/event-stream"},
					StreamBody: []models.HTTPStreamChunk{{
						Data: []models.HTTPStreamDataField{{Key: "data", Value: `{"event_id":"` + uStream + `"}`}},
					}},
				},
			},
		},
		{
			Name: "http-t5-forward-stream", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(5 * time.Second),
				ResTimestampMock: t0.Add(5*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/ack", Body: `{"event_id":"` + uStream + `"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		},
		// Single-piece long poll (SQS ReceiveMessage / HTTP long poll T+0s..T+30s)
		// open while worker sends 3 look-alike messages at T+5s, T+6s, T+7s.
		{
			Name: "http-long-poll-recv", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(30 * time.Second),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://sqs.local/queue", Header: map[string]string{"X-Amz-Target": "AmazonSQS.ReceiveMessage"}},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/x-amz-json-1.0"},
					Body:       `{"Messages":[{"MessageId":"e7c2a65c-7d2f-4e5e-935b-6b0c3e4f8a55"},{"MessageId":"f8d3b76d-8e3a-4f6f-a46c-7c1d4f5a9b66"},{"MessageId":"09e4c87e-9f4b-4a7a-b57d-8d2e5a6b0c77"}]}`,
				},
			},
		},
		{
			Name: "http-worker-send-1", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(5 * time.Second),
				ResTimestampMock: t0.Add(5*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://sqs.local/queue", Body: `{"MessageId":"e7c2a65c-7d2f-4e5e-935b-6b0c3e4f8a55"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		},
		{
			Name: "http-worker-send-2", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(6 * time.Second),
				ResTimestampMock: t0.Add(6*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://sqs.local/queue", Body: `{"MessageId":"f8d3b76d-8e3a-4f6f-a46c-7c1d4f5a9b66"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		},
		{
			Name: "http-worker-send-3", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(7 * time.Second),
				ResTimestampMock: t0.Add(7*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://sqs.local/queue", Body: `{"MessageId":"09e4c87e-9f4b-4a7a-b57d-8d2e5a6b0c77"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		},
		// Unary gRPC long poll (1 answer message, no AdditionalMessages) open T+0s..T+30s:
		// must NOT count as a stream; a send at T+6s stays VerdictAppMinted.
		{
			Name: "grpc-unary-pull", Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(30 * time.Second),
				GRPCReq:          &models.GrpcReq{Body: models.GrpcLengthPrefixedMessage{DecodedData: "pull_req"}},
				GRPCResp:         &models.GrpcResp{Body: models.GrpcLengthPrefixedMessage{DecodedData: "1a2b3c4d-5e6f-4789-a012-3b4c5d6e7f88"}},
			},
		},
		{
			Name: "http-worker-send-unary-grpc", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(6 * time.Second),
				ResTimestampMock: t0.Add(6*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://worker.local/ack", Body: `{"id":"1a2b3c4d-5e6f-4789-a012-3b4c5d6e7f88"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		},
		// Multi-message gRPC server stream (AdditionalMessages non-empty) open T+0s..T+30s:
		// counts as a real stream; an overlapping call at T+6s downgrades to VerdictUnclear.
		{
			Name: "grpc-multi-stream", Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(30 * time.Second),
				GRPCReq:          &models.GrpcReq{Body: models.GrpcLengthPrefixedMessage{DecodedData: "subscribe"}},
				GRPCResp: &models.GrpcResp{
					Body: models.GrpcLengthPrefixedMessage{DecodedData: "2b3c4d5e-6f7a-4890-b123-4c5d6e7f8a99"},
					AdditionalMessages: []models.GrpcLengthPrefixedMessage{
						{DecodedData: "second_stream_msg"},
					},
				},
			},
		},
		{
			Name: "http-worker-send-stream-grpc", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(6 * time.Second),
				ResTimestampMock: t0.Add(6*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://worker.local/stream", Body: `{"id":"2b3c4d5e-6f7a-4890-b123-4c5d6e7f8a99"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		},
	}

	mm, _, cleanup := roundTripYAMLToDiskMocksAndManager(t, mocks)
	defer cleanup()
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })

	baseOpts := integrations.DynamicValOptions(mm, time.Time{})
	if baseOpts.IndexIncomplete {
		t.Fatal("real-store Point 2: expected complete origin index")
	}

	// POST-then-GET at T+1s -> VerdictAppMinted.
	optsCreate := baseOpts
	optsCreate.RecordedAt = t0.Add(1 * time.Second)
	if v, k, _ := dynamicval.MatchFieldValueVerdict("id", u1, u1Live, optsCreate); v != dynamicval.VerdictAppMinted || k != dynamicval.KindUUID {
		t.Fatalf("real-store POST-then-GET create got (%s, %s), want (app_minted, uuid)", v, k)
	}

	// Create-List-Use at T+11s -> VerdictUnclear.
	optsUse := baseOpts
	optsUse.RecordedAt = t0.Add(11 * time.Second)
	if v, k, _ := dynamicval.MatchFieldValueVerdict("order_id", u1, u1Live, optsUse); v != dynamicval.VerdictUnclear || k != dynamicval.KindNone {
		t.Fatalf("real-store Create-List-Use got (%s, %s), want (unclear, none)", v, k)
	}

	// GET-then-POST -> VerdictDifferent (FromOutside=true).
	optsGetThenPost := baseOpts
	optsGetThenPost.RecordedAt = t0.Add(10 * time.Second)
	if v, _, _ := dynamicval.MatchFieldValueVerdict("acct", u2, u2Live, optsGetThenPost); v != dynamicval.VerdictDifferent {
		t.Fatalf("real-store GET-then-POST got %s, want different", v)
	}

	// Real SSE stream overlap at T+5s -> VerdictUnclear.
	optsStream := baseOpts
	optsStream.RecordedAt = t0.Add(5 * time.Second)
	if v, k, _ := dynamicval.MatchFieldValueVerdict("event_id", uStream, u1Live, optsStream); v != dynamicval.VerdictUnclear || k != dynamicval.KindNone {
		t.Fatalf("real-store SSE stream overlap got (%s, %s), want (unclear, none)", v, k)
	}

	// Single-piece SQS ReceiveMessage / HTTP long poll open T+0s..T+30s ends AFTER
	// the worker's 3 sends at T+5s, T+6s, T+7s -> ALL 3 stay VerdictAppMinted!
	for i, sentID := range []string{
		"e7c2a65c-7d2f-4e5e-935b-6b0c3e4f8a55",
		"f8d3b76d-8e3a-4f6f-a46c-7c1d4f5a9b66",
		"09e4c87e-9f4b-4a7a-b57d-8d2e5a6b0c77",
	} {
		optsPoll := baseOpts
		optsPoll.RecordedAt = t0.Add(time.Duration(5+i) * time.Second)
		if v, k, reason := dynamicval.MatchFieldValueVerdict("MessageId", sentID, u1Live, optsPoll); v != dynamicval.VerdictAppMinted || k != dynamicval.KindUUID {
			t.Fatalf("real-store long-poll send %d got (%s, %s, %q), want (app_minted, uuid)", i+1, v, k, reason)
		}
	}

	// Unary gRPC pull (1 answer message) ends AFTER the send at T+6s -> VerdictAppMinted.
	optsUnaryGRPC := baseOpts
	optsUnaryGRPC.RecordedAt = t0.Add(6 * time.Second)
	if v, k, reason := dynamicval.MatchFieldValueVerdict("id", "1a2b3c4d-5e6f-4789-a012-3b4c5d6e7f88", u1Live, optsUnaryGRPC); v != dynamicval.VerdictAppMinted || k != dynamicval.KindUUID {
		t.Fatalf("real-store unary gRPC pull send got (%s, %s, %q), want (app_minted, uuid)", v, k, reason)
	}

	// Multi-message gRPC server stream overlaps T+6s -> VerdictUnclear.
	optsStreamGRPC := baseOpts
	optsStreamGRPC.RecordedAt = t0.Add(6 * time.Second)
	if v, k, reason := dynamicval.MatchFieldValueVerdict("id", "2b3c4d5e-6f7a-4890-b123-4c5d6e7f8a99", u1Live, optsStreamGRPC); v != dynamicval.VerdictUnclear || k != dynamicval.KindNone {
		t.Fatalf("real-store multi-message gRPC stream overlap got (%s, %s, %q), want (unclear, none)", v, k, reason)
	}
}

// TestOriginIndex_RealStore_Point3_UnreadableBodySkip_AndAWSChunked proves
// Point 3 through real YAML -> DiskMocks -> MockManager:
//   - aws-chunked S3 upload body survives YAML round-trip and is decoded cleanly
//   - single deflate HTTP body + gRPC BodySkipped leave out ONLY those bodies,
//     report them in opts.SkippedBodies, and keep healthy mocks indexed.
func TestOriginIndex_RealStore_Point3_UnreadableBodySkip_AndAWSChunked(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	s3ReqUUID := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c77"
	s3RespUUID := "b4f9d32f-8a3c-4f6b-9d2e-3e7f0b1c5d88"
	goodReqUUID := "c5a0e43a-7b2d-4e5c-a13f-4f8a1c2d6e99"
	goodAnsUUID := "d6b1f54b-6c1e-4d4d-b24a-5a9b2d3e7f99"
	liveFresh := "2f7c9a64-1e8b-4a35-9d12-6e4b8c0f3a75"

	part1 := `{"upload_id":"` + s3ReqUUID + `",`
	part2 := `"bucket":"assets"}`
	awsChunkedBody := fmt.Sprintf("%x;chunk-signature=deadbeef01\r\n%s\r\n%x;chunk-signature=deadbeef02\r\n%s\r\n0;chunk-signature=deadbeef03\r\n\r\n",
		len(part1), part1, len(part2), part2)

	mocks := []*models.Mock{
		{
			Name: "real-s3-aws-chunked", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(5 * time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method:        "PUT",
					URL:           "https://s3.us-east-1.amazonaws.com/assets/doc.json",
					Header:        map[string]string{"Content-Encoding": "aws-chunked"},
					Body:          awsChunkedBody,
					BodyUndecoded: true,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"etag_ref":"` + s3RespUUID + `"}`},
			},
		},
		{
			Name: "real-deflate-post", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(1 * time.Second),
				ResTimestampMock: t0.Add(1*time.Second + 5*time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method:        "POST",
					URL:           "https://collector.example.com/ingest",
					Header:        map[string]string{"Content-Encoding": "deflate"},
					Body:          "compressed-opaque-bytes",
					BodyUndecoded: true,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 202, Body: `{"accepted":true}`},
			},
		},
		{
			Name: "real-healthy-order", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(2 * time.Second),
				ResTimestampMock: t0.Add(2*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/orders", Body: `{"client_id":"` + goodReqUUID + `"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 201, Body: `{"server_id":"` + goodAnsUUID + `"}`},
			},
		},
	}

	mm, reloaded, cleanup := roundTripYAMLToDiskMocksAndManager(t, mocks)
	defer cleanup()
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })

	var deflateName string
	for _, mk := range reloaded {
		if mk.Spec.HTTPReq != nil && mk.Spec.HTTPReq.Header["Content-Encoding"] == "deflate" {
			deflateName = mk.Name
		}
	}
	if deflateName == "" {
		t.Fatal("real-store Point 3: reloaded deflate mock not found")
	}

	opts := integrations.DynamicValOptions(mm, t0.Add(2*time.Second))
	if opts.IndexIncomplete {
		t.Fatal("real-store Point 3: single deflate body must not mark IndexIncomplete=true")
	}
	if len(opts.SkippedBodies) != 1 || opts.SkippedBodies[0] != deflateName {
		t.Fatalf("real-store Point 3: expected SkippedBodies=[%s], got %v", deflateName, opts.SkippedBodies)
	}
	if !opts.IsKnownRecordedValue(s3ReqUUID) || opts.IsKnownValue(s3ReqUUID) {
		t.Fatalf("real-store Point 3: aws-chunked req UUID %s wrong classification: rec=%v out=%v",
			s3ReqUUID, opts.IsKnownRecordedValue(s3ReqUUID), opts.IsKnownValue(s3ReqUUID))
	}
	if !opts.IsKnownValue(s3RespUUID) || !opts.IsKnownValue(goodAnsUUID) {
		t.Fatalf("real-store Point 3: healthy response UUIDs lost: s3=%v good=%v",
			opts.IsKnownValue(s3RespUUID), opts.IsKnownValue(goodAnsUUID))
	}
	if v, k, _ := dynamicval.MatchFieldValueVerdict("client_id", goodReqUUID, liveFresh, opts); v != dynamicval.VerdictAppMinted || k != dynamicval.KindUUID {
		t.Fatalf("real-store Point 3: healthy app-minted UUID got (%s, %s), want (app_minted, uuid)", v, k)
	}
}

// TestOriginIndex_RealStore_Point6_MySQLBinary16Decode_MongoBinary_JWT_Base64JSON
// verifies real recorder -> YAML -> DiskMocks -> MockManager indexing for:
//   - MySQL BINARY(16) row built via real rowscols.DecodeBinaryRow (Go strings)
//   - COM_STMT_EXECUTE base64 16-byte parameter written to YAML (!!binary)
//     and read back via mockdb -> DiskMocks -> MockManager
//   - Mongo $binary subtype 04 & subtype 03
//   - Inbound JWT & base64 JSON
//   - Swapping buyer_id -> seller_id in an HTTP call is refused (VerdictDifferent).
func TestOriginIndex_RealStore_Point6_MySQLBinary16Decode_MongoBinary_JWT_Base64JSON(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	uuidBuyer := "11223344-5566-4777-8888-99aabbccddee"
	uuidSeller := "22334455-6677-4888-9999-aabbccddeeff"
	uuidExecParam := "31323334-3536-4738-9a3b-3c3d3e3f4041"
	uuidMongo04 := "44556677-8899-4aaa-bbbb-ccddeeff0011"
	uuidMongo03CS := "55667788-99aa-4bbb-8ccc-ddeeff001122"
	uuidJWTSub := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c11"
	uuidPubSub := "b4f9d32f-8a3c-4f6b-9d2e-3e7f0b1c5d22"

	buyerBytes := []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x47, 0x77, 0x88, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}
	sellerBytes := []byte{0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x48, 0x88, 0x99, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	execParamBytes := []byte{0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x47, 0x38, 0x9a, 0x3b, 0x3c, 0x3d, 0x3e, 0x3f, 0x40, 0x41}

	cols := []*mysql.ColumnDefinition41{
		{Name: "buyer_id", Type: byte(mysql.FieldTypeString), Flags: mysql.BINARY_FLAG, CharacterSet: 63, ColumnLength: 16},
		{Name: "seller_id", Type: byte(mysql.FieldTypeString), Flags: mysql.BINARY_FLAG, CharacterSet: 63, ColumnLength: 16},
	}
	rowBody := make([]byte, 0, 1+1+2*17)
	rowBody = append(rowBody, 0x00, 0x00)
	rowBody = append(rowBody, 16)
	rowBody = append(rowBody, buyerBytes...)
	rowBody = append(rowBody, 16)
	rowBody = append(rowBody, sellerBytes...)
	rawRow := make([]byte, 4, 4+len(rowBody))
	rawRow[0] = byte(len(rowBody))
	rawRow[1] = byte(len(rowBody) >> 8)
	rawRow[2] = byte(len(rowBody) >> 16)
	rawRow[3] = 1
	rawRow = append(rawRow, rowBody...)

	binRow, _, err := rowscols.DecodeBinaryRow(context.Background(), zap.NewNop(), rawRow, cols)
	if err != nil {
		t.Fatalf("DecodeBinaryRow: %v", err)
	}
	if _, ok := binRow.Values[0].Value.(string); !ok {
		t.Fatalf("DecodeBinaryRow expected Go string, got %T", binRow.Values[0].Value)
	}

	mongo04B64 := base64.StdEncoding.EncodeToString([]byte{0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0x4a, 0xaa, 0xbb, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00, 0x11})
	mongo03CSB64 := base64.StdEncoding.EncodeToString([]byte{0x88, 0x77, 0x66, 0x55, 0xaa, 0x99, 0xbb, 0x4b, 0x8c, 0xcc, 0xdd, 0xee, 0xff, 0x00, 0x11, 0x22})

	jwtHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	jwtPay := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + uuidJWTSub + `"}`))
	pubsubB64 := base64.StdEncoding.EncodeToString([]byte(`{"order_id":"` + uuidPubSub + `"}`))

	mocks := []*models.Mock{
		{
			Name: "real-mysql-binary16", Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(5 * time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
						Message: &mysql.StmtExecutePacket{
							Status:            mysql.COM_STMT_EXECUTE,
							StatementID:       1,
							ParameterCount:    1,
							NewParamsBindFlag: 1,
							Parameters: []mysql.Parameter{{
								Type:  uint16(mysql.FieldTypeString),
								Value: base64.StdEncoding.EncodeToString(execParamBytes),
							}},
						},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: string(mysql.Binary)},
						Message: &mysql.BinaryProtocolResultSet{
							ColumnCount: 2,
							Columns:     cols,
							Rows:        []*mysql.BinaryRow{binRow},
							FinalResponse: &mysql.GenericResponse{
								Data: []byte{0x05, 0x00, 0x00, 0x05, 0xfe, 0x00, 0x00, 0x02, 0x00},
								Type: "EOF",
							},
						},
					},
				}},
			},
		},
		{
			Name: "real-mongo-binary-uuid", Kind: models.Mongo,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(1 * time.Second),
				ResTimestampMock: t0.Add(1*time.Second + 5*time.Millisecond),
				MongoRequests: []models.MongoRequest{{
					Header:  &models.MongoHeader{Opcode: 2013},
					Message: &models.MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"find":"wallets","$db":"app"} }`}},
				}},
				MongoResponses: []models.MongoResponse{{
					Header: &models.MongoHeader{Opcode: 2013},
					Message: &models.MongoOpMessage{
						Sections: []string{
							`{ SectionSingle msg: {"cursor":{"firstBatch":[{"id4":{"$binary":{"base64":"` + mongo04B64 + `","subType":"04"}}},{"id3":{"$binary":{"base64":"` + mongo03CSB64 + `","subType":"03"}}}]},"ok":1} }`,
						},
					},
				}},
			},
		},
		{
			Name: "real-http-jwt-and-base64json", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(2 * time.Second),
				ResTimestampMock: t0.Add(2*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/auth"},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       `{"token":"` + jwtHdr + `.` + jwtPay + `.sig123456","push":"` + pubsubB64 + `"}`,
				},
			},
		},
	}

	mm, _, cleanup := roundTripYAMLToDiskMocksAndManager(t, mocks)
	defer cleanup()
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })

	opts := integrations.DynamicValOptions(mm, t0.Add(5*time.Second))
	if opts.IndexIncomplete {
		t.Fatal("real-store Point 6: expected complete origin index")
	}
	for _, item := range []struct{ label, val string }{
		{"MySQL BINARY(16) buyer_id after YAML round-trip", uuidBuyer},
		{"MySQL BINARY(16) seller_id after YAML round-trip", uuidSeller},
		{"Mongo $binary subtype 04 after YAML round-trip", uuidMongo04},
		{"Mongo $binary subtype 03 C# after YAML round-trip", uuidMongo03CS},
		{"JWT sub after YAML round-trip", uuidJWTSub},
		{"Base64 JSON order_id after YAML round-trip", uuidPubSub},
	} {
		if !opts.IsKnownValue(item.val) {
			t.Fatalf("real-store Point 6: %s (%s) missed in FromOutside", item.label, item.val)
		}
	}
	if !opts.IsKnownRecordedValue(uuidExecParam) {
		t.Fatalf("real-store Point 6: MySQL EXECUTE base64 param (%s) missed in InRecordedSet", uuidExecParam)
	}

	// Swapping MySQL BINARY(16) buyer_id -> seller_id in an HTTP call must
	// return VerdictDifferent (refused).
	if v, k, _ := dynamicval.MatchFieldValueVerdict("buyer_id", uuidBuyer, uuidSeller, opts); v != dynamicval.VerdictDifferent || k != dynamicval.KindNone {
		t.Fatalf("real-store MySQL BINARY(16): swapping buyer_id -> seller_id got (%s, %s), want (different, none)", v, k)
	}
	if _, ok := dynamicval.MatchValue(uuidBuyer, uuidSeller, opts); ok {
		t.Fatal("real-store MySQL BINARY(16): MatchValue allowed swapping buyer_id -> seller_id")
	}

	// Swapping base64(16B buyer_id) -> base64(16B seller_id) (exact MySQL
	// COM_STMT_EXECUTE wire representation) and raw 16-byte string must ALSO
	// return VerdictDifferent.
	buyerB64 := base64.StdEncoding.EncodeToString(buyerBytes)
	sellerB64 := base64.StdEncoding.EncodeToString(sellerBytes)
	if v, k, _ := dynamicval.MatchFieldValueVerdict("param_0", buyerB64, sellerB64, opts); v != dynamicval.VerdictDifferent || k != dynamicval.KindNone {
		t.Fatalf("real-store MySQL EXECUTE base64 buyer->seller got (%s, %s), want (different, none)", v, k)
	}
	if v, k, _ := dynamicval.MatchFieldValueVerdict("param_0", string(buyerBytes), string(sellerBytes), opts); v != dynamicval.VerdictDifferent || k != dynamicval.KindNone {
		t.Fatalf("real-store MySQL raw 16B buyer->seller got (%s, %s), want (different, none)", v, k)
	}
}

// TestOriginIndex_RealStore_FilledIndex_SixCasesUnnamedJWTAndPercent40 verifies
// through the REAL mockdb YAML -> DiskMocks -> MockManager pipeline (with an
// index that ALSO holds the recorded outgoing requests themselves) that all
// unrecognized-value cases, an unnamed-field JWT with unchanged claims, and a
// repeated %40 mail link return VerdictUnclear, while swapping a KNOWN embedded
// value returns VerdictDifferent.
func TestOriginIndex_RealStore_FilledIndex_SixCasesUnnamedJWTAndPercent40(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)

	makeJWT := func(payJSON, sig string) string {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
		p := base64.RawURLEncoding.EncodeToString([]byte(payJSON))
		return h + "." + p + "." + sig
	}
	sig1 := "aBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789abcdef0"
	sig2 := "zYxWvUtSrQpOnMlKjIhGfEdCbA9876543210fedcba1"
	uSubKnown := "2d8f4b1a-7c3e-4a91-8f2b-5e1c9a0d3b44"
	uOtherKnown := "7f1c9e3d-4a82-4b65-9c1d-8a3f2e7b6c99"
	uFresh1 := "3a7c9e1b-5d2f-4a88-9c1e-6f2a8b4d0e11"
	uFresh2 := "8b4d0e2c-6e3a-4b99-a2d3-7a3b9c5e1f22"

	pad := strings.Repeat("<p>Acme account notification.</p>\n", 500)
	recMail := "<html><body>" + pad +
		`<a href="https://app.acme.test/reset/rst_9fK2mP7xQ1?email=alice%40example.com">Reset</a>` +
		`<a href="https://app.acme.test/reset/rst_9fK2mP7xQ1?email=alice%40example.com">Again</a></body></html>`
	liveMail := "<html><body>" + pad +
		`<a href="https://app.acme.test/reset/rst_3nV8wL4cZ9?email=alice%40example.com">Reset</a>` +
		`<a href="https://app.acme.test/reset/rst_3nV8wL4cZ9?email=alice%40example.com">Again</a></body></html>`
	liveMailSwapped := "<html><body>" + pad +
		`<a href="https://app.acme.test/reset/rst_3nV8wL4cZ9?email=bob%40example.com">Reset</a>` +
		`<a href="https://app.acme.test/reset/rst_3nV8wL4cZ9?email=bob%40example.com">Again</a></body></html>`

	recNanoID := "V1StGXR8_Z5jdHi6B-myT"
	liveNanoID := "aB3dEfGhIjKlMnOpQrStU"

	recJSONText := `{"tenant":"acme","event":"order.created","order_id":"ord_9fK2mP7x"}`
	liveJSONText := `{"tenant":"acme","event":"order.created","order_id":"ord_3nV8wL4c"}`
	liveJSONTextSwapped := `{"tenant":"globex","event":"order.created","order_id":"ord_3nV8wL4c"}`

	recOrdPrefixed := "ORD-1766554800123"
	liveOrdPrefixed := "ORD-1766641200987"
	recShortCode := "K7X9P2"
	liveShortCode := "M4R8Q1"

	recB64 := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"` + uFresh1 + `","tenant":"acme"}`))
	liveB64 := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"` + uFresh2 + `","tenant":"acme"}`))
	liveB64Swapped := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"` + uFresh2 + `","tenant":"globex"}`))

	recJWTNewSub := makeJWT(`{"sub":"`+uFresh1+`","tenant":"acme","iat":1735000000,"exp":1735003600}`, sig1)
	liveJWTNewSub := makeJWT(`{"sub":"`+uFresh2+`","tenant":"acme","iat":1735000100,"exp":1735003700}`, sig2)

	recJWT := makeJWT(`{"sub":"`+uSubKnown+`","tenant":"acme","iat":1735000000,"exp":1735003600}`, sig1)
	liveJWT := makeJWT(`{"sub":"`+uSubKnown+`","tenant":"acme","iat":1735000100,"exp":1735003700}`, sig2)
	liveJWTSwapped := makeJWT(`{"sub":"`+uOtherKnown+`","tenant":"acme","iat":1735000100,"exp":1735003700}`, sig2)

	mm, _, cleanup := roundTripYAMLToDiskMocksAndManager(t, []*models.Mock{
		{
			Name: "ans-user-profile", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(5 * time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://users.svc/profile"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"tenant":"acme","email":"alice@example.com","sub":"` + uSubKnown + `","other":"` + uOtherKnown + `"}`},
			},
		},
		{
			Name: "req-mail-pubsub-jwt", Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(1 * time.Second),
				ResTimestampMock: t0.Add(1*time.Second + 5*time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: "POST",
					URL:    "http://mail.svc/dispatch",
					Header: map[string]string{
						"X-Nano-Id":    recNanoID,
						"X-Order-Ref":  recOrdPrefixed,
						"X-Invite":     recShortCode,
						"X-Json-Text":  recJSONText,
						"X-Event-Data": recB64,
						"X-New-Token":  recJWTNewSub,
						"X-Session":    recJWT,
					},
					Body: recMail,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		},
	})
	defer cleanup()
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })

	opts := integrations.DynamicValOptions(mm, t0.Add(1*time.Second))
	if opts.IndexIncomplete {
		t.Fatal("real-store filled index unexpectedly incomplete")
	}

	for _, tc := range []struct {
		name, field, rec, live string
	}{
		{"1_nanoid_21", "id", recNanoID, liveNanoID},
		{"2_mail_html_over_16kib_repeated_percent40", "html", recMail, liveMail},
		{"3_nested_json_text", "payload", recJSONText, liveJSONText},
		{"4_ord_epoch_ms", "order_ref", recOrdPrefixed, liveOrdPrefixed},
		{"5_short_invite_code", "invite_code", recShortCode, liveShortCode},
		{"6a_base64_json", "data", recB64, liveB64},
		{"6b_jwt_new_sub", "token", recJWTNewSub, liveJWTNewSub},
		{"unnamed_jwt_unchanged_known_sub", "", recJWT, liveJWT},
	} {
		if v, _, reason := dynamicval.MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts); v != dynamicval.VerdictUnclear {
			t.Fatalf("real-store filled index %s got %s (%q), want unclear", tc.name, v, reason)
		}
	}

	if v, _, _ := dynamicval.MatchFieldValueVerdict("html", recMail, liveMailSwapped, opts); v != dynamicval.VerdictDifferent {
		t.Fatalf("real-store mail HTML with swapped %%40 email got %s, want different", v)
	}
	if v, _, _ := dynamicval.MatchFieldValueVerdict("payload", recJSONText, liveJSONTextSwapped, opts); v != dynamicval.VerdictDifferent {
		t.Fatalf("real-store nested JSON text with swapped tenant got %s, want different", v)
	}
	if v, _, _ := dynamicval.MatchFieldValueVerdict("data", recB64, liveB64Swapped, opts); v != dynamicval.VerdictDifferent {
		t.Fatalf("real-store base64 JSON with swapped tenant got %s, want different", v)
	}
	if v, _, _ := dynamicval.MatchFieldValueVerdict("", recJWT, liveJWTSwapped, opts); v != dynamicval.VerdictDifferent {
		t.Fatalf("real-store unnamed JWT with swapped known sub got %s, want different", v)
	}
}
