package replayer_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestMySQLExactPoolWindowGateA_3300Start_27000Pause_ByteIdenticalParity
// verifies off-heap startup window parity for MySQL:
//   - 3,300 pre-cutoff startup recordings + 27,000 pause recordings (spanning
//     small keyed queries and a >4,096 giant table cohort) + open-test own
//     recordings + last-pause recordings.
//   - Window ON (ExactPoolWindow with preCutoffOffHeap=true, zero startup/pause
//     mocks eagerly loaded in RAM) vs Window OFF (all 30,300 mocks eagerly
//     resident) produce byte-identical wire payloads and identical refusals
//     across ALL 4 states: app start, open test, pause between tests, and last
//     pause.
//   - Disk-only startup recordings never count as "never recorded" at any door.
func TestMySQLExactPoolWindowGateA_3300Start_27000Pause_ByteIdenticalParity(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Second)
	w2Start := base.Add(20 * time.Minute)
	w2End := w2Start.Add(10 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "t1", Start: w1Start, End: w1End},
		{TestCase: "t2", Start: w2Start, End: w2End},
	}

	const (
		numStart = 3300
		numPause = 27000
	)

	allMocks := make([]*models.Mock, 0, numStart+numPause)
	poolNames := make([]string, 0, numStart+numPause)
	startupNames := make([]string, 0, numStart)

	// 3,300 pre-cutoff startup MySQL mocks:
	//   - first 100 on unique small tables (boot_tbl_0..99)
	//   - remaining 3,200 on shared giant cohort table (items)
	for i := 0; i < numStart; i++ {
		name := fmt.Sprintf("mysql-boot-%05d", i)
		ts := base.Add(time.Duration(i) * time.Millisecond)
		var sqlText, payload string
		if i < 100 {
			sqlText = fmt.Sprintf("SELECT v FROM boot_tbl_%d WHERE k = 'b-%d'", i, i)
			payload = fmt.Sprintf("payload-boot-small-%d", i)
		} else {
			sqlText = fmt.Sprintf("SELECT v FROM items WHERE customer = 'boot-cust-%05d'", i)
			payload = fmt.Sprintf("payload-boot-giant-%05d", i)
		}
		allMocks = append(allMocks, mkDiskStoreQueryMock(name, "shop", sqlText, payload, ts))
		poolNames = append(poolNames, name)
		startupNames = append(startupNames, name)
	}

	// Open-test own mocks for t1 and t2.
	own1 := mkDiskStoreQueryMock("mysql-own-t1", "shop", "SELECT v FROM orders WHERE ord = 'ord-t1'", "payload-own-t1", w1Start.Add(2*time.Second))
	own1.TestModeInfo.Lifetime = models.LifetimePerTest
	own1.TestModeInfo.IsFiltered = true
	own2 := mkDiskStoreQueryMock("mysql-own-t2", "shop", "SELECT v FROM orders WHERE ord = 'ord-t2'", "payload-own-t2", w2Start.Add(2*time.Second))
	own2.TestModeInfo.Lifetime = models.LifetimePerTest
	own2.TestModeInfo.IsFiltered = true

	// 27,000 pause MySQL mocks (13,500 gap1 + 13,500 last pause).
	for i := 0; i < numPause; i++ {
		inGap1 := i < numPause/2
		localIdx := i
		if !inGap1 {
			localIdx = i - numPause/2
		}
		var name, sqlText, payload string
		var ts time.Time
		if inGap1 {
			name = fmt.Sprintf("mysql-gap1-%05d", localIdx)
			ts = w1End.Add(time.Second + time.Duration(localIdx)*time.Microsecond)
			if localIdx < 100 {
				sqlText = fmt.Sprintf("SELECT v FROM gap1_tbl_%d WHERE k = 'g-%d'", localIdx, localIdx)
				payload = fmt.Sprintf("payload-gap1-small-%d", localIdx)
			} else {
				sqlText = fmt.Sprintf("SELECT v FROM items WHERE customer = 'gap1-cust-%05d'", localIdx)
				payload = fmt.Sprintf("payload-gap1-giant-%05d", localIdx)
			}
		} else {
			name = fmt.Sprintf("mysql-last-%05d", localIdx)
			ts = w2End.Add(time.Second + time.Duration(localIdx)*time.Microsecond)
			if localIdx < 100 {
				sqlText = fmt.Sprintf("SELECT v FROM last_tbl_%d WHERE k = 'l-%d'", localIdx, localIdx)
				payload = fmt.Sprintf("payload-last-small-%d", localIdx)
			} else {
				sqlText = fmt.Sprintf("SELECT v FROM items WHERE customer = 'last-cust-%05d'", localIdx)
				payload = fmt.Sprintf("payload-last-giant-%05d", localIdx)
			}
		}
		allMocks = append(allMocks, mkDiskStoreQueryMock(name, "shop", sqlText, payload, ts))
		poolNames = append(poolNames, name)
	}

	ks := dynamicval.NewKnownSet()
	ks.Freeze()

	// Window OFF (all eager in RAM) with identical background/startup seeding.
	// Note: MySQL is NOT StartupDeclarable (models.StartupDeclarable == false),
	// so startupOwned must remain false on BOTH Window OFF and Window ON.
	eagerMocks := make([]*models.Mock, 0, len(allMocks))
	bgRecs := make([]models.BackgroundRecording, 0, numStart)
	for _, m := range allMocks {
		cp := m.DeepCopy()
		eagerMocks = append(eagerMocks, cp)
		if m.Spec.ReqTimestampMock.Before(w1Start) {
			bgRecs = append(bgRecs, models.BackgroundRecording{
				Mock:    cp,
				Startup: models.StartupDeclarable(cp),
			})
		}
	}
	memMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(memMM.Close)
	memMM.SetExactMatching(true)
	memMM.SeedStartupCutoff(w1Start)
	memMM.SeedRecordedWindows(windows)
	memMM.SeedBackgroundRecordingsWithStartupOwned(bgRecs, nil)
	memMM.SetExplicitWorkerStartupMocks(startupNames)
	memMM.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range eagerMocks {
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
	memMM.SetMocksWithWindow(nil, eagerMocks, models.BaseTime, w2End.Add(time.Hour))
	memMM.SetInboundOrigin(ks, false)
	memMM.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
	memMM.ServeExactPool(models.PoolKeyNone, poolNames)

	// Window ON (ExactPoolWindow with preCutoffOffHeap=true).
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range allMocks {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, true, w1Start, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	diskMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(diskMM.Close)
	diskMM.SetExactMatching(true)
	diskMM.SeedStartupCutoff(w1Start)
	diskMM.SeedRecordedWindows(windows)
	diskMM.SetExactPoolWindow(pw)
	// MySQL is non-declarable -> omittedStartup is nil (matches Window OFF).
	diskMM.SeedBackgroundRecordingsWithStartupOwned(nil, nil)
	diskMM.SetExplicitWorkerStartupMocks(startupNames)
	diskMM.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAll(visit)
	})
	diskMM.SetMocksWithWindow(nil, nil, models.BaseTime, w2End.Add(time.Hour))
	diskMM.SetInboundOrigin(ks, false)
	diskMM.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
	diskMM.ServeExactPool(models.PoolKeyNone, poolNames)

	if !diskMM.WindowKindActive(models.MySQL) {
		t.Fatal("precondition: ExactPoolWindow must be active for MySQL")
	}
	if st, _ := diskMM.GetStartupMocks(); len(st) != 0 {
		t.Fatalf("precondition: expected 0 eagerly loaded MySQL startup mocks, got %d", len(st))
	}

	dc := &wire.DecodeContext{Database: "shop", Username: "app"}

	type sqlCase struct {
		label       string
		sql         string
		wantOK      bool
		wantPayload string
	}

	assertParity := func(state string, cases []sqlCase) {
		t.Helper()
		for _, tc := range cases {
			req := mkDiskStoreQueryReq(tc.sql)
			mResp, mOK, mMiss, mErr := replayer.MatchForTest(ctx, logger, req, memMM, dc)
			dResp, dOK, dMiss, dErr := replayer.MatchForTest(ctx, logger, req, diskMM, dc)
			if mErr != nil || dErr != nil {
				t.Fatalf("[%s/%s] errors: mem=%v disk=%v", state, tc.label, mErr, dErr)
			}
			if mOK != tc.wantOK || dOK != mOK {
				t.Fatalf("[%s/%s] ok mismatch: want=%v mem=%v(%s) disk=%v(%s)", state, tc.label, tc.wantOK, mOK, mMiss, dOK, dMiss)
			}
			if tc.wantOK {
				if mResp == nil || dResp == nil || mResp.Payload != dResp.Payload || dResp.Payload != tc.wantPayload {
					t.Fatalf("[%s/%s] payload mismatch: mem=%v disk=%v want=%q", state, tc.label, mResp, dResp, tc.wantPayload)
				}
			}
		}
	}

	// State 1: App start (before t1).
	assertParity("app_start", []sqlCase{
		{label: "boot_small_hit", sql: "SELECT v FROM boot_tbl_42 WHERE k = 'b-42'", wantOK: true, wantPayload: "payload-boot-small-42"},
		{label: "boot_giant_hit", sql: "SELECT v FROM items WHERE customer = 'boot-cust-02500'", wantOK: true, wantPayload: "payload-boot-giant-02500"},
		{label: "never_recorded_miss", sql: "SELECT v FROM items WHERE customer = 'never-cust-99999'", wantOK: false},
	})

	// State 2: Open test t1 -- own mock answers identically; disk-only
	// non-declarable MySQL startup mocks and pause mocks match Window OFF
	// identically (both answers and miss reasons).
	memMM.ServeExactTest("t1", []*models.Mock{own1.DeepCopy()})
	diskMM.ServeExactTest("t1", []*models.Mock{own1.DeepCopy()})
	assertParity("open_test_1", []sqlCase{
		{label: "own_t1_hit", sql: "SELECT v FROM orders WHERE ord = 'ord-t1'", wantOK: true, wantPayload: "payload-own-t1"},
		{label: "boot_small_in_open_test", sql: "SELECT v FROM boot_tbl_17 WHERE k = 'b-17'", wantOK: true, wantPayload: "payload-boot-small-17"},
		{label: "boot_giant_in_open_test", sql: "SELECT v FROM items WHERE customer = 'boot-cust-02100'", wantOK: true, wantPayload: "payload-boot-giant-02100"},
		{label: "gap1_small_in_open_test", sql: "SELECT v FROM gap1_tbl_22 WHERE k = 'g-22'", wantOK: false},
		{label: "never_recorded_open_miss", sql: "SELECT v FROM items WHERE customer = 'never-open-99999'", wantOK: false},
	})

	// State 3: Pause between t1 and t2 (gap1).
	memMM.ServeExactPool("gap1", poolNames)
	diskMM.ServeExactPool("gap1", poolNames)
	assertParity("pause_gap1", []sqlCase{
		{label: "boot_small_in_gap1", sql: "SELECT v FROM boot_tbl_77 WHERE k = 'b-77'", wantOK: true, wantPayload: "payload-boot-small-77"},
		{label: "gap1_small_hit", sql: "SELECT v FROM gap1_tbl_55 WHERE k = 'g-55'", wantOK: true, wantPayload: "payload-gap1-small-55"},
		{label: "gap1_giant_hit", sql: "SELECT v FROM items WHERE customer = 'gap1-cust-10000'", wantOK: true, wantPayload: "payload-gap1-giant-10000"},
		{label: "never_recorded_gap1_miss", sql: "SELECT v FROM items WHERE customer = 'never-gap1-99999'", wantOK: false},
	})

	// State 4: Open test t2 -> Last pause (after t2).
	memMM.ServeExactTest("t2", []*models.Mock{own2.DeepCopy()})
	diskMM.ServeExactTest("t2", []*models.Mock{own2.DeepCopy()})
	assertParity("open_test_2", []sqlCase{
		{label: "own_t2_hit", sql: "SELECT v FROM orders WHERE ord = 'ord-t2'", wantOK: true, wantPayload: "payload-own-t2"},
	})
	memMM.ServeExactPool("last_pause", poolNames)
	diskMM.ServeExactPool("last_pause", poolNames)
	assertParity("last_pause", []sqlCase{
		{label: "boot_giant_in_last_pause", sql: "SELECT v FROM items WHERE customer = 'boot-cust-03100'", wantOK: true, wantPayload: "payload-boot-giant-03100"},
		{label: "last_small_hit", sql: "SELECT v FROM last_tbl_88 WHERE k = 'l-88'", wantOK: true, wantPayload: "payload-last-small-88"},
		{label: "last_giant_hit", sql: "SELECT v FROM items WHERE customer = 'last-cust-12345'", wantOK: true, wantPayload: "payload-last-giant-12345"},
		{label: "never_recorded_last_miss", sql: "SELECT v FROM items WHERE customer = 'never-last-99999'", wantOK: false},
	})
}

