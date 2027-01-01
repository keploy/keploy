package proxy

import (
	"bytes"
	"fmt"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func perTestMockAt(name string, reqUnixSec int64) *models.Mock {
	req := time.Unix(reqUnixSec, 0).UTC()
	m := &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: req,
			ResTimestampMock: req.Add(time.Millisecond),
		},
	}
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	return m
}

func names(ms []*models.Mock) map[string]struct{} {
	s := make(map[string]struct{}, len(ms))
	for _, m := range ms {
		s[m.Name] = struct{}{}
	}
	return s
}

func TestEligibleForDisk(t *testing.T) {
	valid := perTestMockAt("m1", 100)
	if !EligibleForDisk(valid) {
		t.Fatalf("valid per-test mock should be disk-eligible")
	}

	session := perTestMockAt("m2", 100)
	session.TestModeInfo.Lifetime = models.LifetimeSession
	if EligibleForDisk(session) {
		t.Fatalf("session-lifetime mock must NOT go to disk (reused across the whole session)")
	}

	missing := perTestMockAt("m3", 100)
	missing.Spec.ReqTimestampMock = time.Time{}
	if EligibleForDisk(missing) {
		t.Fatalf("missing-timestamp mock must NOT go to disk (filter routes it without a window check)")
	}

	inverted := perTestMockAt("m4", 100)
	inverted.Spec.ResTimestampMock = inverted.Spec.ReqTimestampMock.Add(-time.Second)
	if EligibleForDisk(inverted) {
		t.Fatalf("res-before-req mock must NOT go to disk (filter drops it)")
	}

	if EligibleForDisk(nil) {
		t.Fatalf("nil mock must not be disk-eligible")
	}
}

func newDiskWith(t *testing.T, ms ...*models.Mock) *DiskMocks {
	t.Helper()
	return newStoreWith(t, residentBudgetBytes, ms...)
}

// newStoreWith is newDiskWith over a store keeping up to budget bytes of
// records in memory; 0 writes every record to its file.
func newStoreWith(t *testing.T, budget int64, ms ...*models.Mock) *DiskMocks {
	t.Helper()
	s, err := newDiskMocks(zap.NewNop(), budget)
	if err != nil {
		t.Fatalf("newDiskMocks: %v", err)
	}
	for _, m := range ms {
		if err := s.Add(m); err != nil {
			t.Fatalf("Add(%s): %v", m.Name, err)
		}
	}
	s.Finalize()
	return s
}

func TestLoadWindow_InclusiveBounds(t *testing.T) {
	// mocks at t=10,20,30,40,50
	s := newDiskWith(t,
		perTestMockAt("m10", 10), perTestMockAt("m20", 20),
		perTestMockAt("m30", 30), perTestMockAt("m40", 40),
		perTestMockAt("m50", 50),
	)
	defer s.Close()

	// window [20,40] must return exactly m20,m30,m40 (inclusive both ends).
	got, err := s.LoadWindow(time.Unix(20, 0).UTC(), time.Unix(40, 0).UTC())
	if err != nil {
		t.Fatalf("LoadWindow: %v", err)
	}
	want := map[string]struct{}{"m20": {}, "m30": {}, "m40": {}}
	gotN := names(got)
	if len(gotN) != len(want) {
		t.Fatalf("window [20,40]: got %v, want %v", gotN, want)
	}
	for n := range want {
		if _, ok := gotN[n]; !ok {
			t.Fatalf("window [20,40]: missing %s (got %v)", n, gotN)
		}
	}
	// decoded payloads must round-trip the request timestamp.
	for _, m := range got {
		if m.Spec.ReqTimestampMock.IsZero() {
			t.Fatalf("decoded mock %s lost its request timestamp", m.Name)
		}
	}
}

