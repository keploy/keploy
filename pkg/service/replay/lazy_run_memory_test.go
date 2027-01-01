package replay

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
)

// memSampler reads the heap every millisecond while a run goes: the most heap
// in use by objects (live and not yet collected), and the most heap live
// after a collection.
type memSampler struct {
	stop      chan struct{}
	done      sync.WaitGroup
	peakInUse uint64
	peakLive  uint64
}

func startMemSampler() *memSampler {
	s := &memSampler{stop: make(chan struct{})}
	samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/gc/heap/live:bytes"}}
	read := func() {
		metrics.Read(samples)
		s.peakInUse = max(s.peakInUse, samples[0].Value.Uint64())
		s.peakLive = max(s.peakLive, samples[1].Value.Uint64())
	}
	s.done.Add(1)
	go func() {
		defer s.done.Done()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			read()
			select {
			case <-s.stop:
				read()
				return
			case <-tick.C:
			}
		}
	}()
	return s
}

func (s *memSampler) finish() { close(s.stop); s.done.Wait() }

// memRun is one run of a set on disk: its peaks and how long it took.
type memRun struct {
	// base is the heap live before the run; the peaks are over it.
	base                uint64
	peakInUse, peakLive uint64
	took                time.Duration
	reports             string
}

// writeMemSet writes n test cases, each with a request body of req bytes and a
// response body of resp bytes, to a yaml test store in dir, against the app
// at the harness's listener, and gives the store.
func writeMemSet(t *testing.T, dir string, h *prRun, req, resp int) *testdb.TestYaml {
	t.Helper()
	db := testdb.New(prLogger(), dir)
	for i, tc := range h.cases {
		c := rune('a' + i%26)
		tc.HTTPReq.Method = "POST"
		tc.HTTPReq.Header = map[string]string{"Content-Type": "application/json"}
		tc.HTTPReq.Body = `{"q":"` + strings.Repeat(string(c), max(req-8, 0)) + `"}`
		tc.HTTPResp.Header = map[string]string{"Content-Type": "application/json"}
		tc.HTTPResp.Body = `{"r":"` + strings.Repeat(string(c), max(resp-8, 0)) + `"}`
		if err := db.InsertTestCase(context.Background(), tc, "test-set-0", false); err != nil {
			t.Fatal(err)
		}
	}
	// Only the files hold the bodies now.
	h.cases, h.instr.cases = nil, nil
	return db
}

// runMemSet replays the set in keployDir (written by writeMemSet) with the
// yaml report store, read whole (lazy false, today's run) or as keploy's CLI
// runs it (LazyRun: the index, the result bodies spilled), and reads the heap
// all the while. limit, when > 0, is a soft memory limit for the run.
func runMemSet(t *testing.T, keployDir string, n, req, resp int, lazy bool, limit int64) memRun {
	t.Helper()
	h := newPartialRunHarness(t, n, 0)
	// A set already written there (an earlier run's) is replayed as it is.
	var db *testdb.TestYaml
	if _, err := os.Stat(filepath.Join(keployDir, "test-set-0")); err == nil {
		db = testdb.New(prLogger(), keployDir)
		h.cases, h.instr.cases = nil, nil
	} else {
		db = writeMemSet(t, keployDir, h, req, resp)
	}
	h.replayer.config.Path = keployDir
	reports := filepath.Join(keployDir, "reports-eager")
	if lazy {
		reports = filepath.Join(keployDir, "reports-lazy")
	}
	h.replayer.reportDB = reportdb.New(prLogger(), reports)
	if lazy {
		h.replayer.testDB = db
		h.replayer.SetLazyRun(LazyRun{Index: db, SpillResultBodies: true})
	} else {
		h.replayer.testDB = eagerOnly{db}
	}
	runtime.GC()
	runtime.GC()
	baseSample := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(baseSample)
	base := baseSample[0].Value.Uint64()
	if limit > 0 {
		old := debug.SetMemoryLimit(limit)
		defer debug.SetMemoryLimit(old)
	}
	s := startMemSampler()
	start := time.Now()
	status := h.run(t)
	took := time.Since(start)
	s.finish()
	if status != models.TestSetStatusPassed {
		t.Fatalf("the set ended %s; want PASSED", status)
	}
	return memRun{base: base, peakInUse: s.peakInUse - min(base, s.peakInUse), peakLive: s.peakLive - min(base, s.peakLive), took: took, reports: reports}
}

