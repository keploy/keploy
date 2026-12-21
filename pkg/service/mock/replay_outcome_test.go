package mock

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// loadedMockDB serves n recorded mocks so a replay has something to verify.
// stubMockDB loads zero, which is exactly the empty-set case the "nothing
// verified" check must leave alone, so it cannot exercise loaded>0.
type loadedMockDB struct {
	stubMockDB
	n int
}

func (d loadedMockDB) GetFilteredMocks(context.Context, string, time.Time, time.Time, map[string]bool, map[string]bool) ([]*models.Mock, error) {
	out := make([]*models.Mock, d.n)
	for i := range out {
		out[i] = &models.Mock{Name: fmt.Sprintf("mock-%d", i)}
	}
	return out, nil
}

// A replay that served none of its recorded calls verified nothing, and must
// fail rather than report a false pass (gap H2) -- independently of --strict,
// which only catches recorded calls that were MISSED. The guard leaves the
// empty set (nothing to verify, already warned) and --on-miss record (which
// consumes nothing while extending the set) exiting 0.
func TestReplayFailsWhenNothingWasVerified(t *testing.T) {
	for _, tc := range []struct {
		name     string
		loaded   int
		consumed []models.MockState
		onMiss   models.MissPolicy
		strict   bool
		wantExit int
		wantLog  string
	}{
		{
			name:     "serving a recorded call is a real pass",
			loaded:   2,
			consumed: []models.MockState{{Name: "mock-0"}},
			onMiss:   models.MissFail,
			wantExit: 0,
		},
		{
			name:     "an empty set is only warned, not failed by this check",
			loaded:   0,
			consumed: nil,
			onMiss:   models.MissFail,
			wantExit: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			instr := newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrAppStopped})
			instr.consumedMocks = tc.consumed

			cfg := instrConfig(instr, utils.Native, "pytest -q")
			cfg.Path = t.TempDir()
			cfg.Mock.Strict = tc.strict
			cfg.Mock.OnMiss = string(tc.onMiss)

			utils.ErrCode = 0
			t.Cleanup(func() { utils.ErrCode = 0 })

			err := New(zap.New(core), instr, loadedMockDB{n: tc.loaded}, mapdb.New(zap.NewNop(), cfg.Path, ""), nil, nil, cfg).Replay(context.Background())
			if err != nil {
				t.Fatalf("Replay returned an unexpected error: %v", err)
			}
			if utils.ErrCode != tc.wantExit {
				t.Errorf("exit code %d, want %d", utils.ErrCode, tc.wantExit)
			}
			if tc.wantLog != "" {
				var printed []string
				for _, e := range logs.All() {
					printed = append(printed, e.Message)
				}
				if joined := strings.Join(printed, "\n"); !strings.Contains(joined, tc.wantLog) {
					t.Errorf("no log mentioning %q; got:\n%s", tc.wantLog, joined)
				}
			}
		})
	}
}

// cfOnlyMockDB is a set whose mocks are all connection failures, which this
// keploy reads but does not replay, and never sends to the agent.
type cfOnlyMockDB struct{ stubMockDB }

func (cfOnlyMockDB) GetFilteredMocks(context.Context, string, time.Time, time.Time, map[string]bool, map[string]bool) ([]*models.Mock, error) {
	return []*models.Mock{{Name: "mock-0", Kind: models.ConnectionFailure}, {Name: "mock-1", Kind: models.ConnectionFailure}}, nil
}

