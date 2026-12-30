package replayer_test

import (
	"context"
	"crypto/md5"
	"fmt"
	"strconv"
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

func w2000TestUUID(n int) string {
	h := []byte(fmt.Sprintf("%x", md5.Sum([]byte(strconv.Itoa(n)))))
	h[12], h[16] = '4', 'a'
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[:8], h[8:12], h[12:16], h[16:20], h[20:])
}

type w2000Fixture struct {
	mm        *proxy.MockManager
	disk      *proxy.DiskMocks
	windows   []models.TestWindow
	p1to3Pool []string
	allPool   []string
	dc        *wire.DecodeContext
	perPause  int
}

func newW2000Fixture(t *testing.T, perPause int) *w2000Fixture {
	t.Helper()
	const (
		stmtSelectSQL = "SELECT value FROM settings WHERE JSON_CONTAINS(?, tag) LIMIT ?"
		stmtInsertSQL = "INSERT INTO log(id) VALUES (?)"
	)
	base := time.Date(2026, 12, 30, 2, 21, 0, 0, time.UTC)
	windows := make([]models.TestWindow, 10)
	for i := 0; i < 10; i++ {
		ws := base.Add(time.Duration(10+i*10) * time.Second)
		windows[i] = models.TestWindow{
			TestCase: fmt.Sprintf("get-t-by-id-%d", i+1),
			Start:    ws,
			End:      ws.Add(time.Second),
		}
	}

	mkInsert := func(name string, id int, ts time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					"database":                 "shop",
					"connID":                   "2",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					models.PIIMetadataKey:      "v1:aaaaaaaaaaaaaaaaaaaaaaaa",
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(200 * time.Microsecond),
				MySQLRequests: []mysql.Request{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 51, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status:            0x17,
								StatementID:       7,
								IterationCount:    1,
								ParameterCount:    1,
								NullBitmap:        []byte{0},
								NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: w2000TestUUID(id)},
								},
							},
							Meta: map[string]string{"query": stmtInsertSQL},
						},
					},
				},
				MySQLResponses: []mysql.Response{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 7, SequenceID: 1},
								Type:   "OK",
							},
							Message: &mysql.OKPacket{AffectedRows: 1},
						},
					},
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
	}

	mkSelect := func(name string, id int, ts time.Time) *models.Mock {
		maskedEmail := fmt.Sprintf("masked-%d@example.invalid", id)
		paramJSON := fmt.Sprintf(`{"request_id":%q,"customer":%q,"email":%q}`, w2000TestUUID(id+600000000), w2000TestUUID(id), maskedEmail)
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			Noise:   []string{"^" + maskedEmail + "$"},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                      "mocks",
					"database":                  "shop",
					"connID":                    "2",
					models.MetadataLifetimeKey:  models.MetadataLifetimePerTest,
					models.PIIMetadataKey:       "v1:bbbbbbbbbbbbbbbbbbbbbbbb",
					models.PIIFieldsMetadataKey: "email: mysql.email",
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(200 * time.Microsecond),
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
								ParameterCount:    2,
								NullBitmap:        []byte{0},
								NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: paramJSON},
									{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
								},
							},
							Meta: map[string]string{"query": stmtSelectSQL},
						},
					},
				},
				MySQLResponses: []mysql.Response{
					{
						Payload: fmt.Sprintf("own-%d", id),
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 10, SequenceID: 1},
								Type:   "BinaryProtocolResultSet",
							},
							Message: &mysql.BinaryProtocolResultSet{ColumnCount: 1},
						},
					},
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
	}

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	var allPool []string
	var p1to3Pool []string
	seqIdx := 3000
	for p := 0; p < 9; p++ {
		pLo := windows[p].End.Add(20 * time.Millisecond)
		for j := 0; j < 20; j++ {
			seqIdx++
			nm := fmt.Sprintf("mock-%d", seqIdx)
			_ = disk.Add(mkSelect(nm, 3000001+p*20+j, pLo.Add(time.Duration(j)*time.Microsecond*200)))
			allPool = append(allPool, nm)
			if p < 3 {
				p1to3Pool = append(p1to3Pool, nm)
			}
		}
		baseIns := 2000001 + 2*perPause*p
		for j := 0; j < perPause; j++ {
			seqIdx++
			nm := fmt.Sprintf("mock-%d", seqIdx)
			_ = disk.Add(mkInsert(nm, baseIns+2*j, pLo.Add(5000*time.Nanosecond+time.Duration(j)*time.Microsecond*200)))
			allPool = append(allPool, nm)
			if p < 3 {
				p1to3Pool = append(p1to3Pool, nm)
			}
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 32<<20, allPool, true, windows[0].Start, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SeedStartupCutoff(windows[0].Start)
	mm.SeedRecordedWindows(windows)
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, windows[9].End.Add(time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	dc := &wire.DecodeContext{
		Database:      "shop",
		Username:      "root",
		StmtIDToQuery: map[uint32]string{7: stmtInsertSQL},
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
			7: {StatementID: 7, NumParams: 1},
		},
	}

	return &w2000Fixture{
		mm:        mm,
		disk:      disk,
		windows:   windows,
		p1to3Pool: p1to3Pool,
		allPool:   allPool,
		dc:        dc,
		perPause:  perPause,
	}
}

func makeW2000InsertReq(id int) mysql.Request {
	const stmtInsertSQL = "INSERT INTO log(id) VALUES (?)"
	return mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{
				Header: &mysql.Header{PayloadLength: 51, SequenceID: 0},
				Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
			},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       7,
				IterationCount:    1,
				ParameterCount:    1,
				NullBitmap:        []byte{0},
				NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: w2000TestUUID(id)},
				},
			},
			Meta: map[string]string{"query": stmtInsertSQL},
		},
	}
}

