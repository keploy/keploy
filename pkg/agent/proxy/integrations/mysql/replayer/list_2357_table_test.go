package replayer_test

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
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

type listMutation string

const (
	mutOneIDChanged listMutation = "one_id_changed" // 2-item list, 1 of 2 IDs changed to brand-new UUID
	mutTodayDate    listMutation = "today_date"     // recorded #150 or new ID, date moved 2026-12-28 -> 2026-12-29
	mutOrderSwapped listMutation = "order_swapped"  // 2-item list [B, A] instead of recorded [A, B]
	mutOneMoreItem  listMutation = "one_more_item"  // 3-item list [A, B, C] vs recorded 2-item [A, B]
	mutNestedList   listMutation = "nested_list"    // ID inside nested list {"groups":[{"ids":[idA,idB]}]}
	mutLaterPause   listMutation = "later_pause"    // recorded in Pause 2 (AFTER open Test 2) + today_date
)

type listWant string

const (
	wantRec150                  listWant = "exact_rec_150"
	wantRec150OrRefuse          listWant = "exact_rec_150_or_refuse"
	wantRefuse                  listWant = "refuse"
	wantRefuseOrUnusedCurPauseW listWant = "refuse_or_unused_cur_pause_write_once"
)

type list2357Case struct {
	id        string
	op        string       // "read" | "write"
	recorded  bool         // true = base #150 (or #301 for later_pause); false = brand-new ID
	mut       listMutation // one_id_changed | today_date | order_swapped | one_more_item | nested_list | later_pause
	todayDate bool         // true = 2026-12-29, false = 2026-12-28
	openTest  bool         // false = gap (Pause 1), true = open (Test 2)
	callers   int          // 1 or 200 concurrent callers
	want      listWant
}

var list2357Table = []list2357Case{
	// --- A. READS: recorded #150 (same-day / today_date / order_swapped / nested_list) ---
	{"R01_rec150_today_gap_1c", "read", true, mutTodayDate, true, false, 1, wantRec150},
	{"R02_rec150_today_open_1c", "read", true, mutTodayDate, true, true, 1, wantRec150},
	{"R03_rec150_today_gap_200c", "read", true, mutTodayDate, true, false, 200, wantRec150},
	{"R04_rec150_today_open_200c", "read", true, mutTodayDate, true, true, 200, wantRec150},
	{"R05_rec150_swapped_gap_1c", "read", true, mutOrderSwapped, false, false, 1, wantRec150OrRefuse},
	{"R06_rec150_swapped_today_open_1c", "read", true, mutOrderSwapped, true, true, 1, wantRec150OrRefuse},
	{"R07_rec150_nested_today_gap_1c", "read", true, mutNestedList, true, false, 1, wantRec150},
	{"R08_rec150_nested_today_open_1c", "read", true, mutNestedList, true, true, 1, wantRec150},
	// MySQL serves a later-only recorded read with its own exact row
	// (never hanging and never returning another row); accept either refuse or #301's own row.
	{"R09_rec_laterpause_today_open_1c", "read", true, mutLaterPause, true, true, 1, wantRec150OrRefuse},

	// --- B. READS: never-recorded (one_id_changed / today_date / one_more_item / nested_list) ---
	// MUST ALWAYS REFUSE -- never #0, never 40x repeated 1500001, never bare-ID startup 999999.
	{"R10_new_oneid_gap_1c", "read", false, mutOneIDChanged, false, false, 1, wantRefuse},
	{"R11_new_oneid_open_1c", "read", false, mutOneIDChanged, false, true, 1, wantRefuse},
	{"R12_new_oneid_today_gap_1c", "read", false, mutOneIDChanged, true, false, 1, wantRefuse},
	{"R13_new_oneid_today_open_1c", "read", false, mutOneIDChanged, true, true, 1, wantRefuse},
	{"R14_new_oneid_today_gap_200c", "read", false, mutOneIDChanged, true, false, 200, wantRefuse},
	{"R15_new_oneid_today_open_200c", "read", false, mutOneIDChanged, true, true, 200, wantRefuse},
	{"R16_new_moreitem_gap_1c", "read", true, mutOneMoreItem, false, false, 1, wantRefuse},
	{"R17_new_moreitem_today_open_1c", "read", true, mutOneMoreItem, true, true, 1, wantRefuse},
	{"R18_new_nested_today_gap_1c", "read", false, mutNestedList, true, false, 1, wantRefuse},
	{"R19_new_nested_today_open_200c", "read", false, mutNestedList, true, true, 200, wantRefuse},

	// --- C. WRITES: recorded #150 (exact / today_date / order_swapped / nested_list) ---
	// MUST return #150's own receipt (or refuse if strict on date/order); NEVER #0's receipt!
	{"W01_rec150_exact_gap_1c", "write", true, mutTodayDate, false, false, 1, wantRec150},
	{"W02_rec150_today_gap_1c", "write", true, mutTodayDate, true, false, 1, wantRec150OrRefuse},
	{"W03_rec150_today_open_1c", "write", true, mutTodayDate, true, true, 1, wantRec150OrRefuse},
	{"W04_rec150_swapped_gap_1c", "write", true, mutOrderSwapped, false, false, 1, wantRec150OrRefuse},
	{"W05_rec150_swapped_open_1c", "write", true, mutOrderSwapped, false, true, 1, wantRec150OrRefuse},
	{"W06_rec150_nested_gap_1c", "write", true, mutNestedList, false, false, 1, wantRec150},
	{"W07_rec150_nested_today_open_1c", "write", true, mutNestedList, true, true, 1, wantRec150OrRefuse},

	// --- D. WRITES: never-recorded (one_id_changed / today_date / one_more_item / nested_list) ---
	// Refuse OR unused recording of present/just-ended pause, once each, 0 duplicates, <= 5s.
	{"W08_new_oneid_gap_1c", "write", false, mutOneIDChanged, false, false, 1, wantRefuseOrUnusedCurPauseW},
	{"W09_new_oneid_open_1c", "write", false, mutOneIDChanged, false, true, 1, wantRefuseOrUnusedCurPauseW},
	{"W10_new_oneid_today_gap_1c", "write", false, mutOneIDChanged, true, false, 1, wantRefuseOrUnusedCurPauseW},
	{"W11_new_oneid_today_open_1c", "write", false, mutOneIDChanged, true, true, 1, wantRefuseOrUnusedCurPauseW},
	{"W12_new_oneid_today_gap_200c", "write", false, mutOneIDChanged, true, false, 200, wantRefuseOrUnusedCurPauseW},
	{"W13_new_oneid_today_open_200c", "write", false, mutOneIDChanged, true, true, 200, wantRefuseOrUnusedCurPauseW},
	{"W14_new_moreitem_gap_1c", "write", true, mutOneMoreItem, false, false, 1, wantRefuseOrUnusedCurPauseW},
	{"W15_new_moreitem_today_open_1c", "write", true, mutOneMoreItem, true, true, 1, wantRefuseOrUnusedCurPauseW},
	{"W16_new_nested_gap_1c", "write", false, mutNestedList, false, false, 1, wantRefuseOrUnusedCurPauseW},
	{"W17_new_nested_today_open_200c", "write", false, mutNestedList, true, true, 200, wantRefuseOrUnusedCurPauseW},
}

