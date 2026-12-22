package proxy

import (
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// TestR24_RangeSessionMocksWithKeyHonorsGapOrderBetweenTests verifies that
// keyed session walks (such as MySQL's RangeSessionMocksWithKey) honor
// v.gapOrder between tests after a worker mock has been served via
// consumeBetween, so remaining unconsumed startup worker mocks are yielded
// before repeating an already-served one.
func TestR24_RangeSessionMocksWithKeyHonorsGapOrderBetweenTests(t *testing.T) {
	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	mk := func(name string, offset time.Duration) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: base.Add(offset),
				ResTimestampMock: base.Add(offset + time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
	}
	m1 := mk("mock-1", 1*time.Second)
	m2 := mk("mock-2", 2*time.Second)
	m3 := mk("mock-3", 3*time.Second)

	mm := stagedManager(t, nil, []*models.Mock{m1, m2, m3})
	mm.ServeExactWorker([]string{"mock-1", "mock-2", "mock-3"})
	mm.ServeExactPool("k", nil)

	// Serve mock-1 during startup (no test open -> consumeBetween).
	if !mm.MarkMockAsUsed(*m1) {
		t.Fatal("expected MarkMockAsUsed(mock-1) between tests to succeed")
	}

	ix := &integrations.MockIndex{
		Keys: func(*models.Mock) []string { return []string{"COM_QUERY:SELECT 1"} },
	}
	var got []string
	if err := mm.RangeSessionMocksWithKey(ix, "COM_QUERY:SELECT 1", func(m *models.Mock) bool {
		got = append(got, m.Name)
		return true
	}); err != nil {
		t.Fatalf("RangeSessionMocksWithKey: %v", err)
	}
	want := []string{"mock-2", "mock-3", "mock-1"}
	if !slices.Equal(got, want) {
		t.Fatalf("RangeSessionMocksWithKey order after consuming mock-1 = %v, want %v", got, want)
	}
}

// TestR24_S12StartupSaturatingPollerStaysAliveBetweenTests verifies that under
// RecordedWithS12Routing, startup/between-test pool mocks with
// ConsumeCursorSaturate are NOT evicted when served before a test opens (so a
// 4th readiness poll still sees the saturating last recording), while an
// undeclared pool mock served inside an open test remains single-use.
func TestR24_S12StartupSaturatingPollerStaysAliveBetweenTests(t *testing.T) {
	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	mk := func(name string, offset time.Duration, consume models.ConsumeMode) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: base.Add(offset),
				ResTimestampMock: base.Add(offset + time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimePerTest,
				Consume:  consume,
			},
		}
	}
	p1 := mk("poll-1", 1*time.Second, models.ConsumeCursorSaturate)
	p2 := mk("poll-2", 2*time.Second, models.ConsumeCursorSaturate)
	p3 := mk("poll-3", 3*time.Second, models.ConsumeCursorSaturate)
	inTestPool := mk("in-test-pool", 4*time.Second, models.ConsumeCursorSaturate)

	mm := stagedManager(t, nil, []*models.Mock{p1, p2, p3, inTestPool})
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"poll-1", "poll-2", "poll-3", "in-test-pool"}, nil)
	mm.ServeExactPool(models.PoolKeyNone, []string{"poll-1", "poll-2", "poll-3", "in-test-pool"})

	// Polls #1, #2, #3 before the first test opens (v.test == "").
	for _, m := range []*models.Mock{p1, p2, p3} {
		if !mm.MarkMockAsUsed(*m) {
			t.Fatalf("expected startup MarkMockAsUsed(%s) to succeed", m.Name)
		}
	}
	// Poll #4 must still see poll-3 in the session/startup view.
	session, err := mm.GetSessionMocks()
	if err != nil {
		t.Fatalf("GetSessionMocks: %v", err)
	}
	var names []string
	for _, m := range session {
		names = append(names, m.Name)
	}
	if !slices.Contains(names, "poll-3") {
		t.Fatalf("after 3 startup polls under s12-routing, GetSessionMocks() = %v, missing saturating poll-3 for poll #4", names)
	}

	// Inside an open test (v.test != ""), undeclared pool mocks stay single-use.
	mm.ServeExactTest("test-1", nil)
	if !mm.MarkMockAsUsed(*inTestPool) {
		t.Fatal("expected first in-test MarkMockAsUsed(in-test-pool) to succeed")
	}
	if mm.MarkMockAsUsed(*inTestPool) {
		t.Fatal("expected second in-test MarkMockAsUsed(in-test-pool) to be refused (single-use inside open test)")
	}
	// A startup pool mock consumed before test-1 opened must NOT be reused inside test-1.
	if mm.MarkMockAsUsed(*p1) {
		t.Fatal("expected startup-spent pool mock poll-1 to be refused inside open test-1")
	}
}

// TestR25_SequenceViewAlwaysPopulatesOffers verifies that SequenceView().Offers
// is populated even when no sessionCalls are declared, so bandWalk excludes
// unoffered per-test recordings (such as test-1's GET /status in E7) when
// saturating startup polls before test-1 opens.
func TestR25_SequenceViewAlwaysPopulatesOffers(t *testing.T) {
	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	mk := func(name string, offset time.Duration) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: base.Add(offset),
				ResTimestampMock: base.Add(offset + time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimePerTest,
				Consume:  models.ConsumeCursorSaturate,
			},
		}
	}
	boot1 := mk("boot-1", 1*time.Second)
	boot2 := mk("boot-2", 2*time.Second)
	test1 := mk("test-1-status", 3*time.Second)

	mm := stagedManager(t, []*models.Mock{test1}, []*models.Mock{boot1, boot2})
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"boot-1", "boot-2"}, nil)
	mm.ServeExactPool(models.PoolKeyNone, []string{"boot-1", "boot-2"})

	sv, ok := mm.SequenceView()
	if !ok {
		t.Fatal("expected SequenceView to be active under exact serving")
	}
	if sv.Offers == nil {
		t.Fatal("SequenceView().Offers is nil without sessionCalls; bandWalk cannot filter out unoffered per-test mocks during startup saturation")
	}
	if !sv.Offers(boot1) || !sv.Offers(boot2) {
		t.Fatal("expected startup pool mocks boot-1 and boot-2 to be offered in pool view")
	}
	if sv.Offers(test1) {
		t.Fatal("expected test-1's own mock not to be offered in startup pool view")
	}
}