// TestMySQL_W2000_UnwindowedMaskedWrites_BoundedLoadsAndParity verifies that
// exact bare-OK writes across a deferred giant off-heap cohort (>4,096 mocks)
// with PII-masked siblings settle in bounded disk loads per call (not whole
// cohort loads twice via match.go:1320/:1355/:2598) and match the full-walk
// verdicts identically across in-window pauses, later pauses, new UUIDs, and
// open-test pauses.
func TestMySQL_W2000_UnwindowedMaskedWrites_BoundedLoadsAndParity(t *testing.T) {
	const perPause = 500 // 9 * 500 = 4,500 > 4,096 giantCohortThreshold
	ctx := context.Background()
	logger := zap.NewNop()

	fast := newW2000Fixture(t, perPause)
	full := newW2000Fixture(t, perPause)

	// Stage through tests 1..3 so both sit in pause 3 with pauses 1..3 in v.pool
	// and pauses 4..9 outside v.pool (matching live w2000-mysql STOPTEST=3).
	for i := 0; i < 3; i++ {
		fast.mm.ServeExactTest(fast.windows[i].TestCase, nil)
		fast.mm.ServeExactPool(models.PoolKeyNone, fast.p1to3Pool)
		full.mm.ServeExactTest(full.windows[i].TestCase, nil)
		full.mm.ServeExactPool(models.PoolKeyNone, full.p1to3Pool)
	}

	// Warm up one recorded call and one new-UUID call so one-time index builds
	// (ShapeBucketIndex + set auth index) are excluded from steady-state counts.
	warmReq := makeW2000InsertReq(2000001)
	if _, ok, miss, err := replayer.MatchForTest(ctx, logger, warmReq, fast.mm, fast.dc); err != nil || !ok {
		t.Fatalf("warm fast failed: ok=%v err=%v miss=%s", ok, err, miss)
	}
	warmNewReq := makeW2000InsertReq(910000000)
	if _, ok, miss, err := replayer.MatchForTest(ctx, logger, warmNewReq, fast.mm, fast.dc); err != nil || !ok {
		t.Fatalf("warm new fast failed: ok=%v err=%v miss=%s", ok, err, miss)
	}
	replayer.SetMySQLGiantExactBypassForTest(true)
	_, fullWarmOK, fullWarmMiss, fullWarmErr := replayer.MatchForTest(ctx, logger, warmReq, full.mm, full.dc)
	replayer.SetMySQLGiantExactBypassForTest(false)
	if fullWarmErr != nil || !fullWarmOK {
		t.Fatalf("warm full failed: ok=%v err=%v miss=%s", fullWarmOK, fullWarmErr, fullWarmMiss)
	}

	type callSpec struct {
		name     string
		ids      []int
		wantOK   bool
		maxLoads int64
	}
	betweenCases := []callSpec{
		{
			name:     "pause1to3_in_window_recorded_uuid",
			ids:      []int{2000003, 2000001 + 2*perPause + 2, 2000001 + 4*perPause + 4},
			wantOK:   true,
			maxLoads: 12,
		},
		{
			name:     "pause4to9_unwindowed_recorded_uuid",
			ids:      []int{2000001 + 6*perPause + 2, 2000001 + 10*perPause + 4, 2000001 + 16*perPause + 6},
			wantOK:   true,
			maxLoads: 12,
		},
		{
			name:     "new_unrecorded_uuid_between_tests",
			ids:      []int{910000001, 910000002, 910000003},
			wantOK:   true,
			maxLoads: 12,
		},
	}

	for _, tc := range betweenCases {
		t.Run(tc.name, func(t *testing.T) {
			for idx, id := range tc.ids {
				req := makeW2000InsertReq(id)
				beforeFast := fast.disk.DiskLoads()
				_, fastOK, fastMiss, fastErr := replayer.MatchForTest(ctx, logger, req, fast.mm, fast.dc)
				fastLoads := fast.disk.DiskLoads() - beforeFast
				if fastErr != nil {
					t.Fatalf("call %d id=%d fast err: %v", idx, id, fastErr)
				}

				replayer.SetMySQLGiantExactBypassForTest(true)
				beforeFull := full.disk.DiskLoads()
				_, fullOK, fullMiss, fullErr := replayer.MatchForTest(ctx, logger, req, full.mm, full.dc)
				fullLoads := full.disk.DiskLoads() - beforeFull
				replayer.SetMySQLGiantExactBypassForTest(false)
				if fullErr != nil {
					t.Fatalf("call %d id=%d full err: %v", idx, id, fullErr)
				}

				t.Logf("case=%s call=%d id=%d fastOK=%v fullOK=%v fastLoads=%d fullLoads=%d",
					tc.name, idx, id, fastOK, fullOK, fastLoads, fullLoads)
				if fastOK != tc.wantOK {
					t.Fatalf("call %d id=%d: want ok=%v, got fastOK=%v (miss=%s)", idx, id, tc.wantOK, fastOK, fastMiss)
				}
				if fastOK != fullOK {
					t.Fatalf("call %d id=%d parity mismatch: fastOK=%v (miss=%s) vs fullOK=%v (miss=%s)",
						idx, id, fastOK, fastMiss, fullOK, fullMiss)
				}
				if fastLoads > tc.maxLoads {
					t.Fatalf("call %d id=%d exceeded load budget: fastLoads=%d > maxLoads=%d (fullLoads=%d)",
						idx, id, fastLoads, tc.maxLoads, fullLoads)
				}
			}
		})
	}

	// Open test 4 (round=3): pauses 1..4 answered, pauses 5..9 refused, bounded loads.
	fast.mm.ServeExactTest(fast.windows[3].TestCase, nil)
	full.mm.ServeExactTest(full.windows[3].TestCase, nil)
	// Warm open-test ShapeBucketIndex build once.
	_, _, _, _ = replayer.MatchForTest(ctx, logger, makeW2000InsertReq(2000005), fast.mm, fast.dc)

	openCases := []callSpec{
		{
			name:     "open_test4_pause5to9_later_pause_refused",
			ids:      []int{2000001 + 8*perPause + 2, 2000001 + 12*perPause + 4, 2000001 + 16*perPause + 8},
			wantOK:   false,
			maxLoads: 12,
		},
	}
	for _, tc := range openCases {
		t.Run(tc.name, func(t *testing.T) {
			for idx, id := range tc.ids {
				req := makeW2000InsertReq(id)
				beforeFast := fast.disk.DiskLoads()
				_, fastOK, fastMiss, fastErr := replayer.MatchForTest(ctx, logger, req, fast.mm, fast.dc)
				fastLoads := fast.disk.DiskLoads() - beforeFast
				if fastErr != nil {
					t.Fatalf("call %d id=%d fast err: %v", idx, id, fastErr)
				}

				replayer.SetMySQLGiantExactBypassForTest(true)
				beforeFull := full.disk.DiskLoads()
				_, fullOK, fullMiss, fullErr := replayer.MatchForTest(ctx, logger, req, full.mm, full.dc)
				fullLoads := full.disk.DiskLoads() - beforeFull
				replayer.SetMySQLGiantExactBypassForTest(false)
				if fullErr != nil {
					t.Fatalf("call %d id=%d full err: %v", idx, id, fullErr)
				}

				t.Logf("case=%s call=%d id=%d fastOK=%v fullOK=%v fastLoads=%d fullLoads=%d",
					tc.name, idx, id, fastOK, fullOK, fastLoads, fullLoads)
				if fastOK != tc.wantOK {
					t.Fatalf("call %d id=%d: want ok=%v, got fastOK=%v (miss=%s)", idx, id, tc.wantOK, fastOK, fastMiss)
				}
				if fastOK != fullOK {
					t.Fatalf("call %d id=%d parity mismatch: fastOK=%v (miss=%s) vs fullOK=%v (miss=%s)",
						idx, id, fastOK, fastMiss, fullOK, fullMiss)
				}
				if fastLoads > tc.maxLoads {
					t.Fatalf("call %d id=%d exceeded load budget: fastLoads=%d > maxLoads=%d (fullLoads=%d)",
						idx, id, fastLoads, tc.maxLoads, fullLoads)
				}
			}
		})
	}

	// Incomplete/capped index must NEVER refuse: bypass fast index (equivalent
	// to incomplete/truncated index fallback) and verify both in-window and
	// later-pause exact writes still answer identically via the full path.
	t.Run("incomplete_index_fallback_never_refuses", func(t *testing.T) {
		inc := newW2000Fixture(t, perPause)
		for i := 0; i < 3; i++ {
			inc.mm.ServeExactTest(inc.windows[i].TestCase, nil)
			inc.mm.ServeExactPool(models.PoolKeyNone, inc.p1to3Pool)
		}
		replayer.SetMySQLGiantExactBypassForTest(true)
		defer replayer.SetMySQLGiantExactBypassForTest(false)
		for _, id := range []int{2000007, 2000001 + 6*perPause + 8, 910000099} {
			req := makeW2000InsertReq(id)
			_, ok, miss, err := replayer.MatchForTest(ctx, logger, req, inc.mm, inc.dc)
			if err != nil || !ok {
				t.Fatalf("incomplete index fallback refused id=%d: ok=%v err=%v miss=%s", id, ok, err, miss)
			}
		}
	})
}

