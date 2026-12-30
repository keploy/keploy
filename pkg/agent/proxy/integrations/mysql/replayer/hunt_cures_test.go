package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func TestMySQL_LegacyInitDBCrossTestAndSchemaIsolation(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	initReq := func(schema string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: uint32(len(schema) + 1), SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_INIT_DB),
				},
				Message: &mysql.InitDBPacket{
					Command: mysql.COM_INIT_DB,
					Schema:  schema,
				},
			},
		}
	}

	// Legacy recording (no explicit lifetime metadata, type="mocks") captured in test-1.
	mInit := nbMock("legacy-initdb-shop", 1, models.LifetimePerTest,
		map[string]string{"connID": "c1", "type": "mocks"},
		t0.Add(1*time.Second), initReq("shop"), nbOKResp("ok-shop", 0))
	mTest2 := nbMock("t2-sel", 2, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop"},
		t0.Add(10*time.Second), nbQueryReq("SELECT 1"), nbOKResp("ok-t2", 0))

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(5 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(8 * time.Second), End: t0.Add(15 * time.Second)},
	})
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range []*models.Mock{mInit, mTest2} {
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	// Open test-2 holds only mTest2; legacy COM_INIT_DB was recorded in test-1.
	mm.SetMocksWithWindow([]*models.Mock{mTest2}, nil, t0.Add(8*time.Second), t0.Add(15*time.Second))
	mm.ServeExactTest("test-2", []*models.Mock{mTest2})
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	dc := &wire.DecodeContext{}
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), initReq("shop"), mm, dc)
	if err != nil || !ok || resp == nil {
		t.Fatalf("legacy COM_INIT_DB same schema in test-2: want served, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
	}

	// Mismatched schema must stay refused.
	if resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), initReq("other_db"), mm, dc); err2 != nil || ok2 || resp2 != nil {
		t.Fatalf("legacy COM_INIT_DB wrong schema: want refused, got ok=%v resp=%v err=%v", ok2, resp2, err2)
	}
}

func TestMySQL_SyntheticSetAutocommitOffRestoresInTxForOwnWrite(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	const writeSQL = "INSERT INTO audit_log (msg) VALUES ('handler-event')"
	setAC0 := nbQueryReq("SET autocommit=0")
	setAC1 := nbQueryReq("SET autocommit=1")

	okInTx := func(info string, lastID uint64) mysql.Response {
		return mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 7, SequenceID: 1},
					Type:   mysql.StatusToString(mysql.OK),
				},
				Message: &mysql.OKPacket{
					Header:       mysql.OK,
					AffectedRows: 1,
					LastInsertID: lastID,
					StatusFlags:  0x0001, // SERVER_STATUS_IN_TRANS (autocommit off)
					Info:         info,
				},
			},
		}
	}

	// Background job write recorded between tests (autocommit on, LastInsertID=7).
	bgWrite := nbMock("bg-audit", 1, models.LifetimeSession,
		map[string]string{"connID": "c-bg", "database": "shop", "scope": "startup"},
		t0.Add(-2*time.Second), nbQueryReq("INSERT INTO audit_log (msg) VALUES ('job-tick')"), nbOKResp("bg-ok", 7))
	// Test-1 recorded SET autocommit=0 + transactional INSERT (IN_TRANS, LastInsertID=41).
	t1Set := nbMock("t1-ac0", 2, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop"},
		t0.Add(1*time.Second), setAC0, okInTx("ac0-ok", 0))
	t1Write := nbMock("t1-audit", 3, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "shop"},
		t0.Add(2*time.Second), nbQueryReq(writeSQL), okInTx("handler-ok", 41))

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(5 * time.Second)},
	})
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range []*models.Mock{bgWrite, t1Set, t1Write} {
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetMocksWithWindow([]*models.Mock{t1Set, t1Write}, []*models.Mock{bgWrite}, t0, t0.Add(5*time.Second))
	mm.ServeExactTest("test-1", []*models.Mock{t1Set, t1Write})
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	// Connection 1 (background job) consumes test-1's recorded SET autocommit=0.
	dcJob := &wire.DecodeContext{Database: "shop"}
	if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), setAC0, mm, dcJob); err != nil || !ok || resp == nil {
		t.Fatalf("job SET autocommit=0 failed: ok=%v err=%v miss=%s", ok, err, miss)
	}

	// Connection 2 (handler) now sends SET autocommit=0 and receives synthetic OK.
	dcHandler := &wire.DecodeContext{Database: "shop"}
	if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), setAC0, mm, dcHandler); err != nil || !ok || resp == nil {
		t.Fatalf("handler synthetic SET autocommit=0 failed: ok=%v err=%v miss=%s", ok, err, miss)
	}
	if !dcHandler.AutocommitOff || !dcHandler.InTx {
		t.Fatalf("after synthetic SET autocommit=0: want AutocommitOff=true InTx=true, got AutocommitOff=%v InTx=%v",
			dcHandler.AutocommitOff, dcHandler.InTx)
	}

	// Handler now executes its own transactional INSERT -> must serve t1Write (LastInsertID=41), not refuse!
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(writeSQL), mm, dcHandler)
	if err != nil || !ok || resp == nil {
		t.Fatalf("handler transactional INSERT after synthetic SET autocommit=0: want served, got ok=%v resp=%v err=%v miss=%s",
			ok, resp, err, miss)
	}
	okPkt, _ := resp.Message.(*mysql.OKPacket)
	if okPkt == nil || okPkt.LastInsertID != 41 {
		t.Fatalf("handler transactional INSERT: want LastInsertID=41, got %+v", okPkt)
	}

	// Synthetic SET autocommit=1 clears AutocommitOff and InTx.
	if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), setAC1, mm, dcHandler); err != nil || !ok || resp == nil {
		t.Fatalf("handler synthetic SET autocommit=1 failed: ok=%v err=%v miss=%s", ok, err, miss)
	}
	if dcHandler.AutocommitOff || dcHandler.InTx {
		t.Fatalf("after synthetic SET autocommit=1: want AutocommitOff=false InTx=false, got AutocommitOff=%v InTx=%v",
			dcHandler.AutocommitOff, dcHandler.InTx)
	}
}

// TestMySQL_SchemaQualifiedQueryIgnoresPooledConnectionDB verifies that a
// query whose referenced tables all carry explicit schema qualifiers (e.g.
// platform.tenants) is served even when a reused pooled connection sits in a
// different recorded database (tenant_b), while unqualified table queries
// across distinct recorded databases remain refused.
func TestMySQL_SchemaQualifiedQueryIgnoresPooledConnectionDB(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	const qualSQL = "SELECT db_name FROM platform.tenants WHERE host = 'a.example'"
	const pingSQL = "SELECT 1"
	const commentPingSQL = "/* health */ SELECT 1"
	const unqualSQL = "SELECT db_name FROM tenants WHERE host = 'a.example'"

	qualMock := nbMock("m-qual-platform", 1, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "platform", "user": "app"},
		t0.Add(time.Second), nbQueryReq(qualSQL), nbOKResp("tenant_a", 0))
	pingMock := nbMock("m-ping-platform", 2, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "platform", "user": "app"},
		t0.Add(1500*time.Millisecond), nbQueryReq(pingSQL), nbOKResp("pong", 0))
	commentPingMock := nbMock("m-cping-platform", 3, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "platform", "user": "app"},
		t0.Add(1700*time.Millisecond), nbQueryReq(commentPingSQL), nbOKResp("pong-c", 0))
	unqualMock := nbMock("m-unqual-platform", 4, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "platform", "user": "app"},
		t0.Add(2*time.Second), nbQueryReq(unqualSQL), nbOKResp("tenant_a", 0))
	tenantBMock := nbMock("m-tenant-b", 5, models.LifetimeSession,
		map[string]string{"connID": "c2", "database": "tenant_b", "user": "app"},
		t0.Add(3*time.Second), nbQueryReq("SELECT id FROM orders WHERE id = 1"), nbOKResp("order_b", 0))

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "tc-schema-qual", Start: t0, End: t0.Add(10 * time.Second)},
	})
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range []*models.Mock{qualMock, pingMock, commentPingMock, unqualMock, tenantBMock} {
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	own := []*models.Mock{qualMock, pingMock, commentPingMock, unqualMock}
	mm.SetMocksWithWindow(own, []*models.Mock{tenantBMock}, t0, t0.Add(10*time.Second))
	mm.ServeExactTest("tc-schema-qual", own)

	// Reused pooled connection currently sits in tenant_b (another recorded DB).
	dc := &wire.DecodeContext{Database: "tenant_b", Username: "app"}

	// Schema-qualified query MUST be served from qualMock despite USE tenant_b.
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(qualSQL), mm, dc)
	if err != nil || !ok || resp == nil {
		t.Fatalf("schema-qualified query under USE tenant_b: want served, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
	}

	// Table-less pool checks (with or without leading comment) MUST also be served despite USE tenant_b.
	respPing, okPing, missPing, errPing := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(pingSQL), mm, dc)
	if errPing != nil || !okPing || respPing == nil {
		t.Fatalf("table-less SELECT 1 under USE tenant_b: want served, got ok=%v resp=%v err=%v miss=%s", okPing, respPing, errPing, missPing)
	}
	respCPing, okCPing, missCPing, errCPing := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(commentPingSQL), mm, dc)
	if errCPing != nil || !okCPing || respCPing == nil {
		t.Fatalf("comment-prefixed SELECT 1 under USE tenant_b: want served, got ok=%v resp=%v err=%v miss=%s", okCPing, respCPing, errCPing, missCPing)
	}

	// Unqualified query on tenant_b MUST still be refused against platform recording.
	if resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(unqualSQL), mm, dc); err2 != nil || ok2 {
		t.Fatalf("unqualified query across recorded DBs must stay refused, got ok=%v resp=%v err=%v", ok2, resp2, err2)
	}
}

