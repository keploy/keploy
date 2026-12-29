package replayer_test

import (
	"context"
	"crypto/md5"
	"fmt"
	"math/rand"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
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
	"go.uber.org/zap"
)

const barePIIStampValue = "v1:pii"

func spDeterministicUUID(seed int) string {
	h := fmt.Sprintf("%x", md5.Sum([]byte(fmt.Sprintf("mysql-sp-%d", seed))))
	return fmt.Sprintf("%s-%s-4%s-a%s-%s", h[:8], h[8:12], h[13:16], h[17:20], h[20:32])
}

func spTestWindows(t0 time.Time) ([]models.TestWindow, []time.Time) {
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{
		t0.Add(20 * time.Second),
		t0.Add(50 * time.Second),
		t0.Add(80 * time.Second),
	}
	return windows, pauseAt
}

func spExecMock(name, prepSQL string, params []mysql.Parameter, rowCols []mysql.ColumnEntry, ts time.Time, sortOrd int64) *models.Mock {
	var resp mysql.Response
	if len(rowCols) > 0 {
		cols := make([]*mysql.ColumnDefinition41, len(rowCols))
		for i, c := range rowCols {
			cols[i] = &mysql.ColumnDefinition41{Name: c.Name, Type: byte(mysql.FieldTypeVarString)}
		}
		payload := fmt.Sprint(rowCols[0].Value)
		resp = mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: uint32(len(payload) + 16), SequenceID: 1},
					Type:   "TextResultSet",
				},
				Message: &mysql.TextResultSet{
					ColumnCount: uint64(len(rowCols)),
					Columns:     cols,
					Rows:        []*mysql.TextRow{{Values: rowCols}},
				},
			},
			Payload: payload,
		}
	} else {
		resp = mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
				Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: 0, StatusFlags: 0x0002},
			},
		}
	}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{StatementID: 1, Parameters: params},
		},
	}
	req.SetStoredQuery(prepSQL)
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"database": "shop",
				"user":     "app",
				"connID":   "c1",
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			MySQLRequests:    []mysql.Request{req},
			MySQLResponses:   []mysql.Response{resp},
		},
		TestModeInfo: models.TestModeInfo{
			ID:        int(sortOrd),
			SortOrder: sortOrd,
			Lifetime:  models.LifetimeSession,
		},
	}
}

func spQueryMock(name, querySQL string, rowCols []mysql.ColumnEntry, ts time.Time, sortOrd int64) *models.Mock {
	cols := make([]*mysql.ColumnDefinition41, len(rowCols))
	for i, c := range rowCols {
		cols[i] = &mysql.ColumnDefinition41{Name: c.Name, Type: byte(mysql.FieldTypeVarString)}
	}
	payload := fmt.Sprint(rowCols[0].Value)
	resp := mysql.Response{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{
				Header: &mysql.Header{PayloadLength: uint32(len(payload) + 16), SequenceID: 1},
				Type:   "TextResultSet",
			},
			Message: &mysql.TextResultSet{
				ColumnCount: uint64(len(rowCols)),
				Columns:     cols,
				Rows:        []*mysql.TextRow{{Values: rowCols}},
			},
		},
		Payload: payload,
	}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: querySQL},
		},
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"database": "shop",
				"user":     "app",
				"connID":   "c1",
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			MySQLRequests:    []mysql.Request{req},
			MySQLResponses:   []mysql.Response{resp},
		},
		TestModeInfo: models.TestModeInfo{
			ID:        int(sortOrd),
			SortOrder: sortOrd,
			Lifetime:  models.LifetimeSession,
		},
	}
}

func spExecLive(prepSQL string, params []mysql.Parameter) (mysql.Request, *wire.DecodeContext) {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{StatementID: 1, Parameters: params},
		},
	}
	req.SetStoredQuery(prepSQL)
	dc := &wire.DecodeContext{
		Database: "shop",
		Username: "app",
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
			1: {StatementID: 1, NumParams: uint16(len(params))},
		},
		StmtIDToQuery: map[uint32]string{
			1: prepSQL,
		},
		NextStmtID: 1,
	}
	return req, dc
}

func spQueryLive(querySQL string) (mysql.Request, *wire.DecodeContext) {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: querySQL},
		},
	}
	dc := &wire.DecodeContext{
		Database: "shop",
		Username: "app",
	}
	return req, dc
}

func spRowCol0(resp *mysql.Response) string {
	if resp == nil {
		return ""
	}
	if trs, ok := resp.Message.(*mysql.TextResultSet); ok && trs != nil && len(trs.Rows) > 0 && len(trs.Rows[0].Values) > 0 {
		return fmt.Sprint(trs.Rows[0].Values[0].Value)
	}
	return resp.Payload
}

