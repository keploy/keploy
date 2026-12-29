package proxy

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type scopedKeepTestSlot struct{}
type scopedKeepTestPayload struct {
	tag string
	buf []byte
}

func TestScopedMockDbKeep_TwoWorkerScopesIsolated_200CallersOneBuild(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &Proxy{}
	p.SetMappedUniverse([]string{"mA", "mB"})
	p.SetWorkerScope(1001, []string{"mA"})
	p.SetWorkerScope(2002, []string{"mB"})

	var buildsMgr atomic.Int64
	mgrVal, ok := integrations.Keep(mm, scopedKeepTestSlot{}, func() any {
		buildsMgr.Add(1)
		return &scopedKeepTestPayload{tag: "mgr"}
	})
	if !ok {
		t.Fatal("bare MockManager Keep returned ok=false")
	}

	// *heldScope over the live store must continue sharing MockManager's Keep.
	held, _ := mm.HoldToRound(integrations.NewCallRound(mm.StagingEpoch(), nil))
	heldVal, ok := integrations.Keep(held, scopedKeepTestSlot{}, func() any {
		buildsMgr.Add(1)
		return &scopedKeepTestPayload{tag: "held-should-not-build"}
	})
	if !ok || heldVal != mgrVal || buildsMgr.Load() != 1 {
		t.Fatalf("*heldScope Keep: ok=%v same=%v builds=%d, want (true, true, 1)", ok, heldVal == mgrVal, buildsMgr.Load())
	}

	// Unfiltered test-seam wrapper (no live, no src) must also forward to store.
	unfilteredVal, ok := integrations.Keep(&scopedMockDb{MockMemDb: mm}, scopedKeepTestSlot{}, func() any {
		buildsMgr.Add(1)
		return &scopedKeepTestPayload{tag: "unfiltered-should-not-build"}
	})
	if !ok || unfilteredVal != mgrVal || buildsMgr.Load() != 1 {
		t.Fatalf("unfiltered scopedMockDb Keep: ok=%v same=%v builds=%d, want (true, true, 1)", ok, unfilteredVal == mgrVal, buildsMgr.Load())
	}

	// Store without ParserKeep must keep returning (nil, false).
	noKeepView := p.WorkerViewForTest(1001, &fakeMockDb{})
	if v, ok := integrations.Keep(noKeepView, scopedKeepTestSlot{}, func() any { return "never" }); ok || v != nil {
		t.Fatalf("non-ParserKeep wrapped store returned (%v, %v), want (nil, false)", v, ok)
	}

	// 200 concurrent callers on worker 1001 (across distinct connections and
	// HoldToRound wraps) + 200 concurrent callers on worker 2002:
	// exactly ONE build per scope, and the two scopes never share with each
	// other or with the bare MockManager.
	const callers = 200
	var buildsA, buildsB atomic.Int64
	gotA := make([]any, callers)
	gotB := make([]any, callers)

	// Pre-create distinct views (simulating multiple connections per worker).
	viewsA := make([]integrations.MockMemDb, callers)
	viewsB := make([]integrations.MockMemDb, callers)
	for i := 0; i < callers; i++ {
		va := p.WorkerViewForTest(1001, mm)
		if i%2 == 1 {
			va, _ = integrations.HoldToRound(va, integrations.NewCallRound(mm.StagingEpoch(), nil))
		}
		viewsA[i] = va
		vb := p.WorkerViewForTest(2002, mm)
		if i%2 == 1 {
			vb, _ = integrations.HoldToRound(vb, integrations.NewCallRound(mm.StagingEpoch(), nil))
		}
		viewsB[i] = vb
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(callers * 2)
	for i := 0; i < callers; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-start
			v, ok := integrations.Keep(viewsA[i], scopedKeepTestSlot{}, func() any {
				n := buildsA.Add(1)
				return &scopedKeepTestPayload{tag: fmt.Sprintf("A-%d", n)}
			})
			if !ok {
				t.Errorf("scope A caller %d got ok=false", i)
				return
			}
			gotA[i] = v
		}()
		go func() {
			defer wg.Done()
			<-start
			v, ok := integrations.Keep(viewsB[i], scopedKeepTestSlot{}, func() any {
				n := buildsB.Add(1)
				return &scopedKeepTestPayload{tag: fmt.Sprintf("B-%d", n)}
			})
			if !ok {
				t.Errorf("scope B caller %d got ok=false", i)
				return
			}
			gotB[i] = v
		}()
	}
	close(start)
	wg.Wait()

	if buildsA.Load() != 1 {
		t.Fatalf("scope A built %d times across %d concurrent callers, want 1", buildsA.Load(), callers)
	}
	if buildsB.Load() != 1 {
		t.Fatalf("scope B built %d times across %d concurrent callers, want 1", buildsB.Load(), callers)
	}
	if gotA[0] == nil || gotB[0] == nil {
		t.Fatalf("got nil kept value: A=%v B=%v", gotA[0], gotB[0])
	}
	if gotA[0] == gotB[0] {
		t.Fatalf("two worker scopes shared Keep value %p", gotA[0])
	}
	if gotA[0] == mgrVal || gotB[0] == mgrVal {
		t.Fatalf("worker scope shared MockManager Keep value: A=%p B=%p mgr=%p", gotA[0], gotB[0], mgrVal)
	}
	for i := 1; i < callers; i++ {
		if gotA[i] != gotA[0] {
			t.Fatalf("scope A caller %d got %p, want %p", i, gotA[i], gotA[0])
		}
		if gotB[i] != gotB[0] {
			t.Fatalf("scope B caller %d got %p, want %p", i, gotB[i], gotB[0])
		}
	}

	// After ClearWorkerScope(1001), worker 1001's keep-alive view shows the
	// whole pool again -> forwards to MockManager's Keep unchanged.
	p.ClearWorkerScope(1001)
	afterClearVal, ok := integrations.Keep(viewsA[0], scopedKeepTestSlot{}, func() any {
		buildsMgr.Add(1)
		return &scopedKeepTestPayload{tag: "after-clear-should-not-build"}
	})
	if !ok || afterClearVal != mgrVal {
		t.Fatalf("cleared worker view Keep = (%p, %v), want MockManager value (%p, true)", afterClearVal, ok, mgrVal)
	}
	// Scope B is unaffected by clearing Scope A.
	stillB, ok := integrations.Keep(viewsB[0], scopedKeepTestSlot{}, func() any {
		buildsB.Add(1)
		return &scopedKeepTestPayload{tag: "B-should-not-rebuild"}
	})
	if !ok || stillB != gotB[0] || buildsB.Load() != 1 {
		t.Fatalf("scope B after clearing A: ok=%v same=%v builds=%d, want (true, true, 1)", ok, stillB == gotB[0], buildsB.Load())
	}

	// Re-entering a new scope on worker 1001 starts fresh (never sees prior A or mgr).
	p.SetWorkerScope(1001, []string{"mA"})
	rerunVal, ok := integrations.Keep(viewsA[0], scopedKeepTestSlot{}, func() any {
		return &scopedKeepTestPayload{tag: "A-rerun"}
	})
	if !ok || rerunVal == gotA[0] || rerunVal == mgrVal || rerunVal == gotB[0] {
		t.Fatalf("rerun scope A reused stale Keep: rerun=%p oldA=%p mgr=%p B=%p", rerunVal, gotA[0], mgrVal, gotB[0])
	}
}

