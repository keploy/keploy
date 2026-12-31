package integrations

import (
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

var (
	_ Restaged   = (*appStartIndexTestDb)(nil)
	_ ParserKeep = (*appStartIndexTestDb)(nil)
)

type appStartIndexTestDb struct {
	MockMemDb

	mu         sync.Mutex
	setGen     uint64
	mocks      []*models.Mock
	used       map[string]bool
	kept       map[any]any
	restaged   map[any]func()
	rangeCalls atomic.Int64
	loadCalls  atomic.Int64
}

func newAppStartIndexTestDb(setGen uint64, mocks []*models.Mock) *appStartIndexTestDb {
	return &appStartIndexTestDb{
		setGen:   setGen,
		mocks:    append([]*models.Mock(nil), mocks...),
		used:     make(map[string]bool),
		kept:     make(map[any]any),
		restaged: make(map[any]func()),
	}
}

func (d *appStartIndexTestDb) OutsideTestView() (bool, bool) { return true, true }
func (d *appStartIndexTestDb) HasFirstTestFired() bool       { return false }
func (d *appStartIndexTestDb) MarkCallRound() CallRound {
	return CallRound{read: true, beforeFirstTest: true, epoch: d.RecordedSetGen()}
}
func (d *appStartIndexTestDb) FindStagedNotOwned(_ models.Kind, _ CallRound, _ func(*models.Mock) bool) (string, bool) {
	return "", false
}
func (d *appStartIndexTestDb) RecordedSetGen() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.setGen
}
func (d *appStartIndexTestDb) Keep(key any, init func() any) (any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.kept[key]; ok {
		return v, true
	}
	v := init()
	d.kept[key] = v
	return v, true
}
func (d *appStartIndexTestDb) WhenRestaged(slot any, fn func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.restaged[slot] = fn
}
func (d *appStartIndexTestDb) restage(newGen uint64, newMocks []*models.Mock) {
	d.mu.Lock()
	d.setGen = newGen
	d.mocks = append([]*models.Mock(nil), newMocks...)
	d.used = make(map[string]bool)
	cbs := make([]func(), 0, len(d.restaged))
	for k, fn := range d.restaged {
		cbs = append(cbs, fn)
		delete(d.restaged, k)
	}
	d.mu.Unlock()
	for _, fn := range cbs {
		if fn != nil {
			fn()
		}
	}
}
func (d *appStartIndexTestDb) RangeAppStartByKeys(_ MockMemDb, kind models.Kind, _ []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	d.rangeCalls.Add(1)
	d.mu.Lock()
	snap := append([]*models.Mock(nil), d.mocks...)
	d.mu.Unlock()
	for _, m := range snap {
		if m == nil || m.Kind != kind {
			continue
		}
		mk := m
		if !visit(mk.Name, func() (*models.Mock, error) {
			d.loadCalls.Add(1)
			return mk, nil
		}) {
			break
		}
	}
	return true, nil
}
func (d *appStartIndexTestDb) ClaimAppStartDiskMock(mk *models.Mock, unusedOnly bool) (claimed, firstUse, refused bool) {
	if mk == nil || mk.Name == "" {
		return false, false, true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if unusedOnly && d.used[mk.Name] {
		return false, false, false
	}
	first := !d.used[mk.Name]
	d.used[mk.Name] = true
	return true, first, false
}
func (d *appStartIndexTestDb) IsOutsidePoolUsed(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.used[name]
}
func (d *appStartIndexTestDb) OutsideUsedBetween(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.used[name]
}
func (d *appStartIndexTestDb) MarkMockAsUsed(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.used[m.Name] = true
	return true
}

func makeAppStartHTTPMock(name, body, respBody string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "HTTP_CLIENT",
				"operation": "POST",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://127.0.0.1:8097/v1/settings",
				Body:   body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimeSession,
		},
	}
}

func httpTestCandidateKey(m *models.Mock) (string, bool) {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return "", false
	}
	return string(m.Spec.HTTPReq.Method) + "|" + m.Spec.HTTPReq.URL + "|" + m.Spec.HTTPReq.Body, true
}

