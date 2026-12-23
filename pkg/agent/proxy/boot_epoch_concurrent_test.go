package proxy_test

import (
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeBootEpochConcMock(name, path string, epoch int, ts time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq: &models.HTTPReq{
				Method: "GET",
				URL:    "http://orders.internal" + path,
				Header: map[string]string{"Host": "orders.internal", "Accept": "application/json"},
			},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: `{"ok":true}`},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, Consume: models.ConsumeReuse},
	}
	if epoch > 0 {
		m.Spec.Metadata[models.BootEpochMetadataKey] = strconv.Itoa(epoch)
	}
	return m
}

type bootEpochConcRec struct {
	key   string
	epoch int
	ts    time.Time
}

func foldBootEpochEarliest(recs []bootEpochConcRec) map[string]map[int]time.Time {
	out := map[string]map[int]time.Time{}
	note := func(k string, r bootEpochConcRec) {
		m := out[k]
		if m == nil {
			m = map[int]time.Time{}
			out[k] = m
		}
		if e, ok := m[r.epoch]; !ok || r.ts.Before(e) {
			m[r.epoch] = r.ts
		}
	}
	for _, r := range recs {
		note(r.key, r)
		note("", r)
	}
	return out
}

func expectBootEpochBefore(earliest map[int]time.Time, cutoff time.Time) int {
	hi := 0
	for ep, ts := range earliest {
		if ep > hi && (cutoff.IsZero() || ts.Before(cutoff)) {
			hi = ep
		}
	}
	return hi
}

// TestStartupBootEpoch_ConcurrentIndex exercises concurrent staging writers
// (SetFilteredMocks, SetUnFilteredMocks, SetMocksWithWindow) against
// concurrent MaxStartupBootEpoch readers across inline and spilled (including
// >MaxInt32) boot-epoch entries, verifying race-freedom and exact parity with
// a reference earliest-timestamp fold.
func TestStartupBootEpoch_ConcurrentIndex(t *testing.T) {
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base)

	const writers, stagings, per, paths = 8, 120, 6, 300
	keyOf := make([][]string, paths)
	keySet := map[string]bool{}
	for p := 0; p < paths; p++ {
		ks, pinned, _ := integrations.ExtractWindowKeys(makeBootEpochConcMock("k", fmt.Sprintf("/v1/orders/list-%d", p), 1, base.Add(time.Second)))
		if pinned || len(ks) == 0 {
			t.Fatalf("path %d: keys=%q pinned=%v, want keys", p, ks, pinned)
		}
		keyOf[p] = ks
		for _, k := range ks {
			keySet[k] = true
		}
	}

	var mu sync.Mutex
	var published []bootEpochConcRec
	var done atomic.Bool
	var readerChecks, readerFails atomic.Int64
	var firstFail atomic.Pointer[string]

	var rwg sync.WaitGroup
	for r := 0; r < 4; r++ {
		rwg.Add(1)
		go func(r int) {
			defer rwg.Done()
			rng := rand.New(rand.NewSource(int64(1000 + r)))
			for !done.Load() {
				mu.Lock()
				n := len(published)
				var rec bootEpochConcRec
				if n > 0 {
					rec = published[rng.Intn(n)]
				}
				mu.Unlock()
				if n == 0 {
					continue
				}
				z := mm.MaxStartupBootEpoch(time.Time{}, models.HTTP, rec.key)
				c := mm.MaxStartupBootEpoch(rec.ts.Add(time.Nanosecond), models.HTTP, rec.key)
				all := mm.MaxStartupBootEpoch(time.Time{}, models.HTTP)
				readerChecks.Add(1)
				if z < rec.epoch || c < rec.epoch || all < rec.epoch {
					readerFails.Add(1)
					s := fmt.Sprintf("key=%s epoch=%d ts=%s: zero=%d cut=%d all=%d", rec.key, rec.epoch, rec.ts.Format(time.RFC3339Nano), z, c, all)
					firstFail.CompareAndSwap(nil, &s)
				}
			}
		}(r)
	}

	var wwg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wwg.Add(1)
		go func(w int) {
			defer wwg.Done()
			rng := rand.New(rand.NewSource(int64(w + 1)))
			for s := 0; s < stagings; s++ {
				ms := make([]*models.Mock, per)
				var recs []bootEpochConcRec
				for j := range ms {
					p := rng.Intn(paths)
					ep := 1 + rng.Intn(4)
					if rng.Intn(200) == 0 {
						ep = math.MaxInt32 + 1 + rng.Intn(3)
					}
					ts := base.Add(time.Duration(rng.Int63n(int64(1000 * time.Second))))
					ms[j] = makeBootEpochConcMock(fmt.Sprintf("w%d-s%d-%d", w, s, j), fmt.Sprintf("/v1/orders/list-%d", p), ep, ts)
					for _, k := range keyOf[p] {
						recs = append(recs, bootEpochConcRec{key: k, epoch: ep, ts: ts})
					}
				}
				switch s % 3 {
				case 0:
					mm.SetFilteredMocks(ms)
				case 1:
					mm.SetUnFilteredMocks(ms)
				default:
					mm.SetMocksWithWindow(ms, nil, base.Add(time.Duration(s)*time.Second), base.Add(time.Duration(s+1)*time.Second))
				}
				mu.Lock()
				published = append(published, recs...)
				mu.Unlock()
			}
		}(w)
	}
	wwg.Wait()
	done.Store(true)
	rwg.Wait()

	if readerFails.Load() > 0 {
		t.Fatalf("readers saw a staged epoch missing %d of %d times; first: %s", readerFails.Load(), readerChecks.Load(), *firstFail.Load())
	}
	rng := rand.New(rand.NewSource(99))
	cutoffs := []time.Time{{}}
	for i := 0; i < 40; i++ {
		cutoffs = append(cutoffs, base.Add(time.Duration(rng.Int63n(int64(1000*time.Second)))))
	}
	ref := foldBootEpochEarliest(published)
	for key := range keySet {
		for _, c := range cutoffs {
			want := expectBootEpochBefore(ref[key], c)
			if got := mm.MaxStartupBootEpoch(c, models.HTTP, key); got != want {
				t.Fatalf("key=%s cutoff=%s got=%d want=%d", key, c.Format(time.RFC3339Nano), got, want)
			}
		}
	}
	for _, c := range cutoffs {
		want := expectBootEpochBefore(ref[""], c)
		if got := mm.MaxStartupBootEpoch(c, models.HTTP); got != want {
			t.Fatalf("store-wide cutoff=%s got=%d want=%d", c.Format(time.RFC3339Nano), got, want)
		}
	}
}

