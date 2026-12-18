package proxy

import (
	"fmt"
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