// The same run read whole and read as keploy's CLI reads it (the index, each
// result's bodies spilled) writes the same report, byte for byte but for the
// times it ran at.
func TestRunTestSetLazyReportIsTheEagerReport(t *testing.T) {
	saved := testIndexerOf
	testIndexerOf = nil
	t.Cleanup(func() { testIndexerOf = saved })
	dir := t.TempDir()
	eager := runMemSet(t, dir, 6, 2<<10, 8<<10, false, 0)
	lazy := runMemSet(t, dir, 6, 2<<10, 8<<10, true, 0)
	times := regexp.MustCompile(`(?m)^(\s*-?\s*)(created_at|started|completed|time_taken|"created_at"|"started"|"completed"|"time_taken"|"timeTaken"):.*$`)
	read := func(reports string) string {
		b, err := os.ReadFile(filepath.Join(reports, "test-run-0", "test-set-0-report.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		return times.ReplaceAllString(string(b), "$1$2: <time>")
	}
	want, got := read(eager.reports), read(lazy.reports)
	if !strings.Contains(want, strings.Repeat("a", 1000)) {
		t.Fatal("the eager report holds no body: the comparison would prove nothing")
	}
	if got != want {
		t.Fatalf("the report read lazily is not the report read whole:\n--- lazy\n%s\n--- whole\n%s", got, want)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*keploy-result-bodies-*")); len(left) != 0 {
		t.Errorf("the spill files %v were left after the set ended", left)
	}
}

// The heap a run holds goes back up toward a run read whole if anything keeps
// the set's test cases or result bodies again: the most heap live after a
// collection over the whole run, read lazily, stays under a quarter of the
// same run read whole.
func TestRunTestSetLazyPeakHeapStaysDown(t *testing.T) {
	if testing.Short() {
		t.Skip("writes and replays a 40 MB test set twice")
	}
	saved := testIndexerOf
	testIndexerOf = nil
	t.Cleanup(func() { testIndexerOf = saved })
	const n, req, resp = 64, 64 << 10, 512 << 10
	eager := runMemSet(t, t.TempDir(), n, req, resp, false, 0)
	lazy := runMemSet(t, t.TempDir(), n, req, resp, true, 0)
	t.Logf("%d tests of %d KiB + %d KiB, over the heap live before each run (%s, %s): highest live heap whole %s, lazy %s; peak heap in use whole %s, lazy %s; took whole %s, lazy %s",
		n, req>>10, resp>>10, mib(eager.base), mib(lazy.base), mib(eager.peakLive), mib(lazy.peakLive), mib(eager.peakInUse), mib(lazy.peakInUse), eager.took.Round(time.Millisecond), lazy.took.Round(time.Millisecond))
	if lazy.peakLive*4 > eager.peakLive {
		t.Errorf("highest live heap read lazily %s; read whole %s: want under a quarter", mib(lazy.peakLive), mib(eager.peakLive))
	}
}

// Under a memory limit the run read whole cannot keep to, the run read
// lazily keeps to it: its heap in use stays under the limit all run long,
// while the run read whole goes over it.
func TestRunTestSetLazyStaysUnderAMemoryLimitTheEagerRunExceeds(t *testing.T) {
	if testing.Short() {
		t.Skip("writes and replays a 40 MB test set twice")
	}
	saved := testIndexerOf
	testIndexerOf = nil
	t.Cleanup(func() { testIndexerOf = saved })
	const n, req, resp = 64, 64 << 10, 512 << 10
	// The test binary's own heap, then room for one test's bodies and the
	// index, well under the set's 36 MiB of bodies.
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	limit := int64(base.HeapAlloc) + 24<<20
	eager := runMemSet(t, t.TempDir(), n, req, resp, false, limit)
	lazy := runMemSet(t, t.TempDir(), n, req, resp, true, limit)
	eagerPeak, lazyPeak := eager.base+eager.peakInUse, lazy.base+lazy.peakInUse
	t.Logf("memory limit %s: peak heap in use whole %s, lazy %s", mib(uint64(limit)), mib(eagerPeak), mib(lazyPeak))
	if eagerPeak <= uint64(limit) {
		t.Fatalf("the run read whole kept under the limit (%s <= %s): the limit proves nothing", mib(eagerPeak), mib(uint64(limit)))
	}
	if lazyPeak > uint64(limit) {
		t.Errorf("the run read lazily went over the memory limit: %s > %s", mib(lazyPeak), mib(uint64(limit)))
	}
}

// The two shapes of the review of #5797, several runs each, read whole and lazily: set
// KEPLOY_LAZY_PEAK=1 to run it (it writes 350 MB).
func TestRunTestSetLazyPeakShapes(t *testing.T) {
	which := os.Getenv("KEPLOY_LAZY_PEAK")
	if which == "" {
		t.Skip("set KEPLOY_LAZY_PEAK=1 (both), large or small to measure the shapes")
	}
	saved := testIndexerOf
	testIndexerOf = nil
	t.Cleanup(func() { testIndexerOf = saved })
	shapes := []struct {
		name         string
		n, req, resp int
	}{
		{"600 tests, 64 KB request + 512 KB response", 600, 64 << 10, 512 << 10},
		{"8,000 small tests, 200 B + 1.5 KB", 8000, 200, 1536},
	}
	for i, sh := range shapes {
		if (which == "large" && i != 0) || (which == "small" && i != 1) {
			continue
		}
		for _, lazy := range []bool{false, true} {
			for i := 0; i < 3; i++ {
				r := runMemSet(t, t.TempDir(), sh.n, sh.req, sh.resp, lazy, 0)
				mode := "eager"
				if lazy {
					mode = "lazy"
				}
				t.Logf("| %s | %s | run %d | highest live %s | peak in use %s | %s |", sh.name, mode, i+1, mib(r.peakLive), mib(r.peakInUse), r.took.Round(10*time.Millisecond))
			}
		}
	}
}

func mib(b uint64) string { return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20)) }

