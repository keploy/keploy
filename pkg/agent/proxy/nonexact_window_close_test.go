package proxy

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func TestMockManagerCloseActiveTestWindowEmptiesPerTestKeepsSessionAndStartup(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	base := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	bootMock := &models.Mock{
		Kind:         models.Mongo,
		Name:         "mock-boot",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(-10 * time.Second),
			ResTimestampMock: base.Add(-9 * time.Second),
		},
	}
	perTestMock := &models.Mock{
		Kind:         models.Mongo,
		Name:         "mock-per-test",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(2 * time.Second),
		},
	}
	sessionMock := &models.Mock{
		Kind:         models.Mongo,
		Name:         "mock-session",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config"},
			ReqTimestampMock: base.Add(-5 * time.Second),
			ResTimestampMock: base.Add(-4 * time.Second),
		},
	}

	// Stage initial set, then open test-1's window.
	mm.SeedStartupCutoff(base)
	mm.SetMocksWithWindow([]*models.Mock{bootMock, perTestMock}, []*models.Mock{sessionMock}, models.BaseTime, base.Add(30*time.Second))
	mm.SetMocksWithWindow([]*models.Mock{bootMock, perTestMock}, []*models.Mock{sessionMock}, base, base.Add(5*time.Second))

	if !mm.IsTestWindowActive() {
		t.Fatal("expected test window to be active before CloseActiveTestWindow")
	}
	if !mm.HasFirstTestFired() {
		t.Fatal("expected HasFirstTestFired to be true")
	}
	filteredBefore, err := mm.GetFilteredMocks()
	if err != nil || len(filteredBefore) == 0 {
		t.Fatalf("filteredBefore = %d (err %v); want mock-per-test present", len(filteredBefore), err)
	}
	revBefore := mm.RevisionByKind(models.Mongo)
	ch := mm.WindowChanged()

	mm.CloseActiveTestWindow()

	select {
	case <-ch:
	default:
		t.Fatal("WindowChanged was not signaled on CloseActiveTestWindow")
	}
	if mm.IsTestWindowActive() {
		t.Fatal("expected IsTestWindowActive to be false after CloseActiveTestWindow")
	}
	if !mm.HasFirstTestFired() {
		t.Fatal("HasFirstTestFired must stay true after CloseActiveTestWindow")
	}
	if !mm.CanRetainUnfiltered() {
		t.Fatal("CanRetainUnfiltered must stay true after CloseActiveTestWindow")
	}
	if revAfter := mm.RevisionByKind(models.Mongo); revAfter == revBefore {
		t.Fatalf("Mongo kind revision did not bump (%d == %d); parser caches would stay stale", revAfter, revBefore)
	}
	filteredAfter, err := mm.GetFilteredMocks()
	if err != nil {
		t.Fatalf("GetFilteredMocks: %v", err)
	}
	if len(filteredAfter) != 0 {
		t.Fatalf("filteredAfter = %d mocks; want 0 after CloseActiveTestWindow", len(filteredAfter))
	}
	unfilteredAfter, err := mm.GetUnFilteredMocks()
	if err != nil || len(unfilteredAfter) == 0 {
		t.Fatalf("unfilteredAfter = %d (err %v); session pool must stay intact", len(unfilteredAfter), err)
	}
	startupAfter, err := mm.GetStartupMocks()
	if err != nil || len(startupAfter) == 0 {
		t.Fatalf("startupAfter = %d (err %v); startup pool must stay intact", len(startupAfter), err)
	}
}

func TestProxyNonExactGapMissAfterWindowCloseMarkedBetweenNotBlamedOnNextTest(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	p := &Proxy{logger: zap.NewNop(), errChannel: make(chan error, 16)}

	p.BeginTestErrorCapture()
	p.CloseActiveTestWindow("test-1")
	if got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-1")); err != nil || len(got) != 0 {
		t.Fatalf("test-1 read = %+v (err %v); want empty", got, err)
	}

	// Post-response tail arrives in the gap after test-1 closed its window
	// (in non-exact mode MissKind is empty).
	p.pendingMockErrors.addBounded(kindedMiss("insert on eventsV2", ""), maxPendingMockErrors)

	// test-2 opens and has its own miss, plus a late miss marked in test-1.
	p.ContinueTestErrorCapture()
	p.errChannel <- kindedMiss("GET /own-t2", "")
	p.errChannel <- markedMiss("insert on eventsV2 late", "", "test-1")

	got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-2"))
	if err != nil {
		t.Fatalf("GetMockErrors(test-2): %v", err)
	}
	bySummary := map[string]models.UnmatchedCall{}
	for _, c := range got {
		bySummary[c.ActualSummary] = c
	}
	if c, ok := bySummary["insert on eventsV2"]; !ok || !c.Between || c.Kind != models.MissOutsideTest {
		t.Fatalf("gap miss = %+v (ok=%v); want Between=true, Kind=%s", c, ok, models.MissOutsideTest)
	}
	if c, ok := bySummary["insert on eventsV2 late"]; !ok || !c.Late || c.MadeIn != "test-1" {
		t.Fatalf("late marked miss = %+v (ok=%v); want Late=true, MadeIn=test-1", c, ok)
	}
	if c, ok := bySummary["GET /own-t2"]; !ok || c.Between || c.Late {
		t.Fatalf("test-2 own miss = %+v (ok=%v); want unmarked own miss", c, ok)
	}
}