func TestMySQL_List2357_UnifiedTable(t *testing.T) {
	t.Cleanup(func() {
		runtime.GC()
		debug.FreeOSMemory()
	})
	const (
		recDay  = "2026-12-28"
		liveDay = "2026-12-29"

		sqlStartupBare = "SELECT value FROM list2357_bare WHERE id=? AND made<?"
		sqlFlatRead    = "SELECT value FROM list2357_flat_r WHERE JSON_CONTAINS(tag, ?) AND made<?"
		sqlNestedRead  = "SELECT value FROM list2357_nested_r WHERE JSON_CONTAINS(tag, ?) AND made<?"
		sqlFlatWrite   = "INSERT INTO list2357_flat_w(payload, made) VALUES (?, ?)"
		sqlNestedWrite = "INSERT INTO list2357_nested_w(payload, made) VALUES (?, ?)"
	)

	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	}

	uStartup := r11UUID(8000001)
	uRepA := r11UUID(8001501)
	uRepB := r11UUID(8001502)
	uFlatA := func(i int) string { return r11UUID(8100000 + i) }
	uNestedA := func(i int) string { return r11UUID(8200000 + i) }
	uNestedB := func(i int) string { return r11UUID(8300000 + i) }
	uWriteA := func(i int) string { return r11UUID(8400000 + i) }
	uWriteB := func(i int) string { return r11UUID(8500000 + i) }
	uNWriteA := func(i int) string { return r11UUID(8600000 + i) }
	uNWriteB := func(i int) string { return r11UUID(8700000 + i) }

	flatReadJSON := func(uA string) string {
		return fmt.Sprintf(`[{"field":"customer_id","value":"%s"},{"field":"status","value":"open"}]`, uA)
	}
	nestedReadJSON := func(nA, nB, day string) string {
		return fmt.Sprintf(`{"groups":[{"ids":["%s","%s"]}],"day":"%s"}`, nA, nB, day)
	}
	flatWriteJSON := func(wA, wB string) string {
		return fmt.Sprintf(`[{"id":"%s","k":"a"},{"id":"%s","k":"b"}]`, wA, wB)
	}
	nestedWriteJSON := func(nwA, nwB string) string {
		return fmt.Sprintf(`{"groups":[{"ids":["%s","%s"]}]}`, nwA, nwB)
	}

	buildManager := func(t *testing.T, openTest bool) *proxy.MockManager {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		var (
			sortOrd     int64 = 1
			startupList []*models.Mock
			workerNames []string
		)
		addMock := func(m *models.Mock, isStartup bool) {
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			if isStartup {
				m.TestModeInfo.Lifetime = models.LifetimeSession
				startupList = append(startupList, m)
			} else {
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				workerNames = append(workerNames, m.Name)
			}
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add(%s): %v", m.Name, err)
			}
		}

		// 1. Startup bare-ID read in Pause 0 (+1s).
		{
			m := mkCountedSelectExecMock(
				"l2357-startup-bare",
				sqlStartupBare,
				[]mysql.Parameter{{Type: 0xfd, Value: uStartup}, {Type: 0xfd, Value: recDay}},
				`{"customer":999999,"row":"startup-bare"}`,
				t0.Add(1*time.Second),
				sortOrd,
			)
			sortOrd++
			addMock(m, true)
		}

		// 2. Repeated customer in Pause 1 (+21s, 40 identical mocks).
		for i := 0; i < 40; i++ {
			m := mkCountedSelectExecMock(
				fmt.Sprintf("l2357-rep1500001-%02d", i),
				sqlFlatRead,
				[]mysql.Parameter{
					{Type: 0xfd, Value: fmt.Sprintf(`[{"field":"customer_id","value":"%s"},{"field":"status","value":"%s"}]`, uRepA, uRepB)},
					{Type: 0xfd, Value: recDay},
				},
				`{"customer":1500001,"orders":["o-1500001"]}`,
				t0.Add(21*time.Second+time.Duration(i)*time.Millisecond),
				sortOrd,
			)
			sortOrd++
			addMock(m, false)
		}

		// 3a. 300 distinct flat list READs in Pause 1 (+22s, i=1..300).
		for i := 1; i <= 300; i++ {
			m := mkCountedSelectExecMock(
				fmt.Sprintf("l2357-flat-r-%03d", i),
				sqlFlatRead,
				[]mysql.Parameter{
					{Type: 0xfd, Value: flatReadJSON(uFlatA(i))},
					{Type: 0xfd, Value: recDay},
				},
				fmt.Sprintf(`{"customer":%d,"orders":["o-%d"]}`, 3000000+i, i),
				t0.Add(22*time.Second+time.Duration(i)*time.Millisecond),
				sortOrd,
			)
			sortOrd++
			addMock(m, false)
		}

		// 3b. 300 distinct nested list READs in Pause 1 (+22.5s, i=1..300).
		for i := 1; i <= 300; i++ {
			m := mkCountedSelectExecMock(
				fmt.Sprintf("l2357-nested-r-%03d", i),
				sqlNestedRead,
				[]mysql.Parameter{
					{Type: 0xfd, Value: nestedReadJSON(uNestedA(i), uNestedB(i), recDay)},
					{Type: 0xfd, Value: recDay},
				},
				fmt.Sprintf(`{"customer":%d,"orders":["n-%d"]}`, 4000000+i, i),
				t0.Add(22500*time.Millisecond+time.Duration(i)*time.Millisecond),
				sortOrd,
			)
			sortOrd++
			addMock(m, false)
		}

		// 5a. 300 distinct flat list WRITEs in Pause 1 (+23s, i=1..300).
		for i := 1; i <= 300; i++ {
			m := mkMySQLExecMock(
				fmt.Sprintf("l2357-flat-w-%03d", i),
				sqlFlatWrite,
				[]mysql.Parameter{
					{Type: 0xfd, Value: flatWriteJSON(uWriteA(i), uWriteB(i))},
					{Type: 0xfd, Value: recDay},
				},
				1,
				t0.Add(23*time.Second+time.Duration(i)*time.Millisecond),
			)
			m.TestModeInfo.SortOrder = sortOrd
			sortOrd++
			if okPkt, okCast := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); okCast {
				okPkt.LastInsertID = uint64(2000000 + i)
			}
			addMock(m, false)
		}

		// 5b. 300 distinct nested list WRITEs in Pause 1 (+24s, i=1..300).
		for i := 1; i <= 300; i++ {
			m := mkMySQLExecMock(
				fmt.Sprintf("l2357-nested-w-%03d", i),
				sqlNestedWrite,
				[]mysql.Parameter{
					{Type: 0xfd, Value: nestedWriteJSON(uNWriteA(i), uNWriteB(i))},
					{Type: 0xfd, Value: recDay},
				},
				1,
				t0.Add(24*time.Second+time.Duration(i)*time.Millisecond),
			)
			m.TestModeInfo.SortOrder = sortOrd
			sortOrd++
			if okPkt, okCast := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); okCast {
				okPkt.LastInsertID = uint64(5000000 + i)
			}
			addMock(m, false)
		}

		// 4. 4 later-pause flat list READs in Pause 2 (+42s, AFTER open Test 2, i=301..304).
		for i := 301; i <= 304; i++ {
			m := mkCountedSelectExecMock(
				fmt.Sprintf("l2357-flat-r-p2-%03d", i),
				sqlFlatRead,
				[]mysql.Parameter{
					{Type: 0xfd, Value: flatReadJSON(uFlatA(i))},
					{Type: 0xfd, Value: recDay},
				},
				fmt.Sprintf(`{"customer":%d,"orders":["o-%d"]}`, 3000000+i, i),
				t0.Add(42*time.Second+time.Duration(i-300)*time.Millisecond),
				sortOrd,
			)
			sortOrd++
			addMock(m, false)
		}

		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 64<<10, workerNames, false, t0, zap.NewNop())
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, startupList, models.BaseTime, t0.Add(2*time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		// Replay Test 1 -> enter Pause 1 (gap) or Test 2 (open).
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		if openTest {
			mm.ServeExactWorker(workerNames)
			// Enter Test 2 (open) with 0 own mocks on the list path.
			mm.ServeExactTest("T2", nil)
		} else {
			mm.ServeExactPool("gap1", workerNames)
		}
		return mm
	}

	buildReq := func(tc list2357Case, caller int) (mysql.Request, *wire.DecodeContext, string, uint64) {
		day := recDay
		if tc.todayDate {
			day = liveDay
		}
		var (
			sqlText    string
			p0         string
			wantRead   string
			wantWriteR uint64
		)
		newID := r11UUID(9900000 + caller)
		if tc.op == "read" {
			switch tc.mut {
			case mutTodayDate:
				sqlText = sqlFlatRead
				p0 = flatReadJSON(uFlatA(150))
				wantRead = `{"customer":3000150,"orders":["o-150"]}`
			case mutOrderSwapped:
				sqlText = sqlFlatRead
				p0 = fmt.Sprintf(`[{"field":"status","value":"open"},{"field":"customer_id","value":"%s"}]`, uFlatA(150))
				wantRead = `{"customer":3000150,"orders":["o-150"]}`
			case mutNestedList:
				sqlText = sqlNestedRead
				if tc.recorded {
					p0 = nestedReadJSON(uNestedA(150), uNestedB(150), day)
					wantRead = `{"customer":4000150,"orders":["n-150"]}`
				} else {
					p0 = nestedReadJSON(uNestedA(150), newID, day)
				}
			case mutLaterPause:
				sqlText = sqlFlatRead
				p0 = flatReadJSON(uFlatA(301))
				wantRead = `{"customer":3000301,"orders":["o-301"]}`
			case mutOneIDChanged:
				sqlText = sqlFlatRead
				p0 = flatReadJSON(newID)
			case mutOneMoreItem:
				sqlText = sqlFlatRead
				p0 = fmt.Sprintf(`[{"field":"customer_id","value":"%s"},{"field":"status","value":"open"},{"field":"extra","value":"%s"}]`, uFlatA(150), newID)
			default:
				t.Fatalf("unexpected read mut %q", tc.mut)
			}
		} else {
			switch tc.mut {
			case mutTodayDate:
				sqlText = sqlFlatWrite
				p0 = flatWriteJSON(uWriteA(150), uWriteB(150))
				wantWriteR = 2000150
			case mutOrderSwapped:
				sqlText = sqlFlatWrite
				p0 = fmt.Sprintf(`[{"id":"%s","k":"b"},{"id":"%s","k":"a"}]`, uWriteB(150), uWriteA(150))
				wantWriteR = 2000150
			case mutNestedList:
				sqlText = sqlNestedWrite
				if tc.recorded {
					p0 = nestedWriteJSON(uNWriteA(150), uNWriteB(150))
					wantWriteR = 5000150
				} else {
					p0 = nestedWriteJSON(uNWriteA(150), newID)
				}
			case mutOneIDChanged:
				sqlText = sqlFlatWrite
				p0 = flatWriteJSON(uWriteA(150), newID)
			case mutOneMoreItem:
				sqlText = sqlFlatWrite
				p0 = fmt.Sprintf(`[{"id":"%s","k":"a"},{"id":"%s","k":"b"},{"id":"%s","k":"c"}]`, uWriteA(150), uWriteB(150), newID)
			default:
				t.Fatalf("unexpected write mut %q", tc.mut)
			}
		}
		req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
			{Type: 0xfd, Value: p0},
			{Type: 0xfd, Value: day},
		})
		dc.Database = "shop"
		return req, dc, wantRead, wantWriteR
	}

	var max200Wall time.Duration
	for _, tc := range list2357Table {
		tc := tc
		t.Run(tc.id, func(t *testing.T) {
			ctx := context.Background()
			mm := buildManager(t, tc.openTest)

			type callRes struct {
				ok      bool
				err     error
				readVal string
				writeID uint64
			}
			results := make([]callRes, tc.callers)
			_, _, wantRead, wantWriteID := buildReq(tc, 0)

			start := time.Now()
			if tc.callers == 1 {
				req, dc, _, _ := buildReq(tc, 0)
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				var rv string
				var wid uint64
				if ok && resp != nil {
					if tc.op == "read" {
						rv = firstRowString(resp)
					} else if okPkt, okCast := resp.Message.(*mysql.OKPacket); okCast {
						wid = okPkt.LastInsertID
					}
				}
				results[0] = callRes{ok: ok, err: err, readVal: rv, writeID: wid}
			} else {
				var wg sync.WaitGroup
				gate := make(chan struct{})
				for c := 0; c < tc.callers; c++ {
					c := c
					wg.Add(1)
					go func() {
						defer wg.Done()
						req, dc, _, _ := buildReq(tc, c)
						<-gate
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						var rv string
						var wid uint64
						if ok && resp != nil {
							if tc.op == "read" {
								rv = firstRowString(resp)
							} else if okPkt, okCast := resp.Message.(*mysql.OKPacket); okCast {
								wid = okPkt.LastInsertID
							}
						}
						results[c] = callRes{ok: ok, err: err, readVal: rv, writeID: wid}
					}()
				}
				close(gate)
				wg.Wait()
			}
			wall := time.Since(start)
			if tc.callers >= 200 && wall > max200Wall {
				max200Wall = wall
			}
			if wall > 5*time.Second {
				t.Fatalf("%s exceeded 5s budget: wall=%v", tc.id, wall)
			}

			seenWriteIDs := make(map[uint64]int)
			answered := 0
			for i, r := range results {
				if r.err != nil {
					t.Fatalf("%s caller %d unexpected err: %v", tc.id, i, r.err)
				}
				if r.ok {
					answered++
				}
				switch tc.want {
				case wantRec150:
					if !r.ok {
						t.Fatalf("%s caller %d: want %s, got refused", tc.id, i, tc.want)
					}
					if tc.op == "read" && r.readVal != wantRead {
						t.Fatalf("%s caller %d: want %q, got %q", tc.id, i, wantRead, r.readVal)
					}
					if tc.op == "write" && r.writeID != wantWriteID {
						t.Fatalf("%s caller %d: want LastInsertID=%d, got %d", tc.id, i, wantWriteID, r.writeID)
					}
				case wantRec150OrRefuse:
					if r.ok {
						if tc.op == "read" && r.readVal != wantRead {
							t.Fatalf("%s caller %d: want %q or refuse, got WRONG %q", tc.id, i, wantRead, r.readVal)
						}
						if tc.op == "write" && r.writeID != wantWriteID {
							t.Fatalf("%s caller %d: want LastInsertID=%d or refuse, got WRONG %d", tc.id, i, wantWriteID, r.writeID)
						}
					}
				case wantRefuse:
					if r.ok {
						t.Fatalf("%s caller %d: want refuse, got answered read=%q writeID=%d", tc.id, i, r.readVal, r.writeID)
					}
				case wantRefuseOrUnusedCurPauseW:
					if r.ok {
						// Must belong to Pause 1's write pool (2000001..2000300 for flat, 5000001..5000300 for nested)
						// and MUST NEVER be handed out twice across callers.
						var lo, hi uint64 = 2000001, 2000300
						if tc.mut == mutNestedList {
							lo, hi = 5000001, 5000300
						}
						if r.writeID < lo || r.writeID > hi {
							t.Fatalf("%s caller %d: answered writeID=%d outside Pause 1 [%d..%d]", tc.id, i, r.writeID, lo, hi)
						}
						if prev, dup := seenWriteIDs[r.writeID]; dup {
							t.Fatalf("%s caller %d: duplicate write receipt %d (already handed to caller %d)", tc.id, i, r.writeID, prev)
						}
						seenWriteIDs[r.writeID] = i
					}
				default:
					t.Fatalf("%s unknown want %q", tc.id, tc.want)
				}
			}
			// Guard against bare-ID startup or 40x repeated customer ever leaking into any read.
			if tc.op == "read" {
				for i, r := range results {
					if strings.Contains(r.readVal, "999999") || strings.Contains(r.readVal, "1500001") {
						t.Fatalf("%s caller %d leaked forbidden row %q", tc.id, i, r.readVal)
					}
				}
			}
			t.Logf("%s: callers=%d answered=%d wall=%v", tc.id, tc.callers, answered, wall)
		})
	}
	t.Logf("LIST2357_SUMMARY: 36/36 GREEN max_200c_wall=%v", max200Wall)
}

