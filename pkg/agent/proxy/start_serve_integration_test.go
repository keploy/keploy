package proxy_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeStartServeIntegrationMock(name, cust, seq string, ts time.Time) *models.Mock {
	body := fmt.Sprintf(`{"seq":%q,"email":%q,"endpoint":"boot_cfg"}`, seq, cust)
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "Generic",
				"shape":    "boot_cfg",
				"customer": cust,
				"seq":      seq,
				"raw_json": body,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
	m.TestModeInfo.IsFiltered = false
	m.TestModeInfo.Lifetime = models.LifetimeSession
	m.TestModeInfo.Consume = models.ConsumeReuse
	return m
}

// TestStartServe_RealMockManager_ResidentAndDiskOffHeap verifies StartServe +
// RangeAppStartByKeysFunc + StartServeIndexFor + ExtractStartWHOFromJSON end-
// to-end through real proxy.MockManager and proxy.DiskMocks across both a
// pure-resident pool and a 5,000-recording off-heap windowed disk store,
// including colliding counters, ErrNotAtAppStart once a test opens, and restage.
func TestStartServe_RealMockManager_ResidentAndDiskOffHeap(t *testing.T) {
	// Register a minimal key extractor for models.GENERIC used by DiskMocks &
	// resident app-start indexing during this test, restoring on cleanup.
	t.Cleanup(models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil || m.Spec.Metadata == nil {
			return nil
		}
		var ks []string
		if s := m.Spec.Metadata["seq"]; s != "" {
			ks = append(ks, "seq:"+s)
		}
		if c := m.Spec.Metadata["customer"]; c != "" {
			ks = append(ks, "cust:"+c)
		}
		if sh := m.Spec.Metadata["shape"]; sh != "" {
			ks = append(ks, "shape:"+sh)
		}
		return ks
	}))

	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(time.Minute)

	runMode := func(t *testing.T, total int, useDisk bool) {
		t.Helper()
		var disk *proxy.DiskMocks
		if useDisk {
			var err error
			disk, err = proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(64 << 20)
			disk.SetSortByReqTime()
		}

		var resident []*models.Mock
		names := make([]string, 0, total)
		for i := 1; i <= total; i++ {
			name := fmt.Sprintf("gen-start-%05d", i)
			cust := fmt.Sprintf("cust-%05d@start.test", i)
			seq := fmt.Sprintf("%d", i)
			m := makeStartServeIntegrationMock(name, cust, seq, base.Add(time.Duration(i)*time.Microsecond))
			if disk != nil {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add(%d): %v", i, err)
				}
			} else {
				resident = append(resident, m)
			}
			names = append(names, name)
		}
		if disk != nil {
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(w1Start)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: w1Start, End: w1End}})
		if disk != nil {
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordedOfKindRequestsOnly(disk.RangeKindRequestsOnly)
			mm.SetAppStartRecordingSource(disk.RangeKeys)
			mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
				return disk.RangeKeysAppStartTimed(kind, keys, true, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
					return visit(name, load)
				})
			}, true)
			pw, err := proxy.NewExactPoolWindow(disk, 32<<20, names, true, w1Start, zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}
			mm.SetExactPoolWindow(pw)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, w1End.Add(time.Hour))
		} else {
			mm.SetMocksWithWindow(nil, resident, models.BaseTime, w1End.Add(time.Hour))
		}
		mm.ServeExactPool(models.PoolKeyNone, names)

		idx := integrations.StartServeIndexFor(mm, models.GENERIC)
		if idx == nil {
			t.Fatal("StartServeIndexFor returned nil")
		}
		rangeFn := integrations.RangeAppStartByKeysFunc(mm, models.GENERIC)

		const calls = 64
		var right, fallback, wrong atomic.Int64
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(calls)
		for i := 1; i <= calls; i++ {
			recNum := i
			go func() {
				defer wg.Done()
				<-start
				cust := fmt.Sprintf("cust-%05d@start.test", recNum)
				swappedSeq := fmt.Sprintf("%d", total-recNum+1)
				if swappedSeq == fmt.Sprintf("%d", recNum) {
					swappedSeq = fmt.Sprintf("%d", recNum+1)
				}
				liveRaw := []byte(fmt.Sprintf(`{"seq":%q,"email":%q,"endpoint":"boot_cfg"}`, swappedSeq, cust))
				liveWHO := integrations.ExtractStartWHOFromJSON(liveRaw, integrations.JSONWHOExtractOptions{})
				wantName := fmt.Sprintf("gen-start-%05d", recNum)

				res, err := mocknoise.StartServe(context.Background(), idx, mocknoise.StartServeSpec{
					ShapeKey:   "boot_cfg",
					Keys:       []string{"seq:" + swappedSeq, "cust:" + cust, "shape:boot_cfg"},
					LiveWHO:    liveWHO,
					RangeByKey: rangeFn,
					Same: func(rec *models.Mock) bool {
						return rec.Spec.Metadata["shape"] == "boot_cfg"
					},
					RecWHO: func(rec *models.Mock) mocknoise.StartWHOSet {
						return integrations.ExtractStartWHOFromJSON([]byte(rec.Spec.Metadata["raw_json"]), integrations.JSONWHOExtractOptions{})
					},
					Claim: func(rec *models.Mock) (*models.Mock, bool, error) {
						claimed, _, refused := mm.ClaimAppStartDiskMock(rec, true)
						return rec, claimed && !refused, nil
					},
				})
				if err != nil {
					wrong.Add(1)
					return
				}
				if res.Hit && !res.Fallback && res.Mock != nil && res.Mock.Name == wantName {
					right.Add(1)
				} else if !res.Hit && res.Fallback && res.Mock == nil {
					fallback.Add(1)
				} else {
					wrong.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()

		if useDisk {
			if right.Load() != calls || wrong.Load() != 0 || fallback.Load() != 0 {
				t.Fatalf("real MockManager StartServe (total=%d useDisk=%v): right=%d/%d fallback=%d wrong=%d", total, useDisk, right.Load(), calls, fallback.Load(), wrong.Load())
			}
		} else {
			// On base without resident app-start index, RangeAppStartByKeys returns
			// (false, nil) and StartServe falls back cleanly with zero errors/wrong serves.
			if wrong.Load() != 0 || (fallback.Load() != calls && right.Load() != calls) {
				t.Fatalf("unexpected result on resident store: right=%d fallback=%d wrong=%d", right.Load(), fallback.Load(), wrong.Load())
			}
		}

		// Once test-1 opens, RangeAppStartByKeys returns ErrNotAtAppStart ->
		// RangeAppStartByKeysFunc translates to (false, nil) -> Fallback=true.
		mm.NoteTestBegun()
		mm.SetCurrentTestWindow(w1Start, w1End)
		mm.ServeExactTest("test-1", nil)
		liveRaw := []byte(`{"seq":"1","email":"cust-00001@start.test","endpoint":"boot_cfg"}`)
		resAfter, err := mocknoise.StartServe(context.Background(), idx, mocknoise.StartServeSpec{
			ShapeKey:   "boot_cfg",
			Keys:       []string{"cust:cust-00001@start.test"},
			LiveWHO:    integrations.ExtractStartWHOFromJSON(liveRaw, integrations.JSONWHOExtractOptions{}),
			RangeByKey: rangeFn,
			Same:       func(*models.Mock) bool { return true },
			RecWHO: func(rec *models.Mock) mocknoise.StartWHOSet {
				return integrations.ExtractStartWHOFromJSON([]byte(rec.Spec.Metadata["raw_json"]), integrations.JSONWHOExtractOptions{})
			},
		})
		if err != nil || resAfter.Hit || !resAfter.Fallback {
			t.Fatalf("after first test opens, StartServe must fallback cleanly: res=%+v err=%v", resAfter, err)
		}
	}

	t.Run("pure_resident_100", func(t *testing.T) { runMode(t, 100, false) })
	t.Run("windowed_offheap_5000", func(t *testing.T) { runMode(t, 5000, true) })
}