func TestLoadWindow_EmptyAndEdges(t *testing.T) {
	s := newDiskWith(t, perTestMockAt("m10", 10), perTestMockAt("m50", 50))
	defer s.Close()

	// gap window [20,40] -> nothing
	got, err := s.LoadWindow(time.Unix(20, 0).UTC(), time.Unix(40, 0).UTC())
	if err != nil {
		t.Fatalf("LoadWindow gap: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("gap window should be empty, got %v", names(got))
	}
	// single-point window [10,10] -> exactly m10
	got, _ = s.LoadWindow(time.Unix(10, 0).UTC(), time.Unix(10, 0).UTC())
	if len(got) != 1 || got[0].Name != "m10" {
		t.Fatalf("point window [10,10] should be {m10}, got %v", names(got))
	}
}

func TestLoadBefore_StartupBand(t *testing.T) {
	s := newDiskWith(t,
		perTestMockAt("m10", 10), perTestMockAt("m20", 20), perTestMockAt("m30", 30),
	)
	defer s.Close()

	// startup band: req < 25 -> m10, m20 (strictly before)
	got, err := s.LoadBefore(time.Unix(25, 0).UTC())
	if err != nil {
		t.Fatalf("LoadBefore: %v", err)
	}
	gotN := names(got)
	if len(gotN) != 2 || func() bool { _, a := gotN["m10"]; _, b := gotN["m20"]; return !a || !b }() {
		t.Fatalf("LoadBefore(25) should be {m10,m20}, got %v", gotN)
	}
	// exact boundary is exclusive: LoadBefore(20) excludes m20
	got, _ = s.LoadBefore(time.Unix(20, 0).UTC())
	if _, has := names(got)["m20"]; has {
		t.Fatalf("LoadBefore(20) must exclude m20 (strictly before)")
	}
}

// The recordings before an instant, and at its own (a fixture's whole
// second may have made one before it: the learn step reads it as an earlier
// place), are visited by request time, wherever a mock is placed (one placed
// at its answer past the instant was recorded before it), in recorded order,
// until the visitor stops.
func TestRangeRecordedBefore_ByRequestTime(t *testing.T) {
	defer models.RegisterAnswerPlaced(models.HTTP, func(m *models.Mock) bool { return m.Name == "m15-answered-late" })()
	late := perTestMockAt("m15-answered-late", 15)
	late.Spec.ResTimestampMock = time.Unix(40, 0).UTC()
	late.TestModeInfo.LifetimeDerived = true
	if !models.PlaceOf(late).Equal(time.Unix(40, 0).UTC()) {
		t.Fatal("precondition: the late answer places the mock at 40")
	}
	s := newDiskWith(t, perTestMockAt("m10", 10), late, perTestMockAt("m20", 20), perTestMockAt("m30", 30))
	defer s.Close()
	var order []string
	if err := s.RangeRecordedBefore(time.Unix(25, 0).UTC(), func(m *models.Mock) bool { order = append(order, m.Name); return true }); err != nil {
		t.Fatal(err)
	}
	if strings.Join(order, ",") != "m10,m15-answered-late,m20" {
		t.Fatalf("recorded before 25: %v; want m10, m15-answered-late, m20, in recorded order", order)
	}
	order = nil
	_ = s.RangeRecordedBefore(time.Unix(20, 0).UTC(), func(m *models.Mock) bool { order = append(order, m.Name); return true })
	if strings.Join(order, ",") != "m10,m15-answered-late,m20" {
		t.Fatalf("recorded before 20: %v; want m10, m15-answered-late and m20, the one recorded at the instant itself too", order)
	}
	order = nil
	_ = s.RangeRecordedBefore(time.Unix(25, 0).UTC(), func(m *models.Mock) bool { order = append(order, m.Name); return false })
	if len(order) != 1 {
		t.Fatalf("a visitor that stops saw %v", order)
	}
}

// The on-disk recordings before an instant are decoded one at a time and
// kept by no one: visiting a set many times larger than one mock holds
// about one mock's worth of heap at a time, never the set.
func TestRangeRecordedBefore_HoldsOneMockAtATime(t *testing.T) {
	const n, size = 48, 1 << 20
	var ms []*models.Mock
	for i := 0; i < n; i++ {
		m := perTestMockAt(fmt.Sprintf("big-%02d", i), int64(100+i))
		m.Spec.HTTPReq = &models.HTTPReq{Method: "POST", URL: "http://h/big", Body: strings.Repeat(string(rune('a'+i%26)), size)}
		ms = append(ms, m)
	}
	s := newDiskWith(t, ms...)
	defer s.Close()
	ms = nil
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak uint64
	seen := 0
	if err := s.RangeRecordedBefore(time.Unix(1000, 0).UTC(), func(m *models.Mock) bool {
		seen++
		runtime.GC()
		var st runtime.MemStats
		runtime.ReadMemStats(&st)
		if st.HeapAlloc > base.HeapAlloc && st.HeapAlloc-base.HeapAlloc > peak {
			peak = st.HeapAlloc - base.HeapAlloc
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if seen != n {
		t.Fatalf("visited %d of %d", seen, n)
	}
	if peak > 8*size {
		t.Fatalf("the heap grew %d bytes while visiting %d mocks of %d bytes: the visit holds more than a mock at a time", peak, n, size)
	}
}

// A recording that cannot be read back is an error, not one skipped: the
// learn step reads what it holds as an earlier place, and refuses the call
// when it cannot.
func TestRangeRecordedBefore_TellsAFailedRead(t *testing.T) {
	s := newStoreWith(t, 0, perTestMockAt("m10", 10), perTestMockAt("m20", 20))
	defer s.Close()
	if err := s.f.Truncate(0); err != nil {
		t.Fatal(err)
	}
	seen := 0
	err := s.RangeRecordedBefore(time.Unix(1000, 0).UTC(), func(*models.Mock) bool { seen++; return true })
	if err == nil {
		t.Fatalf("visited %d mocks of a store that cannot read them, and said nothing", seen)
	}
}

func TestStreamRecorded_OrderBypassKeeperAndErrors(t *testing.T) {
	s := newDiskWith(t, perTestMockAt("m30", 30), perTestMockAt("m10-a", 10), perTestMockAt("m10-b", 10), perTestMockAt("m20", 20))
	t.Cleanup(func() { _ = s.Close() })

	keeperCalls := 0
	s.SetRecordingKeeper(func(_ string, _ int64, decode func() (*models.Mock, error)) (*models.Mock, error) {
		keeperCalls++
		return decode()
	})

	var order []string
	if err := s.StreamRecorded(func(m *models.Mock) bool {
		order = append(order, m.Name)
		return true
	}); err != nil {
		t.Fatalf("StreamRecorded: %v", err)
	}
	if got, want := strings.Join(order, ","), "m10-a,m10-b,m20,m30"; got != want {
		t.Fatalf("StreamRecorded order = %q; want %q", got, want)
	}
	if keeperCalls != 0 {
		t.Fatalf("StreamRecorded invoked RecordingKeeper %d times; want 0", keeperCalls)
	}
	if got := s.RecordedReads(); got != 4 {
		t.Fatalf("RecordedReads = %d; want 4", got)
	}

	// Early stop terminates immediately without decoding remaining entries.
	order = nil
	if err := s.StreamRecorded(func(m *models.Mock) bool {
		order = append(order, m.Name)
		return len(order) < 2
	}); err != nil {
		t.Fatalf("StreamRecorded early stop: %v", err)
	}
	if got, want := strings.Join(order, ","), "m10-a,m10-b"; got != want {
		t.Fatalf("StreamRecorded early stop = %q; want %q", got, want)
	}
	if got := s.RecordedReads(); got != 6 {
		t.Fatalf("RecordedReads after early stop = %d; want 6", got)
	}

	// Closed store returns error.
	_ = s.Close()
	if err := s.StreamRecorded(func(*models.Mock) bool { return true }); err == nil {
		t.Fatal("StreamRecorded on closed store returned nil error")
	}
}

func TestLoadByNames_And_All(t *testing.T) {
	s := newDiskWith(t,
		perTestMockAt("m10", 10), perTestMockAt("m20", 20), perTestMockAt("m30", 30),
	)
	defer s.Close()

	got, err := s.LoadByNames([]string{"m10", "m30", "does-not-exist"})
	if err != nil {
		t.Fatalf("LoadByNames: %v", err)
	}
	gotN := names(got)
	if len(gotN) != 2 {
		t.Fatalf("LoadByNames should return the 2 present names, got %v", gotN)
	}
	if _, ok := gotN["m10"]; !ok {
		t.Fatalf("LoadByNames missing m10")
	}

	all, err := s.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("LoadAll should return all 3, got %d", len(all))
	}
}

func TestEarliestReqTs(t *testing.T) {
	s := newDiskWith(t, perTestMockAt("m30", 30), perTestMockAt("m10", 10), perTestMockAt("m20", 20))
	defer s.Close()
	if got := s.EarliestReqTs(); got.Unix() != 10 {
		t.Fatalf("EarliestReqTs should be t=10, got %v", got.Unix())
	}
}

// bigMockAt builds a per-test HTTP mock at req time with a DISTINCT body of
// bodyBytes (fresh allocation, not a shared string) so that, if the store were
// to retain mocks in RAM, the resident footprint would visibly track the pool.
func bigMockAt(name string, req time.Time, bodyBytes int) *models.Mock {
	body := string(bytes.Repeat([]byte{byte('a' + len(name)%26)}, bodyBytes))
	return &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: req,
			ResTimestampMock: req.Add(time.Millisecond),
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
		},
	}
}

func heapInUse() uint64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapInuse
}

