package starts

import (
	"os"
	"os/exec"
	"runtime"
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type fake struct {
	parent  map[uint32]uint32
	born    map[uint32]time.Time
	program map[uint32]string
}

func (f *fake) Parent(pid uint32) (uint32, bool) { p, ok := f.parent[pid]; return p, ok }

func (f *fake) Birth(pid uint32) (time.Time, bool) { b, ok := f.born[pid]; return b, ok }

func (f *fake) Program(pid uint32) string { return f.program[pid] }

func (f *fake) spawn(pid, parent uint32, at time.Time, program string) {
	f.parent[pid] = parent
	f.born[pid] = at
	f.program[pid] = program
}

func newFake() *fake {
	return &fake{parent: map[uint32]uint32{}, born: map[uint32]time.Time{}, program: map[uint32]string{}}
}

var t0 = time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC)

func at(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }

func TestKeysForSuiteStartRestartAndSecondPackage(t *testing.T) {
	f := newFake()
	r := New(f, 0)
	f.spawn(100, 1, at(0), "/tmp/orders.test")
	r.Begin(100, "/repo/e2e/orders", "/repo/e2e/orders", true, at(10))
	f.spawn(101, 100, at(50), "/tmp/t2demo-shop-48211")
	r.Note("1", 101, at(60))
	r.Ready(101, 8080, at(70))
	r.Begin(100, "orders.TestReload", "/repo/e2e/orders", false, at(100))
	r.Note("2", 101, at(110))
	f.spawn(102, 100, at(150), "/tmp/t2demo-shop-48211")
	r.Note("3", 102, at(160))
	r.Ready(102, 8080, at(170))
	r.End(100, "orders.TestReload", false, at(200))
	r.End(100, "/repo/e2e/orders", true, at(300))

	f.spawn(200, 1, at(400), "/tmp/payments.test")
	r.Begin(200, "/repo/e2e/payments", "/repo/e2e/payments", true, at(410))
	f.spawn(201, 200, at(450), "/tmp/t2demo-shop-51000")
	r.Note("4", 201, at(460))

	got := map[string]string{}
	for _, s := range r.List() {
		got[s.Dir+"|"+s.Key] = s.Ready.String()
	}
	want := []string{
		"/repo/e2e/orders|t2demo-shop#1",
		"/repo/e2e/orders|t2demo-shop#1@orders.TestReload",
		"/repo/e2e/payments|t2demo-shop#1",
	}
	if len(got) != len(want) {
		t.Fatalf("starts = %v", got)
	}
	for _, k := range want {
		if _, ok := got[k]; !ok {
			t.Fatalf("missing %s in %v", k, got)
		}
	}
	m := &models.Mock{ConnectionID: "2"}
	r.Stamp(m)
	if m.Start != "t2demo-shop#1" || m.SourcePID != 101 {
		t.Fatalf("old shop's call in the test must keep its start, got %q %d", m.Start, m.SourcePID)
	}
	m = &models.Mock{Spec: models.MockSpec{Metadata: map[string]string{"connID": "3"}}}
	r.Stamp(m)
	if m.Start != "t2demo-shop#1@orders.TestReload" {
		t.Fatalf("restarted shop = %q", m.Start)
	}
}

func TestWrapperRestartIsANewStartAndPreforkWorkersStayWithTheirMaster(t *testing.T) {
	f := newFake()
	r := New(f, 0)
	f.spawn(100, 1, at(0), "orders.test")
	r.Begin(100, "e2e/orders", "/r/e2e/orders", true, at(10))
	f.spawn(110, 100, at(20), "sh")
	f.spawn(111, 110, at(30), "shop")
	f.spawn(112, 111, at(40), "shop")
	r.Note("a", 112, at(50))
	r.Begin(100, "orders.TestA", "/r/e2e/orders", false, at(100))
	r.Note("b", 111, at(110))
	f.spawn(113, 110, at(150), "shop")
	r.Note("c", 113, at(160))
	keys := map[uint32]string{}
	for _, c := range []struct {
		conn string
		pid  uint32
	}{{"a", 112}, {"b", 111}, {"c", 113}} {
		m := &models.Mock{ConnectionID: c.conn}
		r.Stamp(m)
		keys[c.pid] = m.Start
	}
	if keys[112] != "shop#1" || keys[111] != "shop#1" {
		t.Fatalf("worker and master must share the suite start: %v", keys)
	}
	if keys[113] != "shop#1@orders.TestA" {
		t.Fatalf("a restart under a long-lived wrapper must be a new start: %v", keys)
	}
}

