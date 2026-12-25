package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// storeParser reports the mock store each connection it is handed is
// served from.
type storeParser struct {
	saw chan integrations.MockMemDb
}

func (storeParser) MatchType(context.Context, []byte) bool { return true }
func (storeParser) RecordOutgoing(context.Context, *integrations.RecordSession) error {
	return nil
}
func (storeParser) MockNoise() mocknoise.Adapter { return nil }
func (s storeParser) MockOutgoing(_ context.Context, _ net.Conn, _ *models.ConditionalDstCfg, db integrations.MockMemDb, _ models.OutgoingOptions) error {
	s.saw <- db
	return nil
}

// storeProxy is instanceProxy whose parser reports the store it is handed.
func storeProxy(t *testing.T, dest *agent.NetworkAddress) (*Proxy, storeParser) {
	t.Helper()
	p, _ := instanceProxy(t, dest, nil)
	sp := storeParser{saw: make(chan integrations.MockMemDb, 4)}
	p.Integrations = map[integrations.IntegrationType]integrations.Integrations{integrations.HTTP: sp}
	t.Cleanup(p.endInstances)
	return p, sp
}

// handle sends one connection of the app through p's handleConnection and
// returns what it returned.
func handle(t *testing.T, p *Proxy) error {
	t.Helper()
	app, src := acceptedConn(t)
	done := make(chan error, 1)
	go func() { done <- p.handleConnection(context.Background(), p.inflight.track(src)) }()
	_, _ = io.WriteString(app, "hello\n")
	err := awaitEvent(t, done, "handleConnection returning")
	_ = app.Close()
	return err
}

func instanceMgrOf(t *testing.T, p *Proxy, inst uint32) *MockManager {
	t.Helper()
	m := p.instanceManager(inst)
	if m == nil {
		t.Fatalf("test worker instance %d has no manager", inst)
	}
	return m
}

