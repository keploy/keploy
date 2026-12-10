package proxy

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// startSet is a test set staged as the replay stages it: its boundary, its
// start-up cutoff at test-1's window, and a staging from models.BaseTime of
// its start-up band (two calls recorded before the first test, as an ORM's
// start-up selects are) and test-1's own call. With exact, the proven switch
// is on and the set is served exactly, its start-up band the pool, as the
// agent serves a keploy test set (ServeExactPool).
func startSet(t *testing.T, exact bool) *MockManager {
	t.Helper()
	on := ""
	if exact {
		on = "1"
	}
	t.Setenv(provenswitch.Env, on)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(winStart(1))
	mm.SetMocksWithWindow([]*models.Mock{
		inFlightMock("boot-1", 300, 310),
		inFlightMock("boot-2", 320, 330),
		inFlightMock("own-1", 1010, 1020),
	}, nil, models.BaseTime, time.Now())
	if exact {
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-1", "boot-2"})
		if !mm.ExactServing() {
			t.Fatal("precondition: the set is not served exactly")
		}
	}
	return mm
}

// serveStart answers a call with the staged recording named name, through the
// delete door a parser consumes a per-test recording by, and reports
// whether it was served.
func serveStart(mm *MockManager, name string) bool {
	for _, mk := range mm.StagedMocks() {
		if mk.Name == name {
			return mm.DeleteFilteredMock(*mk)
		}
	}
	return false
}

func stagedNames(mm *MockManager) []string {
	var out []string
	for _, mk := range mm.StagedMocks() {
		out = append(out, mk.Name)
	}
	sort.Strings(out)
	return out
}

func modeName(exact bool) string {
	if exact {
		return "KEPLOY_PROVEN=1, served exactly"
	}
	return "KEPLOY_PROVEN off"
}

// The application dies as it starts and is started again before the set's
// first test (a replay pod's container the kubelet restarts). Its first
// instance was served the set's start-up calls; its second makes the same
// calls, and was answered nothing: each recording had been spent. Re-armed
// for the new instance, the set's start is served to it again, each
// recording once, in either state of the proven switch.
func TestANewInstanceOfTheAppIsServedTheSetsStartAgain(t *testing.T) {
	for _, exact := range []bool{false, true} {
		t.Run(modeName(exact), func(t *testing.T) {
			mm := startSet(t, exact)
			if !serveStart(mm, "boot-1") || !serveStart(mm, "boot-2") {
				t.Fatal("precondition: the first instance's start-up calls were not served")
			}
			if serveStart(mm, "boot-1") {
				t.Fatal("precondition: a start-up recording answered twice in one start")
			}
			if err := mm.RearmAppStart(); err != nil {
				t.Fatalf("RearmAppStart before any test: %v", err)
			}
			if !serveStart(mm, "boot-1") || !serveStart(mm, "boot-2") {
				t.Fatal("the new instance's start-up calls were not served: the first instance had spent them")
			}
			if serveStart(mm, "boot-1") {
				t.Fatal("the new instance was served a start-up recording twice")
			}
			if exact && !mm.ExactServing() {
				t.Fatal("the re-armed set is no longer served exactly")
			}
			// And again for a third instance.
			if err := mm.RearmAppStart(); err != nil || !serveStart(mm, "boot-1") {
				t.Fatalf("a third instance was not served the set's start (RearmAppStart: %v)", err)
			}
		})
	}
}

// A restart before any test stages the set's start as the set's staging
// staged it, through that staging's code: the same recordings in the trees,
// the start-up cutoff kept, a new staging epoch, no test fired, and what the
// first instance was served no longer counted as served.
func TestARestartBeforeAnyTestStagesTheSetsStartAsItsStagingDid(t *testing.T) {
	for _, exact := range []bool{false, true} {
		t.Run(modeName(exact), func(t *testing.T) {
			mm := startSet(t, exact)
			atStart := stagedNames(mm)
			cutoff := mm.FirstTestWindowStart()
			epoch := mm.StagingGeneration()
			isBoot1 := func(mk *models.Mock) bool { return mk.Name == "boot-1" }
			if !serveStart(mm, "boot-1") {
				t.Fatal("precondition: boot-1 was not served")
			}
			if unserved, _ := mm.HasUnservedRecording(models.HTTP, isBoot1); unserved {
				t.Fatal("precondition: boot-1 reads unserved once served")
			}
			if err := mm.RearmAppStart(); err != nil {
				t.Fatal(err)
			}
			if got := stagedNames(mm); !equalStrings(got, atStart) {
				t.Fatalf("the re-armed trees hold %v; the set's staging staged %v", got, atStart)
			}
			if got := mm.FirstTestWindowStart(); !got.Equal(cutoff) {
				t.Fatalf("the start-up cutoff moved from %v to %v", cutoff, got)
			}
			if mm.HasFirstTestFired() {
				t.Fatal("re-arming the set's start fired a test")
			}
			if mm.StagingGeneration() == epoch {
				t.Fatal("re-arming the set's start staged nothing")
			}
			if unserved, _ := mm.HasUnservedRecording(models.HTTP, isBoot1); !unserved {
				t.Fatal("boot-1 still reads served after the set's start was re-armed")
			}
		})
	}
}

// Once a test of the set has run, the set's start is not served again: what
// the test consumed is that test's, and what the start-up consumed stays
// spent. RearmAppStart says so (ErrSetStarted) and changes nothing.
func TestATestsMocksAreNeverServedAgain(t *testing.T) {
	for _, exact := range []bool{false, true} {
		t.Run(modeName(exact), func(t *testing.T) {
			mm := startSet(t, exact)
			if !serveStart(mm, "boot-1") {
				t.Fatal("precondition: boot-1 was not served")
			}
			own := inFlightMock("own-1", 1010, 1020)
			if exact {
				mm.ServeExactTest("T1", []*models.Mock{own})
			} else {
				mm.SetMocksWithWindow([]*models.Mock{own}, nil, winStart(1), winEnd(1))
			}
			if !serveStart(mm, "own-1") && !mm.DeleteFilteredMock(*own) {
				t.Fatal("precondition: test-1's own call was not served")
			}
			epoch := mm.StagingGeneration()
			if err := mm.RearmAppStart(); !errors.Is(err, ErrSetStarted) {
				t.Fatalf("RearmAppStart after a test ran: %v, want ErrSetStarted", err)
			}
			if mm.StagingGeneration() != epoch {
				t.Fatal("a refused re-arm staged the set again")
			}
			if serveStart(mm, "own-1") || mm.DeleteFilteredMock(*own) {
				t.Fatal("test-1's own recording was served again")
			}
			if serveStart(mm, "boot-1") {
				t.Fatal("a start-up recording the set's start consumed was served again after a test ran")
			}
		})
	}
}

// With no test set's start staged there is nothing to serve again: a
// manager that never staged one, and one between a session's reset and its
// set's staging.
func TestNoSetStartIsServedAgainWhereNoneIsStaged(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	if err := mm.RearmAppStart(); !errors.Is(err, ErrNoSetStart) {
		t.Fatalf("a manager that staged nothing: %v, want ErrNoSetStart", err)
	}
	staged := startSet(t, false)
	staged.ResetForReplaySession()
	if err := staged.RearmAppStart(); !errors.Is(err, ErrNoSetStart) {
		t.Fatalf("a session reset before its set is staged: %v, want ErrNoSetStart", err)
	}
}