func TestOrdinalsRestartEachTimeAPlaceOpens(t *testing.T) {
	f := newFake()
	r := New(f, 0)
	f.spawn(100, 1, at(0), "orders.test")
	r.Begin(100, "e2e/orders", "/r/e2e/orders", true, at(1))
	for round, base := range []int{100, 300} {
		r.Begin(100, "orders.TestReload", "/r/e2e/orders", false, at(base))
		pid := uint32(200 + round)
		f.spawn(pid, 100, at(base+10), "shop")
		r.Note("", pid, at(base+20))
		r.End(100, "orders.TestReload", false, at(base+50))
	}
	f.spawn(250, 100, at(380), "shop")
	r.Note("", 250, at(390))
	var keys []string
	for _, s := range r.List() {
		keys = append(keys, s.Key)
	}
	want := []string{"shop#1@orders.TestReload", "shop#1@orders.TestReload", "shop#1@after:orders.TestReload"}
	if len(keys) != 3 || keys[0] != want[0] || keys[1] != want[1] || keys[2] != want[2] {
		t.Fatalf("keys = %v, want %v", keys, want)
	}
}

func TestReplayBindsEachStartToItsOwnBootAndHidesTheOthers(t *testing.T) {
	f := newFake()
	r := New(f, 0)
	r.SetTable("/r", map[string]models.SetTable{
		"e2e/orders": {
			Boots: map[string][]string{
				"shop#1":                   {"boot-inr"},
				"shop#1@orders.TestReload": {"boot-usd"},
			},
			Tests: map[string][]models.Owned{
				"orders.TestReload": {{Name: "pen-old", Start: "shop#1"}, {Name: "pen-new", Start: "shop#1@orders.TestReload"}},
				"orders.TestCreate": {{Name: "book", Start: "shop#1"}},
			},
		},
		"e2e/payments": {Boots: map[string][]string{"shop#1": {"boot-eur"}}},
	})
	f.spawn(100, 1, at(0), "orders.test")
	r.Begin(100, "e2e/orders", "/r/e2e/orders", true, at(10))
	f.spawn(101, 100, at(20), "shop")
	rank, universe, ok, _ := r.View(101, at(30))
	if !ok || rank["boot-inr"] != 2 || hasAny(rank, "boot-usd", "boot-eur") {
		t.Fatalf("TestMain start view = %v", rank)
	}
	r.Begin(100, "orders.TestReload", "/r/e2e/orders", false, at(100))
	f.spawn(102, 100, at(150), "shop")
	rank, _, _, _ = r.View(102, at(160))
	if rank["boot-usd"] != 2 || hasAny(rank, "boot-inr", "boot-eur") {
		t.Fatalf("restart view = %v", rank)
	}
	if rank["pen-new"] != 1 || rank["pen-old"] != 3 {
		t.Fatalf("own per-test mocks must come before another start's: %v", rank)
	}
	if rank["book"] != 0 {
		t.Fatalf("another test's mock owned by another start must stay hidden: %v", rank)
	}
	if _, ok := universe["boot-eur"]; !ok {
		t.Fatal("the universe must list every recorded name so unlisted ones are hidden")
	}
	rank, _, _, _ = r.View(101, at(170))
	if rank["pen-old"] != 1 || rank["boot-inr"] != 2 || hasAny(rank, "book") {
		t.Fatalf("old shop during the test sees only this test's mocks and its own boot: %v", rank)
	}
}