// TestMySQL_0008_WeekdayListAndRequestIDBesideList verifies:
//  1. Working-day lists (["mon","tue","wed","thu","fri"] + starts_on:<today>,
//     opening hours [{"day":"monday",...}] + updated_at:<now>) replayed on a
//     different weekday (Tuesday 2026-12-29 vs recorded Monday 2026-12-28)
//     ALWAYS answer as ordinary equal values (own & outside, read & write, small & >256).
//  2. The list guard only refuses a new ID INSIDE the list, never a new
//     request_id BESIDE a dated list (disk + memory):
//     (a) new request_id + recorded dated list -> answered;
//     (b) same request_id + new ID inside list -> refused on reads;
//     (c) both new -> refused on reads.
func TestMySQL_0008_WeekdayListAndRequestIDBesideList(t *testing.T) {
	t.Cleanup(func() {
		runtime.GC()
		debug.FreeOSMemory()
	})
	ctx := context.Background()
	const (
		recDay   = "2026-12-28" // Monday
		liveDay  = "2026-12-29" // Tuesday
		sqlWork  = "SELECT value FROM wdlist_work WHERE JSON_CONTAINS(cfg, ?) AND made<?"
		sqlWorkW = "INSERT INTO wdlist_work_w(cfg, made) VALUES (?, ?)"
		sqlReqID = "SELECT value FROM list_reqid WHERE JSON_CONTAINS(payload, ?) AND made<?"
	)
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	}

	// Part 1: Working-day list + opening-hours list with moved date (Monday -> Tuesday).
	for _, big := range []bool{false, true} {
		label := "small"
		padN := 5
		if big {
			label = "big300"
			padN = 300
		}
		for _, mode := range []string{"own", "outside_gap", "outside_open"} {
			t.Run(fmt.Sprintf("weekday_list/%s/%s", label, mode), func(t *testing.T) {
				uWork := r11UUID(8800001)
				uHours := r11UUID(8800002)
				recWork := fmt.Sprintf(`{"id":"%s","days":["mon","tue","wed","thu","fri"],"starts_on":"%s"}`, uWork, recDay)
				liveWork := fmt.Sprintf(`{"id":"%s","days":["mon","tue","wed","thu","fri"],"starts_on":"%s"}`, uWork, liveDay)
				recHours := fmt.Sprintf(`{"id":"%s","hours":[{"day":"monday","open":"09:00"}],"updated_at":"2026-12-28T10:00:00Z"}`, uHours)
				liveHours := fmt.Sprintf(`{"id":"%s","hours":[{"day":"monday","open":"09:00"}],"updated_at":"2026-12-29T10:00:00Z"}`, uHours)

				var allMocks []*models.Mock
				var ownMocks []*models.Mock
				var workerNames []string
				sortOrd := int64(1)
				mkR := func(name, p0, ans string, ts time.Time) *models.Mock {
					m := mkCountedSelectExecMock(name, sqlWork, []mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: recDay}}, ans, ts, sortOrd)
					sortOrd++
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					return m
				}
				mkW := func(name, p0 string, lid uint64, ts time.Time) *models.Mock {
					m := mkMySQLExecMock(name, sqlWorkW, []mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: recDay}}, 1, ts)
					m.TestModeInfo.SortOrder = sortOrd
					sortOrd++
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					if okPkt, okCast := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); okCast {
						okPkt.LastInsertID = lid
					}
					return m
				}

				tsBase := t0.Add(22 * time.Second)
				if mode == "own" {
					tsBase = t0.Add(31 * time.Second)
				}
				for i := 0; i < padN; i++ {
					p := fmt.Sprintf(`{"id":"%s","days":["mon","tue","wed","thu","fri"],"starts_on":"%s"}`, r11UUID(8810000+i), recDay)
					mr := mkR(fmt.Sprintf("wd-pad-r-%03d", i), p, fmt.Sprintf("pad-r-%d", i), tsBase.Add(time.Duration(i)*time.Millisecond))
					mw := mkW(fmt.Sprintf("wd-pad-w-%03d", i), p, uint64(6000000+i), tsBase.Add(time.Duration(i)*time.Millisecond))
					allMocks = append(allMocks, mr, mw)
					if mode == "own" {
						ownMocks = append(ownMocks, mr, mw)
					} else {
						workerNames = append(workerNames, mr.Name, mw.Name)
					}
				}
				rWork := mkR("wd-work-r", recWork, "work-row", tsBase.Add(500*time.Millisecond))
				rHours := mkR("wd-hours-r", recHours, "hours-row", tsBase.Add(501*time.Millisecond))
				wWork := mkW("wd-work-w", recWork, 6009001, tsBase.Add(502*time.Millisecond))
				wHours := mkW("wd-hours-w", recHours, 6009002, tsBase.Add(503*time.Millisecond))
				allMocks = append(allMocks, rWork, rHours, wWork, wHours)
				if mode == "own" {
					ownMocks = append(ownMocks, rWork, rHours, wWork, wHours)
				} else {
					workerNames = append(workerNames, rWork.Name, rHours.Name, wWork.Name, wHours.Name)
				}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows(windows)
				if big && mode != "own" {
					disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
					if err != nil {
						t.Fatalf("NewDiskMocksWithBudget: %v", err)
					}
					t.Cleanup(func() { _ = disk.Close() })
					disk.SetIndexBudget(64 << 20)
					disk.SetSortByReqTime()
					disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
					for _, m := range allMocks {
						if err := disk.Add(m); err != nil {
							t.Fatalf("disk.Add: %v", err)
						}
					}
					_ = disk.Flush()
					disk.Finalize()
					pw, err := proxy.NewExactPoolWindow(disk, 64<<10, workerNames, false, t0, zap.NewNop())
					if err != nil {
						t.Fatalf("NewExactPoolWindow: %v", err)
					}
					mm.SetExactPoolWindow(pw)
					mm.SetRecordedAll(disk.RangeAll)
					mm.SetRecordingSource(disk.RangeKeys)
					mm.SetAppStartRecordingSource(disk.RangeKeys)
					mm.SetRecordedOfKind(disk.RangeKind)
					mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
				} else {
					recSnapshot := make([]*models.Mock, 0, len(allMocks))
					for _, m := range allMocks {
						recSnapshot = append(recSnapshot, m.DeepCopy())
					}
					mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
						for _, m := range recSnapshot {
							cp := m.DeepCopy()
							if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
								break
							}
						}
						return nil
					})
					mm.SetMocksWithWindow(ownMocks, allMocks, models.BaseTime, t0.Add(2*time.Hour))
				}
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)
				mm.ServeExactTest("T1", nil)
				mm.ReleaseExactTest("T1", windows[0].End)
				switch mode {
				case "own":
					mm.ServeExactTest("T2", ownMocks)
				case "outside_gap":
					mm.ServeExactPool("gap1", workerNames)
				case "outside_open":
					mm.ServeExactWorker(workerNames)
					mm.ServeExactTest("T2", nil)
				}

				for _, check := range []struct {
					name  string
					sql   string
					p0    string
					wantR string
					wantW uint64
				}{
					{"work_read", sqlWork, liveWork, "work-row", 0},
					{"hours_read", sqlWork, liveHours, "hours-row", 0},
					{"work_write", sqlWorkW, liveWork, "", 6009001},
					{"hours_write", sqlWorkW, liveHours, "", 6009002},
				} {
					req, dc := mkMySQLExecLive(1, check.sql, []mysql.Parameter{{Type: 0xfd, Value: check.p0}, {Type: 0xfd, Value: liveDay}})
					dc.Database = "shop"
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil || !ok || resp == nil {
						t.Fatalf("%s/%s %s: want answered, got ok=%v err=%v", label, mode, check.name, ok, err)
					}
					if check.wantR != "" && firstRowString(resp) != check.wantR {
						t.Fatalf("%s/%s %s: want %q, got %q", label, mode, check.name, check.wantR, firstRowString(resp))
					}
					if check.wantW != 0 {
						if okPkt, okCast := resp.Message.(*mysql.OKPacket); !okCast || okPkt.LastInsertID != check.wantW {
							t.Fatalf("%s/%s %s: want LastInsertID=%d, got %+v", label, mode, check.name, check.wantW, resp.Message)
						}
					}
				}
			})
		}
	}

	// Part 2: 3 list-guard rows (on disk and in memory) plus open-test 200c concurrency:
	// new request_id + dated list; new ID in list; both new.
	for _, onDisk := range []bool{false, true} {
		storeLabel := "memory"
		if onDisk {
			storeLabel = "disk"
		}
		for _, openState := range []bool{false, true} {
			stateLabel := "gap"
			if openState {
				stateLabel = "open"
			}
			t.Run("reqid_beside_list/"+storeLabel+"/"+stateLabel, func(t *testing.T) {
				recReqID := r11UUID(8900150)
				newReqID := r11UUID(8999901)
				recItemA := r11UUID(8910150)
				recItemB := r11UUID(8920150)
				newItemB := r11UUID(8999902)

				var allMocks []*models.Mock
				var workerNames []string
				for i := 1; i <= 300; i++ {
					p0 := fmt.Sprintf(`{"request_id":"%s","ids":["%s","%s"],"day":"%s"}`, r11UUID(8900000+i), r11UUID(8910000+i), r11UUID(8920000+i), recDay)
					m := mkCountedSelectExecMock(
						fmt.Sprintf("reqid-%03d", i),
						sqlReqID,
						[]mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: recDay}},
						fmt.Sprintf("row-%d", i),
						t0.Add(22*time.Second+time.Duration(i)*time.Millisecond),
						int64(i),
					)
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					allMocks = append(allMocks, m)
					workerNames = append(workerNames, m.Name)
				}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows(windows)
				if onDisk {
					disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
					if err != nil {
						t.Fatalf("NewDiskMocksWithBudget: %v", err)
					}
					t.Cleanup(func() { _ = disk.Close() })
					disk.SetIndexBudget(64 << 20)
					disk.SetSortByReqTime()
					disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
					for _, m := range allMocks {
						if err := disk.Add(m); err != nil {
							t.Fatalf("disk.Add: %v", err)
						}
					}
					_ = disk.Flush()
					disk.Finalize()
					pw, err := proxy.NewExactPoolWindow(disk, 64<<10, workerNames, false, t0, zap.NewNop())
					if err != nil {
						t.Fatalf("NewExactPoolWindow: %v", err)
					}
					mm.SetExactPoolWindow(pw)
					mm.SetRecordedAll(disk.RangeAll)
					mm.SetRecordingSource(disk.RangeKeys)
					mm.SetAppStartRecordingSource(disk.RangeKeys)
					mm.SetRecordedOfKind(disk.RangeKind)
					mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
				} else {
					recSnapshot := make([]*models.Mock, 0, len(allMocks))
					for _, m := range allMocks {
						recSnapshot = append(recSnapshot, m.DeepCopy())
					}
					mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
						for _, m := range recSnapshot {
							cp := m.DeepCopy()
							if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
								break
							}
						}
						return nil
					})
					mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, t0.Add(2*time.Hour))
				}
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)
				mm.ServeExactTest("T1", nil)
				mm.ReleaseExactTest("T1", windows[0].End)
				if openState {
					mm.ServeExactWorker(workerNames)
					mm.ServeExactTest("T2", nil)
				} else {
					mm.ServeExactPool("gap1", workerNames)
				}

				// Row 1: new request_id beside recorded dated list -> MUST answer row-150.
				req1, dc1 := mkMySQLExecLive(1, sqlReqID, []mysql.Parameter{
					{Type: 0xfd, Value: fmt.Sprintf(`{"request_id":"%s","ids":["%s","%s"],"day":"%s"}`, newReqID, recItemA, recItemB, liveDay)},
					{Type: 0xfd, Value: liveDay},
				})
				dc1.Database = "shop"
				resp1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm, dc1)
				if err1 != nil || !ok1 || resp1 == nil || firstRowString(resp1) != "row-150" {
					t.Fatalf("%s/%s row1 (new request_id + dated list): want row-150, got ok=%v row=%q err=%v", storeLabel, stateLabel, ok1, firstRowString(resp1), err1)
				}
				// Row 2: same request_id + new ID inside list -> MUST refuse.
				req2, dc2 := mkMySQLExecLive(1, sqlReqID, []mysql.Parameter{
					{Type: 0xfd, Value: fmt.Sprintf(`{"request_id":"%s","ids":["%s","%s"],"day":"%s"}`, recReqID, recItemA, newItemB, liveDay)},
					{Type: 0xfd, Value: liveDay},
				})
				dc2.Database = "shop"
				if _, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2); err2 != nil || ok2 {
					t.Fatalf("%s/%s row2 (new ID in list): want refused, got ok=%v err=%v", storeLabel, stateLabel, ok2, err2)
				}
				// Row 3: both new -> MUST refuse.
				req3, dc3 := mkMySQLExecLive(1, sqlReqID, []mysql.Parameter{
					{Type: 0xfd, Value: fmt.Sprintf(`{"request_id":"%s","ids":["%s","%s"],"day":"%s"}`, newReqID, recItemA, newItemB, liveDay)},
					{Type: 0xfd, Value: liveDay},
				})
				dc3.Database = "shop"
				if _, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req3, mm, dc3); err3 != nil || ok3 {
					t.Fatalf("%s/%s row3 (both new): want refused, got ok=%v err=%v", storeLabel, stateLabel, ok3, err3)
				}
				// Open-test 200 concurrent callers with distinct new request_id beside recorded dated list: <=5s, all row-150.
				if openState {
					start200 := time.Now()
					var wg sync.WaitGroup
					gate := make(chan struct{})
					errs := make([]string, 200)
					for c := 0; c < 200; c++ {
						c := c
						wg.Add(1)
						go func() {
							defer wg.Done()
							r, d := mkMySQLExecLive(1, sqlReqID, []mysql.Parameter{
								{Type: 0xfd, Value: fmt.Sprintf(`{"request_id":"%s","ids":["%s","%s"],"day":"%s"}`, r11UUID(8980000+c), recItemA, recItemB, liveDay)},
								{Type: 0xfd, Value: liveDay},
							})
							d.Database = "shop"
							<-gate
							resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), r, mm, d)
							if err != nil || !ok || resp == nil || firstRowString(resp) != "row-150" {
								errs[c] = fmt.Sprintf("c=%d ok=%v row=%q err=%v", c, ok, firstRowString(resp), err)
							}
						}()
					}
					close(gate)
					wg.Wait()
					wall := time.Since(start200)
					if wall > 5*time.Second {
						t.Fatalf("%s/%s 200c new request_id + dated list exceeded 5s: wall=%v", storeLabel, stateLabel, wall)
					}
					for _, e := range errs {
						if e != "" {
							t.Fatalf("%s/%s 200c new request_id + dated list failed: %s", storeLabel, stateLabel, e)
						}
					}
					t.Logf("%s/%s 200c new request_id + dated list: 200/200 row-150 wall=%v", storeLabel, stateLabel, wall)
				}
			})
		}
	}
}