func TestFindExactAppStartDiskMock_Indexed300Calls12Callers_AtMostOnePass(t *testing.T) {
	const (
		nStartMocks = 1200
		nCallers    = 12
		callsEach   = 25 // 12 * 25 = 300 calls
	)
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	mocks := make([]*models.Mock, nStartMocks)
	for i := 0; i < nStartMocks; i++ {
		body := fmt.Sprintf(`{"customer":"cust-%04d","day":"2026-12-29","req_id":"rec-%04d"}`, i, i)
		mocks[i] = makeAppStartHTTPMock(fmt.Sprintf("start-%04d", i), body, fmt.Sprintf(`{"ok":%d}`, i), t0.Add(time.Duration(i)*time.Millisecond))
	}

	db := newAppStartIndexTestDb(1, mocks)
	gate := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, nCallers*callsEach)

	for c := 0; c < nCallers; c++ {
		wg.Add(1)
		go func(caller int) {
			defer wg.Done()
			<-gate
			for j := 0; j < callsEach; j++ {
				liveBody := fmt.Sprintf(`{"customer":"cust-%04d","day":"2026-12-30","req_id":"live-%02d-%02d"}`, (caller*callsEach+j)%nStartMocks, caller, j)
				liveKey := "POST|http://127.0.0.1:8097/v1/settings|" + liveBody
				hit, err := FindExactAppStartDiskMock(db, AppStartDiskLookup{
					Kind:         models.HTTP,
					Keys:         []string{"POST /v1/settings"},
					RequestKey:   liveKey,
					IndexScope:   "http-exact",
					CandidateKey: httpTestCandidateKey,
					IsRead:       true,
					Equal: func(cand *models.Mock) bool {
						return cand != nil && cand.Spec.HTTPReq != nil && cand.Spec.HTTPReq.Body == liveBody
					},
				})
				if err != nil {
					errs <- fmt.Errorf("caller %d call %d: unexpected err: %v", caller, j, err)
					return
				}
				if hit != nil {
					errs <- fmt.Errorf("caller %d call %d: expected miss, got %s", caller, j, hit.Name)
					return
				}
			}
		}(c)
	}
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if gotRanges := db.rangeCalls.Load(); gotRanges != 1 {
		t.Fatalf("300 calls across 12 callers made %d RangeAppStartByKeys passes, want <= 1", gotRanges)
	}
	if gotLoads := db.loadCalls.Load(); gotLoads != nStartMocks {
		t.Fatalf("300 calls across 12 callers decoded %d mocks, want %d (single pass)", gotLoads, nStartMocks)
	}

	// Same harness, same 1,200 mocks, same 300 novel calls without CandidateKey:
	// proves the before vs after reduction (300 passes / 360,000 loads -> 1 pass / 1,200 loads).
	dbBaseline := newAppStartIndexTestDb(2, mocks)
	for c := 0; c < nCallers; c++ {
		for j := 0; j < callsEach; j++ {
			liveBody := fmt.Sprintf(`{"customer":"cust-%04d","day":"2026-12-30","req_id":"live-%02d-%02d"}`, (c*callsEach+j)%nStartMocks, c, j)
			liveKey := "POST|http://127.0.0.1:8097/v1/settings|" + liveBody
			hit, err := FindExactAppStartDiskMock(dbBaseline, AppStartDiskLookup{
				Kind:       models.HTTP,
				Keys:       []string{"POST /v1/settings"},
				RequestKey: liveKey,
				IsRead:     true,
				Equal: func(cand *models.Mock) bool {
					return cand != nil && cand.Spec.HTTPReq != nil && cand.Spec.HTTPReq.Body == liveBody
				},
			})
			if err != nil || hit != nil {
				t.Fatalf("baseline caller %d call %d: got (%v, %v), want (nil, nil)", c, j, hit, err)
			}
		}
	}
	if baseRanges := dbBaseline.rangeCalls.Load(); baseRanges != nCallers*callsEach {
		t.Fatalf("unindexed baseline made %d passes, want %d", baseRanges, nCallers*callsEach)
	}
	if baseLoads := dbBaseline.loadCalls.Load(); baseLoads != nCallers*callsEach*nStartMocks {
		t.Fatalf("unindexed baseline decoded %d mocks, want %d", baseLoads, nCallers*callsEach*nStartMocks)
	}
	t.Logf("app_start_disk 300 calls x 12 callers (1200 mocks): baseline=%d passes/%d loads -> indexed=%d pass/%d loads",
		dbBaseline.rangeCalls.Load(), dbBaseline.loadCalls.Load(), db.rangeCalls.Load(), db.loadCalls.Load())
}

