package http

import (
	"context"
	"slices"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type chainLinkTestDb struct {
	*fullRoundTestDb
	links map[string]integrations.OnceLink
}

func (d *chainLinkTestDb) OnceLink(name string) (integrations.OnceLink, bool) {
	l, ok := d.links[name]
	return l, ok
}

// scopeOfEntries must exclude non-owned repeatable chain followers when
// hideFollower reports them, while preserving the chain's first member and
// any owned recording on the same path.
func TestScopeOfEntriesHidesRepeatableChainFollowers(t *testing.T) {
	c1 := learnRecorded("c1", 0, "GET", "/v1/kv/tokens/org/k1", "", nil, `{"v":1}`)
	c2 := learnRecorded("c2", 1, "GET", "/v1/kv/tokens/org/k1", "", nil, `{"v":2}`)
	own := learnRecorded("own-1", 2, "GET", "/v1/kv/tokens/org/k1", "", nil, `{"v":3}`)

	in := live("GET", "/v1/kv/tokens/org/k1", "", nil)
	lp := liveParts(context.Background(), in)
	n := learnNoise{}
	liveShape := n.shape(lp, sameDest)

	entries := []learnEntry{
		{m: c1, perTest: false, masked: "v1/kv/tokens/org/k1"},
		{m: c2, perTest: false, masked: "v1/kv/tokens/org/k1"},
		{m: own, perTest: true, masked: "v1/kv/tokens/org/k1"},
	}
	r := scopeReads{
		open:     true,
		answered: func(string) bool { return false },
		hideFollower: func(name string) bool {
			return name == "c2"
		},
	}

	sc := scopeOfEntries(r, entries, lp, liveShape, n)
	got := make([]string, 0, len(sc.mocks))
	for _, m := range sc.mocks {
		got = append(got, m.Name)
	}
	if slices.Contains(got, "c2") {
		t.Fatalf("scopeOfEntries kept hidden repeatable chain follower c2: %v", got)
	}
	if !slices.Contains(got, "c1") || !slices.Contains(got, "own-1") {
		t.Fatalf("scopeOfEntries dropped non-follower/owned entries: got %v, want c1 and own-1", got)
	}
}

// tryExactLearnMatch must fall back to readLearnPass/learnScopeIn whenever a
// non-owned repeatable chain follower is either the fast-path firstMatch or a
// member of poolGroup alongside a non-follower firstMatch.
func TestTryExactLearnMatchFallsBackOnRepeatableChainFollower(t *testing.T) {
	verifyOff(t)
	h := &HTTP{Logger: zap.NewNop()}
	opts := models.OutgoingOptions{Learn: true, LearnPool: true}
	n := learnNoise{}

	in := live("GET", "/v1/kv/tokens/org/k1", "", nil)
	lp := liveParts(context.Background(), in)
	liveShape := n.shape(lp, sameDest)

	t.Run("firstMatch is repeatable chain follower", func(t *testing.T) {
		c2 := learnRecorded("c2", 1, "GET", "/v1/kv/tokens/org/k1", "", nil, `{"v":1}`)
		base := newFullRoundTestDb("TestGamma", nil, nil, []*models.Mock{c2})
		db := &chainLinkTestDb{
			fullRoundTestDb: base,
			links: map[string]integrations.OnceLink{
				"c2": {Series: "touch/-/1:chain", Next: "c3", Repeatable: true},
			},
		}
		tr := learn.NewTracker()
		tr.Begin()
		ctx := learn.WithTracker(context.Background(), tr)

		res, err := h.tryExactLearnMatch(ctx, in, db, tr, lp, liveShape, n, opts, integrations.CallRound{}, false, &learnLoopState{})
		if err != nil {
			t.Fatalf("tryExactLearnMatch error: %v", err)
		}
		if res.step != fullRoundFallback {
			t.Fatalf("tryExactLearnMatch on follower firstMatch step = %v (out=%v), want fullRoundFallback", res.step, res.out)
		}
	})

	t.Run("poolGroup contains repeatable chain follower alongside non-follower firstMatch", func(t *testing.T) {
		p1 := learnRecorded("p1", 1, "GET", "/v1/kv/tokens/org/k1", "", nil, `{"v":1}`)
		p1.TestModeInfo.Consume = models.ConsumeCursorSaturate
		c2 := learnRecorded("c2", 2, "GET", "/v1/kv/tokens/org/k1", "", nil, `{"v":2}`)
		base := newFullRoundTestDb("TestGamma", nil, nil, []*models.Mock{p1, c2})
		db := &chainLinkTestDb{
			fullRoundTestDb: base,
			links: map[string]integrations.OnceLink{
				"c2": {Series: "touch/-/1:chain", Next: "c3", Repeatable: true},
			},
		}
		tr := learn.NewTracker()
		tr.Begin()
		ctx := learn.WithTracker(context.Background(), tr)

		res, err := h.tryExactLearnMatch(ctx, in, db, tr, lp, liveShape, n, opts, integrations.CallRound{}, false, &learnLoopState{})
		if err != nil {
			t.Fatalf("tryExactLearnMatch error: %v", err)
		}
		if res.step != fullRoundFallback {
			t.Fatalf("tryExactLearnMatch on poolGroup containing follower step = %v (out=%v), want fullRoundFallback", res.step, res.out)
		}
	})
}
