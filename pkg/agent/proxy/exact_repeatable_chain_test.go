package proxy

import (
	"bufio"
	"context"
	"net"
	"slices"
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const (
	repChainByID   = "/v1/kv/tokens/_id/k1"
	repChainRead   = "/v1/kv/tokens/org/k1"
	repChainOther  = "/v1/items"
	repChainSeries = "token-touch/-/1"

	repAnsByID    = `{"id":"k1"}`
	repAnsV1      = `{"version":1}`
	repAnsV2      = `{"version":2}`
	repAnsV2Beta  = `{"version":2,"test":"beta"}`
	repAnsTouched = `{"version":2,"touched":true}`
	repAnsItems   = `[]`
)

var repTouchClocks = []models.DeclaredSource{
	{Rule: "token-last-used", Kind: models.DeclaredSourceClock, Field: "body.data.lastUsedAt", Clock: &models.ClockOffset{Min: -time.Second, Res: time.Second}},
	{Rule: "token-updated-at", Kind: models.DeclaredSourceClock, Field: "body.data.updatedAt", Clock: &models.ClockOffset{Min: -time.Second, Res: time.Second}},
}

func repTouchBody(cas int, at time.Time) string {
	return `{"data":{"id":"k1","lastUsedAt":` + strconv.FormatInt(at.Unix(), 10) +
		`,"updatedAt":"` + at.UTC().Format(time.RFC3339) + `"},"options":{"cas":` + strconv.Itoa(cas) + `}}`
}

func repChainPut(cas int) string {
	b := repTouchBody(cas, time.Now())
	return "PUT " + repChainRead + " HTTP/1.1\r\nHost: deps\r\nContent-Type: application/json\r\nContent-Length: " + strconv.Itoa(len(b)) + "\r\n\r\n" + b
}

func stageRepeatableChain(mm *MockManager, extra []*models.Mock, windows ...models.TestWindow) {
	write := workerProbe("c3", 3*time.Second, repChainRead, repAnsTouched)
	write.Spec.HTTPReq.Method = models.Method("PUT")
	write.Spec.HTTPReq.Header["Content-Type"] = "application/json"
	write.Spec.HTTPReq.Body = repTouchBody(1, write.Spec.ReqTimestampMock)
	mks := []*models.Mock{
		workerProbe("c1", time.Second, repChainByID, repAnsByID),
		workerProbe("c2", 2*time.Second, repChainRead, repAnsV1),
		write,
		workerProbe("alpha-read", 10*time.Second, repChainRead, repAnsV2),
		workerProbe("alpha-items", 11*time.Second, repChainOther, repAnsItems),
		workerProbe("beta-read", 20*time.Second, repChainRead, repAnsV2Beta),
	}
	mks = append(mks, extra...)
	mm.SetMocksWithWindow(nil, mks, models.BaseTime, time.Now())
	baseWindows := []models.TestWindow{
		{TestCase: "TestAlpha", Start: exactT0.Add(9 * time.Second), End: exactT0.Add(12 * time.Second)},
		{TestCase: "TestBeta", Start: exactT0.Add(19 * time.Second), End: exactT0.Add(22 * time.Second)},
		{TestCase: "TestGamma", Start: exactT0.Add(29 * time.Second), End: exactT0.Add(32 * time.Second)},
	}
	mm.SeedRecordedWindows(append(baseWindows, windows...))
	members := []string{"c1", "c2", "c3"}
	mm.ServeExactWorker(members)
	mm.SetPoolOnce(nil)
	mm.SetPoolChains([]string{repChainSeries})
	mm.SetPoolSeries(map[string][]string{repChainSeries: members})
	mm.SetPoolSources(map[string][]models.DeclaredSource{"c3": repTouchClocks})
	mm.SetPoolTimeForm(true)
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("TestAlpha", []*models.Mock{roundMock(mm, "alpha-read"), roundMock(mm, "alpha-items")})
}

func newRepeatableChain(t *testing.T, lg *zap.Logger) *MockManager {
	t.Helper()
	mm := NewMockManager(nil, nil, lg)
	t.Cleanup(mm.Close)
	stageRepeatableChain(mm, nil)
	return mm
}

// A repeatable chained series answers step1 -> step2 -> step3 on invocation #1,
// #2, and #3 across test windows, steering step2 ahead of each open test's own
// identical read while leaving each open test's own read intact.
func TestRepeatableChainAnswersAcrossMultipleInvocationsAndTests(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	mm := newRepeatableChain(t, zap.NewNop())
	c := dialParser(t, mm, zap.NewNop())

	// Invocation #1 inside TestAlpha (which also owns alpha-read = v2).
	inv1 := []string{
		c.send(chainGet(repChainByID)),
		c.send(chainGet(repChainRead)),
		c.send(repChainPut(1)),
		c.send(chainGet(repChainRead)),
	}
	if want := []string{repAnsByID, repAnsV1, repAnsTouched, repAnsV2}; !slices.Equal(inv1, want) {
		t.Fatalf("invocation 1 in TestAlpha got %v, want %v", inv1, want)
	}

	// Invocation #2 inside TestBeta (which also owns beta-read = v2 beta).
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("TestBeta", []*models.Mock{roundMock(mm, "beta-read")})
	inv2 := []string{
		c.send(chainGet(repChainByID)),
		c.send(chainGet(repChainRead)),
		c.send(repChainPut(1)),
		c.send(chainGet(repChainRead)),
	}
	if want := []string{repAnsByID, repAnsV1, repAnsTouched, repAnsV2Beta}; !slices.Equal(inv2, want) {
		t.Fatalf("invocation 2 in TestBeta got %v, want %v", inv2, want)
	}

	// Invocation #3 inside TestGamma (which owns no token read at all).
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("TestGamma", nil)
	inv3 := []string{
		c.send(chainGet(repChainByID)),
		c.send(chainGet(repChainRead)),
		c.send(repChainPut(1)),
	}
	if want := []string{repAnsByID, repAnsV1, repAnsTouched}; !slices.Equal(inv3, want) {
		t.Fatalf("invocation 3 in TestGamma got %v, want %v", inv3, want)
	}
	if got := mm.SeriesRepeats()[repChainSeries]; got == 0 {
		t.Fatalf("expected repeated invocations to be counted in SeriesRepeats, got %v", mm.SeriesRepeats())
	}
}

// Invocation #1 may straddle a test-end boundary (step1 inside TestAlpha, then
// TestAlpha ends and step2 -> step3 finish on the same connection in the gap
// between tests), and invocation #2 in TestBeta still succeeds cleanly. Moving
// into another open test (or restaging the set) ends the chain so it never
// steals ahead of that test's own recording.
func TestRepeatableChainStraddlingBoundaryThenRepeating(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	t.Run("straddle into gap then repeat in next test", func(t *testing.T) {
		mm := newRepeatableChain(t, zap.NewNop())
		c := dialParser(t, mm, zap.NewNop())

		// step1 inside TestAlpha (stored in inTests).
		if got := c.send(chainGet(repChainByID)); got != repAnsByID {
			t.Fatalf("step1 in TestAlpha = %q, want %q", got, repAnsByID)
		}
		// TestAlpha ends -> gap view (step2 & step3 run via consumeBetween).
		mm.ServeExactPool(models.PoolKeyNone, nil)
		gap := []string{c.send(chainGet(repChainRead)), c.send(repChainPut(1))}
		if want := []string{repAnsV1, repAnsTouched}; !slices.Equal(gap, want) {
			t.Fatalf("straddled step2/step3 in gap = %v, want %v", gap, want)
		}
		// Invocation #2 in TestBeta: step1 is already in inTests while step2/step3 are not.
		mm.ServeExactTest("TestBeta", []*models.Mock{roundMock(mm, "beta-read")})
		inv2 := []string{
			c.send(chainGet(repChainByID)),
			c.send(chainGet(repChainRead)),
			c.send(repChainPut(1)),
			c.send(chainGet(repChainRead)),
		}
		if want := []string{repAnsByID, repAnsV1, repAnsTouched, repAnsV2Beta}; !slices.Equal(inv2, want) {
			t.Fatalf("invocation 2 after straddle = %v, want %v", inv2, want)
		}
	})

	t.Run("moving into another open test ends the chain", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		lg := zap.New(core)
		mm := newRepeatableChain(t, lg)
		c := dialParser(t, mm, lg)

		if got := c.send(chainGet(repChainByID)); got != repAnsByID {
			t.Fatalf("step1 in TestAlpha = %q, want %q", got, repAnsByID)
		}
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("TestBeta", []*models.Mock{roundMock(mm, "beta-read")})
		if got := c.send(chainGet(repChainRead)); got != repAnsV2Beta {
			t.Fatalf("step2 after moving into TestBeta = %q, want TestBeta's own %q", got, repAnsV2Beta)
		}
		if len(logs.FilterMessageSnippet("a once series' chain ended").All()) == 0 {
			t.Fatal("expected chain-ended log when moving into another open test")
		}
	})

	t.Run("restaging into a gap ends the chain", func(t *testing.T) {
		mm := newRepeatableChain(t, zap.NewNop())
		c := dialParser(t, mm, zap.NewNop())

		if got := c.send(chainGet(repChainByID)); got != repAnsByID {
			t.Fatalf("step1 = %q, want %q", got, repAnsByID)
		}
		// Restage moves the epoch, then switch to gap view.
		stageRepeatableChain(mm, nil)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		if got := c.send(chainGet(repChainRead)); got != "a miss" {
			t.Fatalf("step2 after restaging into gap = %q, want a miss", got)
		}
	})
}

