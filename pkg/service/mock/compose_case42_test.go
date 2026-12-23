package mock

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// case42ComposeInstr models the docker compose lifecycle where the agent is a
// service inside the compose project:
//   - /health stays 503 until Run starts AND bootDelay has elapsed.
//   - PushRealDeps, GetOutgoing, MockOutgoing, StoreMocks, and
//     MakeAgentReadyForDockerCompose fail loudly if called before /health is up
//     or out of order.
//   - The app service stays parked in Run until MakeAgentReadyForDockerCompose
//     releases it, then records "app-call" and verifies mock.real + proxy mode
//     were already installed before the first call.
type case42ComposeInstr struct {
	Instrumentation

	health    *httptest.Server
	bootDelay time.Duration
	startedAt atomic.Int64 // unix nanos when Run started; 0 until Run runs

	runFailsImmediately bool
	runResult           models.AppError

	pushRealErr  error
	agentFailure error
	agentLogTail string
	outcome      *models.MockOutcome

	mu            sync.Mutex
	events        []string
	realPushes    int
	realList      []string
	proxyArmed    bool
	readyReleased bool
	readyCh       chan struct{}
	appSawModeOK  bool
}

func newCase42ComposeInstr(t *testing.T, bootDelay time.Duration) *case42ComposeInstr {
	t.Helper()
	f := &case42ComposeInstr{
		bootDelay: bootDelay,
		runResult: models.AppError{AppErrorType: models.ErrAppStopped},
		readyCh:   make(chan struct{}),
	}
	f.health = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !f.agentListening() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(f.health.Close)
	return f
}

func (f *case42ComposeInstr) agentListening() bool {
	if f.runFailsImmediately {
		return false
	}
	st := f.startedAt.Load()
	if st == 0 {
		return false
	}
	return time.Since(time.Unix(0, st)) >= f.bootDelay
}

func (f *case42ComposeInstr) record(ev string) {
	f.mu.Lock()
	f.events = append(f.events, ev)
	f.mu.Unlock()
}

func (f *case42ComposeInstr) seq() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *case42ComposeInstr) Setup(context.Context, string, models.SetupOptions) error { return nil }

func (f *case42ComposeInstr) Run(ctx context.Context, _ models.RunOptions) models.AppError {
	f.startedAt.Store(time.Now().UnixNano())
	f.record("run")
	if f.runFailsImmediately {
		return f.runResult
	}
	// Park app behind keploy-agent healthcheck until MakeAgentReadyForDockerCompose.
	select {
	case <-f.readyCh:
		f.mu.Lock()
		f.appSawModeOK = f.realPushes > 0 && f.proxyArmed && f.readyReleased
		f.events = append(f.events, "app-call")
		f.mu.Unlock()
		return f.runResult
	case <-ctx.Done():
		return models.AppError{AppErrorType: models.ErrCtxCanceled}
	}
}

func (f *case42ComposeInstr) PushRealDeps(_ context.Context, real []string) error {
	if !f.agentListening() {
		return errors.New("PushRealDeps called before compose agent became healthy")
	}
	f.mu.Lock()
	f.realPushes++
	f.realList = append([]string(nil), real...)
	f.events = append(f.events, "real")
	err := f.pushRealErr
	f.mu.Unlock()
	return err
}

func (f *case42ComposeInstr) RealRun(context.Context) (models.RealRun, error) {
	return models.RealRun{}, nil
}

func (f *case42ComposeInstr) GetOutgoing(context.Context, models.OutgoingOptions) (<-chan *models.Mock, error) {
	if !f.agentListening() {
		return nil, errors.New("GetOutgoing called before compose agent became healthy")
	}
	f.mu.Lock()
	f.proxyArmed = true
	f.events = append(f.events, "arm")
	f.mu.Unlock()
	out := make(chan *models.Mock)
	close(out)
	return out, nil
}

func (f *case42ComposeInstr) MockOutgoing(context.Context, models.OutgoingOptions) error {
	if !f.agentListening() {
		return errors.New("MockOutgoing called before compose agent became healthy")
	}
	f.mu.Lock()
	f.proxyArmed = true
	f.events = append(f.events, "arm")
	f.mu.Unlock()
	return nil
}

func (f *case42ComposeInstr) StoreMocks(context.Context, []*models.Mock, []*models.Mock) error {
	if !f.agentListening() {
		return errors.New("StoreMocks called before compose agent became healthy")
	}
	f.record("store")
	return nil
}

func (f *case42ComposeInstr) MakeAgentReadyForDockerCompose(context.Context) error {
	if !f.agentListening() {
		return errors.New("MakeAgentReadyForDockerCompose called before compose agent became healthy")
	}
	f.mu.Lock()
	f.readyReleased = true
	f.events = append(f.events, "ready")
	close(f.readyCh)
	f.mu.Unlock()
	return nil
}