func TestMockManagerCloseActiveTestWindowFilesCarryOverImmediately(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	const pulsarKind models.Kind = "PulsarTestCloseCarry"
	t.Cleanup(models.RegisterCarryOver(pulsarKind, func(m *models.Mock) bool {
		return m.Spec.Metadata["commandType"] == "SEND"
	}))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	base := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base, End: base.Add(5 * time.Second)},
		{TestCase: "test-2", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
	}
	mm.SeedRecordedWindows(windows)
	mm.SeedStartupCutoff(base)

	sendInT1 := &models.Mock{
		Kind:         pulsarKind,
		Name:         "mock-send-t1",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"commandType": "SEND", "topic": "persistent://public/default/followup"},
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(1100 * time.Millisecond),
		},
	}
	mongoInT1 := &models.Mock{
		Kind:         models.Mongo,
		Name:         "mock-mongo-t1",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(2 * time.Second),
			ResTimestampMock: base.Add(2100 * time.Millisecond),
		},
	}
	mongoInT2 := &models.Mock{
		Kind:         models.Mongo,
		Name:         "mock-mongo-t2",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(11 * time.Second),
			ResTimestampMock: base.Add(11100 * time.Millisecond),
		},
	}

	all := []*models.Mock{sendInT1, mongoInT1, mongoInT2}
	mm.SetMocksWithWindow(all, nil, models.BaseTime, base.Add(20*time.Second))
	mm.SetMocksWithWindow(all, nil, windows[0].Start, windows[0].End)

	if carried, err := mm.GetCarryOverMocksByKind(pulsarKind); err != nil || len(carried) != 0 {
		t.Fatalf("carry-over during test-1 = %d (err %v); want 0 while mock lives in filtered", len(carried), err)
	}

	// Closing test-1's window must immediately expose its unconsumed carry-over
	// mock in m.carry during the gap before test-2 opens, while emptying the
	// per-test pool.
	mm.CloseActiveTestWindow()

	if filtered, err := mm.GetFilteredMocks(); err != nil || len(filtered) != 0 {
		t.Fatalf("filtered after CloseActiveTestWindow = %d (err %v); want 0", len(filtered), err)
	}
	carried, err := mm.GetCarryOverMocksByKind(pulsarKind)
	if err != nil {
		t.Fatalf("GetCarryOverMocksByKind: %v", err)
	}
	if len(carried) != 1 || carried[0].Name != "mock-send-t1" {
		t.Fatalf("carry-over immediately after CloseActiveTestWindow = %+v; want [mock-send-t1]", carried)
	}

	// Consuming the carry-over mock during the gap must mark it deleted and
	// never resurrect it when test-2 opens.
	if !mm.DeleteFilteredMock(*carried[0]) {
		t.Fatal("DeleteFilteredMock failed to consume mock-send-t1 from carry-over during gap")
	}
	st, ok := mm.GetPersistentConsumed()["mock-send-t1"]
	if !ok || st.Usage != models.Deleted || !st.CarryOver {
		t.Fatalf("persistent consumed state = %+v (ok=%v); want Deleted+CarryOver", st, ok)
	}
	if afterConsume, err := mm.GetCarryOverMocksByKind(pulsarKind); err != nil || len(afterConsume) != 0 {
		t.Fatalf("carry-over after gap consume = %d (err %v); want 0", len(afterConsume), err)
	}

	// Open test-2 with remaining unconsumed mocks (same as agent filterOutDeleted).
	mm.SetMocksWithWindow([]*models.Mock{mongoInT1, mongoInT2}, nil, windows[1].Start, windows[1].End)
	if afterT2, err := mm.GetCarryOverMocksByKind(pulsarKind); err != nil || len(afterT2) != 0 {
		t.Fatalf("carry-over after test-2 opened = %+v (err %v); consumed gap mock must not resurrect", afterT2, err)
	}
}

