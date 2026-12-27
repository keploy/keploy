package proxy

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestStartHerdMiss_WithRealMockManager_LoadPhaseGiveBackAndNextSet(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)

	mStartup := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.Mongo,
		Name:    "m-start-1",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(1*time.Second + time.Millisecond),
			Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimeSession},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	mTest0 := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.Mongo,
		Name:    "m-t0-1",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(12 * time.Second),
			ResTimestampMock: base.Add(12*time.Second + time.Millisecond),
			Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
	}
	mm.SetMocksWithWindow([]*models.Mock{mTest0}, []*models.Mock{mStartup}, models.BaseTime, base.Add(time.Hour))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
	})
	mm.ServeExactPool(models.PoolKeyNone, []string{mStartup.Name})

	shape := "cmd=find|db=app|user=u1|coll=absent"
	var probes atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	const callers = 200
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			miss, err := integrations.RunStartHerdMiss(context.Background(), mm, integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (bool, error) {
				probes.Add(1)
				time.Sleep(10 * time.Millisecond)
				return false, nil
			})
			if err != nil {
				errs <- err
				return
			}
			if !miss {
				errs <- context.DeadlineExceeded
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("200-caller real MockManager miss failed: %v", err)
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("200 equal callers on real MockManager must probe ONCE, got %d", got)
	}

	// Phase move into test-0 -> must NOT reuse app-start miss.
	mm.ServeExactTest("test-0", []*models.Mock{mTest0})
	missInTest, err := integrations.RunStartHerdMiss(context.Background(), mm, integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (bool, error) {
		probes.Add(1)
		return false, nil
	})
	if err != nil || !missInTest || probes.Load() != 2 {
		t.Fatalf("test-0 phase must re-probe: miss=%v err=%v probes=%d", missInTest, err, probes.Load())
	}

	// Phase move to gap pause 1 -> must NOT reuse test-0 or app-start miss.
	mm.ServeExactPoolWithTrailing("p1", []string{mStartup.Name}, nil, nil)
	missInGap, err := integrations.RunStartHerdMiss(context.Background(), mm, integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (bool, error) {
		probes.Add(1)
		return false, nil
	})
	if err != nil || !missInGap || probes.Load() != 3 {
		t.Fatalf("pause-1 gap phase must re-probe: miss=%v err=%v probes=%d", missInGap, err, probes.Load())
	}

	// Load next set via SetMocksWithWindow -> WhenRestaged empties cache and next call sees new recording.
	mm.SetMocksWithWindow([]*models.Mock{mTest0}, []*models.Mock{mStartup}, models.BaseTime, base.Add(2*time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{mStartup.Name})
	missNextSet, err := integrations.RunStartHerdMiss(context.Background(), mm, integrations.StartHerdMissKey{Kind: models.Mongo, CallShape: shape}, func(context.Context) (bool, error) {
		probes.Add(1)
		return true, nil
	})
	if err != nil || missNextSet || probes.Load() != 4 {
		t.Fatalf("next set must empty cache and find newly loaded recording: miss=%v err=%v probes=%d", missNextSet, err, probes.Load())
	}
}