// Non-first members of a repeatable chain (step2, step3) are strictly hidden
// outside an active chain on the connection: direct calls without step1 (in a
// test with no own mock, in a test that owns its own mock, in a gap between
// tests, on a sibling connection, or after an unrelated intervening call) are
// refused and never steal step2 or step3.
func TestRepeatableChainForbidsOutOfChainFollowers(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	t.Run("direct step2 without step1 in test with no own mock is refused", func(t *testing.T) {
		mm := newRepeatableChain(t, zap.NewNop())
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("TestGamma", nil)
		c := dialParser(t, mm, zap.NewNop())
		if got := c.send(chainGet(repChainRead)); got != "a miss" {
			t.Fatalf("direct step2 without step1 = %q, want a miss", got)
		}
	})

	t.Run("direct step3 without step1 in test with no own mock is refused", func(t *testing.T) {
		mm := newRepeatableChain(t, zap.NewNop())
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("TestGamma", nil)
		c := dialParser(t, mm, zap.NewNop())
		if got := c.send(repChainPut(1)); got != "a miss" {
			t.Fatalf("direct step3 without step1 = %q, want a miss", got)
		}
	})

	t.Run("direct step2 without step1 in gap between tests is refused", func(t *testing.T) {
		mm := newRepeatableChain(t, zap.NewNop())
		mm.ServeExactPool(models.PoolKeyNone, nil)
		c := dialParser(t, mm, zap.NewNop())
		if got := c.send(chainGet(repChainRead)); got != "a miss" {
			t.Fatalf("direct step2 in gap without step1 = %q, want a miss", got)
		}
	})

	t.Run("test owning one GET gets its own mock once and misses on extra call", func(t *testing.T) {
		mm := newRepeatableChain(t, zap.NewNop())
		c := dialParser(t, mm, zap.NewNop())
		got := []string{c.send(chainGet(repChainRead)), c.send(chainGet(repChainRead))}
		if want := []string{repAnsV2, "a miss"}; !slices.Equal(got, want) {
			t.Fatalf("two direct GETs in TestAlpha = %v, want %v", got, want)
		}
	})

	t.Run("sibling connection cannot steal step2 while chain is active on first connection", func(t *testing.T) {
		mm := newRepeatableChain(t, zap.NewNop())
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("TestGamma", nil)
		a, b := dialParser(t, mm, zap.NewNop()), dialParser(t, mm, zap.NewNop())
		got := []string{
			a.send(chainGet(repChainByID)),
			b.send(chainGet(repChainRead)),
			a.send(chainGet(repChainRead)),
			a.send(repChainPut(1)),
		}
		if want := []string{repAnsByID, "a miss", repAnsV1, repAnsTouched}; !slices.Equal(got, want) {
			t.Fatalf("connections a, b, a, a = %v, want %v", got, want)
		}
	})

	t.Run("intervening unrelated call ends chain and hides step2", func(t *testing.T) {
		mm := newRepeatableChain(t, zap.NewNop())
		c := dialParser(t, mm, zap.NewNop())
		got := []string{
			c.send(chainGet(repChainByID)),
			c.send(chainGet(repChainOther)),
			c.send(chainGet(repChainRead)),
			c.send(chainGet(repChainRead)),
		}
		if want := []string{repAnsByID, repAnsItems, repAnsV2, "a miss"}; !slices.Equal(got, want) {
			t.Fatalf("intervening call sequence = %v, want %v", got, want)
		}
	})
}