// TestStartupBootEpoch_DiskSharedSnapshotCOW verifies that an UnfilteredWindow
// borrowing a finalized DiskMocks boot-epoch index remains isolated and
// race-free while subsequent DiskMocks.Add calls trigger copy-on-write for
// later windows.
func TestStartupBootEpoch_DiskSharedSnapshotCOW(t *testing.T) {
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = disk.Close() }()
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	const paths = 200
	keyOf := make([]string, paths)
	for p := 0; p < paths; p++ {
		m := makeBootEpochConcMock(fmt.Sprintf("d-%d", p), fmt.Sprintf("/v1/orders/list-%d", p), 1+p%2, base.Add(time.Duration(p)*time.Second))
		ks, _, _ := integrations.ExtractWindowKeys(m)
		keyOf[p] = ks[0]
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
	}
	disk.Finalize()
	win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	var done atomic.Bool
	var fails atomic.Int64
	var wg sync.WaitGroup
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			for i := 0; !done.Load(); i++ {
				p := (i*7 + r) % paths
				if got := win.MaxStartupBootEpoch(time.Time{}, models.HTTP, keyOf[p]); got != 1+p%2 {
					fails.Add(1)
				}
			}
		}(r)
	}
	for round := 0; round < 3; round++ {
		for p := 0; p < paths; p++ {
			m := makeBootEpochConcMock(fmt.Sprintf("late-%d-%d", round, p), fmt.Sprintf("/v1/orders/list-%d", p), 5+round, base.Add(time.Duration(p)*time.Second-time.Millisecond))
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		disk.Finalize()
		win2, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		for p := 0; p < paths; p++ {
			if got := win2.MaxStartupBootEpoch(time.Time{}, models.HTTP, keyOf[p]); got != 5+round {
				t.Fatalf("round %d: second window key %d got %d want %d", round, p, got, 5+round)
			}
		}
	}
	done.Store(true)
	wg.Wait()
	if fails.Load() > 0 {
		t.Fatalf("first window snapshot changed under later Adds %d times", fails.Load())
	}
}
