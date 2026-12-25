package proxy

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestLegacyProtocolMockDBMixedSetIsolation(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())

	httpOwned := &models.Mock{
		Name: "http-owned-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(2 * time.Second),
			ResTimestampMock: base.Add(3 * time.Second),
		},
	}
	httpOwned.TestModeInfo.Lifetime = models.LifetimePerTest

	pgT1 := &models.Mock{
		Name: "pg-t1-1",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(2 * time.Second),
			ResTimestampMock: base.Add(3 * time.Second),
		},
	}
	pgT1.TestModeInfo.Lifetime = models.LifetimePerTest

	pgT2 := &models.Mock{
		Name: "pg-t2-1",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(20 * time.Second),
			ResTimestampMock: base.Add(21 * time.Second),
		},
	}
	pgT2.TestModeInfo.Lifetime = models.LifetimePerTest

	pgSession := &models.Mock{
		Name: "pg-session-1",
		Kind: models.PostgresV3,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "config"},
		},
	}
	pgSession.TestModeInfo.Lifetime = models.LifetimeSession

	// Stage initial pools and arm exact serving for ON-protocol HTTP.
	mm.SetMocksWithWindow(nil, []*models.Mock{pgSession}, models.BaseTime, base.Add(time.Minute))
	mm.ServeExactTest("test-1", []*models.Mock{httpOwned})
	// Populate the OFF-protocol legacy window for test-1 without touching exactView.
	mm.UpdateLegacyTestWindow([]*models.Mock{pgT1, pgT2}, base.Add(time.Second), base.Add(5*time.Second))

	if !integrations.ExactServing(mm) || !integrations.ExactMatching(mm) {
		t.Fatalf("underlying MockManager must stay exact-serving for ON protocols")
	}

	leg := newLegacyProtocolMockDB(mm)
	if leg != mm.LegacyView() || leg != newLegacyProtocolMockDB(mm) {
		t.Fatalf("newLegacyProtocolMockDB must return one stable pointer per MockManager (B2)")
	}
	if integrations.ExactServing(leg) {
		t.Fatalf("legacyProtocolMockDB.ExactServing() = true, want false")
	}
	if integrations.ExactMatching(leg) {
		t.Fatalf("legacyProtocolMockDB.ExactMatching() = true, want false")
	}
	if sup, ok := leg.(integrations.ExactMatchingSuppressedReader); !ok || sup.ExactMatchingSuppressed() {
		t.Fatalf("legacyProtocolMockDB.ExactMatchingSuppressed() must be false (not PII-relaxed)")
	}
	if _, hasBase := leg.(interface{ BaseMockDb() integrations.MockMemDb }); hasBase {
		t.Fatalf("legacyProtocolMockDB must not expose BaseMockDb() to prevent exact-serving unwrap")
	}

	// HoldToRound must preserve the legacy wrapper.
	held, _ := integrations.HoldToRound(leg, integrations.CallRound{})
	if integrations.ExactServing(held) || integrations.ExactMatching(held) {
		t.Fatalf("HoldToRound on legacyProtocolMockDB leaked exact serving")
	}

	// Real recorded window must be visible for OFF protocols even while exactView is active.
	ws, we := leg.CurrentTestWindow()
	if !ws.Equal(base.Add(time.Second)) || !we.Equal(base.Add(5*time.Second)) {
		t.Fatalf("legacy CurrentTestWindow = (%v, %v), want (%v, %v)", ws, we, base.Add(time.Second), base.Add(5*time.Second))
	}
	if !leg.IsTestWindowActive() || !leg.HasFirstTestFired() {
		t.Fatalf("legacy window state active=%v fired=%v, want true/true", leg.IsTestWindowActive(), leg.HasFirstTestFired())
	}

	// Legacy per-test reads see ONLY pg-t1-1 (in window), NOT pg-t2-1 (out of window) and NOT http-owned-1.
	pgInWin, err := leg.GetPerTestMocksInWindow()
	if err != nil {
		t.Fatalf("GetPerTestMocksInWindow: %v", err)
	}
	if len(pgInWin) != 1 || pgInWin[0].Name != "pg-t1-1" {
		t.Fatalf("legacy GetPerTestMocksInWindow got %d mocks (%v), want [pg-t1-1]", len(pgInWin), pgInWin)
	}
	// Session mocks remain readable via v==nil path.
	sess, err := leg.GetUnFilteredMocks()
	if err != nil {
		t.Fatalf("GetUnFilteredMocks: %v", err)
	}
	if len(sess) != 1 || sess[0].Name != "pg-session-1" {
		t.Fatalf("legacy GetUnFilteredMocks got %d mocks, want [pg-session-1]", len(sess))
	}

	// Consuming pg-t1-1 removes it from legacyFiltered without disturbing HTTP's exactView.
	if !leg.DeleteFilteredMock(*pgInWin[0]) {
		t.Fatalf("legacy DeleteFilteredMock(pg-t1-1) = false, want true")
	}
	pgAfter, _ := leg.GetPerTestMocksInWindow()
	if len(pgAfter) != 0 {
		t.Fatalf("legacy per-test mocks after delete = %d, want 0", len(pgAfter))
	}
	httpAfter, _ := mm.GetFilteredMocks()
	if len(httpAfter) != 1 || httpAfter[0].Name != "http-owned-1" {
		t.Fatalf("ON-protocol HTTP exactView disturbed by legacy consume: got %v", httpAfter)
	}

	// B5: HasMocksByKind for OFF protocols (HTTP2/gRPC) must see legacy mocks
	// while exactView is active for HTTP so TLS ALPN replayOffersH2 still negotiates h2.
	h2Mock := &models.Mock{
		Name: "h2-1",
		Kind: models.HTTP2,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(2 * time.Second),
			ResTimestampMock: base.Add(3 * time.Second),
		},
	}
	mm.UpdateLegacyTestWindow([]*models.Mock{h2Mock}, base.Add(time.Second), base.Add(5*time.Second))
	if !mm.HasMocksByKind(models.HTTP2, func(m *models.Mock) bool { return m.Name == "h2-1" }) {
		t.Fatalf("HasMocksByKind(HTTP2) = false during active HTTP exactView (breaks B5 TLS ALPN)")
	}
}