// TestMySQL_OutsideBetweenTestsReadPrefersCurrentGapOverStartup verifies that
// an outside-of-test read arriving after test 2 has ended selects the gap-2
// recording rather than the app start-up recording for both prepared
// (COM_STMT_EXECUTE) and text (COM_QUERY) reads.
func TestMySQL_OutsideBetweenTestsReadPrefersCurrentGapOverStartup(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	w1Start, w1End := base.Add(10*time.Second), base.Add(15*time.Second)
	w2Start, w2End := base.Add(20*time.Second), base.Add(25*time.Second)
	w3Start, w3End := base.Add(35*time.Second), base.Add(40*time.Second)

	t.Run("prepared_execute", func(t *testing.T) {
		const sqlText = "SELECT value FROM settings WHERE name = ?"
		params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "limits"}}

		r0 := mkAutoLearnExecMockWithAuth("r0-startup", sqlText, params, 100, base.Add(1*time.Second), "shop", "app")
		r0.TestModeInfo.Lifetime = models.LifetimeSession
		r2 := mkAutoLearnExecMockWithAuth("r2-gap2", sqlText, params, 200, base.Add(28*time.Second), "shop", "app")
		r2.TestModeInfo.Lifetime = models.LifetimeSession

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "t1", Start: w1Start, End: w1End},
			{TestCase: "t2", Start: w2Start, End: w2End},
			{TestCase: "t3", Start: w3Start, End: w3End},
		})
		pool := []*models.Mock{r0, r2}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range pool {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, pool, models.BaseTime, w3End)
		mm.ServeExactPool("startup", []string{r0.Name, r2.Name})

		req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, params, "shop", "app")
		// 1. Start-up (before t1): must pick r0 (100).
		resp0, ok0, miss0, err0 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
		if err0 != nil || !ok0 || okRowsOf(resp0) != 100 {
			t.Fatalf("startup prepared read: want r0(100), got ok=%v rows=%d err=%v miss=%s", ok0, okRowsOf(resp0), err0, miss0)
		}

		// 2. Run t1 and t2, then close t2 into gap 2.
		mm.ServeExactTest("t1", nil)
		mm.ServeExactPool("gap1", []string{r0.Name, r2.Name})
		mm.ServeExactTest("t2", nil)
		mm.ServeExactPool("gap2", []string{r0.Name, r2.Name})

		// 3. Gap after t2: must pick r2 (200), NOT r0 (100).
		resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
		if err2 != nil || !ok2 || okRowsOf(resp2) != 200 {
			t.Fatalf("gap-2 prepared read: want r2(200), got ok=%v rows=%d err=%v miss=%s", ok2, okRowsOf(resp2), err2, miss2)
		}

		// 4. Extra poll in gap 2 after both r0 and r2 are used: must stay on r2 (200), NOT revert to r0 (100).
		resp3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
		if err3 != nil || !ok3 || okRowsOf(resp3) != 200 {
			t.Fatalf("extra gap-2 prepared read: want r2(200), got ok=%v rows=%d err=%v miss=%s", ok3, okRowsOf(resp3), err3, miss3)
		}
	})

	t.Run("prepared_execute_leftover_startup_does_not_beat_gap2", func(t *testing.T) {
		const sqlText = "SELECT value FROM settings WHERE name = ?"
		params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "limits"}}

		r0a := mkAutoLearnExecMockWithAuth("r0a-startup", sqlText, params, 100, base.Add(1*time.Second), "shop", "app")
		r0a.TestModeInfo.Lifetime = models.LifetimeSession
		r0b := mkAutoLearnExecMockWithAuth("r0b-startup", sqlText, params, 100, base.Add(2*time.Second), "shop", "app")
		r0b.TestModeInfo.Lifetime = models.LifetimeSession
		r2 := mkAutoLearnExecMockWithAuth("r2-gap2", sqlText, params, 200, base.Add(28*time.Second), "shop", "app")
		r2.TestModeInfo.Lifetime = models.LifetimeSession

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "t1", Start: w1Start, End: w1End},
			{TestCase: "t2", Start: w2Start, End: w2End},
			{TestCase: "t3", Start: w3Start, End: w3End},
		})
		pool := []*models.Mock{r0a, r0b, r2}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range pool {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, pool, models.BaseTime, w3End)
		mm.ServeExactPool("startup", []string{r0a.Name, r0b.Name})

		req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, params, "shop", "app")
		// Only 1 poll at start-up leaves r0b unused.
		resp0, ok0, miss0, err0 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
		if err0 != nil || !ok0 || okRowsOf(resp0) != 100 {
			t.Fatalf("startup prepared read: want r0a(100), got ok=%v rows=%d err=%v miss=%s", ok0, okRowsOf(resp0), err0, miss0)
		}

		mm.ServeExactTest("t1", nil)
		mm.ServeExactPool("gap1", []string{r0a.Name, r0b.Name})
		mm.ServeExactTest("t2", nil)
		mm.ServeExactPool("gap2", []string{r0a.Name, r0b.Name, r2.Name})

		// After t2, unused gap-2 recording r2(200) must beat leftover unused start-up r0b(100).
		resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
		if err2 != nil || !ok2 || okRowsOf(resp2) != 200 {
			t.Fatalf("gap-2 prepared read with leftover startup: want r2(200), got ok=%v rows=%d err=%v miss=%s", ok2, okRowsOf(resp2), err2, miss2)
		}

		// Second poll in gap 2 (Run B): used gap-2 r2(200) must still beat leftover unused start-up r0b(100).
		resp3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
		if err3 != nil || !ok3 || okRowsOf(resp3) != 200 {
			t.Fatalf("second gap-2 prepared read with leftover startup: want r2(200), got ok=%v rows=%d err=%v miss=%s", ok3, okRowsOf(resp3), err3, miss3)
		}
	})

	t.Run("prepared_execute_fast_replay_skips_early_gap_for_recent_gap", func(t *testing.T) {
		// Run A: recorded gap1=100, gap2=200, gap3=200; live first poll after start-up lands in gap3 -> want 200.
		const sqlText = "SELECT value FROM settings WHERE name = ?"
		params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "limits"}}

		g1 := mkAutoLearnExecMockWithAuth("r-g1", sqlText, params, 100, base.Add(17*time.Second), "shop", "app")
		g1.TestModeInfo.Lifetime = models.LifetimeSession
		g2 := mkAutoLearnExecMockWithAuth("r-g2", sqlText, params, 200, base.Add(28*time.Second), "shop", "app")
		g2.TestModeInfo.Lifetime = models.LifetimeSession
		g3 := mkAutoLearnExecMockWithAuth("r-g3", sqlText, params, 200, base.Add(42*time.Second), "shop", "app")
		g3.TestModeInfo.Lifetime = models.LifetimeSession

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "t1", Start: w1Start, End: w1End},
			{TestCase: "t2", Start: w2Start, End: w2End},
			{TestCase: "t3", Start: w3Start, End: w3End},
		})
		pool := []*models.Mock{g1, g2, g3}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range pool {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, pool, models.BaseTime, w3End)

		mm.ServeExactTest("t1", nil)
		mm.ServeExactPool("gap1", []string{g1.Name})
		mm.ServeExactTest("t2", nil)
		mm.ServeExactPool("gap2", []string{g1.Name, g2.Name})
		mm.ServeExactTest("t3", nil)
		mm.ServeExactPool("gap3", []string{g1.Name, g2.Name, g3.Name})

		req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, params, "shop", "app")
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
		if err != nil || !ok || okRowsOf(resp) != 200 {
			t.Fatalf("gap-3 prepared read skipping gap1/gap2: want 200, got ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
		}
	})

	t.Run("text_query", func(t *testing.T) {
		const sqlText = "SELECT value FROM settings WHERE name = 'limits'"

		r0 := mkAutoLearnQueryMock("q0-startup", sqlText, 100, base.Add(1*time.Second))
		r0.Spec.Metadata["database"] = "shop"
		r0.TestModeInfo.Lifetime = models.LifetimeSession
		r2 := mkAutoLearnQueryMock("q2-gap2", sqlText, 200, base.Add(28*time.Second))
		r2.Spec.Metadata["database"] = "shop"
		r2.TestModeInfo.Lifetime = models.LifetimeSession

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "t1", Start: w1Start, End: w1End},
			{TestCase: "t2", Start: w2Start, End: w2End},
			{TestCase: "t3", Start: w3Start, End: w3End},
		})
		pool := []*models.Mock{r0, r2}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range pool {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, pool, models.BaseTime, w3End)
		mm.ServeExactPool("startup", []string{r0.Name, r2.Name})

		req, dctx := mkAutoLearnQueryLive(sqlText)
		dctx.Database = "shop"
		resp0, ok0, miss0, err0 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
		if err0 != nil || !ok0 || okRowsOf(resp0) != 100 {
			t.Fatalf("startup text read: want r0(100), got ok=%v rows=%d err=%v miss=%s", ok0, okRowsOf(resp0), err0, miss0)
		}

		mm.ServeExactTest("t1", nil)
		mm.ServeExactPool("gap1", []string{r0.Name, r2.Name})
		mm.ServeExactTest("t2", nil)
		mm.ServeExactPool("gap2", []string{r0.Name, r2.Name})

		resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
		if err2 != nil || !ok2 || okRowsOf(resp2) != 200 {
			t.Fatalf("gap-2 text read: want r2(200), got ok=%v rows=%d err=%v miss=%s", ok2, okRowsOf(resp2), err2, miss2)
		}
	})

	t.Run("lagging_poller_keeps_recorded_unused_order_prepared_and_text", func(t *testing.T) {
		// Recorded: pending(1) and running(2) in gap after t1, done(3) in gap after t2.
		// Replayed: 1 poll in gap1 -> pending(1), 1 poll in gap2 -> running(2), 1 poll in gap3 -> done(3).
		for _, isText := range []bool{false, true} {
			name := "prepared"
			if isText {
				name = "text"
			}
			t.Run(name, func(t *testing.T) {
				const prepSQL = "SELECT status FROM export_job WHERE id = ?"
				const textSQL = "SELECT status FROM export_job WHERE id = 7"
				params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)}}
				mk := func(id string, rows uint64, ts time.Time) *models.Mock {
					var m *models.Mock
					if isText {
						m = mkAutoLearnQueryMock(id, textSQL, rows, ts)
						m.Spec.Metadata["database"] = "shop"
					} else {
						m = mkAutoLearnExecMockWithAuth(id, prepSQL, params, rows, ts, "shop", "app")
					}
					m.TestModeInfo.Lifetime = models.LifetimeSession
					return m
				}
				mPending := mk("m-poll-pending", 1, base.Add(16*time.Second))
				mRunning := mk("m-poll-running", 2, base.Add(18*time.Second))
				mDone := mk("m-poll-done", 3, base.Add(28*time.Second))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "t1", Start: w1Start, End: w1End},
					{TestCase: "t2", Start: w2Start, End: w2End},
					{TestCase: "t3", Start: w3Start, End: w3End},
				})
				pool := []*models.Mock{mPending, mRunning, mDone}
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range pool {
						if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetMocksWithWindow(nil, pool, models.BaseTime, w3End)
				var req mysql.Request
				var dctx *wire.DecodeContext
				if isText {
					req, dctx = mkAutoLearnQueryLive(textSQL)
					dctx.Database = "shop"
				} else {
					req, dctx = mkAutoLearnExecLiveWithAuth(1, prepSQL, params, "shop", "app")
				}

				mm.ServeExactTest("t1", nil)
				mm.ServeExactPool("gap1", []string{mPending.Name, mRunning.Name})
				r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
				if err1 != nil || !ok1 || okRowsOf(r1) != 1 {
					t.Fatalf("%s gap1: want pending(1), got ok=%v rows=%d err=%v miss=%s", name, ok1, okRowsOf(r1), err1, miss1)
				}

				mm.ServeExactTest("t2", nil)
				mm.ServeExactPool("gap2", []string{mPending.Name, mRunning.Name, mDone.Name})
				r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
				// present pause (gap2 = done(3)) is preferred over
				// unused leftovers from an earlier pause (gap1 = running(2)).
				if err2 != nil || !ok2 || okRowsOf(r2) != 3 {
					t.Fatalf("%s gap2: want present-pause done(3), got ok=%v rows=%d err=%v miss=%s", name, ok2, okRowsOf(r2), err2, miss2)
				}

				mm.ServeExactTest("t3", nil)
				mm.ServeExactPool("gap3", []string{mPending.Name, mRunning.Name, mDone.Name})
				r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
				if err3 != nil || !ok3 || okRowsOf(r3) != 3 {
					t.Fatalf("%s gap3: want done(3), got ok=%v rows=%d err=%v miss=%s", name, ok3, okRowsOf(r3), err3, miss3)
				}
			})
		}
	})

	t.Run("lagging_poller_far_apart_t1_t5_t9_advances_unused_before_used", func(t *testing.T) {
		for _, isText := range []bool{false, true} {
			mode := "prepared"
			if isText {
				mode = "text"
			}
			t.Run(mode, func(t *testing.T) {
				const prepSQL = "SELECT status FROM export_job WHERE id = ?"
				const textSQL = "SELECT status FROM export_job WHERE id = 7"
				params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)}}
				var wins []models.TestWindow
				for i := 1; i <= 9; i++ {
					s := base.Add(time.Duration(i*10) * time.Second)
					wins = append(wins, models.TestWindow{TestCase: fmt.Sprintf("t%d", i), Start: s, End: s.Add(5 * time.Second)})
				}
				mk := func(id string, rows uint64, ts time.Time) *models.Mock {
					var m *models.Mock
					if isText {
						m = mkAutoLearnQueryMock(id, textSQL, rows, ts)
						m.Spec.Metadata["database"] = "shop"
					} else {
						m = mkAutoLearnExecMockWithAuth(id, prepSQL, params, rows, ts, "shop", "app")
					}
					m.TestModeInfo.Lifetime = models.LifetimeSession
					return m
				}
				mPending := mk("m-far-pending", 1, base.Add(16*time.Second))
				mRunning := mk("m-far-running", 2, base.Add(18*time.Second))
				mDone := mk("m-far-done", 3, base.Add(28*time.Second))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SeedRecordedWindows(wins)
				pool := []*models.Mock{mPending, mRunning, mDone}
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range pool {
						if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetMocksWithWindow(nil, pool, models.BaseTime, base.Add(100*time.Second))
				var req mysql.Request
				var dctx *wire.DecodeContext
				if isText {
					req, dctx = mkAutoLearnQueryLive(textSQL)
					dctx.Database = "shop"
				} else {
					req, dctx = mkAutoLearnExecLiveWithAuth(1, prepSQL, params, "shop", "app")
				}

				mm.ServeExactTest("t1", nil)
				mm.ServeExactPool("gap1", []string{mPending.Name, mRunning.Name})
				if r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err1 != nil || !ok1 || okRowsOf(r1) != 1 {
					t.Fatalf("%s gap1: want pending(1), got ok=%v rows=%d err=%v miss=%s", mode, ok1, okRowsOf(r1), err1, miss1)
				}
				for i := 2; i <= 5; i++ {
					mm.ServeExactTest(fmt.Sprintf("t%d", i), nil)
					mm.ServeExactPool(fmt.Sprintf("gap%d", i), []string{mPending.Name, mRunning.Name, mDone.Name})
				}
				if r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err2 != nil || !ok2 || okRowsOf(r2) != 2 {
					t.Fatalf("%s gap5: want running(2) not used pending(1), got ok=%v rows=%d err=%v miss=%s", mode, ok2, okRowsOf(r2), err2, miss2)
				}
				for i := 6; i <= 9; i++ {
					mm.ServeExactTest(fmt.Sprintf("t%d", i), nil)
					mm.ServeExactPool(fmt.Sprintf("gap%d", i), []string{mPending.Name, mRunning.Name, mDone.Name})
				}
				if r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err3 != nil || !ok3 || okRowsOf(r3) != 3 {
					t.Fatalf("%s gap9: want done(3), got ok=%v rows=%d err=%v miss=%s", mode, ok3, okRowsOf(r3), err3, miss3)
				}
			})
		}
	})

	t.Run("extra_gap2_and_gap3_polls_repeat_newest_200_never_older_100_or_150", func(t *testing.T) {
		for _, isText := range []bool{false, true} {
			mode := "prepared"
			if isText {
				mode = "text"
			}
			t.Run(mode, func(t *testing.T) {
				const prepSQL = "SELECT value FROM settings WHERE name = ?"
				const textSQL = "SELECT value FROM settings WHERE name = 'limits'"
				params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "limits"}}
				mk := func(id string, rows uint64, ts time.Time) *models.Mock {
					var m *models.Mock
					if isText {
						m = mkAutoLearnQueryMock(id, textSQL, rows, ts)
						m.Spec.Metadata["database"] = "shop"
					} else {
						m = mkAutoLearnExecMockWithAuth(id, prepSQL, params, rows, ts, "shop", "app")
					}
					m.TestModeInfo.Lifetime = models.LifetimeSession
					return m
				}
				r0 := mk("poll-start", 100, base.Add(1*time.Second))
				r1 := mk("poll-gap1", 150, base.Add(17*time.Second))
				r2 := mk("poll-gap2", 200, base.Add(28*time.Second))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "t1", Start: w1Start, End: w1End},
					{TestCase: "t2", Start: w2Start, End: w2End},
					{TestCase: "t3", Start: w3Start, End: w3End},
				})
				pool := []*models.Mock{r0, r1, r2}
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range pool {
						if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetMocksWithWindow(nil, pool, models.BaseTime, w3End.Add(10*time.Second))
				mm.ServeExactPool("startup", []string{r0.Name})

				var req mysql.Request
				var dctx *wire.DecodeContext
				if isText {
					req, dctx = mkAutoLearnQueryLive(textSQL)
					dctx.Database = "shop"
				} else {
					req, dctx = mkAutoLearnExecLiveWithAuth(1, prepSQL, params, "shop", "app")
				}
				if resp0, ok0, _, err0 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err0 != nil || !ok0 || okRowsOf(resp0) != 100 {
					t.Fatalf("%s startup: want 100, got ok=%v rows=%d err=%v", mode, ok0, okRowsOf(resp0), err0)
				}
				mm.ServeExactTest("t1", nil)
				mm.ServeExactPool("gap1", []string{r0.Name, r1.Name})
				if resp1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err1 != nil || !ok1 || okRowsOf(resp1) != 150 {
					t.Fatalf("%s gap1: want 150, got ok=%v rows=%d err=%v", mode, ok1, okRowsOf(resp1), err1)
				}
				mm.ServeExactTest("t2", nil)
				mm.ServeExactPool("gap2", []string{r0.Name, r1.Name, r2.Name})
				if resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err2 != nil || !ok2 || okRowsOf(resp2) != 200 {
					t.Fatalf("%s gap2 first poll: want 200, got ok=%v rows=%d err=%v", mode, ok2, okRowsOf(resp2), err2)
				}
				// Extra poll in gap2: both gap1(150) and gap2(200) are used; MUST return 200, never 150.
				if resp3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err3 != nil || !ok3 || okRowsOf(resp3) != 200 {
					t.Fatalf("%s gap2 extra poll: want 200 (not gap1 150), got ok=%v rows=%d err=%v", mode, ok3, okRowsOf(resp3), err3)
				}
				// Poll in gap3 (no gap3 recording): MUST repeat newest 200, never wrap back to 100 or 150.
				mm.ServeExactTest("t3", nil)
				mm.ServeExactPool("gap3", []string{r0.Name, r1.Name, r2.Name})
				if resp4, ok4, _, err4 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err4 != nil || !ok4 || okRowsOf(resp4) != 200 {
					t.Fatalf("%s gap3 poll: want 200 (not startup 100 or gap1 150), got ok=%v rows=%d err=%v", mode, ok4, okRowsOf(resp4), err4)
				}
				// Background poll arriving right after the next test's window opens
				// (test owns no recording for it): MUST still get newest 200, never 100.
				mm.ServeExactBackground(models.RecordedWithS12Routing, []string{r0.Name, r1.Name, r2.Name}, nil)
				mm.ServeExactTest("t4", nil)
				if resp5, ok5, _, err5 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err5 != nil || !ok5 || okRowsOf(resp5) != 200 {
					t.Fatalf("%s poll after t4 window opens: want 200 (not startup 100), got ok=%v rows=%d err=%v", mode, ok5, okRowsOf(resp5), err5)
				}
			})
		}
	})

	t.Run("outside_poll_after_t3_never_serves_leftover_t2_off_repeats_t3_on", func(t *testing.T) {
		for _, isText := range []bool{false, true} {
			mode := "prepared"
			if isText {
				mode = "text"
			}
			t.Run(mode, func(t *testing.T) {
				const prepSQL = "SELECT answer FROM flags WHERE id = ?"
				const textSQL = "SELECT answer FROM flags WHERE id = 1"
				params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)}}
				mk := func(id string, rows uint64, ts time.Time) *models.Mock {
					var m *models.Mock
					if isText {
						m = mkAutoLearnQueryMock(id, textSQL, rows, ts)
						m.Spec.Metadata["database"] = "shop"
					} else {
						m = mkAutoLearnExecMockWithAuth(id, prepSQL, params, rows, ts, "shop", "app")
					}
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					return m
				}
				// Recorded: t2 reads flag twice (off=10, off=10); t3 reads flag once (on=20).
				mOff1 := mk("flag-t2-off-1", 10, w2Start.Add(1*time.Second))
				mOff2 := mk("flag-t2-off-2", 10, w2Start.Add(2*time.Second))
				mOn := mk("flag-t3-on", 20, w3Start.Add(1*time.Second))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "t1", Start: w1Start, End: w1End},
					{TestCase: "t2", Start: w2Start, End: w2End},
					{TestCase: "t3", Start: w3Start, End: w3End},
				})
				all := []*models.Mock{mOff1, mOff2, mOn}
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range all {
						if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetMocksWithWindow(all, nil, models.BaseTime, w3End.Add(10*time.Second))

				var req mysql.Request
				var dctx *wire.DecodeContext
				if isText {
					req, dctx = mkAutoLearnQueryLive(textSQL)
					dctx.Database = "shop"
				} else {
					req, dctx = mkAutoLearnExecLiveWithAuth(1, prepSQL, params, "shop", "app")
				}

				// Replay t2 reads only ONCE -> mOff2 stays unused.
				mm.ServeExactTest("t2", []*models.Mock{mOff1, mOff2})
				if r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err2 != nil || !ok2 || okRowsOf(r2) != 10 {
					t.Fatalf("%s t2: want off(10), got ok=%v rows=%d err=%v miss=%s", mode, ok2, okRowsOf(r2), err2, miss2)
				}
				// Replay t3 reads on(20).
				mm.ServeExactTest("t3", []*models.Mock{mOn})
				if r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err3 != nil || !ok3 || okRowsOf(r3) != 20 {
					t.Fatalf("%s t3: want on(20), got ok=%v rows=%d err=%v miss=%s", mode, ok3, okRowsOf(r3), err3, miss3)
				}
				// Gap after t3: even if leftover mOff2 is still visible in the outside pool,
				// background poll MUST NOT get old off(10); it MUST repeat newest on(20).
				mm.ServeExactPool("gap3", []string{mOff2.Name})
				if rGap, okGap, missGap, errGap := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); errGap != nil || !okGap || okRowsOf(rGap) != 20 {
					t.Fatalf("%s gap after t3: want newest on(20), never leftover t2 off(10), got ok=%v rows=%d err=%v miss=%s", mode, okGap, okRowsOf(rGap), errGap, missGap)
				}
			})
		}
	})

	t.Run("worker_wait_until_ready_startup_and_in_test_and_sequential_writes", func(t *testing.T) {
		for _, isText := range []bool{false, true} {
			mode := "prepared"
			if isText {
				mode = "text"
			}
			t.Run(mode, func(t *testing.T) {
				const prepSQL = "SELECT ready FROM status WHERE id = ?"
				const textSQL = "SELECT ready FROM status WHERE id = 1"
				params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)}}
				mk := func(id string, rows uint64, ts time.Time) *models.Mock {
					var m *models.Mock
					if isText {
						m = mkAutoLearnQueryMock(id, textSQL, rows, ts)
						m.Spec.Metadata["database"] = "shop"
					} else {
						m = mkAutoLearnExecMockWithAuth(id, prepSQL, params, rows, ts, "shop", "app")
					}
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					return m
				}
				w1 := mk("wk-ready-1", 1, base.Add(1*time.Second))
				w2 := mk("wk-ready-2", 2, base.Add(2*time.Second))
				w3 := mk("wk-ready-3", 3, base.Add(3*time.Second))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "t1", Start: w1Start, End: w1End},
				})
				all := []*models.Mock{w1, w2, w3}
				mm.SetMocksWithWindow(all, nil, models.BaseTime, w1End.Add(10*time.Second))
				mm.ServeExactWorker([]string{w1.Name, w2.Name, w3.Name})
				mm.ServeExactPool("", nil)

				var req mysql.Request
				var dctx *wire.DecodeContext
				if isText {
					req, dctx = mkAutoLearnQueryLive(textSQL)
					dctx.Database = "shop"
				} else {
					req, dctx = mkAutoLearnExecLiveWithAuth(1, prepSQL, params, "shop", "app")
				}

				for i, want := range []uint64{1, 2, 3} {
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
					if err != nil || !ok || okRowsOf(resp) != want {
						t.Fatalf("%s worker startup %d: want %d, got ok=%v rows=%d err=%v miss=%s", mode, i+1, want, ok, okRowsOf(resp), err, miss)
					}
				}
				// Inside test t1 (which did not record this read): MUST get newest ready(3), never 1.
				mm.ServeExactBackground(models.RecordedWithS12Routing, nil, []string{w1.Name, w2.Name, w3.Name})
				mm.ServeExactTest("t1", nil)
				if respIn, okIn, missIn, errIn := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); errIn != nil || !okIn || okRowsOf(respIn) != 3 {
					t.Fatalf("%s worker read inside unrecording t1: want 3, got ok=%v rows=%d err=%v miss=%s", mode, okIn, okRowsOf(respIn), errIn, missIn)
				}
			})
		}

		// Two sequential identical pure-OK worker text writes at app start advance 1 -> 2.
		const writeSQL = "UPDATE leases SET seen = 1 WHERE worker = 'boot'"
		ww1 := mkAutoLearnQueryMock("wk-write-1", writeSQL, 1, base.Add(1*time.Second))
		ww1.Spec.Metadata["database"] = "shop"
		ww1.TestModeInfo.Lifetime = models.LifetimePerTest
		ww2 := mkAutoLearnQueryMock("wk-write-2", writeSQL, 2, base.Add(2*time.Second))
		ww2.Spec.Metadata["database"] = "shop"
		ww2.TestModeInfo.Lifetime = models.LifetimePerTest
		mmW := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmW.Close)
		mmW.SetExactMatching(true)
		mmW.SetMocksWithWindow([]*models.Mock{ww1, ww2}, nil, models.BaseTime, base.Add(30*time.Second))
		mmW.ServeExactWorker([]string{ww1.Name, ww2.Name})
		mmW.ServeExactPool("", nil)
		reqW, dcW := mkAutoLearnQueryLive(writeSQL)
		dcW.Database = "shop"
		for i, want := range []uint64{1, 2} {
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW, mmW, dcW)
			if err != nil || !ok || okRowsOf(resp) != want {
				t.Fatalf("worker text write %d: want %d, got ok=%v rows=%d err=%v miss=%s", i+1, want, ok, okRowsOf(resp), err, miss)
			}
		}
	})
}