func TestMockManagerCloseActiveTestWindowNoScheduleDropsCarryOver(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	const kind models.Kind = "PulsarTestCloseNoSched"
	t.Cleanup(models.RegisterCarryOver(kind, func(m *models.Mock) bool {
		return m.Spec.Metadata["commandType"] == "SEND"
	}))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	base := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	send := &models.Mock{
		Kind:         kind,
		Name:         "mock-send-nosched",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"commandType": "SEND"},
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(1100 * time.Millisecond),
		},
	}

	// No SeedRecordedWindows: carryOn is false so closing a window must drop
	// its carry-over mocks rather than filing them into the tier indefinitely.
	mm.SeedStartupCutoff(base)
	all := []*models.Mock{send}
	mm.SetMocksWithWindow(all, nil, models.BaseTime, base.Add(20*time.Second))
	mm.SetMocksWithWindow(all, nil, base, base.Add(5*time.Second))

	mm.CloseActiveTestWindow()
	afterClose, err := mm.GetCarryOverMocksByKind(kind)
	if err != nil {
		t.Fatalf("GetCarryOverMocksByKind after close: %v", err)
	}
	mm.SetMocksWithWindow(nil, nil, base.Add(10*time.Second), base.Add(15*time.Second))
	afterNext, err := mm.GetCarryOverMocksByKind(kind)
	if err != nil {
		t.Fatalf("GetCarryOverMocksByKind after next window: %v", err)
	}
	mm.SetMocksWithWindow(nil, nil, base.Add(20*time.Second), base.Add(25*time.Second))
	afterNext2, err := mm.GetCarryOverMocksByKind(kind)
	if err != nil {
		t.Fatalf("GetCarryOverMocksByKind after second next window: %v", err)
	}
	if len(afterClose) != 0 || len(afterNext) != 0 || len(afterNext2) != 0 {
		t.Fatalf("with no recorded windows carry-over mocks must be dropped; held %d/%d/%d", len(afterClose), len(afterNext), len(afterNext2))
	}
}

func TestMockManagerCloseActiveTestWindowParksUnreachableCarryOverUntilNextWindow(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	const kind models.Kind = "PulsarTestClosePark"
	t.Cleanup(models.RegisterCarryOver(kind, func(m *models.Mock) bool {
		return m.Spec.Metadata["commandType"] == "SEND"
	}))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	base := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base, End: base.Add(2 * time.Second)},
		{TestCase: "test-2", Start: base.Add(5 * time.Second), End: base.Add(8 * time.Second)},
	}
	mm.SeedRecordedWindows(windows)
	mm.SeedStartupCutoff(base)

	// reachable releases in test-1; future (recorded at +6.5s, release at +5.5s)
	// is NOT reachable at test-1's start (base), only once test-2 (+5s) starts.
	reachable := &models.Mock{
		Kind:         kind,
		Name:         "mock-send-reachable",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"commandType": "SEND"},
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(1100 * time.Millisecond),
		},
	}
	future := &models.Mock{
		Kind:         kind,
		Name:         "mock-send-future",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"commandType": "SEND"},
			ReqTimestampMock: base.Add(6500 * time.Millisecond),
			ResTimestampMock: base.Add(6600 * time.Millisecond),
		},
	}

	all := []*models.Mock{reachable, future}
	mm.SetMocksWithWindow(all, nil, models.BaseTime, base.Add(10*time.Second))
	// Stage test-1 with a widened window so both mocks live in m.filtered.
	mm.SetMocksWithWindow(all, nil, base, base.Add(7*time.Second))
	if flt, err := mm.GetFilteredMocks(); err != nil || len(flt) != 2 {
		t.Fatalf("filtered before close = %d (err %v); want 2", len(flt), err)
	}

	mm.CloseActiveTestWindow()
	afterClose, err := mm.GetCarryOverMocksByKind(kind)
	if err != nil {
		t.Fatalf("GetCarryOverMocksByKind after close: %v", err)
	}
	if len(afterClose) != 1 || afterClose[0].Name != "mock-send-reachable" {
		t.Fatalf("carry-over after close = %+v; want only [mock-send-reachable] (future must stay parked)", afterClose)
	}

	// Open test-2 without re-supplying future: it must be filed from closedCarryOver.
	mm.SetMocksWithWindow(nil, nil, windows[1].Start, windows[1].End)
	afterT2, err := mm.GetCarryOverMocksByKind(kind)
	if err != nil {
		t.Fatalf("GetCarryOverMocksByKind after test-2: %v", err)
	}
	if len(afterT2) != 2 || afterT2[0].Name != "mock-send-reachable" || afterT2[1].Name != "mock-send-future" {
		t.Fatalf("carry-over after test-2 = %+v; want [mock-send-reachable, mock-send-future]", afterT2)
	}
}

