package proxy

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// A staging (including a BaseTime set-boundary staging) must not clear the
// previous startup/unfiltered trees before their replacements are built and
// published: concurrent readers would briefly see empty tiers and miss valid
// mocks.
func TestSetMocksWithWindowBoundaryNeverShowsEmptyTiers(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()

	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	unf := make([]*models.Mock, 0, 3000)
	for i := 0; i < 3000; i++ {
		ts := base.Add(-time.Hour + time.Duration(i)*time.Millisecond)
		unf = append(unf, &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("sess-%d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://cfg.internal/%d", i)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
		})
	}
	boot := make([]*models.Mock, 0, 500)
	for i := 0; i < 500; i++ {
		ts := base.Add(-30*time.Minute + time.Duration(i)*time.Millisecond)
		boot = append(boot, &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("boot-%d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://boot.internal/%d", i)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
		})
	}

	// Set up a previous set's trees, then a set boundary staging.
	mm.SetMocksWithWindow(boot, unf, models.BaseTime, base.Add(time.Hour))
	if u, _ := mm.GetUnFilteredMocks(); len(u) != len(unf) {
		t.Fatalf("baseline unfiltered = %d, want %d", len(u), len(unf))
	}
	if s, _ := mm.GetStartupMocks(); len(s) != len(boot)+len(unf) {
		t.Fatalf("baseline startup = %d, want %d", len(s), len(boot)+len(unf))
	}

	var stop atomic.Bool
	var reads, unfEmpty, startEmpty atomic.Int64
	var wg sync.WaitGroup
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				u, _ := mm.GetUnFilteredMocks()
				s, _ := mm.GetStartupMocks()
				reads.Add(1)
				if len(u) == 0 {
					unfEmpty.Add(1)
				}
				if len(s) == 0 {
					startEmpty.Add(1)
				}
			}
		}()
	}

	for i := 0; i < 20; i++ {
		mm.ResetForReplaySession()
		mm.SetMocksWithWindow(boot, unf, models.BaseTime, base.Add(time.Hour))
	}
	stop.Store(true)
	wg.Wait()

	if unfEmpty.Load() > 0 || startEmpty.Load() > 0 {
		t.Fatalf("concurrent reader observed empty tier during boundary staging: unfiltered=%d startup=%d of %d reads",
			unfEmpty.Load(), startEmpty.Load(), reads.Load())
	}
}

// The Pass-2 unfiltered window mutates the resident tree incrementally at a
// test boundary (evictions followed by admissions). Readers of the session
// tier must see either the complete pre-slide or post-slide tree, never the
// intermediate tree between evicting the old window and admitting the new one.
func TestUnfilteredWindowSlideNeverShowsEmptyTier(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	const total = 1000
	mocks := make([]*models.Mock, total)
	for i := 0; i < total; i++ {
		mocks[i] = makeTestWindowMock(
			fmt.Sprintf("slide-%05d", i),
			testWindowKind,
			base.Add(time.Duration(i)*20*time.Millisecond),
			map[string]string{"wkey": fmt.Sprintf("sk-%d", i)},
		)
	}
	disk := newTestWindowDisk(t, mocks)
	win, err := NewUnfilteredWindow(disk, 16<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))

	// Two disjoint windows: each slide evicts the old window's resident mocks
	// before admitting the new window's.
	wins := [][2]time.Time{
		{base, base.Add(time.Second)},
		{base.Add(10 * time.Second), base.Add(11 * time.Second)},
	}
	mm.SetFilteredMocksWithMappingWindow(nil, nil, wins[0][0], wins[0][1])
	u0, _ := mm.GetUnFilteredMocks()
	if len(u0) == 0 {
		t.Fatal("precondition: unfiltered window resident set is empty")
	}
	// Record the number of mocks one window keeps resident: a slide swaps
	// these two disjoint sets, so a reader sees either one full set or the
	// other, never zero.
	want := len(u0)

	var stop atomic.Bool
	var reads, short atomic.Int64
	var wg sync.WaitGroup
	for r := 0; r < 8; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				u, _ := mm.GetUnFilteredMocks()
				reads.Add(1)
				if len(u) < want {
					short.Add(1)
				}
			}
		}()
	}

	for i := 1; i <= 200; i++ {
		w := wins[i%2]
		mm.SetFilteredMocksWithMappingWindow(nil, nil, w[0], w[1])
	}
	stop.Store(true)
	wg.Wait()

	if short.Load() > 0 {
		t.Fatalf("concurrent reader observed a partial unfiltered tree during slide: %d of %d reads held fewer than %d mocks",
			short.Load(), reads.Load(), want)
	}
}