// TestMySQL_SoleOwnCallRefusesStatusChangeAndAllowsCalendarSlashPrefix verifies
// that changed status/enum words (PAID->FAILED, PAID->SHIPPED, OPEN->CLOSED)
// are never served by the sole-own-call door, while calendar weekday prefixes
// (Friday/summary -> Saturday/summary) and opaque colon codes (user:x7k2m9qa)
// are not falsely refused as identity-prefix changes.
func TestMySQL_SoleOwnCallRefusesStatusChangeAndAllowsCalendarSlashPrefix(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC) // Friday
	winStart := t0.Add(-time.Second)
	winEnd := t0.Add(time.Minute)
	otherAt := t0.Add(5 * time.Minute)
	replaySat := t0.Add(24 * time.Hour) // Saturday

	t.Run("status_write_paid_to_failed_and_shipped_refused", func(t *testing.T) {
		const prep = "UPDATE orders SET status = ? WHERE id = ?"
		m1 := mkAutoLearnExecMockWithAuth("m-st-1", prep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "PAID"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)},
		}, 1, t0, "shop", "app")
		m2 := mkAutoLearnExecMockWithAuth("m-st-2", prep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "SHIPPED"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)},
		}, 2, otherAt, "shop", "app")

		for _, liveStatus := range []string{"FAILED", "SHIPPED"} {
			mm := setupSoleOwnWriteManager(t, "tc-status-w-"+liveStatus, []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)
			req, dctx := mkAutoLearnExecLiveWithAuth(1, prep, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: liveStatus},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)},
			}, "shop", "app")
			if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil); err != nil || ok {
				t.Fatalf("status write PAID->%s must be refused, got ok=%v err=%v", liveStatus, ok, err)
			}
		}
	})

	t.Run("status_read_open_to_closed_refused", func(t *testing.T) {
		const q1 = "SELECT id FROM orders WHERE status = 'OPEN'"
		const q2 = "SELECT id FROM orders WHERE status = 'PENDING'"
		const qLive = "SELECT id FROM orders WHERE status = 'CLOSED'"
		m1 := mkAutoLearnQueryMock("m-sr-1", q1, 10, t0)
		m2 := mkAutoLearnQueryMock("m-sr-2", q2, 20, otherAt)
		mm := setupSoleOwnWriteManager(t, "tc-status-r", []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)
		req, dctx := mkAutoLearnQueryLive(qLive)
		if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil); err != nil || ok {
			t.Fatalf("status read OPEN->CLOSED must be refused, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("calendar_weekday_slash_prefix_not_refused_as_identity", func(t *testing.T) {
		const prep = "INSERT INTO reports (slug, team) VALUES (?, ?)"
		m1 := mkAutoLearnExecMockWithAuth("m-day-1", prep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "Friday/summary"},
			{Type: uint16(mysql.FieldTypeString), Value: "core"},
		}, 11, t0, "shop", "app")
		mm := setupSoleOwnWriteManager(t, "tc-weekday-slash", []*models.Mock{m1}, []*models.Mock{m1}, nil, winStart, winEnd, nil)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replaySat, true })
		req, dctx := mkAutoLearnExecLiveWithAuth(1, prep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "Saturday/summary"},
			{Type: uint16(mysql.FieldTypeString), Value: "core"},
		}, "shop", "app")
		resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil)
		if err != nil || !ok || okRowsOf(resp) != 11 {
			t.Fatalf("Friday/summary -> Saturday/summary must be served (11), got ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
		}
	})

	t.Run("camelCase_orderStatus_lowercase_change_refused", func(t *testing.T) {
		const prep = "UPDATE orders SET orderStatus = ? WHERE id = ?"
		m1 := mkAutoLearnExecMockWithAuth("m-cst-1", prep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paid"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)},
		}, 1, t0, "shop", "app")
		m2 := mkAutoLearnExecMockWithAuth("m-cst-2", prep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "shipped"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)},
		}, 2, otherAt, "shop", "app")
		mm := setupSoleOwnWriteManager(t, "tc-camel-status", []*models.Mock{m1, m2}, []*models.Mock{m1}, nil, winStart, winEnd, nil)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, prep, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "failed"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)},
		}, "shop", "app")
		if _, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil); err != nil || ok {
			t.Fatalf("camelCase orderStatus paid->failed must be refused, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("timezone_and_prefixed_nanoid_served_not_refused", func(t *testing.T) {
		const tzPrep = "INSERT INTO schedules (name, timezone) VALUES (?, ?)"
		for _, liveTZ := range []string{"Europe/Berlin", "Etc/UTC"} {
			mTZ := mkAutoLearnExecMockWithAuth("m-tz-1", tzPrep, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "nightly"},
				{Type: uint16(mysql.FieldTypeString), Value: "Asia/Kolkata"},
			}, 13, t0, "shop", "app")
			mm := setupSoleOwnWriteManager(t, "tc-tz-"+liveTZ, []*models.Mock{mTZ}, []*models.Mock{mTZ}, nil, winStart, winEnd, nil)
			req, dctx := mkAutoLearnExecLiveWithAuth(1, tzPrep, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "nightly"},
				{Type: uint16(mysql.FieldTypeString), Value: liveTZ},
			}, "shop", "app")
			resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil)
			if err != nil || !ok || okRowsOf(resp) != 13 {
				t.Fatalf("timezone Asia/Kolkata -> %s must be served (13), got ok=%v rows=%d err=%v miss=%s", liveTZ, ok, okRowsOf(resp), err, miss)
			}
		}

		const audPrep = "INSERT INTO audits (team, subject) VALUES (?, ?)"
		for _, pair := range [][2]string{
			{"user:V1StGXR8_Z5jdHi6B-myT", "user:W2TuHYS9_A6keIj7C-nzU"},
			{"user:x7k2m9qa", "user:m4p8n2zc"},
		} {
			mAud := mkAutoLearnExecMockWithAuth("m-aud-1", audPrep, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "core"},
				{Type: uint16(mysql.FieldTypeString), Value: pair[0]},
			}, 15, t0, "shop", "app")
			mm := setupSoleOwnWriteManager(t, "tc-aud-"+pair[0], []*models.Mock{mAud}, []*models.Mock{mAud}, nil, winStart, winEnd, nil)
			req, dctx := mkAutoLearnExecLiveWithAuth(1, audPrep, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "core"},
				{Type: uint16(mysql.FieldTypeString), Value: pair[1]},
			}, "shop", "app")
			resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, nil)
			if err != nil || !ok || okRowsOf(resp) != 15 {
				t.Fatalf("prefixed opaque id %s -> %s must be served (15), got ok=%v rows=%d err=%v miss=%s", pair[0], pair[1], ok, okRowsOf(resp), err, miss)
			}
		}
	})
}