func setupStampParityEnv(
	t *testing.T,
	allMocks []*models.Mock,
	windows []models.TestWindow,
	t0, liveNow time.Time,
	openTest bool,
	budgetBytes int64,
) (
	mm *proxy.MockManager,
	diskLoads *atomic.Int64,
	shapeIndexScans *atomic.Int64,
) {
	t.Helper()
	poolNames := make([]string, 0, len(allMocks))
	for _, m := range allMocks {
		poolNames = append(poolNames, m.Name)
	}

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), budgetBytes)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(64 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range allMocks {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	diskLoads = &atomic.Int64{}
	disk.SetOnLoad(func(*models.Mock) {
		diskLoads.Add(1)
	})
	shapeIndexScans = &atomic.Int64{}
	countedRangeKeys := func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, k := range keys {
			if strings.HasPrefix(k, "my:s:") || strings.HasPrefix(k, "my:c:") {
				shapeIndexScans.Add(1)
				break
			}
		}
		return disk.RangeKeys(kind, keys, visit)
	}

	pw, err := proxy.NewExactPoolWindow(disk, budgetBytes, poolNames, false, t0, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm = proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows(windows)
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordingSource(countedRangeKeys)
	mm.SetAppStartRecordingSource(countedRangeKeys)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(4*time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	for _, tc := range windows[:3] {
		mm.ServeExactTest(tc.TestCase, nil)
		mm.ReleaseExactTest(tc.TestCase, tc.End)
	}
	if openTest {
		mm.ServeExactWorker(poolNames)
		mm.ServeExactTest(windows[3].TestCase, nil)
	} else {
		mm.ServeExactPool("gap3", poolNames)
	}
	return mm, diskLoads, shapeIndexScans
}

// TestMySQL_BareKeployPIIStamp_QuickPathsStayOn verifies that a bare
// Spec.Metadata["keployPII"] stamp (empty Noise, empty ReqBodyNoise, empty
// keployPIIFields) does NOT disable MySQL ShapeBucketIndex, BodyKeyIndex, or
// writeUUIDRepeatBuilder, while genuinely request-masked mocks (Noise or
// keployPIIFields) remain Undecided / Marked.
func TestMySQL_BareKeployPIIStamp_QuickPathsStayOn(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	windows, pauseAt := spTestWindows(t0)

	// 1. shape_bucket_300_bare_pii
	t.Run("shape_bucket_300_bare_pii", func(t *testing.T) {
		const prepSQL = "SELECT val FROM sp_orders WHERE cust = ? AND reqid = ?"
		const nRecs = 300
		const nCust = 10

		buildRecs := func(bareStamp bool) []*models.Mock {
			out := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				cust := fmt.Sprintf("cust-%02d", i%nCust)
				reqID := spDeterministicUUID(200000 + i)
				ts := pauseAt[i%len(pauseAt)].Add(time.Duration(i) * time.Millisecond)
				m := spExecMock(
					fmt.Sprintf("sb-%03d", i),
					prepSQL,
					[]mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: cust},
						{Type: uint16(mysql.FieldTypeVarString), Value: reqID},
					},
					[]mysql.ColumnEntry{{Name: "val", Value: fmt.Sprintf("row-%s", cust)}},
					ts,
					int64(i+1),
				)
				if bareStamp {
					m.Spec.Metadata[mocknoise.PIIMetadataKey] = barePIIStampValue
				}
				out = append(out, m)
			}
			return out
		}

		type outcome struct {
			recOK   bool
			recVal  string
			unrecOK bool
		}
		runMode := func(t *testing.T, openTest, bareStamp bool) outcome {
			t.Helper()
			recs := buildRecs(bareStamp)
			mm, diskLoads, shapeIndexScans := setupStampParityEnv(t, recs, windows, t0, liveNow, openTest, 1)

			primeReq, primeDC := spExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-prime-unrec"},
				{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(990000)},
			})
			unrecReq, unrecDC := spExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-999"},
				{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(999999)},
			})
			recReq, recDC := spExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: "cust-00"},
				{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(200000)},
			})

			qBefore := replayer.MySQLShapeBucketQueryCallsForTest()
			slowBefore := replayer.MySQLShapeBucketSlowPathCallsForTest()

			loadsBeforePrime := diskLoads.Load()
			if resp, ok, _, err := replayer.MatchForTest(ctx, logger, primeReq, mm, primeDC); err != nil || ok {
				t.Fatalf("open=%v bareStamp=%v prime unrecorded want refused, got ok=%v row=%q err=%v",
					openTest, bareStamp, ok, spRowCol0(resp), err)
			}
			loadsPrime := diskLoads.Load() - loadsBeforePrime

			loadsBeforeUnrec := diskLoads.Load()
			_, okUnrec, _, errUnrec := replayer.MatchForTest(ctx, logger, unrecReq, mm, unrecDC)
			readsUnrec := diskLoads.Load() - loadsBeforeUnrec
			if errUnrec != nil {
				t.Fatalf("open=%v bareStamp=%v unrecorded err: %v", openTest, bareStamp, errUnrec)
			}

			loadsBeforeRec := diskLoads.Load()
			respRec, okRec, missRec, errRec := replayer.MatchForTest(ctx, logger, recReq, mm, recDC)
			readsRec := diskLoads.Load() - loadsBeforeRec
			if errRec != nil {
				t.Fatalf("open=%v bareStamp=%v recorded err: %v", openTest, bareStamp, errRec)
			}

			qDelta := replayer.MySQLShapeBucketQueryCallsForTest() - qBefore
			slowDelta := replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore
			scans := shapeIndexScans.Load()
			if scans > 1 {
				t.Fatalf("open=%v bareStamp=%v: shapeIndexScans=%d, want <= 1", openTest, bareStamp, scans)
			}
			if qDelta == 0 {
				t.Fatalf("open=%v bareStamp=%v: ShapeBucketQueryCalls delta=0, want > 0 (miss=%s)", openTest, bareStamp, missRec)
			}
			if slowDelta != 0 {
				t.Fatalf("open=%v bareStamp=%v: ShapeBucketSlowPathCalls delta=%d, want 0", openTest, bareStamp, slowDelta)
			}
			if loadsPrime > nRecs {
				t.Fatalf("open=%v bareStamp=%v: prime unrecorded customer loaded %d recordings (want <= %d build-only with 0 undecided hydrations)",
					openTest, bareStamp, loadsPrime, nRecs)
			}
			if readsUnrec != 0 {
				t.Fatalf("open=%v bareStamp=%v: unrecorded customer read %d recordings from disk after index build, want 0",
					openTest, bareStamp, readsUnrec)
			}
			if readsRec > 64 {
				t.Fatalf("open=%v bareStamp=%v: recorded customer read %d recordings from disk, want <= 64",
					openTest, bareStamp, readsRec)
			}
			return outcome{
				recOK:   okRec,
				recVal:  spRowCol0(respRec),
				unrecOK: okUnrec,
			}
		}

		for _, openTest := range []bool{false, true} {
			mode := "between"
			if openTest {
				mode = "open"
			}
			t.Run(mode, func(t *testing.T) {
				clean := runMode(t, openTest, false)
				if !clean.recOK || clean.recVal != "row-cust-00" {
					t.Fatalf("%s unstamped baseline: recorded customer want ok=true val=row-cust-00, got %+v", mode, clean)
				}
				if clean.unrecOK {
					t.Fatalf("%s unstamped baseline: unrecorded customer must be refused, got %+v", mode, clean)
				}
				stamped := runMode(t, openTest, true)
				if stamped != clean {
					t.Fatalf("%s bare-stamp vs unstamped mismatch: stamped=%+v clean=%+v", mode, stamped, clean)
				}
			})
		}
	})

	// 2. body_key_300_bare_pii
	t.Run("body_key_300_bare_pii", func(t *testing.T) {
		const prepSQL = "SELECT value FROM sp_json_reads WHERE JSON_CONTAINS(?, tag) LIMIT 1"
		const nRecs = 300
		const recDay = "2026-12-28"
		const liveDay = "2026-12-29"

		buildRecs := func(bareStamp bool) []*models.Mock {
			out := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				body := fmt.Sprintf(
					`{"request_id":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					spDeterministicUUID(300000+i), recDay,
				)
				ts := pauseAt[i%len(pauseAt)].Add(time.Duration(i) * time.Millisecond)
				m := spExecMock(
					fmt.Sprintf("bk-%03d", i),
					prepSQL,
					[]mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: body}},
					[]mysql.ColumnEntry{{Name: "value", Value: "own-open"}},
					ts,
					int64(i+1),
				)
				if bareStamp {
					m.Spec.Metadata[mocknoise.PIIMetadataKey] = barePIIStampValue
				}
				out = append(out, m)
			}
			return out
		}

		type outcome struct {
			recOK   bool
			recVal  string
			unrecOK bool
		}
		runMode := func(t *testing.T, openTest, bareStamp bool) outcome {
			t.Helper()
			recs := buildRecs(bareStamp)
			mm, diskLoads, shapeIndexScans := setupStampParityEnv(t, recs, windows, t0, liveNow, openTest, 1)

			primeBody := fmt.Sprintf(
				`{"request_id":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
				spDeterministicUUID(910000), liveDay,
			)
			recBody := fmt.Sprintf(
				`{"request_id":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
				spDeterministicUUID(910001), liveDay,
			)
			unrecBody := fmt.Sprintf(
				`{"request_id":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"closed"}]}`,
				spDeterministicUUID(920000), liveDay,
			)
			primeReq, primeDC := spExecLive(prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: primeBody}})
			recReq, recDC := spExecLive(prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: recBody}})
			unrecReq, unrecDC := spExecLive(prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: unrecBody}})

			b0, h0, _, fb0, _ := replayer.MySQLBodyKeyStatsForTest()
			if resp, ok, miss, err := replayer.MatchForTest(ctx, logger, primeReq, mm, primeDC); err != nil || !ok || spRowCol0(resp) != "own-open" {
				t.Fatalf("open=%v bareStamp=%v prime JSON call failed: ok=%v row=%q err=%v miss=%s",
					openTest, bareStamp, ok, spRowCol0(resp), err, miss)
			}

			loadsBeforeRec := diskLoads.Load()
			respRec, okRec, _, errRec := replayer.MatchForTest(ctx, logger, recReq, mm, recDC)
			readsRec := diskLoads.Load() - loadsBeforeRec
			if errRec != nil {
				t.Fatalf("open=%v bareStamp=%v recorded JSON err: %v", openTest, bareStamp, errRec)
			}

			loadsBeforeUnrec := diskLoads.Load()
			_, okUnrec, _, errUnrec := replayer.MatchForTest(ctx, logger, unrecReq, mm, unrecDC)
			readsUnrec := diskLoads.Load() - loadsBeforeUnrec
			if errUnrec != nil {
				t.Fatalf("open=%v bareStamp=%v unrecorded JSON err: %v", openTest, bareStamp, errUnrec)
			}

			b1, h1, _, fb1, _ := replayer.MySQLBodyKeyStatsForTest()
			if b1-b0 != 1 {
				t.Fatalf("open=%v bareStamp=%v: BodyKey builds delta=%d, want 1", openTest, bareStamp, b1-b0)
			}
			if h1-h0 <= 0 {
				t.Fatalf("open=%v bareStamp=%v: BodyKey KeyHits delta=%d, want > 0", openTest, bareStamp, h1-h0)
			}
			if fb1-fb0 != 0 {
				t.Fatalf("open=%v bareStamp=%v: BodyKey FallbackCalls delta=%d, want 0", openTest, bareStamp, fb1-fb0)
			}
			if scans := shapeIndexScans.Load(); scans > 1 {
				t.Fatalf("open=%v bareStamp=%v: shapeIndexScans=%d, want <= 1", openTest, bareStamp, scans)
			}
			if readsRec > 64 {
				t.Fatalf("open=%v bareStamp=%v: recorded JSON read %d recordings from disk after prime, want <= 64", openTest, bareStamp, readsRec)
			}
			if readsUnrec > 64 {
				t.Fatalf("open=%v bareStamp=%v: unrecorded JSON read %d recordings from disk after prime, want <= 64", openTest, bareStamp, readsUnrec)
			}
			return outcome{
				recOK:   okRec,
				recVal:  spRowCol0(respRec),
				unrecOK: okUnrec,
			}
		}

		for _, openTest := range []bool{false, true} {
			mode := "between"
			if openTest {
				mode = "open"
			}
			t.Run(mode, func(t *testing.T) {
				clean := runMode(t, openTest, false)
				if !clean.recOK || clean.recVal != "own-open" {
					t.Fatalf("%s unstamped baseline: recorded JSON want ok=true val=own-open, got %+v", mode, clean)
				}
				if clean.unrecOK {
					t.Fatalf("%s unstamped baseline: unrecorded JSON filter must be refused, got %+v", mode, clean)
				}
				stamped := runMode(t, openTest, true)
				if stamped != clean {
					t.Fatalf("%s bare-stamp vs unstamped mismatch: stamped=%+v clean=%+v", mode, stamped, clean)
				}
			})
		}
	})

	// 3. write_uuid_repeat_300_bare_pii
	t.Run("write_uuid_repeat_300_bare_pii", func(t *testing.T) {
		const prepSQL = "INSERT INTO sp_orders_log(cust, reqid) VALUES (?, ?)"
		const nRecs = 300
		recCust := spDeterministicUUID(400001)

		buildRecs := func(bareStamp bool) []*models.Mock {
			out := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				ts := pauseAt[i%len(pauseAt)].Add(time.Duration(i) * time.Millisecond)
				custVal := recCust
				if i >= nRecs-5 {
					custVal = spDeterministicUUID(400100 + i)
				}
				m := spExecMock(
					fmt.Sprintf("wr-%03d", i),
					prepSQL,
					[]mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: custVal},
						{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(500000 + i)},
					},
					nil,
					ts,
					int64(i+1),
				)
				if bareStamp {
					m.Spec.Metadata[mocknoise.PIIMetadataKey] = barePIIStampValue
				}
				out = append(out, m)
			}
			return out
		}

		type outcome struct {
			newCustOK bool
			recCustOK bool
		}
		runMode := func(t *testing.T, openTest, bareStamp bool) outcome {
			t.Helper()
			recs := buildRecs(bareStamp)
			mm, _, _ := setupStampParityEnv(t, recs, windows, t0, liveNow, openTest, 64<<20)

			newCustReq, newCustDC := spExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(980001)},
				{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(980002)},
			})
			recCustReq, recCustDC := spExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: recCust},
				{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(990001)},
			})

			respNew, okNew, _, errNew := replayer.MatchForTest(ctx, logger, newCustReq, mm, newCustDC)
			if errNew != nil {
				t.Fatalf("open=%v bareStamp=%v brand-new cust write err: %v", openTest, bareStamp, errNew)
			}
			respRec, okRec, missRec, errRec := replayer.MatchForTest(ctx, logger, recCustReq, mm, recCustDC)
			if errRec != nil {
				t.Fatalf("open=%v bareStamp=%v recorded cust write err: %v", openTest, bareStamp, errRec)
			}
			if !okRec || respRec == nil {
				t.Fatalf("open=%v bareStamp=%v: recorded cust + new reqid must be confirmed, got ok=%v miss=%s",
					openTest, bareStamp, okRec, missRec)
			}
			return outcome{
				newCustOK: okNew && respNew != nil,
				recCustOK: okRec && respRec != nil,
			}
		}

		for _, openTest := range []bool{false, true} {
			mode := "between"
			if openTest {
				mode = "open"
			}
			t.Run(mode, func(t *testing.T) {
				clean := runMode(t, openTest, false)
				if clean.newCustOK {
					t.Fatalf("%s unstamped baseline: brand-new cust UUID write must be refused", mode)
				}
				if !clean.recCustOK {
					t.Fatalf("%s unstamped baseline: recorded cust + new reqid write must be confirmed", mode)
				}
				stamped := runMode(t, openTest, true)
				if stamped.newCustOK {
					t.Fatalf("%s bare-stamp: brand-new cust UUID write was CONFIRMED, want refused", mode)
				}
				if stamped != clean {
					t.Fatalf("%s bare-stamp vs unstamped mismatch: stamped=%+v clean=%+v", mode, stamped, clean)
				}
			})
		}
	})

	// 4. real_masked_fields_still_undecided (negative control: genuinely
	// request-masked recordings remain Undecided / Marked).
	t.Run("real_masked_fields_still_undecided", func(t *testing.T) {
		const jsonSQL = "SELECT val FROM sp_neg_json WHERE JSON_CONTAINS(payload, ?) LIMIT 1"
		const writeSQL = "INSERT INTO sp_neg_write(customer_id, note) VALUES (?, ?)"
		const fakeEmail = "redacted@example.invalid"

		cases := []struct {
			name         string
			apply        func(m *models.Mock)
			checkWriteOk bool
		}{
			{
				name: "request_noise_pattern",
				apply: func(m *models.Mock) {
					m.Noise = []string{"^redacted@example\\.invalid$"}
				},
				checkWriteOk: true,
			},
			{
				name: "keployPII_with_request_keployPIIFields",
				apply: func(m *models.Mock) {
					m.Spec.Metadata[mocknoise.PIIMetadataKey] = barePIIStampValue
					m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
				},
			},
			{
				name: "keployPIIFields_without_stamp",
				apply: func(m *models.Mock) {
					m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: body.email"
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				recs := make([]*models.Mock, 0, 300)
				for i := 0; i < 300; i++ {
					body := fmt.Sprintf(
						`{"request_id":"%s","email":"%s","filters":[{"field":"status","op":"eq","value":"open"}]}`,
						spDeterministicUUID(600000+i), fakeEmail,
					)
					m := spExecMock(
						fmt.Sprintf("neg-bk-%03d", i),
						jsonSQL,
						[]mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: body}},
						[]mysql.ColumnEntry{{Name: "val", Value: "neg-row"}},
						pauseAt[i%len(pauseAt)].Add(time.Duration(i)*time.Millisecond),
						int64(i+1),
					)
					tc.apply(m)
					recs = append(recs, m)
				}
				mm, diskLoads, _ := setupStampParityEnv(t, recs, windows, t0, liveNow, false, 1)

				liveBody := fmt.Sprintf(
					`{"request_id":"%s","email":"%s","filters":[{"field":"status","op":"eq","value":"open"}]}`,
					spDeterministicUUID(950000), fakeEmail,
				)
				liveReq, liveDC := spExecLive(jsonSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: liveBody}})
				b0, h0, _, _, _ := replayer.MySQLBodyKeyStatsForTest()
				loadsBefore := diskLoads.Load()
				_, _, _, err := replayer.MatchForTest(ctx, logger, liveReq, mm, liveDC)
				if err != nil {
					t.Fatalf("%s JSON match err: %v", tc.name, err)
				}
				loadsCall1 := diskLoads.Load() - loadsBefore
				b1, h1, _, _, _ := replayer.MySQLBodyKeyStatsForTest()
				if b1-b0 != 1 {
					t.Fatalf("%s: expected BodyKey build=1, got %d", tc.name, b1-b0)
				}
				if h1-h0 != 0 {
					t.Fatalf("%s: real request-masked mocks must stay Marked=true (want KeyHits==0, got hits=%d)",
						tc.name, h1-h0)
				}
				if loadsCall1 <= 300 {
					t.Fatalf("%s: real request-masked mocks must stay Undecided=true (got %d total disk loads on call 1, want > 300)",
						tc.name, loadsCall1)
				}

				if tc.checkWriteOk {
					cust1 := spDeterministicUUID(650001)
					cust2 := spDeterministicUUID(650002)
					wMocks := make([]*models.Mock, 0, 21)
					for i := 0; i < 20; i++ {
						wMocks = append(wMocks, spExecMock(
							fmt.Sprintf("neg-w-%02d", i),
							writeSQL,
							[]mysql.Parameter{
								{Type: uint16(mysql.FieldTypeVarString), Value: cust1},
								{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf("plain-%02d", i)},
							},
							nil,
							pauseAt[0].Add(time.Duration(i)*time.Millisecond),
							int64(i+1),
						))
					}
					mPeer := spExecMock(
						"neg-w-cust2",
						writeSQL,
						[]mysql.Parameter{
							{Type: uint16(mysql.FieldTypeVarString), Value: cust2},
							{Type: uint16(mysql.FieldTypeVarString), Value: fakeEmail},
						},
						nil,
						pauseAt[0].Add(25*time.Millisecond),
						21,
					)
					tc.apply(mPeer)
					wMocks = append(wMocks, mPeer)

					wMM, _, _ := setupStampParityEnv(t, wMocks, windows, t0, liveNow, false, 64<<20)
					wReq, wDC := spExecLive(writeSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: cust2},
						{Type: uint16(mysql.FieldTypeVarString), Value: "alice@real-customer.org"},
					})
					resp, ok, miss, err := replayer.MatchForTest(ctx, logger, wReq, wMM, wDC)
					if err != nil || !ok || resp == nil {
						t.Fatalf("%s: masked write peer cust2 must be answered, got ok=%v err=%v miss=%s", tc.name, ok, err, miss)
					}
				}
			})
		}
	})
}

// TestMySQL_StampParity_RandomCalls verifies parity of verdicts and served
// recordings across seeded random calls (COM_STMT_EXECUTE reads/writes,
// COM_QUERY reads, JSON reads, heartbeats, recorded & never-recorded
// customers, moved dates, new pod/host names, app-made keys, and shapes
// recorded once) over a >256 off-heap pool under all metadata/masking modes:
//
//	(i)   unstamped clean recordings,
//	(ii)  bare keployPII stamp only,
//	(iii) answer-only masked (keployPII+keployPIIFields+keployPIINoise,
//	      keployRedaction answer-only, and secret-redactor response-only Noise),
//	(iv)  real masked request values (masked email on reads + masked bcrypt
//	      password_hash on writes),
//
// across BOTH between-tests and open-test states AND BOTH 1 caller and 200
// concurrent callers (off-heap budgetBytes=1).
func TestMySQL_StampParity_RandomCalls(t *testing.T) {
	t.Cleanup(func() {
		runtime.GC()
		debug.FreeOSMemory()
	})
	withoutViewVerify(t)
	ctx := context.Background()
	logger := zap.NewNop()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	windows, pauseAt := spTestWindows(t0)

	const (
		sqlReadPlain  = "SELECT rec, email FROM sp_p_orders WHERE cust = ? AND reqid = ? AND email = ?"
		sqlReadJSON   = "SELECT rec, email FROM sp_p_json_reads WHERE JSON_CONTAINS(?, tag) LIMIT 1"
		sqlReadOnce   = "SELECT rec, email FROM sp_p_once_read WHERE cust = ? AND made < ?"
		sqlWriteRep   = "INSERT INTO sp_p_write_rep(customer_id, order_id, made, password_hash) VALUES (?, ?, ?, ?)"
		sqlWriteAppID = "INSERT INTO sp_p_write_appid(event_id, made, password_hash) VALUES (?, ?, ?)"
		sqlWritePod   = "UPDATE sp_p_heartbeats SET pod_name = ?, updated_at = ? WHERE service = ?"
		sqlWriteOnce  = "INSERT INTO sp_p_once_write(id, made) VALUES (?, ?)"

		recDay          = "2026-12-28"
		liveDay         = "2026-12-29"
		cleanEmail      = "alice@example.com"
		maskedEmail     = "redacted@example.invalid"
		cleanHash       = "$2b$10$PLAINBCRYPTHASHVALUE0000000000000000000000000000000000"
		maskedHash      = "$2b$10$REDACTEDBCRYPTHASHVALUE000000000000000000000000000000"
		maskedRespToken = "Bearer REDACTED_SECRET_TOKEN_0001"
		// 6 customers x 50 recs = 300: 50 > 32 (GiantBucket -> BodyKeyIndex) and
		// 50 <= 64 (small-bucket inline cap, 0 non-uniform fallback).
		nCust = 6
	)

	recWriteCust := spDeterministicUUID(610001)
	onceReadCust := spDeterministicUUID(610002)

	type stampMode int
	const (
		modeUnstamped stampMode = iota
		modeBareStamp
		modeAnswerOnlyMask
		modeRedactionAnswerOnly
		modeSecretNoiseNonRequest
		modeRealRequestMask
		modeCount
	)
	modeNames := [modeCount]string{
		"unstamped",
		"bare_pii_stamp",
		"answer_only_pii",
		"answer_only_redaction",
		"secret_noise_non_request",
		"real_request_masked",
	}

	buildPool := func(t *testing.T, sm stampMode) []*models.Mock {
		t.Helper()
		var mocks []*models.Mock
		seq := int64(1)
		applyMode := func(m *models.Mock, isRead, reqMasked bool) {
			switch sm {
			case modeUnstamped:
			case modeBareStamp:
				m.Spec.Metadata[mocknoise.PIIMetadataKey] = barePIIStampValue
			case modeAnswerOnlyMask:
				m.Spec.Metadata[mocknoise.PIIMetadataKey] = barePIIStampValue
				if isRead {
					m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: mysql.email"
					m.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
					m.Noise = []string{`^redacted@example\.invalid$`}
				}
			case modeRedactionAnswerOnly:
				if isRead {
					m.Spec.Metadata[mocknoise.RedactionMetadataKey] = "v1"
					m.Noise = []string{`^redacted@example\.invalid$`}
				}
			case modeSecretNoiseNonRequest:
				if isRead {
					m.Noise = []string{`^Bearer REDACTED_SECRET_TOKEN_0001$`}
				}
			case modeRealRequestMask:
				m.Spec.Metadata[mocknoise.PIIMetadataKey] = barePIIStampValue
				if reqMasked && isRead {
					m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: mysql.email"
					m.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
					m.Noise = []string{`^redacted@example\.invalid$`}
				} else if reqMasked && !isRead {
					m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "password: mysql.password"
					m.Spec.Metadata[mocknoise.PIINoiseMetadataKey] = "1"
					m.Noise = []string{`^\$2b\$10\$REDACTEDBCRYPTHASHVALUE000000000000000000000000000000$`}
				}
			}
			wantReqMask := sm == modeRealRequestMask && reqMasked
			if got := mocknoise.HasMaskedRequestValues(m); got != wantReqMask {
				t.Fatalf("mode=%s mock=%s: HasMaskedRequestValues=%v, want %v", modeNames[sm], m.Name, got, wantReqMask)
			}
		}

		respEmailVal := cleanEmail
		switch sm {
		case modeAnswerOnlyMask, modeRedactionAnswerOnly:
			respEmailVal = maskedEmail
		case modeSecretNoiseNonRequest:
			respEmailVal = maskedRespToken
		}
		reqEmailVal := cleanEmail
		reqHashVal := cleanHash
		if sm == modeRealRequestMask {
			reqEmailVal = maskedEmail
			reqHashVal = maskedHash
		}

		// 300 plain COM_STMT_EXECUTE reads (6 repeating customers x 50)
		for i := 0; i < 300; i++ {
			ci := i % nCust
			name := fmt.Sprintf("sp-plain-c%d-%03d", ci, i)
			ts := pauseAt[i%len(pauseAt)].Add(time.Duration(seq) * time.Millisecond)
			m := spExecMock(
				name, sqlReadPlain,
				[]mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf("cust-%02d", ci)},
					{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(710000 + i)},
					{Type: uint16(mysql.FieldTypeVarString), Value: reqEmailVal},
				},
				[]mysql.ColumnEntry{
					{Name: "rec", Value: name},
					{Name: "email", Value: respEmailVal},
				},
				ts, seq,
			)
			applyMode(m, true, true)
			mocks = append(mocks, m)
			seq++
		}

		// 300 plain COM_QUERY reads (6 repeating customers x 50)
		for i := 0; i < 300; i++ {
			ci := i % nCust
			name := fmt.Sprintf("sp-qplain-c%d-%03d", ci, i)
			ts := pauseAt[i%len(pauseAt)].Add(time.Duration(seq) * time.Millisecond)
			qSQL := fmt.Sprintf("SELECT rec, email FROM sp_q_orders WHERE cust = 'cust-%02d' AND reqid = '%s' AND email = '%s'",
				ci, spDeterministicUUID(715000+i), reqEmailVal)
			m := spQueryMock(
				name, qSQL,
				[]mysql.ColumnEntry{
					{Name: "rec", Value: name},
					{Name: "email", Value: respEmailVal},
				},
				ts, seq,
			)
			applyMode(m, true, true)
			mocks = append(mocks, m)
			seq++
		}

		// 300 compound JSON BodyKey reads (6 repeating customers x 50)
		for i := 0; i < 300; i++ {
			ci := i % nCust
			name := fmt.Sprintf("sp-json-c%d-%03d", ci, i)
			ts := pauseAt[i%len(pauseAt)].Add(time.Duration(seq) * time.Millisecond)
			body := fmt.Sprintf(
				`{"request_id":"%s","customer":"%s","email":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"tenant","op":"eq","value":"t-%02d"}]}`,
				spDeterministicUUID(720000+i), spDeterministicUUID(700000+ci), reqEmailVal, recDay, ci,
			)
			m := spExecMock(
				name, sqlReadJSON,
				[]mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: body},
				},
				[]mysql.ColumnEntry{
					{Name: "rec", Value: fmt.Sprintf("sp-json-c%d", ci)},
					{Name: "email", Value: respEmailVal},
				},
				ts, seq,
			)
			applyMode(m, true, true)
			mocks = append(mocks, m)
			seq++
		}

		// Shape recorded ONCE (read)
		{
			name := "sp-read-once"
			m := spExecMock(
				name, sqlReadOnce,
				[]mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: onceReadCust},
					{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
				},
				[]mysql.ColumnEntry{
					{Name: "rec", Value: name},
					{Name: "email", Value: respEmailVal},
				},
				pauseAt[0].Add(time.Duration(seq)*time.Millisecond), seq,
			)
			applyMode(m, true, false)
			mocks = append(mocks, m)
			seq++
		}

		// 300 bare-OK repeating-customer writes (writeUUIDRepeat > 256:
		// main customer repeated alongside singleton other customers, matching onew-).
		for i := 0; i < 300; i++ {
			name := fmt.Sprintf("sp-wrep-%03d", i)
			ts := pauseAt[i%len(pauseAt)].Add(time.Duration(seq) * time.Millisecond)
			custVal := recWriteCust
			if i >= 295 {
				custVal = spDeterministicUUID(610100 + i)
			}
			m := spExecMock(
				name, sqlWriteRep,
				[]mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: custVal},
					{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(740000 + i)},
					{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
					{Type: uint16(mysql.FieldTypeVarString), Value: reqHashVal},
				},
				nil, ts, seq,
			)
			applyMode(m, false, true)
			mocks = append(mocks, m)
			seq++
		}

		// 40 app-made distinct-UUID writes
		for i := 0; i < 40; i++ {
			name := fmt.Sprintf("sp-wapp-%02d", i)
			ts := pauseAt[i%len(pauseAt)].Add(time.Duration(seq) * time.Millisecond)
			m := spExecMock(
				name, sqlWriteAppID,
				[]mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(750000 + i)},
					{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
					{Type: uint16(mysql.FieldTypeVarString), Value: reqHashVal},
				},
				nil, ts, seq,
			)
			applyMode(m, false, true)
			mocks = append(mocks, m)
			seq++
		}

		// 4 heartbeat writes with distinct pod/host names
		for i := 0; i < 4; i++ {
			name := fmt.Sprintf("sp-pod-%d", i)
			ts := pauseAt[i%len(pauseAt)].Add(time.Duration(seq) * time.Millisecond)
			m := spExecMock(
				name, sqlWritePod,
				[]mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf("api-pod-rec-%d", i)},
					{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-28 12:00:00"},
					{Type: uint16(mysql.FieldTypeVarString), Value: "checkout"},
				},
				nil, ts, seq,
			)
			applyMode(m, false, false)
			mocks = append(mocks, m)
			seq++
		}

		// Shape recorded ONCE (write)
		{
			name := "sp-write-once"
			m := spExecMock(
				name, sqlWriteOnce,
				[]mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(760001)},
					{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
				},
				nil, pauseAt[0].Add(time.Duration(seq)*time.Millisecond), seq,
			)
			applyMode(m, false, false)
			mocks = append(mocks, m)
		}
		return mocks
	}

	type callSpec struct {
		desc       string
		isQuery    bool
		sql        string
		params     []mysql.Parameter
		isRead     bool
		isUnrec    bool
		wantPrefix string
	}

	makeCalls := func(seed int64, count int, concurrent bool) []callSpec {
		rng := rand.New(rand.NewSource(seed))
		calls := make([]callSpec, 0, count)
		emittedReadOnce := false
		emittedWriteOnce := false
		for step := 0; step < count; step++ {
			kind := rng.Intn(11)
			// Shapes recorded ONCE are single-use; deduplicate in concurrent
			// bursts so parity across modes is 100% deterministic.
			if concurrent && kind == 4 && emittedReadOnce {
				kind = 0
			}
			if concurrent && kind == 8 && step%2 != 0 && emittedWriteOnce {
				kind = 0
			}
			switch kind {
			case 0: // Plain COM_STMT_EXECUTE read: recorded customer
				ci := rng.Intn(nCust)
				recIdx := ci + nCust*(rng.Intn(10))
				calls = append(calls, callSpec{
					desc: fmt.Sprintf("step%d_plain_read_rec_c%d", step, ci),
					sql:  sqlReadPlain,
					params: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf("cust-%02d", ci)},
						{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(710000 + recIdx)},
						{Type: uint16(mysql.FieldTypeVarString), Value: cleanEmail},
					},
					isRead:     true,
					wantPrefix: fmt.Sprintf("sp-plain-c%d-", ci),
				})
			case 1: // Plain COM_STMT_EXECUTE read: never-recorded customer -> refused
				calls = append(calls, callSpec{
					desc: fmt.Sprintf("step%d_plain_read_unrec", step),
					sql:  sqlReadPlain,
					params: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf("cust-never-%03d", step)},
						{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(810000 + step)},
						{Type: uint16(mysql.FieldTypeVarString), Value: cleanEmail},
					},
					isRead:  true,
					isUnrec: true,
				})
			case 2: // JSON read: recorded tenant with fresh request_id + moved date
				ci := rng.Intn(nCust)
				body := fmt.Sprintf(
					`{"request_id":"%s","customer":"%s","email":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"tenant","op":"eq","value":"t-%02d"}]}`,
					spDeterministicUUID(820000+step), spDeterministicUUID(700000+ci), cleanEmail, liveDay, ci,
				)
				calls = append(calls, callSpec{
					desc: fmt.Sprintf("step%d_json_read_rec_c%d", step, ci),
					sql:  sqlReadJSON,
					params: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: body},
					},
					isRead:     true,
					wantPrefix: fmt.Sprintf("sp-json-c%d", ci),
				})
			case 3: // JSON read: never-recorded tenant -> refused
				body := fmt.Sprintf(
					`{"request_id":"%s","customer":"%s","email":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"tenant","op":"eq","value":"t-never-%03d"}]}`,
					spDeterministicUUID(840000+step), spDeterministicUUID(845000+step), cleanEmail, liveDay, step,
				)
				calls = append(calls, callSpec{
					desc: fmt.Sprintf("step%d_json_read_unrec", step),
					sql:  sqlReadJSON,
					params: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: body},
					},
					isRead:  true,
					isUnrec: true,
				})
			case 4: // Shape recorded ONCE (read with moved date)
				emittedReadOnce = true
				calls = append(calls, callSpec{
					desc: fmt.Sprintf("step%d_read_once", step),
					sql:  sqlReadOnce,
					params: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: onceReadCust},
						{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
					},
					isRead:     true,
					wantPrefix: "sp-read-once",
				})
			case 5: // Repeating-customer write: recorded customer + fresh order_id + moved date
				calls = append(calls, callSpec{
					desc: fmt.Sprintf("step%d_write_rep_rec", step),
					sql:  sqlWriteRep,
					params: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: recWriteCust},
						{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(860000 + step)},
						{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
						{Type: uint16(mysql.FieldTypeVarString), Value: cleanHash},
					},
				})
			case 6: // Repeating-customer write: never-recorded customer -> refused
				calls = append(calls, callSpec{
					desc: fmt.Sprintf("step%d_write_rep_unrec", step),
					sql:  sqlWriteRep,
					params: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(870000 + step)},
						{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(880000 + step)},
						{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
						{Type: uint16(mysql.FieldTypeVarString), Value: cleanHash},
					},
					isUnrec: true,
				})
			case 7: // App-made key write (distinct UUID + moved date)
				calls = append(calls, callSpec{
					desc: fmt.Sprintf("step%d_write_appid", step),
					sql:  sqlWriteAppID,
					params: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(890000 + step)},
						{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
						{Type: uint16(mysql.FieldTypeVarString), Value: cleanHash},
					},
				})
			case 8: // Heartbeat new pod/host name + moved date, or shape recorded ONCE write
				if step%2 == 0 {
					calls = append(calls, callSpec{
						desc: fmt.Sprintf("step%d_heartbeat_new_pod", step),
						sql:  sqlWritePod,
						params: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf("api-pod-live-%03d", step)},
							{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29 12:00:00"},
							{Type: uint16(mysql.FieldTypeVarString), Value: "checkout"},
						},
					})
				} else {
					emittedWriteOnce = true
					calls = append(calls, callSpec{
						desc: fmt.Sprintf("step%d_write_once", step),
						sql:  sqlWriteOnce,
						params: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeVarString), Value: spDeterministicUUID(900000 + step)},
							{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
						},
					})
				}
			case 9: // COM_QUERY read: recorded customer
				ci := rng.Intn(nCust)
				recIdx := ci + nCust*(rng.Intn(10))
				qSQL := fmt.Sprintf("SELECT rec, email FROM sp_q_orders WHERE cust = 'cust-%02d' AND reqid = '%s' AND email = '%s'",
					ci, spDeterministicUUID(715000+recIdx), cleanEmail)
				calls = append(calls, callSpec{
					desc:       fmt.Sprintf("step%d_query_read_rec_c%d", step, ci),
					isQuery:    true,
					sql:        qSQL,
					isRead:     true,
					wantPrefix: fmt.Sprintf("sp-qplain-c%d-", ci),
				})
			case 10: // COM_QUERY read: never-recorded customer -> refused
				qSQL := fmt.Sprintf("SELECT rec, email FROM sp_q_orders WHERE cust = 'cust-never-%03d' AND reqid = '%s' AND email = '%s'",
					step, spDeterministicUUID(815000+step), cleanEmail)
				calls = append(calls, callSpec{
					desc:    fmt.Sprintf("step%d_query_read_unrec", step),
					isQuery: true,
					sql:     qSQL,
					isRead:  true,
					isUnrec: true,
				})
			}
		}
		return calls
	}

	makeLive := func(c callSpec) (mysql.Request, *wire.DecodeContext) {
		if c.isQuery {
			return spQueryLive(c.sql)
		}
		return spExecLive(c.sql, c.params)
	}

	type callResult struct {
		ok      bool
		recName string
		miss    string
	}
	type runStats struct {
		slowDelta int64
		bkBuilds  int64
		bkHits    int64
		bkFB      int64
	}

	runSeq := func(t *testing.T, openTest bool, sm stampMode, calls []callSpec) ([]callResult, map[string]bool, runStats) {
		t.Helper()
		mocks := buildPool(t, sm)
		mm, _, _ := setupStampParityEnv(t, mocks, windows, t0, liveNow, openTest, 1)
		slowBefore := replayer.MySQLShapeBucketSlowPathCallsForTest()
		bkB0, bkH0, _, bkFB0, _ := replayer.MySQLBodyKeyStatsForTest()

		out := make([]callResult, len(calls))
		for i, cs := range calls {
			req, dc := makeLive(cs)
			resp, ok, miss, err := replayer.MatchForTest(ctx, logger, req, mm, dc)
			if err != nil {
				t.Fatalf("mode=%s open=%v %s err: %v", modeNames[sm], openTest, cs.desc, err)
			}
			recName := ""
			if ok && cs.isRead {
				recName = spRowCol0(resp)
			}
			if cs.isUnrec && ok {
				t.Errorf("mode=%s open=%v %s: never-recorded customer was ANSWERED (rec=%q), want REFUSED",
					modeNames[sm], openTest, cs.desc, recName)
			}
			if ok && cs.wantPrefix != "" && !strings.HasPrefix(recName, cs.wantPrefix) {
				t.Errorf("mode=%s open=%v %s: wrong-customer row %q (want prefix %q)",
					modeNames[sm], openTest, cs.desc, recName, cs.wantPrefix)
			}
			out[i] = callResult{ok: ok, recName: recName, miss: miss}
		}
		spent := make(map[string]bool, len(mocks))
		for _, m := range mocks {
			spent[m.Name] = mm.MockSpent(m.Name)
		}
		bkB1, bkH1, _, bkFB1, _ := replayer.MySQLBodyKeyStatsForTest()
		return out, spent, runStats{
			slowDelta: replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore,
			bkBuilds:  bkB1 - bkB0,
			bkHits:    bkH1 - bkH0,
			bkFB:      bkFB1 - bkFB0,
		}
	}

	runConcurrent200 := func(t *testing.T, openTest bool, sm stampMode, calls []callSpec) ([]callResult, runStats) {
		t.Helper()
		mocks := buildPool(t, sm)
		// Off-heap budgetBytes=1 exercises full disk-backed streaming under 200 concurrent callers.
		mm, _, _ := setupStampParityEnv(t, mocks, windows, t0, liveNow, openTest, 1)
		slowBefore := replayer.MySQLShapeBucketSlowPathCallsForTest()
		bkB0, bkH0, _, bkFB0, _ := replayer.MySQLBodyKeyStatsForTest()

		out := make([]callResult, len(calls))
		errs := make([]error, len(calls))
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, cs := range calls {
			wg.Add(1)
			go func(idx int, c callSpec) {
				defer wg.Done()
				<-start
				req, dc := makeLive(c)
				resp, ok, miss, err := replayer.MatchForTest(ctx, logger, req, mm, dc)
				if err != nil {
					errs[idx] = err
					return
				}
				recName := ""
				if ok && c.isRead {
					recName = spRowCol0(resp)
				}
				out[idx] = callResult{ok: ok, recName: recName, miss: miss}
			}(i, cs)
		}
		close(start)
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("200c mode=%s open=%v %s err: %v", modeNames[sm], openTest, calls[i].desc, err)
			}
			cs := calls[i]
			if cs.isUnrec && out[i].ok {
				t.Errorf("200c mode=%s open=%v %s: never-recorded customer was ANSWERED (rec=%q), want REFUSED",
					modeNames[sm], openTest, cs.desc, out[i].recName)
			}
			if out[i].ok && cs.wantPrefix != "" && !strings.HasPrefix(out[i].recName, cs.wantPrefix) {
				t.Errorf("200c mode=%s open=%v %s: wrong-customer row %q (want prefix %q)",
					modeNames[sm], openTest, cs.desc, out[i].recName, cs.wantPrefix)
			}
		}
		bkB1, bkH1, _, bkFB1, _ := replayer.MySQLBodyKeyStatsForTest()
		return out, runStats{
			slowDelta: replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore,
			bkBuilds:  bkB1 - bkB0,
			bkHits:    bkH1 - bkH0,
			bkFB:      bkFB1 - bkFB0,
		}
	}

	seqCalls := makeCalls(20261229, 72, false)
	concCalls := makeCalls(20261230, 200, true)

	allModes := []stampMode{
		modeUnstamped,
		modeBareStamp,
		modeAnswerOnlyMask,
		modeRedactionAnswerOnly,
		modeSecretNoiseNonRequest,
		modeRealRequestMask,
	}
	unmaskedReqModes := []stampMode{
		modeBareStamp,
		modeAnswerOnlyMask,
		modeRedactionAnswerOnly,
		modeSecretNoiseNonRequest,
	}

	for _, openTest := range []bool{false, true} {
		state := "between"
		if openTest {
			state = "open"
		}

		t.Run(state+"_1_caller", func(t *testing.T) {
			var results [modeCount][]callResult
			var spents [modeCount]map[string]bool
			for _, sm := range allModes {
				res, spent, st := runSeq(t, openTest, sm, seqCalls)
				results[sm] = res
				spents[sm] = spent
				if st.slowDelta != 0 {
					t.Errorf("%s 1c mode=%s: ShapeBucket slowPath=%d, want 0", state, modeNames[sm], st.slowDelta)
				}
				if sm != modeRealRequestMask {
					if st.bkBuilds != 1 {
						t.Errorf("%s 1c mode=%s: BodyKey builds=%d, want 1", state, modeNames[sm], st.bkBuilds)
					}
					if st.bkHits <= 0 {
						t.Errorf("%s 1c mode=%s: BodyKey hits=%d, want > 0", state, modeNames[sm], st.bkHits)
					}
					if st.bkFB != 0 {
						t.Errorf("%s 1c mode=%s: BodyKey fallbacks=%d, want 0", state, modeNames[sm], st.bkFB)
					}
				}
			}
			for _, sm := range append(append([]stampMode(nil), unmaskedReqModes...), modeRealRequestMask) {
				for i, cs := range seqCalls {
					if results[sm][i].ok != results[modeUnstamped][i].ok || results[sm][i].recName != results[modeUnstamped][i].recName {
						t.Errorf("%s 1c %s parity mismatch (%s vs unstamped): got={ok:%v rec:%q} want={ok:%v rec:%q}",
							state, cs.desc, modeNames[sm], results[sm][i].ok, results[sm][i].recName, results[modeUnstamped][i].ok, results[modeUnstamped][i].recName)
					}
				}
			}
			for _, sm := range unmaskedReqModes {
				for name, wantSpent := range spents[modeUnstamped] {
					if spents[sm][name] != wantSpent {
						t.Errorf("%s 1c spent mismatch on %s (%s vs unstamped): got=%v want=%v",
							state, name, modeNames[sm], spents[sm][name], wantSpent)
						break
					}
				}
			}
		})

		t.Run(state+"_200_callers", func(t *testing.T) {
			var results [modeCount][]callResult
			for _, sm := range allModes {
				res, st := runConcurrent200(t, openTest, sm, concCalls)
				results[sm] = res
				if st.slowDelta != 0 {
					t.Errorf("%s 200c mode=%s: ShapeBucket slowPath=%d, want 0", state, modeNames[sm], st.slowDelta)
				}
				if sm != modeRealRequestMask {
					if st.bkBuilds != 1 {
						t.Errorf("%s 200c mode=%s: BodyKey builds=%d, want 1", state, modeNames[sm], st.bkBuilds)
					}
					if st.bkHits <= 0 {
						t.Errorf("%s 200c mode=%s: BodyKey hits=%d, want > 0", state, modeNames[sm], st.bkHits)
					}
					if st.bkFB != 0 {
						t.Errorf("%s 200c mode=%s: BodyKey fallbacks=%d, want 0", state, modeNames[sm], st.bkFB)
					}
				}
			}
			for _, sm := range append(append([]stampMode(nil), unmaskedReqModes...), modeRealRequestMask) {
				for i, cs := range concCalls {
					if results[sm][i].ok != results[modeUnstamped][i].ok || results[sm][i].recName != results[modeUnstamped][i].recName {
						t.Errorf("%s 200c %s parity mismatch (%s vs unstamped): got={ok:%v rec:%q miss:%q} want={ok:%v rec:%q miss:%q}",
							state, cs.desc, modeNames[sm],
							results[sm][i].ok, results[sm][i].recName, results[sm][i].miss,
							results[modeUnstamped][i].ok, results[modeUnstamped][i].recName, results[modeUnstamped][i].miss)
					}
				}
			}
		})
	}
}
