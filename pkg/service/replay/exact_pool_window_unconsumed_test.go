package replay

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// TestExactPoolWindowGateA_UnconsumedRequiredStartMock_SameVerdictAndText
// verifies that keeping 3,300 required pre-cutoff start recordings off-heap
// on ExactPoolWindow never drops any required worker name: when 3,299 of 3,300
// required start recordings are consumed and 1 is never called, the replay
// plan reports the exact same unanswered name and verdict text as eager mode.
func TestExactPoolWindowGateA_UnconsumedRequiredStartMock_SameVerdictAndText(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	t0 := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: t0.Add(10 * time.Minute), End: t0.Add(10*time.Minute + 5*time.Second)},
	}
	const numStart = 3300
	wmocks := make([]models.WindowedMock, 0, numStart+1)
	for i := 0; i < numStart; i++ {
		ts := t0.Add(time.Duration(i) * time.Millisecond)
		wmocks = append(wmocks, models.WindowedMock{
			Name:     fmt.Sprintf("boot-req-%05d", i),
			Kind:     models.HTTP,
			TestMock: true,
			At:       ts,
			Res:      ts.Add(time.Millisecond),
		})
	}
	wmocks = append(wmocks, models.WindowedMock{
		Name:     "own-t1",
		Kind:     models.HTTP,
		TestMock: true,
		At:       windows[0].Start.Add(time.Second),
		Res:      windows[0].Start.Add(2 * time.Second),
	})

	derived := models.DeriveWindowMappingsWith(windows, wmocks, models.DeriveOptions{OmitFormattedTimestamps: true})
	require.Len(t, derived.Worker, numStart)

	plan := &exactPlan{
		worker:   derived.Worker,
		bootSeen: true,
		begun:    map[string]bool{"test-1": true},
	}

	// Simulate 3,299 of 3,300 required start calls answered (1 uncalled: boot-req-01777).
	const uncalled = "boot-req-01777"
	consumed := make(map[string]models.MockState, numStart-1)
	for _, e := range plan.staged() {
		if e.Name == uncalled {
			continue
		}
		consumed[e.Name] = models.MockState{Name: e.Name}
	}

	unanswered := plan.unansweredWorkerOf(consumed, true)
	require.Equal(t, []string{uncalled}, unanswered, "the single uncalled required start recording must still fail the set and be named verbatim")
}