// TestMySQL_OutsideSecondLookProperty200ChangedRequests verifies across 200
// changed outside-of-test text and prepared requests (unrecorded tables, keys,
// columns, extra/missing clauses, and shifted literals) that strict matching
// never serves a request that released matching (ExactMatching=false) misses.
func TestMySQL_OutsideSecondLookProperty200ChangedRequests(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	recQuery := mkAutoLearnQueryMock("m-prop-q1", "SELECT name FROM customers WHERE id = 101 AND region = 'us'", 1, base.Add(time.Second))
	recQuery.Spec.Metadata["database"] = "shop"
	recQuery.TestModeInfo.Lifetime = models.LifetimeSession

	recExec := mkAutoLearnExecMockWithAuth("m-prop-e1", "SELECT balance FROM accounts WHERE id = ? AND currency = ?", []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(501)},
		{Type: uint16(mysql.FieldTypeString), Value: "USD"},
	}, 2, base.Add(2*time.Second), "shop", "app")
	recExec.TestModeInfo.Lifetime = models.LifetimeSession

	mkMgr := func(exact bool) *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(exact)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "t1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		})
		pool := []*models.Mock{recQuery.ShallowCopy(), recExec.ShallowCopy()}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range pool {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, pool, models.BaseTime, base.Add(15*time.Second))
		if exact {
			mm.ServeExactPool("startup", []string{recQuery.Name, recExec.Name})
		}
		return mm
	}

	// 100 changed text queries + 100 changed prepared executes = 200 cases.
	for i := 0; i < 100; i++ {
		var sqlText string
		switch i % 5 {
		case 0:
			sqlText = fmt.Sprintf("SELECT name FROM customers WHERE id = %d AND region = 'us'", 1000+i)
		case 1:
			sqlText = fmt.Sprintf("SELECT name FROM unrecorded_tbl_%d WHERE id = 101", i)
		case 2:
			sqlText = fmt.Sprintf("SELECT name FROM customers WHERE id = 101 AND region = 'eu_%d'", i)
		case 3:
			sqlText = fmt.Sprintf("SELECT name FROM customers WHERE id = 101 AND region = 'us' AND tier = %d", i)
		default:
			sqlText = fmt.Sprintf("SELECT name FROM customers WHERE id = %d", 200+i)
		}
		req, dc := mkAutoLearnQueryLive(sqlText)
		dc.Database = "shop"
		_, relOK, _, relErr := replayer.MatchForTest(ctx, zap.NewNop(), req, mkMgr(false), dc)
		if relErr != nil {
			t.Fatalf("text case %d released err: %v", i, relErr)
		}
		_, strictOK, _, strictErr := replayer.MatchForTest(ctx, zap.NewNop(), req, mkMgr(true), dc)
		if strictErr != nil {
			t.Fatalf("text case %d strict err: %v", i, strictErr)
		}
		if !relOK && strictOK {
			t.Fatalf("text case %d (%q): released missed but strict served", i, sqlText)
		}
	}

	for i := 0; i < 100; i++ {
		var stmtSQL string
		var params []mysql.Parameter
		switch i % 4 {
		case 0:
			stmtSQL = "SELECT balance FROM accounts WHERE id = ? AND currency = ?"
			params = []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9000 + i)},
				{Type: uint16(mysql.FieldTypeString), Value: "USD"},
			}
		case 1:
			stmtSQL = fmt.Sprintf("SELECT balance FROM unrecorded_acc_%d WHERE id = ? AND currency = ?", i)
			params = []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(501)},
				{Type: uint16(mysql.FieldTypeString), Value: "USD"},
			}
		case 2:
			stmtSQL = "SELECT balance FROM accounts WHERE id = ? AND currency = ?"
			params = []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(501)},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("CUR%d", i)},
			}
		default:
			stmtSQL = "SELECT balance FROM accounts WHERE id = ?"
			params = []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(501 + i)},
			}
		}
		req, dc := mkAutoLearnExecLiveWithAuth(1, stmtSQL, params, "shop", "app")
		_, relOK, _, relErr := replayer.MatchForTest(ctx, zap.NewNop(), req, mkMgr(false), dc)
		if relErr != nil {
			t.Fatalf("exec case %d released err: %v", i, relErr)
		}
		_, strictOK, _, strictErr := replayer.MatchForTest(ctx, zap.NewNop(), req, mkMgr(true), dc)
		if strictErr != nil {
			t.Fatalf("exec case %d strict err: %v", i, strictErr)
		}
		if !relOK && strictOK {
			t.Fatalf("exec case %d (%q): released missed but strict served", i, stmtSQL)
		}
	}
}