// Two test workers that open a test with the same recording each answer it
// from their own manager: one worker's call uses up its own test's mock,
// never the other worker's, and neither touches the run's manager.
func TestEachTestWorkerIsServedFromAManagerOfItsOwn(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	dest := ipv4Dest(t, "127.0.0.1:50061")
	dest.KernelPid = uint32(os.Getpid())
	p, _ := storeProxy(t, dest)
	run := p.getMockManager()
	a := exactMock("a", 0, models.LifetimeSession)
	if err := p.SetMocksWithWindow(context.Background(), nil, []*models.Mock{a}, models.BaseTime, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, inst := range []uint32{0, 4} {
		if m, err := p.connManager(inst); err != nil || m != run {
			t.Fatalf("before any worker is served, instance %d's connection is served from %p (%v), want the run's manager %p", inst, m, err, run)
		}
	}
	w1, err := p.ServeInstance(1)
	if err != nil {
		t.Fatal(err)
	}
	w2, err := p.ServeInstance(2)
	if err != nil {
		t.Fatal(err)
	}
	m1, m2 := instanceMgrOf(t, p, 1), instanceMgrOf(t, p, 2)
	if m1 == m2 || m1 == run || m2 == run {
		t.Fatalf("the two workers and the run share a manager: %p %p %p", m1, m2, run)
	}
	for inst, want := range map[uint32]*MockManager{1: m1, 2: m2} {
		if got, err := p.connManager(inst); err != nil || got != want {
			t.Fatalf("worker %d's connection is served from %p (%v), want its own manager %p", inst, got, err, want)
		}
	}
	for _, w := range []agent.ExactServer{w1, w2} {
		if err := w.ServeExactTest("T", []*models.Mock{a}); err != nil {
			t.Fatal(err)
		}
	}
	// Each worker's test view was installed on its own manager's round,
	// which that worker's test end reads (ExactTestInstalled).
	for inst, w := range map[uint32]agent.ExactServer{1: w1, 2: w2} {
		r, ok := w.(agent.ExactTestInstallReader)
		if !ok {
			t.Fatalf("worker %d's server cannot say where its test's view was installed", inst)
		}
		epoch, bounds, ok := r.ExactTestInstalled("T")
		wantEpoch, wantBounds, wantOK := instanceMgrOf(t, p, inst).ExactTestInstalled("T")
		if !ok || !wantOK || epoch != wantEpoch || bounds != wantBounds {
			t.Fatalf("worker %d's test was installed at %d/%d (%v), want its own manager's %d/%d (%v)", inst, epoch, bounds, ok, wantEpoch, wantBounds, wantOK)
		}
	}
	pt, _ := m1.GetPerTestMocksInWindow()
	if len(pt) != 1 || !m1.DeleteFilteredMock(*pt[0]) {
		t.Fatalf("worker 1 could not answer its test's call from its own mock: %v", exactNames(pt))
	}
	if test, consumed, unconsumed, ok := w2.ExactTestOutcome(); !ok || test != "T" || len(consumed) != 0 || len(unconsumed) != 1 {
		t.Fatalf("worker 2's test after worker 1's call: %q consumed %v unconsumed %v (%v), want its own mock unanswered", test, consumed, unconsumed, ok)
	}
	if _, consumed, _, _ := w1.ExactTestOutcome(); len(consumed) != 1 || consumed[0] != "a" {
		t.Fatalf("worker 1's test consumed %v, want its own a", consumed)
	}
	pt, _ = m2.GetPerTestMocksInWindow()
	if len(pt) != 1 || !m2.DeleteFilteredMock(*pt[0]) {
		t.Fatalf("worker 2's call found no mock of its own left: %v", exactNames(pt))
	}
	if _, _, _, on := run.ExactTestOutcome(); on {
		t.Fatal("the run's manager served a worker's test")
	}
	if _, err := p.ServeInstance(1); err == nil {
		t.Fatal("worker 1 was served twice")
	}
	if _, err := p.ServeInstance(0); err == nil {
		t.Fatal("instance 0, no worker, was served")
	}
	if _, err := (&Proxy{logger: zap.NewNop()}).ServeInstance(1); err == nil {
		t.Fatal("a worker was served by a proxy that serves no replay")
	}
	// A new session's manager: no worker is served on it until the agent
	// serves it again.
	fresh := NewMockManager(nil, nil, zap.NewNop())
	p.setMockManager(fresh)
	if got, err := p.connManager(1); err != nil || got != fresh || p.instanceManager(1) != nil {
		t.Fatalf("after a new session, worker 1's connection is served from %p (%v), want the new run's manager", got, err)
	}
	if _, _, _, on := w1.ExactTestOutcome(); on {
		t.Fatal("worker 1's test outlived the session that served it")
	}
	if _, _, on := w1.(agent.ExactTestInstallReader).ExactTestInstalled("T"); on {
		t.Fatal("worker 1's test's install outlived the session that served it")
	}
}

// A worker's manager is staged as the run's is, whichever came first: what
// the run was staged with before the worker began, what it is staged with
// after, and a new session's reset, in the order they came. Each manager
// stages its own copies of the mocks.
func TestATestWorkersManagerIsStagedAsTheRunsIs(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	dest := ipv4Dest(t, "127.0.0.1:50062")
	p, _ := storeProxy(t, dest)
	ctx := context.Background()
	a, b := exactMock("a", 0, models.LifetimeSession), exactMock("b", time.Second, models.LifetimeSession)
	if err := p.SetMocks(ctx, nil, []*models.Mock{a}); err != nil {
		t.Fatal(err)
	}
	if err := p.SetPoolNames([]string{"a"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ServeInstance(1); err != nil {
		t.Fatal(err)
	}
	m1 := instanceMgrOf(t, p, 1)
	got, _ := m1.GetUnFilteredMocks()
	if len(got) != 1 || got[0].Name != "a" || got[0] == a {
		t.Fatalf("worker 1 began with %v (the run's own mock: %v), want its own copy of the run's a", exactNames(got), len(got) == 1 && got[0] == a)
	}
	if names := m1.exact.poolNames.Load(); names == nil || len(*names) != 1 {
		t.Fatalf("worker 1 began without the run's pool names: %v", names)
	}
	if err := p.SetMocksWithWindow(ctx, nil, []*models.Mock{a, b}, models.BaseTime, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, _ = m1.GetUnFilteredMocks(); len(got) != 2 {
		t.Fatalf("worker 1 holds %v after the run was staged with a and b", exactNames(got))
	}
	// Another session of the run: its reset reaches the worker, and a
	// worker begun after it starts from it too, not from the pool names
	// the reset dropped.
	if err := p.Mock(ctx, models.OutgoingOptions{DisableMysqlAutoDetect: true, Mocking: true}); err != nil {
		t.Fatal(err)
	}
	if names := m1.exact.poolNames.Load(); names != nil {
		t.Fatalf("the run's reset did not reach worker 1: pool names %v", *names)
	}
	if _, err := p.ServeInstance(2); err != nil {
		t.Fatal(err)
	}
	m2 := instanceMgrOf(t, p, 2)
	if names := m2.exact.poolNames.Load(); names != nil {
		t.Fatalf("worker 2, begun after the reset, holds the pool names it dropped: %v", *names)
	}
	if got, _ = m2.GetUnFilteredMocks(); len(got) != 2 || got[0] == a || got[1] == b {
		t.Fatalf("worker 2 began with %v, want its own copies of the run's a and b", exactNames(got))
	}
	if err := p.SetPoolNames([]string{"b"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ServeInstance(3); err != nil {
		t.Fatal(err)
	}
	if names := instanceMgrOf(t, p, 3).exact.poolNames.Load(); names == nil {
		t.Fatal("worker 3 began without the pool names staged after the reset")
	}
}

// Once a worker is served, a connection from no worker, from a worker
// keploy never served, or from one it stopped serving is refused before
// any parser is handed it, a MySQL one too; a served worker's goes to its
// own manager. A stopped worker's tests can no longer be served.
func TestACallNoServedWorkerMadeIsRefusedBeforeAnyMockAnswers(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	dest := ipv4Dest(t, "127.0.0.1:50063")
	dest.KernelPid = uint32(os.Getpid())
	p, sp := storeProxy(t, dest)
	p.Integrations[integrations.MYSQL] = sp
	served := func(what string, want *MockManager) {
		t.Helper()
		if err := handle(t, p); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := awaitEvent(t, sp.saw, "the parser being handed the connection"); got != integrations.MockMemDb(want) {
			t.Fatalf("%s is served from %p, want %p", what, got, want)
		}
	}
	served("with no worker served, a connection from no worker", p.getMockManager())
	if _, err := p.ServeInstance(5); err != nil {
		t.Fatal(err)
	}
	for _, port := range []uint32{50063, 3306} {
		dest.Port = port
		dest.Instance = 5
		served(fmt.Sprintf("worker 5's connection to port %d", port), instanceMgrOf(t, p, 5))
		for _, c := range []struct {
			inst uint32
			want string
		}{
			{0, "not part of any test worker's keploy instance"},
			{9, "instance 9 is not served"},
		} {
			dest.Instance = c.inst
			err := handle(t, p)
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), fmt.Sprintf("process %d", dest.KernelPid)) {
				t.Fatalf("instance %d's connection to port %d: %v, want it refused, naming its process: %q", c.inst, port, err, c.want)
			}
			select {
			case db := <-sp.saw:
				t.Fatalf("instance %d's refused connection to port %d was handed to a parser, served from %p", c.inst, port, db)
			default:
			}
		}
	}
	if err := p.StopServingInstance(5); err != nil {
		t.Fatal(err)
	}
	dest.Instance = 5
	if err := handle(t, p); err == nil || !strings.Contains(err.Error(), "instance 5 is not served") {
		t.Fatalf("a stopped worker's connection: %v, want it refused", err)
	}
	if err := p.StopServingInstance(5); err == nil {
		t.Fatal("worker 5 was stopped twice")
	}
	w, err := p.ServeInstance(6)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.StopServingInstance(6); err != nil {
		t.Fatal(err)
	}
	for what, call := range map[string]func() error{
		"ServeExactTest":           func() error { return w.ServeExactTest("T", nil) },
		"OpenExactTest":            func() error { return w.(agent.ExactTestOpener).OpenExactTest("T", nil, nil) },
		"ServeExactTestConcurrent": func() error { return w.(agent.ExactConcurrentServer).ServeExactTestConcurrent("T", nil, nil) },
		"OpenExactTestConcurrent":  func() error { return w.(agent.ExactConcurrentServer).OpenExactTestConcurrent("T", nil, nil, nil) },
		"GiveExactTest":            func() error { return w.(agent.ExactTestGiver).GiveExactTest("T", models.VariableBinding{}) },
		"ServeExactPool":           func() error { return w.ServeExactPool("k", nil) },
		"ServeExactPoolAhead":      func() error { return w.(agent.ExactAheadServer).ServeExactPoolAhead("k", nil, nil) },
		"ServeExactWorker":         func() error { return w.(agent.ExactWorkerServer).ServeExactWorker(nil) },
		"RestartExactKey":          func() error { return w.(agent.ExactKeyRestarter).RestartExactKey("k", nil) },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "instance 6 is not served") {
			t.Fatalf("%s on a stopped worker: %v, want it refused", what, err)
		}
	}
	if _, _, _, on := w.ExactTestOutcome(); on {
		t.Fatal("a stopped worker's test outcome was read")
	}
}

// Each connection keploy refuses because no served worker made it is
// counted as a call keploy cannot attribute, MySQL's too, naming the latest
// one's destination and process, and the worker it was stamped with when
// keploy does not serve that worker; a served worker's connection is not.
func TestAConnectionKeployRefusedIsCountedACallItCannotAttribute(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	dest := ipv4Dest(t, "127.0.0.1:50064")
	dest.KernelPid = uint32(os.Getpid())
	p, sp := storeProxy(t, dest)
	p.Integrations[integrations.MYSQL] = sp
	unattributed := func() models.CaptureLoss {
		t.Helper()
		for _, l := range p.CaptureLosses() {
			if l.Kind == models.CaptureLossUnattributed {
				return l
			}
		}
		return models.CaptureLoss{}
	}
	if _, err := p.ServeInstance(5); err != nil {
		t.Fatal(err)
	}
	var count uint64
	for _, port := range []uint32{50064, 3306} {
		dest.Port = port
		dest.Instance = 5
		if err := handle(t, p); err != nil {
			t.Fatalf("worker 5's connection to port %d: %v", port, err)
		}
		awaitEvent(t, sp.saw, "the parser being handed worker 5's connection")
		if got := unattributed(); got.Count != count {
			t.Fatalf("a served worker's connection to port %d was counted: %+v", port, got)
		}
		for _, c := range []struct {
			inst uint32
			what string
		}{
			{0, fmt.Sprintf("the latest: a connection to 127.0.0.1:%d, from process %d, in no test worker's keploy instance", port, dest.KernelPid)},
			{9, fmt.Sprintf("the latest: a connection to 127.0.0.1:%d, from process %d of test worker instance 9, which keploy does not serve (the worker ended, or keploy never began serving it)", port, dest.KernelPid)},
		} {
			dest.Instance = c.inst
			if err := handle(t, p); err == nil {
				t.Fatalf("instance %d's connection to port %d was not refused", c.inst, port)
			}
			count++
			if got := unattributed(); got.Count != count || got.What != c.what {
				t.Fatalf("instance %d's refused connection to port %d counted %+v, want %d with %q", c.inst, port, got, count, c.what)
			}
		}
	}
	if err := p.StopServingInstance(5); err != nil {
		t.Fatal(err)
	}
	dest.Port, dest.Instance = 50064, 5
	if err := handle(t, p); err == nil {
		t.Fatal("a stopped worker's connection was not refused")
	}
	if got := unattributed(); got.Count != count+1 || !strings.Contains(got.What, "test worker instance 5, which keploy does not serve") {
		t.Fatalf("a stopped worker's refused connection counted %+v, want %d naming worker 5", got, count+1)
	}
}

// Every staging of the set reaches each worker's manager and is kept, one
// of each kind in the order they last came; a test's own window (the run's
// test, not the set) is not kept. The pool names come with the mocks each
// test lists (SetPoolTests, the teardown bound's run of a test): each
// worker's manager holds the latest table, as the run's does.
func TestEveryStagingOfTheSetReachesEachTestWorker(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	p, _ := storeProxy(t, ipv4Dest(t, "127.0.0.1:50064"))
	if _, err := p.ServeInstance(1); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a := exactMock("a", 0, models.LifetimeSession)
	for _, err := range []error{
		p.SetMocks(ctx, nil, []*models.Mock{a}),
		p.SetMocksWithWindow(ctx, nil, []*models.Mock{a}, models.BaseTime, time.Now()),
		p.OpenTestWithWindow(ctx, nil, []*models.Mock{a}, exactT0, exactT0.Add(time.Second), nil),
		p.SetPoolNames([]string{"a"}, nil, map[string][]string{"t-1": {"a"}}),
		p.StageExactBackground(models.RecordedWithS12Routing),
		p.ServeExactBackground(models.RecordedWithS12Routing, []string{"a"}, nil),
		p.SetRecordedOfKind(func(models.Kind, func(string, func() (*models.Mock, error)) bool) error { return nil }),
		p.SetRecordingTimes(func(func(string, time.Time, bool, string) bool) error { return nil }),
		p.SetRecordedBefore(func(time.Time, func(*models.Mock) bool) error { return nil }),
		p.SetRecordingSource(func(models.Kind, []string, func(string, func() (*models.Mock, error)) bool) error { return nil }),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	p.SeedStartupCutoff(exactT0)
	p.SeedStatementCatalog([]*models.Mock{a})
	p.SeedRecordedWindows(nil)
	var keys []string
	for _, st := range p.instances.staged {
		keys = append(keys, st.key)
	}
	// The session instanceProxy began staged the header noise its repeated
	// reads are proved under first.
	want := "repeat-read-noise mocks mocksWindow poolNames bgRules bg recordedOfKind recordingTimes recordedBefore recordingSource startupCutoff catalog recordedWindows"
	if got := strings.Join(keys, " "); got != want {
		t.Fatalf("kept stagings: %s, want %s", got, want)
	}
	m1 := instanceMgrOf(t, p, 1)
	if m1.exact.times.Load() == nil || m1.exact.staging.Load() {
		t.Fatal("worker 1, served before the set's stagings, missed some")
	}
	if _, err := p.ServeInstance(2); err != nil {
		t.Fatal(err)
	}
	if m2 := instanceMgrOf(t, p, 2); m2.exact.times.Load() == nil || m2.exact.staging.Load() {
		t.Fatal("worker 2, served after the set's stagings, missed some")
	}
	for _, m := range []*MockManager{p.getMockManager(), m1, instanceMgrOf(t, p, 2)} {
		if pt := m.exact.poolTests.Load(); pt == nil || len(pt.lists) != 1 || strings.Join(pt.lists["t-1"], " ") != "a" {
			t.Fatalf("a manager holds the pool's tests %+v, want t-1 listing a", pt)
		}
	}
	// The same kind staged again is kept once, as the latest of them all,
	// and a worker served after it begins with it, not the one it replaced.
	if err := p.SetPoolNames([]string{"b"}, nil, map[string][]string{"t-2": {"b"}}); err != nil {
		t.Fatal(err)
	}
	keys = keys[:0]
	for _, st := range p.instances.staged {
		keys = append(keys, st.key)
	}
	want = "repeat-read-noise mocks mocksWindow bgRules bg recordedOfKind recordingTimes recordedBefore recordingSource startupCutoff catalog recordedWindows poolNames"
	if got := strings.Join(keys, " "); got != want {
		t.Fatalf("kept stagings after pool names came again: %s, want %s", got, want)
	}
	if _, err := p.ServeInstance(3); err != nil {
		t.Fatal(err)
	}
	for inst := uint32(1); inst <= 3; inst++ {
		names := instanceMgrOf(t, p, inst).exact.poolNames.Load()
		if names == nil {
			t.Fatalf("worker %d holds no pool names, want the latest, b", inst)
		}
		if _, b := (*names)["b"]; len(*names) != 1 || !b {
			t.Fatalf("worker %d holds pool names %v, want only the latest, b", inst, *names)
		}
		pt := instanceMgrOf(t, p, inst).exact.poolTests.Load()
		if pt == nil || len(pt.lists) != 1 || strings.Join(pt.lists["t-2"], " ") != "b" || strings.Join(pt.of["b"], " ") != "t-2" {
			t.Fatalf("worker %d holds the pool's tests %+v, want only the latest, t-2 listing b", inst, pt)
		}
	}
}

// A staging of the set before the run has a manager (no replay yet) is
// refused, as it was before workers, and kept for no worker: a worker
// served later begins from the run's stagings only.
func TestASetStagingWithNoReplayIsRefusedAndKeptForNoWorker(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	p := &Proxy{logger: zap.NewNop()}
	if err := p.SetPoolNames([]string{"a"}, nil, nil); !errors.Is(err, errNoMockManager) {
		t.Fatalf("SetPoolNames with no replay gave %v, want errNoMockManager", err)
	}
	if len(p.instances.staged) != 0 {
		t.Fatalf("a refused staging was kept for later workers: %d kept", len(p.instances.staged))
	}
}

// A worker served while the run's manager serves exactly begins so, with
// nothing in its pool: a call it makes before the agent serves it its pool
// answers no staged mock. One served while the run's does not serve
// exactly is left as the run's is.
func TestAWorkerServedUnderExactServingBeginsWithAnEmptyPool(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	dest := ipv4Dest(t, "127.0.0.1:50066")
	p, _ := storeProxy(t, dest)
	ctx := context.Background()
	if err := p.SetMocks(ctx, nil, []*models.Mock{exactMock("a", 0, models.LifetimeSession)}); err != nil {
		t.Fatal(err)
	}
	if err := p.SetPoolNames([]string{"a"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if p.getMockManager().exactView() != nil {
		t.Fatal("the run's manager serves exactly before the agent served it")
	}
	if _, err := p.ServeInstance(1); err != nil {
		t.Fatal(err)
	}
	if v := instanceMgrOf(t, p, 1).exactView(); v != nil {
		t.Fatalf("worker 1, served while the run's manager did not serve exactly, serves exactly (pool %v)", v.pool)
	}
	if err := p.ServeExactPool(models.PoolKeyNone, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ServeInstance(2); err != nil {
		t.Fatal(err)
	}
	v := instanceMgrOf(t, p, 2).exactView()
	if v == nil {
		t.Fatal("worker 2, served while the run's manager serves exactly, does not")
	}
	if len(v.pool) != 0 || v.poolKey != models.PoolKeyNone {
		t.Fatalf("worker 2 began serving pool %q %v, want nothing until the agent serves it its own", v.poolKey, v.pool)
	}
}

// workerMisses is how the agent opens and reads a test worker's misses
// window on the worker's own manager (instanceExact).
type workerMisses interface {
	ContinueTestErrorCapture()
	GetMockErrors(context.Context) ([]models.UnmatchedCall, error)
}

// Each miss is filed in the window of the test worker whose process made
// it, as the kernel stamped its connection: a worker's test reads its own
// misses, never another worker's or the run's; one of a worker keploy no
// longer serves is no test's; and a set's start cuts each worker's tail with
// the run's.
func TestEachTestWorkersMissesAreReadByItsOwnTestsAlone(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	p, _ := storeProxy(t, ipv4Dest(t, "127.0.0.1:50071"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.StartErrorDrain(ctx)
	s1, err := p.ServeInstance(1)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := p.ServeInstance(2)
	if err != nil {
		t.Fatal(err)
	}
	w1, w2 := s1.(workerMisses), s2.(workerMisses)
	miss := func(call string, inst uint32) {
		report := &models.MockMismatchReport{Protocol: "HTTP", ActualSummary: call}
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, report), 0, inst, nil)
	}
	read := func(name string, r workerMisses) []string {
		t.Helper()
		got, err := r.GetMockErrors(ctx)
		if err != nil {
			t.Fatalf("%s's read: %v", name, err)
		}
		var calls []string
		for _, m := range got {
			calls = append(calls, fmt.Sprintf("%s@%d", m.ActualSummary, m.Instance))
		}
		return calls
	}
	w1.ContinueTestErrorCapture()
	w2.ContinueTestErrorCapture()
	p.ContinueTestErrorCapture()
	miss("GET /one", 1)
	miss("GET /two", 2)
	miss("GET /run", 0)
	if got := read("worker 1", w1); len(got) != 1 || got[0] != "GET /one@1" {
		t.Fatalf("worker 1's test read %v, want only its own miss", got)
	}
	if got := read("worker 2", w2); len(got) != 1 || got[0] != "GET /two@2" {
		t.Fatalf("worker 2's test read %v, want only its own miss", got)
	}
	if got := read("the run", p); len(got) != 1 || got[0] != "GET /run@0" {
		t.Fatalf("the run read %v, want only its own miss", got)
	}

	// A worker keploy stopped serving has no window: its late miss is no
	// test's, and reading it is an error.
	if err := p.StopServingInstance(2); err != nil {
		t.Fatal(err)
	}
	miss("GET /late", 2)
	w1.ContinueTestErrorCapture()
	p.ContinueTestErrorCapture()
	if got := read("worker 1", w1); len(got) != 0 {
		t.Fatalf("worker 1's test read %v, a stopped worker's miss", got)
	}
	if got := read("the run", p); len(got) != 0 {
		t.Fatalf("the run read %v, a stopped worker's miss", got)
	}
	if _, err := w2.GetMockErrors(ctx); err == nil {
		t.Fatal("a stopped worker's misses were read")
	}

	// A miss a worker made after its test's read is cut at the next set's
	// start, as the run's are.
	miss("GET /tail", 1)
	p.cutMissesAtSetStart(ctx)
	w1.ContinueTestErrorCapture()
	if got := read("worker 1", w1); len(got) != 0 {
		t.Fatalf("worker 1's next set's test read %v, the previous set's tail", got)
	}
}

// A worker's call keploy answers before any parser is handed its
// connection, one to a port the recording never saw whose client closed it
// without sending anything, is a miss of that worker's test: its test reads
// it, naming its process, and the run's window, which no worker's test
// reads, does not hold it.
func TestAWorkersMissAtAnUnlistedEndpointIsReadByItsOwnTest(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	p := testProxy(t)
	p.errChannel = make(chan error, 4)
	p.mockManager = NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.StartErrorDrain(ctx)
	recordedMySQL(p, "127.0.0.1:3306", "")
	s, err := p.ServeInstance(7)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.endInstances)
	w := s.(workerMisses)
	w.ContinueTestErrorCapture()
	p.ContinueTestErrorCapture()

	self := uint32(os.Getpid())
	client := newSilentClient()
	done := make(chan *mysqlProbe, 1)
	go func() {
		probe, _ := p.probeMysql(ctx, client, "10.9.9.9:13306", nil, 13306, models.MODE_TEST,
			models.OutgoingOptions{SrcPid: self, SrcInstance: 7}, zap.NewNop())
		done <- probe
	}()
	if probe := readOrVerdict(t, done, client); probe != nil {
		t.Fatalf("the probe decided (reason %q) before the client did anything", probe.Reason)
	}
	_ = client.Close() // the application gave up waiting for a greeting
	if probe := awaitEvent(t, done, "the probe's verdict once the client left"); probe.IsMySQL {
		t.Fatalf("reason %q: an endpoint the recording cannot be tied to was served as MySQL", probe.Reason)
	}
	got, err := w.GetMockErrors(ctx)
	if err != nil {
		t.Fatalf("worker 7's read: %v", err)
	}
	if len(got) != 1 || got[0].Instance != 7 || got[0].MatchPhase != models.MatchPhaseNoRequest || got[0].Source == nil || got[0].Source.PID != self {
		t.Fatalf("worker 7's test read %+v; want its one miss at the unlisted endpoint, naming process %d", got, self)
	}
	if got, err := p.GetMockErrors(ctx); err != nil || len(got) != 0 {
		t.Fatalf("the run's window read %+v (err %v); want nothing, the miss is worker 7's", got, err)
	}
}

// TestServeInstancePlainStartupServesOwnCallsIdenticallyToMain proves W1 and
// B3's serving contract on a real Proxy with ServeInstance, a plain recorded
// startup: set, and 2 parallel workers in BOTH KEPLOY_PROVEN unset and
// KEPLOY_PROVEN=1 modes:
//   - Staging ServeExactBackground on the run's proxy and claiming 2 workers
//     via ServeInstance(1) / ServeInstance(2) never leaves a worker's manager
//     in a mixed state in unset mode (ExactServing==true, ConsumeRefused(own)==true,
//     S12Background==false, scopedMockDb.passThrough()==true — identical to main).
//   - Serving real HTTP requests through handleConnection -> connManager(inst)
//     for worker 1 and worker 2 answers each worker's own call with its own
//     mock once, rejects a repeat and a drifted path, and keeps worker 2
//     completely isolated from worker 1.
func TestServeInstancePlainStartupServesOwnCallsIdenticallyToMain(t *testing.T) {
	httpMock := func(name, path, body string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: "api.keploy.io/v1beta1",
			Kind:    models.HTTP,
			Name:    name,
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimePerTest,
			},
			Spec: models.MockSpec{
				Metadata: map[string]string{"name": "Http"},
				HTTPReq: &models.HTTPReq{
					Method: "GET",
					URL:    "http://127.0.0.1:50061" + path,
					Header: map[string]string{"Host": "127.0.0.1:50061", "Connection": "close"},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "text/plain", "Content-Length": fmt.Sprint(len(body))},
					Body:       body,
				},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(5 * time.Millisecond),
			},
		}
	}

	callWorker := func(t *testing.T, p *Proxy, dest *agent.NetworkAddress, inst uint32, path string) (int, string) {
		t.Helper()
		dest.Instance = inst
		app, src := acceptedConn(t)
		done := make(chan error, 1)
		go func() { done <- p.handleConnection(context.Background(), p.inflight.track(src)) }()
		_, err := io.WriteString(app, fmt.Sprintf("GET %s HTTP/1.1\r\nHost: 127.0.0.1:50061\r\nConnection: close\r\n\r\n", path))
		if err != nil {
			t.Fatalf("write request %s: %v", path, err)
		}
		_ = app.SetReadDeadline(time.Now().Add(3 * time.Second))
		resp, readErr := http.ReadResponse(bufio.NewReader(app), nil)
		status, body := 502, ""
		if readErr == nil && resp != nil {
			status = resp.StatusCode
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			body = string(b)
		}
		_ = app.Close()
		<-done
		return status, body
	}

	base := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	for _, mode := range []struct {
		name   string
		proven string
	}{
		{"KEPLOY_PROVEN_unset", ""},
		{"KEPLOY_PROVEN_1", "1"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode.proven)
			dest := ipv4Dest(t, "127.0.0.1:50061")
			dest.KernelPid = uint32(os.Getpid())
			p, _ := instanceProxy(t, dest, nil)
			p.Integrations = map[integrations.IntegrationType]integrations.Integrations{
				integrations.HTTP: httpint.New(zap.NewNop()),
			}
			t.Cleanup(p.endInstances)

			seed := httpMock("mock-startup-seed", "/seed/1001", "boot-seed", base)
			own1 := httpMock("mock-own-1", "/items/1001", "own-1", base.Add(time.Second))
			own2 := httpMock("mock-own-2", "/other/2002", "own-2", base.Add(2*time.Second))

			if err := p.StageExactBackground(models.RecordedWithS12Routing); err != nil {
				t.Fatal(err)
			}
			if err := p.SetMocksWithWindow(context.Background(), nil, []*models.Mock{seed, own1, own2}, models.BaseTime, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if err := p.ServeExactBackground(models.RecordedWithS12Routing, []string{"mock-startup-seed"}, nil); err != nil {
				t.Fatal(err)
			}

			w1, err := p.ServeInstance(1)
			if err != nil {
				t.Fatalf("ServeInstance(1): %v", err)
			}
			w2, err := p.ServeInstance(2)
			if err != nil {
				t.Fatalf("ServeInstance(2): %v", err)
			}
			// Mirror ClaimInstance -> servePoolExactly on each worker.
			for _, w := range []agent.ExactServer{w1, w2} {
				if eb, ok := w.(agent.ExactBackgroundServer); ok {
					if err := eb.StageExactBackground(models.RecordedWithS12Routing); err != nil {
						t.Fatal(err)
					}
					if err := eb.ServeExactBackground(models.RecordedWithS12Routing, []string{"mock-startup-seed"}, nil); err != nil {
						t.Fatal(err)
					}
				}
				if err := w.ServeExactPool(models.PoolKeyNone, []string{"mock-startup-seed"}); err != nil {
					t.Fatal(err)
				}
			}

			m1 := instanceMgrOf(t, p, 1)
			wantS12 := true
			if m1.exactView() == nil || !m1.ExactServing() || !integrations.ConsumeRefused(m1, "mock-own-1") || integrations.S12Background(m1) != wantS12 {
				t.Fatalf("worker 1 state (%s): exactView=%v ExactServing=%v ConsumeRefused(own)=%v S12Background=%v (wantS12=%v)",
					mode.name, m1.exactView() != nil, m1.ExactServing(), integrations.ConsumeRefused(m1, "mock-own-1"), integrations.S12Background(m1), wantS12)
			}
			if !(&scopedMockDb{MockMemDb: m1}).passThrough() {
				t.Fatalf("worker 1 scopedMockDb.passThrough() must be true (%s)", mode.name)
			}

			// Open each worker's test and serve real HTTP calls via handleConnection.
			if err := w1.ServeExactTest("T1", []*models.Mock{own1}); err != nil {
				t.Fatal(err)
			}
			if err := w2.ServeExactTest("T2", []*models.Mock{own2}); err != nil {
				t.Fatal(err)
			}

			if st, body := callWorker(t, p, dest, 1, "/items/1001"); st != 200 || body != "own-1" {
				t.Fatalf("worker 1 own exact call (%s): got %d:%q; want 200:own-1", mode.name, st, body)
			}
			if mode.proven == "" {
				if st, body := callWorker(t, p, dest, 1, "/items/1001"); st != 200 || body != "own-1" {
					t.Fatalf("worker 1 own repeat read (%s): want own last answer 200:own-1 in default mode, got %d:%q", mode.name, st, body)
				}
			} else if st, body := callWorker(t, p, dest, 1, "/items/1001"); st == 200 {
				t.Fatalf("worker 1 own repeat call (%s): must miss under exact serving, got 200:%q", mode.name, body)
			}
			if st, body := callWorker(t, p, dest, 1, "/items/9999"); st == 200 {
				t.Fatalf("worker 1 own drifted call (%s): must miss under exact serving, got 200:%q", mode.name, body)
			}
			if st, body := callWorker(t, p, dest, 2, "/other/2002"); st != 200 || body != "own-2" {
				t.Fatalf("worker 2 own exact call (%s): got %d:%q; want 200:own-2", mode.name, st, body)
			}
		})
	}
}