func TestFindExactAppStartDiskMock_IndexedAnswersMatchOrderRepeatAndWhenRestaged(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	targetBody := `{"customer":"acme","op":"bootstrap"}`
	targetKey := "POST|http://127.0.0.1:8097/v1/settings|" + targetBody

	mocksA := make([]*models.Mock, 0, 102)
	for i := 0; i < 50; i++ {
		mocksA = append(mocksA, makeAppStartHTTPMock(fmt.Sprintf("noise-a-%02d", i), fmt.Sprintf(`{"n":%d}`, i), `{"ok":0}`, t0.Add(time.Duration(i)*time.Millisecond)))
	}
	mocksA = append(mocksA, makeAppStartHTTPMock("target-1", targetBody, `{"seq":1}`, t0.Add(60*time.Millisecond)))
	mocksA = append(mocksA, makeAppStartHTTPMock("target-2", targetBody, `{"seq":2}`, t0.Add(70*time.Millisecond)))
	for i := 50; i < 100; i++ {
		mocksA = append(mocksA, makeAppStartHTTPMock(fmt.Sprintf("noise-a-%02d", i), fmt.Sprintf(`{"n":%d}`, i), `{"ok":0}`, t0.Add(time.Duration(80+i)*time.Millisecond)))
	}

	db := newAppStartIndexTestDb(10, mocksA)
	lookup := func(isRead bool) *models.Mock {
		hit, err := FindExactAppStartDiskMock(db, AppStartDiskLookup{
			Kind:         models.HTTP,
			Keys:         []string{"POST /v1/settings"},
			RequestKey:   targetKey,
			IndexScope:   "http-exact",
			CandidateKey: httpTestCandidateKey,
			IsRead:       isRead,
			Equal: func(cand *models.Mock) bool {
				return cand != nil && cand.Spec.HTTPReq != nil && cand.Spec.HTTPReq.Body == targetBody
			},
		})
		if err != nil {
			t.Fatalf("FindExactAppStartDiskMock err: %v", err)
		}
		return hit
	}

	// Recorded order preserved: target-1, then target-2, then target-2 repeats for reads.
	if h1 := lookup(true); h1 == nil || h1.Name != "target-1" {
		t.Fatalf("hit 1 = %v, want target-1", h1)
	}
	if h2 := lookup(true); h2 == nil || h2.Name != "target-2" {
		t.Fatalf("hit 2 = %v, want target-2", h2)
	}
	if h3 := lookup(true); h3 == nil || h3.Name != "target-2" {
		t.Fatalf("hit 3 (repeat) = %v, want target-2", h3)
	}
	// Non-repeating write returns nil once both copies are used.
	if h4 := lookup(false); h4 != nil {
		t.Fatalf("exhausted non-repeating write = %v, want nil", h4)
	}
	// After 1 build pass (102 loads), 4 targeted lookups only decoded target-1/target-2 (not the 100 noise mocks).
	if gotLoads := db.loadCalls.Load(); gotLoads > int64(len(mocksA)+8) {
		t.Fatalf("indexed hits decoded %d mocks (noise was re-decoded), want <= %d", gotLoads, len(mocksA)+8)
	}

	// Confirm WhenRestaged hook was registered and drops set A's index immediately on restage.
	db.mu.Lock()
	_, hookArmed := db.restaged[appStartExactIndexSlot{}]
	keptRaw := db.kept[appStartExactIndexSlot{}]
	db.mu.Unlock()
	if !hookArmed {
		t.Fatalf("expected WhenRestaged hook armed for appStartExactIndexSlot")
	}

	// Restaging drops set A's index via WhenRestaged and serves set B cleanly.
	mocksB := []*models.Mock{
		makeAppStartHTTPMock("setb-target", targetBody, `{"seq":99}`, t0.Add(time.Second)),
	}
	db.restage(11, mocksB)
	if idxCache, ok := keptRaw.(*appStartExactIndexCache); !ok || idxCache == nil {
		t.Fatalf("expected kept *appStartExactIndexCache")
	} else {
		idxCache.mu.Lock()
		remaining := len(idxCache.indexes)
		idxCache.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("WhenRestaged did not release old exact index on restage: remaining=%d", remaining)
		}
	}
	if hb := lookup(true); hb == nil || hb.Name != "setb-target" {
		t.Fatalf("after WhenRestaged hit = %v, want setb-target", hb)
	}
}

