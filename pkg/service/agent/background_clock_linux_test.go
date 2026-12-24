//go:build linux

package agent

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// bgClockProxy is a wireProxy that takes the background check's clock
// (coreAgent.BackgroundClockSetter).
type bgClockProxy struct {
	*wireProxy
	set   int
	clock func(time.Time) (time.Time, bool)
}

func (p *bgClockProxy) SetBackgroundClock(f func(time.Time) (time.Time, bool)) {
	p.set++
	p.clock = f
}

// bgClockHook is the no-op hooks that tell the background check the app's
// clock, offset past the real one (BackgroundClockReader).
type bgClockHook struct {
	AgentHook
	offset time.Duration
}

func (h *bgClockHook) BackgroundAppClock(real time.Time) (time.Time, bool) {
	return real.Add(h.offset), true
}

// Once the mocks are stored with the proven switch off, the background check
// alone is handed the app's clock: the hooks' where they tell it, the real
// With ExactMatching on by default, the learn tracker tells a call's span
// using the app clock directly and the background check is never handed a
// separate background clock.
func TestStoredMocksHandTheBackgroundCheckTheAppsClockWithTheSwitchOff(t *testing.T) {
	prev := ActiveHooks
	t.Cleanup(func() { ActiveHooks = prev })
	at := time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)

	ActiveHooks = &AgentHook{}
	a, wp := wireAgent(t, models.MODE_TEST)
	p := &bgClockProxy{wireProxy: wp}
	a.Proxy = p
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	if p.set != 0 {
		t.Fatalf("with ExactMatching default, background check was handed a clock (%d times); want 0 (learn tracker reads appClock)", p.set)
	}
	if wp.appClock == nil {
		t.Fatal("this build's own hooks: appClock should be wired to the real clock")
	}
	if got, ok := wp.appClock(at); !ok || !got.Equal(at) {
		t.Fatalf("this build's own hooks: the clock read %v %v; want the real instant", got, ok)
	}

	ActiveHooks = &bgClockHook{offset: 7 * time.Second}
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	if p.set != 0 || wp.appClock == nil {
		t.Fatalf("bgClockHook (no AppClockReader): bg set %d, appClock %v; want 0 and real clock fallback", p.set, wp.appClock != nil)
	}
	if got, ok := wp.appClock(at); !ok || !got.Equal(at) {
		t.Fatalf("bgClockHook (no AppClockReader): the clock read %v %v; want real instant fallback", got, ok)
	}

	ActiveHooks = &otherHooks{}
	a3, wp3 := wireAgent(t, models.MODE_TEST)
	p3 := &bgClockProxy{wireProxy: wp3}
	a3.Proxy = p3
	a3.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	if p3.set != 0 || wp3.appClock != nil {
		t.Fatalf("hooks that tell neither: bg set %d, appClock %v; want 0 and nil", p3.set, wp3.appClock != nil)
	}
}