// A replay connection's process is handed to BeforeServing, with the re-arm
// of the manager that serves it, before the connection is served; the
// re-arm reaches that manager. A recording's connections are not handed.
func TestBeforeServingIsHandedAReplayConnectionsProcess(t *testing.T) {
	type call struct {
		proc Process
		set  uint64
		err  error
	}
	calls := make(chan call, 4)
	BeforeServing = func(proc Process, _ uint32, set uint64, rearm func() error) { calls <- call{proc, set, rearm()} }
	t.Cleanup(func() { BeforeServing = nil })

	upstream, _, _ := echoUpstream(t)
	dest := ipv4Dest(t, upstream)
	dest.KernelPid, dest.AgentNsPid = 9999, 4242
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	p := New(zap.NewNop(), fakeDestInfo{dest: dest}, cfg)
	p.nsswitchData = []byte("preseeded-by-test")
	if err := p.Mock(context.Background(), models.OutgoingOptions{Mocking: true}); err != nil {
		t.Fatal(err)
	}
	connect := func() call {
		app, src := acceptedConn(t)
		done := make(chan error, 1)
		go func() { done <- p.handleConnection(context.Background(), src) }()
		c := awaitEvent(t, calls, "the connection's process handed to BeforeServing")
		_ = app.Close()
		_ = awaitEvent(t, done, "handleConnection returning once the application closed") // only that it returned
		return c
	}
	if c := connect(); c.proc != (Process{Pid: 4242, KernelPid: 9999}) || !errors.Is(c.err, ErrNoSetStart) {
		t.Fatalf("handed %+v, re-arm %v; want the connection's process, and ErrNoSetStart before the set is staged", c.proc, c.err)
	}
	p.getMockManager().SetMocksWithWindow([]*models.Mock{inFlightMock("boot-1", 300, 310)}, nil, models.BaseTime, time.Now())
	first := connect()
	if first.err != nil {
		t.Fatalf("the re-arm of a staged set's start: %v", first.err)
	}
	if want := p.getMockManager().setGen.Load(); first.set != want {
		t.Fatalf("the connection is handed set %d; want the serving manager's, %d", first.set, want)
	}
	// Within the set the number holds: after a re-arm, and after a
	// re-registration of the set's mocks (a Mock without StartsTestSet and
	// its staging), so a restart within the set is told as one.
	if again := connect(); again.set != first.set {
		t.Fatalf("a connection after the set's re-arm is handed set %d; want the same set, %d", again.set, first.set)
	}
	if err := p.Mock(context.Background(), models.OutgoingOptions{Mocking: true}); err != nil {
		t.Fatal(err)
	}
	p.getMockManager().SetMocksWithWindow([]*models.Mock{inFlightMock("boot-1", 300, 310)}, nil, models.BaseTime, time.Now())
	if again := connect(); again.set != first.set {
		t.Fatalf("a connection after a re-registration of the set's mocks is handed set %d; want the same set, %d", again.set, first.set)
	}
	// The next test set: its number moves, so an instance of the
	// application that started in the set before is told apart.
	if err := p.Mock(context.Background(), models.OutgoingOptions{Mocking: true, StartsTestSet: true}); err != nil {
		t.Fatal(err)
	}
	p.getMockManager().SetMocksWithWindow([]*models.Mock{inFlightMock("boot-1", 300, 310)}, nil, models.BaseTime, time.Now())
	if next := connect(); next.set == first.set || next.set == 0 || next.err != nil {
		t.Fatalf("the next set's connection is handed set %d (the set before's was %d), re-arm %v; want another set, re-armed", next.set, first.set, next.err)
	}

	isolateGlobalSyncMock(t)
	rec := New(zap.NewNop(), fakeDestInfo{dest: dest}, config.New())
	rec.nsswitchData = []byte("preseeded-by-test")
	if err := rec.Record(context.Background(), make(chan *models.Mock, 16), models.OutgoingOptions{DisableMysqlAutoDetect: true}); err != nil {
		t.Fatal(err)
	}
	app, src := acceptedConn(t)
	done := make(chan error, 1)
	go func() { done <- rec.handleConnection(context.Background(), src) }()
	_ = app.Close()
	_ = awaitEvent(t, done, "a recording's handleConnection returning") // only that it returned
	select {
	case c := <-calls:
		t.Fatalf("a recording's connection was handed to BeforeServing: %+v", c.proc)
	default:
	}
}

// BeforeServing is called before anything of the connection is served: in
// serveConnection, once its session is read, and before the parsers start.
func TestBeforeServingComesBeforeTheParsers(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "proxy.go", nil, 0)
	if err != nil {
		t.Fatalf("parse proxy.go: %v", err)
	}
	var serveConn *ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "serveConnection" && fd.Recv != nil {
			serveConn = fd
		}
	}
	if serveConn == nil {
		t.Fatal("Proxy.serveConnection not found in proxy.go")
	}
	at := map[string][]token.Pos{}
	ast.Inspect(serveConn.Body, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
				at[sel.Sel.Name] = append(at[sel.Sel.Name], c.Pos())
			}
		}
		return true
	})
	before := at["beforeServing"]
	if len(before) != 1 {
		t.Fatalf("serveConnection calls beforeServing %d time(s), want once", len(before))
	}
	if gs := at["getSession"]; len(gs) == 0 || gs[0] > before[0] {
		t.Fatal("beforeServing must come once the connection's session is read")
	}
	for _, name := range []string{"WithContext", "NoteOriginIn", "Get"} {
		for _, pos := range at[name] {
			if pos < before[0] {
				t.Fatalf("serveConnection calls %s before beforeServing: the connection is served before a new instance of the application is told", name)
			}
		}
	}
}

// A carry-over recording the first instance consumed as it started (a
// server push its start-up read: bootTaken) is consumed once per start; the
// new instance's start is staged with it again, and it is served again.
func TestANewInstanceIsServedTheCarryOverItsEarlierInstanceConsumed(t *testing.T) {
	defer models.RegisterCarryOver(models.HTTP, func(m *models.Mock) bool { return m.Name == "push-1" })()
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(winStart(1))
	mm.SetMocksWithWindow([]*models.Mock{inFlightMock("push-1", 300, 310), inFlightMock("own-1", 1010, 1020)}, nil, models.BaseTime, time.Now())
	if !serveStart(mm, "push-1") {
		t.Fatal("precondition: the first instance was not served its start-up push")
	}
	if !mm.bootConsumed(inFlightMock("push-1", 300, 310)) {
		t.Fatal("precondition: the start-up push is not recorded as consumed as the application started")
	}
	if err := mm.RearmAppStart(); err != nil {
		t.Fatal(err)
	}
	if !serveStart(mm, "push-1") {
		t.Fatal("the new instance was not served the start-up push its earlier instance consumed")
	}
}

// Every stateful cursor starts over for the new instance, as the agent starts
// them over at the set's staging: a sequence the earlier instance's start-up
// walked (a reusable one, which a staging alone keeps) answers the new one
// from its first recorded response.
func TestANewInstanceWalksTheSetsSequencesFromTheirStart(t *testing.T) {
	mm := startSet(t, false)
	const key = "GET /config"
	mm.AdvanceMockCursor(key, 0, 2)
	if got := mm.MockCursorIndex(key, 2); got != 1 {
		t.Fatalf("precondition: the earlier instance's walk left the cursor at %d, want 1", got)
	}
	if err := mm.RearmAppStart(); err != nil {
		t.Fatal(err)
	}
	if got := mm.MockCursorIndex(key, 2); got != 0 {
		t.Fatalf("the new instance's walk starts at %d; want 0, its first recorded response", got)
	}
}

// Under the proven switch, what the earlier instance's start-up bound is not
// the new one's: a new variable set begins, as at the set's Mock, so the new
// instance's start-up binds anew; and the learn step begins a new set with
// it when the Proxy re-arms.
func TestANewInstanceBindsItsStartUpAnew(t *testing.T) {
	mm := startSet(t, true)
	if _, ok := mm.vars.Bind(models.VariableBinding{Name: "session", Value: "from-the-earlier-instance"}); !ok {
		t.Fatal("precondition: the earlier instance's start-up did not bind")
	}
	began := false
	if err := mm.rearmAppStart(func() error { began = true; return nil }, 0); err != nil {
		t.Fatal(err)
	}
	if b, ok := mm.vars.Lookup("session"); ok {
		t.Fatalf("the new instance reads the earlier instance's binding %+v", b)
	}
	if !began {
		t.Fatal("the learn step's new set was not begun")
	}
	if _, ok := mm.vars.Bind(models.VariableBinding{Name: "session", Value: "the-new-instance's"}); !ok {
		t.Fatal("the new instance's start-up could not bind its own value")
	}
}

// The Proxy's re-arm begins the learn step's new set, under the proven
// switch, on the tracker the connections are served with.
func TestTheProxysReArmBeginsTheLearnStepsNewSet(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	p := New(zap.NewNop(), fakeDestInfo{}, cfg)
	p.nsswitchData = []byte("preseeded-by-test")
	if err := p.Mock(context.Background(), models.OutgoingOptions{Mocking: true}); err != nil {
		t.Fatal(err)
	}
	p.getMockManager().SetMocksWithWindow([]*models.Mock{inFlightMock("boot-1", 300, 310)}, nil, models.BaseTime, time.Now())
	before := p.learnTracker.SetAt()
	var err error
	BeforeServing = func(_ Process, _ uint32, _ uint64, rearm func() error) { err = rearm() }
	t.Cleanup(func() { BeforeServing = nil })
	p.beforeServing(Process{Pid: 1}, 0)
	if err != nil {
		t.Fatalf("the Proxy's re-arm: %v", err)
	}
	if p.learnTracker.SetAt() == before {
		t.Fatal("the Proxy's re-arm did not begin the learn step's new set")
	}
}

// Served exactly as the agent serves a keploy test set: the background rules
// staged around the set's staging (StageExactBackground, ServeExactBackground)
// and a worker scope beside the pool. The new instance is served the set's
// start again, and the rules and the worker scope stay as they were.
func TestANewInstanceIsServedTheSetsStartUnderTheBackgroundRules(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(winStart(1))
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.StageExactBackground(models.RecordedWithS12Routing)
	mm.SetMocksWithWindow([]*models.Mock{
		inFlightMock("boot-1", 300, 310),
		inFlightMock("w-poll", 340, 350),
		inFlightMock("own-1", 1010, 1020),
	}, nil, models.BaseTime, time.Now())
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"boot-1"}, []string{"w-poll"})
	mm.ServeExactWorker([]string{"w-poll"})
	mm.ServeExactPool(models.PoolKeyNone, []string{"boot-1"})
	if !serveStart(mm, "boot-1") || serveStart(mm, "boot-1") {
		t.Fatal("precondition: the earlier instance was not served boot-1 once")
	}
	if err := mm.RearmAppStart(); err != nil {
		t.Fatal(err)
	}
	if !serveStart(mm, "boot-1") {
		t.Fatal("the new instance was not served boot-1 under the background rules")
	}
	if mm.exact.bg.Load() == nil || mm.exact.worker.Load() == nil {
		t.Fatal("the re-arm let the background rules or the worker scope go")
	}
}

