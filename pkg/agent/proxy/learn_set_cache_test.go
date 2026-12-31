package proxy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestMockManager_LearnSetCache_Caller1Cancel199WaitersAndCloseDrops(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base, End: base.Add(10 * time.Second)},
		{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(40 * time.Second)},
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows(windows)
	mm.StageExactBackground(models.RecordedWithS12Routing)
	mm.ServeExactBackground(models.RecordedWithS12Routing, nil, nil)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	mm.ServeExactTest("test-1", nil)

	key := mocknoise.LearnSetCacheKey{Kind: models.GENERIC, Namespace: "aerospike"}
	entered := make(chan struct{})
	release := make(chan struct{})
	var loads atomic.Int64
	loader := func(ctx context.Context) ([]*models.Mock, bool, error) {
		loads.Add(1)
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		return []*models.Mock{
			{Name: "as-1", Kind: models.GENERIC},
			{Name: "as-2", Kind: models.GENERIC},
		}, true, nil
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	c1Err := make(chan error, 1)
	go func() {
		_, _, err := integrations.LoadLearnSetForKind(ctx1, mm, key, loader)
		c1Err <- err
	}()
	<-entered

	const waiters = 199
	var wg sync.WaitGroup
	errs := make([]error, waiters)
	snaps := make([]*mocknoise.LearnSetSnapshot, waiters)
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			s, ok, err := integrations.LoadLearnSetForKind(context.Background(), mm, key, loader)
			if err != nil {
				errs[idx] = err
				return
			}
			if !ok || s == nil || s.Len() != 2 {
				errs[idx] = fmt.Errorf("waiter %d got ok=%v snap=%v", idx, ok, s)
				return
			}
			snaps[idx] = s
		}(i)
	}

	time.Sleep(20 * time.Millisecond)
	// Cancel caller 1 AND trigger a real MockManager mid-set window slide while
	// the detached singleflight load is in flight.
	cancel1()
	if err := <-c1Err; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 expected context.Canceled, got %v", err)
	}
	mm.SetMocksWithWindow(nil, nil, base, base.Add(2*time.Hour))
	mm.ServeExactTest("test-2", nil)
	close(release)
	wg.Wait()

	if loads.Load() != 1 {
		t.Fatalf("expected 1 load across 200 callers, got %d", loads.Load())
	}
	for i := 0; i < waiters; i++ {
		if errs[i] != nil {
			t.Fatalf("waiter %d failed: %v", i, errs[i])
		}
		if snaps[i] != snaps[0] {
			t.Fatalf("waiter %d received distinct snapshot", i)
		}
	}

	// Subsequent calls across pauses and tests reuse the single cached snapshot.
	mm.ServeExactPoolWithTrailing("p2", nil, nil, nil)
	sAgain, ok, err := integrations.LoadLearnSetForKind(context.Background(), mm, key, loader)
	if err != nil || !ok || sAgain != snaps[0] || loads.Load() != 1 {
		t.Fatalf("expected warm hit on pause p2: ok=%v err=%v loads=%d", ok, err, loads.Load())
	}

	// MockManager.Close() must drop all cached LearnSetCache entries immediately.
	mm.Close()
	if st := integrations.InspectLearnSetCacheStats(mm); st.Entries != 0 || st.TotalMocks != 0 || st.TotalBytes != 0 {
		t.Fatalf("MockManager.Close() leaked LearnSetCache state: %+v", st)
	}
}