// TestMySQL_OutsidePureOKWriteWithoutDataServedAcrossClockAndKeyDrift verifies
// that an outside-of-test write whose recorded answer is a pure OK packet with
// LastInsertID == 0 (carries no data) is served across clock, sequence, and
// fresh-ID drift when no other recorded key matches, while writes with
// LastInsertID > 0, extra/missing columns, and other-DB calls remain guarded.
func TestMySQL_OutsidePureOKWriteWithoutDataServedAcrossClockAndKeyDrift(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkPureOKQuery := func(name, sqlText string, ts time.Time) *models.Mock {
		m := mkAutoLearnQueryMock(name, sqlText, 1, ts)
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["user"] = "app"
		m.TestModeInfo.Lifetime = models.LifetimeSession
		return m
	}
	mkPureOKExec := func(name, sqlText string, params []mysql.Parameter, ts time.Time) *models.Mock {
		m := mkAutoLearnExecMockWithAuth(name, sqlText, params, 1, ts, "shop", "app")
		m.TestModeInfo.Lifetime = models.LifetimeSession
		return m
	}

	recIns := mkPureOKQuery("w-ins", "INSERT INTO audit_events (actor, payload, created_at) VALUES ('svc-a', 'v1', '2026-12-26 10:00:00')", base.Add(1*time.Second))
	recUpd := mkPureOKQuery("w-upd", "UPDATE worker_leases SET heartbeat_at = '2026-12-26 10:00:00', seq = 1 WHERE worker_id = 'w-1'", base.Add(2*time.Second))
	recDel := mkPureOKQuery("w-del", "DELETE FROM stale_tokens WHERE expires_at < '2026-12-26 09:00:00' AND scope = 'boot'", base.Add(3*time.Second))
	recExecIns := mkPureOKExec("w-eins", "INSERT INTO job_runs (run_id, status, started_at) VALUES (?, ?, ?)", []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111111"},
		{Type: uint16(mysql.FieldTypeString), Value: "started"},
		{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:00:00"},
	}, base.Add(4*time.Second))
	recExecUpd := mkPureOKExec("w-eupd", "UPDATE job_runs SET status = ?, updated_at = ? WHERE run_id = ?", []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeString), Value: "ready"},
		{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:00:05"},
		{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111111"},
	}, base.Add(5*time.Second))
	recWithID := mkPureOKQuery("w-with-id", "INSERT INTO seq_jobs (tag, at) VALUES ('a', '2026-12-26 10:00:00')", base.Add(6*time.Second))
	recWithID.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 42

	mkMgr := func(mocks ...*models.Mock) *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(2 * time.Hour), true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "t1", Start: base.Add(20 * time.Second), End: base.Add(30 * time.Second)},
		})
		pool := make([]*models.Mock, len(mocks))
		names := make([]string, len(mocks))
		for i, m := range mocks {
			pool[i] = m.ShallowCopy()
			names[i] = m.Name
		}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range pool {
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, pool, models.BaseTime, base.Add(30*time.Second))
		mm.ServeExactPool("startup", names)
		return mm
	}

	// Pure-OK INSERT with never-recorded plain-text payload ('v9' vs 'v1')
	// must be refused, while clock-only INSERT, heartbeat UPDATE with seq,
	// clock-moved DELETE, and UUID+clock prepared writes continue to serve.
	{
		reqBad, dcBad := mkAutoLearnQueryLive("INSERT INTO audit_events (actor, payload, created_at) VALUES ('svc-a', 'v9', '2026-12-26 12:07:00')")
		dcBad.Database, dcBad.Username = "shop", "app"
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBad, mkMgr(recIns), dcBad); err != nil || (ok && resp != nil) {
			t.Fatalf("ins_drifted_ts_payload: plain-OK INSERT with never-recorded text 'v9' must be refused, got ok=%v err=%v", ok, err)
		}
	}
	for _, q := range []struct {
		name string
		mock *models.Mock
		sql  string
	}{
		{"ins_drifted_ts_only", recIns, "INSERT INTO audit_events (actor, payload, created_at) VALUES ('svc-a', 'v1', '2026-12-26 12:07:00')"},
		{"upd_drifted_ts_seq", recUpd, "UPDATE worker_leases SET heartbeat_at = '2026-12-26 12:15:00', seq = 17 WHERE worker_id = 'w-1'"},
		{"del_drifted_ts", recDel, "DELETE FROM stale_tokens WHERE expires_at < '2026-12-26 11:08:00' AND scope = 'boot'"},
	} {
		req, dc := mkAutoLearnQueryLive(q.sql)
		dc.Database, dc.Username = "shop", "app"
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mkMgr(q.mock), dc); err != nil || !ok {
			t.Fatalf("%s: want pure-OK outside write served, got ok=%v err=%v miss=%s", q.name, ok, err, miss)
		}
	}
	for _, e := range []struct {
		name   string
		mock   *models.Mock
		sql    string
		params []mysql.Parameter
	}{
		{"eins_fresh_uuid_ts", recExecIns, "INSERT INTO job_runs (run_id, status, started_at) VALUES (?, ?, ?)", []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "22222222-2222-4222-8222-222222222209"},
			{Type: uint16(mysql.FieldTypeString), Value: "started"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 12:08:00"},
		}},
		{"eupd_fresh_uuid_ts", recExecUpd, "UPDATE job_runs SET status = ?, updated_at = ? WHERE run_id = ?", []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "ready"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 12:14:00"},
			{Type: uint16(mysql.FieldTypeString), Value: "33333333-3333-4333-8333-333333333309"},
		}},
	} {
		req, dc := mkAutoLearnExecLiveWithAuth(1, e.sql, e.params, "shop", "app")
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mkMgr(e.mock), dc); err != nil || !ok {
			t.Fatalf("%s: want pure-OK prepared outside write served, got ok=%v err=%v miss=%s", e.name, ok, err, miss)
		}
	}

	// Outside writes with shifted date/time distances (db-scheduler 02:30 job,
	// weekly roll-up Tue->Sat, last-business-day Mon->Wed) MUST be served in
	// both text and prepared protocols even when LastInsertID > 0 (clock
	// distance is an order, never a refusal).
	for _, tc := range []struct {
		name     string
		recAt    time.Time
		liveNow  time.Time
		table    string
		col      string
		recDate  string
		liveDate string
	}{
		{"db_scheduler_0230", time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 25, 15, 0, 0, 0, time.UTC), "scheduled_tasks", "execution_time", "2026-12-26 02:30:00", "2026-12-26 02:30:00"},
		{"weekly_rollup_tue_to_sat", time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC), "weekly_stats", "week_start", "2026-12-14", "2026-12-21"},
		{"settlement_last_bday_mon_to_wed", time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC), "settlements", "business_date", "2026-12-18", "2026-12-22"},
	} {
		// Text protocol (with LastInsertID > 0).
		recSQL := fmt.Sprintf("INSERT INTO %s (job_name, %s) VALUES ('daily', '%s')", tc.table, tc.col, tc.recDate)
		liveSQL := fmt.Sprintf("INSERT INTO %s (job_name, %s) VALUES ('daily', '%s')", tc.table, tc.col, tc.liveDate)
		mq := mkPureOKQuery("w-q-"+tc.name, recSQL, tc.recAt)
		mq.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 77
		mmQ := mkMgr(mq)
		mmQ.SetAppClock(func(time.Time) (time.Time, bool) { return tc.liveNow, true })
		reqQ, dcQ := mkAutoLearnQueryLive(liveSQL)
		dcQ.Database, dcQ.Username = "shop", "app"
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqQ, mmQ, dcQ); err != nil || !ok {
			t.Fatalf("%s text: want served, got ok=%v err=%v miss=%s", tc.name, ok, err, miss)
		}

		// Prepared protocol (with LastInsertID > 0).
		prepSQL := fmt.Sprintf("INSERT INTO %s (job_name, %s) VALUES (?, ?)", tc.table, tc.col)
		me := mkPureOKExec("w-e-"+tc.name, prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "daily"},
			{Type: uint16(mysql.FieldTypeString), Value: tc.recDate},
		}, tc.recAt)
		me.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 78
		mmE := mkMgr(me)
		mmE.SetAppClock(func(time.Time) (time.Time, bool) { return tc.liveNow, true })
		reqE, dcE := mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "daily"},
			{Type: uint16(mysql.FieldTypeString), Value: tc.liveDate},
		}, "shop", "app")
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqE, mmE, dcE); err != nil || !ok {
			t.Fatalf("%s prepared: want served, got ok=%v err=%v miss=%s", tc.name, ok, err, miss)
		}
	}

	// Negative 1: extra column still misses (matches released miss).
	reqExtra, dcExtra := mkAutoLearnQueryLive("INSERT INTO audit_events (actor, payload, created_at, extra_1) VALUES ('svc-a', 'v1', '2026-12-26 10:00:00', 1)")
	dcExtra.Database, dcExtra.Username = "shop", "app"
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqExtra, mkMgr(recIns), dcExtra); err != nil || ok {
		t.Fatalf("outside write with extra column must stay refused, got ok=%v err=%v", ok, err)
	}

	// Negative 2: other recorded database stays refused.
	recOtherDB := mkPureOKQuery("w-other-db", "SELECT 1 FROM other_items WHERE id = 1", base.Add(7*time.Second))
	recOtherDB.Spec.Metadata["database"] = "billing"
	reqOtherDB, dcOtherDB := mkAutoLearnQueryLive("INSERT INTO audit_events (actor, payload, created_at) VALUES ('svc-a', 'v9', '2026-12-26 12:07:00')")
	dcOtherDB.Database, dcOtherDB.Username = "billing", "app"
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqOtherDB, mkMgr(recIns, recOtherDB), dcOtherDB); err != nil || ok {
		t.Fatalf("outside pure-OK write on another recorded database must stay refused, got ok=%v err=%v", ok, err)
	}

	// Negative 3: write with LastInsertID > 0 does not take the pure-OK bypass
	// when a plain small-integer WHERE row-key changes across two recorded rows
	// (whereas the same statement with LastInsertID == 0 is served).
	recWithIDUpd1 := mkPureOKQuery("w-with-id-upd-1", "UPDATE tickets SET owner = 'alice' WHERE id = 1", base.Add(8*time.Second))
	recWithIDUpd1.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 42
	recWithIDUpd2 := mkPureOKQuery("w-with-id-upd-2", "UPDATE tickets SET owner = 'bob' WHERE id = 2", base.Add(9*time.Second))
	recWithIDUpd2.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 43
	reqWithID, dcWithID := mkAutoLearnQueryLive("UPDATE tickets SET owner = 'alice' WHERE id = 9")
	dcWithID.Database, dcWithID.Username = "shop", "app"
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqWithID, mkMgr(recWithID, recWithIDUpd1, recWithIDUpd2), dcWithID); err != nil || ok {
		t.Fatalf("outside write with LastInsertID > 0 and changed small-int WHERE key must stay refused, got ok=%v err=%v", ok, err)
	}
}