// In full-round learn mode (opts.Learn = true), repeatable chains follow
// step1 -> step2 -> step3 on repeated invocations and strictly refuse direct
// step2/step3 calls without step1 on the connection.
func TestRepeatableChainFullRoundLearnMode(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	mm := newRepeatableChain(t, zap.NewNop())
	opts := models.OutgoingOptions{Learn: true}
	c := dialParserWith(t, mm, zap.NewNop(), opts)

	// Invocation #1 in TestAlpha.
	inv1 := []string{
		c.send(chainGet(repChainByID)),
		c.send(chainGet(repChainRead)),
		c.send(repChainPut(1)),
		c.send(chainGet(repChainRead)),
	}
	if want := []string{repAnsByID, repAnsV1, repAnsTouched, repAnsV2}; !slices.Equal(inv1, want) {
		t.Fatalf("learn invocation 1 = %v, want %v", inv1, want)
	}

	// Invocation #2 in TestBeta.
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("TestBeta", []*models.Mock{roundMock(mm, "beta-read")})
	inv2 := []string{
		c.send(chainGet(repChainByID)),
		c.send(chainGet(repChainRead)),
		c.send(repChainPut(1)),
		c.send(chainGet(repChainRead)),
	}
	if want := []string{repAnsByID, repAnsV1, repAnsTouched, repAnsV2Beta}; !slices.Equal(inv2, want) {
		t.Fatalf("learn invocation 2 = %v, want %v", inv2, want)
	}

	// Direct step2 and step3 without step1 in TestGamma are refused in learn mode too.
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("TestGamma", nil)
	direct2 := dialParserWith(t, mm, zap.NewNop(), opts)
	if got := direct2.send(chainGet(repChainRead)); got != "a miss" {
		t.Fatalf("learn direct step2 without step1 = %q, want a miss", got)
	}
	direct3 := dialParserWith(t, mm, zap.NewNop(), opts)
	if got := direct3.send(repChainPut(1)); got != "a miss" {
		t.Fatalf("learn direct step3 without step1 = %q, want a miss", got)
	}
}

