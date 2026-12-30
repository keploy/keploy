//go:build nightly

package replayer_test

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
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

// TestMySQL_R25_2312_OpenTest_VisitedCountFlatAt30000_Nightly covers the
// 30,000-worker scale tier moved behind -tags nightly while 3,800 / 4,090 /
// 8,150 run on every PR in TestMySQL_R25_2312_OpenTest_VisitedCountFlatAt3800And30000.
func TestMySQL_R25_2312_OpenTest_VisitedCountFlatAt30000_Nightly(t *testing.T) {
	runtime.GC()
	debug.FreeOSMemory()
	prevLim := debug.SetMemoryLimit(850 << 20)
	t.Cleanup(func() {
		debug.SetMemoryLimit(prevLim)
		runtime.GC()
		debug.FreeOSMemory()
	})
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(12 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(32 * time.Second)},
		{TestCase: "T3", Start: t0.Add(50 * time.Second), End: t0.Add(52 * time.Second)},
		{TestCase: "T4", Start: t0.Add(90 * time.Second), End: t0.Add(92 * time.Second)},
	}
	const prepSQL = "SELECT status FROM items_r25 WHERE id = ?"
	const ownSQL = "SELECT status FROM own_items_r25 WHERE id = ?"

	measure := func(t *testing.T, totalWorker int) (prepVisited, ownExecVisited, pollVisited int) {
		t.Helper()
		unfiltered := make([]*models.Mock, 0, totalWorker+50)
		workerNames := make([]string, 0, totalWorker+50)
		sortOrd := int64(1)
		for idx, sqlText := range []string{prepSQL, ownSQL} {
			pm := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    fmt.Sprintf("prep-%d", idx),
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "connection", "database": "shop", "connID": "c1"},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_PREPARE)},
							Message: &mysql.StmtPreparePacket{Query: sqlText},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: mysql.StatusToString(mysql.OK)},
							Message: &mysql.StmtPrepareOkPacket{Status: 0, StatementID: uint32(idx + 1), NumColumns: 1, NumParams: 1},
						},
					}},
					ReqTimestampMock: t0.Add(time.Duration(idx+1) * time.Millisecond),
					ResTimestampMock: t0.Add(time.Duration(idx+2) * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeConnection, SortOrder: sortOrd},
			}
			sortOrd++
			unfiltered = append(unfiltered, pm)
			workerNames = append(workerNames, pm.Name)
		}
		pollParams := []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)}}
		for i := 0; i < 3; i++ {
			m := mkCountedSelectExecMock(fmt.Sprintf("poll-p3-%02d", i), prepSQL, pollParams, fmt.Sprintf("present-b%d", i+1), t0.Add(55*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
			sortOrd++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			unfiltered = append(unfiltered, m)
			workerNames = append(workerNames, m.Name)
		}
		for i := 0; i < totalWorker; i++ {
			m := mkCountedSelectExecMock(
				fmt.Sprintf("wrk-%05d", i), prepSQL,
				[]mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100000 + i)}},
				fmt.Sprintf("row-%d", i), t0.Add(16*time.Second+time.Duration(i)*time.Microsecond), sortOrd,
			)
			sortOrd++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			unfiltered = append(unfiltered, m)
			workerNames = append(workerNames, m.Name)
		}
		t4Own := []*models.Mock{
			mkCountedSelectExecMock("t4-own-1", ownSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7001)}}, "own-t4-1", t0.Add(90*time.Second+time.Millisecond), sortOrd),
		}
		t4Own[0].Spec.Metadata["database"] = "shop"
		t4Own[0].Spec.Metadata["connID"] = "c1"
		t4Own[0].TestModeInfo.Lifetime = models.LifetimePerTest

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow(t4Own, unfiltered, models.BaseTime, t0.Add(2*time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		for _, tc := range []struct {
			name string
			end  time.Time
		}{{"T1", windows[0].End}, {"T2", windows[1].End}, {"T3", windows[2].End}} {
			mm.ServeExactTest(tc.name, nil)
			mm.ReleaseExactTest(tc.name, tc.end)
		}
		mm.ServeExactWorker(workerNames)
		mm.ServeExactTest("T4", t4Own)

		prepReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_PREPARE)},
			Message: &mysql.StmtPreparePacket{Query: ownSQL},
		}}
		dcPrep := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{}, PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}}
		_, okP, exP, errP := replayer.MatchExaminedForTest(ctx, zap.NewNop(), prepReq, mm, dcPrep)
		if errP != nil || !okP {
			t.Fatalf("N=%d PREPARE: ok=%v err=%v", totalWorker, okP, errP)
		}
		reqOwn, dcOwn := mkPauseExecLive(ownSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7001)}})
		dcOwn.Database = "shop"
		_, okOwn, exOwn, errOwn := replayer.MatchExaminedForTest(ctx, zap.NewNop(), reqOwn, mm, dcOwn)
		if errOwn != nil || !okOwn {
			t.Fatalf("N=%d own EXEC: ok=%v err=%v", totalWorker, okOwn, errOwn)
		}
		reqPoll, dcPoll := mkPauseExecLive(prepSQL, pollParams)
		dcPoll.Database = "shop"
		_, okPoll, exPoll, errPoll := replayer.MatchExaminedForTest(ctx, zap.NewNop(), reqPoll, mm, dcPoll)
		if errPoll != nil || !okPoll {
			t.Fatalf("N=%d poll EXEC: ok=%v err=%v", totalWorker, okPoll, errPoll)
		}
		return exP, exOwn, exPoll
	}

	p3800, o3800, pl3800 := measure(t, 3800)
	p30k, o30k, pl30k := measure(t, 30000)
	if p3800 != p30k || p30k > 20 || o3800 != o30k || o30k > 20 || pl3800 != pl30k || pl30k > 60 {
		t.Fatalf("visited grew at 30k: 3800=(%d,%d,%d) 30k=(%d,%d,%d)", p3800, o3800, pl3800, p30k, o30k, pl30k)
	}
}