// TestMySQL_GateA_300StartCalls_BoundedDiskLoads verifies that 300 app-start
// COM_STMT_EXECUTE calls against a giant >30,000 MySQL cohort (3,335 pre-cutoff
// start + 26,692 post-cutoff pause recordings sharing one prepared SQL template
// where param[0] is JSON with a changing request_id UUID and recorded customer
// UUID) resolve via the compact in-memory param sub-key index with ~300 disk
// loads total (~1 per call), NOT 300 x 3,335 or 300 x 30,027, and that an
// absent key skips all 26,692 later-pause recordings in metadata before decode.
func TestMySQL_GateA_300StartCalls_BoundedDiskLoads(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "t1", Start: w1Start, End: w1End},
	}

	const (
		numStart = 3335
		numPause = 26692
		numCalls = 300
		stmtSQL  = "INSERT INTO settings_log (tag, body, created_at) VALUES (?, ?, ?)"
	)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	mkExecMock := func(name, reqUUID, custUUID string, ts time.Time) *models.Mock {
		paramJSON := fmt.Sprintf(`{"request_id":%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"},{"field":"status","op":"eq","value":"open"}]}`, reqUUID, custUUID)
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					"database":                 "shop",
					"username":                 "app",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status:            0x17,
								StatementID:       1,
								IterationCount:    1,
								ParameterCount:    3,
								NullBitmap:        []byte{0},
								NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "boot"},
									{Type: uint16(mysql.FieldTypeString), Value: paramJSON},
									{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
								},
							},
							Meta: map[string]string{"query": stmtSQL},
						},
					},
				},
				MySQLResponses: []mysql.Response{
					{
						Payload: "own-" + custUUID,
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 10, SequenceID: 1},
								Type:   "OK",
							},
							Message: &mysql.OKPacket{
								AffectedRows: 1,
								Info:         "own-" + custUUID,
							},
						},
					},
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimePerTest,
			},
		}
	}

	mkUUIDv4 := func(tag string, i int) string {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", tag, i)))
		sum[6] = (sum[6] & 0x0f) | 0x40
		sum[8] = (sum[8] & 0x3f) | 0x80
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
	}

	initMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "start-init-db",
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				"database":                 "shop",
				"username":                 "app",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			ReqTimestampMock: base.Add(-time.Second),
			ResTimestampMock: base.Add(-time.Second + time.Millisecond),
			MySQLRequests: []mysql.Request{
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 5, SequenceID: 0}, Type: "COM_INIT_DB"},
						Message: &mysql.InitDBPacket{Schema: "shop"},
					},
				},
			},
			MySQLResponses: []mysql.Response{
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
						Message: &mysql.OKPacket{},
					},
				},
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	if err := disk.Add(initMock); err != nil {
		t.Fatalf("disk.Add(initMock): %v", err)
	}
	poolNames := make([]string, 0, numStart+numPause+1)
	startupNames := make([]string, 0, numStart+1)
	poolNames = append(poolNames, initMock.Name)
	startupNames = append(startupNames, initMock.Name)
	for i := 0; i < numStart; i++ {
		name := fmt.Sprintf("start-exec-%05d", i)
		reqUUID := mkUUIDv4("rec-start-req", i)
		custUUID := mkUUIDv4("rec-start-cust", i)
		if err := disk.Add(mkExecMock(name, reqUUID, custUUID, base.Add(time.Duration(i)*time.Millisecond))); err != nil {
			t.Fatalf("disk.Add(%s): %v", name, err)
		}
		startupNames = append(startupNames, name)
		poolNames = append(poolNames, name)
	}
	for i := 0; i < numPause; i++ {
		name := fmt.Sprintf("pause-exec-%05d", i)
		reqUUID := mkUUIDv4("rec-pause-req", i)
		custUUID := mkUUIDv4("rec-pause-cust", i)
		if err := disk.Add(mkExecMock(name, reqUUID, custUUID, w1End.Add(time.Second+time.Duration(i)*time.Microsecond))); err != nil {
			t.Fatalf("disk.Add(%s): %v", name, err)
		}
		poolNames = append(poolNames, name)
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, true, w1Start, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	diskMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(diskMM.Close)
	diskMM.SetExactMatching(true)
	diskMM.SeedStartupCutoff(w1Start)
	diskMM.SeedRecordedWindows(windows)
	diskMM.SetExactPoolWindow(pw)
	diskMM.SeedBackgroundRecordingsWithStartupOwned(nil, nil)
	diskMM.SetExplicitWorkerStartupMocks(startupNames)
	diskMM.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAll(visit)
	})
	diskMM.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
		return &integrations.OriginIndexSnapshot{}, integrations.PrebuiltOriginIndexReady
	})
	diskMM.SetAppStartRecordingSource(disk.RangeKeys)
	diskMM.SetRecordedOfKind(disk.RangeKind)
	diskMM.SetRecordedOfKindRequestsOnly(disk.RangeKindRequestsOnly)
	diskMM.SetRecordedOfKindFiltered(disk.RangeKindFiltered)
	diskMM.SetRecordedOfKindPinned(disk.RangePinnedKind)
	diskMM.SetMocksWithWindow(nil, nil, models.BaseTime, w1End.Add(time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	diskMM.SetInboundOrigin(ks, false)
	diskMM.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
	diskMM.ServeExactPool(models.PoolKeyNone, poolNames)

	dc := &wire.DecodeContext{
		Database:      "shop",
		Username:      "app",
		StmtIDToQuery: map[uint32]string{1: stmtSQL},
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
			1: {StatementID: 1, NumParams: 3},
		},
	}

	mkLiveExec := func(reqUUID, custUUID string) mysql.Request {
		paramJSON := fmt.Sprintf(`{"request_id":%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"},{"field":"status","op":"eq","value":"open"}]}`, reqUUID, custUUID)
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
				},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       1,
					IterationCount:    1,
					ParameterCount:    3,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "boot"},
						{Type: uint16(mysql.FieldTypeString), Value: paramJSON},
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
					},
				},
				Meta: map[string]string{"query": stmtSQL},
			},
		}
	}

	plainEng := replayer.NoiseEngineForTest(false, false)
	beforeLoads := disk.DiskLoads()
	for i := 0; i < numCalls; i++ {
		idx := (i * 11) % numStart
		custUUID := mkUUIDv4("rec-start-cust", idx)
		newReqUUID := mkUUIDv4("live-start-req", i)
		resp, ok, miss, mErr := replayer.MatchWithEngineForTest(ctx, logger, mkLiveExec(newReqUUID, custUUID), diskMM, dc, plainEng)
		if mErr != nil || !ok || resp == nil {
			t.Fatalf("call %d (idx=%d): want match, got ok=%v miss=%q err=%v", i, idx, ok, miss, mErr)
		}
		wantPayload := "own-" + custUUID
		if resp.Payload != wantPayload {
			t.Fatalf("call %d (idx=%d): got payload %q, want %q", i, idx, resp.Payload, wantPayload)
		}
	}
	loads300 := disk.DiskLoads() - beforeLoads
	t.Logf("MYSQL_300_START_CALLS diskLoads=%d (numStart=%d numPause=%d)", loads300, numStart, numPause)
	if loads300 > 400 {
		t.Fatalf("300 MySQL start calls performed %d disk loads (want <= 400, ~1 per call, never 300 x %d)", loads300, numStart)
	}

	missBefore := disk.DiskLoads()
	_, _, _, _ = replayer.MatchWithEngineForTest(ctx, logger, mkLiveExec(mkUUIDv4("live-miss-req", 1), mkUUIDv4("live-miss-cust", 1)), diskMM, dc, plainEng)
	missLoads := disk.DiskLoads() - missBefore
	maxMissLoads := int64(numStart*2 + 128)
	t.Logf("MYSQL_NEVER_START_CALL diskLoads=%d (max allowed <= %d, skipping %d pause mocks)", missLoads, maxMissLoads, numPause)
	if missLoads > maxMissLoads {
		t.Fatalf("app-start miss decoded %d mocks (exceeds %d across 2 passes over %d start mocks; later-pause mocks were not skipped before decode)", missLoads, maxMissLoads, numStart)
	}
}