// TestMySQL_OutsideReadHighWaterBeatsOutsideLastReadAndStrictMode verifies that
// after Gap 1 serves 150 (updating outsideLastRead) and Test 2 serves 200
// (advancing readHighWater), a Gap 2 poll with no newer unused recording
// repeats 200 (never stepping back to 150) under both default and strict
// schema-noise engines.
func TestMySQL_OutsideReadHighWaterBeatsOutsideLastReadAndStrictMode(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	w1Start, w1End := base.Add(10*time.Second), base.Add(15*time.Second)
	w2Start, w2End := base.Add(20*time.Second), base.Add(25*time.Second)

	for _, strictEng := range []bool{false, true} {
		name := "default"
		if strictEng {
			name = "strict_noise_engine"
		}
		t.Run(name, func(t *testing.T) {
			const q = "SELECT val FROM cfg WHERE k = 'limit'"
			mGap1 := mkAutoLearnQueryMock("hw-gap1-150", q, 150, base.Add(17*time.Second))
			mGap1.Spec.Metadata["database"] = "shop"
			mGap1.TestModeInfo.Lifetime = models.LifetimeSession
			mT2 := mkAutoLearnQueryMock("hw-t2-200", q, 200, w2Start.Add(2*time.Second))
			mT2.Spec.Metadata["database"] = "shop"
			mT2.TestModeInfo.Lifetime = models.LifetimePerTest

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "t1", Start: w1Start, End: w1End},
				{TestCase: "t2", Start: w2Start, End: w2End},
			})
			mm.SetMocksWithWindow([]*models.Mock{mT2}, []*models.Mock{mGap1}, models.BaseTime, w2End.Add(10*time.Second))

			req, dctx := mkAutoLearnQueryLive(q)
			dctx.Database = "shop"
			eng := replayer.StrictEngineForTest()
			if !strictEng {
				eng = nil
			}

			mm.ServeExactTest("t1", nil)
			mm.ServeExactPool("gap1", []string{mGap1.Name})
			if r1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, eng); err1 != nil || !ok1 || okRowsOf(r1) != 150 {
				t.Fatalf("%s gap1: want 150, got ok=%v rows=%d err=%v miss=%s", name, ok1, okRowsOf(r1), err1, miss1)
			}
			mm.ServeExactTest("t2", []*models.Mock{mT2})
			if r2, ok2, miss2, err2 := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, eng); err2 != nil || !ok2 || okRowsOf(r2) != 200 {
				t.Fatalf("%s t2: want 200, got ok=%v rows=%d err=%v miss=%s", name, ok2, okRowsOf(r2), err2, miss2)
			}
			mm.ServeExactPool("gap2", []string{mGap1.Name})
			if r3, ok3, miss3, err3 := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), req, mm, dctx, eng); err3 != nil || !ok3 || okRowsOf(r3) != 200 {
				t.Fatalf("%s gap2: want newest 200 (never stale 150 or refusal), got ok=%v rows=%d err=%v miss=%s", name, ok3, okRowsOf(r3), err3, miss3)
			}
		})
	}
}