func TestScopedMockDbKeep_1000ScopesFreedNoGrowth(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &Proxy{}
	p.SetMappedUniverse([]string{"m1", "m2"})

	var releases atomic.Int64
	const scopes = 1000
	ptrs := make([]weak.Pointer[scopedKeepTestPayload], 0, scopes)

	for i := 0; i < scopes; i++ {
		pid := uint32(10000 + i)
		p.SetWorkerScope(pid, []string{"m1"})
		v := p.WorkerViewForTest(pid, mm)
		got, ok := integrations.Keep(v, scopedKeepTestSlot{}, func() any {
			return &scopedKeepTestPayload{tag: fmt.Sprintf("s-%d", i), buf: make([]byte, 4096)}
		})
		if !ok {
			t.Fatalf("scope %d: Keep ok=false", i)
		}
		ptrs = append(ptrs, weak.Make(got.(*scopedKeepTestPayload)))
		integrations.WhenRestaged(v, scopedKeepTestSlot{}, func() {
			releases.Add(1)
		})
		p.ClearWorkerScope(pid)
	}

	if got := releases.Load(); got != scopes {
		t.Fatalf("scope-end releases = %d, want %d", got, scopes)
	}
	p.workerScopeMu.RLock()
	activeWorkers := len(p.workerScope)
	p.workerScopeMu.RUnlock()
	if activeWorkers != 0 {
		t.Fatalf("workerScope len = %d after clearing all scopes, want 0", activeWorkers)
	}
	mm.restagedMu.Lock()
	restagedLen := len(mm.restaged)
	mm.restagedMu.Unlock()
	if restagedLen != 0 {
		t.Fatalf("MockManager.restaged leaked %d entries across %d ended scopes, want 0", restagedLen, scopes)
	}

	// Verify ended scopes' payloads are actually reclaimable by GC.
	for attempt := 0; attempt < 5; attempt++ {
		runtime.GC()
	}
	alive := 0
	for _, wp := range ptrs {
		if wp.Value() != nil {
			alive++
		}
	}
	if alive > 5 {
		t.Fatalf("%d of %d ended-scope payloads still pinned after GC, want <= 5", alive, scopes)
	}
}