func TestMockManagerIsCarryOverCandidateStrictMockLevel(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	const (
		redisKind  models.Kind = "RedisTestCandidateStrict"
		pulsarKind models.Kind = "PulsarTestCandidateStrict"
	)
	t.Cleanup(models.RegisterCarryOver(redisKind, func(*models.Mock) bool { return false }))
	t.Cleanup(models.RegisterCarryOver(pulsarKind, func(m *models.Mock) bool {
		return m.Spec.Metadata["commandType"] == "SEND"
	}))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	base := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base, End: base.Add(2 * time.Second)},
		{TestCase: "test-2", Start: base.Add(4 * time.Second), End: base.Add(6 * time.Second)},
	}
	mm.SeedRecordedWindows(windows)
	mm.SeedStartupCutoff(base)

	send := &models.Mock{
		Kind:         pulsarKind,
		Name:         "mock-pulsar-send",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"commandType": "SEND"},
			ReqTimestampMock: base.Add(1 * time.Second),
			ResTimestampMock: base.Add(1100 * time.Millisecond),
		},
	}
	pulsarMsg := &models.Mock{
		Kind:         pulsarKind,
		Name:         "mock-pulsar-message",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"commandType": "MESSAGE"},
			ReqTimestampMock: base.Add(1200 * time.Millisecond),
			ResTimestampMock: base.Add(1250 * time.Millisecond),
		},
	}
	redisGet := &models.Mock{
		Kind:         redisKind,
		Name:         "mock-redis-get",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(1300 * time.Millisecond),
			ResTimestampMock: base.Add(1350 * time.Millisecond),
		},
	}

	all := []*models.Mock{send, pulsarMsg, redisGet}
	mm.SetMocksWithWindow(all, nil, models.BaseTime, base.Add(10*time.Second))
	mm.SetMocksWithWindow(all, nil, windows[0].Start, windows[0].End)
	mm.CloseActiveTestWindow()

	// Simulate out-of-window consumes of non-carry-over mocks whose kinds are
	// registered: MarkMockAsUsed sets MockState.CarryOver=true at kind level.
	mm.SetMocksWithWindow(nil, nil, windows[1].Start, windows[1].End)
	if !mm.MarkMockAsUsed(*redisGet) {
		t.Fatal("MarkMockAsUsed(redisGet) failed")
	}
	if !mm.MarkMockAsUsed(*pulsarMsg) {
		t.Fatal("MarkMockAsUsed(pulsarMsg) failed")
	}
	consumed := mm.GetPersistentConsumed()
	if !consumed["mock-redis-get"].CarryOver {
		t.Fatalf("precondition: expected kind-level CarryOver=true on mock-redis-get, got %+v", consumed["mock-redis-get"])
	}
	if !consumed["mock-pulsar-message"].CarryOver {
		t.Fatalf("precondition: expected kind-level CarryOver=true on mock-pulsar-message, got %+v", consumed["mock-pulsar-message"])
	}

	if mm.isCarryOverCandidate(&models.MockMismatchReport{Protocol: string(redisKind), ActualSummary: "GET k", ClosestMock: "mock-redis-get"}) {
		t.Fatal("predicate-false kind mock consumed out-of-window must NOT be classified as a carry-over candidate")
	}
	if mm.isCarryOverCandidate(&models.MockMismatchReport{Protocol: string(pulsarKind), ActualSummary: "MESSAGE", ClosestMock: "mock-pulsar-message"}) {
		t.Fatal("non-SEND mock of carry-over kind consumed out-of-window must NOT be classified as a carry-over candidate")
	}

	// Genuine carry-over SEND: candidate while held AND after carry.take consumes it.
	sendRep := &models.MockMismatchReport{Protocol: string(pulsarKind), ActualSummary: "SEND", ClosestMock: "mock-pulsar-send"}
	if !mm.isCarryOverCandidate(sendRep) {
		t.Fatal("expected held carry-over SEND to be a carry-over candidate")
	}
	if !mm.DeleteFilteredMock(*send) {
		t.Fatal("DeleteFilteredMock(send) from carry-over failed")
	}
	if !mm.isCarryOverCandidate(sendRep) {
		t.Fatal("expected carry-over SEND already consumed via carry.take to remain a carry-over candidate in the same epoch")
	}

	// Resetting for a new test set clears taken carry-over names so names do not leak across sets.
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(10*time.Second))
	if mm.isCarryOverCandidate(sendRep) {
		t.Fatal("taken carry-over name must be cleared on initial staging reset")
	}
}