// MockManager unit checks for SetPoolChains, OnceLink.Repeatable, againIn,
// clearing chains with nil, and DeclaredBackground.
func TestRepeatableChainMockManagerAndOnceLink(t *testing.T) {
	mm := newRepeatableChain(t, zap.NewNop())

	// Repeatable chain links carry Repeatable: true and chain order.
	for name, want := range map[string]integrations.OnceLink{
		"c1": {Series: repChainSeries, First: true, Next: "c2", Repeatable: true},
		"c2": {Series: repChainSeries, Next: "c3", Repeatable: true},
		"c3": {Series: repChainSeries, Repeatable: true},
	} {
		got, ok := mm.OnceLink(name)
		if !ok || got != want {
			t.Fatalf("OnceLink(%s) = (%+v, %v), want (%+v, true)", name, got, ok, want)
		}
	}

	// DeclaredBackground recognizes repeatable chain members (so clock rules apply).
	if !integrations.DeclaredBackground(mm, &models.Mock{Name: "c3"}) {
		t.Fatal("expected repeatable chain member to be DeclaredBackground")
	}

	// If a series is BOTH once and chained, Once wins: Repeatable is false and
	// againIn is false (single-spend).
	mm.SetPoolOnce([]string{repChainSeries})
	mm.SetPoolChains([]string{repChainSeries})
	mm.SetPoolSeries(map[string][]string{repChainSeries: {"c1", "c2", "c3"}})
	if l, ok := mm.OnceLink("c1"); !ok || l.Repeatable || !l.First || l.Next != "c2" {
		t.Fatalf("once+chain OnceLink(c1) = (%+v, %v), want Repeatable=false, First=true, Next=c2", l, ok)
	}
	st := &outsideState{}
	if mm.exact.poolSeries.Load().againIn(st, "c1") {
		t.Fatal("once+chain series must never repeat via againIn")
	}

	// SetPoolChains(nil) clears previous chains.
	mm.SetPoolOnce(nil)
	mm.SetPoolChains(nil)
	mm.SetPoolSeries(map[string][]string{repChainSeries: {"c1", "c2", "c3"}})
	if _, ok := mm.OnceLink("c1"); ok {
		t.Fatal("SetPoolChains(nil) kept previous chain links")
	}
	if mm.exact.poolSeries.Load().againIn(st, "c1") {
		t.Fatal("non-chain series non-last member must not repeat via againIn")
	}
}

