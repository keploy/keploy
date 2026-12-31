package proxy

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestMockManager_ShapeRefusalIndex_100ServeExactTestStarts_OneBuildAndDropOnClose(t *testing.T) {
	const numTests = 100
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	windows := make([]models.TestWindow, numTests)
	for i := 0; i < numTests; i++ {
		st := base.Add(time.Duration(i*30) * time.Second)
		windows[i] = models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", i+1),
			Start:    st,
			End:      st.Add(10 * time.Second),
		}
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows(windows)
	mm.StageExactBackground(models.RecordedWithS12Routing)
	mm.ServeExactBackground(models.RecordedWithS12Routing, nil, nil)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))

	recs := []*models.Mock{
		{Name: "m-1", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{"cust": "cust-1"}}},
		{Name: "m-2", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{"cust": "cust-2"}}},
	}
	var streamCalls atomic.Int64
	cfg := integrations.ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/mm-100-starts",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			streamCalls.Add(1)
			for _, m := range recs {
				if !visit(m) {
					return nil
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) integrations.ShapeRefusalRecordingFacts {
			return integrations.ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []integrations.ShapeRefusalKey{
					{Field: "body.customer_id", Value: m.Spec.Metadata["cust"], Who: true},
				},
			}
		},
	}

	integrations.ResetShapeRefusalStatsForTest()
	var firstIdx *integrations.ShapeRefusalIndex

	for i := 0; i < numTests; i++ {
		mm.ServeExactTest(fmt.Sprintf("test-%d", i+1), nil)
		resOpen := integrations.LoadOrBuildShapeRefusalIndex(context.Background(), mm, cfg)
		if resOpen.Err != nil || resOpen.Status != integrations.ShapeRefusalBuildComplete || resOpen.Index == nil {
			t.Fatalf("ServeExactTest(test-%d) failed: %+v", i+1, resOpen)
		}
		if firstIdx == nil {
			firstIdx = resOpen.Index
		} else if resOpen.Index != firstIdx {
			t.Fatalf("ServeExactTest(test-%d) rebuilt ShapeRefusalIndex; want 1 immutable index across 100 test starts", i+1)
		}

		mm.ServeExactPoolWithTrailing(fmt.Sprintf("p%d", i+1), nil, nil, nil)
		resPause := integrations.LoadOrBuildShapeRefusalIndex(context.Background(), mm, cfg)
		if resPause.Err != nil || resPause.Status != integrations.ShapeRefusalBuildComplete || resPause.Index != firstIdx {
			t.Fatalf("pause p%d rebuilt ShapeRefusalIndex; want cached immutable index", i+1)
		}
	}

	builds, hits := integrations.ShapeRefusalStatsForTest()
	if builds != 1 || streamCalls.Load() != 1 {
		t.Fatalf("real MockManager across 100 ServeExactTest starts built %d times (streamCalls=%d, hits=%d), want 1",
			builds, streamCalls.Load(), hits)
	}
	if hits < 2*numTests-1 {
		t.Fatalf("expected >=%d cache hits across 100 test starts + pauses, got %d", 2*numTests-1, hits)
	}

	// Closing MockManager must release the cached index immediately.
	mm.Close()
	if st := integrations.InspectShapeScanStoreStats(mm); st.Buckets != 0 || st.TotalBytes != 0 {
		t.Fatalf("MockManager.Close() must drop set-wide ShapeRefusalIndex memory, got %+v", st)
	}
}

func TestMockManager_ShapeRefusalIndex_MidBuildWindowSlideDropsOnClose(t *testing.T) {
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

	entered := make(chan struct{})
	release := make(chan struct{})
	var streamCalls atomic.Int64
	cfg := integrations.ShapeRefusalConfig{
		Kind:  models.HTTP,
		Shape: "POST:/mm-mid-build-slide",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			streamCalls.Add(1)
			close(entered)
			<-release
			visit(&models.Mock{Name: "m-1", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{"cust": "cust-1"}}})
			return nil
		},
		Extract: func(m *models.Mock) integrations.ShapeRefusalRecordingFacts {
			return integrations.ShapeRefusalRecordingFacts{
				Name: m.Name,
				Keys: []integrations.ShapeRefusalKey{
					{Field: "body.customer_id", Value: m.Spec.Metadata["cust"], Who: true},
				},
			}
		},
	}

	done := make(chan integrations.ShapeRefusalResult, 1)
	go func() {
		done <- integrations.LoadOrBuildShapeRefusalIndex(context.Background(), mm, cfg)
	}()

	<-entered
	// Trigger a real MockManager mid-set window slide (invokes letDerivedGo)
	// while the cold SetWide build is in-flight.
	mm.SetMocksWithWindow(nil, nil, base, base.Add(2*time.Hour))
	mm.ServeExactTest("test-2", nil)
	close(release)

	res := <-done
	if res.Err != nil || res.Status != integrations.ShapeRefusalBuildComplete || res.Index == nil {
		t.Fatalf("real MockManager mid-build slide build failed: %+v", res)
	}
	if streamCalls.Load() != 1 {
		t.Fatalf("expected 1 stream call, got %d", streamCalls.Load())
	}
	if st := integrations.InspectShapeScanStoreStats(mm); st.Buckets != 1 || st.TotalBytes == 0 {
		t.Fatalf("expected 1 cached SetWide bucket after real mid-build slide, got %+v", st)
	}

	// Without any further lookup, MockManager.Close() must drop the bucket immediately.
	mm.Close()
	if st := integrations.InspectShapeScanStoreStats(mm); st.Buckets != 0 || st.TotalBytes != 0 {
		t.Fatalf("MockManager.Close() leaked SetWide bucket after real mid-build slide: %+v", st)
	}
}
