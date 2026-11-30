package proxy

import (
	"context"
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
