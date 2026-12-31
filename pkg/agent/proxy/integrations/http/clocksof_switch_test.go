package http

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// TestClocksOfRespectsProvenSwitch verifies that clocksOf only obeys a
// mock's learned Clocks block when KEPLOY_PROVEN is explicitly enabled
// (provenswitch.On), matching the released version so a recording learned with the
// switch on is not rejected when replayed without the switch.
func TestClocksOfRespectsProvenSwitch(t *testing.T) {
	rec := recorded("mock-charge-0", "/charge",
		map[string]string{"Content-Type": "application/json"},
		`{"amount":100,"minute":"2026-12-28T01:00","time":"01:00:00"}`)
	rec.Spec.Clocks = map[string]models.ClockOffset{
		"body.minute": {Res: time.Minute, Zone: "app", Layout: "iso-minute"},
		"body.time":   {Res: time.Second, Zone: "app", Layout: "time-second"},
	}

	t.Run("switch_unset_returns_nil", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		if got := clocksOf(rec); got != nil {
			t.Fatalf("clocksOf with %s unset = %v, want nil", provenswitch.Env, got)
		}
	})

	t.Run("switch_zero_returns_nil", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		if got := clocksOf(rec); got != nil {
			t.Fatalf("clocksOf with %s=0 = %v, want nil", provenswitch.Env, got)
		}
	})

	t.Run("switch_on_returns_clocks", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		got := clocksOf(rec)
		if len(got) != 2 {
			t.Fatalf("clocksOf with %s=1 len=%d, want 2 (%v)", provenswitch.Env, len(got), got)
		}
	})
}