func TestScopedMockDbWhenRestaged_TwoScopesDoNotOverwriteAndRestageFiresBoth(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &Proxy{}
	p.SetMappedUniverse([]string{"mA", "mB"})
	p.SetWorkerScope(1001, []string{"mA"})
	p.SetWorkerScope(2002, []string{"mB"})

	vA := p.WorkerViewForTest(1001, mm)
	vB := p.WorkerViewForTest(2002, mm)

	var ranA, ranB atomic.Int64
	if !integrations.WhenRestaged(vA, scopedKeepTestSlot{}, func() { ranA.Add(1) }) {
		t.Fatal("WhenRestaged(vA) returned false")
	}
	if !integrations.WhenRestaged(vB, scopedKeepTestSlot{}, func() { ranB.Add(1) }) {
		t.Fatal("WhenRestaged(vB) returned false")
	}

	now := time.Now()
	mm.SetMocksWithWindow(nil, []*models.Mock{r3Mock("mA", now, "GET", "/a", "", "{}")}, models.BaseTime, now.Add(time.Hour))

	if ranA.Load() != 1 || ranB.Load() != 1 {
		t.Fatalf("after restage: ranA=%d ranB=%d, want (1, 1): scopes must not overwrite each other's WhenRestaged slot", ranA.Load(), ranB.Load())
	}
}