func TestProxyProtocolReplayEnvRespectsTable(t *testing.T) {
	p := &Proxy{
		learnTracker: learn.NewTracker(),
		serveClock:   &learn.ServeClock{},
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetExactMatching(true)

	baseCtx := learn.WithTracker(context.Background(), p.learnTracker)
	baseCtx = learn.WithProcZone(baseCtx, learn.ProcZone{Name: "UTC"})

	// ON protocols keep exact matching and learn tracker.
	for _, onType := range []integrations.IntegrationType{integrations.HTTP, integrations.GENERIC, integrations.AEROSPIKE, integrations.IntegrationType("zookeeper")} {
		gotCtx, gotDB := p.protocolReplayEnv(baseCtx, onType, mm, 0)
		if !integrations.ExactMatching(gotDB) {
			t.Errorf("ON protocol %q: ExactMatching(db) = false, want true", onType)
		}
		if learn.TrackerFrom(gotCtx) == nil {
			t.Errorf("ON protocol %q: learn tracker unexpectedly stripped", onType)
		}
	}

	// OFF protocols get stable legacyProtocolMockDB, stripped tracker, and serve clock.
	for _, offType := range []integrations.IntegrationType{
		integrations.MYSQL, integrations.POSTGRES_V3, integrations.MONGO_V2, integrations.GRPC, integrations.HTTP2,
		integrations.IntegrationType("redis"), integrations.IntegrationType("kafka"),
		integrations.IntegrationType("sqs"), integrations.IntegrationType("pulsar"),
	} {
		gotCtx, gotDB := p.protocolReplayEnv(baseCtx, offType, mm, 0)
		if integrations.ExactMatching(gotDB) || integrations.ExactServing(gotDB) {
			t.Errorf("OFF protocol %q: ExactMatching=%v ExactServing=%v, want false/false", offType, integrations.ExactMatching(gotDB), integrations.ExactServing(gotDB))
		}
		if learn.TrackerFrom(gotCtx) != nil {
			t.Errorf("OFF protocol %q: learn tracker was not stripped", offType)
		}
		if gotDB != mm.LegacyView() {
			t.Errorf("OFF protocol %q: did not return stable MockManager.LegacyView() pointer", offType)
		}
		// B3: SwitchProtocolEnv from SQS -> HTTP restores ON-protocol store + tracker.
		if offType == integrations.IntegrationType("sqs") {
			httpCtx, httpDB := integrations.SwitchProtocolEnv(gotCtx, "http", gotDB)
			if !integrations.ExactMatching(httpDB) || learn.TrackerFrom(httpCtx) == nil {
				t.Errorf("B3 SwitchProtocolEnv(sqs -> http) did not restore ON-protocol HTTP env")
			}
		}
	}
}
