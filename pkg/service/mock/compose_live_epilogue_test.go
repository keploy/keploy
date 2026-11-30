package mock

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// A compose replay whose agent keploy holds up for the run's end
// (composeAgentLive, BeforeComposeStop) asks the live agent what it refused,
// as natively: the stopped agent's account does not exist until the project
// stops. Read from that account instead, the count was "lost", and a replay
// in which a process's calls reached the real dependency unmocked passed
// with a WARN (failed only under --strict).
func TestALiveComposeReplayReadsRefusalsFromTheLiveAgent(t *testing.T) {
	reader := &composeInstrWithOutcome{pidMapCounter: &pidMapCounter{after: models.PIDMapRefusals{Target: 2}}}
	m := &mockService{logger: zap.NewNop(), instrumentation: struct {
		Instrumentation
		*composeInstrWithOutcome
	}{nil, reader}, config: &config.Config{CommandType: string(utils.DockerCompose)}}
	base := m.pidMapBaseline(context.Background(), "replay")
	if !base.known {
		t.Fatalf("a compose replay's baseline is %+v, want read from the live agent", base)
	}

	m.composeAgentLive = true
	check := m.pidMapRefusedDuring(context.Background(), base, "replay")
	if reader.outcomeReads != 0 {
		t.Fatalf("a replay whose agent is live read the stopped agent's account %d time(s)", reader.outcomeReads)
	}
	if !check.known || check.unreadable != nil || check.refused.Target != 2 {
		t.Fatalf("check %+v, want the live agent's 2 refusals, known", check)
	}

	// Once the project has stopped, the stopped agent's account is read, as
	// before.
	m.composeAgentLive = false
	m.pidMapRefusedDuring(context.Background(), base, "replay")
	if reader.outcomeReads != 1 {
		t.Fatalf("a replay whose agent stopped read its account %d time(s), want once", reader.outcomeReads)
	}
}