func TestScopedMockDbKeep_LiveStartsTwoScopesIsolated_200CallersAndFreed(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)

	starts.Default.SetTable("/repo", map[string]models.SetTable{
		"": {
			Tests: map[string][]models.Owned{
				"test-a": {{Name: "mA"}},
				"test-b": {{Name: "mB"}},
			},
		},
	})
	now := time.Now()
	starts.Default.Begin(3001, "test-a", "/repo", false, now)
	starts.Default.Begin(3002, "test-b", "/repo", false, now)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &Proxy{}

	mgrVal, _ := integrations.Keep(mm, scopedKeepTestSlot{}, func() any {
		return &scopedKeepTestPayload{tag: "mgr"}
	})

	const callers = 200
	var buildsA, buildsB atomic.Int64
	gotA := make([]any, callers)
	gotB := make([]any, callers)
	viewsA := make([]integrations.MockMemDb, callers)
	viewsB := make([]integrations.MockMemDb, callers)
	for i := 0; i < callers; i++ {
		viewsA[i] = p.WorkerViewForTest(3001, mm)
		viewsB[i] = p.WorkerViewForTest(3002, mm)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(callers * 2)
	for i := 0; i < callers; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-start
			gotA[i], _ = integrations.Keep(viewsA[i], scopedKeepTestSlot{}, func() any {
				buildsA.Add(1)
				return &scopedKeepTestPayload{tag: "live-A"}
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			gotB[i], _ = integrations.Keep(viewsB[i], scopedKeepTestSlot{}, func() any {
				buildsB.Add(1)
				return &scopedKeepTestPayload{tag: "live-B"}
			})
		}()
	}
	close(start)
	wg.Wait()

	if buildsA.Load() != 1 || buildsB.Load() != 1 {
		t.Fatalf("live starts builds: A=%d B=%d, want (1, 1)", buildsA.Load(), buildsB.Load())
	}
	if gotA[0] == gotB[0] || gotA[0] == mgrVal || gotB[0] == mgrVal {
		t.Fatalf("live starts scopes shared Keep: A=%p B=%p mgr=%p", gotA[0], gotB[0], mgrVal)
	}
	for i := 1; i < callers; i++ {
		if gotA[i] != gotA[0] || gotB[i] != gotB[0] {
			t.Fatalf("caller %d diverged within same live scope", i)
		}
	}

	// End 1,000 sequential live scopes and verify release + zero MockManager.restaged growth.
	var releases atomic.Int64
	starts.Default.End(3001, "test-a", false, now.Add(time.Second))
	starts.Default.End(3002, "test-b", false, now.Add(time.Second))
	for i := 0; i < 1000; i++ {
		name := fmt.Sprintf("seq-%d", i)
		starts.Default.Begin(3001, name, "/repo", false, now.Add(time.Duration(i+2)*time.Second))
		v := p.WorkerViewForTest(3001, mm)
		integrations.Keep(v, scopedKeepTestSlot{}, func() any {
			return &scopedKeepTestPayload{tag: name}
		})
		integrations.WhenRestaged(v, scopedKeepTestSlot{}, func() {
			releases.Add(1)
		})
		starts.Default.End(3001, name, false, now.Add(time.Duration(i+3)*time.Second))
	}
	if releases.Load() != 1000 {
		t.Fatalf("live starts scope-end releases = %d, want 1000", releases.Load())
	}
	mm.restagedMu.Lock()
	restagedLen := len(mm.restaged)
	mm.restagedMu.Unlock()
	if restagedLen != 0 {
		t.Fatalf("MockManager.restaged leaked %d entries across 1000 live starts scopes, want 0", restagedLen)
	}
}

type scopedKeepFakeProc struct {
	parent  map[uint32]uint32
	birth   map[uint32]time.Time
	program map[uint32]string
}

func (f *scopedKeepFakeProc) Parent(pid uint32) (uint32, bool) {
	p, ok := f.parent[pid]
	return p, ok
}
func (f *scopedKeepFakeProc) Birth(pid uint32) (time.Time, bool) {
	b, ok := f.birth[pid]
	return b, ok
}
func (f *scopedKeepFakeProc) Program(pid uint32) string { return f.program[pid] }