func TestFindExactAppStartDiskMock_UnindexedTailAndScopeIsolation(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 2, 0, 0, 0, time.UTC)
	mKeyed := makeAppStartHTTPMock("keyed-1", `{"a":1}`, `{"r":1}`, t0)
	mUnkeyed := makeAppStartHTTPMock("unkeyed-1", `{"special":true}`, `{"r":2}`, t0.Add(time.Millisecond))
	db := newAppStartIndexTestDb(20, []*models.Mock{mKeyed, mUnkeyed})

	partialKey := func(m *models.Mock) (string, bool) {
		if m != nil && m.Name == "unkeyed-1" {
			return "", false
		}
		return httpTestCandidateKey(m)
	}

	// CandidateKey returning ("", false) must stay reachable via the unindexed tail.
	hit, err := FindExactAppStartDiskMock(db, AppStartDiskLookup{
		Kind:         models.HTTP,
		Keys:         []string{"POST /v1/settings"},
		RequestKey:   "POST|http://127.0.0.1:8097/v1/settings|{\"special\":true}",
		IndexScope:   "scope-a",
		CandidateKey: partialKey,
		IsRead:       true,
		Equal: func(cand *models.Mock) bool {
			return cand != nil && cand.Name == "unkeyed-1"
		},
	})
	if err != nil || hit == nil || hit.Name != "unkeyed-1" {
		t.Fatalf("unindexed tail hit = (%v, %v), want unkeyed-1", hit, err)
	}

	// A different IndexScope on the same Kind (e.g. SQS vs HTTP on models.HTTP)
	// uses its own isolated index key space and never collides with scope-a.
	hitScopeB, err := FindExactAppStartDiskMock(db, AppStartDiskLookup{
		Kind:       models.HTTP,
		Keys:       []string{"POST /v1/settings"},
		RequestKey: "sqs-custom-key",
		IndexScope: "scope-b",
		CandidateKey: func(m *models.Mock) (string, bool) {
			if m != nil && m.Name == "keyed-1" {
				return "sqs-custom-key", true
			}
			return "other-" + m.Name, true
		},
		IsRead: true,
		Equal: func(cand *models.Mock) bool {
			return cand != nil && cand.Name == "keyed-1"
		},
	})
	if err != nil || hitScopeB == nil || hitScopeB.Name != "keyed-1" {
		t.Fatalf("isolated scope-b hit = (%v, %v), want keyed-1", hitScopeB, err)
	}
}

func TestFindExactAppStartDiskMock_ReadErrorNeverCachesPartialIndex(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	m1 := makeAppStartHTTPMock("err-1", `{"k":1}`, `{"r":1}`, t0)
	m2 := makeAppStartHTTPMock("err-2", `{"k":2}`, `{"r":2}`, t0.Add(time.Millisecond))
	base := newAppStartIndexTestDb(30, []*models.Mock{m1, m2})

	var failOnce atomic.Bool
	failOnce.Store(true)
	errDb := &transientErrAppStartDb{
		appStartIndexTestDb: base,
		failSecondLoad:      &failOnce,
	}

	key2 := "POST|http://127.0.0.1:8097/v1/settings|{\"k\":2}"
	// First call hits transient read error during index build -> must return error and NOT publish partial index.
	if hit, err := FindExactAppStartDiskMock(errDb, AppStartDiskLookup{
		Kind:         models.HTTP,
		Keys:         []string{"POST /v1/settings"},
		RequestKey:   key2,
		IndexScope:   "err-scope",
		CandidateKey: httpTestCandidateKey,
		IsRead:       true,
		Equal: func(cand *models.Mock) bool {
			return cand != nil && cand.Name == "err-2"
		},
	}); err == nil || hit != nil {
		t.Fatalf("first call expected error and nil hit, got (%v, %v)", hit, err)
	}

	// Second call succeeds, builds complete index, and finds err-2.
	hit, err := FindExactAppStartDiskMock(errDb, AppStartDiskLookup{
		Kind:         models.HTTP,
		Keys:         []string{"POST /v1/settings"},
		RequestKey:   key2,
		IndexScope:   "err-scope",
		CandidateKey: httpTestCandidateKey,
		IsRead:       true,
		Equal: func(cand *models.Mock) bool {
			return cand != nil && cand.Name == "err-2"
		},
	})
	if err != nil || hit == nil || hit.Name != "err-2" {
		t.Fatalf("second call after transient error = (%v, %v), want err-2", hit, err)
	}
}

