package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func bgRealClock(real time.Time) (time.Time, bool) { return real, true }

// With the switch off a manager notes every serve to the serve clock it is
// handed, by either door (a mock taken by address or by value), but a
// protocol phase's (a DNS answer, a connection's handshake) and a nameless
// mock's: a later call's span starts at the latest serve noted before it.
func TestTheServeClockNotesEveryServeButAProtocolPhases(t *testing.T) {
	m := NewMockManager(nil, nil, zap.NewNop())
	m.observeServed(&models.Mock{Name: "before-the-clock", Kind: models.Mongo}, nil)
	c := &learn.ServeClock{}
	c.SetClock(bgRealClock)
	m.SetServeClock(c)
	if s, ok := c.SpanTo(time.Now()); ok {
		t.Fatalf("a serve made before the manager had the clock was noted: span from %v", s.From)
	}

	before := time.Now()
	m.observeServed(&models.Mock{Name: "poll", Kind: models.Mongo}, nil)
	mid := time.Now()
	m.observeServed(&models.Mock{Name: "lookup", Kind: models.DNS}, nil)
	m.observeServedCopy(models.Mock{Name: "lookup-2", Kind: models.DNS}, nil)
	m.observeServed(&models.Mock{Kind: models.Mongo}, nil)
	m.observeServedCopy(models.Mock{Kind: models.Mongo}, nil)
	s, ok := c.SpanTo(time.Now())
	if !ok || s.From.Before(before) || s.From.After(mid) {
		t.Fatalf("span from %v %v; want the data-plane serve's, between %v and %v (no protocol phase's, no nameless mock's)", s.From, ok, before, mid)
	}

	after := time.Now()
	m.observeServedCopy(models.Mock{Name: "poll-2", Kind: models.Mongo}, nil)
	if s, ok := c.SpanTo(time.Now()); !ok || s.From.Before(after) {
		t.Fatalf("a serve by value was not noted: span from %v %v; want at or after %v", s.From, ok, after)
	}
}