// TestDiskMocks_ResidentBounded is the memory-behavior proof: a large pool of
// distinct big mocks lands on DISK (exact byte count) and does NOT stay resident
// (heap stays far below the pool), and loading one small window reconstructs
// exactly that window's mocks — with their bodies intact — without materializing
// the whole pool. This is the O(config + window) bound the fix exists to deliver.
func TestDiskMocks_ResidentBounded(t *testing.T) {
	const (
		n         = 400
		bodyBytes = 32 * 1024 // 32 KiB each
	)
	poolBytes := int64(n) * bodyBytes // ~12.8 MiB of distinct body payload
	base := time.Unix(1_700_000_000, 0).UTC()

	baseline := heapInUse()

	// A store with no memory budget: every record goes to its file, the tier
	// this proof is of (TestStoreKeepsRecordsInMemoryUpToItsBudget is the
	// budget's).
	d, err := newDiskMocks(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("newDiskMocks: %v", err)
	}
	defer d.Close()

	for i := 0; i < n; i++ {
		m := bigMockAt(fmt.Sprintf("m%04d", i), base.Add(time.Duration(i)*time.Second), bodyBytes)
		if err := d.Add(m); err != nil {
			t.Fatalf("Add %d: %v", i, err)
		}
		// m goes out of scope here — the store must NOT retain it.
	}
	d.Finalize()

	// 1) Every body is on disk (exact-ish — gob framing adds a little overhead).
	if db := d.DiskBytes(); db < poolBytes {
		t.Fatalf("expected >= %d bytes on disk, got %d (bodies must be written, not held)", poolBytes, db)
	}
	if got := d.Len(); got != n {
		t.Fatalf("Len = %d, want %d", got, n)
	}

	// 2) After ingest, resident heap holds only the index (~n small entries),
	//    NOT the ~12.8 MiB of bodies. Generous margin vs. the pool.
	residentAfterIngest := int64(heapInUse()) - int64(baseline)
	if residentAfterIngest > poolBytes/8 {
		t.Fatalf("resident after ingest grew by %d B; must be << pool %d B (bodies belong on disk, only the index resident)",
			residentAfterIngest, poolBytes)
	}

	// 3) Load ONE small window (5 consecutive seconds -> 5 mocks). Bodies are
	//    ELIDED from the window (response-spill): matching never reads them, so
	//    LoadWindow returns matchers only. Resident stays far below the pool
	//    even with the window held live.
	win, err := d.LoadWindow(base.Add(10*time.Second), base.Add(14*time.Second))
	if err != nil {
		t.Fatalf("LoadWindow: %v", err)
	}
	if len(win) != 5 {
		t.Fatalf("window [10s,14s] should hold 5 mocks, got %d", len(win))
	}
	for _, m := range win {
		if m.Spec.HTTPResp != nil {
			t.Fatalf("mock %s carried its body into the window; response must be elided until serve", m.Name)
		}
		if !m.HasSpilledResponse() {
			t.Fatalf("mock %s should carry a lazy response hydrator", m.Name)
		}
		// The store counts the bytes it keeps the mock in, its parked body
		// with them, before the body is read back (the learn step's
		// readers reserve by them).
		if m.StoredSize() < int64(bodyBytes) {
			t.Fatalf("mock %s is counted as %d bytes in the store: want its record and its parked %d-byte body", m.Name, m.StoredSize(), bodyBytes)
		}
	}
	residentWithWindow := int64(heapInUse()) - int64(baseline)
	runtime.KeepAlive(win)
	runtime.KeepAlive(d)
	if residentWithWindow > poolBytes/2 {
		t.Fatalf("resident with a 5-mock window held is %d B; must be far below the whole pool %d B",
			residentWithWindow, poolBytes)
	}

	// 4) Hydrate on demand (serve time) reconstructs each body exactly.
	for _, m := range win {
		if err := m.HydrateResponse(); err != nil {
			t.Fatalf("HydrateResponse(%s): %v", m.Name, err)
		}
		if m.Spec.HTTPResp == nil || len(m.Spec.HTTPResp.Body) != bodyBytes {
			t.Fatalf("hydrated mock %s lost its %d-byte body", m.Name, bodyBytes)
		}
	}
	t.Logf("pool=%d B  residentAfterIngest=%d B  residentWithWindow(bodies elided)=%d B (window=%d mocks)",
		poolBytes, residentAfterIngest, residentWithWindow, len(win))
}