// With the switch off, a set served under the background rules spends a
// pool recording the application consumes as it starts
// (consumeUnsetBackground), so a call of it that races into the first test
// is not answered twice. The new instance's start is the set's start afresh:
// a recording the earlier instance spent as it started, which the new one
// first calls once the first test opened (an index build racing into it), is
// served to it there, as it is after the set's own staging.
func TestANewInstanceIsServedTheSetsBackgroundUnspentWithTheSwitchOff(t *testing.T) {
	for _, rearmed := range []bool{false, true} {
		name := "the set's staging"
		if rearmed {
			name = "re-armed after the earlier instance spent it"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedStartupCutoff(winStart(1))
			mm.StageExactBackground(models.RecordedWithS12Routing)
			mm.SetMocksWithWindow([]*models.Mock{
				inFlightMock("boot-1", 300, 310),
				inFlightMock("own-1", 1010, 1020),
			}, nil, models.BaseTime, time.Now())
			mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"boot-1"}, nil)
			if mm.ExactServing() {
				t.Fatal("precondition: with the switch off no exact view serves the set")
			}
			if rearmed {
				if !serveStart(mm, "boot-1") {
					t.Fatal("precondition: the earlier instance was not served boot-1 as it started")
				}
				if !mm.exact.bg.Load().isSpent("boot-1") {
					t.Fatal("precondition: the earlier instance's start did not spend boot-1 for the background")
				}
				if err := mm.RearmAppStart(); err != nil {
					t.Fatal(err)
				}
				if mm.exact.bg.Load().isSpent("boot-1") {
					t.Fatal("the re-armed start kept the earlier instance's spend of boot-1")
				}
			}
			// The first test opens before the instance calls boot-1.
			mm.SetScopeMocks([]*models.Mock{inFlightMock("boot-1", 300, 310), inFlightMock("own-1", 1010, 1020)}, nil, true)
			if !serveStart(mm, "boot-1") {
				t.Fatal("boot-1, called once the first test opened, was refused")
			}
			if serveStart(mm, "boot-1") {
				t.Fatal("boot-1 was answered twice")
			}
		})
	}
}

// No test opens between a re-arm's check and its staging: whichever way a
// test opens (a test's window staged, or opened with its variables, in three
// tiers, a keploy mock replay scope, an exact test served, opened, or
// opened beside others) while the re-arm runs, it waits for it, and opens on
// the re-armed set.
func TestNoTestOpensWhileTheSetsStartIsStagedAgain(t *testing.T) {
	own := func() *models.Mock { return inFlightMock("own-1", 1010, 1020) }
	for name, tc := range map[string]struct {
		exact bool
		open  func(mm *MockManager)
	}{
		"SetMocksWithWindow": {false, func(mm *MockManager) {
			mm.SetMocksWithWindow([]*models.Mock{own()}, nil, winStart(1), winEnd(1))
		}},
		"OpenTestWithWindow": {false, func(mm *MockManager) {
			mm.OpenTestWithWindow([]*models.Mock{own()}, nil, winStart(1), winEnd(1), nil)
		}},
		"SetMocksWithWindowThreeTier": {false, func(mm *MockManager) {
			mm.SetMocksWithWindowThreeTier([]*models.Mock{own()}, nil, nil, winStart(1), winEnd(1))
		}},
		"SetScopeMocks":  {false, func(mm *MockManager) { mm.SetScopeMocks([]*models.Mock{own()}, nil, true) }},
		"ServeExactTest": {true, func(mm *MockManager) { mm.ServeExactTest("T1", []*models.Mock{own()}) }},
		"OpenExactTest":  {true, func(mm *MockManager) { mm.OpenExactTest("T1", []*models.Mock{own()}, nil) }},
		"OpenExactTestConcurrent": {true, func(mm *MockManager) {
			mm.OpenExactTestConcurrent("T1", []*models.Mock{own()}, nil, nil)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			mm := startSet(t, tc.exact)
			inRearm, release := make(chan struct{}), make(chan struct{})
			mm.testHookRearm = func() { close(inRearm); <-release }
			rearmed := make(chan error, 1)
			go func() { rearmed <- mm.RearmAppStart() }()
			<-inRearm
			opened := make(chan struct{})
			go func() { tc.open(mm); close(opened) }()
			select {
			case <-opened:
				t.Fatal("a test opened while the set's start was being staged again")
			case <-time.After(50 * time.Millisecond):
			}
			close(release)
			if err := <-rearmed; err != nil {
				t.Fatalf("the re-arm: %v", err)
			}
			<-opened
			if !mm.HasFirstTestFired() {
				t.Fatal("the test did not open once the re-arm was done")
			}
			if err := mm.RearmAppStart(); !errors.Is(err, ErrSetStarted) {
				t.Fatalf("a re-arm once the test opened: %v, want ErrSetStarted", err)
			}
		})
	}
}

// Under the proven switch the replay begins a test on the learn step (its
// capture window) before it stages the test's mocks: a re-arm then is
// refused, and the test stays begun.
func TestARestartOnceATestsCaptureBeganIsRefused(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	p := New(zap.NewNop(), fakeDestInfo{}, cfg)
	p.nsswitchData = []byte("preseeded-by-test")
	if err := p.Mock(context.Background(), models.OutgoingOptions{Mocking: true}); err != nil {
		t.Fatal(err)
	}
	p.getMockManager().SetMocksWithWindow([]*models.Mock{inFlightMock("boot-1", 300, 310)}, nil, models.BaseTime, time.Now())
	p.BeginTestCaseCapture()
	var err error
	BeforeServing = func(_ Process, _ uint32, _ uint64, rearm func() error) { err = rearm() }
	t.Cleanup(func() { BeforeServing = nil })
	p.beforeServing(Process{Pid: 1}, 0)
	if !errors.Is(err, ErrSetStarted) {
		t.Fatalf("a re-arm once test-1's capture began: %v, want ErrSetStarted", err)
	}
	if _, open, began := p.learnTracker.State(); !open || !began {
		t.Fatalf("the re-arm ended the begun test on the learn step (open %v, began %v)", open, began)
	}
}