type transientErrAppStartDb struct {
	*appStartIndexTestDb
	failSecondLoad *atomic.Bool
}

func (d *transientErrAppStartDb) RangeAppStartByKeys(_ MockMemDb, kind models.Kind, _ []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	d.rangeCalls.Add(1)
	for i, m := range d.mocks {
		if m == nil || m.Kind != kind {
			continue
		}
		mk := m
		idx := i
		if !visit(mk.Name, func() (*models.Mock, error) {
			d.loadCalls.Add(1)
			if idx == 1 && d.failSecondLoad.CompareAndSwap(true, false) {
				return nil, fmt.Errorf("transient disk read error")
			}
			return mk, nil
		}) {
			break
		}
	}
	return true, nil
}

func TestFindExactAppStartDiskMock_RandomParity_IndexOnVsOff(t *testing.T) {
	rng := rand.New(rand.NewSource(114912))
	t0 := time.Date(2026, 12, 30, 4, 0, 0, 0, time.UTC)

	buildSet := func(gen uint64, nKeys int) ([]*models.Mock, []string) {
		var mocks []*models.Mock
		var bodies []string
		seq := 0
		for i := 0; i < nKeys; i++ {
			b := fmt.Sprintf(`{"gen":%d,"k":%d}`, gen, i)
			bodies = append(bodies, b)
			copies := 1 + rng.Intn(3)
			for c := 0; c < copies; c++ {
				seq++
				mocks = append(mocks, makeAppStartHTTPMock(
					fmt.Sprintf("g%d-m%03d", gen, seq),
					b,
					fmt.Sprintf(`{"gen":%d,"seq":%d}`, gen, seq),
					t0.Add(time.Duration(seq)*time.Millisecond),
				))
			}
		}
		// Include one unkeyable mock whose CandidateKey returns ("", false).
		unkeyedBody := fmt.Sprintf(`{"gen":%d,"unkeyed":true}`, gen)
		bodies = append(bodies, unkeyedBody)
		mocks = append(mocks, makeAppStartHTTPMock(fmt.Sprintf("g%d-unkeyed", gen), unkeyedBody, `{"unkeyed":1}`, t0.Add(time.Duration(seq+1)*time.Millisecond)))
		return mocks, bodies
	}

	mocks1, bodies1 := buildSet(101, 20)
	dbOn := newAppStartIndexTestDb(101, mocks1)
	dbOff := newAppStartIndexTestDb(101, mocks1)

	candKey := func(m *models.Mock) (string, bool) {
		if m != nil && m.Spec.HTTPReq != nil && strings.HasSuffix(m.Name, "unkeyed") {
			return "", false
		}
		return httpTestCandidateKey(m)
	}

	curBodies := bodies1
	for round := 0; round < 3; round++ {
		if round > 0 {
			newGen := uint64(101 + round)
			newMocks, newBodies := buildSet(newGen, 20)
			dbOn.restage(newGen, newMocks)
			dbOff.restage(newGen, newMocks)
			curBodies = newBodies
		}
		for step := 0; step < 80; step++ {
			var body string
			if rng.Intn(3) == 0 {
				body = fmt.Sprintf(`{"miss":%d,"round":%d}`, step, round)
			} else {
				body = curBodies[rng.Intn(len(curBodies))]
			}
			isRead := rng.Intn(2) == 0
			repeatWrite := rng.Intn(3) == 0
			liveKey := "POST|http://127.0.0.1:8097/v1/settings|" + body
			eqFn := func(cand *models.Mock) bool {
				return cand != nil && cand.Spec.HTTPReq != nil && cand.Spec.HTTPReq.Body == body
			}

			gotOn, errOn := FindExactAppStartDiskMock(dbOn, AppStartDiskLookup{
				Kind:               models.HTTP,
				Keys:               []string{"POST /v1/settings"},
				RequestKey:         liveKey,
				IndexScope:         "rand-parity",
				CandidateKey:       candKey,
				IsRead:             isRead,
				RepeatWriteAtStart: repeatWrite,
				Equal:              eqFn,
			})
			gotOff, errOff := FindExactAppStartDiskMock(dbOff, AppStartDiskLookup{
				Kind:               models.HTTP,
				Keys:               []string{"POST /v1/settings"},
				RequestKey:         liveKey,
				IsRead:             isRead,
				RepeatWriteAtStart: repeatWrite,
				Equal:              eqFn,
			})
			if (errOn == nil) != (errOff == nil) {
				t.Fatalf("round %d step %d: err mismatch on=%v off=%v", round, step, errOn, errOff)
			}
			onName, offName := "", ""
			if gotOn != nil {
				onName = gotOn.Name
			}
			if gotOff != nil {
				offName = gotOff.Name
			}
			if onName != offName {
				t.Fatalf("round %d step %d (isRead=%v repeatWrite=%v body=%s): hit mismatch on=%q off=%q",
					round, step, isRead, repeatWrite, body, onName, offName)
			}
		}
		dbOn.mu.Lock()
		dbOff.mu.Lock()
		if len(dbOn.used) != len(dbOff.used) {
			t.Fatalf("round %d: used count mismatch on=%d off=%d", round, len(dbOn.used), len(dbOff.used))
		}
		for k, v := range dbOn.used {
			if dbOff.used[k] != v {
				t.Fatalf("round %d: used[%q] mismatch on=%v off=%v", round, k, v, dbOff.used[k])
			}
		}
		dbOff.mu.Unlock()
		dbOn.mu.Unlock()
	}
}

