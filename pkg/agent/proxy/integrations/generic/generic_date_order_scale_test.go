package generic_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func mk0937ScaleBinMock(name string, req, resp []byte, ts time.Time, id int) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type": "mocks",
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin: models.FromClient,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: base64.StdEncoding.EncodeToString(req),
				}},
			}},
			GenericResponses: []models.Payload{{
				Origin: models.FromServer,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: base64.StdEncoding.EncodeToString(resp),
				}},
			}},
		},
		TestModeInfo: models.TestModeInfo{
			ID:         id,
			Lifetime:   models.LifetimeSession,
			IsFiltered: true,
		},
	}
}

// TestGeneric_DateOrder_6000DifferentDated_ClockNextDay_200Callers measures
// wall time and heap allocation for 200 concurrent callers issuing 200
// different never-recorded dated reads and writes against 6,000 different
// dated recordings when the replay clock is one day later (ClockDayMoved=true).
func TestGeneric_DateOrder_6000DifferentDated_ClockNextDay_200Callers(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	liveNow := recBase.Add(24 * time.Hour) // one day later -> ClockDayMoved == true

	const (
		nMocks   = 6000
		nCallers = 200
	)

	for _, kind := range []string{"reads", "writes"} {
		kind := kind
		t.Run(kind, func(t *testing.T) {
			mocks := make([]*models.Mock, 0, nMocks)
			names := make([]string, 0, nMocks)
			for i := 0; i < nMocks; i++ {
				var req, resp []byte
				if kind == "reads" {
					req = []byte(fmt.Sprintf("GET /ledger/item-%06d?day=2026-12-23\r\n", 100000+i))
					resp = []byte(fmt.Sprintf("ITEM %06d\r\n", 100000+i))
				} else {
					req = []byte(fmt.Sprintf("PUT /ledger/item-%06d?day=2026-12-23 val=%d\r\n", 100000+i, i))
					resp = []byte(fmt.Sprintf("WROTE %06d\r\n", 100000+i))
				}
				m := mk0937ScaleBinMock(fmt.Sprintf("d6k-%s-%04d", kind, i), req, resp, recBase.Add(time.Duration(i)*time.Microsecond), i+1)
				mocks = append(mocks, m)
				names = append(names, m.Name)
			}

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: recBase.Add(10 * time.Second), End: recBase.Add(15 * time.Second)},
			})
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, liveNow.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, names)

			runtime.GC()
			var msBefore, msAfter runtime.MemStats
			runtime.ReadMemStats(&msBefore)

			var answered atomic.Int32
			startCh := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(nCallers)
			t0 := time.Now()
			for i := 0; i < nCallers; i++ {
				go func(idx int) {
					defer wg.Done()
					<-startCh
					var live []byte
					if kind == "reads" {
						live = []byte(fmt.Sprintf("GET /ledger/never-%06d?day=2026-12-24\r\n", 8900100+idx))
					} else {
						live = []byte(fmt.Sprintf("PUT /ledger/never-%06d?day=2026-12-24 val=%d\r\n", 8900100+idx, 8900100+idx))
					}
					ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
					if err == nil && ok {
						answered.Add(1)
					}
				}(i)
			}
			close(startCh)
			wg.Wait()
			elapsed := time.Since(t0)

			runtime.ReadMemStats(&msAfter)
			allocMB := float64(msAfter.TotalAlloc-msBefore.TotalAlloc) / (1024 * 1024)
			inuseMB := float64(msAfter.HeapAlloc) / (1024 * 1024)
			t.Logf("6000_diff_%s x %d callers (ClockDayMoved=true): answered=%d elapsed=%s totalAlloc=%.1fMB heapInuse=%.1fMB",
				kind, nCallers, answered.Load(), elapsed, allocMB, inuseMB)
		})
	}
}