// A test worker's manager is re-armed without the learn step, which is the
// run's and follows no worker's tests: the tracker stays as it was.
func TestAWorkersReArmLeavesTheLearnStepAlone(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	p := New(zap.NewNop(), fakeDestInfo{}, cfg)
	p.nsswitchData = []byte("preseeded-by-test")
	if err := p.Mock(context.Background(), models.OutgoingOptions{Mocking: true}); err != nil {
		t.Fatal(err)
	}
	if err := p.SetMocksWithWindow(context.Background(), []*models.Mock{inFlightMock("boot-1", 300, 310)}, nil, models.BaseTime, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ServeInstance(1); err != nil {
		t.Fatal(err)
	}
	before := p.learnTracker.SetAt()
	// The worker's own count, apart from the run's.
	worker := p.instanceManager(1)
	worker.setGen.Add(5)
	var err error
	var handed uint64
	var handedWorker uint32
	BeforeServing = func(_ Process, w uint32, set uint64, rearm func() error) { handedWorker, handed, err = w, set, rearm() }
	t.Cleanup(func() { BeforeServing = nil })
	p.beforeServing(Process{Pid: 1}, 1)
	if err != nil {
		t.Fatalf("the worker's re-arm: %v", err)
	}
	if want := worker.setGen.Load(); handed != want || handed == p.getMockManager().setGen.Load() || handedWorker != 1 {
		t.Fatalf("a worker's connection is handed worker %d, set %d; want worker 1 and its manager's set, %d", handedWorker, handed, want)
	}
	if p.learnTracker.SetAt() != before {
		t.Fatal("a worker's re-arm began the run's learn step's new set")
	}
}

// A keploy mock replay scope open is a test running: no set's start is
// served again then.
func TestAReArmIsRefusedWhileAScopeRuns(t *testing.T) {
	mm := startSet(t, false)
	mm.SetScopeMocks([]*models.Mock{inFlightMock("own-1", 1010, 1020)}, nil, true)
	if err := mm.RearmAppStart(); !errors.Is(err, ErrSetStarted) {
		t.Fatalf("a re-arm while a scope runs: %v, want ErrSetStarted", err)
	}
}

// A re-arm decided in one test set does not re-arm another's: once the
// manager moved to the next set, it says there is no set's start to serve
// again for it.
func TestAReArmDecidedInAnotherSetIsRefused(t *testing.T) {
	mm := startSet(t, false)
	set := mm.setGen.Load()
	if err := mm.rearmAppStart(nil, set+1); !errors.Is(err, ErrNoSetStart) {
		t.Fatalf("a re-arm decided in another set: %v, want ErrNoSetStart", err)
	}
	if err := mm.rearmAppStart(nil, set); err != nil {
		t.Fatalf("a re-arm decided in the manager's set: %v", err)
	}
}

// The build may decide while the proxy moves on (it waits on another
// connection's re-arm): a re-arm decided about one manager's set does not
// re-arm another's. Once the next set began, it re-arms nothing of it; once
// the worker that served the connection ended, it says so; once the run's
// manager was replaced, it re-arms nothing either.
func TestAReArmDecidedBeforeTheProxyMovedOnReArmsNothing(t *testing.T) {
	newProxy := func(t *testing.T) *Proxy {
		cfg := config.New()
		cfg.Agent.Mode = models.MODE_TEST
		p := New(zap.NewNop(), fakeDestInfo{}, cfg)
		p.nsswitchData = []byte("preseeded-by-test")
		if err := p.Mock(context.Background(), models.OutgoingOptions{Mocking: true}); err != nil {
			t.Fatal(err)
		}
		if err := p.SetMocksWithWindow(context.Background(), []*models.Mock{inFlightMock("boot-1", 300, 310)}, nil, models.BaseTime, time.Now()); err != nil {
			t.Fatal(err)
		}
		return p
	}
	decideAfter := func(t *testing.T, p *Proxy, inst uint32, meanwhile func()) error {
		var err error
		BeforeServing = func(_ Process, _ uint32, _ uint64, rearm func() error) { meanwhile(); err = rearm() }
		t.Cleanup(func() { BeforeServing = nil })
		p.beforeServing(Process{Pid: 1}, inst)
		return err
	}
	t.Run("the next set began", func(t *testing.T) {
		p := newProxy(t)
		var epoch uint64
		err := decideAfter(t, p, 0, func() {
			if err := p.Mock(context.Background(), models.OutgoingOptions{Mocking: true, StartsTestSet: true}); err != nil {
				t.Fatal(err)
			}
			if err := p.SetMocksWithWindow(context.Background(), []*models.Mock{inFlightMock("boot-1", 300, 310)}, nil, models.BaseTime, time.Now()); err != nil {
				t.Fatal(err)
			}
			epoch = p.getMockManager().StagingGeneration()
		})
		if !errors.Is(err, ErrNoSetStart) {
			t.Fatalf("a re-arm decided in the set before: %v, want ErrNoSetStart", err)
		}
		if p.getMockManager().StagingGeneration() != epoch {
			t.Fatal("a re-arm decided in the set before re-staged the next set's start")
		}
	})
	t.Run("the worker ended", func(t *testing.T) {
		p := newProxy(t)
		if _, err := p.ServeInstance(1); err != nil {
			t.Fatal(err)
		}
		err := decideAfter(t, p, 1, func() {
			if err := p.StopServingInstance(1); err != nil {
				t.Fatal(err)
			}
		})
		if err == nil || !strings.Contains(err.Error(), "is not served") {
			t.Fatalf("a re-arm of a worker that ended: %v, want the worker not served", err)
		}
	})
	t.Run("the worker was served again", func(t *testing.T) {
		p := newProxy(t)
		if _, err := p.ServeInstance(1); err != nil {
			t.Fatal(err)
		}
		var again *MockManager
		var epoch uint64
		err := decideAfter(t, p, 1, func() {
			if err := p.StopServingInstance(1); err != nil {
				t.Fatal(err)
			}
			if _, err := p.ServeInstance(1); err != nil {
				t.Fatal(err)
			}
			again = p.instanceManager(1)
			epoch = again.StagingGeneration()
		})
		if !errors.Is(err, ErrNoSetStart) {
			t.Fatalf("a re-arm decided about the worker's earlier manager: %v, want ErrNoSetStart", err)
		}
		if again.StagingGeneration() != epoch {
			t.Fatal("the worker's new manager was re-staged for a decision about its earlier one")
		}
	})
	t.Run("the run's manager was replaced", func(t *testing.T) {
		p := newProxy(t)
		var replacement *MockManager
		var epoch uint64
		err := decideAfter(t, p, 0, func() {
			replacement = p.shareWindows(NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop()))
			p.setMockManager(replacement)
			if err := p.SetMocksWithWindow(context.Background(), []*models.Mock{inFlightMock("boot-1", 300, 310)}, nil, models.BaseTime, time.Now()); err != nil {
				t.Fatal(err)
			}
			epoch = replacement.StagingGeneration()
		})
		if !errors.Is(err, ErrNoSetStart) {
			t.Fatalf("a re-arm of a manager replaced meanwhile: %v, want ErrNoSetStart", err)
		}
		if replacement.StagingGeneration() != epoch {
			t.Fatal("the replacement was re-staged for a decision about the manager it replaced")
		}
	})
	t.Run("a worker began to be served", func(t *testing.T) {
		p := newProxy(t)
		run := p.getMockManager()
		epoch := run.StagingGeneration()
		err := decideAfter(t, p, 0, func() {
			if _, err := p.ServeInstance(1); err != nil {
				t.Fatal(err)
			}
		})
		if !errors.Is(err, errNoWorkerInstance) {
			t.Fatalf("a re-arm decided before a worker was served: %v, want no worker instance", err)
		}
		if run.StagingGeneration() != epoch {
			t.Fatal("the run's manager was re-staged for a connection it no longer serves")
		}
	})
}

// A connection with no manager to serve it (no worker instance while workers
// are served) is handed set 0, and its rearm says why, whatever the proxy
// does meanwhile.
func TestAConnectionWithNoManagerIsHandedNoSet(t *testing.T) {
	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	p := New(zap.NewNop(), fakeDestInfo{}, cfg)
	p.nsswitchData = []byte("preseeded-by-test")
	if err := p.Mock(context.Background(), models.OutgoingOptions{Mocking: true}); err != nil {
		t.Fatal(err)
	}
	if err := p.SetMocksWithWindow(context.Background(), []*models.Mock{inFlightMock("boot-1", 300, 310)}, nil, models.BaseTime, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ServeInstance(1); err != nil {
		t.Fatal(err)
	}
	var set uint64
	var err error
	BeforeServing = func(_ Process, _ uint32, s uint64, rearm func() error) {
		set = s
		p.endInstances()
		err = rearm()
	}
	t.Cleanup(func() { BeforeServing = nil })
	p.beforeServing(Process{Pid: 1}, 0)
	if set != 0 || !errors.Is(err, errNoWorkerInstance) {
		t.Fatalf("a connection no manager serves is handed set %d, re-arm %v; want 0 and no worker instance", set, err)
	}
}

// A per-test-tagged recording answered while the first app instance started
// must not remain in setServed across RearmAppStart, or the ownership summary
// would report the re-armed second instance's serve as served twice.
func TestRearmAppStartResetsSetServedForOwnershipSummary(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	mm := NewMockManager(nil, nil, zap.New(core))
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()

	m := inFlightMock("boot-pertest-1", 300, 310)
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, time.Unix(2000, 0))

	if err := mm.flagMockAsUsed(models.MockState{Name: m.Name, Lifetime: models.LifetimePerTest}, 0); err != nil {
		t.Fatalf("first start serve: %v", err)
	}
	if err := mm.RearmAppStart(); err != nil {
		t.Fatalf("RearmAppStart: %v", err)
	}
	if err := mm.flagMockAsUsed(models.MockState{Name: m.Name, Lifetime: models.LifetimePerTest}, 0); err != nil {
		t.Fatalf("re-armed start serve: %v", err)
	}
	mm.logSetOwnership()

	var summary map[string]any
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "window ownership summary for the test set") {
			summary = entry.ContextMap()
			break
		}
	}
	if summary == nil {
		t.Fatal("missing window ownership summary log entry")
	}
	if got := summary["per_test_recordings_served"]; got != int64(1) {
		t.Fatalf("per_test_recordings_served=%v, want 1", got)
	}
	if got := summary["per_test_serves"]; got != int64(1) {
		t.Fatalf("per_test_serves=%v, want 1", got)
	}
	if got := summary["per_test_recordings_served_twice_or_more"]; got != int64(0) {
		t.Fatalf("per_test_recordings_served_twice_or_more=%v, want 0", got)
	}
}