// A call owns the recordings its open test's mapping names, from whichever
// start: not a boot's, not another test's, and none with no test open.
func TestOwnsIsTheOpenTestsMapping(t *testing.T) {
	f := newFake()
	r := New(f, 0)
	if _, known := r.Owns(101, "pen-old"); known {
		t.Fatal("a registry with no table knows no view")
	}
	r.SetTable("/r", map[string]models.SetTable{
		"e2e/orders": {
			Boots: map[string][]string{"shop#1": {"boot-inr"}},
			Tests: map[string][]models.Owned{
				"orders.TestReload": {{Name: "pen-old", Start: "shop#1"}, {Name: "pen-new", Start: "shop#1@orders.TestReload"}},
				"orders.TestCreate": {{Name: "book", Start: "shop#1"}},
			},
		},
	})
	f.spawn(100, 1, at(0), "orders.test")
	r.Begin(100, "e2e/orders", "/r/e2e/orders", true, at(10))
	f.spawn(101, 100, at(20), "shop")
	if owned, known := r.Owns(101, "pen-old"); owned || !known {
		t.Fatalf("no test open: owned %v known %v; want not owned, known", owned, known)
	}
	if _, known := r.Owns(999, "pen-old"); known {
		t.Fatal("with no test open a pid of no worker has no view")
	}
	r.Begin(100, "orders.TestReload", "/r/e2e/orders", false, at(100))
	for name, want := range map[string]bool{"pen-old": true, "pen-new": true, "boot-inr": false, "book": false, "unmapped": false} {
		if owned, known := r.Owns(101, name); owned != want || !known {
			t.Errorf("Owns(%q) = %v, %v; want %v, true", name, owned, known, want)
		}
		// A pid of no worker is the one open test's (attribute).
		if owned, known := r.Owns(999, name); owned != want || !known {
			t.Errorf("Owns(999, %q) = %v, %v; want %v, true", name, owned, known, want)
		}
	}
	r.End(100, "orders.TestReload", false, at(150))
	if owned, _ := r.Owns(101, "pen-old"); owned {
		t.Fatal("an ended test owns nothing")
	}
}

func TestAnUnrecordedStartFallsBackToTheSuiteStartOfTheSameProgram(t *testing.T) {
	f := newFake()
	r := New(f, 0)
	r.SetTable("/r", map[string]models.SetTable{"e2e/orders": {Boots: map[string][]string{"shop#1": {"boot"}}}})
	f.spawn(100, 1, at(0), "orders.test")
	r.Begin(100, "e2e/orders", "/r/e2e/orders", true, at(10))
	r.Begin(100, "orders.TestNew", "/r/e2e/orders", false, at(20))
	f.spawn(101, 100, at(30), "shop")
	rank, _, _, _ := r.View(101, at(40))
	if rank["boot"] != 2 {
		t.Fatalf("view = %v", rank)
	}
}

func TestSetsMatchByPathEndingWhenTheCheckoutMoved(t *testing.T) {
	f := newFake()
	r := New(f, 0)
	r.SetTable("/elsewhere", map[string]models.SetTable{"e2e/orders": {Boots: map[string][]string{"shop#1": {"b"}}}})
	f.spawn(100, 1, at(0), "orders.test")
	r.Begin(100, "e2e/orders", "/ci/build/repo/e2e/orders", true, at(10))
	f.spawn(101, 100, at(20), "shop")
	if rank, _, ok, _ := r.View(101, at(30)); !ok || rank["b"] != 2 {
		t.Fatalf("view = %v %v", rank, ok)
	}
}