// TestLoadWindow_FanOutElidesBodies is the regression test for the auto-replay
// transient spike. A fan-out test (e.g. /loadall firing N concurrent downstream
// calls) records N per-test mocks with near-identical request timestamps, so one
// test's window spans ALL N mocks. Before response-spill, LoadWindow decoded
// whole mocks — INCLUDING their bodies — for the entire window, materialising
// ~N*bodyBytes resident even though matching never reads responses. This test
// asserts that a 150 x 1 MB fan-out window now materialises only matchers
// (resident far below the pool) and that each body still hydrates on demand at
// serve time — the transient the fix removes.
func TestLoadWindow_FanOutElidesBodies(t *testing.T) {
	const (
		n         = 150
		bodyBytes = 1024 * 1024 // 1 MiB each — mirrors bigmock2's 1 MB docs
	)
	poolBytes := int64(n) * bodyBytes // ~150 MiB
	base := time.Unix(1_700_000_000, 0).UTC()

	baseline := heapInUse()
	// No memory budget: the bodies go to the file, and the proof is that the
	// window does not bring them back.
	d, err := newDiskMocks(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("newDiskMocks: %v", err)
	}
	defer d.Close()

	// Fan-out: all N mocks land within a 1 ms window (concurrent downstream calls).
	for i := 0; i < n; i++ {
		m := bigMockAt(fmt.Sprintf("cfg%04d", i), base.Add(time.Duration(i)*time.Microsecond), bodyBytes)
		if err := d.Add(m); err != nil {
			t.Fatalf("Add %d: %v", i, err)
		}
	}
	d.Finalize()

	// The fan-out test's window covers all N mocks.
	win, err := d.LoadWindow(base, base.Add(time.Second))
	if err != nil {
		t.Fatalf("LoadWindow: %v", err)
	}
	if len(win) != n {
		t.Fatalf("fan-out window should hold all %d mocks, got %d", n, len(win))
	}
	residentWithWindow := int64(heapInUse()) - int64(baseline)
	runtime.KeepAlive(win)
	runtime.KeepAlive(d)

	// The whole fan-out window must NOT materialise its bodies: resident stays
	// far below the pool (was ~poolBytes before the fix). Generous 1/8 margin.
	if residentWithWindow > poolBytes/8 {
		t.Fatalf("fan-out window materialised %d B resident; bodies must be elided, expected << pool %d B",
			residentWithWindow, poolBytes)
	}
	// Every body still hydrates on demand.
	for _, m := range win {
		if m.Spec.HTTPResp != nil {
			t.Fatalf("mock %s carried its body into the fan-out window", m.Name)
		}
		if err := m.HydrateResponse(); err != nil {
			t.Fatalf("HydrateResponse(%s): %v", m.Name, err)
		}
		if m.Spec.HTTPResp == nil || len(m.Spec.HTTPResp.Body) != bodyBytes {
			t.Fatalf("hydrated fan-out mock %s lost its %d-byte body", m.Name, bodyBytes)
		}
	}
	t.Logf("fan-out window: %d mocks, poolBytes=%d B, residentWithWindow(elided)=%d B",
		n, poolBytes, residentWithWindow)
}