func TestRearmAppStart_BootEpochGate(t *testing.T) {
	type bootEpochGate interface {
		SetRearmRequiresBootEpoch(bool)
	}
	gate, ok := any((*MockManager)(nil)).(bootEpochGate)
	if !ok {
		t.Fatalf("*MockManager does not satisfy bootEpochGate capability interface")
	}

	makeBootMock := func(name string, reqSec int, epoch string) *models.Mock {
		m := inFlightMock(name, reqSec, reqSec+1)
		if epoch != "" {
			if m.Spec.Metadata == nil {
				m.Spec.Metadata = map[string]string{}
			}
			m.Spec.Metadata[models.BootEpochMetadataKey] = epoch
		}
		return m
	}

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			cutoff := pms(1000)
			end := pms(2000)

			// 1. Gate OFF (default): untagged mocks still re-arm.
			gate.SetRearmRequiresBootEpoch(false)
			t.Cleanup(func() { gate.SetRearmRequiresBootEpoch(false) })
			{
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(cutoff)
				mm.SetMocksWithWindow([]*models.Mock{makeBootMock("u0", 300, "")}, nil, models.BaseTime, end)
				if err := mm.RearmAppStart(); err != nil {
					t.Fatalf("gate off on untagged band: got %v, want nil", err)
				}
			}

			// 2. Gate ON: untagged 2-boot band returns ErrStartupNotMultiBoot and does not re-stage.
			gate.SetRearmRequiresBootEpoch(true)
			{
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(cutoff)
				mm.SetMocksWithWindow([]*models.Mock{
					makeBootMock("u0", 300, ""),
					makeBootMock("u1", 400, ""),
				}, nil, models.BaseTime, end)
				genBefore := mm.StagingGeneration()
				err := mm.RearmAppStart()
				if !errors.Is(err, ErrStartupNotMultiBoot) {
					t.Fatalf("gate on untagged 2-boot: got %v, want ErrStartupNotMultiBoot", err)
				}
				var marker interface{ StartupNotMultiBoot() bool }
				if !errors.As(err, &marker) || !marker.StartupNotMultiBoot() {
					t.Fatalf("ErrStartupNotMultiBoot missing StartupNotMultiBoot marker interface: %T", err)
				}
				if mm.StagingGeneration() != genBefore {
					t.Fatalf("untagged 2-boot re-staged despite ErrStartupNotMultiBoot")
				}
			}

			// 3. Gate ON: epoch-0-only band (e.g. init + app container, each single boot) is refused.
			{
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(cutoff)
				mm.SetMocksWithWindow([]*models.Mock{
					makeBootMock("init0", 300, "0"),
					makeBootMock("app0", 400, "0"),
				}, nil, models.BaseTime, end)
				genBefore := mm.StagingGeneration()
				if err := mm.RearmAppStart(); !errors.Is(err, ErrStartupNotMultiBoot) {
					t.Fatalf("gate on epoch-0-only band: got %v, want ErrStartupNotMultiBoot", err)
				}
				if mm.StagingGeneration() != genBefore {
					t.Fatalf("epoch-0-only band re-staged despite ErrStartupNotMultiBoot")
				}
			}

			// 4. Gate ON: positive boot epoch strictly AFTER startup cutoff is refused.
			{
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(cutoff)
				mm.SetMocksWithWindow([]*models.Mock{
					makeBootMock("boot0", 300, "0"),
					makeBootMock("post1", 1200, "1"),
				}, nil, models.BaseTime, end)
				if err := mm.RearmAppStart(); !errors.Is(err, ErrStartupNotMultiBoot) {
					t.Fatalf("gate on post-cutoff epoch-1 only: got %v, want ErrStartupNotMultiBoot", err)
				}
			}

			// 5. Gate ON: pre-cutoff positive boot epoch ("0" + "1") re-arms cleanly.
			{
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.SeedStartupCutoff(cutoff)
				mm.SetMocksWithWindow([]*models.Mock{
					makeBootMock("boot0", 300, "0"),
					makeBootMock("boot1", 400, "1"),
				}, nil, models.BaseTime, end)
				genBefore := mm.StagingGeneration()
				if err := mm.RearmAppStart(); err != nil {
					t.Fatalf("gate on pre-cutoff tagged multi-boot: got %v, want nil", err)
				}
				if mm.StagingGeneration() == genBefore {
					t.Fatalf("tagged multi-boot did not advance StagingGeneration on re-arm")
				}
			}

			// 6. Gate ON: ErrNoSetStart (unstaged) and ErrSetStarted (post-test
			// window on an untagged set) take precedence over ErrStartupNotMultiBoot.
			{
				mmUnstaged := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mmUnstaged.Close)
				if err := mmUnstaged.RearmAppStart(); !errors.Is(err, ErrNoSetStart) {
					t.Fatalf("gate on unstaged manager: got %v, want ErrNoSetStart", err)
				}

				mmStarted := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mmStarted.Close)
				mmStarted.ResetForReplaySession()
				mmStarted.SeedStartupCutoff(cutoff)
				mmStarted.SetMocksWithWindow([]*models.Mock{makeBootMock("u0", 300, "")}, nil, models.BaseTime, end)
				mmStarted.SetMocksWithWindow(nil, nil, cutoff, end)
				if err := mmStarted.RearmAppStart(); !errors.Is(err, ErrSetStarted) {
					t.Fatalf("gate on started untagged set: got %v, want ErrSetStarted", err)
				}
			}

			// 7. Gate ON: when the only pre-cutoff positive boot epoch lives in
			// an off-heap UnfilteredWindow (DiskMocks), RearmAppStart still sees
			// MaxStartupBootEpoch > 0 and re-arms cleanly.
			{
				disk, err := NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
				if err != nil {
					t.Fatalf("NewDiskMocksWithBudget: %v", err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetSortByReqTime()
				if err := disk.Add(makeBootMock("disk-boot1", 400, "1")); err != nil {
					t.Fatalf("disk.Add: %v", err)
				}
				disk.Finalize()
				win, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
				if err != nil {
					t.Fatalf("NewUnfilteredWindow: %v", err)
				}
				mmWin := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mmWin.Close)
				mmWin.ResetForReplaySession()
				mmWin.SetUnfilteredWindow(win)
				mmWin.SeedStartupCutoff(cutoff)
				mmWin.SetMocksWithWindow([]*models.Mock{makeBootMock("mem-boot0", 300, "0")}, nil, models.BaseTime, end)
				genBefore := mmWin.StagingGeneration()
				if err := mmWin.RearmAppStart(); err != nil {
					t.Fatalf("gate on windowed pre-cutoff tagged multi-boot: got %v, want nil", err)
				}
				if mmWin.StagingGeneration() == genBefore {
					t.Fatalf("windowed tagged multi-boot did not advance StagingGeneration on re-arm")
				}
			}
		})
	}
}

