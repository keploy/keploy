package replayer_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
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

// TestMySQL_ShapeBucket_WholeShapeHasDataAndPeerProbeGuards verifies:
// (a) multi-copy narrowed buckets where the next out-of-bucket peer shares
// the same answer ("tier-gold") while a later peer differs ("tier-silver")
// still classify as data-bearing via whole-shape AnswerHash in BOTH
// COM_STMT_EXECUTE and COM_QUERY (two-form parity) with bounded probeOff loads;
// (b) 65+ recordings with 62 filtered-out peers between the narrowed bucket
// and the distinct-answer peer still serve without refusing;
// (c) stripped marked recordings in res.Candidates are never re-injected by
// the 1-copy peer probe.
func TestMySQL_ShapeBucket_WholeShapeHasDataAndPeerProbeGuards(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Second)
	w2Start := w1End.Add(10 * time.Minute)
	w2End := w2Start.Add(10 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "t1", Start: w1Start, End: w1End},
		{TestCase: "t2", Start: w2Start, End: w2End},
	}

	mkUUID := func(tag string, i int) string {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", tag, i)))
		sum[6] = (sum[6] & 0x0f) | 0x40
		sum[8] = (sum[8] & 0x3f) | 0x80
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
	}

	const execSQL = "INSERT INTO settings_tier (tag, body, created_at) VALUES (?, ?, ?)"

	mkExecRec := func(name, counterVal, custUUID, info, db, user string, ts time.Time, marked bool) *models.Mock {
		paramJSON := fmt.Sprintf(`{"request_id":%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"}]}`, counterVal, custUUID)
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					"database":                 db,
					"username":                 user,
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{{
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
						Meta: map[string]string{"query": execSQL},
					},
				}},
				MySQLResponses: []mysql.Response{{
					Payload: info,
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 1}, Type: "OK"},
						Message: &mysql.OKPacket{AffectedRows: 1, Info: info},
					},
				}},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		if marked {
			m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": {}}
		}
		return m
	}

	mkQueryRec := func(name, counterVal, custUUID, info, db, user string, ts time.Time) *models.Mock {
		paramJSON := fmt.Sprintf(`{"request_id":%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"}]}`, counterVal, custUUID)
		q := fmt.Sprintf("INSERT INTO settings_tier (tag, body, created_at) VALUES ('boot', '%s', '2026-12-30')", paramJSON)
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					"database":                 db,
					"username":                 user,
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
							Type:   mysql.CommandStatusToString(mysql.COM_QUERY),
						},
						Message: &mysql.QueryPacket{Command: 0x03, Query: q},
					},
				}},
				MySQLResponses: []mysql.Response{{
					Payload: info,
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 1}, Type: "OK"},
						Message: &mysql.OKPacket{AffectedRows: 1, Info: info},
					},
				}},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
	}

	wireDiskMM := func(t *testing.T, recs []*models.Mock, startupNames []string) (*proxy.MockManager, *proxy.DiskMocks) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(32 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		poolNames := make([]string, 0, len(recs))
		for _, r := range recs {
			if err := disk.Add(r); err != nil {
				t.Fatalf("disk.Add(%s): %v", r.Name, err)
			}
			poolNames = append(poolNames, r.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()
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
		return mm, disk
	}

	t.Run("shared_answer_peer_exec_and_query_parity", func(t *testing.T) {
		for _, door := range []string{"com_stmt_execute", "com_query"} {
			door := door
			t.Run(door, func(t *testing.T) {
				cust0 := mkUUID("shared-tier-cust", 0)
				cust1 := mkUUID("shared-tier-cust", 1)
				cust2 := mkUUID("shared-tier-cust", 2)
				var recs []*models.Mock
				var startNames []string
				addRec := func(name, ctr, cust, info string, i int) {
					ts := base.Add(time.Duration(i) * time.Millisecond)
					if door == "com_stmt_execute" {
						recs = append(recs, mkExecRec(name, ctr, cust, info, "shop", "app", ts, false))
					} else {
						recs = append(recs, mkQueryRec(name, ctr, cust, info, "shop", "app", ts))
					}
					startNames = append(startNames, name)
				}
				// rec0, rec1 (cust0) AND rec2 (cust1) all share "tier-gold";
				// only later recs hold "tier-silver". Pad to 120 startup mocks
				// so ShapeBucketIndex activates (>64) and triggers the giant path.
				addRec("s-0", "req-700001", cust0, "tier-gold", 0)
				addRec("s-1", "req-700002", cust0, "tier-gold", 1)
				addRec("s-2", "req-700003", cust1, "tier-gold", 2)
				addRec("s-3", "req-700004", cust2, "tier-silver", 3)
				for i := 4; i < 120; i++ {
					addRec(fmt.Sprintf("s-%d", i), fmt.Sprintf("req-70%04d", i+1), mkUUID("shared-pad", i), "tier-gold", i)
				}
				for i := 0; i < 400; i++ {
					ts := w1End.Add(time.Second + time.Duration(i)*time.Microsecond)
					name := fmt.Sprintf("p-%d", i)
					if door == "com_stmt_execute" {
						recs = append(recs, mkExecRec(name, fmt.Sprintf("req-80%04d", i+1), mkUUID("shared-pause", i), "tier-gold", "shop", "app", ts, false))
					} else {
						recs = append(recs, mkQueryRec(name, fmt.Sprintf("req-80%04d", i+1), mkUUID("shared-pause", i), "tier-gold", "shop", "app", ts))
					}
				}

				restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
				defer restore()
				mm, disk := wireDiskMM(t, recs, startNames)
				dc := &wire.DecodeContext{
					Database:           "shop",
					Username:           "app",
					StmtIDToQuery:      map[uint32]string{1: execSQL},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 3}},
				}
				eng := replayer.NoiseEngineForTest(false, false)
				liveJSON := fmt.Sprintf(`{"request_id":"req-700004","customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"}]}`, cust0)
				var liveReq mysql.Request
				if door == "com_stmt_execute" {
					liveReq = mysql.Request{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "boot"},
									{Type: uint16(mysql.FieldTypeString), Value: liveJSON},
									{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
								},
							},
							Meta: map[string]string{"query": execSQL},
						},
					}
				} else {
					q := fmt.Sprintf("INSERT INTO settings_tier (tag, body, created_at) VALUES ('boot', '%s', '2026-12-30')", liveJSON)
					liveReq = mysql.Request{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_QUERY),
							},
							Message: &mysql.QueryPacket{Command: 0x03, Query: q},
						},
					}
				}
				resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mm, dc, eng)
				if err != nil || !ok || resp == nil || resp.Payload != "tier-gold" {
					t.Fatalf("%s shared-answer peer must serve tier-gold (ok=%v resp=%v err=%v miss=%+v)", door, ok, resp, err, miss)
				}
				// Warm second call on same customer must stay O(1) (no extra peer load on 2-copy bucket).
				beforeWarm := disk.DiskLoads()
				resp2, ok2, miss2, err2 := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mm, dc, eng)
				warmLoads := disk.DiskLoads() - beforeWarm
				if err2 != nil || !ok2 || resp2 == nil || resp2.Payload != "tier-gold" {
					t.Fatalf("%s warm call failed (ok=%v resp=%v err=%v miss=%+v)", door, ok2, resp2, err2, miss2)
				}
				if warmLoads > 4 {
					t.Fatalf("%s warm probeOff loads=%d exceeded <=4", door, warmLoads)
				}
			})
		}
	})

	t.Run("62_filtered_peers_before_distinct_answer_serves", func(t *testing.T) {
		for _, copies := range []int{2, 1} {
			copies := copies
			t.Run(fmt.Sprintf("%d_copy", copies), func(t *testing.T) {
				cust0 := mkUUID("skip-prefix-cust", copies)
				custLast := mkUUID("skip-prefix-cust", 99)
				var recs []*models.Mock
				var startNames []string
				recs = append(recs, mkExecRec("k-0", "req-900001", cust0, "own-cust0", "shop", "app", base, false))
				startNames = append(startNames, "k-0")
				nextIdx := 1
				if copies == 2 {
					recs = append(recs, mkExecRec("k-1", "req-900002", cust0, "own-cust0", "shop", "app", base.Add(time.Millisecond), false))
					startNames = append(startNames, "k-1")
					nextIdx = 2
				}
				// 70 records with different login / empty login so RAM metadata skips
				// never exhaust the 1-copy peer probe hydration budget.
				for i := nextIdx; i < nextIdx+70; i++ {
					name := fmt.Sprintf("k-%d", i)
					dbName, usrName := "otherdb", "otherusr"
					if i%2 == 0 {
						dbName, usrName = "", ""
					}
					recs = append(recs, mkExecRec(name, fmt.Sprintf("req-90%04d", i+1), mkUUID("skip-other", i), "own-other", dbName, usrName, base.Add(time.Duration(i)*time.Millisecond), false))
					startNames = append(startNames, name)
				}
				lastIdx := nextIdx + 70
				recs = append(recs, mkExecRec(fmt.Sprintf("k-%d", lastIdx), "req-900099", custLast, "own-cust99", "shop", "app", base.Add(time.Duration(lastIdx)*time.Millisecond), false))
				startNames = append(startNames, fmt.Sprintf("k-%d", lastIdx))
				for i := 0; i < 400; i++ {
					name := fmt.Sprintf("kp-%d", i)
					recs = append(recs, mkExecRec(name, fmt.Sprintf("req-95%04d", i+1), mkUUID("skip-pause", i), "own-cust0", "shop", "app", w1End.Add(time.Second+time.Duration(i)*time.Microsecond), false))
				}

				restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
				defer restore()
				mm, _ := wireDiskMM(t, recs, startNames)
				dc := &wire.DecodeContext{
					Database:           "shop",
					Username:           "app",
					StmtIDToQuery:      map[uint32]string{1: execSQL},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 3}},
				}
				eng := replayer.NoiseEngineForTest(false, false)
				liveJSON := fmt.Sprintf(`{"request_id":"req-900099","customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"}]}`, cust0)
				liveReq := mysql.Request{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
							Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
						},
						Message: &mysql.StmtExecutePacket{
							Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
							Parameters: []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeString), Value: "boot"},
								{Type: uint16(mysql.FieldTypeString), Value: liveJSON},
								{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
							},
						},
						Meta: map[string]string{"query": execSQL},
					},
				}
				resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mm, dc, eng)
				if err != nil || !ok || resp == nil || resp.Payload != "own-cust0" {
					t.Fatalf("%d-copy 70 filtered peers before distinct-answer peer must still serve own-cust0 (ok=%v resp=%v err=%v miss=%+v)", copies, ok, resp, err, miss)
				}
			})
		}
	})

	t.Run("stripped_marked_candidate_never_reinjected_as_peer", func(t *testing.T) {
		cust0 := mkUUID("marked-reinj-cust", 0)
		var recs []*models.Mock
		var startNames []string
		// Place m-1-marked strictly BEFORE m-0 in timestamp order so if peer
		// probe ever re-injected it, OutsidePauseCollector would pick it first.
		recs = append(recs, mkExecRec("m-1-marked", "req-810002", cust0, "WRONG-MARKED", "shop", "app", base, true))
		recs = append(recs, mkExecRec("m-0", "req-810001", cust0, "own-unmarked", "shop", "app", base.Add(time.Millisecond), false))
		startNames = append(startNames, "m-1-marked", "m-0")
		for i := 2; i < 80; i++ {
			name := fmt.Sprintf("m-%d", i)
			recs = append(recs, mkExecRec(name, fmt.Sprintf("req-81%04d", i+1), mkUUID("marked-pad", i), fmt.Sprintf("own-pad-%d", i), "shop", "app", base.Add(time.Duration(i)*time.Millisecond), false))
			startNames = append(startNames, name)
		}
		for i := 0; i < 400; i++ {
			name := fmt.Sprintf("mp-%d", i)
			recs = append(recs, mkExecRec(name, fmt.Sprintf("req-82%04d", i+1), mkUUID("marked-pause", i), fmt.Sprintf("own-pause-%d", i), "shop", "app", w1End.Add(time.Second+time.Duration(i)*time.Microsecond), false))
		}

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, startNames)
		dc := &wire.DecodeContext{
			Database:           "shop",
			Username:           "app",
			StmtIDToQuery:      map[uint32]string{1: execSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 3}},
		}
		eng := replayer.NoiseEngineForTest(false, false)
		liveJSON := fmt.Sprintf(`{"request_id":"req-810005","customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"}]}`, cust0)
		liveReq := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
				},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "boot"},
						{Type: uint16(mysql.FieldTypeString), Value: liveJSON},
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
					},
				},
				Meta: map[string]string{"query": execSQL},
			},
		}
		resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mm, dc, eng)
		if err != nil || !ok || resp == nil || resp.Payload != "own-unmarked" {
			t.Fatalf("stripped marked rec must never hijack unmarked rec (ok=%v resp=%v err=%v miss=%+v)", ok, resp, err, miss)
		}
	})

	t.Run("cached_shape_upgraded_by_whole_shape_has_data", func(t *testing.T) {
		cust0 := mkUUID("cached-upgrade-cust", 0)
		cust1 := mkUUID("cached-upgrade-cust", 1)
		var recs []*models.Mock
		var startNames []string
		recs = append(recs, mkExecRec("c-0", "req-610001", cust0, "tier-gold", "shop", "app", base, false))
		recs = append(recs, mkExecRec("c-1", "req-610002", cust0, "tier-gold", "shop", "app", base.Add(time.Millisecond), false))
		recs = append(recs, mkExecRec("c-2", "req-610003", cust1, "tier-silver", "shop", "app", base.Add(2*time.Millisecond), false))
		startNames = append(startNames, "c-0", "c-1", "c-2")
		for i := 3; i < 120; i++ {
			name := fmt.Sprintf("c-%d", i)
			recs = append(recs, mkExecRec(name, fmt.Sprintf("req-61%04d", i+1), mkUUID("cached-pad", i), "tier-gold", "shop", "app", base.Add(time.Duration(i)*time.Millisecond), false))
			startNames = append(startNames, name)
		}
		for i := 0; i < 400; i++ {
			name := fmt.Sprintf("cp-%d", i)
			recs = append(recs, mkExecRec(name, fmt.Sprintf("req-62%04d", i+1), mkUUID("cached-pause", i), "tier-gold", "shop", "app", w1End.Add(time.Second+time.Duration(i)*time.Microsecond), false))
		}

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, startNames)
		// Prime OutsidePauseState with {hasData: false, checkedCount: 2} under
		// the exact MySQL outside-pause shape key (user + database + shape)
		// simulating an earlier 2-copy call before whole-shape data diversity
		// was known.
		reqType := mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)
		skSum := sha256.Sum256([]byte(reqType + "\x00shop\x00app\x00" + strings.ToLower(execSQL) + "\x00"))
		shapeKey := "mysql:" + reqType + ":" + hex.EncodeToString(skSum[:16])
		_ = integrations.DecideOutsideChangedCall(mm, integrations.OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: shapeKey,
			Diffs:    []integrations.OutsideWriteDiff{{MarkedOrMasked: true}},
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
			AnswerBytes: func(m *models.Mock) []byte {
				return []byte(`[{"k":"ok","ar":1,"info":"tier-gold"}]`)
			},
		}, []*models.Mock{recs[0], recs[1]})

		dc := &wire.DecodeContext{
			Database:           "shop",
			Username:           "app",
			StmtIDToQuery:      map[uint32]string{1: execSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 3}},
		}
		eng := replayer.NoiseEngineForTest(false, false)
		liveJSON := fmt.Sprintf(`{"request_id":"req-610003","customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"}]}`, cust0)
		liveReq := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 200, SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
				},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "boot"},
						{Type: uint16(mysql.FieldTypeString), Value: liveJSON},
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
					},
				},
				Meta: map[string]string{"query": execSQL},
			},
		}
		resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mm, dc, eng)
		if err != nil || !ok || resp == nil || resp.Payload != "tier-gold" {
			t.Fatalf("WholeShapeHasData must upgrade cached hasData=false and serve tier-gold (ok=%v resp=%v err=%v miss=%+v)", ok, resp, err, miss)
		}
	})

	t.Run("timestamp_only_and_large_resultsets_no_row_or_size_cap", func(t *testing.T) {
		const hbSQL = "INSERT INTO worker_hb (worker_id, seen_at) VALUES (?, ?)"
		gap1TS := w1End.Add(10 * time.Second)
		largeCell := strings.Repeat("x", 20*1024)
		mkLargeRS := func(tag string, ts time.Time) *mysql.TextResultSet {
			rows := make([]*mysql.TextRow, 65)
			for r := 0; r < 65; r++ {
				val := tag
				if r == 0 {
					val = tag + "-" + largeCell
				}
				rows[r] = &mysql.TextRow{
					Values: []mysql.ColumnEntry{
						{Name: "payload", Value: val},
						{Name: "server_time", Value: ts.Format(time.RFC3339)},
					},
				}
			}
			return &mysql.TextResultSet{
				Columns: []*mysql.ColumnDefinition41{{Name: "payload"}, {Name: "server_time"}},
				Rows:    rows,
			}
		}
		for _, mode := range []string{"timestamp_resultset_65rows_20kib_repeatable", "distinct_65rows_20kib_data_bearing"} {
			mode := mode
			t.Run(mode, func(t *testing.T) {
				var recs []*models.Mock
				var poolNames []string
				for i := 0; i < 120; i++ {
					ts := gap1TS.Add(time.Duration(i) * time.Second)
					worker := "customer1"
					if i >= 2 {
						worker = fmt.Sprintf("customer%d", i+1)
					}
					tag := "alpha-ok"
					if mode == "distinct_65rows_20kib_data_bearing" && i >= 2 {
						tag = fmt.Sprintf("a1b2-cust-%d", i)
					}
					name := fmt.Sprintf("hb-%d", i)
					recs = append(recs, &models.Mock{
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
							MySQLRequests: []mysql.Request{{
								PacketBundle: mysql.PacketBundle{
									Header: &mysql.PacketInfo{
										Header: &mysql.Header{PayloadLength: 120, SequenceID: 0},
										Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
									},
									Message: &mysql.StmtExecutePacket{
										Status: 0x17, StatementID: 2, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
										Parameters: []mysql.Parameter{
											{Type: uint16(mysql.FieldTypeString), Value: worker},
											{Type: uint16(mysql.FieldTypeString), Value: ts.Format(time.RFC3339)},
										},
									},
									Meta: map[string]string{"query": hbSQL},
								},
							}},
							MySQLResponses: []mysql.Response{{
								Payload: tag,
								PacketBundle: mysql.PacketBundle{
									Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 1}, Type: "TextResultSet"},
									Message: mkLargeRS(tag, ts),
								},
							}},
						},
						TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
					})
					poolNames = append(poolNames, name)
				}
				restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
				defer restore()
				mm, _ := wireDiskMM(t, recs, nil)
				liveClock := gap1TS.Add(5 * time.Minute)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
				if mode == "timestamp_resultset_65rows_20kib_repeatable" {
					mm.ServeExactTest("t1", nil)
					mm.ReleaseExactTest("t1", w1End)
					mm.ServeExactPool("gap1", poolNames)
				} else {
					ks := dynamicval.NewKnownSet()
					ks.Freeze()
					mm.SetInboundOrigin(ks, false)
					mm.ServeExactWorker(poolNames)
					mm.ServeExactTest("t2", nil)
				}
				dc := &wire.DecodeContext{
					Database:           "shop",
					Username:           "app",
					StmtIDToQuery:      map[uint32]string{2: hbSQL},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{2: {StatementID: 2, NumParams: 2}},
				}
				eng := replayer.NoiseEngineForTest(false, false)
				for callIdx := 0; callIdx < 3; callIdx++ {
					liveTS := liveClock.Add(time.Duration(callIdx+1) * time.Second).Format(time.RFC3339)
					liveReq := mysql.Request{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 120, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 2, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "customer1"},
									{Type: uint16(mysql.FieldTypeString), Value: liveTS},
								},
							},
							Meta: map[string]string{"query": hbSQL},
						},
					}
					resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mm, dc, eng)
					if mode == "timestamp_resultset_65rows_20kib_repeatable" {
						if err != nil || !ok || resp == nil {
							t.Fatalf("%s call %d must stay repeatable under Rule 4 (ok=%v resp=%v err=%v miss=%+v)", mode, callIdx, ok, resp, err, miss)
						}
					} else {
						if callIdx < 2 {
							if err != nil || !ok || resp == nil {
								t.Fatalf("%s call %d expected serve (ok=%v resp=%v err=%v miss=%+v)", mode, callIdx, ok, resp, err, miss)
							}
						} else if err != nil || ok {
							t.Fatalf("%s call %d must refuse once customer1's 2 data-bearing copies are spent (ok=%v resp=%v err=%v)", mode, callIdx, ok, resp, err)
						}
					}
				}
			})
		}
	})

	t.Run("same_db_two_users_isolated_in_shape_key_and_index", func(t *testing.T) {
		const plainSQL = "INSERT INTO audit_ping (tenant, seen_at) VALUES (?, ?)"
		gap1TS := w1End.Add(10 * time.Second)
		for _, dbName := range []string{"shop", ""} {
			dbName := dbName
			t.Run("db_"+dbName, func(t *testing.T) {
				var recs []*models.Mock
				var poolNames []string
				for i := 0; i < 80; i++ {
					ts := gap1TS.Add(time.Duration(i) * time.Second)
					tenant := "customer1"
					if i >= 2 {
						tenant = fmt.Sprintf("customer%d", i+1)
					}
					name := fmt.Sprintf("app-%d", i)
					recs = append(recs, &models.Mock{
						Version: models.GetVersion(),
						Name:    name,
						Kind:    models.MySQL,
						Spec: models.MockSpec{
							Metadata: map[string]string{
								"type":                     "mocks",
								"database":                 dbName,
								"username":                 "app",
								models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
							},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
							MySQLRequests: []mysql.Request{{
								PacketBundle: mysql.PacketBundle{
									Header: &mysql.PacketInfo{
										Header: &mysql.Header{PayloadLength: 120, SequenceID: 0},
										Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
									},
									Message: &mysql.StmtExecutePacket{
										Status: 0x17, StatementID: 3, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
										Parameters: []mysql.Parameter{
											{Type: uint16(mysql.FieldTypeString), Value: tenant},
											{Type: uint16(mysql.FieldTypeString), Value: ts.Format(time.RFC3339)},
										},
									},
									Meta: map[string]string{"query": plainSQL},
								},
							}},
							MySQLResponses: []mysql.Response{{
								Payload: "plain-ok",
								PacketBundle: mysql.PacketBundle{
									Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 1}, Type: "OK"},
									Message: &mysql.OKPacket{AffectedRows: 1},
								},
							}},
						},
						TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
					})
					poolNames = append(poolNames, name)
				}
				// Same database, DIFFERENT user ("otherusr") with distinct Info data.
				for i := 0; i < 4; i++ {
					ts := gap1TS.Add(time.Duration(200+i) * time.Second)
					name := fmt.Sprintf("otherusr-%d", i)
					recs = append(recs, &models.Mock{
						Version: models.GetVersion(),
						Name:    name,
						Kind:    models.MySQL,
						Spec: models.MockSpec{
							Metadata: map[string]string{
								"type":                     "mocks",
								"database":                 dbName,
								"username":                 "otherusr",
								models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
							},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
							MySQLRequests: []mysql.Request{{
								PacketBundle: mysql.PacketBundle{
									Header: &mysql.PacketInfo{
										Header: &mysql.Header{PayloadLength: 120, SequenceID: 0},
										Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
									},
									Message: &mysql.StmtExecutePacket{
										Status: 0x17, StatementID: 3, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
										Parameters: []mysql.Parameter{
											{Type: uint16(mysql.FieldTypeString), Value: "alpha"},
											{Type: uint16(mysql.FieldTypeString), Value: ts.Format(time.RFC3339)},
										},
									},
									Meta: map[string]string{"query": plainSQL},
								},
							}},
							MySQLResponses: []mysql.Response{{
								Payload: fmt.Sprintf("other-data-%d", i),
								PacketBundle: mysql.PacketBundle{
									Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 1}, Type: "OK"},
									Message: &mysql.OKPacket{AffectedRows: 1, Info: fmt.Sprintf("other-data-%d", i)},
								},
							}},
						},
						TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
					})
					poolNames = append(poolNames, name)
				}

				restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
				defer restore()
				mm, _ := wireDiskMM(t, recs, nil)
				liveClock := gap1TS.Add(5 * time.Minute)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
				mm.ServeExactTest("t1", nil)
				mm.ReleaseExactTest("t1", w1End)
				mm.ServeExactPool("gap1", poolNames)
				eng := replayer.NoiseEngineForTest(false, false)

				// Run otherusr FIRST so OutsidePauseState caches hasData=true
				// under otherusr's key.
				dcOther := &wire.DecodeContext{
					Database:           dbName,
					Username:           "otherusr",
					StmtIDToQuery:      map[uint32]string{3: plainSQL},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{3: {StatementID: 3, NumParams: 2}},
				}
				otherReq := mysql.Request{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 120, SequenceID: 0},
							Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
						},
						Message: &mysql.StmtExecutePacket{
							Status: 0x17, StatementID: 3, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
							Parameters: []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeString), Value: "alpha"},
								{Type: uint16(mysql.FieldTypeString), Value: liveClock.Format(time.RFC3339)},
							},
						},
						Meta: map[string]string{"query": plainSQL},
					},
				}
				if _, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, otherReq, mm, dcOther, eng); err != nil || !ok {
					t.Fatalf("db=%q otherusr priming call failed (ok=%v err=%v miss=%+v)", dbName, ok, err, miss)
				}

				// Now run app 3 times on customer1 (only 2 recorded copies):
				// otherusr on the SAME database must NOT poison app's Rule 4
				// repeatability!
				dcApp := &wire.DecodeContext{
					Database:           dbName,
					Username:           "app",
					StmtIDToQuery:      map[uint32]string{3: plainSQL},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{3: {StatementID: 3, NumParams: 2}},
				}
				for callIdx := 0; callIdx < 3; callIdx++ {
					liveTS := liveClock.Add(time.Duration(callIdx+1) * time.Second).Format(time.RFC3339)
					liveReq := mysql.Request{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 120, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 3, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "customer1"},
									{Type: uint16(mysql.FieldTypeString), Value: liveTS},
								},
							},
							Meta: map[string]string{"query": plainSQL},
						},
					}
					resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mm, dcApp, eng)
					if err != nil || !ok || resp == nil {
						t.Fatalf("db=%q same-DB otherusr must not poison app plain-OK Rule 4 call %d (ok=%v resp=%v err=%v miss=%+v)", dbName, callIdx, ok, resp, err, miss)
					}
				}
			})
		}
	})

	t.Run("singleton_candidate_honors_whole_shape_has_data_and_upgrades_cache", func(t *testing.T) {
		// Pause 1 holds only 1 recording for cust0 ("tier-gold"), while Pause 0
		// holds 80 recordings with distinct answers ("tier-silver"). Peer probe
		// in Pause 1 sees 0 Pause-1 peers (totalCount == 1); WholeShapeHasData
		// must still upgrade cached hasData=false and enforce data-bearing
		// pause rules on call 2 (refuse once Pause 1's single copy is spent).
		const singleSQL = "INSERT INTO single_pause_writes (customer, seen_at) VALUES (?, ?)"
		gap1TS := w1End.Add(10 * time.Second)
		var recs []*models.Mock
		var poolNames []string
		for i := 0; i < 80; i++ {
			ts := base.Add(time.Duration(i) * time.Second)
			name := fmt.Sprintf("sp-p0-%d", i)
			recs = append(recs, &models.Mock{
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
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 6, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("customer%d", i+2)},
									{Type: uint16(mysql.FieldTypeString), Value: ts.Format(time.RFC3339)},
								},
							},
							Meta: map[string]string{"query": singleSQL},
						},
					}},
					MySQLResponses: []mysql.Response{{
						Payload: fmt.Sprintf("tier-p0-%d", i),
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 1}, Type: "OK"},
							Message: &mysql.OKPacket{AffectedRows: 1, Info: fmt.Sprintf("tier-p0-%d", i)},
						},
					}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			})
			poolNames = append(poolNames, name)
		}
		// Only 1 recording in Pause 1 (gap 1).
		recs = append(recs, &models.Mock{
			Version: models.GetVersion(),
			Name:    "sp-p1-0",
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					"database":                 "shop",
					"username":                 "app",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				ReqTimestampMock: gap1TS,
				ResTimestampMock: gap1TS.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
							Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
						},
						Message: &mysql.StmtExecutePacket{
							Status: 0x17, StatementID: 6, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
							Parameters: []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeString), Value: "customer1"},
								{Type: uint16(mysql.FieldTypeString), Value: gap1TS.Format(time.RFC3339)},
							},
						},
						Meta: map[string]string{"query": singleSQL},
					},
				}},
				MySQLResponses: []mysql.Response{{
					Payload: "tier-p1-only",
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 1}, Type: "OK"},
						Message: &mysql.OKPacket{AffectedRows: 1, Info: "tier-p1-only"},
					},
				}},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		})
		poolNames = append(poolNames, "sp-p1-0")

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, nil)
		liveClock := gap1TS.Add(5 * time.Minute)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
		mm.ServeExactTest("t1", nil)
		mm.ReleaseExactTest("t1", w1End)
		mm.ServeExactPool("gap1", poolNames)

		// Prime OutsidePauseState with stale {hasData: false, checkedCount: 2}.
		reqType := mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)
		skSum := sha256.Sum256([]byte(reqType + "\x00shop\x00app\x00" + strings.ToLower(singleSQL) + "\x00"))
		shapeKey := "mysql:" + reqType + ":" + hex.EncodeToString(skSum[:16])
		_ = integrations.DecideOutsideChangedCall(mm, integrations.OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:    shapeKey,
			Diffs:       []integrations.OutsideWriteDiff{{MarkedOrMasked: true}},
			MockOf:      func(m *models.Mock) *models.Mock { return m },
			Fits:        func(*models.Mock) bool { return true },
			AnswerBytes: func(*models.Mock) []byte { return []byte(`[{"k":"ok","a":1,"i":"tier-p1-only"}]`) },
		}, []*models.Mock{recs[len(recs)-1], recs[len(recs)-1]})

		dc := &wire.DecodeContext{
			Database:           "shop",
			Username:           "app",
			StmtIDToQuery:      map[uint32]string{6: singleSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{6: {StatementID: 6, NumParams: 2}},
		}
		eng := replayer.NoiseEngineForTest(false, false)
		mkLive := func(sec int) mysql.Request {
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
						Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
					},
					Message: &mysql.StmtExecutePacket{
						Status: 0x17, StatementID: 6, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: "customer1"},
							{Type: uint16(mysql.FieldTypeString), Value: liveClock.Add(time.Duration(sec) * time.Second).Format(time.RFC3339)},
						},
					},
					Meta: map[string]string{"query": singleSQL},
				},
			}
		}
		resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(ctx, logger, mkLive(1), mm, dc, eng)
		if err1 != nil || !ok1 || resp1 == nil || resp1.Payload != "tier-p1-only" {
			t.Fatalf("singleton Pause-1 call 1 must serve tier-p1-only (ok=%v resp=%v err=%v miss=%+v)", ok1, resp1, err1, miss1)
		}
		// Call 2 must refuse (Pause 1's only data-bearing copy is spent;
		// WholeShapeHasData must have upgraded stale cached hasData=false
		// even with totalCount==1!).
		resp2, ok2, _, err2 := replayer.MatchWithEngineForTest(ctx, logger, mkLive(2), mm, dc, eng)
		if err2 != nil || ok2 {
			t.Fatalf("singleton Pause-1 call 2 must refuse after upgrading cached hasData=false (ok=%v resp=%v err=%v)", ok2, resp2, err2)
		}
	})

	t.Run("nil_leading_param_does_not_suppress_trailing_slot_variance", func(t *testing.T) {
		const batchSQL = "INSERT INTO batch_nil_runs (customer, batch_num) VALUES (?, ?)"
		cust0 := mkUUID("nil-batch-cust", 0)
		var recs []*models.Mock
		var startNames []string
		for i := 0; i < 120; i++ {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			var cust string
			var batchVal any
			switch {
			case i < 2:
				cust = mkUUID("nil-batch-lead", i)
				batchVal = nil
			case i < 4:
				cust = cust0
				batchVal = "10"
			default:
				cust = mkUUID("nil-batch-cust", i)
				batchVal = fmt.Sprintf("%d", 20+i)
			}
			name := fmt.Sprintf("bn-%d", i)
			recs = append(recs, &models.Mock{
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
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 7, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: cust},
									{Type: uint16(mysql.FieldTypeString), Value: batchVal},
								},
							},
							Meta: map[string]string{"query": batchSQL},
						},
					}},
					MySQLResponses: []mysql.Response{{
						Payload: "batch-ok",
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 1}, Type: "OK"},
							Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: 1},
						},
					}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			})
			startNames = append(startNames, name)
		}
		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, startNames)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactWorker(startNames)
		mm.ServeExactTest("t1", nil)
		dc := &wire.DecodeContext{
			Database:           "shop",
			Username:           "app",
			StmtIDToQuery:      map[uint32]string{7: batchSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{7: {StatementID: 7, NumParams: 2}},
		}
		eng := replayer.NoiseEngineForTest(false, false)
		liveReq := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
				},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 7, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: cust0},
						{Type: uint16(mysql.FieldTypeString), Value: "99"},
					},
				},
				Meta: map[string]string{"query": batchSQL},
			},
		}
		resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mm, dc, eng)
		if err != nil || !ok || resp == nil {
			t.Fatalf("leading nil params must not suppress trailing slot variance (ok=%v resp=%v err=%v miss=%+v)", ok, resp, err, miss)
		}
	})

	t.Run("600_shapes_never_lose_has_data_bit", func(t *testing.T) {
		// Stage 1 target write shape (70 recs: s-0,s-1="tier-gold", s-2="tier-silver")
		// alongside 600 distinct write shapes in ShapeBucketIndex/MockManager;
		// re-querying shape 0 after all 600 shapes must still retain hasData=true.
		const targetSQL = "INSERT INTO shape_zero (customer, body) VALUES (?, ?)"
		cust0 := mkUUID("shape600-cust", 0)
		var recs []*models.Mock
		var startNames []string
		for i := 0; i < 70; i++ {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			cust := cust0
			info := "tier-gold"
			if i >= 2 {
				cust = mkUUID("shape600-cust", i)
			}
			if i == 2 {
				info = "tier-silver"
			}
			name := fmt.Sprintf("z-%d", i)
			recs = append(recs, &models.Mock{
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
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 8, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: cust},
									{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"request_id":"req-600%03d","customer":%q}`, i, cust)},
								},
							},
							Meta: map[string]string{"query": targetSQL},
						},
					}},
					MySQLResponses: []mysql.Response{{
						Payload: info,
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 1}, Type: "OK"},
							Message: &mysql.OKPacket{AffectedRows: 1, Info: info},
						},
					}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			})
			startNames = append(startNames, name)
		}
		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, startNames)

		// Build 600 distinct write ShapeBucketIndexes on the same MockManager
		// (exceeding both shapeBucketDefaultMaxEntries=64 and 512).
		for s := 0; s < 600; s++ {
			shapeName := fmt.Sprintf("e:insert into aux_shape_%d (id) values (?)#1", s)
			_, _, err := integrations.GetOrBuildShapeBucketIndex(ctx, mm, integrations.ShapeBucketConfig{
				Kind:    models.MySQL,
				SubKind: 1,
				IsWrite: true,
				Shape:   shapeName,
				ViewTag: "out|disk|start",
				Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
					visit(recs[0])
					return nil
				},
				Extract: func(*models.Mock) integrations.ShapeBucketExtracted {
					return integrations.ShapeBucketExtracted{Undecided: true}
				},
			})
			if err != nil {
				t.Fatalf("aux shape %d build failed: %v", s, err)
			}
		}

		// Now query shape_zero with a changed request_id on cust0: must build
		// (or hit) idx with LoginAnswerHasData(shop/app)==true and serve tier-gold.
		dc := &wire.DecodeContext{
			Database:           "shop",
			Username:           "app",
			StmtIDToQuery:      map[uint32]string{8: targetSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{8: {StatementID: 8, NumParams: 2}},
		}
		eng := replayer.NoiseEngineForTest(false, false)
		liveReq := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
				},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 8, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: cust0},
						{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"request_id":"req-600999","customer":%q}`, cust0)},
					},
				},
				Meta: map[string]string{"query": targetSQL},
			},
		}
		resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mm, dc, eng)
		if err != nil || !ok || resp == nil || resp.Payload != "tier-gold" {
			t.Fatalf("after 600 shapes, shape_zero must still serve tier-gold (ok=%v resp=%v err=%v miss=%+v)", ok, resp, err, miss)
		}
	})

	t.Run("open_test_identical_non_plain_ok_varying_slot_parity", func(t *testing.T) {
		const batchSQL = "INSERT INTO batch_runs (customer, batch_num) VALUES (?, ?)"
		for _, door := range []string{"com_stmt_execute", "com_query"} {
			door := door
			t.Run(door, func(t *testing.T) {
				cust0 := mkUUID("batch-cust", 0)
				buildRecs := func() ([]*models.Mock, []string) {
					var recs []*models.Mock
					var startNames []string
					for i := 0; i < 120; i++ {
						ts := base.Add(time.Duration(i) * time.Millisecond)
						cust := cust0
						batchNum := "10"
						if i >= 2 {
							cust = mkUUID("batch-cust", i)
							batchNum = fmt.Sprintf("%d", 20+i)
						}
						var req mysql.Request
						if door == "com_stmt_execute" {
							req = mysql.Request{
								PacketBundle: mysql.PacketBundle{
									Header: &mysql.PacketInfo{
										Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
										Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
									},
									Message: &mysql.StmtExecutePacket{
										Status: 0x17, StatementID: 4, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
										Parameters: []mysql.Parameter{
											{Type: uint16(mysql.FieldTypeString), Value: cust},
											{Type: uint16(mysql.FieldTypeString), Value: batchNum},
										},
									},
									Meta: map[string]string{"query": batchSQL},
								},
							}
						} else {
							q := fmt.Sprintf("INSERT INTO batch_runs (customer, batch_num) VALUES ('%s', %s)", cust, batchNum)
							req = mysql.Request{
								PacketBundle: mysql.PacketBundle{
									Header: &mysql.PacketInfo{
										Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
										Type:   mysql.CommandStatusToString(mysql.COM_QUERY),
									},
									Message: &mysql.QueryPacket{Command: 0x03, Query: q},
								},
							}
						}
						name := fmt.Sprintf("b-%d", i)
						recs = append(recs, &models.Mock{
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
								MySQLRequests:    []mysql.Request{req},
								MySQLResponses: []mysql.Response{{
									Payload: "batch-ok",
									PacketBundle: mysql.PacketBundle{
										Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 1}, Type: "OK"},
										Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: 1},
									},
								}},
							},
							TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
						})
						startNames = append(startNames, name)
					}
					return recs, startNames
				}

				var liveReq mysql.Request
				if door == "com_stmt_execute" {
					liveReq = mysql.Request{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 4, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: cust0},
									{Type: uint16(mysql.FieldTypeString), Value: "99"},
								},
							},
							Meta: map[string]string{"query": batchSQL},
						},
					}
				} else {
					q := fmt.Sprintf("INSERT INTO batch_runs (customer, batch_num) VALUES ('%s', 99)", cust0)
					liveReq = mysql.Request{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_QUERY),
							},
							Message: &mysql.QueryPacket{Command: 0x03, Query: q},
						},
					}
				}
				dc := &wire.DecodeContext{
					Database:           "shop",
					Username:           "app",
					StmtIDToQuery:      map[uint32]string{4: batchSQL},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{4: {StatementID: 4, NumParams: 2}},
				}
				eng := replayer.NoiseEngineForTest(false, false)
				ks := dynamicval.NewKnownSet()
				ks.Freeze()

				// Full path verdict (ShapeBucket bypassed).
				recsFull, namesFull := buildRecs()
				replayer.SetMySQLGiantExactBypassForTest(true)
				mmFull, _ := wireDiskMM(t, recsFull, namesFull)
				mmFull.SetInboundOrigin(ks, false)
				mmFull.ServeExactWorker(namesFull)
				mmFull.ServeExactTest("t1", nil)
				_, okFull, missFull, errFull := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mmFull, dc, eng)
				replayer.SetMySQLGiantExactBypassForTest(false)
				if errFull != nil || !okFull {
					t.Fatalf("%s full path expected serve for varying batch_num (ok=%v err=%v miss=%+v)", door, okFull, errFull, missFull)
				}

				// ShapeBucket path verdict (probeOff, 2-copy narrowed bucket).
				recsSB, namesSB := buildRecs()
				restoreProbe := replayer.SetMySQLNarrowProbeDisabledForTest(true)
				defer restoreProbe()
				mmSB, _ := wireDiskMM(t, recsSB, namesSB)
				mmSB.SetInboundOrigin(ks, false)
				mmSB.ServeExactWorker(namesSB)
				mmSB.ServeExactTest("t1", nil)
				_, okSB, missSB, errSB := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mmSB, dc, eng)

				if errSB != nil || okFull != okSB {
					t.Fatalf("%s open-test varying slot parity mismatch: full=(ok=%v err=%v) sb=(ok=%v err=%v miss=%+v)", door, okFull, errFull, okSB, errSB, missSB)
				}
			})
		}
	})

	t.Run("giant_bucket_write_uses_whole_shape_has_data_and_hardened_peer_probe", func(t *testing.T) {
		const giantSQL = "INSERT INTO giant_events (tag, nonce, created_at) VALUES (?, ?, ?)"
		var recs []*models.Mock
		var startNames []string
		// 120 unmarked writes sharing tag="boot" (all fall into ONE giant
		// bucket >64): first 119 share "tier-gold" and g-119 carries
		// "tier-silver". Giant-bucket write path must pass
		// wholeShapeHasData=true so OutsidePauseState records hasData=true
		// (not cached false) and refuses a fresh UUID in open test t1.
		for i := 0; i < 120; i++ {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			info := "tier-gold"
			if i == 119 {
				info = "tier-silver"
			}
			name := fmt.Sprintf("g-%d", i)
			m := &models.Mock{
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
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 120, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 5, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "boot"},
									{Type: uint16(mysql.FieldTypeString), Value: mkUUID("giant-nonce", i)},
									{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
								},
							},
							Meta: map[string]string{"query": giantSQL},
						},
					}},
					MySQLResponses: []mysql.Response{{
						Payload: info,
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 1}, Type: "OK"},
							Message: &mysql.OKPacket{AffectedRows: 1, Info: info},
						},
					}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
			recs = append(recs, m)
			startNames = append(startNames, name)
		}
		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, startNames)
		dc := &wire.DecodeContext{
			Database:           "shop",
			Username:           "app",
			StmtIDToQuery:      map[uint32]string{5: giantSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{5: {StatementID: 5, NumParams: 3}},
		}
		eng := replayer.NoiseEngineForTest(false, false)
		// First call on giant bucket (between tests) must serve tier-gold (not WRONG-MARKED).
		liveReq := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 120, SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
				},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 5, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "boot"},
						{Type: uint16(mysql.FieldTypeString), Value: mkUUID("giant-live", 1)},
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
					},
				},
				Meta: map[string]string{"query": giantSQL},
			},
		}
		resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, liveReq, mm, dc, eng)
		if err != nil || !ok || resp == nil || resp.Payload != "tier-gold" {
			t.Fatalf("giant-bucket write must serve tier-gold without marked hijack (ok=%v resp=%v err=%v miss=%+v)", ok, resp, err, miss)
		}
		// Now enter open test t1 with a fresh app-minted UUID: because
		// giant-bucket passed wholeShapeHasData=true, OutsidePauseState must
		// have hasData=true (NOT cached false!) and refuse a fresh UUID in
		// open test on this data-bearing write shape.
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactWorker(startNames)
		mm.ServeExactTest("t1", nil)
		liveReqOpen := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 120, SequenceID: 0},
					Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
				},
				Message: &mysql.StmtExecutePacket{
					Status: 0x17, StatementID: 5, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "boot"},
						{Type: uint16(mysql.FieldTypeString), Value: mkUUID("giant-open-fresh", 2)},
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
					},
				},
				Meta: map[string]string{"query": giantSQL},
			},
		}
		respOpen, okOpen, _, errOpen := replayer.MatchWithEngineForTest(ctx, logger, liveReqOpen, mm, dc, eng)
		if errOpen != nil || okOpen {
			t.Fatalf("giant-bucket data-bearing write must refuse fresh UUID in open test (ok=%v resp=%v err=%v)", okOpen, respOpen, errOpen)
		}
	})

	// S1 + T1 two-form parity: same DB "shop", app returns plain empty-Info OK
	// (so idx.AllAnswersHaveData==false) while otherusr returns distinct
	// OKPacket.Info ("tier-gold"/"tier-silver") with two exact copies o0 and o1
	// in gap1. Spending o0 MUST skip spent o0 and serve unspent o1 on Call 2
	// (then refuse Call 3) across BOTH COM_STMT_EXECUTE and COM_QUERY.
	t.Run("same_db_reverse_otherusr_data_spent_exact_serves_unspent", func(t *testing.T) {
		const sqlExec = "INSERT INTO audit_same_db_rev (tag, tenant, seen_at) VALUES (?, ?, ?)"
		for _, mode := range []string{"com_stmt_execute", "com_query"} {
			t.Run(mode, func(t *testing.T) {
				var recs []*models.Mock
				var gap1Names []string
				custOtherExact := mkUUID("rev-other-exact", 1)
				mkRec := func(name, user, tenant, info string, ts time.Time) *models.Mock {
					var req mysql.Request
					if mode == "com_query" {
						q := fmt.Sprintf("INSERT INTO audit_same_db_rev (tag, tenant, seen_at) VALUES ('boot', '%s', '2026-12-30')", tenant)
						req = mysql.Request{
							PacketBundle: mysql.PacketBundle{
								Header: &mysql.PacketInfo{
									Header: &mysql.Header{PayloadLength: uint32(len(q) + 1), SequenceID: 0},
									Type:   mysql.CommandStatusToString(mysql.COM_QUERY),
								},
								Message: &mysql.QueryPacket{Command: byte(mysql.COM_QUERY), Query: q},
							},
						}
					} else {
						req = mysql.Request{
							PacketBundle: mysql.PacketBundle{
								Header: &mysql.PacketInfo{
									Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
									Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
								},
								Message: &mysql.StmtExecutePacket{
									Status: 0x17, StatementID: 7, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
									Parameters: []mysql.Parameter{
										{Type: uint16(mysql.FieldTypeString), Value: "boot"},
										{Type: uint16(mysql.FieldTypeString), Value: tenant},
										{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
									},
								},
								Meta: map[string]string{"query": sqlExec},
							},
						}
					}
					return &models.Mock{
						Version: models.GetVersion(),
						Name:    name,
						Kind:    models.MySQL,
						Spec: models.MockSpec{
							Metadata: map[string]string{
								"type":                     "mocks",
								"database":                 "shop",
								"username":                 user,
								models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
							},
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
							MySQLRequests:    []mysql.Request{req},
							MySQLResponses: []mysql.Response{{
								// Real recorded empty Payload string; Info carries data.
								Payload: "",
								PacketBundle: mysql.PacketBundle{
									Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 1}, Type: "OK"},
									Message: &mysql.OKPacket{AffectedRows: 1, Info: info},
								},
							}},
						},
						TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
					}
				}
				// 20 plain-OK recordings for user "app" -> idx.AllAnswersHaveData=false
				// and bucket enters tryMySQLShapeBucketRAM (>= 16 threshold).
				for i := 0; i < 20; i++ {
					name := fmt.Sprintf("app-plain-%d", i)
					ts := base.Add(time.Duration(i+1) * time.Millisecond)
					recs = append(recs, mkRec(name, "app", mkUUID("rev-app", i), "", ts))
					gap1Names = append(gap1Names, name)
				}
				// User "otherusr": two exact copies for custOtherExact (o0="tier-gold",
				// o1="tier-silver") so LoginAnswerHasData(shop/otherusr)=(true,true)
				// while app's 20 plain-OK copies keep idx.AllAnswersHaveData=false.
				recs = append(recs,
					mkRec("other-o0", "otherusr", custOtherExact, "tier-gold", base.Add(300*time.Millisecond)),
					mkRec("other-o1", "otherusr", custOtherExact, "tier-silver", base.Add(310*time.Millisecond)),
				)
				gap1Names = append(gap1Names, "other-o0", "other-o1")

				restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
				defer restore()
				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SeedStartupCutoff(w1Start)
				mm.SeedRecordedWindows(windows)
				allRecs := recs
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, rec := range allRecs {
						r := rec
						if !visit(r.Name, func() (*models.Mock, error) { return r, nil }) {
							break
						}
					}
					return nil
				})
				mm.SetMocksWithWindow(recs, nil, models.BaseTime, w2End.Add(time.Hour))
				mm.ServeExactBackground(models.RecordedWithS12Routing, nil, nil)
				mm.ServeExactWorker(gap1Names)
				// Open test t1 exercises match.go:6157/6279 (tryMySQLShapeBucketRAM,
				// outside=false) and match.go:6184/6305 (sg.MockSpent filter).
				mm.ServeExactTest("t1", nil)

				dcApp := &wire.DecodeContext{
					Database:           "shop",
					Username:           "app",
					StmtIDToQuery:      map[uint32]string{7: sqlExec},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{7: {StatementID: 7, NumParams: 3}},
				}
				dcOther := &wire.DecodeContext{
					Database:           "shop",
					Username:           "otherusr",
					StmtIDToQuery:      map[uint32]string{7: sqlExec},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{7: {StatementID: 7, NumParams: 3}},
				}
				eng := replayer.NoiseEngineForTest(false, false)
				mkLiveFor := func(tenant string) mysql.Request {
					if mode == "com_query" {
						q := fmt.Sprintf("INSERT INTO audit_same_db_rev (tag, tenant, seen_at) VALUES ('boot', '%s', '2026-12-30')", tenant)
						return mysql.Request{
							PacketBundle: mysql.PacketBundle{
								Header: &mysql.PacketInfo{
									Header: &mysql.Header{PayloadLength: uint32(len(q) + 1), SequenceID: 0},
									Type:   mysql.CommandStatusToString(mysql.COM_QUERY),
								},
								Message: &mysql.QueryPacket{Command: byte(mysql.COM_QUERY), Query: q},
							},
						}
					}
					return mysql.Request{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 7, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "boot"},
									{Type: uint16(mysql.FieldTypeString), Value: tenant},
									{Type: uint16(mysql.FieldTypeString), Value: "2026-12-30"},
								},
							},
							Meta: map[string]string{"query": sqlExec},
						},
					}
				}
				mkLive := func() mysql.Request { return mkLiveFor(custOtherExact) }
				okInfo := func(resp *mysql.Response) string {
					if resp == nil {
						return ""
					}
					if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
						return okp.Info
					}
					return ""
				}
				// Warm user "app" first (plain OK, info="") so both logins are active on db "shop".
				rApp, okApp, missApp, errApp := replayer.MatchWithEngineForTest(ctx, logger, mkLiveFor(mkUUID("rev-app", 0)), mm, dcApp, eng)
				if errApp != nil || !okApp || okInfo(rApp) != "" {
					t.Fatalf("%s app call must serve plain OK: ok=%v info=%q err=%v miss=%+v", mode, okApp, okInfo(rApp), errApp, missApp)
				}
				// Call 1 serves o0 ("tier-gold") and marks o0 spent.
				r1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(ctx, logger, mkLive(), mm, dcOther, eng)
				if err1 != nil || !ok1 || okInfo(r1) != "tier-gold" {
					t.Fatalf("%s call 1 must serve o0 (tier-gold): ok=%v info=%q err=%v miss=%+v", mode, ok1, okInfo(r1), err1, miss1)
				}
				// Call 2 MUST skip spent o0 and serve unspent o1 ("tier-silver"), not falsely refuse.
				r2, ok2, miss2, err2 := replayer.MatchWithEngineForTest(ctx, logger, mkLive(), mm, dcOther, eng)
				if err2 != nil || !ok2 || okInfo(r2) != "tier-silver" {
					t.Fatalf("%s call 2 must skip spent o0 and serve unspent o1 (tier-silver): ok=%v info=%q err=%v miss=%+v", mode, ok2, okInfo(r2), err2, miss2)
				}
				// Call 3 MUST refuse (both o0 and o1 spent on data-bearing login).
				r3, ok3, _, err3 := replayer.MatchWithEngineForTest(ctx, logger, mkLive(), mm, dcOther, eng)
				if err3 != nil || ok3 {
					t.Fatalf("%s call 3 must refuse after both copies spent: ok=%v info=%q err=%v", mode, ok3, okInfo(r3), err3)
				}
			})
		}
	})

	// S2 + L1 + T1: BinaryProtocolResultSet with 65 rows and >20 KiB spilled
	// cells (empty Payload) differing only in timestamp stays repeatable past
	// call N+1, while distinct data refuses past call 2; and spilled originals
	// remain unmutated.
	t.Run("binary_resultset_65rows_20kib_repeatable_and_data_bearing", func(t *testing.T) {
		const binSQL = "CALL sync_bin_heartbeat(?, ?, ?)"
		gap1Start := w1End.Add(time.Second)
		mkBinRS := func(tsVal, payloadCell string) *mysql.BinaryProtocolResultSet {
			rows := make([]*mysql.BinaryRow, 65)
			for r := 0; r < 65; r++ {
				val := payloadCell
				if r == 0 {
					val = tsVal
				}
				rows[r] = &mysql.BinaryRow{
					Values: []mysql.ColumnEntry{
						{Name: "k", Type: mysql.FieldTypeVarString, Value: fmt.Sprintf("r-%02d", r)},
						{Name: "v", Type: mysql.FieldTypeVarString, Value: val},
					},
				}
			}
			return &mysql.BinaryProtocolResultSet{
				Columns: []*mysql.ColumnDefinition41{
					{Name: "k", Type: byte(mysql.FieldTypeVarString)},
					{Name: "v", Type: byte(mysql.FieldTypeVarString)},
				},
				Rows: rows,
			}
		}
		bigCell := strings.Repeat("b", 400) // 65 * 400 > 26 KiB -> DiskMocks spills >= 8 KiB
		for _, tc := range []struct {
			name      string
			distinct  bool
			expect3rd bool
		}{
			{name: "timestamp_only_repeatable", distinct: false, expect3rd: true},
			{name: "distinct_data_refuses_3rd", distinct: true, expect3rd: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var recs []*models.Mock
				var names []string
				custA := mkUUID("bin-cust-a", 1)
				for i := 0; i < 66; i++ {
					ts := gap1Start.Add(time.Duration(i+1) * time.Second)
					cust := mkUUID("bin-peer", i)
					cell := bigCell
					if i < 2 {
						cust = custA
					} else if tc.distinct {
						cell = bigCell + fmt.Sprintf("-diff-%d", i)
					}
					tsStr := ts.Format(time.RFC3339)
					name := fmt.Sprintf("bin-%s-%d", tc.name, i)
					recs = append(recs, &models.Mock{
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
							MySQLRequests: []mysql.Request{{
								PacketBundle: mysql.PacketBundle{
									Header: &mysql.PacketInfo{
										Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
										Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
									},
									Message: &mysql.StmtExecutePacket{
										Status: 0x17, StatementID: 8, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
										Parameters: []mysql.Parameter{
											{Type: uint16(mysql.FieldTypeString), Value: "hb"},
											{Type: uint16(mysql.FieldTypeString), Value: cust},
											{Type: uint16(mysql.FieldTypeString), Value: tsStr},
										},
									},
									Meta: map[string]string{"query": binSQL},
								},
							}},
							MySQLResponses: []mysql.Response{{
								Payload: "",
								PacketBundle: mysql.PacketBundle{
									Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 26000, SequenceID: 1}, Type: "BinaryProtocolResultSet"},
									Message: mkBinRS(tsStr, cell),
								},
							}},
						},
						TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
					})
					names = append(names, name)
				}
				restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
				defer restore()
				mm, _ := wireDiskMM(t, recs, names)
				liveClock := gap1Start.Add(5 * time.Minute)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
				mm.ServeExactTest("t1", nil)
				mm.ReleaseExactTest("t1", w1End)
				mm.ServeExactPool("gap1", names)

				dc := &wire.DecodeContext{
					Database:           "shop",
					Username:           "app",
					StmtIDToQuery:      map[uint32]string{8: binSQL},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{8: {StatementID: 8, NumParams: 3}},
				}
				eng := replayer.NoiseEngineForTest(false, false)
				mkReq := func(callIdx int) mysql.Request {
					return mysql.Request{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 8, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "hb"},
									{Type: uint16(mysql.FieldTypeString), Value: custA},
									{Type: uint16(mysql.FieldTypeString), Value: liveClock.Add(time.Duration(callIdx) * time.Second).Format(time.RFC3339)},
								},
							},
							Meta: map[string]string{"query": binSQL},
						},
					}
				}
				for call := 1; call <= 3; call++ {
					resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, mkReq(call), mm, dc, eng)
					if err != nil {
						t.Fatalf("call %d err: %v", call, err)
					}
					if call <= 2 && (!ok || resp == nil) {
						t.Fatalf("call %d must serve: ok=%v resp=%v miss=%+v", call, ok, resp, miss)
					}
					if call == 3 && ok != tc.expect3rd {
						t.Fatalf("call 3 ok=%v want %v (resp=%v miss=%+v)", ok, tc.expect3rd, resp, miss)
					}
				}
			})
		}
	})

	// R6 S1 + T1a: when user "otherusr" has spent/evicted data-bearing writes
	// in the same narrowed bucket while user "app" has plain-OK writes on the
	// same DB/shape, spending otherusr's writes MUST NOT cause sawSpentDataWrite
	// to falsely refuse app's valid plain-OK writes.
	t.Run("r6_s1_otherusr_spent_data_never_refuses_app_plain_ok", func(t *testing.T) {
		const sqlText = "INSERT INTO audit_r6_s1 (tag, tenant, seen_at) VALUES (?, ?, ?)"
		gap1Start := w1End.Add(time.Second)
		sharedUUID := mkUUID("r6-s1-shared", 1)
		mkOKMock := func(name, user, tenant, info string, ts time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                     "mocks",
						"database":                 "shop",
						"username":                 user,
						models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 9, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "hb"},
									{Type: uint16(mysql.FieldTypeString), Value: tenant},
									{Type: uint16(mysql.FieldTypeString), Value: ts.Format(time.RFC3339)},
								},
							},
							Meta: map[string]string{"query": sqlText},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: "OK"},
							Message: &mysql.OKPacket{AffectedRows: 1, Info: info},
						},
					}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
		}

		var recs []*models.Mock
		var names []string
		// 70 plain-OK writes for user "app" in gap1 (distinct UUIDs, >64 window cap).
		for i := 0; i < 70; i++ {
			name := fmt.Sprintf("r6-s1-app-%d", i)
			recs = append(recs, mkOKMock(name, "app", mkUUID("r6-s1-app", i), "", gap1Start.Add(time.Duration(i)*time.Second)))
			names = append(names, name)
		}
		// 2 data-bearing writes for user "otherusr" in gap1 on sharedUUID.
		recs = append(recs,
			mkOKMock("r6-s1-other-0", "otherusr", sharedUUID, "tier-gold", gap1Start.Add(80*time.Second)),
			mkOKMock("r6-s1-other-1", "otherusr", sharedUUID, "tier-silver", gap1Start.Add(81*time.Second)),
		)
		names = append(names, "r6-s1-other-0", "r6-s1-other-1")

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(w1Start)
		mm.SeedRecordedWindows(windows)
		allRecs := recs
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, rec := range allRecs {
				r := rec
				if !visit(r.Name, func() (*models.Mock, error) { return r, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, recs, models.BaseTime, w2End.Add(time.Hour))
		liveClock := gap1Start.Add(5 * time.Minute)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
		mm.ServeExactWorker(names)
		mm.ServeExactTest("t1", nil)
		mm.ReleaseExactTest("t1", w1End)
		mm.ServeExactPool("gap1", names)

		eng := replayer.NoiseEngineForTest(false, false)
		mkLive := func(tenant string, sec int) mysql.Request {
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
						Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
					},
					Message: &mysql.StmtExecutePacket{
						Status: 0x17, StatementID: 9, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: "hb"},
							{Type: uint16(mysql.FieldTypeString), Value: tenant},
							{Type: uint16(mysql.FieldTypeString), Value: liveClock.Add(time.Duration(sec) * time.Second).Format(time.RFC3339)},
						},
					},
					Meta: map[string]string{"query": sqlText},
				},
			}
		}
		dcOther := &wire.DecodeContext{
			Database:           "shop",
			Username:           "otherusr",
			StmtIDToQuery:      map[uint32]string{9: sqlText},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{9: {StatementID: 9, NumParams: 3}},
		}
		dcApp := &wire.DecodeContext{
			Database:           "shop",
			Username:           "app",
			StmtIDToQuery:      map[uint32]string{9: sqlText},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{9: {StatementID: 9, NumParams: 3}},
		}

		// Spend both of otherusr's data-bearing writes on sharedUUID.
		for call := 1; call <= 2; call++ {
			if _, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, mkLive(sharedUUID, call), mm, dcOther, eng); err != nil || !ok {
				t.Fatalf("otherusr call %d must serve: ok=%v err=%v miss=%+v", call, ok, err, miss)
			}
		}
		// Now app sends a valid plain-OK write on sharedUUID (hitting the bucket
		// whose only entries are otherusr's spent data-bearing mocks): MUST NOT
		// be falsely refused by otherusr's spent writes.
		respApp, okApp, missApp, errApp := replayer.MatchWithEngineForTest(ctx, logger, mkLive(sharedUUID, 10), mm, dcApp, eng)
		if errApp != nil || !okApp || respApp == nil {
			t.Fatalf("app plain-OK write must NOT be refused by otherusr's spent data-bearing writes: ok=%v err=%v miss=%+v", okApp, errApp, missApp)
		}
	})

	// R6 S2 + T1b: in a >256-recording giant shape where app has plain-OK writes
	// (idx.AllAnswersHaveData==false) while otherusr has data-bearing writes,
	// reaching mysqlRunScalarWindowBatchedFallback (>64 looks) MUST enforce
	// UUID matching for otherusr and refuse an unrecorded customer UUID.
	t.Run("r6_s2_batched_fallback_enforces_uuid_for_data_bearing_login", func(t *testing.T) {
		const sqlText = "INSERT INTO audit_r6_s2 (tag, tenant, seen_at) VALUES (?, ?, ?)"
		gap1Start := w1End.Add(time.Second)
		otherUUID := mkUUID("r6-s2-other-rec", 1)
		// Known UUID belonging to app's recorded mock r6-s2-app-000 (indexed in
		// the recorded set so DynamicValOriginIndex recognizes it in gap1).
		knownOtherAppUUID := mkUUID("r6-s2-app", 0)
		freshStrangerUUID := mkUUID("r6-s2-stranger", 99)
		mkOKMock := func(name, user, tenant, info string, ts time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                     "mocks",
						"database":                 "shop",
						"username":                 user,
						models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 10, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "hb"},
									{Type: uint16(mysql.FieldTypeString), Value: tenant},
									{Type: uint16(mysql.FieldTypeString), Value: ts.Format(time.RFC3339)},
								},
							},
							Meta: map[string]string{"query": sqlText},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: "OK"},
							Message: &mysql.OKPacket{AffectedRows: 1, Info: info},
						},
					}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
		}

		// 260 plain-OK writes for user "app" (>256 bigShapeNoWalk + >64 giant)
		// keeping idx.AllAnswersHaveData==false, plus 2 data-bearing writes for
		// user "otherusr" on otherUUID (and a fixed-tenant case for UUID-vs-plain).
		var recs []*models.Mock
		var names []string
		for i := 0; i < 260; i++ {
			name := fmt.Sprintf("r6-s2-app-%03d", i)
			recs = append(recs, mkOKMock(name, "app", mkUUID("r6-s2-app", i), "", gap1Start.Add(time.Duration(i)*time.Millisecond)))
			names = append(names, name)
		}
		recs = append(recs,
			mkOKMock("r6-s2-other-0", "otherusr", otherUUID, "tier-gold", gap1Start.Add(500*time.Millisecond)),
			mkOKMock("r6-s2-other-1", "otherusr", otherUUID, "tier-silver", gap1Start.Add(501*time.Millisecond)),
		)
		names = append(names, "r6-s2-other-0", "r6-s2-other-1")

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, names)
		liveClock := gap1Start.Add(5 * time.Minute)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
		mm.ServeExactTest("t1", nil)
		mm.ReleaseExactTest("t1", w1End)
		mm.ServeExactPool("gap1", names)

		dcOther := &wire.DecodeContext{
			Database:           "shop",
			Username:           "otherusr",
			StmtIDToQuery:      map[uint32]string{10: sqlText},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{10: {StatementID: 10, NumParams: 3}},
		}
		eng := replayer.NoiseEngineForTest(false, false)
		mkLiveReq := func(tenant string) mysql.Request {
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
						Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
					},
					Message: &mysql.StmtExecutePacket{
						Status: 0x17, StatementID: 10, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: "hb"},
							{Type: uint16(mysql.FieldTypeString), Value: tenant},
							{Type: uint16(mysql.FieldTypeString), Value: liveClock.Format(time.RFC3339)},
						},
					},
					Meta: map[string]string{"query": sqlText},
				},
			}
		}
		resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, logger, mkLiveReq(knownOtherAppUUID), mm, dcOther, eng)
		if err != nil {
			t.Fatalf("known-other-app UUID call err: %v", err)
		}
		if ok || resp != nil {
			t.Fatalf("data-bearing otherusr MUST refuse app's recorded UUID even when app keeps AllAnswersHaveData=false (ok=%v resp=%v)", ok, resp)
		}

		// Also verify otherusr's 2 data-bearing copies serve exact twice and
		// refuse call 3 in this 262-mock (>256 bigShapeNoWalk) bucket without
		// wrapping or borrowing any of app's 260 plain-OK mocks.
		for call := 1; call <= 2; call++ {
			rCall, okCall, missCall, errCall := replayer.MatchWithEngineForTest(ctx, logger, mkLiveReq(otherUUID), mm, dcOther, eng)
			if errCall != nil || !okCall || rCall == nil {
				t.Fatalf("otherusr call %d must serve its data-bearing copy: ok=%v err=%v miss=%+v", call, okCall, errCall, missCall)
			}
		}
		r3, ok3, _, err3 := replayer.MatchWithEngineForTest(ctx, logger, mkLiveReq(otherUUID), mm, dcOther, eng)
		if err3 != nil || ok3 || r3 != nil {
			t.Fatalf("otherusr call 3 past 2 spent data-bearing copies MUST refuse (not wrap or borrow app): ok=%v resp=%v err=%v", ok3, r3 != nil, err3)
		}
		rFresh, okFresh, _, errFresh := replayer.MatchWithEngineForTest(ctx, logger, mkLiveReq(freshStrangerUUID), mm, dcOther, eng)
		if errFresh != nil || okFresh || rFresh != nil {
			t.Fatalf("otherusr call 4 with fresh UUID past 2 spent data-bearing copies MUST refuse (not borrow app): ok=%v resp=%v err=%v", okFresh, rFresh != nil, errFresh)
		}
	})

	// R6 a11 S3 + T3: loginHash==0 (empty db/user metadata) data-bearing cohort
	// alongside 70 plain-OK "shop"/"app" recordings in a giant bucket MUST isolate
	// loginHash==0 and refuse call 3 past the 2 spent data-bearing copies instead
	// of latching app's hash on rejected pass-1 candidates and wrapping.
	t.Run("r6_s3_login_hash_zero_giant_no_wrap_or_app_leak", func(t *testing.T) {
		const sqlText = "INSERT INTO audit_r6_s3_zero (tenant, seen_at) VALUES (?, ?)"
		gap1Start := w1End.Add(time.Second)
		mkExecReq := func(tenant, seenAt string) mysql.Request {
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 96, SequenceID: 0},
						Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
					},
					Message: &mysql.StmtExecutePacket{
						Status: 0x17, StatementID: 11, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: tenant},
							{Type: uint16(mysql.FieldTypeString), Value: seenAt},
						},
					},
					Meta: map[string]string{"query": sqlText},
				},
			}
		}
		mkMock := func(name, db, user string, ts time.Time, info string) *models.Mock {
			md := map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			}
			if db != "" {
				md["database"] = db
			}
			if user != "" {
				md["username"] = user
			}
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					Metadata:         md,
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MySQLRequests:    []mysql.Request{mkExecReq("shared", ts.Format(time.RFC3339))},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: "OK"},
							Message: &mysql.OKPacket{AffectedRows: 1, Info: info},
						},
					}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
		}

		var recs []*models.Mock
		var names []string
		for i := 0; i < 70; i++ {
			name := fmt.Sprintf("r6-s3-app-%02d", i)
			recs = append(recs, mkMock(name, "shop", "app", gap1Start.Add(time.Duration(i)*time.Second), ""))
			names = append(names, name)
		}
		recs = append(recs,
			mkMock("r6-s3-zero-0", "", "", gap1Start.Add(100*time.Second), "tier-gold"),
			mkMock("r6-s3-zero-1", "", "", gap1Start.Add(101*time.Second), "tier-silver"),
		)
		names = append(names, "r6-s3-zero-0", "r6-s3-zero-1")

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(w1Start)
		mm.SeedRecordedWindows(windows)
		allRecs := recs
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, rec := range allRecs {
				r := rec
				if !visit(r.Name, func() (*models.Mock, error) { return r, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(recs, nil, models.BaseTime, w2End.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, nil, nil)
		mm.ServeExactWorker(names)
		mm.ServeExactTest("t2", nil)
		liveClock := gap1Start.Add(5 * time.Minute)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })

		dcZero := &wire.DecodeContext{
			StmtIDToQuery:      map[uint32]string{11: sqlText},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{11: {StatementID: 11, NumParams: 2}},
		}
		eng := replayer.NoiseEngineForTest(false, false)
		for call := 1; call <= 2; call++ {
			resp, ok, miss, err := replayer.MatchWithEngineForTest(ctx, logger, mkExecReq("shared", liveClock.Add(time.Duration(call)*time.Second).Format(time.RFC3339)), mm, dcZero, eng)
			if err != nil || !ok || resp == nil {
				t.Fatalf("zero-login giant call %d must serve: ok=%v err=%v miss=%+v", call, ok, err, miss)
			}
		}
		resp3, ok3, _, err3 := replayer.MatchWithEngineForTest(ctx, logger, mkExecReq("shared", liveClock.Add(3*time.Second).Format(time.RFC3339)), mm, dcZero, eng)
		if err3 != nil || ok3 || resp3 != nil {
			t.Fatalf("zero-login giant call 3 past 2 data-bearing copies MUST refuse: ok=%v resp=%v err=%v", ok3, resp3 != nil, err3)
		}
	})

	// R8 S1 + T1a: in a >256-rec batched fallback shape containing a
	// databaseUnknown="true" peer (seeding loginAnsState[0]) and a connID-only
	// recording (database="shop", connID="c1", no username):
	//  (a) a live call with DatabaseUnknown+UsernameUnknown MUST still match
	//      a database="shop" recording (not refused by loginAnsState[0]);
	//  (b) a live call with Database="shop", Username="app" MUST still match
	//      the connID-only recording (not dropped by missing username).
	t.Run("r8_s1_batched_fallback_unknown_live_and_connid", func(t *testing.T) {
		const sqlText = "INSERT INTO audit_r8_s1 (tag, tenant, seen_at) VALUES (?, ?, ?)"
		gap1Start := w1End.Add(time.Second)
		targetShopUUID := mkUUID("r8-s1-shop-target", 5)
		targetConnUUID := mkUUID("r8-s1-conn-target", 6)
		mkMock := func(name string, md map[string]string, tenant, info string, ts time.Time) *models.Mock {
			meta := map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			}
			for k, v := range md {
				meta[k] = v
			}
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					Metadata:         meta,
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 12, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "hb"},
									{Type: uint16(mysql.FieldTypeString), Value: tenant},
									{Type: uint16(mysql.FieldTypeString), Value: ts.Format(time.RFC3339)},
								},
							},
							Meta: map[string]string{"query": sqlText},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: "OK"},
							Message: &mysql.OKPacket{AffectedRows: 1, Info: info},
						},
					}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
		}

		var recs []*models.Mock
		var names []string
		for i := 0; i < 260; i++ {
			name := fmt.Sprintf("r8-s1-shop-%03d", i)
			tenant := mkUUID("r8-s1-shop", i)
			if i == 5 {
				tenant = targetShopUUID
			}
			recs = append(recs, mkMock(name, map[string]string{"database": "shop", "username": "app"}, tenant, "", gap1Start.Add(time.Duration(i)*time.Millisecond)))
			names = append(names, name)
		}
		recs = append(recs,
			mkMock("r8-s1-unknown-peer", map[string]string{"databaseUnknown": "true"}, mkUUID("r8-s1-unk", 1), "", gap1Start.Add(400*time.Millisecond)),
			mkMock("r8-s1-connid-only", map[string]string{"database": "shop", "connID": "c1"}, targetConnUUID, "conn-only-ok", gap1Start.Add(401*time.Millisecond)),
		)
		names = append(names, "r8-s1-unknown-peer", "r8-s1-connid-only")

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, names)
		liveClock := gap1Start.Add(5 * time.Minute)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
		mm.ServeExactTest("t1", nil)
		mm.ReleaseExactTest("t1", w1End)
		mm.ServeExactPool("gap1", names)

		eng := replayer.NoiseEngineForTest(false, false)
		mkLiveReq := func(tenant string) mysql.Request {
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 100, SequenceID: 0},
						Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
					},
					Message: &mysql.StmtExecutePacket{
						Status: 0x17, StatementID: 12, IterationCount: 1, ParameterCount: 3, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: "hb"},
							{Type: uint16(mysql.FieldTypeString), Value: tenant},
							{Type: uint16(mysql.FieldTypeString), Value: liveClock.Format(time.RFC3339)},
						},
					},
					Meta: map[string]string{"query": sqlText},
				},
			}
		}

		// (a) Unknown live DB+user must still match database="shop" recording.
		dcUnknown := &wire.DecodeContext{
			DatabaseUnknown:    true,
			UsernameUnknown:    true,
			StmtIDToQuery:      map[uint32]string{12: sqlText},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{12: {StatementID: 12, NumParams: 3}},
		}
		respUnk, okUnk, missUnk, errUnk := replayer.MatchWithEngineForTest(ctx, logger, mkLiveReq(targetShopUUID), mm, dcUnknown, eng)
		if errUnk != nil || !okUnk || respUnk == nil {
			t.Fatalf("unknown live DB/user must match database=shop recording in batched fallback: ok=%v err=%v miss=%+v", okUnk, errUnk, missUnk)
		}

		// (b) Known shop/app live call must still match connID-only recording.
		dcApp := &wire.DecodeContext{
			Database:           "shop",
			Username:           "app",
			StmtIDToQuery:      map[uint32]string{12: sqlText},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{12: {StatementID: 12, NumParams: 3}},
		}
		respConn, okConn, missConn, errConn := replayer.MatchWithEngineForTest(ctx, logger, mkLiveReq(targetConnUUID), mm, dcApp, eng)
		if errConn != nil || !okConn || respConn == nil {
			t.Fatalf("known shop/app live call must match connID-only recording: ok=%v err=%v miss=%+v", okConn, errConn, missConn)
		}

		// (c) Also force the >64-look giant-bucket batched fallback directly
		// (260 recordings sharing tag="hb" + timestamp-only slot so idx.Query
		// enters giant bucket and reaches mysqlRunScalarWindowBatchedFallback
		// after 64 misses): both unknown live DB/user AND shop/app -> connID-only
		// MUST serve from batched fallback.
		const sqlGiant = "INSERT INTO audit_r8_s1_giant (tag, seen_at) VALUES (?, ?)"
		mkGiantMock := func(name string, md map[string]string, info string, ts time.Time) *models.Mock {
			meta := map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			}
			for k, v := range md {
				meta[k] = v
			}
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					Metadata:         meta,
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{PayloadLength: 96, SequenceID: 0},
								Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
							},
							Message: &mysql.StmtExecutePacket{
								Status: 0x17, StatementID: 14, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: "hb"},
									{Type: uint16(mysql.FieldTypeString), Value: ts.Format(time.RFC3339)},
								},
							},
							Meta: map[string]string{"query": sqlGiant},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: "OK"},
							Message: &mysql.OKPacket{AffectedRows: 1, Info: info},
						},
					}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
		}
		var gRecs []*models.Mock
		var gNames []string
		// Put 70 non-matching otherdb/otherusr mocks first so tryGiant hits the
		// 64-look cap and transitions to mysqlRunScalarWindowBatchedFallback,
		// plus 190 shop/app mocks, 1 databaseUnknown peer, and 1 connID-only mock.
		for i := 0; i < 70; i++ {
			name := fmt.Sprintf("r8-s1-g-other-%03d", i)
			gRecs = append(gRecs, mkGiantMock(name, map[string]string{"database": "otherdb", "username": "otherusr"}, "", gap1Start.Add(time.Duration(i)*time.Millisecond)))
			gNames = append(gNames, name)
		}
		for i := 0; i < 190; i++ {
			name := fmt.Sprintf("r8-s1-g-shop-%03d", i)
			gRecs = append(gRecs, mkGiantMock(name, map[string]string{"database": "shop", "username": "app"}, "", gap1Start.Add(time.Duration(100+i)*time.Millisecond)))
			gNames = append(gNames, name)
		}
		gRecs = append(gRecs,
			mkGiantMock("r8-s1-g-unk-peer", map[string]string{"databaseUnknown": "true"}, "", gap1Start.Add(400*time.Millisecond)),
			mkGiantMock("r8-s1-g-connid", map[string]string{"database": "shop", "connID": "c1"}, "conn-giant-ok", gap1Start.Add(401*time.Millisecond)),
		)
		gNames = append(gNames, "r8-s1-g-unk-peer", "r8-s1-g-connid")
		mmG, _ := wireDiskMM(t, gRecs, gNames)
		mmG.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
		mmG.ServeExactTest("t1", nil)
		mmG.ReleaseExactTest("t1", w1End)
		mmG.ServeExactPool("gap1", gNames)

		mkGiantLive := func(ts time.Time) mysql.Request {
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 96, SequenceID: 0},
						Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
					},
					Message: &mysql.StmtExecutePacket{
						Status: 0x17, StatementID: 14, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: "hb"},
							{Type: uint16(mysql.FieldTypeString), Value: ts.Format(time.RFC3339)},
						},
					},
					Meta: map[string]string{"query": sqlGiant},
				},
			}
		}
		dcGiantUnk := &wire.DecodeContext{
			DatabaseUnknown:    true,
			UsernameUnknown:    true,
			StmtIDToQuery:      map[uint32]string{14: sqlGiant},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{14: {StatementID: 14, NumParams: 2}},
		}
		if rGU, okGU, missGU, errGU := replayer.MatchWithEngineForTest(ctx, logger, mkGiantLive(liveClock), mmG, dcGiantUnk, eng); errGU != nil || !okGU || rGU == nil {
			t.Fatalf("giant batched fallback unknown live DB/user must serve: ok=%v err=%v miss=%+v", okGU, errGU, missGU)
		}
		dcGiantApp := &wire.DecodeContext{
			Database:           "shop",
			Username:           "app",
			StmtIDToQuery:      map[uint32]string{14: sqlGiant},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{14: {StatementID: 14, NumParams: 2}},
		}
		if rGA, okGA, missGA, errGA := replayer.MatchWithEngineForTest(ctx, logger, mkGiantLive(gap1Start.Add(401*time.Millisecond)), mmG, dcGiantApp, eng); errGA != nil || !okGA || rGA == nil {
			t.Fatalf("giant batched fallback shop/app must match connID-only recording: ok=%v err=%v miss=%+v", okGA, errGA, missGA)
		}
	})

	// R8 S2 + T1b: live connection with known Database="shop" and
	// UsernameUnknown=true (loginHash=H("shop","")!=0) MUST retain per-DB
	// isolation against 260 plain-OK recordings on database="otherdb" and
	// refuse call 2 past shop's single data-bearing recording.
	t.Run("r8_s2_username_unknown_retains_db_isolation", func(t *testing.T) {
		const sqlText = "INSERT INTO audit_r8_s2 (tenant, seen_at) VALUES (?, ?)"
		gap1Start := w1End.Add(time.Second)
		mkExecReq := func(tenant, seenAt string) mysql.Request {
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 96, SequenceID: 0},
						Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
					},
					Message: &mysql.StmtExecutePacket{
						Status: 0x17, StatementID: 13, IterationCount: 1, ParameterCount: 2, NullBitmap: []byte{0}, NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: tenant},
							{Type: uint16(mysql.FieldTypeString), Value: seenAt},
						},
					},
					Meta: map[string]string{"query": sqlText},
				},
			}
		}
		mkMock := func(name, db, info string, ts time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                     "mocks",
						"database":                 db,
						models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MySQLRequests:    []mysql.Request{mkExecReq("shared", ts.Format(time.RFC3339))},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: "OK"},
							Message: &mysql.OKPacket{AffectedRows: 1, Info: info},
						},
					}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
		}

		var recs []*models.Mock
		var names []string
		for i := 0; i < 260; i++ {
			name := fmt.Sprintf("r8-s2-otherdb-%03d", i)
			recs = append(recs, mkMock(name, "otherdb", "", gap1Start.Add(time.Duration(i)*time.Millisecond)))
			names = append(names, name)
		}
		recs = append(recs, mkMock("r8-s2-shop-only", "shop", "tier-gold", gap1Start.Add(500*time.Millisecond)))
		names = append(names, "r8-s2-shop-only")

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm, _ := wireDiskMM(t, recs, names)
		liveClock := gap1Start.Add(5 * time.Minute)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
		mm.ServeExactTest("t1", nil)
		mm.ReleaseExactTest("t1", w1End)
		mm.ServeExactPool("gap1", names)

		dcShopUnkUser := &wire.DecodeContext{
			Database:           "shop",
			UsernameUnknown:    true,
			StmtIDToQuery:      map[uint32]string{13: sqlText},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{13: {StatementID: 13, NumParams: 2}},
		}
		eng := replayer.NoiseEngineForTest(false, false)
		resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(ctx, logger, mkExecReq("shared", liveClock.Add(time.Second).Format(time.RFC3339)), mm, dcShopUnkUser, eng)
		if err1 != nil || !ok1 || resp1 == nil {
			t.Fatalf("shop (UsernameUnknown=true) call 1 must serve its single data-bearing mock: ok=%v err=%v miss=%+v", ok1, err1, miss1)
		}
		resp2, ok2, _, err2 := replayer.MatchWithEngineForTest(ctx, logger, mkExecReq("shared", liveClock.Add(2*time.Second).Format(time.RFC3339)), mm, dcShopUnkUser, eng)
		if err2 != nil || ok2 || resp2 != nil {
			t.Fatalf("shop (UsernameUnknown=true) call 2 past its single data-bearing mock MUST refuse (not borrow otherdb): ok=%v resp=%v err=%v", ok2, resp2 != nil, err2)
		}
	})
}
