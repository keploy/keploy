package replay

import (
	"bytes"
	"context"
	"encoding/gob"
	"sync"
	"testing"
	"time"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	agentsvc "go.keploy.io/server/v3/pkg/service/agent"
)

// A streaming test's mismatch compares what it consumed with its own entry.
// The app's startup traffic it consumed (a boot consumer still catching up:
// a fetch the startup section lists, or one requested and answered before the
// set's first test) is no other test's, so it is no divergence of its
// mapping: a wrong answer stays FAILED. In proven mode, another test's mock
// also stays FAILED (never demoted to OBSOLETE).
func TestAStreamingTestsStartupConsumptionIsNoMismatch(t *testing.T) {
	kafka := func(name string, ms int) models.MockState {
		st := mongoAt(name, ms)
		st.Kind = models.KAFKA
		return st
	}
	for _, c := range []struct {
		name   string
		extra  models.MockState
		strict bool
		want   models.TestStatus
	}{
		{"a fetch the startup section lists", kafka("kafka-late", 600), false, models.TestStatusFailed},
		{"a fetch requested and answered before the first test", kafka("kafka-boot", 500), false, models.TestStatusFailed},
		{"another test's mock (default strictFailure=false)", kafka("own-1b", 1060), false, models.TestStatusObsolete},
		{"another test's mock with --strict-failure", kafka("own-1b", 1060), true, models.TestStatusFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newPartialRunHarness(t, 2, 0)
			h.replayer.config.Test.StrictFailure = c.strict
			pinWindows(h)
			h.streaming("test-2")
			h.mappings.exists = true
			h.mappings.onDisk = map[string][]models.MockEntry{"test-1": mongoEntries("own-1", "own-1b"), "test-2": mongoEntries("own-2")}
			h.mappings.onDiskStartup = []models.MockEntry{{Name: "kafka-late", Kind: string(models.KAFKA)}}
			h.replayer.hookImpl = prHooks{
				wrongBody: map[string]bool{"test-2": true},
				consumedFor: consumedByWindow(h, map[string][]models.MockState{
					"test-1": {mongoAt("own-1", 1050), mongoAt("own-1b", 1060)},
					"test-2": {mongoAt("own-2", 2050), c.extra},
				}),
			}
			h.run(t)
			if got := statusOf(t, h, "test-2"); got != c.want {
				t.Fatalf("streaming test-2 is %s; want %s", got, c.want)
			}
		})
	}
}

// managedAgent is the harness's agent with a real keploy agent behind it: the
// mocks it is stored and every filter call reach the agent, which stages them
// on a real mock manager. The startup tier is read after every call.
type managedAgent struct {
	*prInstr
	agent *agentsvc.Agent
	mm    *proxyPkg.MockManager

	mu      sync.Mutex
	startup map[time.Time][]string
}

// MockOutgoing starts the set's replay session, as the proxy's Mock does.
func (f *managedAgent) MockOutgoing(ctx context.Context, opts models.OutgoingOptions) error {
	f.mm.ResetForReplaySession()
	if opts.StartsTestSet {
		f.mm.ArmSetFence()
	}
	return f.prInstr.MockOutgoing(ctx, opts)
}

// StoreMocks streams the mocks to the agent as the replay's client does
// (StoreMocksStream), so the agent keeps the per-test ones in its on-disk
// store and loads each staging from it.
func (f *managedAgent) StoreMocks(ctx context.Context, filtered, unfiltered []*models.Mock) error {
	if err := f.prInstr.StoreMocks(ctx, filtered, unfiltered); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	for _, m := range append(append([]*models.Mock(nil), filtered...), unfiltered...) {
		whole, err := m.WithPayload(ctx)
		if err != nil {
			return err
		}
		if err := enc.Encode(whole); err != nil {
			return err
		}
	}
	return f.agent.StoreMocksStream(ctx, models.MockStreamHeader{FilteredCount: len(filtered), UnfilteredCount: len(unfiltered)}, gob.NewDecoder(&buf))
}

func (f *managedAgent) UpdateMockParams(ctx context.Context, params models.MockFilterParams) error {
	if err := f.prInstr.UpdateMockParams(ctx, params); err != nil {
		return err
	}
	if err := f.agent.UpdateMockParams(ctx, params); err != nil {
		return err
	}
	startup, err := f.mm.GetStartupMocks()
	if err != nil {
		return err
	}
	names := make([]string, 0, len(startup))
	for _, mk := range startup {
		names = append(names, mk.Name)
	}
	f.mu.Lock()
	f.startup[params.AfterTime] = names
	f.mu.Unlock()
	return nil
}

// managerProxy is the windowed part of the agent's proxy, on a real mock
// manager. The rest of coreAgent.Proxy is not there: a call to it panics, so
// a staging that reaches for it shows.
type managerProxy struct {
	coreAgent.Proxy
	mm *proxyPkg.MockManager
}

// SetAuxiliaryHook is the one other Proxy method agentsvc.New calls, when a
// hook is registered (coreAgent.ProxyHook): there is none to keep.
func (p *managerProxy) SetAuxiliaryHook(coreAgent.AuxiliaryProxyHook) {}

func (p *managerProxy) SetMocksWithWindow(_ context.Context, f, u []*models.Mock, start, end time.Time) error {
	p.mm.SetMocksWithWindow(f, u, start, end)
	return nil
}
func (p *managerProxy) SeedStartupCutoff(t time.Time)              { p.mm.SeedStartupCutoff(t) }
func (p *managerProxy) SeedRecordedWindows(ws []models.TestWindow) { p.mm.SeedRecordedWindows(ws) }
func (p *managerProxy) SeedBackgroundRecordings(recs []models.BackgroundRecording) {
	p.mm.SeedBackgroundRecordings(recs)
}
func (p *managerProxy) EdgeWindows() *models.WindowSchedule { return p.mm.EdgeWindows() }
func (p *managerProxy) FirstTestWindowStart() time.Time     { return p.mm.FirstTestWindowStart() }
func (p *managerProxy) GetPersistentConsumed() map[string]models.MockState {
	return p.mm.GetPersistentConsumed()
}