func TestScopedMockDbKeep_LiveStartsChildProcessesShareWithinWorkerIsolateAcrossWorkers(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	fp := &scopedKeepFakeProc{
		parent:  map[uint32]uint32{200: 1, 201: 200, 202: 200, 300: 1, 301: 300},
		birth:   map[uint32]time.Time{200: t0, 201: t0.Add(time.Millisecond), 202: t0.Add(2 * time.Millisecond), 300: t0, 301: t0.Add(time.Millisecond)},
		program: map[uint32]string{200: "w1.test", 201: "svc1a", 202: "svc1b", 300: "w2.test", 301: "svc2"},
	}
	prev := starts.Default
	starts.Default = starts.New(fp, 0)
	t.Cleanup(func() { starts.Default = prev })
	starts.Default.SetTable("/suite", map[string]models.SetTable{
		"e2e/w1": {Tests: map[string][]models.Owned{"test-w1": {{Name: "m1"}}}},
		"e2e/w2": {Tests: map[string][]models.Owned{"test-w2": {{Name: "m2"}}}},
	})
	starts.Default.Begin(200, "e2e/w1", "/suite/e2e/w1", true, t0.Add(2*time.Millisecond))
	starts.Default.Begin(300, "e2e/w2", "/suite/e2e/w2", true, t0.Add(3*time.Millisecond))
	starts.Default.Begin(200, "test-w1", "/suite/e2e/w1", false, t0.Add(9*time.Millisecond))
	starts.Default.Begin(300, "test-w2", "/suite/e2e/w2", false, t0.Add(9*time.Millisecond))
	defer starts.Default.End(200, "test-w1", false, t0.Add(time.Minute))
	defer starts.Default.End(300, "test-w2", false, t0.Add(time.Minute))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &Proxy{}

	vBase, _ := integrations.Keep(mm, scopedKeepTestSlot{}, func() any { return &scopedKeepTestPayload{tag: "base"} })
	v1a, _ := integrations.Keep(p.WorkerViewForTest(201, mm), scopedKeepTestSlot{}, func() any { return &scopedKeepTestPayload{tag: "w1a"} })
	v1b, _ := integrations.Keep(p.WorkerViewForTest(202, mm), scopedKeepTestSlot{}, func() any { return &scopedKeepTestPayload{tag: "w1b"} })
	v2, _ := integrations.Keep(p.WorkerViewForTest(301, mm), scopedKeepTestSlot{}, func() any { return &scopedKeepTestPayload{tag: "w2"} })

	if v1a != v1b {
		t.Fatalf("two child processes of worker 200 did not share Keep: v1a=%p v1b=%p", v1a, v1b)
	}
	if v1a == v2 || v1a == vBase || v2 == vBase {
		t.Fatalf("Keep leaked across workers/base: base=%p v1a=%p v2=%p", vBase, v1a, v2)
	}

	// Re-calling Begin(suite=true) must close and release prior frames' Keep/WhenRestaged.
	var suiteResetReleased atomic.Int64
	integrations.WhenRestaged(p.WorkerViewForTest(201, mm), scopedKeepTestSlot{}, func() {
		suiteResetReleased.Add(1)
	})
	starts.Default.Begin(200, "e2e/w1", "/suite/e2e/w1", true, t0.Add(2*time.Minute))
	if suiteResetReleased.Load() != 1 {
		t.Fatalf("Begin(suite=true) released prior frame Keep %d times, want 1", suiteResetReleased.Load())
	}
}