type windowSlideRepeatDb struct {
	*appStartIndexTestDb
	setScans atomic.Int64
}

func (d *windowSlideRepeatDb) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	d.setScans.Add(1)
	d.mu.Lock()
	snap := append([]*models.Mock(nil), d.mocks...)
	d.mu.Unlock()
	for _, m := range snap {
		if m == nil || m.Kind != kind {
			continue
		}
		mk := m
		if !visit(mk.Name, func() (*models.Mock, error) { return mk, nil }) {
			break
		}
	}
	return true, nil
}

func (d *windowSlideRepeatDb) triggerWindowSlideOnly() {
	d.mu.Lock()
	cbs := make([]func(), 0, len(d.restaged))
	for k, fn := range d.restaged {
		cbs = append(cbs, fn)
		delete(d.restaged, k)
	}
	d.mu.Unlock()
	for _, fn := range cbs {
		if fn != nil {
			fn()
		}
	}
}

func TestMaskedShapeRepeatCache_25WindowSlides_SingleFullScan(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 5, 0, 0, 0, time.UTC)
	mocks := []*models.Mock{
		makeAppStartHTTPMock("ws-1", `{"customer":"cust-a"}`, `{"ok":1}`, t0),
		makeAppStartHTTPMock("ws-2", `{"customer":"cust-a"}`, `{"ok":2}`, t0.Add(time.Millisecond)),
		makeAppStartHTTPMock("ws-3", `{"customer":"cust-b"}`, `{"ok":3}`, t0.Add(2*time.Millisecond)),
	}
	db := &windowSlideRepeatDb{appStartIndexTestDb: newAppStartIndexTestDb(50, mocks)}
	extract := func(m *models.Mock) []ClearIDEntry {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		return []ClearIDEntry{{Field: "body.raw", Value: m.Spec.HTTPReq.Body}}
	}

	// Simulate 25 test window slides within the SAME setGen=50: must scan ONLY ONCE (not 25 times),
	// while keeping the WhenRestaged hook re-armed after every slide.
	for i := 0; i < 25; i++ {
		shapes, inc := getOrBuildWholeShapeRepeatSummaries(db, models.HTTP, extract)
		if inc || shapes.shapeCount() == 0 {
			t.Fatalf("slide %d: expected complete summaries, got inc=%v shapes=%d", i, inc, shapes.shapeCount())
		}
		db.mu.Lock()
		_, armed := db.restaged[maskedShapeRepeatCacheSlot{}]
		db.mu.Unlock()
		if !armed {
			t.Fatalf("slide %d: WhenRestaged hook was not armed before window slide", i)
		}
		db.triggerWindowSlideOnly()
	}
	if got := db.setScans.Load(); got != 1 {
		t.Fatalf("25 mid-set window slides performed %d full-set scans, want 1", got)
	}
	db.mu.Lock()
	_, stillArmed := db.restaged[maskedShapeRepeatCacheSlot{}]
	keptRepeat := db.kept[maskedShapeRepeatCacheSlot{}]
	db.mu.Unlock()
	if !stillArmed {
		t.Fatalf("after 25 mid-set window slides, WhenRestaged hook must remain re-armed")
	}

	// Now advance setGen to 51 via restage: WhenRestaged MUST immediately drop
	// byKind and the next lookup rescans once (total == 2).
	db.restage(51, mocks)
	if repCache, ok := keptRepeat.(*maskedShapeRepeatCache); !ok || repCache == nil {
		t.Fatalf("expected kept *maskedShapeRepeatCache")
	} else {
		repCache.mu.Lock()
		remKinds := len(repCache.byKind)
		repCache.mu.Unlock()
		if remKinds != 0 {
			t.Fatalf("WhenRestaged did not release byKind on setGen bump: remaining=%d", remKinds)
		}
	}
	shapes, inc := getOrBuildWholeShapeRepeatSummaries(db, models.HTTP, extract)
	if inc || shapes.shapeCount() == 0 {
		t.Fatalf("after real setGen bump: expected complete summaries, got inc=%v shapes=%d", inc, shapes.shapeCount())
	}
	if got := db.setScans.Load(); got != 2 {
		t.Fatalf("after setGen bump performed %d full-set scans, want 2", got)
	}
}