func TestMockManagerCloseActiveTestWindowConcurrentConsumeServesOnce(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	const kind models.Kind = "PulsarTestCloseRace"
	t.Cleanup(models.RegisterCarryOver(kind, func(m *models.Mock) bool {
		return m.Spec.Metadata["commandType"] == "SEND"
	}))

	base := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base, End: base.Add(5 * time.Second)},
		{TestCase: "test-2", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
	}

	for iter := 0; iter < 50; iter++ {
		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.SeedRecordedWindows(windows)
		mm.SeedStartupCutoff(base)

		send := &models.Mock{
			Kind:         kind,
			Name:         "mock-send-race",
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			Spec: models.MockSpec{
				Metadata:         map[string]string{"commandType": "SEND"},
				ReqTimestampMock: base.Add(1 * time.Second),
				ResTimestampMock: base.Add(1100 * time.Millisecond),
			},
		}
		mm.SetMocksWithWindow([]*models.Mock{send}, nil, models.BaseTime, base.Add(20*time.Second))
		mm.SetMocksWithWindow([]*models.Mock{send}, nil, windows[0].Start, windows[0].End)

		flt, err := mm.GetFilteredMocksByKind(kind)
		if err != nil || len(flt) != 1 {
			mm.Close()
			t.Fatalf("iter %d: GetFilteredMocksByKind = %d (err %v); want 1", iter, len(flt), err)
		}
		stagedCopy := *flt[0]

		var consumed atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			mm.CloseActiveTestWindow()
		}()
		for g := 0; g < 2; g++ {
			go func() {
				defer wg.Done()
				<-start
				if mm.DeleteFilteredMock(stagedCopy) {
					consumed.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()

		// After the race settles, if not yet consumed it must be consumable once
		// from carry-over; if already consumed, carry-over must NOT serve it again.
		carried, err := mm.GetCarryOverMocksByKind(kind)
		if err != nil {
			mm.Close()
			t.Fatalf("iter %d: GetCarryOverMocksByKind: %v", iter, err)
		}
		for _, mk := range carried {
			if mm.DeleteFilteredMock(*mk) {
				consumed.Add(1)
			}
		}
		if mm.DeleteFilteredMock(stagedCopy) {
			consumed.Add(1)
		}
		mm.Close()

		if got := consumed.Load(); got != 1 {
			t.Fatalf("iter %d: mock-send-race consumed %d times; want exactly 1", iter, got)
		}
	}
}

func TestProxyNonExactCarryOverMissInGapStaysAttributedToNextTest(t *testing.T) {
	const (
		pulsarKind models.Kind = "PulsarTestGapAttr"
		redisKind  models.Kind = "RedisTestGapAttr"
	)
	t.Cleanup(models.RegisterCarryOver(pulsarKind, func(m *models.Mock) bool {
		return m.Spec.Metadata["commandType"] == "SEND"
	}))
	t.Cleanup(models.RegisterCarryOver(redisKind, func(*models.Mock) bool {
		return false
	}))

	for _, tc := range []struct {
		name              string
		consumeInGap      bool
		consumeBeforeMiss bool
		proven            string
		wantCarryBetw     bool
		wantTailBetw      bool
	}{
		{
			name:          "non-exact drift follow-up stays on running test while post-response tail stays Between",
			consumeInGap:  false,
			proven:        "",
			wantCarryBetw: false,
			wantTailBetw:  true,
		},
		{
			name:          "non-exact extra follow-up followed immediately by recorded consume stays on running test",
			consumeInGap:  true,
			proven:        "",
			wantCarryBetw: false,
			wantTailBetw:  true,
		},
		{
			name:              "non-exact recorded consume first then drifted duplicate misses stays on running test",
			consumeBeforeMiss: true,
			proven:            "",
			wantCarryBetw:     false,
			wantTailBetw:      true,
		},
		{
			name:          "proven mode still marks outside-test misses Between",
			consumeInGap:  false,
			proven:        "1",
			wantCarryBetw: true,
			wantTailBetw:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tc.proven)

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)

			base := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
			windows := []models.TestWindow{
				{TestCase: "test-1", Start: base, End: base.Add(1 * time.Second)},
				{TestCase: "test-2", Start: base.Add(2 * time.Second), End: base.Add(3 * time.Second)},
				{TestCase: "test-3", Start: base.Add(4 * time.Second), End: base.Add(5 * time.Second)},
			}
			mm.SeedRecordedWindows(windows)
			mm.SeedStartupCutoff(base)

			// k07: recorded in the gap after test-1 (like /kick 300ms follow-up).
			k07 := &models.Mock{
				Kind:         pulsarKind,
				Name:         "mock-followup-k07",
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
				Spec: models.MockSpec{
					Metadata:         map[string]string{"commandType": "SEND", "topic": "persistent://public/default/keploy-window-followup"},
					ReqTimestampMock: base.Add(1300 * time.Millisecond),
					ResTimestampMock: base.Add(1350 * time.Millisecond),
				},
			}
			// k13: recorded inside test-2's own window (like /kick-now follow-up).
			k13 := &models.Mock{
				Kind:         pulsarKind,
				Name:         "mock-followup-k13",
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
				Spec: models.MockSpec{
					Metadata:         map[string]string{"commandType": "SEND", "topic": "persistent://public/default/keploy-window-followup"},
					ReqTimestampMock: base.Add(2100 * time.Millisecond),
					ResTimestampMock: base.Add(2150 * time.Millisecond),
				},
			}

			// A predicate-false registered kind (e.g. Redis) consumed outside its
			// own window gets MockState.CarryOver=true at kind level, and must
			// still keep its gap misses Between=true (not charged to test-3).
			redisInT1 := &models.Mock{
				Kind:         redisKind,
				Name:         "mock-redis-gap-t1",
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
				Spec: models.MockSpec{
					ReqTimestampMock: base.Add(500 * time.Millisecond),
					ResTimestampMock: base.Add(550 * time.Millisecond),
				},
			}

			all := []*models.Mock{k07, k13, redisInT1}
			mm.SetMocksWithWindow(all, nil, models.BaseTime, base.Add(10*time.Second))

			p := &Proxy{
				logger:      zap.NewNop(),
				errChannel:  make(chan error, 32),
				mockManager: mm,
			}
			drainCtx, cancelDrain := context.WithCancel(context.Background())
			defer cancelDrain()
			p.StartErrorDrain(drainCtx)

			// test-1 opens, closes, drains.
			p.BeginTestErrorCapture()
			mm.SetMocksWithWindow(all, nil, windows[0].Start, windows[0].End)
			p.CloseActiveTestWindow("test-1")
			if got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-1")); err != nil || len(got) != 0 {
				t.Fatalf("test-1 read = %+v (err %v); want empty", got, err)
			}

			// test-2 opens, consumes redisInT1 out-of-window (setting kind-level
			// MockState.CarryOver=true), closes, drains (k13 moves from test-2's
			// filtered pool to m.carry).
			p.ContinueTestErrorCapture()
			mm.SetMocksWithWindow(all, nil, windows[1].Start, windows[1].End)
			if !mm.MarkMockAsUsed(*redisInT1) {
				t.Fatal("MarkMockAsUsed(redisInT1) failed")
			}
			p.CloseActiveTestWindow("test-2")
			if got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-2")); err != nil || len(got) != 0 {
				t.Fatalf("test-2 read = %+v (err %v); want empty", got, err)
			}

			// GAP between test-2 and test-3: asynchronous carry-over SENDs for k07 and k13
			// miss against their carry-over candidates, and a non-carry-over MongoDB tail
			// plus a predicate-false Redis miss also arrive in the same gap.
			sendCarryMiss := func(summary, closest string) {
				rep := &models.MockMismatchReport{
					Protocol:      string(pulsarKind),
					ActualSummary: summary,
					ClosestMock:   closest,
					MatchPhase:    models.MatchPhaseBody,
					NextSteps:     "The closest recorded mock (" + closest + ") is from another window, and is still unconsumed: a SEND published while the app handled a pushed MESSAGE that no longer matches.",
				}
				if tc.proven == "1" {
					rep.Mark = models.RoundMarkedSettled
					rep.MissKind = models.MissOutsideTest
				}
				err := models.NewMockMismatchError(errors.New("pulsar payload mismatch"), rep)
				p.sendMockNotFoundErrorFrom(context.Background(), err, 0, 0, nil)
			}
			if tc.consumeBeforeMiss {
				// Recorded follow-up SENDs consume k07 and k13 from carry-over FIRST,
				// then drifted duplicate SENDs miss against those consumed mock names.
				if !mm.DeleteFilteredMock(*k07) {
					t.Fatal("failed to consume k07 from carry-over before miss in gap")
				}
				if !mm.DeleteFilteredMock(*k13) {
					t.Fatal("failed to consume k13 from carry-over before miss in gap")
				}
			}
			sendCarryMiss("SEND topic=persistent://public/default/keploy-window-followup#k07", "mock-followup-k07")
			sendCarryMiss("SEND topic=persistent://public/default/keploy-window-followup#k13", "mock-followup-k13")
			if tc.consumeInGap {
				// Simulate PROBE_FOLLOWUP=extra: immediately after the extra SEND misses,
				// the recorded follow-up SEND consumes its carry-over mock before test-3 opens.
				if !mm.DeleteFilteredMock(*k07) {
					t.Fatal("failed to consume k07 from carry-over in gap")
				}
				if !mm.DeleteFilteredMock(*k13) {
					t.Fatal("failed to consume k13 from carry-over in gap")
				}
			}

			// Non-carry-over post-response tail in the same gap (MongoDB).
			tailRep := &models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "insert on eventsV2",
				ClosestMock:   "",
			}
			if tc.proven == "1" {
				tailRep.Mark = models.RoundMarkedSettled
				tailRep.MissKind = models.MissOutsideTest
			}
			p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(errors.New("no mock matched"), tailRep), 0, 0, nil)

			// Predicate-false kind miss naming the out-of-window consumed mock:
			// must stay Between=true despite MockState.CarryOver=true.
			redisTailRep := &models.MockMismatchReport{
				Protocol:      string(redisKind),
				ActualSummary: "GET session:tail",
				ClosestMock:   "mock-redis-gap-t1",
			}
			if tc.proven == "1" {
				redisTailRep.Mark = models.RoundMarkedSettled
				redisTailRep.MissKind = models.MissOutsideTest
			}
			p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(errors.New("redis mismatch"), redisTailRep), 0, 0, nil)

			// test-3 opens, receives an in-window carry-over miss too, and reads its errors.
			p.ContinueTestErrorCapture()
			mm.SetMocksWithWindow(nil, nil, windows[2].Start, windows[2].End)
			inWinRep := &models.MockMismatchReport{
				Protocol:      string(pulsarKind),
				ActualSummary: "SEND topic=persistent://public/default/keploy-window-followup#in-window",
				ClosestMock:   "mock-followup-k07",
				MatchPhase:    models.MatchPhaseBody,
			}
			p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(errors.New("pulsar payload mismatch"), inWinRep), 0, 0, nil)
			got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-3"))
			if err != nil {
				t.Fatalf("GetMockErrors(test-3): %v", err)
			}

			bySummary := map[string]models.UnmatchedCall{}
			for _, c := range got {
				bySummary[c.ActualSummary] = c
			}
			if c, ok := bySummary["SEND topic=persistent://public/default/keploy-window-followup#in-window"]; !ok || c.Between || c.Late {
				t.Fatalf("in-window carry-over miss = %+v (ok=%v); want unmarked own miss", c, ok)
			}
			for _, summary := range []string{
				"SEND topic=persistent://public/default/keploy-window-followup#k07",
				"SEND topic=persistent://public/default/keploy-window-followup#k13",
			} {
				c, ok := bySummary[summary]
				if !ok {
					t.Fatalf("carry-over miss %q missing from test-3 read: %+v", summary, got)
				}
				if c.Between != tc.wantCarryBetw || c.Late {
					t.Fatalf("carry-over miss %q = %+v; want Between=%v, Late=false", summary, c, tc.wantCarryBetw)
				}
			}
			if c, ok := bySummary["insert on eventsV2"]; !ok || c.Between != tc.wantTailBetw {
				t.Fatalf("post-response tail miss = %+v (ok=%v); want Between=%v", c, ok, tc.wantTailBetw)
			}
			if c, ok := bySummary["GET session:tail"]; !ok || c.Between != tc.wantTailBetw || c.Kind != models.MissOutsideTest {
				t.Fatalf("predicate-false kind gap miss = %+v (ok=%v); want Between=%v, Kind=%s", c, ok, tc.wantTailBetw, models.MissOutsideTest)
			}
		})
	}
}