func TestRearmAppStart_BootEpochGateRetiresConsumedSingleBootKeys(t *testing.T) {
	makeHTTPBootMock := func(name, url string, status, reqSec int, epoch string) *models.Mock {
		ts := pms(reqSec)
		md := map[string]string{
			"type":                     "mocks",
			models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
		}
		if epoch != "" {
			md[models.BootEpochMetadataKey] = epoch
		}
		return &models.Mock{
			Version:      models.GetVersion(),
			Kind:         models.HTTP,
			Name:         name,
			TestModeInfo: models.TestModeInfo{IsFiltered: true},
			Spec: models.MockSpec{
				Metadata:         md,
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("GET"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        url,
					Header:     map[string]string{"Host": "upstream.local"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: status,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"mock":"` + name + `"}`,
				},
			},
		}
	}

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			cutoff := pms(1000)
			end := pms(2000)

			stage := func(t *testing.T, mocks ...*models.Mock) *MockManager {
				t.Helper()
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedStartupCutoff(cutoff)
				mm.SetMocksWithWindow(mocks, nil, models.BaseTime, end)
				if provenswitch.On() {
					names := make([]string, 0, len(mocks))
					for _, mk := range mocks {
						names = append(names, mk.Name)
					}
					mm.ServeExactPool(models.PoolKeyNone, names)
				}
				return mm
			}

			// 1. Gate ON: /schema/version has only epoch-0 mocks (init-schema + app-schema)
			// while /boot-config is multi-boot (epoch 0 + epoch 1).
			// Consuming init-schema on boot 1 retires it across re-arms so boot 2 sees
			// app-schema rather than init-schema, while multi-boot boot2-200 re-arms.
			(*MockManager)(nil).SetRearmRequiresBootEpoch(true)
			t.Cleanup(func() { (*MockManager)(nil).SetRearmRequiresBootEpoch(false) })
			{
				mm := stage(t,
					makeHTTPBootMock("init-schema", "http://upstream.local/schema/version", 201, 300, "0"),
					makeHTTPBootMock("app-schema", "http://upstream.local/schema/version", 200, 320, "0"),
					makeHTTPBootMock("boot1-500", "http://upstream.local/boot-config", 500, 310, "0"),
					makeHTTPBootMock("boot2-200", "http://upstream.local/boot-config", 200, 340, "1"),
				)
				if !serveStart(mm, "init-schema") || !serveStart(mm, "boot2-200") {
					t.Fatal("precondition: boot 1 failed to consume init-schema and boot2-200")
				}
				if err := mm.RearmAppStart(); err != nil {
					t.Fatalf("first RearmAppStart: %v", err)
				}
				if serveStart(mm, "init-schema") {
					t.Fatal("consumed single-boot key init-schema was re-armed despite max boot_epoch 0")
				}
				if !serveStart(mm, "app-schema") {
					t.Fatal("unconsumed single-boot key app-schema was lost across re-arm")
				}
				if !serveStart(mm, "boot2-200") {
					t.Fatal("multi-boot key boot2-200 was not re-armed on first restart")
				}

				// Second restart in the same set: both retired single-boot mocks stay
				// retired while multi-boot boot2-200 re-arms again.
				if err := mm.RearmAppStart(); err != nil {
					t.Fatalf("second RearmAppStart: %v", err)
				}
				if serveStart(mm, "init-schema") || serveStart(mm, "app-schema") {
					t.Fatal("retired single-boot mocks re-appeared on second restart")
				}
				if !serveStart(mm, "boot2-200") {
					t.Fatal("multi-boot key boot2-200 was not re-armed on second restart")
				}
			}

			// 2. Gate ON: when /schema/version itself has a positive boot epoch (epoch 1),
			// consuming it on boot 1 STILL re-arms it for boot 2.
			{
				mm := stage(t,
					makeHTTPBootMock("init-schema", "http://upstream.local/schema/version", 201, 300, "0"),
					makeHTTPBootMock("app-schema", "http://upstream.local/schema/version", 200, 340, "1"),
				)
				if !serveStart(mm, "app-schema") {
					t.Fatal("precondition: boot 1 failed to consume app-schema")
				}
				if err := mm.RearmAppStart(); err != nil {
					t.Fatalf("RearmAppStart on multi-boot /schema/version: %v", err)
				}
				if !serveStart(mm, "app-schema") {
					t.Fatal("multi-boot key app-schema was not re-armed")
				}
			}

			// 3. Gate OFF: legacy behavior re-arms consumed epoch-0 mocks unchanged.
			(*MockManager)(nil).SetRearmRequiresBootEpoch(false)
			{
				mm := stage(t,
					makeHTTPBootMock("init-schema", "http://upstream.local/schema/version", 201, 300, "0"),
					makeHTTPBootMock("boot2-200", "http://upstream.local/boot-config", 200, 340, "1"),
				)
				if !serveStart(mm, "init-schema") {
					t.Fatal("precondition: boot 1 failed to consume init-schema")
				}
				if err := mm.RearmAppStart(); err != nil {
					t.Fatalf("gate-off RearmAppStart: %v", err)
				}
				if !serveStart(mm, "init-schema") {
					t.Fatal("gate-off RearmAppStart retired init-schema unexpectedly")
				}
			}

			// 4. Gate ON: reusable mocks served via MarkMockAsUsed (Usage: Updated,
			// not Deleted) must NEVER be retired across RearmAppStart even when their
			// key carries no positive boot_epoch, while single-consume mocks
			// evicted on single-boot keys still retire.
			(*MockManager)(nil).SetRearmRequiresBootEpoch(true)
			{
				reusableCfg := makeHTTPBootMock("reusable-cfg", "http://upstream.local/config/static", 200, 290, "0")
				initSchema := makeHTTPBootMock("init-schema", "http://upstream.local/schema/version", 201, 300, "0")
				boot2 := makeHTTPBootMock("boot2-200", "http://upstream.local/boot-config", 200, 340, "1")
				mm := stage(t, reusableCfg, initSchema, boot2)

				if !mm.MarkMockAsUsed(*reusableCfg) {
					t.Fatal("precondition: MarkMockAsUsed on reusable-cfg failed")
				}
				if !serveStart(mm, "init-schema") {
					t.Fatal("precondition: boot 1 failed to consume init-schema")
				}
				if err := mm.RearmAppStart(); err != nil {
					t.Fatalf("RearmAppStart with reusable + evicted mocks: %v", err)
				}
				if serveStart(mm, "init-schema") {
					t.Fatal("single-consume evicted init-schema was not retired")
				}
				if !serveStart(mm, "reusable-cfg") {
					t.Fatal("reusable mock served via MarkMockAsUsed (Usage=Updated) was wrongly retired across RearmAppStart")
				}
			}

			// 5. Gate ON: derived ConsumeCursorSaturate per-test HTTP mocks served
			// via MarkMockAsUsed retire earlier sequence entries (init-schema) when
			// a later entry (app-schema) remains, while preserving the final
			// saturation entry across subsequent restarts.
			{
				initSchema := makeHTTPBootMock("init-schema", "http://upstream.local/schema/version", 201, 300, "0")
				initSchema.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
				initSchema.DeriveLifetime()
				appSchema := makeHTTPBootMock("app-schema", "http://upstream.local/schema/version", 200, 320, "0")
				appSchema.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
				appSchema.DeriveLifetime()
				boot2 := makeHTTPBootMock("boot2-200", "http://upstream.local/boot-config", 200, 340, "1")
				boot2.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
				boot2.DeriveLifetime()
				mm := stage(t, initSchema, appSchema, boot2)

				if !mm.MarkMockAsUsed(*initSchema) {
					t.Fatal("precondition: MarkMockAsUsed on derived init-schema failed")
				}
				if err := mm.RearmAppStart(); err != nil {
					t.Fatalf("first RearmAppStart on cursor-saturate sequence: %v", err)
				}
				if serveStart(mm, "init-schema") {
					t.Fatal("cursor-saturate init-schema was not retired while app-schema remained")
				}
				if !mm.MarkMockAsUsed(*appSchema) {
					t.Fatal("precondition: MarkMockAsUsed on derived app-schema failed")
				}
				if err := mm.RearmAppStart(); err != nil {
					t.Fatalf("second RearmAppStart on cursor-saturate saturation entry: %v", err)
				}
				if !serveStart(mm, "app-schema") {
					t.Fatal("final cursor-saturate saturation entry app-schema was wrongly retired")
				}
			}
		})
	}
}

func makeRearmGateHTTPMock(name, url string, status, reqMs int, epoch string) *models.Mock {
	ts := pms(reqMs)
	md := map[string]string{
		"type":                     "mocks",
		models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
	}
	if epoch != "" {
		md[models.BootEpochMetadataKey] = epoch
	}
	return &models.Mock{
		Version:      models.GetVersion(),
		Kind:         models.HTTP,
		Name:         name,
		TestModeInfo: models.TestModeInfo{IsFiltered: true},
		Spec: models.MockSpec{
			Metadata:         md,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        url,
				Header:     map[string]string{"Host": "upstream.local"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: status,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"mock":"` + name + `"}`,
			},
		},
	}
}

func stageRearmGateSet(t *testing.T, mocks ...*models.Mock) *MockManager {
	t.Helper()
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(pms(1000))
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, pms(2000))
	if provenswitch.On() {
		names := make([]string, 0, len(mocks))
		for _, mk := range mocks {
			names = append(names, mk.Name)
		}
		mm.ServeExactPool(models.PoolKeyNone, names)
	}
	return mm
}

func findStagedByName(mm *MockManager, name string) *models.Mock {
	for _, mk := range mm.StagedMocks() {
		if mk.Name == name {
			return mk
		}
	}
	return nil
}

// TestRearmAppStart_InFlightConsumeRacingGatedRearm proves that an in-flight
// consume of a single-boot recording racing a gated RearmAppStart can never be
// served twice: it either completes before the re-arm snapshots consumption
// evidence (and is retired) or runs after the replacement staging is published
// (consuming from the new staging once).
func TestRearmAppStart_InFlightConsumeRacingGatedRearm(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			(*MockManager)(nil).SetRearmRequiresBootEpoch(true)
			t.Cleanup(func() { (*MockManager)(nil).SetRearmRequiresBootEpoch(false) })

			rng := rand.New(rand.NewSource(42))
			const trials = 600
			var consumedInFlight, servedTwice, retiredOK, lostBoth int
			for i := 0; i < trials; i++ {
				func() {
					mm := NewMockManager(nil, nil, zap.NewNop())
					defer mm.Close()
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					mm.SeedStartupCutoff(pms(1000))
					mocks := []*models.Mock{
						makeRearmGateHTTPMock("b-schema", "http://upstream.local/b/schema", 200, 300, "0"),
						makeRearmGateHTTPMock("boot1-500", "http://upstream.local/boot-config", 500, 310, "0"),
						makeRearmGateHTTPMock("boot2-200", "http://upstream.local/boot-config", 200, 340, "1"),
					}
					mm.SetMocksWithWindow(mocks, nil, models.BaseTime, pms(2000))
					if provenswitch.On() {
						mm.ServeExactPool(models.PoolKeyNone, []string{"b-schema", "boot1-500", "boot2-200"})
					}
					if !serveStart(mm, "boot2-200") {
						t.Fatalf("precondition: boot2-200 not served")
					}
					picked := findStagedByName(mm, "b-schema")
					if picked == nil {
						t.Fatalf("precondition: b-schema not staged")
					}
					delay := time.Duration(rng.Intn(1500)) * time.Microsecond
					start := make(chan struct{})
					mm.testHookRearm = func() { close(start) }
					got := make(chan bool, 1)
					go func() {
						<-start
						deadline := time.Now().Add(delay)
						for time.Now().Before(deadline) {
						}
						got <- mm.DeleteFilteredMock(*picked)
					}()
					if err := mm.RearmAppStart(); err != nil {
						t.Fatalf("RearmAppStart: %v", err)
					}
					b := <-got
					again := serveStart(mm, "b-schema")
					switch {
					case b && again:
						servedTwice++
					case b && !again:
						retiredOK++
					case !b && !again:
						lostBoth++
					}
					if b {
						consumedInFlight++
					}
				}()
			}
			t.Logf("proven=%v trials=%d consumedInFlight=%d retiredOK=%d servedTwice=%d lostBoth=%d",
				provenswitch.On(), trials, consumedInFlight, retiredOK, servedTwice, lostBoth)
			if servedTwice > 0 {
				t.Fatalf("single-boot recording consumed during gated re-arm was served twice in %d of %d trials", servedTwice, trials)
			}
			if consumedInFlight == 0 {
				t.Fatalf("in-flight consume never succeeded across %d trials", trials)
			}

			// Deterministic lock-ordering verification under exact serving: while
			// DeleteFilteredMock holds rearmConsumeMu.RLock inside consumeValueAt
			// (paused at onConsume), RearmAppStart must block until the consume
			// completes and then retire the consumed single-boot recording.
			if provenswitch.On() {
				mm := stageRearmGateSet(t,
					makeRearmGateHTTPMock("b-schema", "http://upstream.local/b/schema", 200, 300, "0"),
					makeRearmGateHTTPMock("boot1-500", "http://upstream.local/boot-config", 500, 310, "0"),
					makeRearmGateHTTPMock("boot2-200", "http://upstream.local/boot-config", 200, 340, "1"),
				)
				picked := findStagedByName(mm, "b-schema")
				if picked == nil {
					t.Fatal("precondition: b-schema not staged")
				}
				entered := make(chan struct{})
				release := make(chan struct{})
				var once bool
				hook := func(name string) {
					if name == "b-schema" && !once {
						once = true
						close(entered)
						<-release
					}
				}
				mm.exact.round.onConsume.Store(&hook)
				consumeDone := make(chan bool, 1)
				go func() { consumeDone <- mm.DeleteFilteredMock(*picked) }()
				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					close(release)
					t.Fatal("timed out waiting for DeleteFilteredMock consume hook")
				}

				rearmDone := make(chan error, 1)
				go func() { rearmDone <- mm.RearmAppStart() }()
				select {
				case err := <-rearmDone:
					close(release)
					<-consumeDone
					t.Fatalf("RearmAppStart completed (%v) while in-flight DeleteFilteredMock was still inside consumeValueAt", err)
				case <-time.After(40 * time.Millisecond):
				}
				close(release)
				if !<-consumeDone {
					t.Fatal("in-flight DeleteFilteredMock failed after release")
				}
				if err := <-rearmDone; err != nil {
					t.Fatalf("RearmAppStart after release: %v", err)
				}
				if serveStart(mm, "b-schema") {
					t.Fatal("single-boot recording consumed while blocked in onConsume was servable again after RearmAppStart")
				}
			}

			// Deterministic lock-ordering verification for the consumeAt door
			// (UpdateUnFilteredMock) in both exact-serving modes: while
			// UpdateUnFilteredMock holds rearmConsumeMu.RLock inside consumeAt,
			// RearmAppStart must wait until the update completes.
			{
				uUnf := makeRearmGateHTTPMock("u-unfiltered", "http://upstream.local/u/unfiltered", 200, 300, "0")
				uUnf.TestModeInfo.IsFiltered = false
				boot1 := makeRearmGateHTTPMock("boot1-500", "http://upstream.local/boot-config", 500, 310, "0")
				boot2 := makeRearmGateHTTPMock("boot2-200", "http://upstream.local/boot-config", 200, 340, "1")

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedStartupCutoff(pms(1000))
				mm.SetMocksWithWindow([]*models.Mock{boot1, boot2}, []*models.Mock{uUnf}, models.BaseTime, pms(2000))
				if provenswitch.On() {
					mm.ServeExactPool(models.PoolKeyNone, []string{"u-unfiltered", "boot1-500", "boot2-200"})
				}

				unfilteredList, err := mm.GetUnFilteredMocks()
				if err != nil {
					t.Fatalf("GetUnFilteredMocks: %v", err)
				}
				var oldCopy *models.Mock
				for _, mk := range unfilteredList {
					if mk.Name == "u-unfiltered" {
						oldCopy = mk
						break
					}
				}
				if oldCopy == nil {
					t.Fatal("precondition: u-unfiltered not staged in unfiltered tree")
				}
				updated := oldCopy.ShallowCopy()
				updated.TestModeInfo.SortOrder++

				entered := make(chan struct{})
				release := make(chan struct{})
				var paused atomic.Bool
				pauseOnTarget := func(name string) {
					if name == "u-unfiltered" && paused.CompareAndSwap(false, true) {
						close(entered)
						<-release
					}
				}
				if provenswitch.On() {
					hook := func(name string) { pauseOnTarget(name) }
					mm.exact.round.onConsume.Store(&hook)
				} else {
					mm.SetServedObserver(func(mk *models.Mock) {
						if mk != nil {
							pauseOnTarget(mk.Name)
						}
					})
				}

				updateDone := make(chan bool, 1)
				go func() { updateDone <- mm.UpdateUnFilteredMock(oldCopy, updated) }()
				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					close(release)
					t.Fatal("timed out waiting for UpdateUnFilteredMock consume hook")
				}

				rearmDone := make(chan error, 1)
				go func() { rearmDone <- mm.RearmAppStart() }()
				select {
				case err := <-rearmDone:
					close(release)
					<-updateDone
					t.Fatalf("RearmAppStart completed (%v) while in-flight UpdateUnFilteredMock was still inside consumeAt", err)
				case <-time.After(40 * time.Millisecond):
				}
				close(release)
				if !<-updateDone {
					t.Fatal("in-flight UpdateUnFilteredMock failed after release")
				}
				if err := <-rearmDone; err != nil {
					t.Fatalf("RearmAppStart after UpdateUnFilteredMock release: %v", err)
				}
			}
		})
	}
}