// dirWatchHooks are prHooks that list a directory as each test is sent.
type dirWatchHooks struct {
	prHooks
	dirs []string
	seen []string
}

func (h *dirWatchHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, id string) (interface{}, error) {
	for _, d := range h.dirs {
		matches, _ := filepath.Glob(filepath.Join(d, "*keploy-result-bodies-*"))
		h.seen = append(h.seen, matches...)
	}
	return h.prHooks.SimulateRequest(ctx, tc, id)
}

// While a set runs with its result bodies spilled, no file of them is in the
// keploy directory (which is committed with the tests) or anywhere a killed
// run would leave it: the spill is in the temporary directory, removed as
// soon as it is open.
func TestRunTestSetLazySpillIsNeverInTheKeployDir(t *testing.T) {
	saved := testIndexerOf
	testIndexerOf = nil
	t.Cleanup(func() { testIndexerOf = saved })
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	dir := filepath.Join(t.TempDir(), "keploy")
	h := newPartialRunHarness(t, 3, 0)
	db := writeMemSet(t, dir, h, 1<<10, 4<<10)
	h.replayer.config.Path = dir
	h.replayer.reportDB = reportdb.New(prLogger(), filepath.Join(dir, "reports"))
	h.replayer.testDB = db
	hooks := &dirWatchHooks{dirs: []string{dir, filepath.Join(dir, "test-set-0"), tmp}}
	h.replayer.hookImpl = hooks
	h.replayer.SetLazyRun(LazyRun{Index: db, SpillResultBodies: true})
	if status := h.run(t); status != models.TestSetStatusPassed {
		t.Fatalf("the set ended %s; want PASSED", status)
	}
	if len(hooks.seen) != 0 {
		t.Fatalf("a spill file was on disk while the set ran: %v", hooks.seen)
	}
}
