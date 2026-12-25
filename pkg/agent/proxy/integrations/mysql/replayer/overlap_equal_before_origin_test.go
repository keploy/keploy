package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQLOverlap_EqualSharedBeatsOwnAppMadeAndUnclear proves that EQUAL goes
// before origin (own vs shared overlap candidate) through the real MySQL
// strict replayer and dynamicval on both <32 (direct scan) and >=32
// (own_test_index) candidate counts. Each case first verifies that the own
// recording matches on its own (non-vacuous) before proving that an EQUAL
// shared candidate beats it when both are present.
func TestMySQLOverlap_EqualSharedBeatsOwnAppMadeAndUnclear(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)
	appNow := base.Add(time.Minute)
	meta := map[string]string{"database": "shop", "user": "app"}
	dctx := &wire.DecodeContext{Database: "shop", Username: "app"}

	okInfo := func(resp *mysql.Response) string {
		if resp == nil {
			return ""
		}
		if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
			return okp.Info
		}
		return ""
	}

	makeConcurrentMM := func(t *testing.T, testName string, own, cands []*models.Mock) *proxy.MockManager {
		t.Helper()
		all := make([]*models.Mock, 0, len(own)+len(cands))
		all = append(all, own...)
		all = append(all, cands...)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetMocksWithWindow(all, nil, winStart, winEnd)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTestConcurrent(testName, own, cands)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return appNow, true })
		return mm
	}

	t.Run("app_made_uuid_under_32", func(t *testing.T) {
		uuidOwn := "11111111-1111-4111-8111-111111111111"
		uuidLive := "22222222-2222-4222-8222-222222222222"
		qOwn := fmt.Sprintf("INSERT INTO orders (req_id, kind) VALUES ('%s', 'sync')", uuidOwn)
		qLive := fmt.Sprintf("INSERT INTO orders (req_id, kind) VALUES ('%s', 'sync')", uuidLive)

		// 1. Non-vacuous check: own recording alone fits the live call via app-made UUID.
		mOwnAlone := mkTestMySQLQueryMock(t, "m-own-alone", qOwn, "ans-own", base.Add(1*time.Second), meta, nil)
		mmAlone := makeConcurrentMM(t, "test-1", []*models.Mock{mOwnAlone}, nil)
		respAlone, okAlone, _, errAlone := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qLive), mmAlone, dctx)
		if errAlone != nil || !okAlone || okInfo(respAlone) != "ans-own" {
			t.Fatalf("own app-made mock alone failed to fit: resp=%q ok=%v err=%v", okInfo(respAlone), okAlone, errAlone)
		}

		// 2. With shared EQUAL candidate alongside own app-made mock: EQUAL shared wins.
		mOwn := mkTestMySQLQueryMock(t, "m-own", qOwn, "ans-own", base.Add(1*time.Second), meta, nil)
		mShared := mkTestMySQLQueryMock(t, "m-shared-eq", qLive, "ans-shared-eq", base.Add(2*time.Second), meta, nil)
		mm := makeConcurrentMM(t, "test-1", []*models.Mock{mOwn}, []*models.Mock{mShared})
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qLive), mm, dctx)
		if err != nil || !ok || okInfo(resp) != "ans-shared-eq" {
			t.Fatalf("EQUAL shared vs own app-made (<32) = (%q, %v, %v), want ans-shared-eq", okInfo(resp), ok, err)
		}
		// Own mock must remain unconsumed for its overlapping neighbor.
		rem, _ := mm.GetPerTestMocksInWindow()
		if len(rem) != 1 || rem[0].Name != "m-own" {
			t.Fatalf("remaining mocks = %d, want [m-own] left unconsumed", len(rem))
		}
	})

	t.Run("app_made_uuid_ge_32_own_test_index", func(t *testing.T) {
		const ownCount = 40
		own := make([]*models.Mock, 0, ownCount)
		for i := 0; i < ownCount; i++ {
			q := fmt.Sprintf("INSERT INTO orders (req_id, kind) VALUES ('550e8400-e29b-41d4-a716-%012d', 'sync')", i+1)
			own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("m-own-%d", i), q, fmt.Sprintf("ans-own-%d", i), base.Add(time.Duration(i)*time.Millisecond), meta, nil))
		}
		exactUUID := "6ba7b810-9dad-41d1-80b4-000000000999"
		qLive := fmt.Sprintf("INSERT INTO orders (req_id, kind) VALUES ('%s', 'sync')", exactUUID)

		// 1. Non-vacuous check: own >=32 mocks alone fit via app-made UUID.
		ownCopy := make([]*models.Mock, len(own))
		for i, m := range own {
			ownCopy[i] = m.ShallowCopy()
		}
		mmAlone := makeConcurrentMM(t, "test-1", ownCopy, nil)
		respAlone, okAlone, _, errAlone := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qLive), mmAlone, dctx)
		if errAlone != nil || !okAlone || okInfo(respAlone) != "ans-own-0" {
			t.Fatalf("own >=32 app-made mocks alone failed to fit: resp=%q ok=%v err=%v", okInfo(respAlone), okAlone, errAlone)
		}

		// 2. With shared EQUAL candidate alongside 40 own drifted mocks: EQUAL shared wins.
		mShared := mkTestMySQLQueryMock(t, "m-shared-eq", qLive, "ans-shared-eq", base.Add(time.Duration(ownCount+5)*time.Millisecond), meta, nil)
		mm := makeConcurrentMM(t, "test-1", own, []*models.Mock{mShared})
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qLive), mm, dctx)
		if err != nil || !ok || okInfo(resp) != "ans-shared-eq" {
			t.Fatalf("EQUAL shared vs own app-made (>=32) = (%q, %v, %v), want ans-shared-eq", okInfo(resp), ok, err)
		}
	})

	t.Run("unclear_token_under_32_and_ge_32", func(t *testing.T) {
		for _, ownCount := range []int{1, 40} {
			name := fmt.Sprintf("own_%d", ownCount)
			t.Run(name, func(t *testing.T) {
				own := make([]*models.Mock, 0, ownCount)
				for i := 0; i < ownCount; i++ {
					q := fmt.Sprintf("INSERT INTO jobs (token, tag) VALUES ('t-old-%d', 'sync')", i+1)
					own = append(own, mkTestMySQLQueryMock(t, fmt.Sprintf("m-u-%d", i), q, fmt.Sprintf("ans-own-%d", i), base.Add(time.Duration(i)*time.Millisecond), meta, nil))
				}
				qLive := "INSERT INTO jobs (token, tag) VALUES ('t-new-99', 'sync')"

				// 1. Non-vacuous check: own Unclear token mock alone fits live 't-new-99'.
				ownCopy := make([]*models.Mock, len(own))
				for i, m := range own {
					ownCopy[i] = m.ShallowCopy()
				}
				mmAlone := makeConcurrentMM(t, "test-1", ownCopy, nil)
				respAlone, okAlone, _, errAlone := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qLive), mmAlone, dctx)
				if errAlone != nil || !okAlone || okInfo(respAlone) != "ans-own-0" {
					t.Fatalf("own Unclear mock alone failed to fit: resp=%q ok=%v err=%v", okInfo(respAlone), okAlone, errAlone)
				}

				// 2. With shared EQUAL candidate alongside own Unclear mock(s): EQUAL shared wins.
				mShared := mkTestMySQLQueryMock(t, "m-shared-eq", qLive, "ans-shared-eq", base.Add(time.Duration(ownCount+5)*time.Millisecond), meta, nil)
				mm := makeConcurrentMM(t, "test-1", own, []*models.Mock{mShared})
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qLive), mm, dctx)
				if err != nil || !ok || okInfo(resp) != "ans-shared-eq" {
					t.Fatalf("EQUAL shared vs own Unclear (ownCount=%d) = (%q, %v, %v), want ans-shared-eq", ownCount, okInfo(resp), ok, err)
				}
			})
		}
	})
}