func dialParserDB(t *testing.T, db integrations.MockMemDb, lg *zap.Logger, opts models.OutgoingOptions) *appConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), callDeadline)
	app, agentEnd := net.Pipe()
	c := &appConn{t: t, app: app, br: bufio.NewReader(app), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		_ = httpint.New(lg).MockOutgoing(ctx, agentEnd, &models.ConditionalDstCfg{}, db, opts)
		_ = agentEnd.Close()
	}()
	t.Cleanup(func() {
		c.close()
		cancel()
	})
	return c
}

// Repeatable chained series must work identically through *scopedMockDb (the
// per-connection wrapper handed to parsers on scoped worker connections):
// OnceLink forwarding, chain start & repeat, gap straddling across a test end,
// and hiding direct follower calls in both replay and learn modes.
func TestRepeatableChainThroughScopedMockDb(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	t.Run("chain start gap straddle and repeat through scopedMockDb", func(t *testing.T) {
		mm := newRepeatableChain(t, zap.NewNop())
		scoped := &scopedMockDb{MockMemDb: mm}

		wantLink := integrations.OnceLink{Series: repChainSeries, First: true, Next: "c2", Repeatable: true}
		if got, ok := integrations.OnceLinkOf(scoped, "c1"); !ok || got != wantLink {
			t.Fatalf("OnceLinkOf(scopedMockDb, c1) = (%+v, %v), want (%+v, true)", got, ok, wantLink)
		}

		c := dialParserDB(t, scoped, zap.NewNop(), models.OutgoingOptions{})
		if got := c.send(chainGet(repChainByID)); got != repAnsByID {
			t.Fatalf("scoped step1 in TestAlpha = %q, want %q", got, repAnsByID)
		}
		// End TestAlpha into gap view; step2 and step3 must finish across the gap.
		mm.ServeExactPool(models.PoolKeyNone, nil)
		gap := []string{c.send(chainGet(repChainRead)), c.send(repChainPut(1))}
		if want := []string{repAnsV1, repAnsTouched}; !slices.Equal(gap, want) {
			t.Fatalf("scoped straddled step2/step3 in gap = %v, want %v", gap, want)
		}

		// Invocation #2 in TestBeta through scopedMockDb.
		mm.ServeExactTest("TestBeta", []*models.Mock{roundMock(mm, "beta-read")})
		inv2 := []string{
			c.send(chainGet(repChainByID)),
			c.send(chainGet(repChainRead)),
			c.send(repChainPut(1)),
			c.send(chainGet(repChainRead)),
		}
		if want := []string{repAnsByID, repAnsV1, repAnsTouched, repAnsV2Beta}; !slices.Equal(inv2, want) {
			t.Fatalf("scoped invocation 2 in TestBeta = %v, want %v", inv2, want)
		}
	})

	t.Run("full-round learn mode hides direct followers through scopedMockDb", func(t *testing.T) {
		mm := newRepeatableChain(t, zap.NewNop())
		scoped := &scopedMockDb{MockMemDb: mm}
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("TestGamma", nil)

		opts := models.OutgoingOptions{Learn: true}
		c2 := dialParserDB(t, scoped, zap.NewNop(), opts)
		if got := c2.send(chainGet(repChainRead)); got != "a miss" {
			t.Fatalf("scoped learn direct step2 without step1 = %q, want a miss", got)
		}
		c3 := dialParserDB(t, scoped, zap.NewNop(), opts)
		if got := c3.send(repChainPut(1)); got != "a miss" {
			t.Fatalf("scoped learn direct step3 without step1 = %q, want a miss", got)
		}
		// Full chain through scopedMockDb in learn mode succeeds.
		cFull := dialParserDB(t, scoped, zap.NewNop(), opts)
		got := []string{
			cFull.send(chainGet(repChainByID)),
			cFull.send(chainGet(repChainRead)),
			cFull.send(repChainPut(1)),
		}
		if want := []string{repAnsByID, repAnsV1, repAnsTouched}; !slices.Equal(got, want) {
			t.Fatalf("scoped learn full chain = %v, want %v", got, want)
		}
	})
}

