package replay

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
)

// heapHooks are prHooks that read the live heap as each test is sent.
type heapHooks struct {
	prHooks
	// noGC leaves the heap unread, so the run is timed as it runs.
	noGC  bool
	base  uint64
	first uint64
	peak  uint64
	sends int
}

func liveHeap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func (h *heapHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, id string) (interface{}, error) {
	if h.noGC {
		h.sends++
		return h.prHooks.SimulateRequest(ctx, tc, id)
	}
	cur := liveHeap()
	held := cur - min(h.base, cur)
	if h.sends == 0 {
		h.first = held
	}
	h.peak = max(h.peak, held)
	h.sends++
	return h.prHooks.SimulateRequest(ctx, tc, id)
}

// The heap a set's test cases hold while it runs, read whole and one at a
// time, on a set of large bodies written by testdb: at its first test the
// set read whole holds every body, the set read lazily one. (Each result
// still holds the bodies it compared until the report is written, so the
// peak grows with the set either way; that is the next change's.)
func TestRunTestSetLazyHeapHeldByTestCases(t *testing.T) {
	if testing.Short() {
		t.Skip("writes and reads a 20 MB test set four times")
	}
	const n, reqBody, respBody = 32, 128 << 10, 512 << 10
	run := func(lazy, timed bool) (*heapHooks, time.Duration) {
		h := newPartialRunHarness(t, n, 0)
		db := testdb.New(prLogger(), t.TempDir())
		for i, tc := range h.cases {
			tc.HTTPReq.Method = "POST"
			tc.HTTPReq.Header = map[string]string{"Content-Type": "application/json"}
			tc.HTTPReq.Body = `{"q":"` + strings.Repeat(string(rune('a'+i%26)), reqBody) + `"}`
			tc.HTTPResp.Header = map[string]string{"Content-Type": "application/json"}
			tc.HTTPResp.Body = `{"r":"` + strings.Repeat(string(rune('a'+i%26)), respBody) + `"}`
			if err := db.InsertTestCase(context.Background(), tc, "test-set-0", false); err != nil {
				t.Fatal(err)
			}
		}
		// Only the files hold the bodies now.
		h.cases, h.instr.cases = nil, nil
		hooks := &heapHooks{noGC: timed}
		h.replayer.hookImpl = hooks
		if lazy {
			h.replayer.testDB = db
			h.replayer.SetLazyRun(LazyRun{Index: db})
		} else {
			h.replayer.testDB = eagerOnly{db}
		}
		hooks.base = liveHeap()
		start := time.Now()
		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("the set ended %s; want PASSED", status)
		}
		if hooks.sends != n {
			t.Fatalf("sent %d tests; want %d", hooks.sends, n)
		}
		return hooks, time.Since(start)
	}
	eager, _ := run(false, false)
	lazy, _ := run(true, false)
	_, eagerTook := run(false, true)
	_, lazyTook := run(true, true)
	const mb = 1 << 20
	t.Logf("%d tests, %d KiB request and %d KiB response bodies: held at the first test: whole %.1f MiB, lazy %.1f MiB; peak: whole %.1f MiB, lazy %.1f MiB",
		n, reqBody>>10, respBody>>10, float64(eager.first)/mb, float64(lazy.first)/mb, float64(eager.peak)/mb, float64(lazy.peak)/mb)
	t.Logf("the set's run took: whole %s, lazy %s", eagerTook.Round(time.Millisecond), lazyTook.Round(time.Millisecond))
	if lazy.first*4 > eager.first {
		t.Errorf("the set read lazily held %d bytes at its first test; read whole, %d: want under a quarter", lazy.first, eager.first)
	}
}
