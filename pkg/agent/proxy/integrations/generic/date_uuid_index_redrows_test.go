package generic_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildTDSDatedSelectRPC(idVal, dayStr string) []byte {
	return buildTDSPauseRPC(
		"SELECT value FROM own WHERE id = @p1 AND created_at = @p2",
		"@p1 nvarchar(64),@p2 nvarchar(32)",
		[]string{"@p1", "@p2"},
		[]string{idVal, dayStr},
	)
}

func buildTDSDatedInsertRPC(idVal, dayStr string) []byte {
	return buildTDSPauseRPC(
		"INSERT INTO log (id, created_at) VALUES (@p1, @p2)",
		"@p1 nvarchar(64),@p2 nvarchar(32)",
		[]string{"@p1", "@p2"},
		[]string{idVal, dayStr},
	)
}

func buildTDSUUIDSelectRPC(uuidVal string) []byte {
	return buildTDSPauseRPC(
		"SELECT value FROM own WHERE id = @p1",
		"@p1 nvarchar(64)",
		[]string{"@p1"},
		[]string{uuidVal},
	)
}

func buildTDSUUIDInsertRPC(uuidVal string) []byte {
	return buildTDSPauseRPC(
		"INSERT INTO log (id) VALUES (@p1)",
		"@p1 nvarchar(64)",
		[]string{"@p1"},
		[]string{uuidVal},
	)
}

func makeTDSReceiptBytes() []byte {
	return []byte{
		0x04, 0x01, 0x00, 0x15, 0x00, 0x34, 0x01, 0x00,
		0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
}

func runBurstAndCountVisits(
	t *testing.T,
	mm *proxy.MockManager,
	reqs [][]byte,
) (answered int32, errs int32, visits int64, wall time.Duration) {
	t.Helper()
	ctx := context.Background()
	logger := zap.NewNop()
	generic.ResetCandidateVisitCounterForTest(true)
	defer generic.ResetCandidateVisitCounterForTest(false)

	var ansCount, errCount atomic.Int32
	start := time.Now()
	if len(reqs) == 1 {
		ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{reqs[0]}, mm)
		if err != nil {
			errCount.Add(1)
		} else if ok {
			ansCount.Add(1)
		}
	} else {
		var wg sync.WaitGroup
		gate := make(chan struct{})
		for _, r := range reqs {
			wg.Add(1)
			go func(payload []byte) {
				defer wg.Done()
				<-gate
				ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{payload}, mm)
				if err != nil {
					errCount.Add(1)
					return
				}
				if ok {
					ansCount.Add(1)
				}
			}(r)
		}
		close(gate)
		wg.Wait()
	}
	wall = time.Since(start)
	return ansCount.Load(), errCount.Load(), generic.CandidateVisitCountForTest(), wall
}