// heldScope.unhidden must filter non-first members of repeatable chains once
// HideRepeatableChainFollowers() is enabled so every read door
// (GetPerTestMocksInWindow, GetSessionMocks, and Background) excludes c2/c3
// while keeping the first member c1 visible.
func TestHeldScopeUnhiddenExcludesRepeatableChainFollowers(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	mm := newRepeatableChain(t, zap.NewNop())
	// Also enable background rules so Background(models.HTTP) is populated and
	// genuinely exercises heldScope.unhidden on Background as well as Session/PerTest.
	members := []string{"c1", "c2", "c3"}
	mm.ServeExactBackground(models.RecordedWithS12Routing, nil, members)
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("TestAlpha", []*models.Mock{roundMock(mm, "alpha-read"), roundMock(mm, "alpha-items")})

	namesOf := func(mks []*models.Mock) []string {
		out := make([]string, 0, len(mks))
		for _, mk := range mks {
			if mk != nil {
				out = append(out, mk.Name)
			}
		}
		return out
	}

	// Unhidden heldScope sees repeatable chain followers before hiding is enabled.
	rawDB, _ := mm.HoldToRound(mm.MarkCallRound())
	raw, ok := rawDB.(*heldScope)
	if !ok {
		t.Fatalf("HoldToRound returned %T, want *heldScope", rawDB)
	}
	rawPerTest, err := raw.GetPerTestMocksInWindow()
	if err != nil {
		t.Fatalf("raw GetPerTestMocksInWindow: %v", err)
	}
	rawSession, err := raw.GetSessionMocks()
	if err != nil {
		t.Fatalf("raw GetSessionMocks: %v", err)
	}
	rawBg := raw.Background(models.HTTP)
	if !slices.Contains(namesOf(rawSession), "c2") || !slices.Contains(namesOf(rawSession), "c3") {
		t.Fatalf("precondition: raw GetSessionMocks missing c2/c3: %v", namesOf(rawSession))
	}
	if !slices.Contains(namesOf(rawBg), "c2") || !slices.Contains(namesOf(rawBg), "c3") {
		t.Fatalf("precondition: raw Background missing c2/c3: %v", namesOf(rawBg))
	}
	_ = rawPerTest

	// After HideRepeatableChainFollowers(), all read doors must exclude c2 and c3
	// while preserving c1.
	integrations.HideRepeatableChainFollowers(raw)
	perTest, err := raw.GetPerTestMocksInWindow()
	if err != nil {
		t.Fatalf("hidden GetPerTestMocksInWindow: %v", err)
	}
	session, err := raw.GetSessionMocks()
	if err != nil {
		t.Fatalf("hidden GetSessionMocks: %v", err)
	}
	bg := raw.Background(models.HTTP)

	for label, got := range map[string][]string{
		"GetPerTestMocksInWindow": namesOf(perTest),
		"GetSessionMocks":         namesOf(session),
		"Background":              namesOf(bg),
	} {
		if slices.Contains(got, "c2") || slices.Contains(got, "c3") {
			t.Errorf("%s after HideRepeatableChainFollowers still exposed followers: %v", label, got)
		}
	}
	if !slices.Contains(namesOf(session), "c1") || !slices.Contains(namesOf(bg), "c1") {
		t.Fatalf("HideRepeatableChainFollowers hid first chain member c1; session=%v bg=%v", namesOf(session), namesOf(bg))
	}
}

func dialParserTracked(t *testing.T, db integrations.MockMemDb, lg *zap.Logger, opts models.OutgoingOptions, tr *learn.Tracker) *appConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), callDeadline)
	if tr != nil {
		ctx = learn.WithTracker(ctx, tr)
	}
	app, agentEnd := net.Pipe()
	c := &appConn{t: t, app: app, br: bufio.NewReader(app), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		_ = httpint.New(lg).MockOutgoing(ctx, agentEnd, &models.ConditionalDstCfg{}, db, opts)
		_ = agentEnd.Close()
	}()
	t.Cleanup(func() {
		c.close()
		cancel()
	})
	return c
}