func TestMockManager_LearnSetCache_RealCtor_30k1KB_40x1MiB_AndTooLargeOneScan(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base, End: base.Add(10 * time.Second)},
		{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(40 * time.Second)},
	}

	newRealDiskMM := func(t *testing.T, mocks []*models.Mock) (*MockManager, *DiskMocks, *atomic.Int64) {
		t.Helper()
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		for _, m := range mocks {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add(%s): %v", m.Name, err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		var scans atomic.Int64
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows(windows)
		mm.SetRecordedAllRequestsOnly(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			scans.Add(1)
			return disk.RangeAllRequestsOnly(visit)
		})
		mm.StageExactBackground(models.RecordedWithS12Routing)
		mm.ServeExactBackground(models.RecordedWithS12Routing, nil, nil)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
		mm.ServeExactTest("test-1", nil)
		return mm, disk, &scans
	}

	t.Run("30000_recordings_1KB_response_learning_ON_1_scan_200_calls", func(t *testing.T) {
		const nMocks = 30_000
		resp1KB := strings.Repeat("r", 1024)
		mocks := make([]*models.Mock, nMocks)
		for i := 0; i < nMocks; i++ {
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("http-30k-%05d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{"operation": "POST /items"},
					HTTPReq: &models.HTTPReq{
						Method: "POST",
						URL:    "http://svc.local/items",
						Body:   fmt.Sprintf(`{"n":%d}`, i),
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Body:       resp1KB,
					},
					ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
				},
			}
		}

		mm, _, scans := newRealDiskMM(t, mocks)
		key := mocknoise.LearnSetCacheKey{Kind: models.HTTP}

		const totalCalls = 200
		const concurrentCalls = 100
		var wg sync.WaitGroup
		snaps := make([]*mocknoise.LearnSetSnapshot, concurrentCalls)
		errs := make([]error, concurrentCalls)
		for i := 0; i < concurrentCalls; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				s, ok, err := integrations.LoadLearnSetForKind(context.Background(), mm, key, integrations.RangeAllRecordedSetLoader(mm, models.HTTP, nil))
				if err != nil {
					errs[idx] = err
					return
				}
				if !ok || s == nil {
					errs[idx] = fmt.Errorf("call %d returned ok=%v snap=%v", idx, ok, s)
					return
				}
				snaps[idx] = s
			}(i)
		}
		wg.Wait()
		for i := 0; i < concurrentCalls; i++ {
			if errs[i] != nil {
				t.Fatalf("concurrent call %d failed: %v", i, errs[i])
			}
			if snaps[i] != snaps[0] {
				t.Fatalf("concurrent call %d got distinct snapshot", i)
			}
		}

		// Remaining 100 sequential calls across a mid-set window slide.
		mm.ServeExactTest("test-2", nil)
		for i := concurrentCalls; i < totalCalls; i++ {
			s, ok, err := integrations.LoadLearnSetForKind(context.Background(), mm, key, integrations.RangeAllRecordedSetLoader(mm, models.HTTP, nil))
			if err != nil || !ok || s != snaps[0] {
				t.Fatalf("sequential call %d failed: ok=%v same=%v err=%v", i, ok, s == snaps[0], err)
			}
		}

		if snaps[0].Len() != nMocks {
			t.Fatalf("expected %d mocks in cached snapshot, got %d", nMocks, snaps[0].Len())
		}
		if snaps[0].At(0).Spec.HTTPResp != nil || snaps[0].At(0).StoredSize() != 0 {
			t.Fatalf("snapshot retained response or StoredSize: resp=%v stored=%d",
				snaps[0].At(0).Spec.HTTPResp != nil, snaps[0].At(0).StoredSize())
		}
		if snaps[0].ByteSize() > mocknoise.DefaultLearnSetMaxBytesPerKey {
			t.Fatalf("30k*1KB snapshot exceeded 32 MiB cap: %d", snaps[0].ByteSize())
		}
		if scans.Load() != 1 {
			t.Fatalf("expected 1 disk scan across 200 calls, got %d", scans.Load())
		}
		if st := integrations.InspectLearnSetCacheStats(mm); st.Builds != 1 || st.Entries != 1 {
			t.Fatalf("unexpected cache stats: %+v", st)
		}
	})

	t.Run("40_recordings_1MiB_response_learning_ON_1_scan_200_calls", func(t *testing.T) {
		const nMocks = 40
		resp1MiB := strings.Repeat("R", 1<<20)
		mocks := make([]*models.Mock, nMocks)
		for i := 0; i < nMocks; i++ {
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("http-40x1m-%02d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{"operation": "GET /blob"},
					HTTPReq: &models.HTTPReq{
						Method: "GET",
						URL:    fmt.Sprintf("http://svc.local/blob/%d", i),
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Body:       resp1MiB,
					},
					ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
				},
			}
		}

		mm, disk, scans := newRealDiskMM(t, mocks)
		if disk.SpilledResponses() != nMocks {
			t.Fatalf("expected all %d 1MiB responses spilled on disk, got %d", nMocks, disk.SpilledResponses())
		}
		key := mocknoise.LearnSetCacheKey{Kind: models.HTTP}

		const callers = 200
		var wg sync.WaitGroup
		snaps := make([]*mocknoise.LearnSetSnapshot, callers)
		errs := make([]error, callers)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				s, ok, err := integrations.LoadLearnSetForKind(context.Background(), mm, key, integrations.RangeAllRecordedSetLoader(mm, models.HTTP, nil))
				if err != nil {
					errs[idx] = err
					return
				}
				if !ok || s == nil {
					errs[idx] = fmt.Errorf("call %d failed: snap=%v ok=%v", idx, s, ok)
					return
				}
				snaps[idx] = s
			}(i)
		}
		wg.Wait()
		for i := 0; i < callers; i++ {
			if errs[i] != nil {
				t.Fatalf("call %d failed: %v", i, errs[i])
			}
			if snaps[i] != snaps[0] {
				t.Fatalf("call %d received distinct snapshot", i)
			}
		}
		first := snaps[0]
		if first.Len() != nMocks {
			t.Fatalf("expected %d mocks, got %d", nMocks, first.Len())
		}
		if first.At(0).Spec.HTTPResp != nil || first.At(0).HasSpilledResponse() || first.At(0).StoredSize() != 0 {
			t.Fatalf("snapshot retained spilled response or StoredSize: resp=%v spilled=%v stored=%d",
				first.At(0).Spec.HTTPResp != nil, first.At(0).HasSpilledResponse(), first.At(0).StoredSize())
		}
		if first.ByteSize() >= 1<<20 {
			t.Fatalf("40x1MiB request-only snapshot ByteSize too large: %d", first.ByteSize())
		}
		if disk.DecodedAnswerBytes() != 0 {
			t.Fatalf("40x1MiB spilled responses were hydrated during learn load: %d bytes", disk.DecodedAnswerBytes())
		}
		if scans.Load() != 1 {
			t.Fatalf("expected 1 scan across 200 concurrent calls, got %d", scans.Load())
		}
		if st := integrations.InspectLearnSetCacheStats(mm); st.Builds != 1 || st.Entries != 1 {
			t.Fatalf("unexpected cache stats: %+v", st)
		}
	})

	t.Run("oversized_requests_over_32MiB_typed_ErrLearnSetTooLarge_1_scan_200_calls_and_early_stop", func(t *testing.T) {
		const nMocks = 50
		req1MiB := strings.Repeat("q", 1<<20)
		mocks := make([]*models.Mock, nMocks)
		for i := 0; i < nMocks; i++ {
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("http-bigreq-%02d", i),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "POST",
						URL:    "http://svc.local/upload",
						Body:   req1MiB,
					},
					ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
				},
			}
		}

		mm, disk, scans := newRealDiskMM(t, mocks)
		key := mocknoise.LearnSetCacheKey{Kind: models.HTTP}

		const callers = 200
		var wg sync.WaitGroup
		errs := make([]error, callers)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				s, ok, err := integrations.LoadLearnSetForKind(context.Background(), mm, key, integrations.RangeAllRecordedSetLoader(mm, models.HTTP, nil))
				if ok || s != nil {
					errs[idx] = fmt.Errorf("expected nil snap/ok=false, got snap=%v ok=%v", s, ok)
					return
				}
				errs[idx] = err
			}(i)
		}
		wg.Wait()
		for i := 0; i < callers; i++ {
			if !errors.Is(errs[i], mocknoise.ErrLearnSetTooLarge) {
				t.Fatalf("call %d: expected ErrLearnSetTooLarge, got %v", i, errs[i])
			}
		}
		if scans.Load() != 1 {
			t.Fatalf("expected 1 scan across 200 concurrent calls for >32MiB requests, got %d", scans.Load())
		}
		if loads := disk.DiskLoads(); loads > 35 {
			t.Fatalf("expected tight early stop (~32 mocks) before decoding all %d mocks, got diskLoads=%d", nMocks, loads)
		}
		if st := integrations.InspectLearnSetCacheStats(mm); st.Builds != 1 || st.TooLargeKeys != 1 || st.Entries != 0 {
			t.Fatalf("unexpected stats for oversized requests: %+v", st)
		}
	})
}
