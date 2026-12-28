package learn

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestKeepRecording_200ConcurrentSingleflightDecode verifies that 200
// concurrent callers requesting the same uncached recording through
// Tracker.KeepRecording coalesce into 1 decode call (both when the recording
// fits in the set budget and when it exceeds the budget), and that NewSet
// drops the previous set's cache cleanly.
func TestKeepRecording_200ConcurrentSingleflightDecode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget int64
	}{
		{name: "fits_budget", budget: 1 << 20},
		{name: "over_budget_still_coalesces_inflight", budget: 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := recordingBudget
			recordingBudget = tc.budget
			t.Cleanup(func() { recordingBudget = prev })

			tr := NewTracker()
			tr.NewSet()

			var decodeCalls atomic.Int64
			slowDecode := func() (*models.Mock, error) {
				decodeCalls.Add(1)
				time.Sleep(15 * time.Millisecond)
				return &models.Mock{
					Name: "rec-shared-1",
					Kind: models.HTTP,
					Spec: models.MockSpec{
						HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://api.local/x"},
					},
				}, nil
			}

			const callers = 200
			start := make(chan struct{})
			var wg sync.WaitGroup
			var errs atomic.Int64
			wg.Add(callers)
			for i := range callers {
				go func(id int) {
					defer wg.Done()
					<-start
					mk, err := tr.KeepRecording("1:0:4096", 512, slowDecode)
					if err != nil || mk == nil || mk.Name != "rec-shared-1" {
						errs.Add(1)
						return
					}
					// Mutate caller's shallow copy to verify no shared-pointer race.
					mk.TestModeInfo.ID = id + 1
				}(i)
			}
			close(start)
			wg.Wait()

			if errs.Load() != 0 {
				t.Fatalf("KeepRecording concurrent callers had %d errors", errs.Load())
			}
			if got := decodeCalls.Load(); got != 1 {
				t.Fatalf("200 concurrent KeepRecording callers invoked decode %d times, want 1", got)
			}

			// NewSet drops the revision cache -> next call decodes anew.
			tr.NewSet()
			if mk, err := tr.KeepRecording("1:0:4096", 512, slowDecode); err != nil || mk == nil {
				t.Fatalf("post-NewSet KeepRecording = (%v, %v)", mk, err)
			}
			if got := decodeCalls.Load(); got != 2 {
				t.Fatalf("post-NewSet KeepRecording decodeCalls = %d, want 2", got)
			}
		})
	}
}
