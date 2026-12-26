package replayer_test

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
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
	const unqualSQL = "SELECT db_name FROM tenants WHERE host = 'a.example'"

	qualMock := nbMock("m-qual-platform", 1, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "platform", "user": "app"},
		t0.Add(time.Second), nbQueryReq(qualSQL), nbOKResp("tenant_a", 0))
	pingMock := nbMock("m-ping-platform", 2, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "platform", "user": "app"},
		t0.Add(1500*time.Millisecond), nbQueryReq(pingSQL), nbOKResp("pong", 0))
	unqualMock := nbMock("m-unqual-platform", 3, models.LifetimePerTest,
		map[string]string{"connID": "c1", "database": "platform", "user": "app"},
		t0.Add(2*time.Second), nbQueryReq(unqualSQL), nbOKResp("tenant_a", 0))
	tenantBMock := nbMock("m-tenant-b", 4, models.LifetimeSession,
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
		for _, m := range []*models.Mock{qualMock, pingMock, unqualMock, tenantBMock} {
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	own := []*models.Mock{qualMock, pingMock, unqualMock}
	mm.SetMocksWithWindow(own, []*models.Mock{tenantBMock}, t0, t0.Add(10*time.Second))
	mm.ServeExactTest("tc-schema-qual", own)

	// Reused pooled connection currently sits in tenant_b (another recorded DB).
	dc := &wire.DecodeContext{Database: "tenant_b", Username: "app"}

	// Schema-qualified query MUST be served from qualMock despite USE tenant_b.
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(qualSQL), mm, dc)
	if err != nil || !ok || resp == nil {
		t.Fatalf("schema-qualified query under USE tenant_b: want served, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
	}

	// Table-less pool check SELECT 1 MUST also be served despite USE tenant_b.
	respPing, okPing, missPing, errPing := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(pingSQL), mm, dc)
	if errPing != nil || !okPing || respPing == nil {
		t.Fatalf("table-less SELECT 1 under USE tenant_b: want served, got ok=%v resp=%v err=%v miss=%s", okPing, respPing, errPing, missPing)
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
}
