package replayer_test

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestR24_SharedPoolExactServingUsesKeyedPerTestLookup verifies that under
// SetExactSharedPool(true) (the --disable-mapping path), MySQL's matcher uses
// PerTestKeyRanger / keyed lookups rather than scanning every per-test mock
// linearly (which caused O(N^2) 60m timeouts on go-memory-load-mysql).
func TestR24_SharedPoolExactServingUsesKeyedPerTestLookup(t *testing.T) {
	const total = 500
	mocks := make([]*models.Mock, 0, total)
	names := make([]string, 0, total)
	ts := diffBase.Add(time.Millisecond)
	for i := 0; i < total; i++ {
		sql := fmt.Sprintf("SELECT id FROM t_%d WHERE id = 1", i)
		name := fmt.Sprintf("mock-q-%d", i)
		mocks = append(mocks, diffMock(name, "c1", []mysql.Request{queryReq(sql)}, ts.Add(time.Duration(i)*time.Millisecond), models.LifetimePerTest, "mocks"))
		names = append(names, name)
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, mocks, models.BaseTime, time.Now().Add(time.Hour))
	mm.SetExactSharedPool(true)
	mm.ServeExactPool(models.PoolKeyNone, names)
	mm.ServeExactTest("test-1", nil)

	ctx, dctx := poolConn("c1")
	target := queryReq("SELECT id FROM t_450 WHERE id = 1")
	resp, ok, examined, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), target, mm, dctx)
	if err != nil || !ok {
		t.Fatalf("MatchExaminedForTest(id=450): ok=%v err=%v", ok, err)
	}
	if resp.Payload != "mock-q-450" {
		t.Fatalf("answered with %q, want mock-q-450", resp.Payload)
	}
	if examined > 10 {
		t.Fatalf("sharedPool keyed lookup examined %d of %d mocks (O(N) linear scan); want <= 10", examined, total)
	}
}