func TestOnlyOpenTestInTheRunServesAnAppUnderTheRunner(t *testing.T) {
	f := newFake()
	r := New(f, 0)
	r.SetTable("/r", map[string]models.SetTable{"web": {
		Boots: map[string][]string{"server#1": {"boot"}},
		Tests: map[string][]models.Owned{"login": {{Name: "auth", Start: "server#1"}}, "cart": {{Name: "add", Start: "server#1"}}},
	}})
	f.spawn(10, 1, at(0), "node")
	r.Begin(10, "web", "/r/web", true, at(1))
	f.spawn(11, 10, at(5), "server")
	f.spawn(20, 10, at(6), "node")
	f.spawn(30, 10, at(7), "node")
	r.Begin(20, "login", "/r/web", false, at(50))
	rank, _, _, _ := r.View(11, at(60))
	if rank["auth"] != 1 || hasAny(rank, "add") {
		t.Fatalf("the app under the runner must see the test open in the worker: %v", rank)
	}

	// With two tests open in two workers, the runner's app cannot be told
	// which one its call is for: it is served neither test's mocks, has the
	// runner's scope, and owns no recording.
	r.Begin(30, "cart", "/r/web", false, at(70))
	if rank, _, ok, err := r.View(11, at(80)); err != nil || !ok || hasAny(rank, "auth", "add") {
		t.Fatalf("with login and cart open the runner's app was shown %v (ok %v, err %v); want neither test's mocks", rank, ok, err)
	}
	if got := r.Scope(11); got != "w10" {
		t.Fatalf("with login and cart open the runner's app has scope %q, want the runner's w10", got)
	}
	if owned, known := r.Owns(11, "auth"); owned || !known {
		t.Fatalf("with login and cart open Owns(11, auth) = %v, %v; want false, true", owned, known)
	}

	r.End(20, "login", false, at(90))
	if rank, _, _, _ := r.View(11, at(100)); rank["add"] != 1 || hasAny(rank, "auth") {
		t.Fatalf("with cart alone open the runner's app must see cart's mocks: %v", rank)
	}
}

func TestNamesDropDigits(t *testing.T) {
	for in, want := range map[string]string{"/tmp/t2demo-shop-48211": "t2demo-shop", "shop": "shop", "/x/123": "app", "": "app"} {
		if got := Name(in); got != want {
			t.Fatalf("Name(%q) = %q, want %q", in, got, want)
		}
	}
}

func hasAny(rank map[string]int, names ...string) bool {
	for _, n := range names {
		if _, ok := rank[n]; ok {
			return true
		}
	}
	return false
}

func TestStampWritesTheDestinationOfTheCall(t *testing.T) {
	r := New(newFake(), 0)
	r.Dest("7", "127.0.0.1:9000")
	m := &models.Mock{ConnectionID: "7"}
	r.Stamp(m)
	if got := m.Spec.Metadata["destAddr"]; got != "127.0.0.1:9000" {
		t.Fatalf("destAddr = %q", got)
	}
	kept := &models.Mock{ConnectionID: "7", Spec: models.MockSpec{Metadata: map[string]string{"destAddr": "db:3306"}}}
	r.Stamp(kept)
	if got := kept.Spec.Metadata["destAddr"]; got != "db:3306" {
		t.Fatalf("a recorder's own destAddr must stay, got %q", got)
	}
}

func TestUnmarkedProcessesInTheTreeAreDependenciesOnceAnAppIsMarked(t *testing.T) {
	f := newFake()
	r := New(f, 0)
	f.spawn(100, 1, at(0), "orders.test")
	r.Begin(100, "/r/e2e/orders", "/r/e2e/orders", true, at(10))
	f.spawn(101, 100, at(20), "pricing")
	f.spawn(102, 100, at(30), "shop")
	f.spawn(103, 102, at(35), "shop-worker")
	if r.Dependency(101) {
		t.Fatal("before any app is marked, nothing is a dependency")
	}
	r.Mark(102, at(31))
	if !r.Dependency(101) {
		t.Fatal("an unmarked process the tests started is a dependency")
	}
	if r.Dependency(102) || r.Dependency(103) {
		t.Fatal("the marked app and its children are the app")
	}
	r.Reset()
	if r.Dependency(101) {
		t.Fatal("a new run starts unmarked")
	}
}

