//go:build linux

package agent

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type bgClockProxy struct {
	*wireProxy
	set   int
	clock func(time.Time) (time.Time, bool)
}

func (p *bgClockProxy) SetBackgroundClock(f func(time.Time) (time.Time, bool)) {
	p.set++
	p.clock = f
}

// Once mocks are stored in proven mode, the background check is handed no
// clock (the learn tracker tells the span) and the learn step reads the real
// clock.
func TestStoredMocksHandTheLearnStepTheRealClock(t *testing.T) {
	prev := ActiveHooks
	t.Cleanup(func() { ActiveHooks = prev })

	ActiveHooks = &AgentHook{}
	a, wp := wireAgent(t, models.MODE_TEST)
	p := &bgClockProxy{wireProxy: wp}
	a.Proxy = p
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	if p.set != 0 {
		t.Fatalf("the background check was handed a clock (%d times): the learn tracker tells the span", p.set)
	}
	if wp.appClock == nil {
		t.Fatal("the learn step was not handed the real clock")
	}
}