// The exact-serving read path (shownOf, and the keyed walk through
// rangeShownKeyed) resolves a tier's split through TreeDb.rlockPart: it holds
// the tree's view read lock across that read. A multi-step writer (a window
// slide, a retained-tier restore, a mapping delta) holds the view write lock
// while it swaps entries, so a reader that does not take it can read the tree
// between two steps and miss a mock that was never gone.
func TestExactServingReadTakesViewLock(t *testing.T) {
	db := NewTreeDb(customComparator)
	info := models.TestModeInfo{ID: 1, SortOrder: 1}
	db.insert(info, &models.Mock{
		Name: "cfg-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "config"},
		},
		TestModeInfo: info,
	})
	v := &exactView{}

	db.lockViewWrite()
	released := false
	release := func() {
		if !released {
			released = true
			db.unlockViewWrite()
		}
	}
	defer release()

	started := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		close(started)
		done <- len(v.shownOf(db, models.HTTP))
	}()
	<-started
	select {
	case n := <-done:
		release()
		t.Fatalf("shownOf read the tree while its view write lock was held (read %d mocks)", n)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case n := <-done:
		if n != 1 {
			t.Fatalf("shownOf after the view lock was released read %d mocks, want 1", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shownOf did not finish after the view lock was released")
	}
}

// BenchmarkBoundaryStagingPeakHeap measures the heap held while a set
// boundary staging builds the next set's startup and unfiltered trees. The
// previous set's trees stay readable until the replacements are published
// (setMocksWithWindowLockedRetainingOptionsMapping), so both generations are
// resident at the peak. GC is off across the staging, so HeapAlloc right after
// it counts everything staging left behind rather than what a collection
// happened to reclaim: an upper bound on the peak.
//
//	go test ./pkg/agent/proxy -run '^$' -bench BoundaryStagingPeakHeap -benchtime 1x
func BenchmarkBoundaryStagingPeakHeap(b *testing.B) {
	const (
		sessionMocks = 20000
		startupMocks = 2000
		bodySize     = 1 << 10
	)
	body := strings.Repeat("x", bodySize)
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	end := base.Add(2 * time.Hour)
	makeSet := func(tag string) (boot, unf []*models.Mock) {
		boot = make([]*models.Mock, 0, startupMocks)
		for i := 0; i < startupMocks; i++ {
			ts := base.Add(-time.Hour + time.Duration(i)*time.Millisecond)
			boot = append(boot, &models.Mock{
				Version: models.GetVersion(),
				Name:    fmt.Sprintf("%s-boot-%d", tag, i),
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "config"},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://boot.internal/%s/%d", tag, i)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true, IsFiltered: true},
			})
		}
		unf = make([]*models.Mock, 0, sessionMocks)
		for i := 0; i < sessionMocks; i++ {
			ts := base.Add(-time.Hour + time.Duration(i)*time.Millisecond)
			unf = append(unf, &models.Mock{
				Version: models.GetVersion(),
				Name:    fmt.Sprintf("%s-sess-%d", tag, i),
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://cfg.internal/%s/%d", tag, i)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
			})
		}
		return boot, unf
	}
	bootA, unfA := makeSet("a")
	bootB, unfB := makeSet("b")

	var emptyHeap, oldSet, peakBoth uint64
	for i := 0; i < b.N; i++ {
		mm := NewMockManager(nil, nil, zap.NewNop())
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		emptyHeap = ms.HeapAlloc

		mm.SetMocksWithWindow(bootA, unfA, models.BaseTime, end)
		runtime.GC()
		runtime.ReadMemStats(&ms)
		oldSet = ms.HeapAlloc - emptyHeap

		func() {
			prev := debug.SetGCPercent(-1)
			defer debug.SetGCPercent(prev)
			mm.ResetForReplaySession()
			mm.SetMocksWithWindow(bootB, unfB, models.BaseTime, end)
			runtime.ReadMemStats(&ms)
		}()
		peakBoth = ms.HeapAlloc - emptyHeap

		mm.Close()
		runtime.GC()
	}
	b.ReportMetric(float64(oldSet>>20), "MiB-old-set")
	b.ReportMetric(float64(peakBoth>>20), "MiB-peak-both")
	if peakBoth > oldSet {
		b.ReportMetric(float64((peakBoth-oldSet)>>20), "MiB-over-old-code-peak")
	}
}