func TestOnMarkRunsOnceWhenTheFirstAppIsMarked(t *testing.T) {
	f := newFake()
	r := New(f, 0)
	f.spawn(100, 1, at(0), "orders.test")
	r.Begin(100, "/r/e2e/orders", "/r/e2e/orders", true, at(10))
	f.spawn(102, 100, at(30), "shop")
	calls := make(chan struct{}, 4)
	r.OnMark(func() { calls <- struct{}{} })
	r.Mark(102, at(31))
	r.Ready(102, 8080, at(40))
	<-calls
	select {
	case <-calls:
		t.Fatal("the hook runs only for the first mark")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestStartIsTheRecordedStartOfTheMarksSet(t *testing.T) {
	r := New(newFake(), time.Second)
	r.SetTable("/r", map[string]models.SetTable{"a": {Start: t0}, "b": {}})
	r.Begin(7, "s", "/r/a", true, at(0))
	if set, got := r.Start(7, ""); set != "a" || !got.Equal(t0) {
		t.Fatalf("worker's set start = %q %v", set, got)
	}
	if set, got := r.Start(0, "/r/a"); set != "a" || !got.Equal(t0) {
		t.Fatalf("dir's set start = %q %v", set, got)
	}
	if set, got := r.Start(0, "/r/b"); set != "b" || !got.IsZero() {
		t.Fatalf("set without a start = %q %v", set, got)
	}
	if set, got := r.Start(9, "/elsewhere"); set != "" || !got.IsZero() {
		t.Fatalf("no set = %q %v", set, got)
	}
}

func TestLiveNamesTheSetsWithASuiteOrATestOpen(t *testing.T) {
	r := New(newFake(), time.Second)
	r.SetTable("/r", map[string]models.SetTable{"a": {}, "b": {}, "c": {}})
	if got := r.Live(); len(got) != 0 {
		t.Fatalf("live before any mark: %v", got)
	}
	r.Begin(7, "/r/a", "/r/a", true, at(0))
	r.Begin(8, "t1", "/r/b", false, at(1))
	r.Begin(9, "t2", "/elsewhere", false, at(1))
	if got := r.Live(); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("live = %v", got)
	}
	r.End(8, "t1", false, at(2))
	if got := r.Live(); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("a set whose only test ended is still live: %v", got)
	}
	r.Begin(7, "t3", "", false, at(3))
	r.End(7, "t3", false, at(4))
	if got := r.Live(); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("a set whose suite is open is not live: %v", got)
	}
	r.End(7, "/r/a", true, at(5))
	if got := r.Live(); len(got) != 0 {
		t.Fatalf("live after every suite ended: %v", got)
	}
}

func TestLiveLeavesOutASetWhoseRunnerDiedMidSuite(t *testing.T) {
	f := newFake()
	r := New(f, time.Second)
	r.SetTable("/r", map[string]models.SetTable{"a": {}, "b": {}})
	f.spawn(7, 1, at(0), "/tmp/a.test")
	r.Begin(7, "/r/a", "/r/a", true, at(1))
	r.Begin(8, "/r/b", "/r/b", true, at(1))
	if got := r.Live(); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("live = %v", got)
	}
	delete(f.born, 7)
	if got := r.Live(); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("a runner that died without ending its suite still holds its set: %v", got)
	}
	f.spawn(7, 1, at(5), "/tmp/other")
	if got := r.Live(); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("a new process with the dead runner's pid holds its set: %v", got)
	}
}