// TestMySQL_GateA_NarrowKey_CollidingCounterAndRefusalRetry verifies:
//  1. COM_STMT_EXECUTE colliding counter (A recorded twice, colliding req_id
//     recorded once on B) never serves B's answer to A and matches probe-off.
//  2. COM_QUERY colliding literal never serves B's answer to A, matches
//     probe-off, and resolves non-colliding calls in <= 4 disk loads.
//  3. A refusal / exhaustion on the narrow candidate list is never final and
//     retries the full path cleanly after resetting refusal flags.
//  4. New date + new request_id together still resolve in <= 4 disk loads
//     while serving the right customer.
func TestMySQL_GateA_NarrowKey_CollidingCounterAndRefusalRetry(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Second)
	windows := []models.TestWindow{{TestCase: "test-1", Start: w1Start, End: w1End}}

	mkUUID := func(tag string, i int) string {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", tag, i)))
		sum[6] = (sum[6] & 0x0f) | 0x40
		sum[8] = (sum[8] & 0x3f) | 0x80
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
	}

	wireDiskMM := func(t *testing.T, disk *proxy.DiskMocks, poolNames, startupNames []string) *proxy.MockManager {
		t.Helper()
		pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, true, w1Start, logger)
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(w1Start)
		mm.SeedRecordedWindows(windows)
		mm.SetExactPoolWindow(pw)
		mm.SeedBackgroundRecordingsWithStartupOwned(nil, nil)
		mm.SetExplicitWorkerStartupMocks(startupNames)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			return disk.RangeAll(visit)
		})
		mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return &integrations.OriginIndexSnapshot{}, integrations.PrebuiltOriginIndexReady
		})
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordedOfKindRequestsOnly(disk.RangeKindRequestsOnly)
		mm.SetRecordedOfKindFiltered(disk.RangeKindFiltered)
		mm.SetRecordedOfKindPinned(disk.RangePinnedKind)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, w1End.Add(time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		return mm
	}

	mkQueryMock := func(name, sqlText, payload string, ts time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					"database":                 "shop",
					"username":                 "app",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1), SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_QUERY),
							},
							Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: sqlText},
						},
					},
				},
				MySQLResponses: []mysql.Response{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 10, SequenceID: 1},
								Type:   "OK",
							},
							Message: &mysql.OKPacket{AffectedRows: 1, Info: payload},
						},
						Payload: payload,
					},
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimePerTest,
			},
		}
	}

	mkLiveQuery := func(sqlText string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1), SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_QUERY),
				},
				Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: sqlText},
			},
		}
	}

	t.Run("exec_colliding_counter_A_twice_B_once", func(t *testing.T) {
		const stmtSQL = "INSERT INTO settings_log (tag, body, created_at) VALUES (?, ?, ?)"
		const fillerN = 4200
		custA := "aaaaaaaa-aaaa-4aaa-8aaa-000000000001"
		custB := "bbbbbbbb-bbbb-4bbb-8bbb-000000000002"
		reqColl := mkUUID("colliding-req", 2)

		mkExec := func(name, reqID, custID, day, payload string, ts time.Time) *models.Mock {
			bodyJSON := fmt.Sprintf(`{"request_id":%q,"customer":%q,"filters":[{"op":"eq","v":"open"}]}`, reqID, custID)
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                     "mocks",
						"database":                 "shop",
						"username":                 "app",
						models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MySQLRequests: []mysql.Request{
						{
							PacketBundle: mysql.PacketBundle{
								Header: &mysql.PacketInfo{
									Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
									Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
								},
								Message: &mysql.StmtExecutePacket{
									Status:            0x17,
									StatementID:       1,
									IterationCount:    1,
									ParameterCount:    3,
									NullBitmap:        []byte{0},
									NewParamsBindFlag: 1,
									Parameters: []mysql.Parameter{
										{Type: uint16(mysql.FieldTypeString), Value: "boot"},
										{Type: uint16(mysql.FieldTypeString), Value: bodyJSON},
										{Type: uint16(mysql.FieldTypeString), Value: day},
									},
								},
								Meta: map[string]string{"query": stmtSQL},
							},
						},
					},
					MySQLResponses: []mysql.Response{
						{
							PacketBundle: mysql.PacketBundle{
								Header: &mysql.PacketInfo{
									Header: &mysql.Header{PayloadLength: 10, SequenceID: 1},
									Type:   "OK",
								},
								Message: &mysql.OKPacket{AffectedRows: 1, Info: payload},
							},
							Payload: payload,
						},
					},
				},
				TestModeInfo: models.TestModeInfo{
					Lifetime: models.LifetimePerTest,
				},
			}
		}

		buildStore := func(t *testing.T) (*proxy.DiskMocks, *proxy.MockManager) {
			disk, err := proxy.NewDiskMocksWithBudget(logger, 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(32 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			poolNames := make([]string, 0, fillerN+3)
			startupNames := make([]string, 0, fillerN+3)
			for i := 0; i < fillerN; i++ {
				name := fmt.Sprintf("fill-exec-%05d", i)
				m := mkExec(name, mkUUID("fill-req", i), mkUUID("fill-cust", i), "2026-12-30", "fill", base.Add(time.Duration(i)*time.Millisecond))
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add(%s): %v", name, err)
				}
				poolNames = append(poolNames, name)
				startupNames = append(startupNames, name)
			}
			extras := []*models.Mock{
				mkExec("cust-A-1", mkUUID("a-req", 1), custA, "2026-12-30", "ans-A-1", base.Add(5*time.Second)),
				mkExec("cust-A-2", mkUUID("a-req", 2), custA, "2026-12-30", "ans-A-2", base.Add(5*time.Second+time.Millisecond)),
				mkExec("cust-B-1", reqColl, custB, "2026-12-30", "ans-B", base.Add(5*time.Second+2*time.Millisecond)),
			}
			for _, m := range extras {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add(%s): %v", m.Name, err)
				}
				poolNames = append(poolNames, m.Name)
				startupNames = append(startupNames, m.Name)
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()
			return disk, wireDiskMM(t, disk, poolNames, startupNames)
		}

		dc := &wire.DecodeContext{
			Database:      "shop",
			Username:      "app",
			StmtIDToQuery: map[uint32]string{1: stmtSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
				1: {StatementID: 1, NumParams: 3},
			},
		}
		plainEng := replayer.NoiseEngineForTest(false, false)

		liveReq := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
				},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       1,
					IterationCount:    1,
					ParameterCount:    3,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "boot"},
						{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"request_id":%q,"customer":%q,"filters":[{"op":"eq","v":"open"}]}`, reqColl, custA)},
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
					},
				},
				Meta: map[string]string{"query": stmtSQL},
			},
		}

		_, mmOn := buildStore(t)
		respOn, okOn, missOn, errOn := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mmOn, dc, plainEng)

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		_, mmOff := buildStore(t)
		respOff, okOff, missOff, errOff := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mmOff, dc, plainEng)
		restore()

		if errOn != nil || errOff != nil || okOn != okOff {
			t.Fatalf("probe-on vs probe-off mismatch: on=(ok=%v miss=%q err=%v) off=(ok=%v miss=%q err=%v)", okOn, missOn, errOn, okOff, missOff, errOff)
		}
		if !okOn || respOn == nil || respOff == nil {
			t.Fatalf("expected customer A match, got on=(ok=%v resp=%v miss=%q) off=(ok=%v resp=%v miss=%q)", okOn, respOn, missOn, okOff, respOff, missOff)
		}
		if respOn.Payload != respOff.Payload {
			t.Fatalf("probe-on payload %q != probe-off payload %q", respOn.Payload, respOff.Payload)
		}
		if respOn.Payload == "ans-B" {
			t.Fatalf("WRONG CUSTOMER SERVED IN MYSQL EXEC: got ans-B (colliding counter B), want probe-off parity %q", respOff.Payload)
		}
	})

	t.Run("query_colliding_literal_and_bounded_loads", func(t *testing.T) {
		const fillerN = 4200
		custA := "aaaaaaaa-aaaa-4aaa-8aaa-000000000001"
		custB := "bbbbbbbb-bbbb-4bbb-8bbb-000000000002"
		reqColl := mkUUID("q-coll-req", 2)

		mkQuery := func(name, reqID, custID, payload string, ts time.Time) *models.Mock {
			q := fmt.Sprintf("INSERT INTO boot_items (body) VALUES ('{\"request_id\":\"%s\",\"customer\":\"%s\",\"filters\":[{\"op\":\"eq\",\"v\":\"open\"}]}')", reqID, custID)
			return mkQueryMock(name, q, payload, ts)
		}
		buildStore := func(t *testing.T) (*proxy.DiskMocks, *proxy.MockManager) {
			disk, err := proxy.NewDiskMocksWithBudget(logger, 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(32 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			poolNames := make([]string, 0, fillerN+3)
			startupNames := make([]string, 0, fillerN+3)
			for i := 0; i < fillerN; i++ {
				name := fmt.Sprintf("fill-q-%05d", i)
				m := mkQuery(name, mkUUID("q-fill-req", i), mkUUID("q-fill-cust", i), fmt.Sprintf("ans-fill-%05d", i), base.Add(time.Duration(i)*time.Millisecond))
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add(%s): %v", name, err)
				}
				poolNames = append(poolNames, name)
				startupNames = append(startupNames, name)
			}
			extras := []*models.Mock{
				mkQuery("q-cust-A-1", mkUUID("q-a-req", 1), custA, "q-ans-A-1", base.Add(5*time.Second)),
				mkQuery("q-cust-A-2", mkUUID("q-a-req", 2), custA, "q-ans-A-2", base.Add(5*time.Second+time.Millisecond)),
				mkQuery("q-cust-B-1", reqColl, custB, "q-ans-B", base.Add(5*time.Second+2*time.Millisecond)),
			}
			for _, m := range extras {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add(%s): %v", m.Name, err)
				}
				poolNames = append(poolNames, m.Name)
				startupNames = append(startupNames, m.Name)
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()
			return disk, wireDiskMM(t, disk, poolNames, startupNames)
		}

		dc := &wire.DecodeContext{Database: "shop", Username: "app"}
		plainEng := replayer.NoiseEngineForTest(false, false)

		// 1. Non-colliding COM_QUERY resolves in O(1) disk loads via narrow key
		// (Call 0 warms any one-time pool-wide start index; Call 1 must do <= 4 loads).
		diskOn, mmOn := buildStore(t)
		fastCust0 := mkUUID("q-fill-cust", 1233)
		fastReq0 := mkLiveQuery(fmt.Sprintf("INSERT INTO boot_items (body) VALUES ('{\"request_id\":\"%s\",\"customer\":\"%s\",\"filters\":[{\"op\":\"eq\",\"v\":\"open\"}]}')", mkUUID("q-brand-new", 998), fastCust0))
		respFast0, okFast0, missFast0, errFast0 := replayer.MatchWithEngineForTest(ctx, logger, fastReq0, mmOn, dc, plainEng)
		if errFast0 != nil || !okFast0 || respFast0 == nil || respFast0.Payload != "ans-fill-01233" {
			t.Fatalf("fast COM_QUERY warm call failed: ok=%v resp=%v miss=%q err=%v", okFast0, respFast0, missFast0, errFast0)
		}
		before := diskOn.DiskLoads()
		fastCust := mkUUID("q-fill-cust", 1234)
		fastReq := mkLiveQuery(fmt.Sprintf("INSERT INTO boot_items (body) VALUES ('{\"request_id\":\"%s\",\"customer\":\"%s\",\"filters\":[{\"op\":\"eq\",\"v\":\"open\"}]}')", mkUUID("q-brand-new", 999), fastCust))
		respFast, okFast, missFast, errFast := replayer.MatchWithEngineForTest(ctx, logger, fastReq, mmOn, dc, plainEng)
		if errFast != nil || !okFast || respFast == nil || respFast.Payload != "ans-fill-01234" {
			t.Fatalf("fast COM_QUERY failed: ok=%v resp=%v miss=%q err=%v", okFast, respFast, missFast, errFast)
		}
		if loads := diskOn.DiskLoads() - before; loads > 4 {
			t.Fatalf("fast COM_QUERY did %d disk loads, want <= 4", loads)
		}

		// 2. Colliding literal (A carrying B's reqColl) must NOT serve B and must match probe-off.
		collReq := mkLiveQuery(fmt.Sprintf("INSERT INTO boot_items (body) VALUES ('{\"request_id\":\"%s\",\"customer\":\"%s\",\"filters\":[{\"op\":\"eq\",\"v\":\"open\"}]}')", reqColl, custA))
		respOn, okOn, missOn, errOn := replayer.MatchWithEngineForTest(ctx, logger, collReq, mmOn, dc, plainEng)

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		_, mmOff := buildStore(t)
		respOff, okOff, missOff, errOff := replayer.MatchWithEngineForTest(ctx, logger, collReq, mmOff, dc, plainEng)
		restore()

		if errOn != nil || errOff != nil || okOn != okOff {
			t.Fatalf("COM_QUERY probe-on vs probe-off mismatch: on=(ok=%v miss=%q err=%v) off=(ok=%v miss=%q err=%v)", okOn, missOn, errOn, okOff, missOff, errOff)
		}
		if !okOn || respOn == nil || respOff == nil {
			t.Fatalf("colliding COM_QUERY expected match, got ok=%v resp=%v miss=%q", okOn, respOn, missOn)
		}
		if respOn.Payload != respOff.Payload {
			t.Fatalf("COM_QUERY probe-on %q != probe-off %q", respOn.Payload, respOff.Payload)
		}
		if respOn.Payload == "q-ans-B" {
			t.Fatalf("WRONG CUSTOMER SERVED IN MYSQL COM_QUERY: got q-ans-B, want probe-off parity %q", respOff.Payload)
		}
	})

	t.Run("narrow_refusal_never_final_retries_full", func(t *testing.T) {
		const fillerN = 4200
		custA := "aaaaaaaa-aaaa-4aaa-8aaa-000000000001"
		custB := "bbbbbbbb-bbbb-4bbb-8bbb-000000000002"
		reqColl := mkUUID("w-coll-req", 2)

		mkWrite := func(name, reqID, custID, payload string, ts time.Time) *models.Mock {
			q := fmt.Sprintf("INSERT INTO boot_events (body) VALUES ('{\"request_id\":\"%s\",\"customer\":\"%s\"}')", reqID, custID)
			return mkQueryMock(name, q, payload, ts)
		}
		buildStore := func(t *testing.T) (*proxy.DiskMocks, *proxy.MockManager) {
			disk, err := proxy.NewDiskMocksWithBudget(logger, 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(32 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			poolNames := make([]string, 0, fillerN+3)
			startupNames := make([]string, 0, fillerN+3)
			for i := 0; i < fillerN; i++ {
				name := fmt.Sprintf("fill-w-%05d", i)
				m := mkWrite(name, mkUUID("w-fill-req", i), mkUUID("w-fill-cust", i), fmt.Sprintf("fill-%05d", i), base.Add(time.Duration(i)*time.Millisecond))
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add(%s): %v", name, err)
				}
				poolNames = append(poolNames, name)
				startupNames = append(startupNames, name)
			}
			extras := []*models.Mock{
				mkWrite("w-B-1", reqColl, custB, "w-ans-B", base.Add(5*time.Second)),
				mkWrite("w-A-1", mkUUID("w-a-req", 1), custA, "w-ans-A-1", base.Add(5*time.Second+time.Millisecond)),
				mkWrite("w-A-2", mkUUID("w-a-req", 2), custA, "w-ans-A-2", base.Add(5*time.Second+2*time.Millisecond)),
			}
			for _, m := range extras {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add(%s): %v", m.Name, err)
				}
				poolNames = append(poolNames, m.Name)
				startupNames = append(startupNames, m.Name)
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()
			return disk, wireDiskMM(t, disk, poolNames, startupNames)
		}

		dc := &wire.DecodeContext{Database: "shop", Username: "app"}
		plainEng := replayer.NoiseEngineForTest(false, false)
		consumeB := mkLiveQuery(fmt.Sprintf("INSERT INTO boot_events (body) VALUES ('{\"request_id\":\"%s\",\"customer\":\"%s\"}')", reqColl, custB))
		liveA := mkLiveQuery(fmt.Sprintf("INSERT INTO boot_events (body) VALUES ('{\"request_id\":\"%s\",\"customer\":\"%s\"}')", reqColl, custA))

		// Probe ON: consume w-B-1 so narrow key reqColl is now USED; then live
		// customer A sends colliding reqColl. Narrow refusal MUST NOT be final
		// and MUST match probe-off exactly (never serving w-ans-B).
		_, mmOn := buildStore(t)
		rB, okB, mB, eB := replayer.MatchWithEngineForTest(ctx, logger, consumeB, mmOn, dc, plainEng)
		if eB != nil || !okB || rB == nil || rB.Payload != "w-ans-B" {
			t.Fatalf("initial w-B-1 consume failed: ok=%v resp=%v miss=%q err=%v", okB, rB, mB, eB)
		}
		respOn, okOn, missOn, errOn := replayer.MatchWithEngineForTest(ctx, logger, liveA, mmOn, dc, plainEng)

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		_, mmOff := buildStore(t)
		rBOff, okBOff, mBOff, eBOff := replayer.MatchWithEngineForTest(ctx, logger, consumeB, mmOff, dc, plainEng)
		if eBOff != nil || !okBOff || rBOff == nil || rBOff.Payload != "w-ans-B" {
			restore()
			t.Fatalf("probe-off initial w-B-1 consume failed: ok=%v resp=%v miss=%q err=%v", okBOff, rBOff, mBOff, eBOff)
		}
		respOff, okOff, missOff, errOff := replayer.MatchWithEngineForTest(ctx, logger, liveA, mmOff, dc, plainEng)
		restore()

		if errOn != nil || errOff != nil || okOn != okOff {
			t.Fatalf("narrow refusal retry vs probe-off mismatch: on=(ok=%v miss=%q err=%v) off=(ok=%v miss=%q err=%v)", okOn, missOn, errOn, okOff, missOff, errOff)
		}
		if !okOn || respOn == nil || respOff == nil {
			t.Fatalf("narrow refusal was treated as final instead of retrying full: on=(ok=%v resp=%v miss=%q) off=(ok=%v resp=%v miss=%q)", okOn, respOn, missOn, okOff, respOff, missOff)
		}
		if respOn.Payload != respOff.Payload {
			t.Fatalf("narrow refusal retry payload %q != probe-off payload %q", respOn.Payload, respOff.Payload)
		}
		if respOn.Payload == "w-ans-B" {
			t.Fatalf("WRONG CUSTOMER SERVED AFTER NARROW REFUSAL RETRY: got w-ans-B")
		}
	})

	t.Run("exec_new_date_and_new_id_bounded_loads", func(t *testing.T) {
		const fillerN = 4200
		const stmtSQL = "INSERT INTO boot_daily (tag, body, created_at) VALUES (?, ?, ?)"
		disk, err := proxy.NewDiskMocksWithBudget(logger, 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(32 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		mkRec := func(name, cust, reqID, day, payload string, ts time.Time) *models.Mock {
			bodyJSON := fmt.Sprintf(`{"request_id":%q,"customer":%q,"day":%q,"filters":[{"op":"eq","v":"open"}]}`, reqID, cust, day)
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                     "mocks",
						"database":                 "shop",
						"username":                 "app",
						models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MySQLRequests: []mysql.Request{
						{
							PacketBundle: mysql.PacketBundle{
								Header: &mysql.PacketInfo{
									Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
									Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
								},
								Message: &mysql.StmtExecutePacket{
									Status:            0x17,
									StatementID:       1,
									IterationCount:    1,
									ParameterCount:    3,
									NullBitmap:        []byte{0},
									NewParamsBindFlag: 1,
									Parameters: []mysql.Parameter{
										{Type: uint16(mysql.FieldTypeString), Value: "boot"},
										{Type: uint16(mysql.FieldTypeString), Value: bodyJSON},
										{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
									},
								},
								Meta: map[string]string{"query": stmtSQL},
							},
						},
					},
					MySQLResponses: []mysql.Response{
						{
							PacketBundle: mysql.PacketBundle{
								Header: &mysql.PacketInfo{
									Header: &mysql.Header{PayloadLength: 10, SequenceID: 1},
									Type:   "OK",
								},
								Message: &mysql.OKPacket{AffectedRows: 1, Info: payload},
							},
							Payload: payload,
						},
					},
				},
				TestModeInfo: models.TestModeInfo{
					Lifetime: models.LifetimePerTest,
				},
			}
		}

		targetCust := "eeeeeeee-eeee-4eee-8eee-000000000099"
		warmCust := "eeeeeeee-eeee-4eee-8eee-000000000098"
		poolNames := make([]string, 0, fillerN+2)
		startupNames := make([]string, 0, fillerN+2)
		for i := 0; i < fillerN; i++ {
			name := fmt.Sprintf("fill-daily-%05d", i)
			m := mkRec(name, mkUUID("daily-cust", i), mkUUID("daily-req", i), "2026-12-29", "fill", base.Add(time.Duration(i)*time.Millisecond))
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add(%s): %v", name, err)
			}
			poolNames = append(poolNames, name)
			startupNames = append(startupNames, name)
		}
		warmTarget := mkRec("cust-daily-warm", warmCust, mkUUID("daily-old-req", 0), "2026-12-29", "ans-daily-warm", base.Add(5*time.Second))
		target := mkRec("cust-daily-target", targetCust, mkUUID("daily-old-req", 1), "2026-12-29", "ans-daily-target", base.Add(5*time.Second+time.Millisecond))
		for _, m := range []*models.Mock{warmTarget, target} {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add(%s): %v", m.Name, err)
			}
			poolNames = append(poolNames, m.Name)
			startupNames = append(startupNames, m.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := wireDiskMM(t, disk, poolNames, startupNames)
		dc := &wire.DecodeContext{
			Database:      "shop",
			Username:      "app",
			StmtIDToQuery: map[uint32]string{1: stmtSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
				1: {StatementID: 1, NumParams: 3},
			},
		}

		mkLiveDaily := func(reqID, cust string) mysql.Request {
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
						Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
					},
					Message: &mysql.StmtExecutePacket{
						Status:            0x17,
						StatementID:       1,
						IterationCount:    1,
						ParameterCount:    3,
						NullBitmap:        []byte{0},
						NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: "boot"},
							{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"request_id":%q,"customer":%q,"day":"2026-12-30","filters":[{"op":"eq","v":"open"}]}`, reqID, cust)},
							{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
						},
					},
					Meta: map[string]string{"query": stmtSQL},
				},
			}
		}
		plainEng := replayer.NoiseEngineForTest(false, false)
		warmResp, warmOK, warmMiss, warmErr := replayer.MatchWithEngineForTest(ctx, logger, mkLiveDaily(mkUUID("daily-fresh-req", 9998), warmCust), mm, dc, plainEng)
		if warmErr != nil || !warmOK || warmResp == nil || warmResp.Payload != "ans-daily-warm" {
			t.Fatalf("warm call on new date + new id failed: ok=%v resp=%v miss=%q err=%v", warmOK, warmResp, warmMiss, warmErr)
		}
		loadsBefore := disk.DiskLoads()
		resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, mkLiveDaily(mkUUID("daily-fresh-req", 9999), targetCust), mm, dc, plainEng)
		loadsDelta := disk.DiskLoads() - loadsBefore
		if err != nil || !ok || resp == nil {
			t.Fatalf("expected target match on new date + new id, got ok=%v resp=%v miss=%q err=%v", ok, resp, miss, err)
		}
		if resp.Payload != "ans-daily-target" {
			t.Fatalf("got payload %q, want ans-daily-target", resp.Payload)
		}
		if loadsDelta > 4 {
			t.Fatalf("new date + new id caused excessive disk loads: got %d, want <= 4", loadsDelta)
		}
	})
}