func (f *case42ComposeInstr) PushProvenTable(context.Context, map[string][]string, map[string][]string, map[string][]string, map[string]string, map[string]string, []models.TestWindow, map[string][]models.GivenValue, map[string][]models.RepeatRead, map[string][]string, []string, map[string][]string, map[string][]models.DeclaredSource, []string, bool) error {
	return nil
}

func (f *case42ComposeInstr) PushTestBegins(context.Context, map[string]time.Time, map[string][]string, map[string]string, map[string][]models.ClientCase) error {
	return nil
}

func (f *case42ComposeInstr) ComposeAgentOutcome() (models.MockOutcome, error) {
	if f.outcome != nil {
		return *f.outcome, nil
	}
	return models.MockOutcome{Settled: true}, nil
}

func (f *case42ComposeInstr) ComposeAgentFailure() error {
	return f.agentFailure
}

func (f *case42ComposeInstr) ComposeEndAfterReady(int) error { return nil }

func (f *case42ComposeInstr) ComposeAgentLogTail(context.Context) string {
	return f.agentLogTail
}

func (f *case42ComposeInstr) NotifyGracefulShutdown(context.Context) error { return nil }

func case42Config(t *testing.T, instr *case42ComposeInstr, realDeps []string) *config.Config {
	t.Helper()
	cfg := &config.Config{}
	cfg.CommandType = string(utils.DockerCompose)
	cfg.Command = "docker compose up"
	cfg.Mock.Name = "c42-set"
	cfg.Mock.Real = realDeps
	cfg.Path = t.TempDir()
	cfg.Agent.AgentURI = instr.health.URL
	return cfg
}

func TestComposeRecordAndReplay_HandsOverMockRealAfterAgentReadyAndBeforeAppStarts(t *testing.T) {
	judgeReplaysForTest(t)
	restore := SetWholeRunMode(true)
	t.Cleanup(restore)

	for _, tc := range []struct {
		name string
		want []string
		run  func(Service, context.Context) error
	}{
		{
			name: "record",
			want: []string{"run", "real", "arm", "ready", "app-call"},
			run:  func(s Service, ctx context.Context) error { return s.Record(ctx) },
		},
		{
			name: "replay",
			want: []string{"run", "real", "arm", "store", "ready", "app-call"},
			run:  func(s Service, ctx context.Context) error { return s.Replay(ctx) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instr := newCase42ComposeInstr(t, 0)
			cfg := case42Config(t, instr, []string{"payments.internal:443"})
			svc := New(zap.NewNop(), instr, stubMockDB{}, mapdb.New(zap.NewNop(), cfg.Path, ""), nil, nil, cfg)

			if err := tc.run(svc, context.Background()); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if got := instr.seq(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%s event order = %v, want %v", tc.name, got, tc.want)
			}
			instr.mu.Lock()
			pushes, sawOK := instr.realPushes, instr.appSawModeOK
			instr.mu.Unlock()
			if pushes != 1 {
				t.Fatalf("%s PushRealDeps calls = %d, want 1 (no retry loop)", tc.name, pushes)
			}
			if !sawOK {
				t.Fatalf("%s app ran before mock.real + proxy mode were installed and released", tc.name)
			}
		})
	}
}

func TestComposeAgentSlowBoot_0s_2s_20s(t *testing.T) {
	judgeReplaysForTest(t)
	restore := SetWholeRunMode(true)
	t.Cleanup(restore)

	delays := []struct {
		name  string
		delay time.Duration
	}{
		{name: "0s", delay: 0},
		{name: "2s", delay: 2 * time.Second},
		{name: "20s", delay: 20 * time.Second},
	}
	for _, d := range delays {
		d := d
		t.Run("replay_"+d.name, func(t *testing.T) {
			instr := newCase42ComposeInstr(t, d.delay)
			cfg := case42Config(t, instr, []string{"auth.internal:443"})
			svc := New(zap.NewNop(), instr, stubMockDB{}, mapdb.New(zap.NewNop(), cfg.Path, ""), nil, nil, cfg)

			if err := svc.Replay(context.Background()); err != nil {
				t.Fatalf("replay with %s slow agent boot failed: %v", d.name, err)
			}
			want := []string{"run", "real", "arm", "store", "ready", "app-call"}
			if got := instr.seq(); !reflect.DeepEqual(got, want) {
				t.Fatalf("event order (%s) = %v, want %v", d.name, got, want)
			}
			instr.mu.Lock()
			pushes, sawOK := instr.realPushes, instr.appSawModeOK
			instr.mu.Unlock()
			if pushes != 1 {
				t.Fatalf("PushRealDeps calls (%s) = %d, want 1", d.name, pushes)
			}
			if !sawOK {
				t.Fatalf("app started before mock.real/proxy ready (%s)", d.name)
			}
		})
	}
}