// ParentOf reads this host's process table: on Linux and on macOS (which has
// no /proc) a process this test starts has this test for its parent, this
// test has its own parent, and a pid no process holds has none.
func TestParentOfReadsTheHostsProcessTable(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("a process's parent is read on linux and darwin only")
	}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	if ppid, ok := ParentOf(uint32(cmd.Process.Pid)); !ok || ppid != uint32(os.Getpid()) {
		t.Fatalf("the parent of a process this test started is %d (%v), want this test's %d", ppid, ok, os.Getpid())
	}
	if ppid, ok := ParentOf(uint32(os.Getpid())); !ok || ppid != uint32(os.Getppid()) {
		t.Fatalf("this test's parent is %d (%v), want %d", ppid, ok, os.Getppid())
	}
	if ppid, ok := ParentOf(4000000000); ok {
		t.Fatalf("a pid no process holds has the parent %d", ppid)
	}
}

func TestOpenTestOwned(t *testing.T) {
	f := newFake()
	r := New(f, time.Second)
	f.spawn(10, 1, at(0), "/tmp/worker")
	f.spawn(20, 10, at(1), "/tmp/app")
	f.spawn(11, 1, at(0), "/tmp/worker2")

	r.SetTable("/suite", map[string]models.SetTable{
		"set-1": {
			Tests: map[string][]models.Owned{
				"test-1": {{Name: "m-1"}, {Name: "m-2"}},
				"test-2": {},
			},
		},
	})

	// Before Begin: not open.
	if name, owned, open := r.OpenTestOwned(20); open || name != "" || owned != nil {
		t.Fatalf("before Begin: got (%q, %v, %v); want (\"\", nil, false)", name, owned, open)
	}

	// Suite frame only: not inside a test.
	r.Begin(10, "suite", "/suite/set-1", true, at(1))
	if name, owned, open := r.OpenTestOwned(20); open || name != "" || owned != nil {
		t.Fatalf("suite frame: got (%q, %v, %v); want (\"\", nil, false)", name, owned, open)
	}

	// Open test-1: returns test name + fresh snapshot of owned names.
	r.Begin(10, "test-1", "/suite/set-1", false, at(2))
	name, owned, open := r.OpenTestOwned(20)
	if !open || name != "test-1" {
		t.Fatalf("inside test-1: got (%q, %v, %v); want (test-1, ..., true)", name, owned, open)
	}
	if len(owned) != 2 {
		t.Fatalf("owned len=%d (%v); want 2", len(owned), owned)
	}
	if _, ok1 := owned["m-1"]; !ok1 {
		t.Fatalf("missing m-1 in owned: %v", owned)
	}
	if _, ok2 := owned["m-2"]; !ok2 {
		t.Fatalf("missing m-2 in owned: %v", owned)
	}
	// Mutating returned snapshot must not affect subsequent calls.
	delete(owned, "m-1")
	owned["injected"] = struct{}{}
	_, ownedAgain, openAgain := r.OpenTestOwned(20)
	if !openAgain || len(ownedAgain) != 2 {
		t.Fatalf("mutation leaked into registry: %v", ownedAgain)
	}
	if _, ok := ownedAgain["m-1"]; !ok {
		t.Fatalf("m-1 missing after caller mutated previous snapshot")
	}

	// Two concurrent open tests + unattributed pid -> fails closed.
	r.Begin(11, "test-2", "/suite/set-1", false, at(3))
	if _, _, openUnattr := r.OpenTestOwned(999); openUnattr {
		t.Fatal("unattributed pid with 2 open tests must return open=false")
	}
	// Zero-mock test-2 returns open=true with nil owned map.
	name2, owned2, open2 := r.OpenTestOwned(11)
	if !open2 || name2 != "test-2" || owned2 != nil {
		t.Fatalf("zero-mock test-2: got (%q, %v, %v); want (test-2, nil, true)", name2, owned2, open2)
	}

	r.End(11, "test-2", false, at(4))
	r.End(10, "test-1", false, at(5))
	if _, _, openAfter := r.OpenTestOwned(20); openAfter {
		t.Fatal("after End: OpenTestOwned must return open=false")
	}
}