func TestScopedMockDbWhenRestaged_ConcurrentCloseNeverLeaksRestaged(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	// 1. Direct race between scopedKeep.whenRestaged and scopedKeep.Close:
	// post-watch k.closed re-check must leave ZERO entries in MockManager.restaged.
	for i := 0; i < 200; i++ {
		k := newScopedKeep()
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			k.whenRestaged(mm, mm, scopedKeepTestSlot{}, func() {})
		}()
		go func() {
			defer wg.Done()
			<-start
			k.Close()
		}()
		close(start)
		wg.Wait()
	}
	mm.restagedMu.Lock()
	directLeaked := len(mm.restaged)
	mm.restagedMu.Unlock()
	if directLeaked != 0 {
		t.Fatalf("concurrent whenRestaged/Close leaked %d entries in MockManager.restaged, want 0", directLeaked)
	}

	// 2. End-to-end race between scopedMockDb.WhenRestaged and ClearWorkerScope:
	// ZERO *scopedKeep entries may remain in MockManager.restaged (at most the
	// single unscoped slot if WhenRestaged arrived after ClearWorkerScope).
	p := &Proxy{}
	p.SetMappedUniverse([]string{"m1"})
	for i := 0; i < 200; i++ {
		pid := uint32(50000 + i)
		p.SetWorkerScope(pid, []string{"m1"})
		v := p.WorkerViewForTest(pid, mm)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			integrations.WhenRestaged(v, scopedKeepTestSlot{}, func() {})
		}()
		go func() {
			defer wg.Done()
			<-start
			p.ClearWorkerScope(pid)
		}()
		close(start)
		wg.Wait()
	}

	mm.restagedMu.Lock()
	scopedLeaked := 0
	for k := range mm.restaged {
		if _, isScoped := k.(*scopedKeep); isScoped {
			scopedLeaked++
		}
	}
	mm.restagedMu.Unlock()
	if scopedLeaked != 0 {
		t.Fatalf("concurrent WhenRestaged/ClearWorkerScope leaked %d *scopedKeep entries in MockManager.restaged, want 0", scopedLeaked)
	}
}

