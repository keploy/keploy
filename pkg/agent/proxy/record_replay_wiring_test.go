package proxy

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func TestRecordAndReplayMockManagerWiring(t *testing.T) {
	t.Run("fresh_agent_replay_set1_wires_tracker_without_proven_env", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		p := startedDrainProxy(t, 10)
		p.nsswitchData = []byte("preseeded-by-test")
		p.learnTracker = learn.NewTracker()
		p.serveClock = learn.NewServeClock()

		if err := p.Mock(context.Background(), models.OutgoingOptions{
			DisableMysqlAutoDetect: true,
			Mocking:                true,
			StartsTestSet:          true,
		}); err != nil {
			t.Fatalf("Proxy.Mock: %v", err)
		}
		mm := p.getMockManager()
		if mm == nil {
			t.Fatal("expected MockManager after Proxy.Mock")
		}
		t.Cleanup(func() { p.setMockManager(nil) })

		if got := mm.serveClock.Load(); got != nil {
			t.Fatalf("replay manager must clear serveClock when ExactMatching is active, got %p", got)
		}
		if mm.trackerSetAt.Load() == nil || mm.servedObserver.Load() == nil || mm.servedInObserver.Load() == nil || mm.openTestEpoch.Load() == nil {
			t.Fatalf("replay manager missing learnTracker observers: trackerSetAt=%v servedObserver=%v servedInObserver=%v openTestEpoch=%v",
				mm.trackerSetAt.Load() != nil, mm.servedObserver.Load() != nil, mm.servedInObserver.Load() != nil, mm.openTestEpoch.Load() != nil)
		}

		// Initial BaseTime staging followed by test-1 capture + ServeExactTest
		// must NOT see SetUnstaged on Set 1.
		m1 := exactMock("m1", 0, models.LifetimePerTest)
		mm.SetMocksWithWindow([]*models.Mock{m1}, nil, models.BaseTime, time.Now())
		p.BeginTestErrorCapture()
		mm.ServeExactTest("test-1", []*models.Mock{m1})

		call := mm.MarkCallRound()
		if !call.InTest() || call.Staging() || call.Test() != "test-1" {
			t.Fatalf("Set 1 MarkCallRound: InTest=%v Staging=%v Test=%q; want InTest=true Staging=false Test=test-1",
				call.InTest(), call.Staging(), call.Test())
		}
		snap, ok := mm.RoundSnapshot(integrations.RoundQuery{Tracker: p.learnTracker})
		if !ok || snap.SetUnstaged() {
			t.Fatalf("Set 1 RoundSnapshot: ok=%v SetUnstaged=%v phase=%v boundary=%q",
				ok, snap.SetUnstaged(), snap.Phase, snap.Boundary)
		}
	})

	t.Run("record_then_mock_reuse_wires_replay_and_record_stays_clean", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		p := startedDrainProxy(t, 10)
		p.nsswitchData = []byte("preseeded-by-test")
		p.learnTracker = learn.NewTracker()
		p.serveClock = learn.NewServeClock()

		// Record first: must wire serveClock only, zero learnTracker observers,
		// WantsIncoming=false, flights=nil.
		mc := make(chan *models.Mock, 8)
		if err := p.Record(context.Background(), mc, models.OutgoingOptions{DisableMysqlAutoDetect: true}); err != nil {
			t.Fatalf("Proxy.Record: %v", err)
		}
		recMM := p.getMockManager()
		if recMM == nil {
			t.Fatal("expected MockManager after Proxy.Record")
		}
		t.Cleanup(func() { p.setMockManager(nil) })

		if got := recMM.serveClock.Load(); got != p.serveClock {
			t.Fatalf("record manager serveClock=%p, want %p", got, p.serveClock)
		}
		if recMM.trackerSetAt.Load() != nil || recMM.servedObserver.Load() != nil || recMM.servedInObserver.Load() != nil || recMM.openTestEpoch.Load() != nil {
			t.Fatal("record manager must not have learnTracker observers wired")
		}
		if p.WantsIncoming() {
			t.Fatal("record mode WantsIncoming() must be false when KEPLOY_PROVEN is unset")
		}
		if f := p.flights(); f != nil {
			t.Fatalf("record mode flights() must be nil when KEPLOY_PROVEN is unset, got %p", f)
		}

		// Now switch the same agent to Proxy.Mock: reuses recMM and MUST wire
		// replay observers so Set 1 works cleanly.
		if err := p.Mock(context.Background(), models.OutgoingOptions{
			DisableMysqlAutoDetect: true,
			Mocking:                true,
			StartsTestSet:          true,
		}); err != nil {
			t.Fatalf("Proxy.Mock after Record: %v", err)
		}
		replayMM := p.getMockManager()
		if replayMM.serveClock.Load() != nil {
			t.Fatal("reused replay manager must clear serveClock")
		}
		if replayMM.trackerSetAt.Load() == nil || replayMM.servedObserver.Load() == nil || replayMM.servedInObserver.Load() == nil || replayMM.openTestEpoch.Load() == nil {
			t.Fatal("reused replay manager must have learnTracker observers wired")
		}
		m1 := exactMock("m1", 0, models.LifetimePerTest)
		replayMM.SetMocksWithWindow([]*models.Mock{m1}, nil, models.BaseTime, time.Now())
		p.BeginTestErrorCapture()
		replayMM.ServeExactTest("test-1", []*models.Mock{m1})
		call := replayMM.MarkCallRound()
		if !call.InTest() || call.Staging() {
			t.Fatalf("reused agent Set 1 MarkCallRound: InTest=%v Staging=%v; want InTest=true Staging=false",
				call.InTest(), call.Staging())
		}

		// Switch back to Record after a KEPLOY_PROVEN=1 TakeClientCases: Record
		// must clear caseBinds/tracker cases and drop replay observers.
		t.Setenv(provenswitch.Env, "1")
		p.learnTracker.Begin()
		p.TakeClientCases("test-1", []models.ClientCase{{
			Name: "post-1",
			Req:  models.HTTPReq{Method: "POST", URL: "http://api/x", Body: `{"id":"1"}`},
			Binds: []models.ClientCaseBind{{
				Name:     "id",
				Recorded: "1",
				Place:    "body.id",
			}},
		}})
		t.Setenv(provenswitch.Env, "")
		if err := p.Record(context.Background(), mc, models.OutgoingOptions{DisableMysqlAutoDetect: true}); err != nil {
			t.Fatalf("second Proxy.Record: %v", err)
		}
		recMM2 := p.getMockManager()
		if recMM2.serveClock.Load() != p.serveClock {
			t.Fatal("second Record must restore serveClock")
		}
		if recMM2.trackerSetAt.Load() != nil || recMM2.servedObserver.Load() != nil || recMM2.servedInObserver.Load() != nil {
			t.Fatal("second Record must not retain replay observers")
		}
		if p.WantsIncoming() || p.caseBinds.wants() || p.learnTracker.WantsIncoming() {
			t.Fatal("second Record must leave WantsIncoming, caseBinds, and learnTracker cleared")
		}
	})
}