// A replay counts as loaded what the agent holds. A set whose mocks are all
// connection failures loads nothing, as it did when this keploy could not
// read the kind: it is warned about as empty, and is not failed as a replay
// that verified nothing.
func TestAReplayOfOnlyConnectionFailuresLoadsNothing(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	instr := newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrAppStopped})
	cfg := instrConfig(instr, utils.Native, "pytest -q")
	cfg.Path = t.TempDir()
	cfg.Mock.OnMiss = string(models.MissFail)
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })

	if err := New(zap.New(core), instr, cfOnlyMockDB{}, mapdb.New(zap.NewNop(), cfg.Path, ""), nil, nil, cfg).Replay(context.Background()); err != nil {
		t.Fatalf("Replay returned an unexpected error: %v", err)
	}
	if utils.ErrCode != 0 {
		t.Errorf("exit code %d, want 0: nothing was loaded, so nothing was left unverified", utils.ErrCode)
	}
	if logs.FilterMessageSnippet("the mock set is empty").Len() != 1 {
		t.Errorf("want the empty-set WARN, got %v", logs.All())
	}
	if logs.FilterMessageSnippet("verified nothing").Len() != 0 {
		t.Errorf("a set the agent holds nothing of is not a replay that verified nothing: %v", logs.All())
	}
	if !slices.Contains(instr.seq(), "store") {
		t.Fatalf("precondition: the set was stored on the agent, events %v", instr.seq())
	}
	instr.mu.Lock()
	defer instr.mu.Unlock()
	if len(instr.stored) != 0 {
		t.Errorf("the agent was sent %d connection failures; it is sent what is counted as loaded, none", len(instr.stored))
	}
}

// Each miss is told with the next step its matcher gave it, which knows what
// would fix it (a MySQL endpoint that moved names the port to list in
// mysqlPorts, and re-recording would not help it); only a miss that carries
// none is told to record the call. A connection whose client sent nothing is
// said to have made no call.
func TestReplayTellsEachMissItsOwnNextStep(t *testing.T) {
	const listPort = "if 172.17.0.1:3307 is MySQL, add 3307 to mysqlPorts in keploy.yml"
	misses := []models.UnmatchedCall{
		{Protocol: "MySQL", ActualSummary: "connection phase: server greeting", Destination: "172.17.0.1:3307",
			MatchPhase: models.MatchPhaseNoRequest, NextSteps: listPort},
		{Protocol: "HTTP", ActualSummary: "GET /a", Destination: "dep:80", MatchPhase: models.MatchPhaseBody,
			NextSteps: "Only values drifted (body.id)."},
		{Protocol: "Generic", ActualSummary: "bytes", Destination: "dep:9000"},
		// Record's full round: the learn step's reason, by its code and in
		// its words.
		{Protocol: "Mongo", ActualSummary: "find", Destination: "mongo:27017", MatchPhase: models.MatchPhaseBody,
			Reason: models.MissRequestChanged, NextSteps: "body.cmd.filter.appId carries a value keploy cannot follow yet."},
	}
	core, logs := observer.New(zapcore.DebugLevel)
	instr := newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrAppStopped})
	instr.consumedMocks = []models.MockState{{Name: "mock-0"}}
	instr.mockErrors = misses
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })

	cfg := instrConfig(instr, utils.Native, "pytest -q")
	cfg.Path = t.TempDir()
	if err := New(zap.New(core), instr, stubMockDB{}, mapdb.New(zap.NewNop(), cfg.Path, ""), nil, nil, cfg).Replay(context.Background()); err != nil {
		t.Fatalf("Replay returned an unexpected error: %v", err)
	}
	var told []map[string]any
	var messages []string
	for _, e := range logs.All() {
		if f := e.ContextMap(); f["destination"] != nil && f["next_step"] != nil {
			told = append(told, f)
			messages = append(messages, e.Message)
		}
	}
	if len(told) != len(misses) {
		t.Fatalf("%d misses were told, want %d: %v", len(told), len(misses), messages)
	}
	for i, want := range []string{listPort, "Only values drifted (body.id).", "record this call with --on-miss record, or re-record the set",
		"body.cmd.filter.appId carries a value keploy cannot follow yet."} {
		if got := told[i]["next_step"]; got != want {
			t.Errorf("miss %d (%v): next step %q, want %q", i, told[i]["destination"], got, want)
		}
	}
	for i, want := range []any{nil, nil, nil, models.MissRequestChanged} {
		if got := told[i]["reason"]; got != want {
			t.Errorf("miss %d (%v): reason %v, want %v", i, told[i]["destination"], got, want)
		}
	}
	if !strings.Contains(messages[0], "nothing sent") || strings.Contains(messages[0], "outgoing call") {
		t.Errorf("the connection that sent nothing is told as %q", messages[0])
	}
	if messages[1] != "no recorded mock matched an outgoing call" {
		t.Errorf("a call that missed is told as %q", messages[1])
	}
}