func TestClose_FailsSubsequentOps(t *testing.T) {
	s := newDiskWith(t, perTestMockAt("m10", 10))
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close must be idempotent, got %v", err)
	}
	if _, err := s.LoadWindow(time.Unix(0, 0), time.Unix(100, 0)); err == nil {
		t.Fatalf("LoadWindow after Close must error, not silently mis-serve")
	}
}

// mongoAnswerMock is a per-test Mongo mock at second sec whose one response
// carries an OP_MSG section of sectionBytes.
func mongoAnswerMock(name string, sec int64, sectionBytes int) *models.Mock {
	m := perTestMockAt(name, sec)
	m.Kind = models.Mongo
	m.Spec.MongoRequests = []models.MongoRequest{{Header: &models.MongoHeader{Opcode: 2013}, Message: &models.MongoOpMessage{Sections: []string{`{ "SectionSingle msg": {"find":"orders"} }`}}}}
	m.Spec.MongoResponses = []models.MongoResponse{{Header: &models.MongoHeader{Opcode: 2013}, Message: &models.MongoOpMessage{Sections: []string{strings.Repeat("d", sectionBytes)}}}}
	return m
}

// TestSpilledResponsesCountsTheResponsesKeptApart: the agent's mock residency
// log reports SpilledResponses, and CI's strict mock-window replay of
// http-pokeapi requires it to be non-zero, so that phase fails, rather than
// passing without serving one, if the store stops keeping responses apart.
// An answer under responseSpillMinBytes stays with its mock, HTTP or Mongo.
func TestSpilledResponsesCountsTheResponsesKeptApart(t *testing.T) {
	base := time.Unix(1_700_000_000, 0).UTC()
	big := bigMockAt("big", base, responseSpillMinBytes)
	big.TestModeInfo.Lifetime = models.LifetimePerTest
	small := bigMockAt("small", base.Add(time.Second), responseSpillMinBytes-1)
	small.TestModeInfo.Lifetime = models.LifetimePerTest
	mongo := mongoAnswerMock("mongo", 1_700_000_002, responseSpillMinBytes)
	smallMongo := mongoAnswerMock("small-mongo", 1_700_000_004, 200)
	noResp := perTestMockAt("no-response", 1_700_000_003)

	for _, budget := range []int64{residentBudgetBytes, 0} {
		d := newStoreWith(t, budget, big, small, mongo, smallMongo, noResp)
		if got := d.Len(); got != 5 {
			t.Fatalf("budget %d: precondition: %d mocks stored, want 5", budget, got)
		}
		if got := d.SpilledResponses(); got != 2 {
			t.Fatalf("budget %d: SpilledResponses = %d, want 2 (the %d-byte HTTP body and the big Mongo answer)", budget, got, responseSpillMinBytes)
		}
		win, err := d.LoadWindow(base, base.Add(time.Minute))
		if err != nil {
			t.Fatalf("budget %d: LoadWindow: %v", budget, err)
		}
		if len(win) != 5 {
			t.Fatalf("budget %d: LoadWindow returned %d mocks, want all 5", budget, len(win))
		}
		for _, m := range win {
			elided := m.Spec.HTTPResp == nil && len(m.Spec.MongoResponses) == 0 && m.HasSpilledResponse()
			if want := m.Name == "big" || m.Name == "mongo"; elided != want {
				t.Fatalf("budget %d: mock %s: response kept apart = %v, want %v", budget, m.Name, elided, want)
			}
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// pgStatementMock is a per-test PostgreSQL query mock of the statement
// sqlHash, recorded at second sec.
func pgStatementMock(name, sqlHash string, sec int64) *models.Mock {
	at := time.Unix(sec, 0).UTC()
	return &models.Mock{
		Name: name,
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			PostgresV3: &models.PostgresV3Spec{
				Type:  models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{SQLAstHash: sqlHash},
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}
}

// The store keeps, for each statement its mocks record, the first one
// recorded, whatever order they were added in; a mock of no statement, or one
// the server answered with an error (no shape to describe the statement by),
// is in no catalog.
func TestLoadStatements_KeepsTheFirstRecordingOfEachStatement(t *testing.T) {
	s, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	refused := pgStatementMock("b-refused", "sha256:b", 5)
	refused.Spec.PostgresV3.Query.Response = &models.PostgresV3Response{Error: &models.PostgresV3Error{Severity: "ERROR", Code: "42P01"}}
	for _, m := range []*models.Mock{
		pgStatementMock("a-late", "sha256:a", 30),
		pgStatementMock("a-first", "sha256:a", 10),
		pgStatementMock("b", "sha256:b", 20),
		refused,
		perTestMockAt("http", 15),
	} {
		if err := s.Add(m); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.LoadStatements()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range got {
		names = append(names, m.Name)
	}
	if want := []string{"a-first", "b"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("catalog %v; want the first recording of each statement, in recorded order: %v", names, want)
	}
}

// LoadStaged returns, in recorded order, the stored mocks a
// models.StagingWithStartup need declares with request time in [from, to],
// both ends included, and none other. Mocks stored before the need was
// declared are not indexed: the store indexes a mock as it is added.
func TestLoadStaged_ReadsOnlyTheDeclaredMocksOfItsRangeInRecordedOrder(t *testing.T) {
	s, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	declared := func(name string, at int64) *models.Mock {
		m := perTestMockAt(name, at)
		m.Spec.Metadata = map[string]string{"push": "true"}
		return m
	}
	if err := s.Add(declared("before-need", 15)); err != nil {
		t.Fatal(err)
	}
	defer models.RegisterStagingNeed(models.HTTP, models.StagingNeed{
		Use:   models.StagingWithStartup,
		Match: func(m *models.Mock) bool { return m.Spec.Metadata["push"] == "true" },
	})()
	for _, m := range []*models.Mock{
		declared("late", 300), perTestMockAt("plain", 20), declared("at-from", 10),
		declared("before-from", 9), declared("at-to", 400), declared("after-to", 401),
	} {
		if err := s.Add(m); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.LoadStaged(time.Unix(10, 0), time.Unix(400, 0))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range got {
		out = append(out, m.Name)
	}
	if want := []string{"at-from", "late", "at-to"}; !reflect.DeepEqual(out, want) {
		t.Fatalf("LoadStaged read %v; want the declared mocks of [10s, 400s] in recorded order: %v", out, want)
	}
}

// RangeKeys visits the on-disk mocks of a kind indexed under any key asked
// (models.RequestKeys), once each, in recorded order, until the visit says
// stop: none of another key, another kind, or a mock whose parser declares
// none. It decodes only what the visit loads.
func TestRangeKeysVisitsTheKeysAskedInRecordedOrder(t *testing.T) {
	defer models.RegisterRequestKeys(models.HTTP, func(m *models.Mock) []string { return []string{m.Name[:4], "any"} })()
	mongo := perTestMockAt("dele-mongo", 15)
	mongo.Kind = models.Mongo
	s := newDiskWith(t, perTestMockAt("dele-30", 30), mongo, perTestMockAt("poll-20", 20), perTestMockAt("dele-10", 10), perTestMockAt("send-40", 40))
	defer s.Close()
	visit := func(kind models.Kind, keys []string, loadName string, stopAt string) (visited, loaded []string) {
		t.Helper()
		if err := s.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
			visited = append(visited, name)
			if name == loadName {
				m, err := load()
				if err != nil || m.Name != name {
					t.Fatalf("load of %s = %v, %v", name, m, err)
				}
				loaded = append(loaded, m.Name)
			}
			return name != stopAt
		}); err != nil {
			t.Fatalf("RangeKeys: %v", err)
		}
		return visited, loaded
	}
	if got, loaded := visit(models.HTTP, []string{"dele"}, "dele-30", ""); !reflect.DeepEqual(got, []string{"dele-10", "dele-30"}) || !reflect.DeepEqual(loaded, []string{"dele-30"}) {
		t.Fatalf("RangeKeys(HTTP, dele) visited %v and loaded %v; want dele-10, dele-30, and only dele-30 decoded", got, loaded)
	}
	if got, _ := visit(models.HTTP, []string{"send", "dele", "any"}, "", ""); !reflect.DeepEqual(got, []string{"dele-10", "poll-20", "dele-30", "send-40"}) {
		t.Fatalf("RangeKeys(HTTP, send, dele, any) visited %v; want each HTTP mock once, in recorded order", got)
	}
	if got, _ := visit(models.HTTP, []string{"any"}, "", "poll-20"); !reflect.DeepEqual(got, []string{"dele-10", "poll-20"}) {
		t.Fatalf("a visit that stopped at poll-20 went on: %v", got)
	}
	if got, _ := visit(models.Mongo, []string{"dele"}, "", ""); len(got) != 0 {
		t.Fatalf("a kind with no declared keys visited %v", got)
	}
}

// EarliestReqTs skips untimed mocks (zero ReqTimestampMock, stored as 0 rather
// than time.Time{}.UnixNano() which overflows to year 1754), returning zero
// when every entry is untimed and the earliest timed mock otherwise.
func TestDiskMocks_EarliestReqTsIgnoresUntimedMocks(t *testing.T) {
	untimedOnly, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = untimedOnly.Close() }()
	untimed := &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    "cfg-untimed",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "config"},
			HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/cfg"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
	}
	if err := untimedOnly.Add(untimed); err != nil {
		t.Fatal(err)
	}
	untimedOnly.Finalize()
	if got := untimedOnly.EarliestReqTs(); !got.IsZero() {
		t.Fatalf("all-untimed EarliestReqTs() = %v, want zero", got)
	}

	mixed, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mixed.Close() }()
	wantTS := time.Date(2026, 11, 26, 6, 0, 0, 0, time.UTC)
	laterTS := wantTS.Add(30 * time.Second)
	for _, m := range []*models.Mock{
		untimed,
		{
			Version: "api.keploy.io/v1beta1",
			Name:    "cfg-later",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				ReqTimestampMock: laterTS,
				ResTimestampMock: laterTS.Add(time.Millisecond),
			},
		},
		{
			Version: "api.keploy.io/v1beta1",
			Name:    "cfg-earliest",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				ReqTimestampMock: wantTS,
				ResTimestampMock: wantTS.Add(time.Millisecond),
			},
		},
	} {
		if err := mixed.Add(m); err != nil {
			t.Fatal(err)
		}
	}
	mixed.Finalize()
	if got := mixed.EarliestReqTs(); !got.Equal(wantTS) {
		t.Fatalf("mixed EarliestReqTs() = %v, want %v", got, wantTS)
	}
}