// TestGenericAndTDS_Date_IndexPrep_RedCounts establishes the counted red rows
// for Generic + SQL Server (TDS) with 6,000 distinct dated recordings when
// replayed one day later with today's date (both 1 caller and 200 callers,
// between tests and with a test open). Before the shared date/text index is
// wired, every caller walks all 6,000 recordings (~6,000 visits for 1 caller,
// ~1.2M visits for 200 callers).
func TestGenericAndTDS_Date_IndexPrep_RedCounts(t *testing.T) {
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(24 * time.Hour)
	recDateStr := "2026-12-27"
	liveDateStr := "2026-12-28"
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(40 * time.Second), End: recDay.Add(45 * time.Second)},
	}

	const poolN = 6000
	tdsReceipt := makeTDSReceiptBytes()

	type dateCase struct {
		name      string
		openTest  bool
		callers   int
		maxVisits int64
		wantAns   int32
		mkRec     func(i int) ([]byte, []byte)
		mkLive    func(i int) []byte
	}
	cases := []dateCase{
		{
			name:      "generic_date_read_gap_1c",
			openTest:  false,
			callers:   1,
			maxVisits: 64,
			wantAns:   0,
			mkRec: func(i int) ([]byte, []byte) {
				return []byte(fmt.Sprintf("READ own %d %s\n", 1500000+i, recDateStr)),
					[]byte(fmt.Sprintf("own-%d\n", 1500000+i))
			},
			mkLive: func(i int) []byte {
				return []byte(fmt.Sprintf("READ own %d %s\n", 8900000+i, liveDateStr))
			},
		},
		{
			name:      "generic_date_read_gap_200c",
			openTest:  false,
			callers:   200,
			maxVisits: 6400,
			wantAns:   0,
			mkRec: func(i int) ([]byte, []byte) {
				return []byte(fmt.Sprintf("READ own %d %s\n", 1500000+i, recDateStr)),
					[]byte(fmt.Sprintf("own-%d\n", 1500000+i))
			},
			mkLive: func(i int) []byte {
				return []byte(fmt.Sprintf("READ own %d %s\n", 8900000+i, liveDateStr))
			},
		},
		{
			name:      "generic_date_write_open_1c",
			openTest:  true,
			callers:   1,
			maxVisits: 64,
			wantAns:   0,
			mkRec: func(i int) ([]byte, []byte) {
				return []byte(fmt.Sprintf("WRITE log %d %s\n", 1600000+i, recDateStr)),
					[]byte(fmt.Sprintf("wrote-%d\n", 1600000+i))
			},
			mkLive: func(i int) []byte {
				return []byte(fmt.Sprintf("WRITE log %d %s\n", 8900000+i, liveDateStr))
			},
		},
		{
			name:      "generic_date_write_open_200c",
			openTest:  true,
			callers:   200,
			maxVisits: 6400,
			wantAns:   0,
			mkRec: func(i int) ([]byte, []byte) {
				return []byte(fmt.Sprintf("WRITE log %d %s\n", 1600000+i, recDateStr)),
					[]byte(fmt.Sprintf("wrote-%d\n", 1600000+i))
			},
			mkLive: func(i int) []byte {
				return []byte(fmt.Sprintf("WRITE log %d %s\n", 8900000+i, liveDateStr))
			},
		},
		{
			name:      "tds_date_read_gap_1c",
			openTest:  false,
			callers:   1,
			maxVisits: 64,
			wantAns:   0,
			mkRec: func(i int) ([]byte, []byte) {
				id := fmt.Sprintf("%d", 1500000+i)
				return buildTDSDatedSelectRPC(id, recDateStr), mkTDSPauseRowResp("row-" + id)
			},
			mkLive: func(i int) []byte {
				return buildTDSDatedSelectRPC(fmt.Sprintf("%d", 8900000+i), liveDateStr)
			},
		},
		{
			name:      "tds_date_read_open_200c",
			openTest:  true,
			callers:   200,
			maxVisits: 6400,
			wantAns:   0,
			mkRec: func(i int) ([]byte, []byte) {
				id := fmt.Sprintf("%d", 1500000+i)
				return buildTDSDatedSelectRPC(id, recDateStr), mkTDSPauseRowResp("row-" + id)
			},
			mkLive: func(i int) []byte {
				return buildTDSDatedSelectRPC(fmt.Sprintf("%d", 8900000+i), liveDateStr)
			},
		},
		{
			name:      "tds_date_write_open_1c",
			openTest:  true,
			callers:   1,
			maxVisits: 64,
			wantAns:   -1,
			mkRec: func(i int) ([]byte, []byte) {
				return buildTDSDatedInsertRPC(fmt.Sprintf("%d", 1600000+i), recDateStr), tdsReceipt
			},
			mkLive: func(i int) []byte {
				return buildTDSDatedInsertRPC(fmt.Sprintf("%d", 8900000+i), liveDateStr)
			},
		},
		{
			name:      "tds_date_write_open_200c",
			openTest:  true,
			callers:   200,
			maxVisits: 6400,
			wantAns:   -1,
			mkRec: func(i int) ([]byte, []byte) {
				return buildTDSDatedInsertRPC(fmt.Sprintf("%d", 1600000+i), recDateStr), tdsReceipt
			},
			mkLive: func(i int) []byte {
				return buildTDSDatedInsertRPC(fmt.Sprintf("%d", 8900000+i), liveDateStr)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bg := make([]*models.Mock, poolN)
			bgNames := make([]string, poolN)
			for i := 0; i < poolN; i++ {
				req, resp := tc.mkRec(i)
				nm := fmt.Sprintf("bg-d-%d", i)
				bg[i] = makeTDSGenericMock(nm, req, resp, recDay.Add(15*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimeSession)
				bgNames[i] = nm
			}
			t1Own := makeTDSGenericMock("own-t1", []byte("READ own_test 1000001\n"), []byte("own-1000001\n"), recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
			t1Own.TestModeInfo.IsFiltered = true
			t2Own := makeTDSGenericMock("own-t2", []byte("READ own_test 1000002\n"), []byte("own-1000002\n"), recDay.Add(42*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
			t2Own.TestModeInfo.IsFiltered = true

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
			mm.SeedRecordedWindows(windows)
			allRecs := make([]*models.Mock, 0, len(bg)+2)
			allRecs = append(allRecs, t1Own, t2Own)
			allRecs = append(allRecs, bg...)
			seedRecordedAllForTest(mm, allRecs)
			if tc.openTest {
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
				mm.SetMocksWithWindow([]*models.Mock{t2Own}, bg, windows[1].Start, windows[1].End)
				mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
				mm.ServeExactTest("test-2", []*models.Mock{t2Own})
			} else {
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", bgNames)
			}

			liveReqs := make([][]byte, tc.callers)
			for i := 0; i < tc.callers; i++ {
				liveReqs[i] = tc.mkLive(i)
			}
			ans, errs, visits, wall := runBurstAndCountVisits(t, mm, liveReqs)
			t.Logf("%s: callers=%d answered=%d errs=%d visits=%d wall=%s", tc.name, tc.callers, ans, errs, visits, wall)
			if errs != 0 {
				t.Fatalf("%s: unexpected errs=%d", tc.name, errs)
			}
			if tc.wantAns >= 0 && ans != tc.wantAns {
				t.Fatalf("%s: answered=%d, want %d (visits=%d)", tc.name, ans, tc.wantAns, visits)
			}
			if visits > tc.maxVisits {
				t.Fatalf("%s: visits=%d exceeds indexed ceiling %d (callers=%d, wall=%s)", tc.name, visits, tc.maxVisits, tc.callers, wall)
			}
		})
	}
}

// TestGenericAndTDS_UUID_IndexPrep_RedCounts establishes the counted red rows
// for Generic + SQL Server (TDS) with 6,000 distinct UUID recordings (reads
// refused, bare-receipt writes served via cursor, data-bearing or extra-field
// writes refused), for both 1 caller and 200 callers.
func TestGenericAndTDS_UUID_IndexPrep_RedCounts(t *testing.T) {
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(2 * time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(40 * time.Second), End: recDay.Add(45 * time.Second)},
	}
	mkUUID := func(prefix string, i int) string {
		// Deterministic high-entropy RFC 4122 v4 UUID matching kit-day keyID.
		seed := uint64(i)*0x9e3779b97f4a7c15 ^ 0x517cc1b727220a95
		for j := 0; j < len(prefix); j++ {
			seed = (seed ^ uint64(prefix[j])) * 0x100000001b3
		}
		hi := seed ^ (seed >> 33)
		lo := (seed * 0xff51afd7ed558ccd) ^ (seed >> 29)
		return fmt.Sprintf(
			"%08x-%04x-4%03x-a%03x-%012x",
			uint32(hi>>32),
			uint16(hi>>16),
			uint16(hi)&0x0fff,
			uint16(lo>>48)&0x0fff,
			lo&0xffffffffffff,
		)
	}
	const poolN = 6000
	tdsReceipt := makeTDSReceiptBytes()

	type uuidCase struct {
		name      string
		openTest  bool
		callers   int
		maxVisits int64
		wantAns   int32
		mkRec     func(i int) ([]byte, []byte)
		mkLive    func(i int) []byte
	}
	cases := []uuidCase{
		{
			name:      "generic_uuid_read_gap_1c",
			openTest:  false,
			callers:   1,
			maxVisits: 64,
			wantAns:   0,
			mkRec: func(i int) ([]byte, []byte) {
				u := mkUUID("aaaaaaaa", i)
				return []byte("READ own " + u + "\n"), []byte("own-" + u + "\n")
			},
			mkLive: func(i int) []byte {
				return []byte("READ own " + mkUUID("bbbbbbbb", i) + "\n")
			},
		},
		{
			name:      "generic_uuid_read_open_200c",
			openTest:  true,
			callers:   200,
			maxVisits: 6400,
			wantAns:   0,
			mkRec: func(i int) ([]byte, []byte) {
				u := mkUUID("aaaaaaaa", i)
				return []byte("READ own " + u + "\n"), []byte("own-" + u + "\n")
			},
			mkLive: func(i int) []byte {
				return []byte("READ own " + mkUUID("bbbbbbbb", i) + "\n")
			},
		},
		{
			name:      "generic_uuid_receipt_write_gap_200c",
			openTest:  false,
			callers:   200,
			maxVisits: 6400,
			wantAns:   200,
			mkRec: func(i int) ([]byte, []byte) {
				return []byte("WRITE log " + mkUUID("aaaaaaaa", i) + "\n"), []byte("ok\n")
			},
			mkLive: func(i int) []byte {
				return []byte("WRITE log " + mkUUID("bbbbbbbb", i) + "\n")
			},
		},
		{
			name:      "tds_uuid_read_gap_1c",
			openTest:  false,
			callers:   1,
			maxVisits: 16000,
			wantAns:   1,
			mkRec: func(i int) ([]byte, []byte) {
				u := mkUUID("aaaaaaaa", i)
				return buildTDSUUIDSelectRPC(u), mkTDSPauseRowResp("row-" + u)
			},
			mkLive: func(i int) []byte {
				return buildTDSUUIDSelectRPC(mkUUID("bbbbbbbb", i))
			},
		},
		{
			name:      "tds_uuid_read_open_200c",
			openTest:  true,
			callers:   200,
			maxVisits: 6400,
			wantAns:   200,
			mkRec: func(i int) ([]byte, []byte) {
				u := mkUUID("aaaaaaaa", i)
				return buildTDSUUIDSelectRPC(u), mkTDSPauseRowResp("row-" + u)
			},
			mkLive: func(i int) []byte {
				return buildTDSUUIDSelectRPC(mkUUID("bbbbbbbb", i))
			},
		},
		{
			name:      "tds_uuid_receipt_write_gap_200c",
			openTest:  false,
			callers:   200,
			maxVisits: 6400,
			wantAns:   200,
			mkRec: func(i int) ([]byte, []byte) {
				return buildTDSUUIDInsertRPC(mkUUID("aaaaaaaa", i)), tdsReceipt
			},
			mkLive: func(i int) []byte {
				return buildTDSUUIDInsertRPC(mkUUID("bbbbbbbb", i))
			},
		},
		{
			name:      "tds_uuid_receipt_write_open_1c",
			openTest:  true,
			callers:   1,
			maxVisits: 64,
			wantAns:   1,
			mkRec: func(i int) ([]byte, []byte) {
				return buildTDSUUIDInsertRPC(mkUUID("aaaaaaaa", i)), tdsReceipt
			},
			mkLive: func(i int) []byte {
				return buildTDSUUIDInsertRPC(mkUUID("bbbbbbbb", i))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bg := make([]*models.Mock, poolN)
			bgNames := make([]string, poolN)
			for i := 0; i < poolN; i++ {
				req, resp := tc.mkRec(i)
				nm := fmt.Sprintf("bg-u-%d", i)
				bg[i] = makeTDSGenericMock(nm, req, resp, recDay.Add(15*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimeSession)
				bgNames[i] = nm
			}
			t1Own := makeTDSGenericMock("own-t1", []byte("READ own_test 1000001\n"), []byte("own-1000001\n"), recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
			t1Own.TestModeInfo.IsFiltered = true
			t2Own := makeTDSGenericMock("own-t2", []byte("READ own_test 1000002\n"), []byte("own-1000002\n"), recDay.Add(42*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
			t2Own.TestModeInfo.IsFiltered = true

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
			mm.SeedRecordedWindows(windows)
			allRecs := make([]*models.Mock, 0, len(bg)+2)
			allRecs = append(allRecs, t1Own, t2Own)
			allRecs = append(allRecs, bg...)
			seedRecordedAllForTest(mm, allRecs)
			if tc.openTest {
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
				mm.SetMocksWithWindow([]*models.Mock{t2Own}, bg, windows[1].Start, windows[1].End)
				mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
				mm.ServeExactTest("test-2", []*models.Mock{t2Own})
			} else {
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", bgNames)
			}

			liveReqs := make([][]byte, tc.callers)
			for i := 0; i < tc.callers; i++ {
				liveReqs[i] = tc.mkLive(i)
			}
			ans, errs, visits, wall := runBurstAndCountVisits(t, mm, liveReqs)
			t.Logf("%s: callers=%d answered=%d errs=%d visits=%d wall=%s", tc.name, tc.callers, ans, errs, visits, wall)
			if errs != 0 {
				t.Fatalf("%s: unexpected errs=%d", tc.name, errs)
			}
			if tc.wantAns >= 0 && ans != tc.wantAns {
				t.Fatalf("%s: answered=%d, want %d (visits=%d)", tc.name, ans, tc.wantAns, visits)
			}
			if visits > tc.maxVisits {
				t.Fatalf("%s: visits=%d exceeds indexed ceiling %d (callers=%d, wall=%s)", tc.name, visits, tc.maxVisits, tc.callers, wall)
			}
		})
	}
}

// TestGenericAndSQLServer_WriteUUIDDateNewAmountAndEmail_Refused verifies that
// writes carrying a new UUID and today's date plus a third changed whole number
// (amount) or email are refused in both between-tests and open-test states for
// Generic and SQL Server, while bare-receipt SQL Server writes changing only
// UUID and today's date stay answered.
func TestGenericAndSQLServer_WriteUUIDDateNewAmountAndEmail_Refused(t *testing.T) {
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(24 * time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(40 * time.Second), End: recDay.Add(45 * time.Second)},
	}
	mkUUID := func(prefix string, i int) string {
		// Deterministic high-entropy RFC 4122 v4 UUID matching kit-day keyID.
		seed := uint64(i)*0x9e3779b97f4a7c15 ^ 0x517cc1b727220a95
		for j := 0; j < len(prefix); j++ {
			seed = (seed ^ uint64(prefix[j])) * 0x100000001b3
		}
		hi := seed ^ (seed >> 33)
		lo := (seed * 0xff51afd7ed558ccd) ^ (seed >> 29)
		return fmt.Sprintf(
			"%08x-%04x-4%03x-a%03x-%012x",
			uint32(hi>>32),
			uint16(hi>>16),
			uint16(hi)&0x0fff,
			uint16(lo>>48)&0x0fff,
			lo&0xffffffffffff,
		)
	}
	buildTDSOrderWrite := func(id, day, amount, email string) []byte {
		return buildTDSPauseRPC(
			"INSERT INTO orders (id, created_at, amount, email) VALUES (@p1, @p2, @p3, @p4)",
			"@p1 nvarchar(64),@p2 nvarchar(32),@p3 nvarchar(32),@p4 nvarchar(128)",
			[]string{"@p1", "@p2", "@p3", "@p4"},
			[]string{id, day, amount, email},
		)
	}
	tdsReceipt := makeTDSReceiptBytes()
	const poolN = 32

	type tcRow struct {
		name     string
		openTest bool
		wantAns  int32
		mkRec    func(i int) ([]byte, []byte)
		live     []byte
	}
	rows := []tcRow{
		{
			name:     "generic_write_uuid_date_new_amount_gap",
			openTest: false,
			wantAns:  0,
			mkRec: func(i int) ([]byte, []byte) {
				req := fmt.Sprintf("{\"op\":\"write\",\"id\":\"%s\",\"day\":\"2026-12-27\",\"amount\":100,\"email\":\"same@example.com\"}\n", mkUUID("aaaaaaaa", i))
				return []byte(req), []byte("{\"status\":\"ok\"}\n")
			},
			live: []byte(fmt.Sprintf("{\"op\":\"write\",\"id\":\"%s\",\"day\":\"2026-12-28\",\"amount\":999,\"email\":\"same@example.com\"}\n", mkUUID("bbbbbbbb", 1))),
		},
		{
			name:     "generic_write_uuid_date_new_amount_open",
			openTest: true,
			wantAns:  0,
			mkRec: func(i int) ([]byte, []byte) {
				req := fmt.Sprintf("{\"op\":\"write\",\"id\":\"%s\",\"day\":\"2026-12-27\",\"amount\":100,\"email\":\"same@example.com\"}\n", mkUUID("aaaaaaaa", i))
				return []byte(req), []byte("{\"status\":\"ok\"}\n")
			},
			live: []byte(fmt.Sprintf("{\"op\":\"write\",\"id\":\"%s\",\"day\":\"2026-12-28\",\"amount\":999,\"email\":\"same@example.com\"}\n", mkUUID("bbbbbbbb", 2))),
		},
		{
			name:     "generic_write_uuid_date_new_email_gap",
			openTest: false,
			wantAns:  0,
			mkRec: func(i int) ([]byte, []byte) {
				req := fmt.Sprintf("{\"op\":\"write\",\"id\":\"%s\",\"day\":\"2026-12-27\",\"amount\":100,\"email\":\"same@example.com\"}\n", mkUUID("aaaaaaaa", i))
				return []byte(req), []byte("{\"status\":\"ok\"}\n")
			},
			live: []byte(fmt.Sprintf("{\"op\":\"write\",\"id\":\"%s\",\"day\":\"2026-12-28\",\"amount\":100,\"email\":\"new@example.com\"}\n", mkUUID("bbbbbbbb", 3))),
		},
		{
			name:     "tds_write_uuid_date_new_amount_gap",
			openTest: false,
			wantAns:  0,
			mkRec: func(i int) ([]byte, []byte) {
				return buildTDSOrderWrite(mkUUID("aaaaaaaa", i), "2026-12-27", "100", "same@example.com"), tdsReceipt
			},
			live: buildTDSOrderWrite(mkUUID("bbbbbbbb", 4), "2026-12-28", "999", "same@example.com"),
		},
		{
			name:     "tds_write_uuid_date_new_amount_open",
			openTest: true,
			wantAns:  0,
			mkRec: func(i int) ([]byte, []byte) {
				return buildTDSOrderWrite(mkUUID("aaaaaaaa", i), "2026-12-27", "100", "same@example.com"), tdsReceipt
			},
			live: buildTDSOrderWrite(mkUUID("bbbbbbbb", 5), "2026-12-28", "999", "same@example.com"),
		},
		{
			name:     "tds_write_uuid_date_new_email_gap",
			openTest: false,
			wantAns:  0,
			mkRec: func(i int) ([]byte, []byte) {
				return buildTDSOrderWrite(mkUUID("aaaaaaaa", i), "2026-12-27", "100", "same@example.com"), tdsReceipt
			},
			live: buildTDSOrderWrite(mkUUID("bbbbbbbb", 6), "2026-12-28", "100", "new@example.com"),
		},
		{
			name:     "tds_write_uuid_date_same_amount_receipt_gap",
			openTest: false,
			wantAns:  1,
			mkRec: func(i int) ([]byte, []byte) {
				return buildTDSOrderWrite(mkUUID("aaaaaaaa", i), "2026-12-27", "100", "same@example.com"), tdsReceipt
			},
			live: buildTDSOrderWrite(mkUUID("bbbbbbbb", 7), "2026-12-28", "100", "same@example.com"),
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			bg := make([]*models.Mock, poolN)
			bgNames := make([]string, poolN)
			for i := 0; i < poolN; i++ {
				req, resp := tc.mkRec(i)
				nm := fmt.Sprintf("bg-amt-%d", i)
				bg[i] = makeTDSGenericMock(nm, req, resp, recDay.Add(15*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimeSession)
				bgNames[i] = nm
			}
			t1Own := makeTDSGenericMock("own-t1", []byte("READ own_test 1000001\n"), []byte("own-1000001\n"), recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
			t1Own.TestModeInfo.IsFiltered = true
			t2Own := makeTDSGenericMock("own-t2", []byte("READ own_test 1000002\n"), []byte("own-1000002\n"), recDay.Add(42*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
			t2Own.TestModeInfo.IsFiltered = true

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
			mm.SeedRecordedWindows(windows)
			allRecs := make([]*models.Mock, 0, len(bg)+2)
			allRecs = append(allRecs, t1Own, t2Own)
			allRecs = append(allRecs, bg...)
			seedRecordedAllForTest(mm, allRecs)
			if tc.openTest {
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
				mm.SetMocksWithWindow([]*models.Mock{t2Own}, bg, windows[1].Start, windows[1].End)
				mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
				mm.ServeExactTest("test-2", []*models.Mock{t2Own})
			} else {
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", bgNames)
			}

			before := generic.GenericShapeBucketQueryCallsForTest()
			ans, errs, _, _ := runBurstAndCountVisits(t, mm, [][]byte{tc.live})
			after := generic.GenericShapeBucketQueryCallsForTest()
			if errs != 0 {
				t.Fatalf("%s: errs=%d", tc.name, errs)
			}
			if ans != tc.wantAns {
				t.Fatalf("%s: answered=%d, want %d", tc.name, ans, tc.wantAns)
			}
			if after <= before {
				t.Fatalf("%s: expected ShapeBucketIndex Query calls to advance (%d -> %d)", tc.name, before, after)
			}
		})
	}
}

// TestGenericShapeBucket_ActiveWithUnrelatedInboundPair verifies that an open
// test carrying unrelated inbound request diffs (non-nil IsInboundPair) does
// not disable the ShapeBucketIndex fast path on background SQL Server/Generic
// calls whose slots do not match any inbound live token.
func TestGenericShapeBucket_ActiveWithUnrelatedInboundPair(t *testing.T) {
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(24 * time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(40 * time.Second), End: recDay.Add(45 * time.Second)},
	}
	const poolN = 40
	bg := make([]*models.Mock, poolN)
	bgNames := make([]string, poolN)
	for i := 0; i < poolN; i++ {
		nm := fmt.Sprintf("bg-inb-%d", i)
		req := buildTDSDatedSelectRPC(fmt.Sprintf("%d", 1500000+i), "2026-12-27")
		bg[i] = makeTDSGenericMock(nm, req, []byte(fmt.Sprintf("own-%d\n", 1500000+i)), recDay.Add(15*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimeSession)
		bgNames[i] = nm
	}
	t1Own := makeTDSGenericMock("own-t1", []byte("READ own 1000001\n"), []byte("own-1000001\n"), recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
	t1Own.TestModeInfo.IsFiltered = true
	t2Own := makeTDSGenericMock("own-t2", []byte("READ own 1000002\n"), []byte("own-1000002\n"), recDay.Add(42*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
	t2Own.TestModeInfo.IsFiltered = true

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
	mm.SetMocksWithWindow([]*models.Mock{t2Own}, bg, windows[1].Start, windows[1].End)
	mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
	mm.ServeExactTest("test-2", []*models.Mock{t2Own})

	ks := dynamicval.NewKnownSet()
	ks.AddInboundPair("aaaa1111-2222-4333-8444-555566667777", "ffff1111-2222-4333-8444-555566667777")
	mm.SetInboundOrigin(ks, false)

	before := generic.GenericShapeBucketQueryCallsForTest()
	liveReq := buildTDSDatedSelectRPC("8900100", "2026-12-28")
	ans, errs, visits, _ := runBurstAndCountVisits(t, mm, [][]byte{liveReq})
	after := generic.GenericShapeBucketQueryCallsForTest()
	if errs != 0 {
		t.Fatalf("unexpected errs=%d", errs)
	}
	if ans != 0 {
		t.Fatalf("never-recorded dated TDS read answered=%d, want 0", ans)
	}
	if after <= before {
		t.Fatalf("ShapeBucketIndex was bypassed under unrelated IsInboundPair (query calls %d -> %d)", before, after)
	}
	if visits > 4 {
		t.Fatalf("visits=%d exceeds indexed ceiling 4 under unrelated IsInboundPair", visits)
	}
}

// TestGenericShapeBucket_RecordedUUIDPlusTodayDateWrite_BeatsFirstUnspent
// ensures that a write carrying an already-recorded UUID with today's date does
// not blindly claim the first unspent recording in a giant receipt bucket.
func TestGenericShapeBucket_RecordedUUIDPlusTodayDateWrite_BeatsFirstUnspent(t *testing.T) {
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(24 * time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
	}
	mkUUID := func(i int) string {
		return fmt.Sprintf("aaaaaaaa-1111-4111-8111-%012d", i)
	}
	const poolN = 40
	bg := make([]*models.Mock, poolN)
	bgNames := make([]string, poolN)
	for i := 0; i < poolN; i++ {
		nm := fmt.Sprintf("bg-recu-%d", i)
		req := []byte(fmt.Sprintf("{\"op\":\"write\",\"id\":\"%s\",\"day\":\"2026-12-27\"}\n", mkUUID(i)))
		resp := []byte(fmt.Sprintf("{\"ack\":\"ok-%d\"}\n", i))
		bg[i] = makeTDSGenericMock(nm, req, resp, recDay.Add(15*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimeSession)
		bgNames[i] = nm
	}
	t1Own := makeTDSGenericMock("own-t1", []byte("READ own 1000001\n"), []byte("own-1000001\n"), recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
	t1Own.TestModeInfo.IsFiltered = true

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
	mm.SeedRecordedWindows(windows)
	allRecs := append([]*models.Mock{t1Own}, bg...)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range allRecs {
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow([]*models.Mock{t1Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
	mm.ServeExactTest("test-1", []*models.Mock{t1Own})
	mm.ServeExactPool("after-test-1", bgNames)

	liveReq := []byte(fmt.Sprintf("{\"op\":\"write\",\"id\":\"%s\",\"day\":\"2026-12-28\"}\n", mkUUID(17)))
	ok, resp, err := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{liveReq}, mm)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !ok || len(resp) == 0 || len(resp[0].Message) == 0 {
		t.Fatalf("expected recorded UUID + today date write to answer, got ok=%v", ok)
	}
	got := resp[0].Message[0].Data
	if resp[0].Message[0].Type == "binary" {
		b, decErr := base64.StdEncoding.DecodeString(got)
		if decErr != nil {
			t.Fatalf("base64 decode: %v", decErr)
		}
		got = string(b)
	}
	if got != "{\"ack\":\"ok-17\"}\n" {
		t.Fatalf("recorded UUID + today date got %q, want ok-17 (must beat first unspent rec 0)", got)
	}
}