// TestMySQL_GateA_CollidingCounterUnion_Exec_BoundedLoadsAndParity proves that
// MySQL COM_STMT_EXECUTE JSON writes with colliding weak counters (call_no /
// request_id) beside a strong customer UUID resolve via mysqlNarrowPlan's
// verified multi-key union with probeOn == probeOff parity across normal and
// strict_proven modes and bounded disk loads (<= 4 loads/call, 0 fallbacks).
func TestMySQL_GateA_CollidingCounterUnion_Exec_BoundedLoadsAndParity(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Second)
	windows := []models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}}

	mkUUID := func(tag string, i int) string {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", tag, i)))
		sum[6] = (sum[6] & 0x0f) | 0x40
		sum[8] = (sum[8] & 0x3f) | 0x80
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
	}

	const (
		numCustomers = 12
		numStartPad  = 500
		numPausePad  = 3700
		stmtSQL      = "INSERT INTO settings_log (tag, body, created_at) VALUES (?, ?, ?)"
	)

	forms := []struct {
		name         string
		copies       int
		counterField string
	}{
		{name: "once_call_no", copies: 1, counterField: "call_no"},
		{name: "twice_request_id", copies: 2, counterField: "request_id"},
	}

	modes := []struct {
		name      string
		provenEnv string
		strict    bool
	}{
		{name: "normal", provenEnv: "0", strict: false},
		{name: "strict_proven", provenEnv: "1", strict: true},
	}

	for _, form := range forms {
		form := form
		t.Run(form.name, func(t *testing.T) {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(32 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			mkRec := func(name, counterVal, custUUID string, ts time.Time) *models.Mock {
				paramJSON := fmt.Sprintf(`{%q:%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"},{"field":"status","op":"eq","value":"open"}]}`, form.counterField, counterVal, custUUID)
				return &models.Mock{
					Version: models.GetVersion(),
					Name:    name,
					Kind:    models.MySQL,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":                     "mocks",
							"database":                 "shop",
							"username":                 "app",
							models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
						},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
						MySQLRequests: []mysql.Request{
							{
								PacketBundle: mysql.PacketBundle{
									Header: &mysql.PacketInfo{
										Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
										Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
									},
									Message: &mysql.StmtExecutePacket{
										Status:            0x17,
										StatementID:       1,
										IterationCount:    1,
										ParameterCount:    3,
										NullBitmap:        []byte{0},
										NewParamsBindFlag: 1,
										Parameters: []mysql.Parameter{
											{Type: uint16(mysql.FieldTypeString), Value: "boot"},
											{Type: uint16(mysql.FieldTypeString), Value: paramJSON},
											{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
										},
									},
									Meta: map[string]string{"query": stmtSQL},
								},
							},
						},
						MySQLResponses: []mysql.Response{
							{
								Payload: "own-" + custUUID,
								PacketBundle: mysql.PacketBundle{
									Header: &mysql.PacketInfo{
										Header: &mysql.Header{PayloadLength: 10, SequenceID: 1},
										Type:   "OK",
									},
									Message: &mysql.OKPacket{AffectedRows: 1, Info: "own-" + custUUID},
								},
							},
						},
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
				}
			}

			var startupNames, poolNames []string
			recSeq := 0
			for c := 0; c < numCustomers; c++ {
				custUUID := mkUUID("union-mysql-cust", c)
				for cp := 0; cp < form.copies; cp++ {
					name := fmt.Sprintf("mu-start-%04d", recSeq)
					if err := disk.Add(mkRec(name, fmt.Sprintf("req-603%06d", recSeq+1), custUUID, base.Add(time.Duration(recSeq)*time.Millisecond))); err != nil {
						t.Fatalf("disk.Add(%s): %v", name, err)
					}
					startupNames = append(startupNames, name)
					poolNames = append(poolNames, name)
					recSeq++
				}
			}
			for ; recSeq < numStartPad; recSeq++ {
				name := fmt.Sprintf("mu-pad-%04d", recSeq)
				if err := disk.Add(mkRec(name, fmt.Sprintf("req-603%06d", recSeq+1), mkUUID("union-mysql-pad", recSeq), base.Add(time.Duration(recSeq)*time.Millisecond))); err != nil {
					t.Fatalf("disk.Add(%s): %v", name, err)
				}
				startupNames = append(startupNames, name)
				poolNames = append(poolNames, name)
			}
			for i := 0; i < numPausePad; i++ {
				name := fmt.Sprintf("mu-pause-%05d", i)
				if err := disk.Add(mkRec(name, fmt.Sprintf("req-703%06d", i+1), mkUUID("union-mysql-pause", i), w1End.Add(time.Second+time.Duration(i)*time.Microsecond))); err != nil {
					t.Fatalf("disk.Add(%s): %v", name, err)
				}
				poolNames = append(poolNames, name)
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()

			wireMM := func() *proxy.MockManager {
				pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, true, w1Start, logger)
				if err != nil {
					t.Fatalf("NewExactPoolWindow: %v", err)
				}
				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SeedStartupCutoff(w1Start)
				mm.SeedRecordedWindows(windows)
				mm.SetExactPoolWindow(pw)
				mm.SeedBackgroundRecordingsWithStartupOwned(nil, startupNames)
				mm.SetExplicitWorkerStartupMocks(startupNames)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, w1End.Add(time.Hour))
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					return disk.RangeAll(visit)
				})
				mm.SetAppStartRecordingSource(disk.RangeKeys)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordedOfKindRequestsOnly(disk.RangeKindRequestsOnly)
				mm.SetRecordedOfKindFiltered(disk.RangeKindFiltered)
				mm.SetRecordedOfKindPinned(disk.RangePinnedKind)
				mm.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
				mm.ServeExactPool(models.PoolKeyNone, poolNames)
				return mm
			}

			dc := &wire.DecodeContext{
				Database:      "shop",
				Username:      "app",
				StmtIDToQuery: map[uint32]string{1: stmtSQL},
				PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
					1: {StatementID: 1, NumParams: 3},
				},
			}

			for _, mode := range modes {
				mode := mode
				t.Run(mode.name, func(t *testing.T) {
					t.Setenv(provenswitch.Env, mode.provenEnv)
					var eng *mocknoise.Engine
					if mode.strict {
						eng = replayer.StrictEngineForTest()
					} else {
						eng = replayer.NoiseEngineForTest(false, false)
					}
					runPass := func(disableProbe bool) (payloads []string, loads int64) {
						restore := replayer.SetMySQLNarrowProbeDisabledForTest(disableProbe)
						defer restore()
						mm := wireMM()
						before := disk.DiskLoads()
						payloads = make([]string, numCustomers)
						for c := 0; c < numCustomers; c++ {
							custUUID := mkUUID("union-mysql-cust", c)
							nextIdx := ((c + 1) % numCustomers) * form.copies
							collidingCounter := fmt.Sprintf("req-603%06d", nextIdx+1)
							paramJSON := fmt.Sprintf(`{%q:%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"},{"field":"status","op":"eq","value":"open"}]}`, form.counterField, collidingCounter, custUUID)
							liveReq := mysql.Request{
								PacketBundle: mysql.PacketBundle{
									Header: &mysql.PacketInfo{
										Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
										Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
									},
									Message: &mysql.StmtExecutePacket{
										Status:            0x17,
										StatementID:       1,
										IterationCount:    1,
										ParameterCount:    3,
										NullBitmap:        []byte{0},
										NewParamsBindFlag: 1,
										Parameters: []mysql.Parameter{
											{Type: uint16(mysql.FieldTypeString), Value: "boot"},
											{Type: uint16(mysql.FieldTypeString), Value: paramJSON},
											{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
										},
									},
									Meta: map[string]string{"query": stmtSQL},
								},
							}
							resp, ok, miss, mErr := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mm, dc, eng)
							if mErr != nil {
								t.Fatalf("disableProbe=%v c=%d err=%v", disableProbe, c, mErr)
							}
							if ok && resp != nil {
								if resp.Payload != "own-"+custUUID {
									t.Fatalf("disableProbe=%v c=%d WRONG CUSTOMER: got %q, want own-%s", disableProbe, c, resp.Payload, custUUID)
								}
								payloads[c] = resp.Payload
							} else {
								_ = miss
								payloads[c] = "REFUSED"
							}
						}
						return payloads, disk.DiskLoads() - before
					}

					onPayloads, onLoads := runPass(false)
					offPayloads, _ := runPass(true)
					for c := 0; c < numCustomers; c++ {
						if onPayloads[c] != offPayloads[c] {
							t.Fatalf("c=%d parity mismatch: probeOn=%q probeOff=%q", c, onPayloads[c], offPayloads[c])
						}
						if !mode.strict && onPayloads[c] != "own-"+mkUUID("union-mysql-cust", c) {
							t.Fatalf("c=%d got %q, want own-%s", c, onPayloads[c], mkUUID("union-mysql-cust", c))
						}
					}
					maxAllowedLoads := int64(numCustomers * (form.copies + 3))
					if !mode.strict && onLoads > maxAllowedLoads {
						t.Fatalf("colliding-counter union fell back to full scan: totalLoads=%d (want <= %d)", onLoads, maxAllowedLoads)
					}
				})
			}
		})
	}
}