func TestDiskMocks_HTTP2StaysInlineAcrossDiskRoundTrip(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	body := strings.Repeat("2", 16<<10)
	makeH2 := func(name string, lifetime models.Lifetime, offset time.Duration) *models.Mock {
		ts := base.Add(offset)
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP2,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"destAddr": "h2.internal:8443"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				HTTP2Req: &models.HTTP2Req{
					Method:    "GET",
					Scheme:    "https",
					Authority: "h2.internal:8443",
					URL:       "/" + name,
				},
				HTTP2Resp: &models.HTTP2Resp{
					StatusCode: 200,
					Headers:    map[string]string{"content-type": "application/json"},
					Body:       body,
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: lifetime, LifetimeDerived: true},
		}
	}

	ptBig := makeH2("h2-pt-big", models.LifetimePerTest, time.Second)
	sessBig := makeH2("h2-sess-big", models.LifetimeSession, 2*time.Second)

	if EligibleForResponseSpill(ptBig) {
		t.Fatal("EligibleForResponseSpill(HTTP2) = true, want false (HTTP/2 responses stay inline)")
	}

	for _, budget := range []int64{residentBudgetBytes, 0} {
		d := newStoreWith(t, budget, ptBig, sessBig)
		if got := d.SpilledResponses(); got != 0 {
			t.Fatalf("budget %d: SpilledResponses = %d, want 0 for HTTP/2 mocks", budget, got)
		}
		all, err := d.LoadAll()
		if err != nil {
			t.Fatalf("budget %d: LoadAll: %v", budget, err)
		}
		if len(all) != 2 {
			t.Fatalf("budget %d: LoadAll len = %d, want 2", budget, len(all))
		}
		for _, m := range all {
			if m.HasSpilledResponse() || m.Spec.HTTP2Resp == nil || m.Spec.HTTP2Resp.Body != body {
				t.Fatalf("budget %d: mock %s HTTP/2 response must remain inline (spilled=%v resp=%v)", budget, m.Name, m.HasSpilledResponse(), m.Spec.HTTP2Resp != nil)
			}
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDiskMocks_HTTP1SpilledResponseServedThroughParser(t *testing.T) {
	ts := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	body := `{"items":"` + strings.Repeat("x", 16<<10) + `"}`
	req := "GET /orders HTTP/1.1\r\nHost: deps.example\r\nContent-Type: application/json\r\n\r\n"

	for _, proven := range []string{"", "1"} {
		name := "default"
		if proven == "1" {
			name = "proven"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			src := r3Mock("http1-spilled", ts, "GET", "/orders", "", body)
			src.TestModeInfo.Lifetime = models.LifetimeSession
			src.TestModeInfo.LifetimeDerived = true

			d := newStoreWith(t, 0, src)
			defer func() { _ = d.Close() }()
			if got := d.SpilledResponses(); got != 1 {
				t.Fatalf("SpilledResponses = %d, want 1", got)
			}

			all, err := d.LoadAll()
			if err != nil {
				t.Fatalf("LoadAll: %v", err)
			}
			if len(all) != 1 || !all[0].HasSpilledResponse() || all[0].Spec.HTTPResp != nil {
				t.Fatalf("expected 1 spilled HTTP/1 mock after LoadAll, got len=%d spilled=%v resp=%v", len(all), len(all) > 0 && all[0].HasSpilledResponse(), len(all) > 0 && all[0].Spec.HTTPResp != nil)
			}

			p := startedDrainProxy(t, 10)
			p.learnTracker = learn.NewTracker()
			mm := NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetMocksWithWindow(nil, all, models.BaseTime, ts.Add(time.Hour))

			code, gotBody := r3Send(t, p, mm, models.OutgoingOptions{}, req)
			if code != http.StatusOK || gotBody != body {
				t.Fatalf("parser served code=%d len=%d, want 200 len=%d", code, len(gotBody), len(body))
			}
			// Pooled mock remains spilled in place (parser hydrates a shallow copy).
			if !all[0].HasSpilledResponse() || all[0].Spec.HTTPResp != nil {
				t.Fatalf("pooled HTTP/1 mock was hydrated in place instead of on a copy")
			}
		})
	}
}

// TestFinalizeLetsGoOfTheEncoder: the store's encoder keeps a buffer the size
// of the largest record it wrote, so once the set is in (Finalize) the store
// lets go of it and holds nothing of a 16 MiB record it wrote to its file. A
// mock added after that is a stream of its own, and every mock, before and
// after, reads as a new decoder reads it.
func TestFinalizeLetsGoOfTheEncoder(t *testing.T) {
	big := bigMockAt("big", time.Unix(1_700_000_000, 0).UTC(), 16<<20)
	small := mysqlExecMock("small", 1_700_000_001, int64(7))
	late := mysqlExecMock("late", 1_700_000_002, map[string]interface{}{"k": "v"})
	baseline := heapInUse()
	d := newStoreWith(t, 0, big, small)
	defer func() { _ = d.Close() }()
	if grown := int64(heapInUse()) - int64(baseline); grown > 4<<20 {
		t.Fatalf("the store holds %d bytes once its set is in, want no buffer the size of its 16 MiB record", grown)
	}
	if d.records.enc != nil || d.records.seenTypes != nil {
		t.Fatal("the store keeps its encoder once its set is in")
	}
	sameAsFresh(t, d, []*models.Mock{big, small}, "before a late mock")
	if err := d.Add(late); err != nil {
		t.Fatal(err)
	}
	d.Finalize()
	sameAsFresh(t, d, []*models.Mock{late, small, big}, "after a late mock")
}

func TestDiskMocks_UnfilteredReadThroughNotSpilled(t *testing.T) {
	ts := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	pad := strings.Repeat("r", 16<<10)

	mongoRT := &models.Mock{
		Version: "api.keploy.io/v1beta2",
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"destAddr": "mongo:27017",
			},
			MongoRequests: []models.MongoRequest{{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{
						`{ SectionSingle msg: {"find":"app_config","filter":{"cfgId":"cfg-rt-16k"},"$db":"appdb"} }`,
					},
				},
			}},
			MongoResponses: []models.MongoResponse{{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{
						fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"doc-1","payload":%q}],"id":{"$numberLong":"0"},"ns":"appdb.app_config"},"ok":{"$numberDouble":"1.0"}} }`, pad),
					},
				},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
	}
	if !models.MarkReadThrough(mongoRT) {
		t.Fatal("mongoRT failed MarkReadThrough")
	}
	mongoKey, ok := models.ReadThroughKey(mongoRT)
	if !ok {
		t.Fatal("mongoRT failed ReadThroughKey")
	}
	mongoRT.Name = models.ReadThroughMockName(mongoKey)

	httpRT := &models.Mock{
		Version: "api.keploy.io/v1beta2",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"destAddr": "cfg.internal:80",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://cfg.internal/v1/flags",
				Header: map[string]string{"Host": "cfg.internal"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: http.StatusOK,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"flags":"` + pad + `"}`,
			},
			ReqTimestampMock: ts.Add(time.Millisecond),
			ResTimestampMock: ts.Add(3 * time.Millisecond),
		},
	}
	if !models.MarkReadThrough(httpRT) {
		t.Fatal("httpRT failed MarkReadThrough")
	}
	httpKey, ok := models.ReadThroughKey(httpRT)
	if !ok {
		t.Fatal("httpRT failed ReadThroughKey")
	}
	httpRT.Name = models.ReadThroughMockName(httpKey)

	for _, proven := range []string{"", "1"} {
		name := "default"
		if proven == "1" {
			name = "proven"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			d := newStoreWith(t, 0, mongoRT.DeepCopy(), httpRT.DeepCopy())
			defer func() { _ = d.Close() }()

			if got := d.SpilledResponses(); got != 0 {
				t.Fatalf("SpilledResponses = %d, want 0 for read-through mocks", got)
			}

			all, err := d.LoadAll()
			if err != nil {
				t.Fatalf("LoadAll: %v", err)
			}
			if len(all) != 2 {
				t.Fatalf("LoadAll len = %d, want 2", len(all))
			}
			for _, m := range all {
				if m.HasSpilledResponse() {
					t.Fatalf("read-through mock %q unexpectedly spilled", m.Name)
				}
				if !m.IsReadThrough() {
					t.Fatalf("mock %q lost IsReadThrough() after DiskMocks round-trip", m.Name)
				}
			}

			mm := NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetMocksWithWindow(nil, all, models.BaseTime, ts.Add(time.Hour))

			mongoProbe := mongoRT.DeepCopy()
			mongoProbe.Spec.MongoResponses = nil
			gotMongo, matchedMongo := mm.MatchReadThrough(mongoProbe)
			if !matchedMongo || gotMongo == nil || gotMongo.Name != mongoRT.Name {
				t.Fatalf("MatchReadThrough(mongoRT) = (%v, %v), want %q", gotMongo, matchedMongo, mongoRT.Name)
			}

			httpProbe := httpRT.DeepCopy()
			httpProbe.Spec.HTTPResp = nil
			gotHTTP, matchedHTTP := mm.MatchReadThrough(httpProbe)
			if !matchedHTTP || gotHTTP == nil || gotHTTP.Name != httpRT.Name {
				t.Fatalf("MatchReadThrough(httpRT) = (%v, %v), want %q", gotHTTP, matchedHTTP, httpRT.Name)
			}
		})
	}
}