func TestComposeUpFailsBeforeAgentReady_ReturnsErrorWithoutMockRealHandover(t *testing.T) {
	judgeReplaysForTest(t)
	restore := SetWholeRunMode(true)
	t.Cleanup(restore)

	for _, tc := range []struct {
		name string
		run  func(Service, context.Context) error
	}{
		{"record", func(s Service, ctx context.Context) error { return s.Record(ctx) }},
		{"replay", func(s Service, ctx context.Context) error { return s.Replay(ctx) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prevCode := utils.ErrCode
			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = prevCode })

			instr := newCase42ComposeInstr(t, 0)
			instr.runFailsImmediately = true
			instr.runResult = models.AppError{
				AppErrorType: models.ErrCommandError,
				ExitCode:     17,
				Err:          errors.New("compose up failed: port already allocated"),
			}
			cfg := case42Config(t, instr, []string{"payments.internal:443"})
			svc := New(zap.NewNop(), instr, stubMockDB{}, mapdb.New(zap.NewNop(), cfg.Path, ""), nil, nil, cfg)

			err := tc.run(svc, context.Background())
			if err == nil {
				t.Fatalf("%s: expected error when compose up fails, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), "compose") || !strings.Contains(err.Error(), "17") {
				t.Fatalf("%s: error %q should name compose and exit code 17", tc.name, err.Error())
			}
			instr.mu.Lock()
			pushes, released := instr.realPushes, instr.readyReleased
			instr.mu.Unlock()
			if pushes != 0 {
				t.Fatalf("%s: PushRealDeps called %d times on failed compose up, want 0", tc.name, pushes)
			}
			if released {
				t.Fatalf("%s: MakeAgentReadyForDockerCompose called on failed compose up", tc.name)
			}
			if utils.ErrCode != 17 {
				t.Fatalf("%s: utils.ErrCode = %d, want 17", tc.name, utils.ErrCode)
			}
		})
	}
}

func TestComposeMockRealHandoverFailure_NamesComposeAndAgentLastLines(t *testing.T) {
	judgeReplaysForTest(t)
	restore := SetWholeRunMode(true)
	t.Cleanup(restore)

	for _, tc := range []struct {
		name string
		run  func(Service, context.Context) error
	}{
		{"record", func(s Service, ctx context.Context) error { return s.Record(ctx) }},
		{"replay", func(s Service, ctx context.Context) error { return s.Replay(ctx) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instr := newCase42ComposeInstr(t, 0)
			instr.pushRealErr = errors.New("POST /agent/real: 500 internal error")
			instr.agentLogTail = "starting eBPF hooks | fatal: bpf ringbuf full"
			cfg := case42Config(t, instr, []string{"payments.internal:443"})
			svc := New(zap.NewNop(), instr, stubMockDB{}, mapdb.New(zap.NewNop(), cfg.Path, ""), nil, nil, cfg)

			err := tc.run(svc, context.Background())
			if err == nil {
				t.Fatalf("%s: expected error when mock.real hand-over fails, got nil", tc.name)
			}
			msg := err.Error()
			if !strings.Contains(msg, "docker compose") {
				t.Fatalf("%s: error %q must name docker compose", tc.name, msg)
			}
			if !strings.Contains(msg, "fatal: bpf ringbuf full") {
				t.Fatalf("%s: error %q must include agent last log lines", tc.name, msg)
			}
			instr.mu.Lock()
			released := instr.readyReleased
			instr.mu.Unlock()
			if released {
				t.Fatalf("%s: app must NOT be released when mock.real hand-over fails", tc.name)
			}
		})
	}
}

func TestComposeUnsettledOutcome_RejectsUnfinishedRun(t *testing.T) {
	judgeReplaysForTest(t)
	restore := SetWholeRunMode(true)
	t.Cleanup(restore)

	cases := []struct {
		name      string
		settleErr string
		wantSub   string
	}{
		{
			name:      "explicit_settle_error",
			settleErr: "unfrozen.json flush failed",
			wantSub:   "unfrozen.json flush failed",
		},
		{
			name:      "older_agent_missing_settled",
			settleErr: "",
			wantSub:   "older than this keploy",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			instr := newCase42ComposeInstr(t, 0)
			instr.outcome = &models.MockOutcome{
				Settled:     false,
				SettleError: tc.settleErr,
			}
			cfg := case42Config(t, instr, nil)
			svc := New(zap.NewNop(), instr, stubMockDB{}, mapdb.New(zap.NewNop(), cfg.Path, ""), nil, nil, cfg).(*mockService)
			counts := svc.reportOutcome(context.Background(), 0, replayDetail{set: cfg.Mock.Name}, func() bool { return false })
			if counts.settleErr == nil {
				t.Fatalf("expected non-nil settleErr for Settled=false outcome, got nil")
			}
			if !strings.Contains(counts.settleErr.Error(), tc.wantSub) {
				t.Fatalf("settleErr = %q, want substring %q", counts.settleErr.Error(), tc.wantSub)
			}
			if counts.consumed != -1 {
				t.Fatalf("consumed = %d, want -1 (unknown) when compose run is unsettled", counts.consumed)
			}
		})
	}
}
