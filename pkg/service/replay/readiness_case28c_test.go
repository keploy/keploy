package replay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type blockingMockErrorsInstr struct {
	*prInstr
	listenPort     uint16
	blockMockErr   bool
	mockErrCalls   atomic.Int32
	mockErrReturns []models.UnmatchedCall
}

func (b *blockingMockErrorsInstr) AppReadiness(_ context.Context, _ uint64) (models.AppReadiness, error) {
	return models.AppReadiness{
		ListenCount: 1,
		Listens:     []models.AppListen{{Port: b.listenPort, Addr: "0.0.0.0", Here: true, Live: true}},
	}, nil
}

func (b *blockingMockErrorsInstr) GetMockErrors(ctx context.Context) ([]models.UnmatchedCall, error) {
	b.mockErrCalls.Add(1)
	if b.blockMockErr {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return b.mockErrReturns, nil
}

// Case 28 Part c: when --health-url answers 200, appReady must not block on a
// settling GetMockErrors call inside onListened (which can stall for up to
// settleStallFor when a background proxy connection holds unread bytes).
func TestAppReady_HealthURL200DoesNotBlockOnGetMockErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	h := newPartialRunHarness(t, 1, 0)
	instr := &blockingMockErrorsInstr{
		prInstr:      h.instr,
		listenPort:   8081,
		blockMockErr: true,
	}
	r := &Replayer{
		logger:          zap.NewNop(),
		config:          &config.Config{Test: config.Test{HealthURL: srv.URL + "/readyz"}},
		instrumentation: instr,
		instrument:      true,
	}
	tcs := []*models.TestCase{{
		Kind:    models.HTTP,
		HTTPReq: models.HTTPReq{URL: "http://localhost:8081/api/v1/items"},
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	ready, why := r.appReady(ctx, tcs, "ts-case28c", true, false)
	if !ready || why != "" {
		t.Fatalf("appReady() = (%v, %q), want (true, \"\") without blocking on GetMockErrors", ready, why)
	}
	if got := instr.mockErrCalls.Load(); got != 0 {
		t.Fatalf("GetMockErrors called %d time(s) during healthy readiness wait, want 0", got)
	}
}

// Case 28 Part c: when --health-url never returns 2xx and falls back to port
// readiness, real boot misses stamped before the app opened its port are
// preserved in r.setCalls while post-listen BeforeSet probe misses are dropped.
func TestAppReady_HealthURLFallbackPreservesBootMissesAndDropsProbeMisses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	bootTime := time.Now().Add(-2 * time.Second)
	probeTime := time.Now().Add(5 * time.Second)

	h := newPartialRunHarness(t, 1, 0)
	instr := &blockingMockErrorsInstr{
		prInstr:    h.instr,
		listenPort: 8081,
		mockErrReturns: []models.UnmatchedCall{
			{Protocol: "MongoDB", ActualSummary: "real boot miss", Kind: models.MissOutsideTest, BeforeSet: true, At: bootTime},
			{Protocol: "HTTP", ActualSummary: "health probe miss", Kind: models.MissOutsideTest, BeforeSet: true, At: probeTime},
			{Protocol: "HTTP", ActualSummary: "in-test miss", Kind: models.MissInTest, BeforeSet: false, At: probeTime},
		},
	}
	r := &Replayer{
		logger: zap.NewNop(),
		config: &config.Config{Test: config.Test{
			HealthURL:         srv.URL + "/companies",
			HealthPollTimeout: 80 * time.Millisecond,
		}},
		instrumentation: instr,
		instrument:      true,
	}
	tcs := []*models.TestCase{{
		Kind:    models.HTTP,
		HTTPReq: models.HTTPReq{URL: "http://localhost:8081/api/v1/items"},
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ready, why := r.appReady(ctx, tcs, "ts-case28c-fb", true, false)
	if !ready || why != "" {
		t.Fatalf("appReady() = (%v, %q), want (true, \"\") via health fallback", ready, why)
	}
	if got := instr.mockErrCalls.Load(); got != 1 {
		t.Fatalf("GetMockErrors called %d time(s) on fallback, want 1", got)
	}
	kept := r.setCalls.failing()
	var summaries []string
	for _, c := range kept {
		summaries = append(summaries, c.ActualSummary)
	}
	joined := strings.Join(summaries, ",")
	if !strings.Contains(joined, "real boot miss") {
		t.Fatalf("expected real boot miss preserved in setCalls, got %v", summaries)
	}
	if strings.Contains(joined, "health probe miss") {
		t.Fatalf("expected post-listen BeforeSet health probe miss dropped, got %v", summaries)
	}
}

type composeReadinessInstr struct {
	*composeInstr
	markCalls atomic.Int32
	port      uint16
	listens   uint64
	restarts  uint64
}

func (c *composeReadinessInstr) MarkReadiness(_ context.Context) (models.AppReadiness, error) {
	c.markCalls.Add(1)
	c.order = append(c.order, "mark readiness")
	return models.AppReadiness{
		ListenCount: c.listens,
		Progress:    models.ReadyProgress{Restarts: c.restarts},
	}, nil
}

func (c *composeReadinessInstr) AppReadiness(_ context.Context, since uint64) (models.AppReadiness, error) {
	// Pass 1 has Seq 0 live; Pass 2 (after container restart) has Seq 0 closed
	// and Seq 1 live on the same container port.
	var all []models.AppListen
	if c.starts == 0 {
		all = []models.AppListen{
			{Port: c.port, Addr: "0.0.0.0", Here: true, Seq: 0, Live: true},
		}
	} else {
		all = []models.AppListen{
			{Port: c.port, Addr: "0.0.0.0", Here: true, Seq: 0, Live: false},
			{Port: c.port, Addr: "0.0.0.0", Here: true, Seq: 1, Live: true},
		}
	}
	var filtered []models.AppListen
	for _, l := range all {
		if l.Seq >= since {
			filtered = append(filtered, l)
		}
	}
	return models.AppReadiness{
		ListenCount: uint64(len(all)),
		Listens:     filtered,
		Progress:    models.ReadyProgress{Restarts: c.restarts},
	}, nil
}

// Case 28 Part c: restarting a compose app container for a later pass/set must
// call MarkReadiness before docker start so the new pass advances readySince
// past the prior pass's closed listens and restart count.
func TestComposeRestartCallsMarkReadinessBeforeStart(t *testing.T) {
	base := &composeInstr{}
	h := composeHarness(t, base)
	u, err := url.Parse(h.cases[0].HTTPReq.URL)
	if err != nil {
		t.Fatalf("parse test URL: %v", err)
	}
	p64, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil {
		t.Fatalf("parse test port: %v", err)
	}
	c := &composeReadinessInstr{
		composeInstr: base,
		port:         uint16(p64),
		listens:      1,
		restarts:     3,
	}
	h.replayer.instrumentation = c

	if status := h.runServing(t); status != models.TestSetStatusPassed {
		t.Fatalf("pass 1 status = %s, want PASSED", status)
	}
	base.order = nil
	if status := h.runServing(t); status != models.TestSetStatusPassed {
		t.Fatalf("pass 2 status = %s, want PASSED", status)
	}
	if got := c.markCalls.Load(); got != 1 {
		t.Fatalf("MarkReadiness calls on compose restart = %d, want 1", got)
	}
	if got := strings.Join(base.order, ","); got != "agent ready,mark readiness,start" {
		t.Fatalf("compose restart call order = %q, want %q", got, "agent ready,mark readiness,start")
	}
	if h.replayer.readySince == nil || h.replayer.readySince.listens != 1 || h.replayer.readySince.restarts != 3 {
		t.Fatalf("readySince after compose restart = %+v, want {listens:1 restarts:3}", h.replayer.readySince)
	}
	// Verify that with restarts0=3 (from MarkReadiness), 3 prior restarts across
	// sets do not zero out CPU progress or trip readyCrashLoopLimit (15s).
	p := provenReadiness{since: *h.replayer.readySince}
	st := models.AppReadiness{
		ListenCount: 1,
		Progress:    models.ReadyProgress{Restarts: 3},
		CPU:         500 * time.Millisecond,
		CPUKnown:    true,
	}
	if got := p.progressOf(st, p.since.restarts).cpu; got != 500*time.Millisecond {
		t.Fatalf("progressOf().cpu with restarts==restarts0 = %v, want 500ms", got)
	}
	if got := p.stallLimitFor(st, st.Progress.Restarts-p.since.restarts); got != readyStallLimit {
		t.Fatalf("stallLimitFor with restarts==restarts0 = %d, want readyStallLimit (%d)", got, readyStallLimit)
	}
}

// Case 28 Part c: a --health-url answering 2xx skips --delay (matching default
// waitForAppReady), while readiness without a --health-url keeps --delay.
func TestProvenReadiness_HealthURL2xxSkipsDelayAndWithoutHealthURLKeepsDelay(t *testing.T) {
	t.Run("health URL 2xx skips delay on cold start", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		cfg := testCfg()
		cfg.Test.Delay = 3
		cfg.Test.HealthURL = srv.URL + "/readyz"
		start := time.Now()
		p := provenReadiness{
			logger: zap.NewNop(),
			cfg:    cfg,
			agent:  &fakeAgent{answers: []models.AppReadiness{{Listens: []models.AppListen{{Port: 8081, Here: true, Live: true}}}}},
			host:   "localhost",
			port:   "8081",
			listen: 8081,
		}
		ready, why := p.wait(context.Background())
		took := time.Since(start)
		if !ready || why != "" {
			t.Fatalf("wait() = (%v, %q), want (true, \"\")", ready, why)
		}
		if took >= 2*time.Second {
			t.Fatalf("health URL 2xx waited %v despite --delay=3s; want --delay skipped", took)
		}
	})

	t.Run("without health URL keeps delay on cold start", func(t *testing.T) {
		cfg := testCfg()
		cfg.Test.Delay = 1
		start := time.Now()
		p := provenReadiness{
			logger: zap.NewNop(),
			cfg:    cfg,
			agent:  &fakeAgent{answers: []models.AppReadiness{{Listens: []models.AppListen{{Port: 8081, Here: true, Live: true}}}}},
			host:   "localhost",
			port:   "8081",
			listen: 8081,
		}
		ready, why := p.wait(context.Background())
		took := time.Since(start)
		if !ready || why != "" {
			t.Fatalf("wait() = (%v, %q), want (true, \"\")", ready, why)
		}
		if took < time.Second {
			t.Fatalf("without health URL waited only %v; want --delay (1s) preserved", took)
		}
	})
}

// Case 28 Part c (SR2 regression guard): real boot misses preserved by
// onHealthFallback during RunTestSet's readiness wait must survive into
// set-end judgment (r.setCalls.reset() must happen before appReady, not after).
func TestRunTestSet_HealthURLFallbackPreservesBootMissesThroughSetEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	h := newPartialRunHarness(t, 1, 0)
	u, err := url.Parse(h.cases[0].HTTPReq.URL)
	if err != nil {
		t.Fatalf("parse test URL: %v", err)
	}
	p64, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil {
		t.Fatalf("parse test port: %v", err)
	}
	bootTime := time.Now().Add(-2 * time.Second)
	probeTime := time.Now().Add(5 * time.Second)
	var drained atomic.Bool
	instr := &fallbackRunInstr{
		prInstr:    h.instr,
		listenPort: uint16(p64),
		onGetMockErrors: func() []models.UnmatchedCall {
			if drained.Swap(true) {
				return nil
			}
			return []models.UnmatchedCall{
				{Protocol: "MongoDB", ActualSummary: "real boot miss", Kind: models.MissOutsideTest, BeforeSet: true, At: bootTime},
				{Protocol: "HTTP", ActualSummary: "health probe miss", Kind: models.MissOutsideTest, BeforeSet: true, At: probeTime},
			}
		},
	}
	h.replayer.instrumentation = instr
	h.replayer.instrument = true
	h.replayer.config.Command = "true"
	h.replayer.config.Test.HealthURL = srv.URL + "/companies"
	h.replayer.config.Test.HealthPollTimeout = 80 * time.Millisecond

	_ = h.run(t)

	kept := h.replayer.setCalls.failing()
	var summaries []string
	for _, c := range kept {
		summaries = append(summaries, c.ActualSummary)
	}
	joined := strings.Join(summaries, ",")
	if !strings.Contains(joined, "real boot miss") {
		t.Fatalf("real boot miss lost across RunTestSet (setCalls=%v)", summaries)
	}
	if strings.Contains(joined, "health probe miss") {
		t.Fatalf("post-listen health probe miss leaked into setCalls (%v)", summaries)
	}
}

type fallbackRunInstr struct {
	*prInstr
	listenPort      uint16
	readCalls       atomic.Int32
	onGetMockErrors func() []models.UnmatchedCall
}

func (f *fallbackRunInstr) AppReadiness(_ context.Context, _ uint64) (models.AppReadiness, error) {
	// First call is markReadiness before app start (no listens yet);
	// subsequent calls report the newly started app listening on listenPort.
	if f.readCalls.Add(1) == 1 {
		return models.AppReadiness{}, nil
	}
	return models.AppReadiness{
		ListenCount: 1,
		Listens:     []models.AppListen{{Port: f.listenPort, Addr: "0.0.0.0", Here: true, Live: true}},
	}, nil
}

func (f *fallbackRunInstr) GetMockErrors(_ context.Context) ([]models.UnmatchedCall, error) {
	if f.onGetMockErrors != nil {
		return f.onGetMockErrors(), nil
	}
	return nil, nil
}