func TestFindExactAppStartDiskMock_UnindexableMemoizedPerGeneration(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	// An anonymous mock (empty Name) makes the exact-key index deterministically unindexable.
	anon := makeAppStartHTTPMock("", `{"k":"anon"}`, `{"ok":0}`, t0)
	named := makeAppStartHTTPMock("named-1", `{"k":"named"}`, `{"ok":1}`, t0.Add(time.Millisecond))
	db := newAppStartIndexTestDb(70, []*models.Mock{anon, named})

	// 10 calls with distinct keys: call 1 attempts index build (1 pass) + fallback walk (1 pass) = 2;
	// calls 2..10 MUST skip rebuilding the unindexable index (1 fallback walk each = 9, total 11, NOT 20!).
	for i := 0; i < 10; i++ {
		liveBody := fmt.Sprintf(`{"k":"miss-%d"}`, i)
		hit, err := FindExactAppStartDiskMock(db, AppStartDiskLookup{
			Kind:         models.HTTP,
			Keys:         []string{"POST /v1/settings"},
			RequestKey:   "POST|http://127.0.0.1:8097/v1/settings|" + liveBody,
			IndexScope:   "unindexable-scope",
			CandidateKey: httpTestCandidateKey,
			IsRead:       true,
			Equal: func(cand *models.Mock) bool {
				return cand != nil && cand.Spec.HTTPReq != nil && cand.Spec.HTTPReq.Body == liveBody
			},
		})
		if err != nil || hit != nil {
			t.Fatalf("call %d got (%v, %v), want (nil, nil)", i, hit, err)
		}
	}
	if got := db.rangeCalls.Load(); got != 11 {
		t.Fatalf("10 calls on unindexable set made %d range walks, want 11 (1 build attempt + 10 fallback walks)", got)
	}

	// Restaging to a clean named set clears unindexable via WhenRestaged and indexes cleanly.
	db.restage(71, []*models.Mock{named})
	beforeRestage := db.rangeCalls.Load()
	for i := 0; i < 5; i++ {
		liveBody := fmt.Sprintf(`{"k":"clean-miss-%d"}`, i)
		hit, err := FindExactAppStartDiskMock(db, AppStartDiskLookup{
			Kind:         models.HTTP,
			Keys:         []string{"POST /v1/settings"},
			RequestKey:   "POST|http://127.0.0.1:8097/v1/settings|" + liveBody,
			IndexScope:   "unindexable-scope",
			CandidateKey: httpTestCandidateKey,
			IsRead:       true,
			Equal: func(cand *models.Mock) bool {
				return cand != nil && cand.Spec.HTTPReq != nil && cand.Spec.HTTPReq.Body == liveBody
			},
		})
		if err != nil || hit != nil {
			t.Fatalf("post-restage call %d got (%v, %v), want (nil, nil)", i, hit, err)
		}
	}
	if got := db.rangeCalls.Load() - beforeRestage; got != 1 {
		t.Fatalf("after restage to clean set, 5 calls made %d range walks, want 1", got)
	}
}