// In full-round learn mode, chainNext must state the served live view of every
// follower it answers (via learn.Tracker.ServedMockLive) so later calls in the
// round read the follower's actual served view instead of treating it as an
// unstated serve that may hold any changed word.
func TestRepeatableChainFullRoundStatesFollowerViews(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	mm := newRepeatableChain(t, zap.NewNop())
	tr := learn.NewTracker()
	mm.SetServedObserver(tr.ServedMock)
	mm.SetServedInObserver(tr.ServedMockIn)
	tr.Begin()

	c := dialParserTracked(t, mm, zap.NewNop(), models.OutgoingOptions{Learn: true}, tr)

	// Invocation #1 in TestAlpha.
	inv1 := []string{
		c.send(chainGet(repChainByID)),
		c.send(chainGet(repChainRead)),
		c.send(repChainPut(1)),
	}
	if want := []string{repAnsByID, repAnsV1, repAnsTouched}; !slices.Equal(inv1, want) {
		t.Fatalf("learn invocation 1 = %v, want %v", inv1, want)
	}

	// Invocation #2 in TestBeta: repeated serves of c2 and c3 must remain stated.
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("TestBeta", []*models.Mock{roundMock(mm, "beta-read")})
	inv2 := []string{
		c.send(chainGet(repChainByID)),
		c.send(chainGet(repChainRead)),
		c.send(repChainPut(1)),
	}
	if want := []string{repAnsByID, repAnsV1, repAnsTouched}; !slices.Equal(inv2, want) {
		t.Fatalf("learn invocation 2 = %v, want %v", inv2, want)
	}

	order := tr.Placed().Order
	for _, name := range []string{"c2", "c3"} {
		m := roundMock(mm, name)
		first, last := order.Of(m)
		if first == 0 || last <= first {
			t.Fatalf("follower %s serve span = (%d,%d), want two recorded serves in order", name, first, last)
		}
		r := order.ServedView(m, learn.RawOf(m, true).ServedIn(first, last))
		if !r.Live() {
			t.Fatalf("follower %s view after chainNext in full round is unstated (Live=false, AsRecorded=%v); later calls would refuse changed words", name, r.AsRecorded())
		}
	}
}

// In full-round learn mode, chainNext only fires for repeatable chains: a
// single-use once: true chain must stay on the normal learn path and must not
// be intercepted by chainNext or emit chain-ended logs.
func TestOnceChainNotInterceptedByChainNextInFullRoundLearnMode(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	core, logs := observer.New(zap.InfoLevel)
	lg := zap.New(core)
	mm := NewMockManager(nil, nil, lg)
	t.Cleanup(mm.Close)

	mks := []*models.Mock{
		workerProbe("o1", time.Second, repChainByID, repAnsByID),
		workerProbe("o2", 2*time.Second, repChainRead, repAnsV1),
	}
	mm.SetMocksWithWindow(nil, mks, models.BaseTime, time.Now())
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "TestAlpha", Start: exactT0.Add(9 * time.Second), End: exactT0.Add(12 * time.Second)},
	})
	members := []string{"o1", "o2"}
	mm.ServeExactWorker(members)
	mm.SetPoolOnce([]string{repChainSeries})
	mm.SetPoolChains(nil)
	mm.SetPoolSeries(map[string][]string{repChainSeries: members})
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("TestAlpha", nil)

	c := dialParserWith(t, mm, lg, models.OutgoingOptions{Learn: true})
	got := []string{c.send(chainGet(repChainByID)), c.send(chainGet(repChainRead))}
	if want := []string{repAnsByID, repAnsV1}; !slices.Equal(got, want) {
		t.Fatalf("once chain in learn mode = %v, want %v", got, want)
	}
	if n := logs.FilterMessageSnippet("a once series' chain answered a call").Len(); n != 0 {
		t.Fatalf("once chain unexpectedly answered by chainNext in learn mode (%d log entries)", n)
	}
	if n := logs.FilterMessageSnippet("a once series' chain ended").Len(); n != 0 {
		t.Fatalf("once chain unexpectedly emitted chain-ended log in learn mode (%d log entries)", n)
	}
}