// TestRearmAppStart_TwoRestartsSharingSingleBootKey verifies that when two
// recordings share one single-boot key and both are consumed before the first
// restart, neither returns on the first or second re-arm while multi-boot keys
// re-arm both times.
func TestRearmAppStart_TwoRestartsSharingSingleBootKey(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			(*MockManager)(nil).SetRearmRequiresBootEpoch(true)
			t.Cleanup(func() { (*MockManager)(nil).SetRearmRequiresBootEpoch(false) })

			mm := stageRearmGateSet(t,
				makeRearmGateHTTPMock("a-schema", "http://upstream.local/schema", 201, 300, "0"),
				makeRearmGateHTTPMock("c-schema", "http://upstream.local/schema", 200, 305, "0"),
				makeRearmGateHTTPMock("boot1-500", "http://upstream.local/boot-config", 500, 310, "0"),
				makeRearmGateHTTPMock("boot2-200", "http://upstream.local/boot-config", 200, 340, "1"),
			)
			if !serveStart(mm, "a-schema") || !serveStart(mm, "c-schema") || !serveStart(mm, "boot2-200") {
				t.Fatal("precondition: failed to consume initial startup recordings")
			}
			if err := mm.RearmAppStart(); err != nil {
				t.Fatalf("first RearmAppStart: %v", err)
			}
			if serveStart(mm, "a-schema") || serveStart(mm, "c-schema") {
				t.Fatal("consumed single-boot recording came back after first restart")
			}
			if !serveStart(mm, "boot2-200") {
				t.Fatal("multi-boot boot2-200 was not re-armed on first restart")
			}
			if err := mm.RearmAppStart(); err != nil {
				t.Fatalf("second RearmAppStart: %v", err)
			}
			if serveStart(mm, "a-schema") || serveStart(mm, "c-schema") {
				t.Fatal("consumed single-boot recording came back after second restart")
			}
			if !serveStart(mm, "boot2-200") {
				t.Fatal("multi-boot boot2-200 was not re-armed on second restart")
			}
		})
	}
}

// TestRearmAppStart_GatedCursorTieBreakAndUnmarkedRetention verifies cursor-
// saturate sequence filtering on gated re-arms: equal timestamps retain the
// last entry (not the first), and when an earlier unmarked entry still exists
// in the sequence a marked later entry is retired rather than retained.
func TestRearmAppStart_GatedCursorTieBreakAndUnmarkedRetention(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			(*MockManager)(nil).SetRearmRequiresBootEpoch(true)
			t.Cleanup(func() { (*MockManager)(nil).SetRearmRequiresBootEpoch(false) })

			// 1. Equal ReqTimestampMock tie-break: when all entries in the
			// cursor-saturate sequence are marked, the later slice entry
			// (tie-last) is preserved and the earlier entry is retired.
			{
				first := makeRearmGateHTTPMock("seq-tie-first", "http://upstream.local/schema/tie", 201, 300, "0")
				first.DeriveLifetime()
				last := makeRearmGateHTTPMock("seq-tie-last", "http://upstream.local/schema/tie", 200, 300, "0")
				last.DeriveLifetime()
				boot2 := makeRearmGateHTTPMock("boot2-200", "http://upstream.local/boot-config", 200, 340, "1")
				boot2.DeriveLifetime()
				mm := stageRearmGateSet(t, first, last, boot2)

				if !mm.MarkMockAsUsed(*first) || !mm.MarkMockAsUsed(*last) {
					t.Fatal("precondition: MarkMockAsUsed on equal-timestamp cursor entries failed")
				}
				if err := mm.RearmAppStart(); err != nil {
					t.Fatalf("RearmAppStart equal-timestamp tie-break: %v", err)
				}
				if findStagedByName(mm, "seq-tie-first") != nil {
					t.Fatal("earlier equal-timestamp cursor entry was kept instead of retired")
				}
				if findStagedByName(mm, "seq-tie-last") == nil {
					t.Fatal("last equal-timestamp cursor saturation entry was wrongly retired")
				}
			}

			// 2. Unmarked sibling present: when an earlier entry is unmarked
			// and the latest entry was marked, the latest entry must be retired
			// because an unmarked entry remains for the sequence.
			{
				earlyUnmarked := makeRearmGateHTTPMock("seq-early-unmarked", "http://upstream.local/schema/unmarked", 201, 300, "0")
				earlyUnmarked.DeriveLifetime()
				lateMarked := makeRearmGateHTTPMock("seq-late-marked", "http://upstream.local/schema/unmarked", 200, 320, "0")
				lateMarked.DeriveLifetime()
				boot2 := makeRearmGateHTTPMock("boot2-200", "http://upstream.local/boot-config", 200, 340, "1")
				boot2.DeriveLifetime()
				mm := stageRearmGateSet(t, earlyUnmarked, lateMarked, boot2)

				if !mm.MarkMockAsUsed(*lateMarked) {
					t.Fatal("precondition: MarkMockAsUsed on late cursor entry failed")
				}
				if err := mm.RearmAppStart(); err != nil {
					t.Fatalf("RearmAppStart unmarked sibling: %v", err)
				}
				if findStagedByName(mm, "seq-early-unmarked") == nil {
					t.Fatal("unmarked earlier cursor entry was lost across re-arm")
				}
				if findStagedByName(mm, "seq-late-marked") != nil {
					t.Fatal("marked later cursor entry was retained despite an unmarked sibling remaining")
				}
			}
		})
	}
}