func TestScopedMockDbKeep_BootViewNotClearedBySiblingTestEnd(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	fp := &scopedKeepFakeProc{
		parent:  map[uint32]uint32{200: 1, 201: 200, 300: 1, 301: 300, 500: 1},
		birth:   map[uint32]time.Time{200: t0, 201: t0.Add(time.Millisecond), 300: t0, 301: t0.Add(time.Millisecond), 500: t0},
		program: map[uint32]string{200: "products.test", 201: "svc1", 300: "users.test", 301: "svc2", 500: "ext-app"},
	}
	prev := starts.Default
	starts.Default = starts.New(fp, 0)
	t.Cleanup(func() { starts.Default = prev })
	starts.Default.SetTable("/suite", map[string]models.SetTable{
		"e2e/products": {Tests: map[string][]models.Owned{"test-A": {{Name: "mA"}}}},
		"e2e/users":    {Tests: map[string][]models.Owned{"test-users": {{Name: "mU"}}}},
	})
	// Both workers open only their suite frame (TestMain boot; no own test open).
	starts.Default.Begin(200, "e2e/products", "/suite/e2e/products", true, t0.Add(2*time.Millisecond))
	starts.Default.Begin(300, "e2e/users", "/suite/e2e/users", true, t0.Add(3*time.Millisecond))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &Proxy{}
	view201 := p.WorkerViewForTest(201, mm)
	view301 := p.WorkerViewForTest(301, mm)
	viewExt := p.WorkerViewForTest(500, mm)

	var bootBuilds atomic.Int64
	bootVal1, ok := integrations.Keep(view201, scopedKeepTestSlot{}, func() any {
		bootBuilds.Add(1)
		return &scopedKeepTestPayload{tag: "w200-boot"}
	})
	if !ok || bootVal1 == nil || bootBuilds.Load() != 1 {
		t.Fatalf("boot Keep before sibling Begin: ok=%v val=%v builds=%d, want (true, non-nil, 1)", ok, bootVal1, bootBuilds.Load())
	}
	var bootReleasedBefore atomic.Int64
	integrations.WhenRestaged(view201, scopedKeepTestSlot{}, func() {
		bootReleasedBefore.Add(1)
	})

	// Sibling worker 300 opens a test while worker 200 stays in TestMain boot.
	starts.Default.Begin(300, "test-users", "/suite/e2e/users", false, t0.Add(25*time.Millisecond))

	// Worker 200's boot view must keep its own boot holder (not bind to worker 300's test frame).
	bootVal2, ok := integrations.Keep(view201, scopedKeepTestSlot{}, func() any {
		bootBuilds.Add(1)
		return &scopedKeepTestPayload{tag: "w200-boot-unexpected-rebuild"}
	})
	if !ok || bootVal2 != bootVal1 || bootBuilds.Load() != 1 {
		t.Fatalf("boot Keep during sibling test: ok=%v same=%v builds=%d, want (true, true, 1)", ok, bootVal2 == bootVal1, bootBuilds.Load())
	}
	// Re-registering WhenRestaged on worker 200's boot view while sibling 300's test is open
	// (e.g., index rebuild on starts.Default.Version() bump) must stay on worker 200's boot scope.
	var bootReleasedDuring atomic.Int64
	integrations.WhenRestaged(view201, struct{ during int }{}, func() {
		bootReleasedDuring.Add(1)
	})

	// Sibling worker 300's open test still gets its own isolated Keep and WhenRestaged.
	sibVal, ok := integrations.Keep(view301, scopedKeepTestSlot{}, func() any {
		return &scopedKeepTestPayload{tag: "w300-test-users"}
	})
	if !ok || sibVal == nil || sibVal == bootVal1 {
		t.Fatalf("sibling Keep during test-users: ok=%v sameAsBoot=%v, want (true, false)", ok, sibVal == bootVal1)
	}
	var sibReleased atomic.Int64
	integrations.WhenRestaged(view301, scopedKeepTestSlot{}, func() {
		sibReleased.Add(1)
	})

	// External un-descended caller (pid 500) still attributes to the sole open test (test-users).
	extVal, ok := integrations.Keep(viewExt, scopedKeepTestSlot{}, func() any {
		return &scopedKeepTestPayload{tag: "ext-should-share-sole-test"}
	})
	if !ok || extVal != sibVal {
		t.Fatalf("external caller Keep during sole open test: ok=%v sameAsSib=%v, want (true, true)", ok, extVal == sibVal)
	}

	// Sibling worker 300 ends its test: sibling callback fires, worker 200's boot scope stays intact.
	starts.Default.End(300, "test-users", false, t0.Add(35*time.Millisecond))
	if sibReleased.Load() != 1 {
		t.Fatalf("sibling End released sibling callback %d times, want 1", sibReleased.Load())
	}
	if bootReleasedBefore.Load() != 0 || bootReleasedDuring.Load() != 0 {
		t.Fatalf("sibling End cleared worker 200 boot WhenRestaged: before=%d during=%d, want 0/0",
			bootReleasedBefore.Load(), bootReleasedDuring.Load())
	}
	bootVal3, ok := integrations.Keep(view201, scopedKeepTestSlot{}, func() any {
		bootBuilds.Add(1)
		return &scopedKeepTestPayload{tag: "w200-boot-post-sibling-rebuild"}
	})
	if !ok || bootVal3 != bootVal1 || bootBuilds.Load() != 1 {
		t.Fatalf("boot Keep after sibling End: ok=%v same=%v builds=%d, want (true, true, 1)", ok, bootVal3 == bootVal1, bootBuilds.Load())
	}

	// Ending worker 200's own suite releases worker 200's boot WhenRestaged and leaves zero leaked watches.
	starts.Default.End(200, "e2e/products", true, t0.Add(45*time.Millisecond))
	starts.Default.End(300, "e2e/users", true, t0.Add(46*time.Millisecond))
	if bootReleasedBefore.Load() != 1 || bootReleasedDuring.Load() != 1 {
		t.Fatalf("worker 200 suite End released boot WhenRestaged before=%d during=%d, want 1/1",
			bootReleasedBefore.Load(), bootReleasedDuring.Load())
	}
	mm.restagedMu.Lock()
	leaked := 0
	for k := range mm.restaged {
		if _, isScoped := k.(*scopedKeep); isScoped {
			leaked++
		}
	}
	mm.restagedMu.Unlock()
	if leaked != 0 {
		t.Fatalf("after suite End, leaked %d *scopedKeep entries in MockManager.restaged, want 0", leaked)
	}
}