// TestMySQL_OutsideQueryExactHitSettlesOnFirstPassWithoutFullScan verifies that
// an exact outside-of-test COM_QUERY settles on the indexed first pass without
// falling back to an O(N) full-pool scan.
func TestMySQL_OutsideQueryExactHitSettlesOnFirstPassWithoutFullScan(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	const total = 500
	pool := make([]*models.Mock, 0, total)
	names := make([]string, 0, total)
	for i := 0; i < total; i++ {
		q := fmt.Sprintf("SELECT id FROM items WHERE sku = 'sku-%04d'", i)
		m := mkAutoLearnQueryMock(fmt.Sprintf("item-%04d", i), q, uint64(i+1), base.Add(time.Duration(i)*time.Millisecond))
		m.Spec.Metadata["database"] = "shop"
		m.TestModeInfo.Lifetime = models.LifetimeSession
		pool = append(pool, m)
		names = append(names, m.Name)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetMocksWithWindow(nil, pool, models.BaseTime, base.Add(time.Minute))
	mm.ServeExactPool("startup", names)

	req, dctx := mkAutoLearnQueryLive("SELECT id FROM items WHERE sku = 'sku-0377'")
	dctx.Database = "shop"
	resp, ok, examined, err := replayer.MatchExaminedForTest(ctx, zap.NewNop(), req, mm, dctx)
	if err != nil || !ok || okRowsOf(resp) != 378 {
		t.Fatalf("want exact hit rows=378, got ok=%v rows=%d err=%v", ok, okRowsOf(resp), err)
	}
	if examined > 5 {
		t.Fatalf("outside COM_QUERY exact hit fell back to full scan: examined=%d (pool=%d)", examined, total)
	}
}

type appStartDiskStubDb struct {
	*proxy.MockManager
	disk      []*models.Mock
	admitted  map[string]bool
	used      map[string]bool
	updateHit []string
	reached   int
}

func (s *appStartDiskStubDb) UpdateUnFilteredMock(old, updated *models.Mock) bool {
	if old == nil || !s.admitted[old.Name] {
		return false
	}
	s.updateHit = append(s.updateHit, old.Name)
	return true
}
func (s *appStartDiskStubDb) MarkMockAsUsed(mock models.Mock) bool {
	if !s.admitted[mock.Name] {
		return false
	}
	if s.used == nil {
		s.used = make(map[string]bool)
	}
	s.used[mock.Name] = true
	s.updateHit = append(s.updateHit, mock.Name)
	return true
}
func (s *appStartDiskStubDb) ClaimAppStartDiskMock(mk *models.Mock, unusedOnly bool) (claimed, firstUse, refused bool) {
	if mk == nil || !s.admitted[mk.Name] {
		return false, false, true
	}
	already := s.used[mk.Name]
	if unusedOnly && already {
		return false, false, false
	}
	if s.used == nil {
		s.used = make(map[string]bool)
	}
	s.used[mk.Name] = true
	s.updateHit = append(s.updateHit, mk.Name)
	return true, !already, false
}
func (s *appStartDiskStubDb) IsOutsidePoolUsed(name string) bool { return s.used[name] }
func (s *appStartDiskStubDb) OutsideTestView() (bool, bool)      { return true, true }
func (s *appStartDiskStubDb) BeforeFirstTest() bool              { return s.reached == 0 }
func (s *appStartDiskStubDb) MarkCallRound() integrations.CallRound {
	return integrations.NewCallRound(0, nil).WithBeforeFirstTest(s.reached == 0)
}
func (s *appStartDiskStubDb) RunPlace() models.RunPlace { return models.RunPlace{Reached: s.reached} }
func (s *appStartDiskStubDb) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	return s, func() bool { return false }
}
func (s *appStartDiskStubDb) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind != models.MySQL {
		return true, nil
	}
	for _, m := range s.disk {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
			break
		}
	}
	return true, nil
}

// TestMySQL_AppStartMissStreamsRangeRecordedSetUnsetProven verifies that on an
// app-start miss (with shipped KEPLOY_PROVEN unset and an unrelated boot mock
// already staged), MySQL streams RangeRecordedSet one recording at a time and
// admits only the winning hit via UpdateUnFilteredMock, without running after
// the first test opens.
func TestMySQL_AppStartMissStreamsRangeRecordedSetUnsetProven(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	bootOther := mkAutoLearnQueryMock("boot-other", "SELECT 1 FROM health_check", 1, base)
	bootOther.Spec.Metadata["database"] = "shop"
	bootOther.TestModeInfo.Lifetime = models.LifetimeSession

	diskHit := mkAutoLearnQueryMock("disk-appstart-hit", "SELECT value FROM boot_cfg WHERE k = 'mode'", 77, base.Add(15*time.Second))
	diskHit.Spec.Metadata["database"] = "shop"
	diskHit.TestModeInfo.Lifetime = models.LifetimeSession

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	// Intentionally leave SetExactMatching(false) so shipped default (KEPLOY_PROVEN unset) is exercised.
	mm.SetMocksWithWindow(nil, []*models.Mock{bootOther}, models.BaseTime, base.Add(time.Minute))
	mm.ServeExactPool("startup", []string{bootOther.Name})

	diskHitAfter := mkAutoLearnQueryMock("disk-appstart-after", "SELECT value FROM boot_cfg WHERE k = 'after'", 88, base.Add(16*time.Second))
	diskHitAfter.Spec.Metadata["database"] = "shop"
	diskHitAfter.TestModeInfo.Lifetime = models.LifetimeSession

	stub := &appStartDiskStubDb{
		MockManager: mm,
		disk:        []*models.Mock{bootOther, diskHit, diskHitAfter},
		admitted:    map[string]bool{diskHit.Name: true, diskHitAfter.Name: true},
		reached:     0,
	}

	req, dctx := mkAutoLearnQueryLive("SELECT value FROM boot_cfg WHERE k = 'mode'")
	dctx.Database = "shop"
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, stub, dctx)
	if err != nil || !ok || okRowsOf(resp) != 77 {
		t.Fatalf("app-start disk miss lookup: want rows=77, got ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
	}
	if len(stub.updateHit) != 1 || stub.updateHit[0] != diskHit.Name {
		t.Fatalf("want disk hit recorded only for %s, got %v", diskHit.Name, stub.updateHit)
	}

	// Unrecorded app-start call still misses cleanly.
	reqMiss, dcMiss := mkAutoLearnQueryLive("SELECT value FROM boot_cfg WHERE k = 'unknown'")
	dcMiss.Database = "shop"
	if _, okM, _, errM := replayer.MatchForTest(ctx, zap.NewNop(), reqMiss, stub, dcMiss); errM != nil || okM {
		t.Fatalf("unrecorded app-start call must miss, got ok=%v err=%v", okM, errM)
	}

	// Once the first test has started (Reached > 0), app-start disk lookup stops.
	stub.reached = 1
	stub.updateHit = nil
	reqAfter, dcAfter := mkAutoLearnQueryLive("SELECT value FROM boot_cfg WHERE k = 'after'")
	dcAfter.Database = "shop"
	if _, okAfter, _, errAfter := replayer.MatchForTest(ctx, zap.NewNop(), reqAfter, stub, dcAfter); errAfter != nil || okAfter || len(stub.updateHit) != 0 {
		t.Fatalf("post-startup miss must not invoke app-start disk lookup, got ok=%v err=%v hits=%v", okAfter, errAfter, stub.updateHit)
	}

	// Real MockManager with ServeExactPool (ExactServing()==true AND OutsideTestView()==true,
	// SetExactMatching(false)): verify isMySQLAtAppStart does NOT gate out ServeExactPool!
	mmReal := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmReal.Close)
	mmReal.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range []*models.Mock{bootOther, diskHit} {
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				return nil
			}
		}
		return nil
	})
	mmReal.SetMocksWithWindow(nil, []*models.Mock{bootOther, diskHit}, models.BaseTime, base.Add(time.Minute))
	mmReal.ServeExactPool("startup", []string{bootOther.Name})
	if !mmReal.ExactServing() || !integrations.OutsideTestView(mmReal) {
		t.Fatalf("precondition: want ExactServing=true OutsideTestView=true, got %v/%v", mmReal.ExactServing(), integrations.OutsideTestView(mmReal))
	}
	respReal, okReal, missReal, errReal := replayer.MatchForTest(ctx, zap.NewNop(), req, mmReal, dctx)
	if errReal != nil || !okReal || okRowsOf(respReal) != 77 {
		t.Fatalf("real MockManager ServeExactPool app-start miss: want rows=77, got ok=%v rows=%d err=%v miss=%s", okReal, okRowsOf(respReal), errReal, missReal)
	}
}

// TestMySQL_WorkerInTestRepeatAndTestToGapAdvance covers two worker-recording
// edge cases: (F1) repeating an outside-served worker read twice inside an open
// test keeps returning the latest high-water answer instead of missing; (F2) a
// worker recording answered inside a test counts as used in the next gap so the
// gap advances to the next unused worker recording.
func TestMySQL_WorkerInTestRepeatAndTestToGapAdvance(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	w1Start, w1End := base.Add(20*time.Second), base.Add(30*time.Second)

	const q = "SELECT state FROM readiness WHERE id = 1"
	mkW := func(name string, rows uint64, ts time.Time) *models.Mock {
		m := mkAutoLearnQueryMock(name, q, rows, ts)
		m.Spec.Metadata["database"] = "shop"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		return m
	}

	t.Run("in_test_repeated_worker_poll_never_misses_after_startup", func(t *testing.T) {
		r1 := mkW("f1-w1", 1, base.Add(1*time.Second))
		r2 := mkW("f1-w2", 2, base.Add(2*time.Second))
		r3 := mkW("f1-w3", 3, base.Add(3*time.Second))
		all := []*models.Mock{r1, r2, r3}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}})
		mm.SetMocksWithWindow(all, nil, models.BaseTime, w1End.Add(10*time.Second))
		mm.ServeExactWorker([]string{r1.Name, r2.Name, r3.Name})
		mm.ServeExactPool("", nil)

		req, dctx := mkAutoLearnQueryLive(q)
		dctx.Database = "shop"
		for i, want := range []uint64{1, 2, 3} {
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
			if err != nil || !ok || okRowsOf(resp) != want {
				t.Fatalf("startup %d: want %d, got ok=%v rows=%d err=%v miss=%s", i+1, want, ok, okRowsOf(resp), err, miss)
			}
		}
		mm.ServeExactBackground(models.RecordedWithS12Routing, nil, []string{r1.Name, r2.Name, r3.Name})
		mm.ServeExactTest("t1", nil)
		for i := 0; i < 2; i++ {
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
			if err != nil || !ok || okRowsOf(resp) != 3 {
				t.Fatalf("in-test repeat %d: want 3, got ok=%v rows=%d err=%v miss=%s", i+1, ok, okRowsOf(resp), err, miss)
			}
		}
	})

	t.Run("worker_used_in_test_advances_to_w2_in_next_gap", func(t *testing.T) {
		r1 := mkW("f2-w1", 1, base.Add(1*time.Second))
		r2 := mkW("f2-w2", 2, base.Add(2*time.Second))
		all := []*models.Mock{r1, r2}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}})
		mm.SetMocksWithWindow(all, nil, models.BaseTime, w1End.Add(10*time.Second))
		mm.ServeExactWorker([]string{r1.Name, r2.Name})
		mm.ServeExactBackground(models.RecordedWithS12Routing, nil, []string{r1.Name, r2.Name})
		mm.ServeExactTest("t1", nil)

		req, dctx := mkAutoLearnQueryLive(q)
		dctx.Database = "shop"
		if resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err1 != nil || !ok1 || okRowsOf(resp1) != 1 {
			t.Fatalf("in-test: want w1(1), got ok=%v rows=%d err=%v miss=%s", ok1, okRowsOf(resp1), err1, miss1)
		}
		mm.ServeExactPool("gap1", nil)
		if resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); err2 != nil || !ok2 || okRowsOf(resp2) != 2 {
			t.Fatalf("next gap: want w2(2) after w1 used in test, got ok=%v rows=%d err=%v miss=%s", ok2, okRowsOf(resp2), err2, miss2)
		}
	})
}

