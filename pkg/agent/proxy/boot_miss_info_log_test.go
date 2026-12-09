package proxy

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/internal/logleak"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestSendMockNotFoundError_BootMissLogsDetailAtInfo(t *testing.T) {
	t.Run("pre-first-test boot miss logs candidates and closest mock at INFO in default mode", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		core, logs := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)
		mm := NewMockManager(nil, nil, logger)
		defer mm.Close()
		p := &Proxy{logger: logger, mockManager: mm, errChannel: make(chan error, 8)}

		// Stage startup mocks for a test set (no test window opened yet).
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		p.cutMissesAtSetStart(context.Background())
		logs.TakeAll()

		report := &models.MockMismatchReport{
			Protocol:         "HTTP",
			Destination:      "192.0.2.10:80",
			ActualSummary:    "GET /v1/buckets/app-config-2",
			MatchPhase:       models.MatchPhaseSchema,
			CandidateCount:   4,
			ClosestMock:      "mock-12",
			DestinationScope: models.DestinationScopeInComparedSet,
			NextSteps:        "check recorded config mock",
		}
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, report), 0, 0, nil)

		infos := logs.FilterMessage("mock mismatch: no matching mock for outgoing call").FilterLevelExact(zapcore.InfoLevel).All()
		if len(infos) != 1 {
			t.Fatalf("boot miss expected 1 INFO mismatch line, got %d; all=%v", len(infos), logs.All())
		}
		fields := infos[0].ContextMap()
		if fields["phase"] != "boot" {
			t.Errorf("phase = %v, want %q", fields["phase"], "boot")
		}
		if fields["candidates"] != int64(4) {
			t.Errorf("candidates = %v (%T), want 4", fields["candidates"], fields["candidates"])
		}
		if fields["closest"] != "mock-12" {
			t.Errorf("closest = %v, want %q", fields["closest"], "mock-12")
		}
		if fields["match_phase"] != models.MatchPhaseSchema {
			t.Errorf("match_phase = %v, want %q", fields["match_phase"], models.MatchPhaseSchema)
		}
		if fields["destination_scope"] != models.DestinationScopeInComparedSet {
			t.Errorf("destination_scope = %v, want %q", fields["destination_scope"], models.DestinationScopeInComparedSet)
		}
		if fields["protocol"] != "HTTP" {
			t.Errorf("protocol = %v, want HTTP", fields["protocol"])
		}
		if fields["next_step"] != "check recorded config mock" {
			t.Errorf("next_step = %v, want %q", fields["next_step"], "check recorded config mock")
		}
		if warns := logs.FilterLevelExact(zapcore.WarnLevel).All(); len(warns) != 0 {
			t.Errorf("boot miss expected 0 Warn lines, got %d: %v", len(warns), warns)
		}
	})

	t.Run("boot miss still logs at INFO even when BeginTestErrorCapture was opened before boot", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		core, logs := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)
		mm := NewMockManager(nil, nil, logger)
		defer mm.Close()
		p := &Proxy{logger: logger, mockManager: mm, errChannel: make(chan error, 8)}

		p.BeginTestErrorCapture()
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		p.cutMissesAtSetStart(context.Background())
		logs.TakeAll()

		report := &models.MockMismatchReport{
			Protocol:         "HTTP",
			Destination:      "198.51.100.20",
			ActualSummary:    "POST /v1/config/bulk",
			MatchPhase:       models.MatchPhaseExhausted,
			CandidateCount:   0,
			DestinationScope: models.DestinationScopeNotInComparedSet,
		}
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, report), 0, 0, nil)

		infos := logs.FilterMessage("mock mismatch: no matching mock for outgoing call").FilterLevelExact(zapcore.InfoLevel).All()
		if len(infos) != 1 {
			t.Fatalf("boot miss with capture reader expected 1 INFO line, got %d; all=%v", len(infos), logs.All())
		}
		if infos[0].ContextMap()["phase"] != "boot" {
			t.Errorf("phase = %v, want boot", infos[0].ContextMap()["phase"])
		}
	})

	t.Run("post-first-test outside-window miss stays Debug", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		core, logs := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)
		mm := NewMockManager(nil, nil, logger)
		defer mm.Close()
		p := &Proxy{logger: logger, mockManager: mm, errChannel: make(chan error, 8)}

		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		p.cutMissesAtSetStart(context.Background())
		// Fire scope test 1 then close it so HasAnyTestOrScopeFired() is true and !inOpenWindow.
		mm.SetScopeMocks(nil, nil, true)
		mm.SetScopeMocks(nil, nil, false)
		logs.TakeAll()

		report := &models.MockMismatchReport{
			Protocol:       "HTTP",
			Destination:    "192.0.2.10:80",
			ActualSummary:  "GET /v1/health",
			MatchPhase:     models.MatchPhaseExhausted,
			CandidateCount: 2,
			ClosestMock:    "mock-10",
		}
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, report), 0, 0, nil)

		if infos := logs.FilterMessage("mock mismatch: no matching mock for outgoing call").FilterLevelExact(zapcore.InfoLevel).All(); len(infos) != 0 {
			t.Fatalf("post-test outside-window miss must NOT log at INFO, got %d: %v", len(infos), infos)
		}
		dbgs := logs.FilterMessage("mock mismatch: no matching mock for outgoing call").FilterLevelExact(zapcore.DebugLevel).All()
		if len(dbgs) != 1 {
			t.Fatalf("post-test outside-window miss expected 1 Debug line, got %d: %v", len(dbgs), logs.All())
		}
		if _, hasPhase := dbgs[0].ContextMap()["phase"]; hasPhase {
			t.Errorf("post-test miss must not set phase=boot, got %v", dbgs[0].ContextMap()["phase"])
		}
	})

	t.Run("earlier-epoch late miss during new set boot stays Debug", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		core, logs := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)
		mm := NewMockManager(nil, nil, logger)
		defer mm.Close()
		p := &Proxy{logger: logger, mockManager: mm, errChannel: make(chan error, 8)}

		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		oldEpoch := mm.StagingEpoch()
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		p.cutMissesAtSetStart(context.Background())
		logs.TakeAll()

		report := &models.MockMismatchReport{
			Protocol:       "HTTP",
			Destination:    "192.0.2.10:80",
			ActualSummary:  "GET /v1/late",
			MatchPhase:     models.MatchPhaseExhausted,
			CandidateCount: 1,
			Mark:           models.RoundMarkedSettled,
			MarkEpoch:      oldEpoch,
		}
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, report), 0, 0, nil)

		if infos := logs.FilterMessage("mock mismatch: no matching mock for outgoing call").FilterLevelExact(zapcore.InfoLevel).All(); len(infos) != 0 {
			t.Fatalf("earlier-epoch miss must NOT log as boot INFO, got %d: %v", len(infos), infos)
		}
	})

	t.Run("proven switch keeps boot miss at Debug", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		core, logs := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)
		mm := NewMockManager(nil, nil, logger)
		defer mm.Close()
		p := &Proxy{logger: logger, mockManager: mm, errChannel: make(chan error, 8)}

		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		p.cutMissesAtSetStart(context.Background())
		logs.TakeAll()

		report := &models.MockMismatchReport{
			Protocol:       "HTTP",
			Destination:    "192.0.2.10:80",
			ActualSummary:  "GET /v1/boot",
			MatchPhase:     models.MatchPhaseSchema,
			CandidateCount: 3,
			ClosestMock:    "mock-9",
		}
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, report), 0, 0, nil)

		if infos := logs.FilterMessage("mock mismatch: no matching mock for outgoing call").FilterLevelExact(zapcore.InfoLevel).All(); len(infos) != 0 {
			t.Fatalf("proven=1 boot miss must stay Debug, got %d INFO lines: %v", len(infos), infos)
		}
		if dbgs := logs.FilterMessage("mock mismatch: no matching mock for outgoing call").FilterLevelExact(zapcore.DebugLevel).All(); len(dbgs) != 1 {
			t.Fatalf("proven=1 boot miss expected 1 Debug line, got %d: %v", len(dbgs), logs.All())
		}
	})

	t.Run("boot miss INFO line leaks zero request payload literals", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		const s = logleak.Canary
		logger, logs := logleak.Observe()
		mm := NewMockManager(nil, nil, logger)
		defer mm.Close()
		p := &Proxy{logger: logger, mockManager: mm, errChannel: make(chan error, 8)}

		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		p.cutMissesAtSetStart(context.Background())
		logs.TakeAll()

		report := &models.MockMismatchReport{
			Protocol:       "HTTP",
			Destination:    "api.example.com",
			ActualSummary:  "GET /v1/secret/" + s + "?token=" + s,
			Diff:           "body.secret: " + s,
			ReceivedReq:    "Authorization: Bearer " + s,
			MatchPhase:     models.MatchPhaseSchema,
			CandidateCount: 2,
			ClosestMock:    "mock-1",
			NextSteps:      `declare it (pathPrefix: "/v1/secret/` + s + `")`,
		}
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, report), 0, 0, nil)

		infos := logs.FilterMessage("mock mismatch: no matching mock for outgoing call").FilterLevelExact(zapcore.InfoLevel).All()
		if len(infos) != 1 {
			t.Fatalf("expected 1 INFO boot miss line, got %d: %v", len(infos), logs.All())
		}
		logleak.Check(t, logs, s, "boot miss INFO line")
	})

	t.Run("25 identical boot retries emit 1 INFO line and 24 Debug lines; distinct call still emits INFO", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		core, logs := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)
		mm := NewMockManager(nil, nil, logger)
		defer mm.Close()
		p := &Proxy{logger: logger, mockManager: mm, errChannel: make(chan error, 8)}

		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		p.cutMissesAtSetStart(context.Background())
		logs.TakeAll()

		report := &models.MockMismatchReport{
			Protocol:         "HTTP",
			Destination:      "192.0.2.10:80",
			ActualSummary:    "GET /v1/config",
			CandidateCount:   2,
			ClosestMock:      "mock-12",
			MatchPhase:       models.MatchPhaseSchema,
			DestinationScope: models.DestinationScopeInComparedSet,
		}
		for i := 0; i < 25; i++ {
			p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, report), 0, 0, nil)
		}

		infos := logs.FilterMessage("mock mismatch: no matching mock for outgoing call").FilterLevelExact(zapcore.InfoLevel).All()
		dbgs := logs.FilterMessage("mock mismatch: no matching mock for outgoing call").FilterLevelExact(zapcore.DebugLevel).All()
		if len(infos) != 1 || len(dbgs) != 24 {
			t.Fatalf("25 identical boot retries: got infos=%d dbgs=%d, want 1 INFO + 24 Debug", len(infos), len(dbgs))
		}

		// Different call shape and different match phase to the SAME
		// (protocol, destination) stay at Debug (at most once per destination).
		reportSameDestOtherShape := &models.MockMismatchReport{
			Protocol:         "HTTP",
			Destination:      "192.0.2.10:80",
			ActualSummary:    "POST /v1/flags",
			CandidateCount:   1,
			MatchPhase:       models.MatchPhaseBody,
			DestinationScope: models.DestinationScopeNotInComparedSet,
		}
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, reportSameDestOtherShape), 0, 0, nil)
		infosSameDest := logs.FilterMessage("mock mismatch: no matching mock for outgoing call").FilterLevelExact(zapcore.InfoLevel).All()
		if len(infosSameDest) != 1 {
			t.Fatalf("same (protocol, destination) with different shape/phase should not emit extra INFO, got %d", len(infosSameDest))
		}

		// Subsequent test sets in the same run do not re-emit INFO for the same
		// (protocol, destination).
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
		p.cutMissesAtSetStart(context.Background())
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, report), 0, 0, nil)
		infosNextSet := logs.FilterMessage("mock mismatch: no matching mock for outgoing call").FilterLevelExact(zapcore.InfoLevel).All()
		if len(infosNextSet) != 1 {
			t.Fatalf("next test set for same (protocol, destination) should not emit extra INFO, got %d", len(infosNextSet))
		}

		// A distinct destination in the same run still emits 1 INFO line.
		report2 := &models.MockMismatchReport{
			Protocol:         "HTTP",
			Destination:      "198.51.100.20:80",
			ActualSummary:    "POST /v1/flags",
			CandidateCount:   0,
			MatchPhase:       models.MatchPhaseExhausted,
			DestinationScope: models.DestinationScopeNotInComparedSet,
		}
		p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(models.ErrNoMockMatched, report2), 0, 0, nil)
		infosAfter := logs.FilterMessage("mock mismatch: no matching mock for outgoing call").FilterLevelExact(zapcore.InfoLevel).All()
		if len(infosAfter) != 2 {
			t.Fatalf("distinct destination should log a second INFO line, got %d", len(infosAfter))
		}
	})
}