// TestProxyWindowCloseDecidesByStagedExactNotGlobalSwitch verifies that on a
// new agent where provenswitch.ExactMatching() is true by default, gap/carry-over
// handling decides by whether the current set was staged with exact serving
// (MockManager.ExactServing) rather than the global switch: an older CLI that
// stages a non-exact set and calls CloseActiveTestWindow still runs both the
// carry-over and gap-tail branches, while an exact-staged set marks outside-test
// misses Between=true without wrapping them as carryOverMiss.
func TestProxyWindowCloseDecidesByStagedExactNotGlobalSwitch(t *testing.T) {
	const pulsarKind models.Kind = "PulsarStagedExactTest"
	t.Cleanup(models.RegisterCarryOver(pulsarKind, func(m *models.Mock) bool {
		return m.Spec.Metadata["commandType"] == "SEND"
	}))

	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base, End: base.Add(1 * time.Second)},
		{TestCase: "test-2", Start: base.Add(2 * time.Second), End: base.Add(3 * time.Second)},
	}
	k07 := &models.Mock{
		Kind:         pulsarKind,
		Name:         "mock-followup-k07",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"commandType": "SEND"},
			ReqTimestampMock: base.Add(1300 * time.Millisecond),
			ResTimestampMock: base.Add(1350 * time.Millisecond),
		},
	}

	for _, tc := range []struct {
		name          string
		stageExact    bool
		wantCarryBetw bool
	}{
		{
			name:          "older CLI non-exact set on new agent runs carry-over and gap-tail branches",
			stageExact:    false,
			wantCarryBetw: false,
		},
		{
			name:          "exact-staged set on new agent does not wrap as carryOverMiss",
			stageExact:    true,
			wantCarryBetw: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SeedRecordedWindows(windows)
			mm.SeedStartupCutoff(base)
			mm.SetMocksWithWindow([]*models.Mock{k07}, nil, models.BaseTime, base.Add(10*time.Second))
			if tc.stageExact {
				mm.ServeExactPool("set-exact", nil)
			}

			p := &Proxy{
				logger:      zap.NewNop(),
				errChannel:  make(chan error, 16),
				mockManager: mm,
			}
			drainCtx, cancelDrain := context.WithCancel(context.Background())
			defer cancelDrain()
			p.StartErrorDrain(drainCtx)

			p.BeginTestErrorCapture()
			if !tc.stageExact {
				mm.SetMocksWithWindow([]*models.Mock{k07}, nil, windows[0].Start, windows[0].End)
			}
			p.CloseActiveTestWindow("test-1")
			if got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-1")); err != nil || len(got) != 0 {
				t.Fatalf("test-1 read = %+v (err %v); want empty", got, err)
			}

			carryRep := &models.MockMismatchReport{
				Protocol:      string(pulsarKind),
				ActualSummary: "SEND followup#k07",
				ClosestMock:   "mock-followup-k07",
				MatchPhase:    models.MatchPhaseBody,
			}
			tailRep := &models.MockMismatchReport{
				Protocol:      "MongoDB",
				ActualSummary: "insert on tail",
			}
			if tc.stageExact {
				carryRep.Mark = models.RoundMarkedSettled
				carryRep.MissKind = models.MissOutsideTest
				tailRep.Mark = models.RoundMarkedSettled
				tailRep.MissKind = models.MissOutsideTest
			}
			p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(errors.New("mismatch"), carryRep), 0, 0, nil)
			p.sendMockNotFoundErrorFrom(context.Background(), models.NewMockMismatchError(errors.New("mismatch"), tailRep), 0, 0, nil)

			p.ContinueTestErrorCapture()
			got, err := p.GetMockErrors(models.WithTestEndRead(context.Background(), "test-2"))
			if err != nil {
				t.Fatalf("GetMockErrors(test-2): %v", err)
			}
			bySummary := map[string]models.UnmatchedCall{}
			for _, c := range got {
				bySummary[c.ActualSummary] = c
			}
			if c, ok := bySummary["SEND followup#k07"]; !ok || c.Between != tc.wantCarryBetw {
				t.Fatalf("carry-over miss = %+v (ok=%v); want Between=%v", c, ok, tc.wantCarryBetw)
			}
			if c, ok := bySummary["insert on tail"]; !ok || !c.Between {
				t.Fatalf("tail miss = %+v (ok=%v); want Between=true", c, ok)
			}
		})
	}
}