// In full-round learn mode, after learnMatchIn misses (for instance because a
// repeatable chain follower declares variables and is skipped by learn),
// HideRepeatableChainFollowers must still hide that follower from the variable
// fallback pass so direct out-of-chain calls cannot steal it.
func TestRepeatableChainFullRoundLearnModeHidesVariableFollowers(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	c1 := workerProbe("c1", time.Second, repChainByID, repAnsByID)
	c2 := workerProbe("c2", 2*time.Second, repChainRead, repAnsV1)
	c2.Spec.Variables = models.MockVariables{"tokenId": {Recorded: "k1", Bind: "url.path[4]"}}
	c3 := workerProbe("c3", 3*time.Second, repChainOther, repAnsItems)
	mm.SetMocksWithWindow(nil, []*models.Mock{c1, c2, c3}, models.BaseTime, time.Now())
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "TestGamma", Start: exactT0.Add(29 * time.Second), End: exactT0.Add(32 * time.Second)},
	})
	members := []string{"c1", "c2", "c3"}
	mm.ServeExactWorker(members)
	mm.SetPoolOnce(nil)
	mm.SetPoolChains([]string{repChainSeries})
	mm.SetPoolSeries(map[string][]string{repChainSeries: members})
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("TestGamma", nil)

	c := dialParserWith(t, mm, zap.NewNop(), models.OutgoingOptions{Learn: true})
	if got := c.send(chainGet(repChainRead)); got != "a miss" {
		t.Fatalf("learn direct variable follower without step1 = %q, want a miss", got)
	}
}

// heldScope.refuses must refuse direct consume/spend operations on a hidden
// repeatable chain follower, while preserving visibility and consumption when
// the open test's own held view explicitly owns that mock.
func TestHeldScopeRepeatableFollowerConsumeAndOwnerGuards(t *testing.T) {
	mm := newRepeatableChain(t, zap.NewNop())
	c2 := roundMock(mm, "c2")

	// When TestAlpha does not own c2, enabling HideRepeatableChainFollowers on
	// the call's heldScope must make RefusesAnswer return true and block every
	// consume/spend door.
	rawDB, _ := mm.HoldToRound(mm.MarkCallRound())
	hs, ok := rawDB.(*heldScope)
	if !ok {
		t.Fatalf("HoldToRound returned %T, want *heldScope", rawDB)
	}
	integrations.HideRepeatableChainFollowers(hs)
	if !hs.RefusesAnswer(c2) {
		t.Fatal("heldScope.RefusesAnswer(c2) = false after HideRepeatableChainFollowers, want true")
	}
	if hs.DeleteFilteredMock(*c2) {
		t.Fatal("DeleteFilteredMock(c2) succeeded on hidden follower")
	}
	if hs.DeleteUnFilteredMock(*c2) {
		t.Fatal("DeleteUnFilteredMock(c2) succeeded on hidden follower")
	}
	if hs.UpdateUnFilteredMock(c2, c2) {
		t.Fatal("UpdateUnFilteredMock(c2) succeeded on hidden follower")
	}
	if hs.MarkMockAsUsed(*c2) {
		t.Fatal("MarkMockAsUsed(c2) succeeded on hidden follower")
	}

	// When the held view itself owns c2, repeatableChainFollower must return
	// false so the test's own recording stays visible and consumable.
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("TestOwn", []*models.Mock{c2})
	ownDB, _ := mm.HoldToRound(mm.MarkCallRound())
	ownHS, ok := ownDB.(*heldScope)
	if !ok {
		t.Fatalf("HoldToRound(TestOwn) returned %T, want *heldScope", ownDB)
	}
	integrations.HideRepeatableChainFollowers(ownHS)
	if ownHS.RefusesAnswer(c2) {
		t.Fatal("heldScope.RefusesAnswer(c2) = true when TestOwn owns c2, want false")
	}
	perTest, err := ownHS.GetPerTestMocksInWindow()
	if err != nil {
		t.Fatalf("GetPerTestMocksInWindow(TestOwn): %v", err)
	}
	var sawC2 bool
	for _, mk := range perTest {
		if mk != nil && mk.Name == "c2" {
			sawC2 = true
		}
	}
	if !sawC2 {
		t.Fatal("HideRepeatableChainFollowers hid c2 even though heldIn owns it")
	}
}