// TestMySQL_BgWrite_PickOneOutside_UsedOtherMockNeverFalseRefuses verifies
// [uitwo] B2: when all outside recordings under coldKeys are already used and
// an earlier used test-owned or other-database mock shares the same coldKeys,
// pickOneOutsideMockForShape must never return (nil, true) and cause a false
// refusal when valid used outside mocks of targetKey exist.
func TestMySQL_BgWrite_PickOneOutside_UsedOtherMockNeverFalseRefuses(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	const writeSQL = "INSERT INTO bg_lru_b2 (job_id, tag) VALUES (?, ?)"
	base := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: base.Add(10 * time.Second), End: base.Add(11 * time.Second)},
		{TestCase: "T2", Start: base.Add(20 * time.Second), End: base.Add(21 * time.Second)},
	}

	mkMock := func(name, dbName, jobUUID, tag string, at time.Time, life models.Lifetime, perTest bool) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":     "mocks",
					"database": dbName,
					"connID":   "c1",
				},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 64, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status:            0x17,
								StatementID:       5,
								IterationCount:    1,
								ParameterCount:    2,
								NullBitmap:        []byte{0},
								NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: jobUUID},
									{Type: uint16(mysql.FieldTypeString), Value: tag},
								},
							},
							Meta: map[string]string{"query": writeSQL},
						},
					},
				},
				MySQLResponses: []mysql.Response{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 7, SequenceID: 1},
								Type:   "OK",
							},
							Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: 0},
						},
					},
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: life, IsFiltered: perTest},
		}
	}

	// Put a test-owned / other-DB mock FIRST under the same coldKeys before the
	// two valid outside background mocks so any unvalidated lruName pick would
	// hit the other-DB mock first.
	otherDB := mkMock("a-otherdb-0", "other_db", w2000TestUUID(10), "hb", base.Add(1*time.Second), models.LifetimeSession, false)
	bg1 := mkMock("b-bg-1", "shop", w2000TestUUID(11), "hb", base.Add(2*time.Second), models.LifetimeSession, false)
	bg2 := mkMock("b-bg-2", "shop", w2000TestUUID(12), "hb", base.Add(3*time.Second), models.LifetimeSession, false)
	all := []*models.Mock{otherDB, bg1, bg2}

	disk, err := proxy.NewDiskMocksWithBudget(logger, 1<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range all {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows(windows)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetMocksWithWindow(nil, all, models.BaseTime, base.Add(time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{otherDB.Name, bg1.Name, bg2.Name}, nil)
	mm.ServeExactTest("T2", nil)

	dc := &wire.DecodeContext{
		Database: "shop",
		StmtIDToQuery: map[uint32]string{
			5: writeSQL,
		},
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
			5: {StatementID: 5, NumParams: 2},
		},
	}
	mkLive := func(id int) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 64, SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
				},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       5,
					IterationCount:    1,
					ParameterCount:    2,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: w2000TestUUID(id)},
						{Type: uint16(mysql.FieldTypeString), Value: "hb"},
					},
				},
				Meta: map[string]string{"query": writeSQL},
			},
		}
	}

	// Consume both bg1 & bg2 and also exercise a 3rd & 4th call (LRU wrap)
	// while otherDB precedes them in coldKeys order.
	for i, id := range []int{901, 902, 903, 904} {
		resp, ok, miss, mErr := replayer.MatchForTest(ctx, logger, mkLive(id), mm, dc)
		if mErr != nil || !ok || resp == nil {
			t.Fatalf("call %d (id=%d): want served via bg LRU without false refusal, got ok=%v err=%v miss=%s", i, id, ok, mErr, miss)
		}
	}
}