func TestScopedMockDbKeep_BootViewSurvivesOwnTestEnd(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	fp := &scopedKeepFakeProc{
		parent:  map[uint32]uint32{200: 1, 201: 200},
		birth:   map[uint32]time.Time{200: t0, 201: t0.Add(time.Millisecond)},
		program: map[uint32]string{200: "products.test", 201: "svc1"},
	}
	prev := starts.Default
	starts.Default = starts.New(fp, 0)
	t.Cleanup(func() { starts.Default = prev })
	starts.Default.SetTable("/suite", map[string]models.SetTable{
		"e2e/products": {Tests: map[string][]models.Owned{"test-A": {{Name: "mA"}}}},
	})
	starts.Default.Begin(200, "e2e/products", "/suite/e2e/products", true, t0.Add(2*time.Millisecond))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &Proxy{}
	view201 := p.WorkerViewForTest(201, mm)

	var bootBuilds atomic.Int64
	bootVal1, ok := integrations.Keep(view201, scopedKeepTestSlot{}, func() any {
		bootBuilds.Add(1)
		return &scopedKeepTestPayload{tag: "w200-boot"}
	})
	if !ok || bootVal1 == nil || bootBuilds.Load() != 1 {
		t.Fatalf("boot Keep before own test: ok=%v val=%v builds=%d, want (true, non-nil, 1)", ok, bootVal1, bootBuilds.Load())
	}
	var bootReleased atomic.Int64
	integrations.WhenRestaged(view201, scopedKeepTestSlot{}, func() {
		bootReleased.Add(1)
	})

	// Worker 200 opens its own test: gets a test-scoped holder distinct from boot.
	starts.Default.Begin(200, "test-A", "/suite/e2e/products", false, t0.Add(20*time.Millisecond))
	testVal, ok := integrations.Keep(view201, scopedKeepTestSlot{}, func() any {
		return &scopedKeepTestPayload{tag: "w200-test-A"}
	})
	if !ok || testVal == nil || testVal == bootVal1 {
		t.Fatalf("own test Keep: ok=%v sameAsBoot=%v, want (true, false)", ok, testVal == bootVal1)
	}
	var testReleased atomic.Int64
	integrations.WhenRestaged(view201, scopedKeepTestSlot{}, func() {
		testReleased.Add(1)
	})

	// Ending worker 200's own test releases only test-A's holder, never w.keep.
	starts.Default.End(200, "test-A", false, t0.Add(30*time.Millisecond))
	if testReleased.Load() != 1 {
		t.Fatalf("own test End released test callback %d times, want 1", testReleased.Load())
	}
	if bootReleased.Load() != 0 {
		t.Fatalf("own test End cleared worker 200 boot WhenRestaged %d times, want 0", bootReleased.Load())
	}
	bootVal2, ok := integrations.Keep(view201, scopedKeepTestSlot{}, func() any {
		bootBuilds.Add(1)
		return &scopedKeepTestPayload{tag: "w200-boot-unexpected-rebuild"}
	})
	if !ok || bootVal2 != bootVal1 || bootBuilds.Load() != 1 {
		t.Fatalf("boot Keep after own test End: ok=%v same=%v builds=%d, want (true, true, 1)", ok, bootVal2 == bootVal1, bootBuilds.Load())
	}

	// Ending the suite closes w.keep and leaves zero leaked restaged watches.
	starts.Default.End(200, "e2e/products", true, t0.Add(40*time.Millisecond))
	if bootReleased.Load() != 1 {
		t.Fatalf("suite End released boot WhenRestaged %d times, want 1", bootReleased.Load())
	}
	mm.restagedMu.Lock()
	leaked := 0
	for k := range mm.restaged {
		if _, isScoped := k.(*scopedKeep); isScoped {
			leaked++
		}
	}
	mm.restagedMu.Unlock()
	if leaked != 0 {
		t.Fatalf("after suite End, leaked %d *scopedKeep entries in MockManager.restaged, want 0", leaked)
	}
}