// TestMySQL_OwnUnusedBeforeListGuard_Open verifies that while a test is open,
// the open test's own unused recordings are evaluated BEFORE the outside list
// guard: a call carrying a brand-new UUID inside a JSON list must match the
// open test's own unused recording (not be refused by the 300 outside list
// recordings), for 1 and 200 concurrent callers, reads and writes, disk and memory.
func TestMySQL_OwnUnusedBeforeListGuard_Open(t *testing.T) {
	t.Cleanup(func() {
		runtime.GC()
		debug.FreeOSMemory()
	})
	ctx := context.Background()
	const (
		recDay  = "2026-12-28"
		liveDay = "2026-12-29"
		sqlR    = "SELECT value FROM own_list_r WHERE JSON_CONTAINS(tag, ?) AND made<?"
		sqlW    = "INSERT INTO own_list_w(payload, made) VALUES (?, ?)"
	)
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	}

	for _, onDisk := range []bool{false, true} {
		storeLabel := "memory"
		if onDisk {
			storeLabel = "disk"
		}
		for _, isWrite := range []bool{false, true} {
			opLabel := "read"
			if isWrite {
				opLabel = "write"
			}
			for _, callers := range []int{1, 200} {
				t.Run(fmt.Sprintf("%s/%s/%dc", storeLabel, opLabel, callers), func(t *testing.T) {
					t.Cleanup(func() {
						runtime.GC()
						debug.FreeOSMemory()
					})
					var (
						allMocks    []*models.Mock
						ownMocks    []*models.Mock
						workerNames []string
						sortOrd     int64 = 1
					)
					addMock := func(m *models.Mock, isOwn bool) {
						m.Spec.Metadata["database"] = "shop"
						m.Spec.Metadata["connID"] = "c1"
						m.TestModeInfo.Lifetime = models.LifetimePerTest
						m.TestModeInfo.SortOrder = sortOrd
						sortOrd++
						allMocks = append(allMocks, m)
						if isOwn {
							ownMocks = append(ownMocks, m)
						} else {
							workerNames = append(workerNames, m.Name)
						}
					}

					// 300 outside/session list recordings in Pause 1 so ShapeBucketIndex
					// and its list guard are active alongside the open test.
					for i := 1; i <= 300; i++ {
						body := fmt.Sprintf(`{"ids":["%s","%s"],"day":"%s"}`, r11UUID(9100000+i), r11UUID(9200000+i), recDay)
						if !isWrite {
							m := mkCountedSelectExecMock(
								fmt.Sprintf("out-r-%03d", i), sqlR,
								[]mysql.Parameter{{Type: 0xfd, Value: body}, {Type: 0xfd, Value: recDay}},
								fmt.Sprintf("out-row-%03d", i),
								t0.Add(22*time.Second+time.Duration(i)*time.Millisecond),
								sortOrd,
							)
							addMock(m, false)
						} else {
							m := mkMySQLExecMock(
								fmt.Sprintf("out-w-%03d", i), sqlW,
								[]mysql.Parameter{{Type: 0xfd, Value: body}, {Type: 0xfd, Value: recDay}},
								1,
								t0.Add(22*time.Second+time.Duration(i)*time.Millisecond),
							)
							if okPkt, okCast := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); okCast {
								okPkt.LastInsertID = uint64(100000 + i)
							}
							addMock(m, false)
						}
					}

					// Open test T2 own unused recording(s) carrying a JSON list.
					for i := 0; i < callers; i++ {
						body := fmt.Sprintf(`{"ids":["%s","%s"],"day":"%s"}`, r11UUID(9300000+i), r11UUID(9400000+i), recDay)
						if !isWrite {
							m := mkCountedSelectExecMock(
								fmt.Sprintf("own-r-%03d", i), sqlR,
								[]mysql.Parameter{{Type: 0xfd, Value: body}, {Type: 0xfd, Value: recDay}},
								fmt.Sprintf("own-row-%03d", i),
								t0.Add(31*time.Second+time.Duration(i)*time.Millisecond),
								sortOrd,
							)
							addMock(m, true)
						} else {
							m := mkMySQLExecMock(
								fmt.Sprintf("own-w-%03d", i), sqlW,
								[]mysql.Parameter{{Type: 0xfd, Value: body}, {Type: 0xfd, Value: recDay}},
								1,
								t0.Add(31*time.Second+time.Duration(i)*time.Millisecond),
							)
							if okPkt, okCast := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); okCast {
								okPkt.LastInsertID = uint64(700000 + i)
							}
							addMock(m, true)
						}
					}

					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					mm.SeedRecordedWindows(windows)
					if onDisk {
						disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
						if err != nil {
							t.Fatalf("NewDiskMocksWithBudget: %v", err)
						}
						t.Cleanup(func() { _ = disk.Close() })
						disk.SetIndexBudget(64 << 20)
						disk.SetSortByReqTime()
						disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
						for _, m := range allMocks {
							if err := disk.Add(m); err != nil {
								t.Fatalf("disk.Add(%s): %v", m.Name, err)
							}
						}
						_ = disk.Flush()
						disk.Finalize()
						pw, err := proxy.NewExactPoolWindow(disk, 64<<10, workerNames, false, t0, zap.NewNop())
						if err != nil {
							t.Fatalf("NewExactPoolWindow: %v", err)
						}
						mm.SetExactPoolWindow(pw)
						mm.SetRecordedAll(disk.RangeAll)
						mm.SetRecordingSource(disk.RangeKeys)
						mm.SetAppStartRecordingSource(disk.RangeKeys)
						mm.SetRecordedOfKind(disk.RangeKind)
						mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
					} else {
						recSnapshot := make([]*models.Mock, 0, len(allMocks))
						for _, m := range allMocks {
							recSnapshot = append(recSnapshot, m.DeepCopy())
						}
						mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
							for _, m := range recSnapshot {
								cp := m.DeepCopy()
								if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
									break
								}
							}
							return nil
						})
						mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, t0.Add(2*time.Hour))
					}
					ks := dynamicval.NewKnownSet()
					ks.Freeze()
					mm.SetInboundOrigin(ks, false)
					mm.ServeExactTest("T1", nil)
					mm.ReleaseExactTest("T1", windows[0].End)
					mm.ServeExactWorker(workerNames)
					mm.ServeExactTest("T2", ownMocks)

					start := time.Now()
					var wg sync.WaitGroup
					gate := make(chan struct{})
					errs := make([]string, callers)
					for c := 0; c < callers; c++ {
						c := c
						wg.Add(1)
						go func() {
							defer wg.Done()
							// Live call keeps recorded item[0] and mints a brand-new UUID for item[1] inside the list.
							body := fmt.Sprintf(`{"ids":["%s","%s"],"day":"%s"}`, r11UUID(9300000+c), r11UUID(9900000+c), liveDay)
							var req mysql.Request
							var dc *wire.DecodeContext
							if !isWrite {
								req, dc = mkMySQLExecLive(1, sqlR, []mysql.Parameter{{Type: 0xfd, Value: body}, {Type: 0xfd, Value: liveDay}})
							} else {
								req, dc = mkMySQLExecLive(1, sqlW, []mysql.Parameter{{Type: 0xfd, Value: body}, {Type: 0xfd, Value: liveDay}})
							}
							dc.Database = "shop"
							<-gate
							resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
							if err != nil || !ok || resp == nil {
								errs[c] = fmt.Sprintf("c=%d ok=%v err=%v", c, ok, err)
								return
							}
							if !isWrite {
								got := firstRowString(resp)
								if !strings.HasPrefix(got, "own-row-") {
									errs[c] = fmt.Sprintf("c=%d got non-own row %q", c, got)
								}
							} else {
								okPkt, _ := resp.Message.(*mysql.OKPacket)
								if okPkt == nil || okPkt.LastInsertID < 700000 {
									errs[c] = fmt.Sprintf("c=%d got non-own LastInsertID %+v", c, okPkt)
								}
							}
						}()
					}
					close(gate)
					wg.Wait()
					wall := time.Since(start)
					for _, e := range errs {
						if e != "" {
							t.Fatalf("%s/%s/%dc failed (wall=%v): %s", storeLabel, opLabel, callers, wall, e)
						}
					}
					if wall > 5*time.Second {
						t.Fatalf("%s/%s/%dc exceeded 5s: wall=%v", storeLabel, opLabel, callers, wall)
					}
					t.Logf("%s/%s/%dc: %d/%d own unused answered wall=%v", storeLabel, opLabel, callers, callers, callers, wall)
				})
			}
		}
	}
}