// TestRearmAppStart_GatedCarryOverBootTakenPreservesRetiredSingleBoot proves
// that a gated re-arm forgets carry-over bootTaken only for re-staged mocks,
// keeping retired single-boot carry-over takes intact so subsequent stagings do
// not re-serve them.
func TestRearmAppStart_GatedCarryOverBootTakenPreservesRetiredSingleBoot(t *testing.T) {
	defer models.RegisterCarryOver(models.HTTP, func(m *models.Mock) bool {
		return m.Name == "carry-single" || m.Name == "carry-multi"
	})()

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			(*MockManager)(nil).SetRearmRequiresBootEpoch(true)
			t.Cleanup(func() { (*MockManager)(nil).SetRearmRequiresBootEpoch(false) })

			carrySingle := makeRearmGateHTTPMock("carry-single", "http://upstream.local/push/single", 200, 300, "0")
			carryMulti0 := makeRearmGateHTTPMock("carry-multi-0", "http://upstream.local/push/multi", 500, 310, "0")
			carryMulti := makeRearmGateHTTPMock("carry-multi", "http://upstream.local/push/multi", 200, 340, "1")
			mm := stageRearmGateSet(t, carrySingle, carryMulti0, carryMulti)

			if !serveStart(mm, "carry-single") || !serveStart(mm, "carry-multi") {
				t.Fatal("precondition: failed to serve carry-over mocks on first boot")
			}
			if !mm.bootConsumed(carrySingle) {
				mm.takeBootOnce(carrySingle)
			}
			if !mm.bootConsumed(carryMulti) {
				mm.takeBootOnce(carryMulti)
			}
			if !mm.bootConsumed(carrySingle) || !mm.bootConsumed(carryMulti) {
				t.Fatal("precondition: carry-over mocks not recorded in bootTaken")
			}

			if err := mm.RearmAppStart(); err != nil {
				t.Fatalf("RearmAppStart: %v", err)
			}
			if !mm.bootConsumed(carrySingle) {
				t.Fatal("retired single-boot carry-over mock was forgotten from bootTaken across gated re-arm")
			}
			if mm.bootConsumed(carryMulti) {
				t.Fatal("re-staged multi-boot carry-over mock stayed in bootTaken across gated re-arm")
			}
		})
	}
}

// TestRearmAppStart_GatedPreservesNonPerTestAndConfigMocks verifies that
// unfiltered, session-lifetime, connection-lifetime, and config-typed mocks are
// never retired by a gated re-arm even when consumed before the restart.
func TestRearmAppStart_GatedPreservesNonPerTestAndConfigMocks(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			(*MockManager)(nil).SetRearmRequiresBootEpoch(true)
			t.Cleanup(func() { (*MockManager)(nil).SetRearmRequiresBootEpoch(false) })

			unfiltered := makeRearmGateHTTPMock("keep-unfiltered", "http://upstream.local/keep/unfiltered", 200, 290, "0")
			unfiltered.TestModeInfo.IsFiltered = false

			session := makeRearmGateHTTPMock("keep-session", "http://upstream.local/keep/session", 200, 295, "0")
			session.TestModeInfo.Lifetime = models.LifetimeSession
			session.TestModeInfo.LifetimeDerived = true

			conn := makeRearmGateHTTPMock("keep-conn", "http://upstream.local/keep/conn", 200, 300, "0")
			conn.TestModeInfo.Lifetime = models.LifetimeConnection
			conn.TestModeInfo.LifetimeDerived = true

			cfg := makeRearmGateHTTPMock("keep-config", "http://upstream.local/keep/config", 200, 305, "0")
			cfg.Spec.Metadata["type"] = "config"
			cfg.TestModeInfo.Lifetime = models.LifetimePerTest
			cfg.TestModeInfo.LifetimeDerived = true

			retireSingle := makeRearmGateHTTPMock("retire-single", "http://upstream.local/retire/single", 200, 310, "0")
			boot2 := makeRearmGateHTTPMock("boot2-200", "http://upstream.local/boot-config", 200, 340, "1")

			mm := stageRearmGateSet(t, unfiltered, session, conn, cfg, retireSingle, boot2)

			if !serveStart(mm, "retire-single") {
				t.Fatal("precondition: failed to consume retire-single")
			}
			// Mark every non-candidate mock as deleted in consumed state so
			// eviction filtering must rely on isSingleBootPerTestCandidate.
			mm.consumedMu.Lock()
			if mm.servedCount == nil {
				mm.servedCount = make(map[string]uint64)
			}
			if mm.consumedPersistent == nil {
				mm.consumedPersistent = make(map[string]models.MockState)
			}
			for _, name := range []string{"keep-unfiltered", "keep-session", "keep-conn", "keep-config"} {
				mm.servedCount[name] = 1
				mm.consumedPersistent[name] = models.MockState{Name: name, Usage: models.Deleted}
			}
			mm.consumedMu.Unlock()

			if err := mm.RearmAppStart(); err != nil {
				t.Fatalf("RearmAppStart: %v", err)
			}
			if findStagedByName(mm, "retire-single") != nil {
				t.Fatal("consumed single-boot per-test mock was not retired")
			}
			for _, name := range []string{"keep-unfiltered", "keep-session", "keep-conn", "keep-config"} {
				if findStagedByName(mm, name) == nil {
					t.Fatalf("protected mock %q was wrongly retired by gated re-arm", name)
				}
			}

			// Directly verify filterRearmSliceLocked preserves every protected
			// class (including a fresh unmutated config-typed mock with
			// IsFiltered=true and LifetimePerTest) even when placed in a
			// filtered/startup slice and marked evicted.
			freshCfg := makeRearmGateHTTPMock("keep-config-direct", "http://upstream.local/keep/config-direct", 200, 306, "0")
			freshCfg.Kind = models.MySQL
			freshCfg.Spec.Metadata["type"] = "config"
			freshCfg.TestModeInfo.IsFiltered = true
			freshCfg.TestModeInfo.Lifetime = models.LifetimePerTest
			freshCfg.TestModeInfo.LifetimeDerived = true
			if isSingleBootPerTestCandidate(freshCfg) {
				t.Fatal("config-typed mock must not be classified as a single-boot per-test candidate")
			}

			evictedAll := map[string]struct{}{
				"keep-unfiltered":    {},
				"keep-session":       {},
				"keep-conn":          {},
				"keep-config-direct": {},
				"retire-single":      {},
			}
			mm.swapMu.RLock()
			kept := mm.filterRearmSliceLocked([]*models.Mock{unfiltered, session, conn, freshCfg, retireSingle}, evictedAll, nil, nil, pms(1000))
			mm.swapMu.RUnlock()
			keptNames := make(map[string]bool, len(kept))
			for _, mk := range kept {
				keptNames[mk.Name] = true
			}
			if keptNames["retire-single"] {
				t.Fatal("filterRearmSliceLocked failed to retire evicted single-boot per-test mock")
			}
			for _, name := range []string{"keep-unfiltered", "keep-session", "keep-conn", "keep-config-direct"} {
				if !keptNames[name] {
					t.Fatalf("filterRearmSliceLocked wrongly retired protected mock %q", name)
				}
			}
		})
	}
}

// TestRearmAppStart_GatedRetiresTakenThisSessionAndIgnoresStaleOutsideEpoch
// verifies that gated re-arms retire single-boot mocks recorded only in
// takenThisSession while ignoring exact outside-spend maps from stale staging
// epochs.
func TestRearmAppStart_GatedRetiresTakenThisSessionAndIgnoresStaleOutsideEpoch(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			(*MockManager)(nil).SetRearmRequiresBootEpoch(true)
			t.Cleanup(func() { (*MockManager)(nil).SetRearmRequiresBootEpoch(false) })

			takenOnly := makeRearmGateHTTPMock("taken-only", "http://upstream.local/taken/only", 200, 300, "0")
			staleOutside := makeRearmGateHTTPMock("stale-outside", "http://upstream.local/stale/outside", 200, 310, "0")
			boot2 := makeRearmGateHTTPMock("boot2-200", "http://upstream.local/boot-config", 200, 340, "1")
			mm := stageRearmGateSet(t, takenOnly, staleOutside, boot2)

			mm.consumedMu.Lock()
			if mm.takenThisSession == nil {
				mm.takenThisSession = make(map[string]bool)
			}
			mm.takenThisSession["taken-only"] = true
			if mm.consumedPersistent == nil {
				mm.consumedPersistent = make(map[string]models.MockState)
			}
			mm.consumedPersistent["taken-only"] = models.MockState{Name: "taken-only", Usage: models.Deleted}
			mm.consumedMu.Unlock()

			stale := &outsideState{epoch: mm.stagingEpoch.Load() - 1}
			stale.spent.Store("stale-outside", true)
			mm.exact.outside.cur.Store(stale)

			if err := mm.RearmAppStart(); err != nil {
				t.Fatalf("RearmAppStart: %v", err)
			}
			if findStagedByName(mm, "taken-only") != nil {
				t.Fatal("single-boot mock recorded in takenThisSession was not retired")
			}
			if findStagedByName(mm, "stale-outside") == nil {
				t.Fatal("single-boot mock in a stale outsideState epoch was wrongly retired")
			}
		})
	}
}
