package mock

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// partialConsumed is an agent whose read of the mocks it served came back
// cut short: the part it read, and the error.
type partialConsumed struct{ outcomeInstr }

func (p partialConsumed) GetConsumedMocks(context.Context) ([]models.MockState, error) {
	return p.consumed, errors.New("read cut short")
}

// The replay summary names each fault mock the agent served, in the order it
// first served them, as the application met it ("mock-12: upstream reset after
// 0 bytes, as recorded"); a mock with a whole answer, or a fault mock no call
// consumed, is not named. A read of what was served that came back cut short
// still names the faults it holds, and those the wait for the owed series read
// before it: each was served.
func TestTheReplaySummaryNamesEachFaultServed(t *testing.T) {
	fault := func(name string, f *models.Fault) *models.Mock {
		return &models.Mock{Name: name, Kind: models.HTTP, Spec: models.MockSpec{Fault: f}}
	}
	whole := fault("mock-1", nil)
	reset := fault("mock-12", &models.Fault{Kind: models.FaultReset})
	truncate := fault("mock-3", &models.Fault{Kind: models.FaultTruncate, BodyBytes: 10})
	unserved := fault("mock-5", &models.Fault{Kind: models.FaultTimeout})
	faults := faultMocks([]*models.Mock{whole, truncate, nil}, []*models.Mock{reset, unserved})
	consumed := []models.MockState{{Name: "mock-1", Timestamp: 1}, {Name: "mock-3", Timestamp: 3}, {Name: "mock-12", Timestamp: 2}}
	want := []string{
		"mock-12: upstream reset after 0 bytes, as recorded",
		"mock-3: upstream sent the head and 10 body bytes, then closed, as recorded",
	}
	// The wait for the owed series may have read some before the run's end
	// (m.consumed): those were served too, whatever the end's read gives.
	type read struct {
		inst Instrumentation
		wait []models.MockState
		// proven runs it under the switch, where the agent first finishes
		// its end of the run (settleRun).
		proven bool
	}
	var calls []string
	for name, c := range map[string]read{
		"the whole read":                          {inst: outcomeInstr{consumed: consumed}},
		"a read cut short":                        {inst: partialConsumed{outcomeInstr{consumed: consumed}}},
		"nothing was served":                      {inst: outcomeInstr{}},
		"the wait read one, the end the rest":     {inst: outcomeInstr{consumed: consumed[:2]}, wait: consumed[2:]},
		"the wait read one, the end cut short":    {inst: partialConsumed{outcomeInstr{consumed: consumed[:2]}}, wait: consumed[2:]},
		"the wait read one, the end read nothing": {inst: partialConsumed{outcomeInstr{}}, wait: consumed},
		// A fault both reads carry was served, and is named, once.
		"the wait and the end both read two": {inst: outcomeInstr{consumed: consumed}, wait: consumed[1:]},
		// The agent did not finish its end of the run: nothing more is
		// read, and what the wait read was still served.
		"the wait read all, the end did not finish": {inst: settleInstr{outcomeInstr: outcomeInstr{consumed: consumed}, calls: &calls, err: errors.New("agent gone")}, wait: consumed, proven: true},
	} {
		t.Run(name, func(t *testing.T) {
			if c.proven {
			}
			core, logs := observer.New(zap.InfoLevel)
			m := &mockService{config: &config.Config{}, logger: zap.New(core), instrumentation: c.inst}
			m.consumed.add(c.wait)
			m.reportOutcome(context.Background(), 4, replayDetail{set: "s", faults: faults}, func() bool { return false })
			var got []string
			for _, e := range logs.FilterMessage("served a mock's fault").All() {
				got = append(got, e.ContextMap()["fault"].(string))
			}
			exp := want
			if name == "nothing was served" {
				exp = nil
			}
			if !reflect.DeepEqual(got, exp) {
				t.Fatalf("named %q, want %q", got, exp)
			}
		})
	}
}

// The summary keeps only a set's fault mocks for the run, not every mock the
// set loaded: a set of many whole answers is not indexed a second time.
func TestTheSummaryKeepsOnlyTheSetsFaultMocks(t *testing.T) {
	reset := &models.Mock{Name: "mock-2", Kind: models.HTTP, Spec: models.MockSpec{Fault: &models.Fault{Kind: models.FaultReset}}}
	got := faultMocks([]*models.Mock{{Name: "mock-0", Kind: models.HTTP}, nil, reset}, []*models.Mock{{Name: "mock-1", Kind: models.HTTP}})
	if len(got) != 1 || got["mock-2"] != reset {
		t.Fatalf("kept %d mocks (%v), want only mock-2", len(got), got)
	}
}

// faultSetDB is a set of one whole answer and a fault mock in each pool.
type faultSetDB struct{ stubMockDB }

func (faultSetDB) GetFilteredMocks(context.Context, string, time.Time, time.Time, map[string]bool, map[string]bool) ([]*models.Mock, error) {
	return []*models.Mock{
		{Name: "mock-0", Kind: models.HTTP},
		{Name: "mock-1", Kind: models.HTTP, Spec: models.MockSpec{Fault: &models.Fault{Kind: models.FaultEOF}}},
	}, nil
}

func (faultSetDB) GetUnFilteredMocks(context.Context, string, time.Time, time.Time, map[string]bool, map[string]bool) ([]*models.Mock, error) {
	return []*models.Mock{{Name: "mock-2", Kind: models.HTTP, Spec: models.MockSpec{Fault: &models.Fault{Kind: models.FaultReset, AfterHead: true, BodyBytes: 4}}}}, nil
}

// keploy mock replay names the faults the agent served out of the set it
// loaded, from either pool.
func TestAReplayNamesTheFaultsItServedFromTheSetItLoaded(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	instr := newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrAppStopped})
	instr.consumedMocks = []models.MockState{{Name: "mock-0", Timestamp: 1}, {Name: "mock-1", Timestamp: 2}, {Name: "mock-2", Timestamp: 3}}
	cfg := instrConfig(instr, utils.Native, "pytest -q")
	cfg.Path = t.TempDir()
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })
	if err := New(zap.New(core), instr, faultSetDB{}, mapdb.New(zap.NewNop(), cfg.Path, ""), nil, nil, cfg).Replay(context.Background()); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var got []string
	for _, e := range logs.FilterMessage("served a mock's fault").All() {
		got = append(got, e.ContextMap()["fault"].(string))
	}
	want := []string{
		"mock-1: upstream closed with no answer, as recorded",
		"mock-2: upstream reset after the head and 4 body bytes, as recorded",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("named %q, want %q", got, want)
	}
}