// TestMySQL_WorkerClockMovedDateAndMarkedPollsAdvance1233 verifies that with
// ServeExactWorker, SetRecordedAll, and the app clock moved +1 day, repeated
// outside polls carrying today's date, a moving timestamp, or a marked value
// advance r1 -> r2 -> r3 -> r3 (never sticking on r1) in both text and
// prepared protocols, at app start, between tests, and inside an unrecording
// test.
func TestMySQL_WorkerClockMovedDateAndMarkedPollsAdvance1233(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := recBase.Add(24 * time.Hour)
	w1Start, w1End := recBase.Add(20*time.Second), recBase.Add(30*time.Second)

	cases := []struct {
		name      string
		prepSQL   string
		recParam  string
		liveParam string
		recText   string
		liveText  string
		marked    bool
	}{
		{
			name:      "moved_date",
			prepSQL:   "SELECT status FROM daily_run WHERE run_date = ?",
			recParam:  "2026-12-25",
			liveParam: "2026-12-26",
			recText:   "SELECT status FROM daily_run WHERE run_date = '2026-12-25'",
			liveText:  "SELECT status FROM daily_run WHERE run_date = '2026-12-26'",
		},
		{
			name:      "moved_timestamp",
			prepSQL:   "SELECT status FROM daily_run WHERE checked_at >= ?",
			recParam:  "2026-12-25 10:00:00",
			liveParam: "2026-12-26 10:00:00",
			recText:   "SELECT status FROM daily_run WHERE checked_at >= '2026-12-25 10:00:00'",
			liveText:  "SELECT status FROM daily_run WHERE checked_at >= '2026-12-26 10:00:00'",
		},
		{
			name:      "marked_value",
			prepSQL:   "SELECT status FROM daily_run WHERE token = ?",
			recParam:  "tok-rec-1",
			liveParam: "tok-live-9",
			recText:   "SELECT status FROM daily_run WHERE token = 'tok-rec-1'",
			liveText:  "SELECT status FROM daily_run WHERE token = 'tok-live-9'",
			marked:    true,
		},
	}

	for _, tc := range cases {
		for _, isText := range []bool{false, true} {
			proto := "prepared"
			if isText {
				proto = "text"
			}
			for _, phase := range []string{"startup", "gap"} {
				t.Run(tc.name+"_"+proto+"_"+phase, func(t *testing.T) {
					mk := func(id string, rows uint64, ts time.Time) *models.Mock {
						var m *models.Mock
						if isText {
							m = mkAutoLearnQueryMock(id, tc.recText, rows, ts)
							m.Spec.Metadata["database"] = "shop"
							if tc.marked {
								m.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
							}
						} else {
							m = mkAutoLearnExecMockWithAuth(id, tc.prepSQL, []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeString), Value: tc.recParam},
							}, rows, ts, "shop", "app")
							if tc.marked {
								m.Spec.ReqBodyNoise = map[string][]string{"body.params.0": {}}
							}
						}
						m.TestModeInfo.Lifetime = models.LifetimePerTest
						return m
					}
					tsBase := recBase
					if phase == "gap" {
						tsBase = w1End.Add(2 * time.Second)
					}
					r1 := mk("r1-"+tc.name, 1, tsBase.Add(1*time.Second))
					r2 := mk("r2-"+tc.name, 2, tsBase.Add(2*time.Second))
					r3 := mk("r3-"+tc.name, 3, tsBase.Add(3*time.Second))
					all := []*models.Mock{r1, r2, r3}

					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}})
					mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
						for _, m := range all {
							if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
								return nil
							}
						}
						return nil
					})
					mm.SetMocksWithWindow(all, nil, models.BaseTime, w1End.Add(20*time.Second))
					mm.ServeExactWorker([]string{r1.Name, r2.Name, r3.Name})
					if phase == "gap" {
						mm.ServeExactTest("t1", nil)
						mm.ServeExactPool("gap1", nil)
					} else {
						mm.ServeExactPool("", nil)
					}

					var req mysql.Request
					var dctx *wire.DecodeContext
					if isText {
						req, dctx = mkAutoLearnQueryLive(tc.liveText)
						dctx.Database = "shop"
					} else {
						req, dctx = mkAutoLearnExecLiveWithAuth(1, tc.prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: tc.liveParam},
						}, "shop", "app")
					}

					for i, want := range []uint64{1, 2, 3, 3} {
						resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
						if err != nil || !ok || okRowsOf(resp) != want {
							t.Fatalf("%s/%s/%s poll %d: want %d, got ok=%v rows=%d err=%v miss=%s", tc.name, proto, phase, i+1, want, ok, okRowsOf(resp), err, miss)
						}
					}
					if phase == "startup" && !tc.marked {
						// First call inside a test that did not record it gets r3 (READY), never r1.
						mm.ServeExactBackground(models.RecordedWithS12Routing, nil, []string{r1.Name, r2.Name, r3.Name})
						mm.ServeExactTest("t1", nil)
						if respIn, okIn, missIn, errIn := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx); errIn != nil || !okIn || okRowsOf(respIn) != 3 {
							t.Fatalf("%s/%s in-test after startup: want 3, got ok=%v rows=%d err=%v miss=%s", tc.name, proto, okIn, okRowsOf(respIn), errIn, missIn)
						}
					}
				})
			}
		}
	}
}

// TestMySQL_WorkerSingleWriteServedAcrossThreeTestsAndGaps verifies that a
// single recorded worker write (both text and prepared, plain OK and with
// LastInsertID > 0) continues to answer across three tests and gaps without
// being permanently marked used by test 1.
func TestMySQL_WorkerSingleWriteServedAcrossThreeTestsAndGaps(t *testing.T) {
	ctx := context.Background()
	recNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNow := recNow.Add(24 * time.Hour)

	for _, tc := range []struct {
		name         string
		isText       bool
		lastInsertID uint64
	}{
		{"text_plain_ok", true, 0},
		{"text_insert_id", true, 42},
		{"prepared_plain_ok", false, 0},
		{"prepared_insert_id", false, 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepSQL := "UPDATE worker_ticks SET seen_at = ? WHERE worker_id = ?"
			if tc.lastInsertID > 0 {
				prepSQL = "INSERT INTO worker_ticks (seen_at, worker_id) VALUES (?, ?)"
			}
			var wMock *models.Mock
			if tc.isText {
				q := fmt.Sprintf("UPDATE worker_ticks SET seen_at = '%s' WHERE worker_id = 1", recNow.Format("2006-01-02 15:04:05"))
				if tc.lastInsertID > 0 {
					q = fmt.Sprintf("INSERT INTO worker_ticks (seen_at, worker_id) VALUES ('%s', 1)", recNow.Format("2006-01-02 15:04:05"))
				}
				wMock = mkAutoLearnQueryMock("wk-single-write", q, 1, recNow)
				wMock.Spec.Metadata["database"] = "shop"
			} else {
				wMock = mkAutoLearnExecMockWithAuth("wk-single-write", prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: recNow.Format("2006-01-02 15:04:05")},
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
				}, 1, recNow, "shop", "app")
			}
			wMock.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = tc.lastInsertID
			wMock.TestModeInfo.Lifetime = models.LifetimeSession
			wMock.Spec.Metadata["scope"] = "worker"

			ownByTest := make([][]*models.Mock, 3)
			all := []*models.Mock{wMock}
			for ti := 0; ti < 3; ti++ {
				m := mkAutoLearnQueryMock(fmt.Sprintf("t%d-sel", ti+1), fmt.Sprintf("SELECT val FROM items WHERE id = %d", ti+1), uint64(ti+1), recNow.Add(time.Duration(ti+1)*time.Second))
				m.Spec.Metadata["database"] = "shop"
				ownByTest[ti] = []*models.Mock{m}
				all = append(all, m)
			}

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range all {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(all, []*models.Mock{wMock}, recNow.Add(-time.Minute), recNow.Add(time.Hour))
			mm.ServeExactBackground(models.RecordedWithS12Routing, nil, []string{wMock.Name})
			mm.ServeExactWorker([]string{wMock.Name})

			mkLive := func(ts string) (mysql.Request, *wire.DecodeContext) {
				if tc.isText {
					q := fmt.Sprintf("UPDATE worker_ticks SET seen_at = '%s' WHERE worker_id = 1", ts)
					if tc.lastInsertID > 0 {
						q = fmt.Sprintf("INSERT INTO worker_ticks (seen_at, worker_id) VALUES ('%s', 1)", ts)
					}
					req, dctx := mkAutoLearnQueryLive(q)
					dctx.Database = "shop"
					return req, dctx
				}
				return mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: ts},
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
				}, "shop", "app")
			}

			for ti := 0; ti < 3; ti++ {
				mm.ServeExactTest(fmt.Sprintf("wk-test-%d", ti+1), ownByTest[ti])
				// Exact-timestamp worker write inside test (covers LastInsertID > 0 path)
				// and clock-moved worker write inside test.
				ts := recNow.Format("2006-01-02 15:04:05")
				if tc.lastInsertID == 0 {
					ts = replayNow.Add(time.Duration(ti*3) * time.Second).Format("2006-01-02 15:04:05")
				}
				req, dctx := mkLive(ts)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dctx)
				if err != nil || !ok || resp == nil {
					t.Fatalf("test %d worker write: want ok, got ok=%v err=%v miss=%s", ti+1, ok, err, miss)
				}
				if okP, _ := resp.Message.(*mysql.OKPacket); okP == nil || okP.LastInsertID != tc.lastInsertID {
					t.Fatalf("test %d worker write: want LastInsertID=%d, got %+v", ti+1, tc.lastInsertID, resp.Message)
				}
			}
			// Gap after the three tests also answers with the worker write (never marked used by tests).
			mm.ServeExactPool("gap-after-t3", nil)
			tsGap := recNow.Format("2006-01-02 15:04:05")
			if tc.lastInsertID == 0 {
				tsGap = replayNow.Add(20 * time.Second).Format("2006-01-02 15:04:05")
			}
			reqG, dcG := mkLive(tsGap)
			if respG, okG, missG, errG := replayer.MatchForTest(ctx, zap.NewNop(), reqG, mm, dcG); errG != nil || !okG || respG == nil {
				t.Fatalf("gap after tests worker write: want ok, got ok=%v err=%v miss=%s", okG, errG, missG)
			}
		})
	}
}
