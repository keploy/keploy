package replay

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestSubtractWait(t *testing.T) {
	tests := []struct {
		name    string
		elapsed time.Duration
		waited  time.Duration
		want    time.Duration
	}{
		{"no wait", 40 * time.Second, 0, 40 * time.Second},
		{"the user's delay is left out", 40*time.Second + 710*time.Millisecond, 20 * time.Second, 20*time.Second + 710*time.Millisecond},
		{"a wait as long as the run", 20 * time.Second, 20 * time.Second, 0},
		{"a wait longer than the run (a clock adjusted under it)", 20 * time.Second, 25 * time.Second, 0},
		{"a negative wait is no wait", 5 * time.Second, -time.Second, 5 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := subtractWait(tt.elapsed, tt.waited); got != tt.want {
				t.Fatalf("subtractWait(%v, %v) = %v, want %v", tt.elapsed, tt.waited, got, tt.want)
			}
		})
	}
}

// appReadyTimed is what counts the user's --delay wait, which the run's
// reported time leaves out: with a one-second delay floor it must count at
// least that second, and never more than the call it measured.
func TestAppReadyTimedCountsTheDelayWait(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	cfg := testCfg()
	cfg.Test.Delay = 1
	r := &Replayer{logger: zap.NewNop(), config: cfg}

	var waited time.Duration
	began := time.Now()
	ready, why := r.appReadyTimed(context.Background(), nil, "test-set-0", true, false, &waited)
	elapsed := time.Since(began)

	if !ready || why != "" {
		t.Fatalf("appReadyTimed = %v, %q, want ready with no reason", ready, why)
	}
	if waited < time.Second {
		t.Fatalf("waited = %v, want at least the 1s --delay", waited)
	}
	if waited > elapsed {
		t.Fatalf("waited = %v is more than the %v the call took", waited, elapsed)
	}
}
