package generic_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type listMutation string

const (
	mutOneIDChanged listMutation = "one_id_changed" // 2-item list, 1 of 2 IDs changed to brand-new UUID
	mutTodayDate    listMutation = "today_date"     // recorded #150 or new ID, date moved 2026-12-28 -> 2026-12-29
	mutOrderSwapped listMutation = "order_swapped"  // 2-item list [B, A] instead of recorded [A, B]
	mutOneMoreItem  listMutation = "one_more_item"  // 3-item list [A, B, C] vs recorded 2-item [A, B]
	mutNestedList   listMutation = "nested_list"    // {"groups":[{"ids":["<id1>","<id2>"]}]}
	mutLaterPause   listMutation = "later_pause"    // Pause-2 recorded ID asked while Test 2 is open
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
	todayDate bool         // true = 2026-12-29, false = 2026-12-28 (or no date on writes)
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
	// refuse OR unused recording of present/just-ended pause, once each, 0 duplicates, <= 5s.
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

func TestList2357Table_GenericAndSQLServer(t *testing.T) {
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	recDay := "2026-12-28"
	liveDay := "2026-12-29"

	type protoAdapter struct {
		name              string
		mkStartupRead     func(u, day string) []byte
		mkFlatRead        func(uA, uB, extra, day string, swapped bool) []byte
		mkNestedRead      func(uA, uB, day string) []byte
		mkFlatWrite       func(uA, uB, extra, day string, swapped bool) []byte
		mkNestedWrite     func(uA, uB, day string) []byte
		mkReadAns         func(cust int) []byte
		mkWriteAns        func(prefix string, num int) []byte
		validCurPauseResp func(resp string, nested bool) bool
	}

	genericAdapter := protoAdapter{
		name: "generic",
		mkStartupRead: func(u, day string) []byte {
			return []byte(fmt.Sprintf("READ own %s %s\n", u, day))
		},
		mkFlatRead: func(uA, uB, extra, day string, swapped bool) []byte {
			a := fmt.Sprintf(`{"field":"customer_id","value":%q}`, uA)
			b := fmt.Sprintf(`{"field":"alt_id","value":%q}`, uB)
			items := a + "," + b
			if swapped {
				items = b + "," + a
			}
			if extra != "" {
				items += "," + fmt.Sprintf(`{"field":"extra","value":%q}`, extra)
			}
			return []byte(fmt.Sprintf("READ own {\"filters\":[%s]} %s\n", items, day))
		},
		mkNestedRead: func(uA, uB, day string) []byte {
			return []byte(fmt.Sprintf("READ own {\"groups\":[{\"ids\":[%q,%q]}]} %s\n", uA, uB, day))
		},
		mkFlatWrite: func(uA, uB, extra, day string, swapped bool) []byte {
			a := fmt.Sprintf(`{"id":%q,"k":"a"}`, uA)
			b := fmt.Sprintf(`{"id":%q,"k":"b"}`, uB)
			items := a + "," + b
			if swapped {
				items = b + "," + a
			}
			if extra != "" {
				items += "," + fmt.Sprintf(`{"id":%q,"k":"c"}`, extra)
			}
			return []byte(fmt.Sprintf("WRITE order {\"lines\":[%s],\"day\":%q}\n", items, day))
		},
		mkNestedWrite: func(uA, uB, day string) []byte {
			return []byte(fmt.Sprintf("WRITE order {\"groups\":[{\"ids\":[%q,%q]}],\"day\":%q}\n", uA, uB, day))
		},
		mkReadAns: func(cust int) []byte {
			return []byte(fmt.Sprintf(`{"customer":%d,"orders":["o-%d"]}`+"\n", cust, cust))
		},
		mkWriteAns: func(prefix string, num int) []byte {
			return []byte(fmt.Sprintf(`{"reservation_id":"%s-%d"}`+"\n", prefix, num))
		},
		validCurPauseResp: func(resp string, nested bool) bool {
			pref := `{"reservation_id":"res-`
			if nested {
				pref = `{"reservation_id":"nres-`
			}
			if !strings.HasPrefix(resp, pref) {
				return false
			}
			rest := strings.TrimPrefix(resp, pref)
			idx := strings.IndexByte(rest, '"')
			if idx <= 0 {
				return false
			}
			n, err := strconv.Atoi(rest[:idx])
			return err == nil && n >= 2000001 && n <= 2000300
		},
	}

	sqlServerAdapter := protoAdapter{
		name: "mssql",
		mkStartupRead: func(u, day string) []byte {
			return buildTDSPauseRPC(
				"SELECT value FROM own WHERE id = @p1 AND made = @p2",
				"@p1 nvarchar(64),@p2 nvarchar(16)",
				[]string{"@p1", "@p2"},
				[]string{u, day},
			)
		},
		mkFlatRead: func(uA, uB, extra, day string, swapped bool) []byte {
			a := fmt.Sprintf(`{"field":"customer_id","value":%q}`, uA)
			b := fmt.Sprintf(`{"field":"alt_id","value":%q}`, uB)
			items := a + "," + b
			if swapped {
				items = b + "," + a
			}
			if extra != "" {
				items += "," + fmt.Sprintf(`{"field":"extra","value":%q}`, extra)
			}
			body := fmt.Sprintf(`{"filters":[%s]}`, items)
			return buildTDSPauseRPC(
				fmt.Sprintf("SELECT o.value FROM own o JOIN OPENJSON(@p1, '$.filters') WITH (field NVARCHAR(32), value NVARCHAR(64)) f ON o.id = f.value WHERE '%s' = @p2", day),
				"@p1 nvarchar(4000),@p2 nvarchar(16)",
				[]string{"@p1", "@p2"},
				[]string{body, day},
			)
		},
		mkNestedRead: func(uA, uB, day string) []byte {
			body := fmt.Sprintf(`{"groups":[{"ids":[%q,%q]}]}`, uA, uB)
			return buildTDSPauseRPC(
				fmt.Sprintf("SELECT o.value FROM own o JOIN OPENJSON(@p1, '$.groups') g ON 1=1 WHERE '%s' = @p2", day),
				"@p1 nvarchar(4000),@p2 nvarchar(16)",
				[]string{"@p1", "@p2"},
				[]string{body, day},
			)
		},
		mkFlatWrite: func(uA, uB, extra, day string, swapped bool) []byte {
			a := fmt.Sprintf(`{"id":%q,"k":"a"}`, uA)
			b := fmt.Sprintf(`{"id":%q,"k":"b"}`, uB)
			items := a + "," + b
			if swapped {
				items = b + "," + a
			}
			if extra != "" {
				items += "," + fmt.Sprintf(`{"id":%q,"k":"c"}`, extra)
			}
			body := fmt.Sprintf(`{"lines":[%s]}`, items)
			return buildTDSPauseRPC(
				fmt.Sprintf("INSERT INTO orders(body) OUTPUT INSERTED.no SELECT @p1 WHERE '%s' = @p2", day),
				"@p1 nvarchar(4000),@p2 nvarchar(16)",
				[]string{"@p1", "@p2"},
				[]string{body, day},
			)
		},
		mkNestedWrite: func(uA, uB, day string) []byte {
			body := fmt.Sprintf(`{"groups":[{"ids":[%q,%q]}]}`, uA, uB)
			return buildTDSPauseRPC(
				fmt.Sprintf("INSERT INTO nested_orders(body) OUTPUT INSERTED.no SELECT @p1 WHERE '%s' = @p2", day),
				"@p1 nvarchar(4000),@p2 nvarchar(16)",
				[]string{"@p1", "@p2"},
				[]string{body, day},
			)
		},
		mkReadAns: func(cust int) []byte {
			return []byte(fmt.Sprintf(`{"customer":%d,"orders":["o-%d"]}`, cust, cust))
		},
		mkWriteAns: func(prefix string, num int) []byte {
			return []byte(fmt.Sprintf(`{"reservation_id":"%s-%d"}`, prefix, num))
		},
		validCurPauseResp: func(resp string, nested bool) bool {
			pref := `{"reservation_id":"res-`
			if nested {
				pref = `{"reservation_id":"nres-`
			}
			if !strings.HasPrefix(resp, pref) {
				return false
			}
			rest := strings.TrimPrefix(resp, pref)
			idx := strings.IndexByte(rest, '"')
			if idx <= 0 {
				return false
			}
			n, err := strconv.Atoi(rest[:idx])
			return err == nil && n >= 2000001 && n <= 2000300
		},
	}

	for _, ad := range []protoAdapter{genericAdapter, sqlServerAdapter} {
		ad := ad
		t.Run(ad.name, func(t *testing.T) {
			buildEnv := func(t *testing.T, tc list2357Case) *proxy.MockManager {
				t.Helper()
				pool := make([]*models.Mock, 0, 360)
				// 1. Startup bare-ID read at Pause 0 (+1s).
				pool = append(pool, mkFinalReviewBinMock(
					"list2357-startup-bare",
					ad.mkStartupRead(makeShapeMatrixUUID("99999900", 1), recDay),
					[]byte(`{"customer":999999,"row":"startup-bare"}`),
					recTS.Add(1*time.Second),
					models.LifetimeSession,
				))
				if tc.op == "read" {
					if tc.mut == mutNestedList {
						for i := 1; i <= 300; i++ {
							pool = append(pool, mkFinalReviewBinMock(
								fmt.Sprintf("list2357-nr-%04d", i),
								ad.mkNestedRead(makeShapeMatrixUUID("40000001", i), makeShapeMatrixUUID("40000002", i), recDay),
								ad.mkReadAns(4000000+i),
								recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
								models.LifetimeSession,
							))
						}
					} else {
						// 40 copies of customer 1500001 in Pause 1 (+21s).
						for i := 0; i < 40; i++ {
							pool = append(pool, mkFinalReviewBinMock(
								fmt.Sprintf("list2357-r1500001-%02d", i),
								ad.mkFlatRead(makeShapeMatrixUUID("15000011", 1), makeShapeMatrixUUID("15000012", 1), "", recDay, false),
								ad.mkReadAns(1500001),
								recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond),
								models.LifetimeSession,
							))
						}
						// 300 distinct Pause-1 list reads (+22s).
						for i := 1; i <= 300; i++ {
							pool = append(pool, mkFinalReviewBinMock(
								fmt.Sprintf("list2357-fr-%04d", i),
								ad.mkFlatRead(makeShapeMatrixUUID("30000001", i), makeShapeMatrixUUID("30000002", i), "", recDay, false),
								ad.mkReadAns(3000000+i),
								recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
								models.LifetimeSession,
							))
						}
						// 4 Pause-2 later-pause reads (+42s, after Test 2 at +30s..+40s).
						for i := 301; i <= 304; i++ {
							pool = append(pool, mkFinalReviewBinMock(
								fmt.Sprintf("list2357-lp-%04d", i),
								ad.mkFlatRead(makeShapeMatrixUUID("30000001", i), makeShapeMatrixUUID("30000002", i), "", recDay, false),
								ad.mkReadAns(3000000+i),
								recTS.Add(42*time.Second+time.Duration(i-300)*time.Millisecond),
								models.LifetimeSession,
							))
						}
					}
				} else {
					if tc.mut == mutNestedList {
						for i := 1; i <= 300; i++ {
							pool = append(pool, mkFinalReviewBinMock(
								fmt.Sprintf("list2357-nw-%04d", i),
								ad.mkNestedWrite(makeShapeMatrixUUID("50000001", i), makeShapeMatrixUUID("50000002", i), recDay),
								ad.mkWriteAns("nres", 2000000+i),
								recTS.Add(23*time.Second+time.Duration(i)*time.Millisecond),
								models.LifetimeSession,
							))
						}
					} else {
						for i := 1; i <= 300; i++ {
							pool = append(pool, mkFinalReviewBinMock(
								fmt.Sprintf("list2357-fw-%04d", i),
								ad.mkFlatWrite(makeShapeMatrixUUID("20000001", i), makeShapeMatrixUUID("20000002", i), "", recDay, false),
								ad.mkWriteAns("res", 2000000+i),
								recTS.Add(23*time.Second+time.Duration(i)*time.Millisecond),
								models.LifetimeSession,
							))
						}
					}
				}
				return setupGenericBareReceiptEnv(t, recTS, liveNow, pool, tc.openTest)
			}

			var max200Wall time.Duration
			for _, tc := range list2357Table {
				tc := tc
				t.Run(tc.id, func(t *testing.T) {
					mm := buildEnv(t, tc)
					ctx := context.Background()
					logger := zap.NewNop()
					day := recDay
					if tc.todayDate {
						day = liveDay
					}
					mkLive := func(caller int) []byte {
						if tc.op == "read" {
							switch tc.mut {
							case mutNestedList:
								if tc.recorded {
									return ad.mkNestedRead(makeShapeMatrixUUID("40000001", 150), makeShapeMatrixUUID("40000002", 150), day)
								}
								return ad.mkNestedRead(makeShapeMatrixUUID("40000001", 150), makeShapeMatrixUUID("99880001", caller+1), day)
							case mutLaterPause:
								return ad.mkFlatRead(makeShapeMatrixUUID("30000001", 301), makeShapeMatrixUUID("30000002", 301), "", day, false)
							case mutOrderSwapped:
								return ad.mkFlatRead(makeShapeMatrixUUID("30000001", 150), makeShapeMatrixUUID("30000002", 150), "", day, true)
							case mutOneMoreItem:
								return ad.mkFlatRead(makeShapeMatrixUUID("30000001", 150), makeShapeMatrixUUID("30000002", 150), makeShapeMatrixUUID("99770001", caller+1), day, false)
							case mutOneIDChanged:
								return ad.mkFlatRead(makeShapeMatrixUUID("30000001", 150), makeShapeMatrixUUID("99660001", caller+1), "", day, false)
							default: // mutTodayDate
								return ad.mkFlatRead(makeShapeMatrixUUID("30000001", 150), makeShapeMatrixUUID("30000002", 150), "", day, false)
							}
						}
						switch tc.mut {
						case mutNestedList:
							if tc.recorded {
								return ad.mkNestedWrite(makeShapeMatrixUUID("50000001", 150), makeShapeMatrixUUID("50000002", 150), day)
							}
							return ad.mkNestedWrite(makeShapeMatrixUUID("50000001", 150), makeShapeMatrixUUID("99550001", caller+1), day)
						case mutOrderSwapped:
							return ad.mkFlatWrite(makeShapeMatrixUUID("20000001", 150), makeShapeMatrixUUID("20000002", 150), "", day, true)
						case mutOneMoreItem:
							return ad.mkFlatWrite(makeShapeMatrixUUID("20000001", 150), makeShapeMatrixUUID("20000002", 150), makeShapeMatrixUUID("99440001", caller+1), day, false)
						case mutOneIDChanged:
							return ad.mkFlatWrite(makeShapeMatrixUUID("20000001", 150), makeShapeMatrixUUID("99330001", caller+1), "", day, false)
						default:
							return ad.mkFlatWrite(makeShapeMatrixUUID("20000001", 150), makeShapeMatrixUUID("20000002", 150), "", day, false)
						}
					}

					wantExact := ""
					if tc.op == "read" {
						switch tc.mut {
						case mutNestedList:
							wantExact = strings.TrimSpace(string(ad.mkReadAns(4000150)))
						case mutLaterPause:
							wantExact = strings.TrimSpace(string(ad.mkReadAns(3000301)))
						default:
							wantExact = strings.TrimSpace(string(ad.mkReadAns(3000150)))
						}
					} else {
						if tc.mut == mutNestedList {
							wantExact = strings.TrimSpace(string(ad.mkWriteAns("nres", 2000150)))
						} else {
							wantExact = strings.TrimSpace(string(ad.mkWriteAns("res", 2000150)))
						}
					}

					type callRes struct {
						ok  bool
						got string
						err error
					}
					results := make([]callRes, tc.callers)
					start := time.Now()
					if tc.callers == 1 {
						ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkLive(0)}, mm)
						results[0] = callRes{ok: ok, got: strings.TrimSpace(decodeGenericRespData(t, resp)), err: err}
					} else {
						var wg sync.WaitGroup
						startCh := make(chan struct{})
						for c := 0; c < tc.callers; c++ {
							wg.Add(1)
							go func(idx int) {
								defer wg.Done()
								<-startCh
								ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkLive(idx)}, mm)
								results[idx] = callRes{ok: ok, got: strings.TrimSpace(decodeGenericRespData(t, resp)), err: err}
							}(c)
						}
						close(startCh)
						wg.Wait()
					}
					wall := time.Since(start)
					if tc.callers == 200 && wall > max200Wall {
						max200Wall = wall
					}
					if wall > 5*time.Second {
						t.Fatalf("%s/%s exceeded 5s budget: wall=%v", ad.name, tc.id, wall)
					}

					seenWriteResp := make(map[string]int)
					for idx, r := range results {
						if r.err != nil {
							t.Fatalf("%s/%s caller %d err: %v", ad.name, tc.id, idx, r.err)
						}
						switch tc.want {
						case wantRec150:
							if !r.ok || r.got != wantExact {
								t.Fatalf("%s/%s caller %d: got ok=%v resp=%q, want %q", ad.name, tc.id, idx, r.ok, r.got, wantExact)
							}
						case wantRec150OrRefuse:
							if r.ok && r.got != wantExact {
								t.Fatalf("%s/%s caller %d: got wrong resp=%q, want %q or refuse", ad.name, tc.id, idx, r.got, wantExact)
							}
						case wantRefuse:
							if r.ok {
								t.Fatalf("%s/%s caller %d: MUST refuse, got %q", ad.name, tc.id, idx, r.got)
							}
						case wantRefuseOrUnusedCurPauseW:
							if !r.ok {
								continue
							}
							if !ad.validCurPauseResp(r.got, tc.mut == mutNestedList) {
								t.Fatalf("%s/%s caller %d: invalid non-cur-pause receipt %q", ad.name, tc.id, idx, r.got)
							}
							seenWriteResp[r.got]++
							if seenWriteResp[r.got] > 1 {
								t.Fatalf("%s/%s caller %d: duplicate write receipt %q", ad.name, tc.id, idx, r.got)
							}
						}
					}
				})
			}
			t.Logf("LIST2357 %s: 36/36 GREEN (max 200c wall %dms)", ad.name, max200Wall.Milliseconds())
		})
	}
}

// TestGenericAndTDS_WeekdayListAndRequestIDBesideList
// and
// - Group E (E01..E12): working-day lists & opening-hours lists + moved date
// across own/outside x read/write (bare receipt) x small (<=256)/big (>256)
// for both Generic and SQL Server.
// - Group F (F01..F08): >256 big set (300 mocks) with new outer request_id
// beside a dated list vs new ID inside list vs both new, in gap (1c) and
// open test (200 concurrent callers, <= 5s bar).
func TestGenericAndTDS_WeekdayListAndRequestIDBesideList(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	// Recorded Monday 2026-12-28; replayed Tuesday 2026-12-29.
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	type workdayListCase struct {
		id     string
		op     string // "read" | "write"
		kind   string // "workdays" | "opening_hours"
		ownRec bool   // true = open test's own recording; false = outside Pause 1 (gap)
		bigSet bool   // false = small (4); true = big (300)
	}
	groupE := []workdayListCase{
		{"E01_workdays_own_read_small", "read", "workdays", true, false},
		{"E02_workdays_own_read_big", "read", "workdays", true, true},
		{"E03_workdays_own_write_small", "write", "workdays", true, false},
		{"E04_workdays_own_write_big", "write", "workdays", true, true},
		{"E05_workdays_outside_read_small", "read", "workdays", false, false},
		{"E06_workdays_outside_read_big", "read", "workdays", false, true},
		{"E07_workdays_outside_write_small", "write", "workdays", false, false},
		{"E08_workdays_outside_write_big", "write", "workdays", false, true},
		{"E09_hours_own_read_small", "read", "opening_hours", true, false},
		{"E10_hours_own_write_big", "write", "opening_hours", true, true},
		{"E11_hours_outside_read_big", "read", "opening_hours", false, true},
		{"E12_hours_outside_write_small", "write", "opening_hours", false, false},
	}

	mkGroupEPayload := func(proto, op, kind, tag, day string) []byte {
		body := fmt.Sprintf(`{"tag":%q,"weekdays":["mon","tue","wed","thu","fri"],"starts_on":%q}`, tag, day)
		if kind == "opening_hours" {
			body = fmt.Sprintf(`{"tag":%q,"hours":[{"weekday":"monday","open":"09:00","close":"17:00"},{"weekday":"tuesday","open":"09:00","close":"17:00"}],"updated_at":"%sT09:00:00Z"}`, tag, day)
		}
		if proto == "generic" {
			verb := "READ sched "
			if op == "write" {
				verb = "WRITE sched "
			}
			return []byte(verb + body + "\n")
		}
		sqlText := "SELECT value FROM sched WHERE payload = @p1 AND starts_on = @p2"
		if op == "write" {
			sqlText = "INSERT INTO sched(payload, starts_on) VALUES (@p1, @p2)"
		}
		return buildTDSPauseRPC(sqlText, "@p1 nvarchar(4000),@p2 nvarchar(16)", []string{"@p1", "@p2"}, []string{body, day})
	}

	for _, proto := range []string{"generic", "mssql"} {
		proto := proto
		t.Run("GroupE_"+proto, func(t *testing.T) {
			for _, tc := range groupE {
				tc := tc
				t.Run(tc.id, func(t *testing.T) {
					n := 4
					targetIdx := 0
					if tc.bigSet {
						n = 300
						targetIdx = 150
					}
					ansBytes := []byte(`{"schedule_id":"sched-target"}` + "\n")
					if tc.op == "write" {
						ansBytes = []byte("OK\n")
					}
					t1Own := mkFinalReviewBinMock("e-t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
					var ownMocks, bgMocks []*models.Mock
					for i := 0; i < n; i++ {
						tag := fmt.Sprintf("sched-%04d", i)
						ans := ansBytes
						if tc.op == "read" && i != targetIdx {
							ans = []byte(fmt.Sprintf(`{"schedule_id":"sched-%04d"}`+"\n", i))
						}
						if tc.ownRec {
							ownMocks = append(ownMocks, mkFinalReviewBinMock(
								fmt.Sprintf("e-own-%04d", i),
								mkGroupEPayload(proto, tc.op, tc.kind, tag, "2026-12-28"),
								ans,
								recTS.Add(31*time.Second+time.Duration(i)*time.Millisecond),
								models.LifetimePerTest,
							))
						} else {
							bgMocks = append(bgMocks, mkFinalReviewBinMock(
								fmt.Sprintf("e-bg-%04d", i),
								mkGroupEPayload(proto, tc.op, tc.kind, tag, "2026-12-28"),
								ans,
								recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond),
								models.LifetimeSession,
							))
						}
					}
					if !tc.ownRec {
						ownMocks = []*models.Mock{mkFinalReviewBinMock("e-t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(35*time.Second), models.LifetimePerTest)}
					}
					mm := proxy.NewMockManager(nil, nil, logger)
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
					allOwn := append([]*models.Mock{t1Own}, ownMocks...)
					allMocks := append(append([]*models.Mock{}, allOwn...), bgMocks...)
					seedRecordedAllForTest(mm, allMocks)
					mm.SetMocksWithWindow(allOwn, bgMocks, models.BaseTime, recTS.Add(time.Hour))
					bgNames := make([]string, len(bgMocks))
					for i, m := range bgMocks {
						bgNames[i] = m.Name
					}
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					if tc.ownRec {
						mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
						mm.ServeExactTest("test-2", ownMocks)
					} else {
						mm.ServeExactPool("after-test-1", bgNames)
					}
					liveReq := mkGroupEPayload(proto, tc.op, tc.kind, fmt.Sprintf("sched-%04d", targetIdx), "2026-12-29")
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm)
					wantStr := strings.TrimSpace(string(ansBytes))
					gotStr := strings.TrimSpace(decodeGenericRespData(t, resp))
					if err != nil || !ok || gotStr != wantStr {
						t.Fatalf("00:08#1 %s/%s: MUST answer %q, got ok=%v resp=%q err=%v",
							proto, tc.id, wantStr, ok, gotStr, err)
					}
				})
			}
		})
	}

	type reqIDListGuardCase struct {
		id        string
		newReqID  bool
		newListID bool
		openTest  bool
		callers   int
		wantRef   bool
	}
	groupF := []reqIDListGuardCase{
		{"F01_new_reqid_dated_list_big300_gap", true, false, false, 1, false},
		{"F02_new_listid_rec_reqid_big300_gap", false, true, false, 1, true},
		{"F03_both_new_reqid_and_listid_big300_gap", true, true, false, 1, true},
		{"F07_new_reqid_dated_list_big300_open_200c", true, false, true, 200, false},
	}

	t.Run("GroupF_mssql_big300", func(t *testing.T) {
		mkReq := func(reqID, listCustID, day string) []byte {
			body := fmt.Sprintf(`{"request_id":%q,"filters":[{"field":"created_at","op":"gte","value":%q},{"field":"customer_id","op":"eq","value":%q}]}`, reqID, day, listCustID)
			return buildTDSPauseRPC(
				"SELECT value FROM own WHERE filter_json = @p1",
				"@p1 nvarchar(4000)",
				[]string{"@p1"},
				[]string{body},
			)
		}
		for _, tc := range groupF {
			tc := tc
			t.Run(tc.id, func(t *testing.T) {
				pool := make([]*models.Mock, 0, 300)
				for i := 1; i <= 300; i++ {
					pool = append(pool, mkFinalReviewBinMock(
						fmt.Sprintf("f-rec-%04d", i),
						mkReq(makeShapeMatrixUUID("77000001", i), makeShapeMatrixUUID("77000002", i), "2026-12-28"),
						[]byte(fmt.Sprintf(`{"order_batch":%d}`, 6000000+i)),
						recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond),
						models.LifetimeSession,
					))
				}
				mm := setupGenericBareReceiptEnv(t, recTS, liveNow, pool, tc.openTest)
				start := time.Now()
				type res struct {
					ok  bool
					got string
					err error
				}
				outs := make([]res, tc.callers)
				if tc.callers == 1 {
					reqID := makeShapeMatrixUUID("77000001", 150)
					if tc.newReqID {
						reqID = makeShapeMatrixUUID("99110001", 1)
					}
					listID := makeShapeMatrixUUID("77000002", 150)
					if tc.newListID {
						listID = makeShapeMatrixUUID("99110002", 1)
					}
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(reqID, listID, "2026-12-29")}, mm)
					outs[0] = res{ok: ok, got: strings.TrimSpace(decodeGenericRespData(t, resp)), err: err}
				} else {
					var wg sync.WaitGroup
					ch := make(chan struct{})
					for c := 0; c < tc.callers; c++ {
						wg.Add(1)
						go func(idx int) {
							defer wg.Done()
							<-ch
							reqID := makeShapeMatrixUUID("99110001", idx+1)
							listID := makeShapeMatrixUUID("77000002", 150)
							ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(reqID, listID, "2026-12-29")}, mm)
							outs[idx] = res{ok: ok, got: strings.TrimSpace(decodeGenericRespData(t, resp)), err: err}
						}(c)
					}
					close(ch)
					wg.Wait()
				}
				wall := time.Since(start)
				if wall > 5*time.Second {
					t.Fatalf("00:12#2 %s exceeded 5s budget: wall=%v", tc.id, wall)
				}
				for idx, r := range outs {
					if r.err != nil {
						t.Fatalf("%s caller %d err: %v", tc.id, idx, r.err)
					}
					if tc.wantRef {
						if r.ok {
							t.Fatalf("00:08#2 %s caller %d: MUST refuse, got %q", tc.id, idx, r.got)
						}
					} else if tc.openTest {
						// in open-test 200c, new outer request_id
						// beside a dated list may answer 6000150 or refuse at
						// once (<=5s), never another row's answer.
						if r.ok && r.got != `{"order_batch":6000150}` {
							t.Fatalf("00:15#2 %s caller %d: wrong answer %q (want 6000150 or refuse)",
								tc.id, idx, r.got)
						}
					} else {
						if !r.ok || r.got != `{"order_batch":6000150}` {
							t.Fatalf("00:08#2 %s caller %d: MUST keep protocol answer {\"order_batch\":6000150}, got ok=%v resp=%q",
								tc.id, idx, r.ok, r.got)
						}
					}
				}
			})
		}
	})
}

// TestSQLServer_LaterPauseReadsAndRecordedWrites verifies:
// - SQL Server reads with a moved date whose ID
// exists only in a later pause (even when absent from RAM pool and only in
// RecordedSet) serve present -> earlier -> later in BOTH gap and open
// states, repeatable (never used up), while Generic still refuses later
// pauses.
// - SQL Server recorded writes with today's date serve
// present -> earlier -> later (never used up) in gap, present -> earlier
// (refusing later-only) in open, and always refuse brand-new IDs without
// borrowing another write's answer.
func TestSQLServer_LaterPauseReadsAndRecordedWrites(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	recDay := "2026-12-28"
	liveDay := "2026-12-29"

	mkTDSRead := func(id, day string) []byte {
		sql := fmt.Sprintf("SELECT value FROM own WHERE id = @p1 AND '%s' = @p2", day)
		return buildTDSPauseRPC(sql, "@p1 nvarchar(36),@p2 nvarchar(10)", []string{"@p1", "@p2"}, []string{id, day})
	}
	mkTDSWrite := func(u1, u2, day string) []byte {
		body := fmt.Sprintf(`{"lines":[{"warehouse":"eu","line_id":%q},{"warehouse":"us","line_id":%q}]}`, u1, u2)
		sql := fmt.Sprintf("INSERT INTO orders(body) OUTPUT INSERTED.no SELECT @p1 WHERE '%s' = @p2", day)
		return buildTDSPauseRPC(sql, "@p1 nvarchar(200),@p2 nvarchar(10)", []string{"@p1", "@p2"}, []string{body, day})
	}

	buildEnv := func(t *testing.T, openTest bool) *proxy.MockManager {
		t.Helper()
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(35*time.Second), models.LifetimePerTest)
		t3Own := mkFinalReviewBinMock("t3-own", []byte("GET /t3"), []byte("t3"), recTS.Add(55*time.Second), models.LifetimePerTest)
		// Pause 0: 0..10s, Test 1: 10..20s, Pause 1: 20..30s, Test 2: 30..40s,
		// Pause 2: 40..50s (present pause at after-test-2 / open test-3),
		// Test 3: 50..60s, Pause 3: >60s (LATER pause, NOT staged in RAM pool!).
		ramPool := make([]*models.Mock, 0, 32)
		ramPool = append(ramPool,
			mkFinalReviewBinMock("r-p1-shared", mkTDSRead(makeShapeMatrixUUID("aa000001", 1), recDay), []byte("own-p1-shared"), recTS.Add(22*time.Second), models.LifetimeSession),
			mkFinalReviewBinMock("r-p2-shared", mkTDSRead(makeShapeMatrixUUID("aa000001", 1), recDay), []byte("own-p2-shared"), recTS.Add(42*time.Second), models.LifetimeSession),
			mkFinalReviewBinMock("r-p1-only", mkTDSRead(makeShapeMatrixUUID("aa000001", 2), recDay), []byte("own-p1-only"), recTS.Add(23*time.Second), models.LifetimeSession),
			mkFinalReviewBinMock("w-p1-only", mkTDSWrite(makeShapeMatrixUUID("bb000001", 2), makeShapeMatrixUUID("bb000002", 2), recDay), []byte("wrote-p1"), recTS.Add(24*time.Second), models.LifetimeSession),
			mkFinalReviewBinMock("w-p2-only", mkTDSWrite(makeShapeMatrixUUID("bb000001", 3), makeShapeMatrixUUID("bb000002", 3), recDay), []byte("wrote-p2"), recTS.Add(44*time.Second), models.LifetimeSession),
		)
		for i := 10; i < 30; i++ {
			ramPool = append(ramPool,
				mkFinalReviewBinMock(fmt.Sprintf("r-pad-%d", i), mkTDSRead(makeShapeMatrixUUID("aa000001", i), recDay), []byte(fmt.Sprintf("own-pad-%d", i)), recTS.Add(45*time.Second+time.Duration(i)*time.Millisecond), models.LifetimeSession),
				mkFinalReviewBinMock(fmt.Sprintf("w-pad-%d", i), mkTDSWrite(makeShapeMatrixUUID("bb000001", i), makeShapeMatrixUUID("bb000002", i), recDay), []byte(fmt.Sprintf("wrote-pad-%d", i)), recTS.Add(46*time.Second+time.Duration(i)*time.Millisecond), models.LifetimeSession),
			)
		}
		// Later-pause recordings present ONLY in RecordedSet (simulating evicted
		// or unreached worker pauses 4..9).
		laterOnly := []*models.Mock{
			mkFinalReviewBinMock("r-p3-later", mkTDSRead(makeShapeMatrixUUID("aa000001", 99), recDay), []byte("own-p3-later"), recTS.Add(65*time.Second), models.LifetimeSession),
			mkFinalReviewBinMock("r-p3-shared", mkTDSRead(makeShapeMatrixUUID("aa000001", 1), recDay), []byte("own-p3-shared"), recTS.Add(66*time.Second), models.LifetimeSession),
			mkFinalReviewBinMock("w-p3-later", mkTDSWrite(makeShapeMatrixUUID("bb000001", 99), makeShapeMatrixUUID("bb000002", 99), recDay), []byte("wrote-p3-later"), recTS.Add(67*time.Second), models.LifetimeSession),
			mkFinalReviewBinMock("t3-owned-read", mkTDSRead(makeShapeMatrixUUID("aa000001", 88), recDay), []byte("own-t3-secret"), recTS.Add(56*time.Second), models.LifetimePerTest),
		}
		poolNames := make([]string, len(ramPool))
		for i, m := range ramPool {
			poolNames[i] = m.Name
		}
		allRec := make([]*models.Mock, 0, len(ramPool)+len(laterOnly)+3)
		allRec = append(allRec, t1Own, t2Own, t3Own)
		allRec = append(allRec, ramPool...)
		allRec = append(allRec, laterOnly...)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second, 50 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mm, allRec)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own, t3Own}, ramPool, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})
		if openTest {
			mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
			mm.ServeExactTest("test-3", []*models.Mock{t3Own})
		} else {
			mm.ServeExactPool("after-test-2", poolNames)
		}
		return mm
	}

	for _, openTest := range []bool{false, true} {
		state := "gap"
		if openTest {
			state = "open"
		}
		t.Run("mssql_reads_"+state, func(t *testing.T) {
			mm := buildEnv(t, openTest)
			// 1. Present pause beats earlier and later pauses.
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSRead(makeShapeMatrixUUID("aa000001", 1), liveDay)}, mm)
			if err != nil || !ok || decodeGenericRespData(t, resp) != "own-p2-shared" {
				t.Fatalf("%s shared id: got ok=%v resp=%q err=%v, want own-p2-shared", state, ok, decodeGenericRespData(t, resp), err)
			}
			// 2. Earlier pause when present pause lacks this ID.
			ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSRead(makeShapeMatrixUUID("aa000001", 2), liveDay)}, mm)
			if err != nil || !ok || decodeGenericRespData(t, resp) != "own-p1-only" {
				t.Fatalf("%s earlier id: got ok=%v resp=%q err=%v, want own-p1-only", state, ok, decodeGenericRespData(t, resp), err)
			}
			// 3. Later pause (evicted / RecordedSet-only) served and NEVER used up across repeated calls.
			for call := 0; call < 3; call++ {
				ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSRead(makeShapeMatrixUUID("aa000001", 99), liveDay)}, mm)
				if err != nil || !ok || decodeGenericRespData(t, resp) != "own-p3-later" {
					t.Fatalf("%s later id call %d: got ok=%v resp=%q err=%v, want own-p3-later", state, call, ok, decodeGenericRespData(t, resp), err)
				}
			}
			for _, cm := range mm.GetConsumedMocks() {
				if cm.Name == "r-p3-later" {
					t.Fatalf("%s later-pause read r-p3-later MUST NOT be marked consumed on store", state)
				}
			}
			// 4. Test-owned recording in a later test window MUST stay refused.
			ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSRead(makeShapeMatrixUUID("aa000001", 88), liveDay)}, mm)
			if err == nil && ok {
				t.Fatalf("%s test-owned read MUST be refused, got %q", state, decodeGenericRespData(t, resp))
			}
		})

		t.Run("mssql_writes_"+state, func(t *testing.T) {
			mm := buildEnv(t, openTest)
			// 1. Present pause recorded write answered.
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSWrite(makeShapeMatrixUUID("bb000001", 3), makeShapeMatrixUUID("bb000002", 3), liveDay)}, mm)
			if err != nil || !ok || decodeGenericRespData(t, resp) != "wrote-p2" {
				t.Fatalf("%s present write: got ok=%v resp=%q err=%v, want wrote-p2", state, ok, decodeGenericRespData(t, resp), err)
			}
			// 2. Earlier pause recorded write answered in BOTH gap and open.
			ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSWrite(makeShapeMatrixUUID("bb000001", 2), makeShapeMatrixUUID("bb000002", 2), liveDay)}, mm)
			if err != nil || !ok || decodeGenericRespData(t, resp) != "wrote-p1" {
				t.Fatalf("%s earlier write: got ok=%v resp=%q err=%v, want wrote-p1", state, ok, decodeGenericRespData(t, resp), err)
			}
			// 3. Later-pause recorded write: answered & NEVER used up in BOTH gap and open.
			for call := 0; call < 3; call++ {
				ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSWrite(makeShapeMatrixUUID("bb000001", 99), makeShapeMatrixUUID("bb000002", 99), liveDay)}, mm)
				if err != nil || !ok || decodeGenericRespData(t, resp) != "wrote-p3-later" {
					t.Fatalf("%s later write call %d: got ok=%v resp=%q err=%v, want wrote-p3-later", state, call, ok, decodeGenericRespData(t, resp), err)
				}
			}
			for _, cm := range mm.GetConsumedMocks() {
				if cm.Name == "w-p3-later" {
					t.Fatalf("%s later-pause write w-p3-later MUST NOT be marked consumed on store", state)
				}
			}
			// 4. Brand-new ID write MUST refuse (never another write's number).
			ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSWrite(makeShapeMatrixUUID("ff000001", 1), makeShapeMatrixUUID("ff000002", 1), liveDay)}, mm)
			if err == nil && ok {
				t.Fatalf("%s brand-new write MUST refuse, got %q", state, decodeGenericRespData(t, resp))
			}
		})
	}
}

// TestGenericAndTDS_OpenTestOwnUnusedListNewIDFirst verifies
// with a test open, a call with a brand-new UUID INSIDE a JSON list is answered
// by the open test's own unused recording first (for both Generic and SQL
// Server, 1 caller and 200 callers); once the open test's own unused recordings
// are consumed, the outside list guard refuses the remaining callers instead of
// borrowing an outside/background recording.
func TestGenericAndTDS_OpenTestOwnUnusedListNewIDFirst(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	recDay := "2026-12-28"
	liveDay := "2026-12-29"

	mkGenRead := func(id, day string) []byte {
		return []byte(fmt.Sprintf(`READ own {"filters":[{"field":"customer_id","value":%q}]} %s`, id, day) + "\n")
	}
	mkTDSRead := func(id, day string) []byte {
		body := fmt.Sprintf(`{"filters":[{"field":"customer_id","value":%q}]}`, id)
		sql := fmt.Sprintf("SELECT o.value FROM own o JOIN OPENJSON(@p1, '$.filters') f ON o.id = f.value WHERE '%s' = @p2", day)
		return buildTDSPauseRPC(sql, "@p1 nvarchar(4000),@p2 nvarchar(10)", []string{"@p1", "@p2"}, []string{body, day})
	}

	protos := []struct {
		name  string
		mkReq func(id, day string) []byte
	}{
		{"generic", mkGenRead},
		{"mssql", mkTDSRead},
	}

	for _, pr := range protos {
		pr := pr
		for _, callers := range []int{1, 200} {
			callers := callers
			t.Run(fmt.Sprintf("%s_%dc", pr.name, callers), func(t *testing.T) {
				const ownCount = 3
				ownMocks := make([]*models.Mock, 0, ownCount)
				for i := 1; i <= ownCount; i++ {
					ownMocks = append(ownMocks, mkFinalReviewBinMock(
						fmt.Sprintf("own-%d", i),
						pr.mkReq(makeShapeMatrixUUID("11000001", i), recDay),
						[]byte(fmt.Sprintf(`{"own_hit":%d}`, i)),
						recTS.Add(32*time.Second+time.Duration(i)*time.Millisecond),
						models.LifetimePerTest,
					))
				}
				bgPool := make([]*models.Mock, 0, 40)
				poolNames := make([]string, 0, 40)
				for i := 1; i <= 40; i++ {
					name := fmt.Sprintf("bg-%03d", i)
					poolNames = append(poolNames, name)
					bgPool = append(bgPool, mkFinalReviewBinMock(
						name,
						pr.mkReq(makeShapeMatrixUUID("22000001", i), recDay),
						[]byte(fmt.Sprintf(`{"bg_foreign":%d}`, i)),
						recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
						models.LifetimeSession,
					))
				}
				t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
				allRec := make([]*models.Mock, 0, 1+len(ownMocks)+len(bgPool))
				allRec = append(allRec, t1Own)
				allRec = append(allRec, ownMocks...)
				allRec = append(allRec, bgPool...)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
				seedRecordedAllForTest(mm, allRec)
				mm.SetMocksWithWindow(append([]*models.Mock{t1Own}, ownMocks...), bgPool, models.BaseTime, recTS.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
				mm.ServeExactTest("test-2", ownMocks)

				type res struct {
					ok  bool
					got string
					err error
				}
				outs := make([]res, callers)
				start := time.Now()
				if callers == 1 {
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pr.mkReq(makeShapeMatrixUUID("99990001", 1), liveDay)}, mm)
					outs[0] = res{ok: ok, got: strings.TrimSpace(decodeGenericRespData(t, resp)), err: err}
				} else {
					var wg sync.WaitGroup
					ch := make(chan struct{})
					for c := 0; c < callers; c++ {
						wg.Add(1)
						go func(idx int) {
							defer wg.Done()
							<-ch
							ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{pr.mkReq(makeShapeMatrixUUID("99990001", idx+1), liveDay)}, mm)
							outs[idx] = res{ok: ok, got: strings.TrimSpace(decodeGenericRespData(t, resp)), err: err}
						}(c)
					}
					close(ch)
					wg.Wait()
				}
				if wall := time.Since(start); wall > 5*time.Second {
					t.Fatalf("%s/%dc exceeded 5s budget: wall=%v", pr.name, callers, wall)
				}
				ownHits := 0
				for idx, r := range outs {
					if r.err != nil {
						t.Fatalf("%s/%dc caller %d err: %v", pr.name, callers, idx, r.err)
					}
					if !r.ok {
						continue
					}
					if !strings.HasPrefix(r.got, `{"own_hit":`) {
						t.Fatalf("%s/%dc caller %d: borrowed foreign/bg answer %q", pr.name, callers, idx, r.got)
					}
					ownHits++
				}
				wantMin := 1
				if callers > 1 {
					wantMin = ownCount
				}
				if ownHits < wantMin || ownHits > ownCount {
					t.Fatalf("%s/%dc ownHits=%d, want [%d..%d] (rest refused)", pr.name, callers, ownHits, wantMin, ownCount)
				}
			})
		}
	}
}

// TestGenericAndTDS_LargeAnswerRepeatedInLaterPauses proves for
// Generic and SQL Server: a read whose answer is 20 KiB or 100 KiB, recorded
// once at app start (Pause 0) or once in Pause 1, is still repeated in full in
// Pause 2 and Pause 3 for both 1 and 200 concurrent callers, in RAM and when
// spilled to DiskMocks (0-byte memory budget).
func TestGenericAndTDS_LargeAnswerRepeatedInLaterPauses(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	recDay := "2026-12-28"
	liveDay := "2026-12-29"

	mkGenericReq := func(u, day string) []byte {
		return []byte(fmt.Sprintf("READ big %s %s\n", u, day))
	}
	mkTDSReq := func(u, day string) []byte {
		return buildTDSPauseRPC(
			"SELECT body FROM docs WHERE id = @p1 AND day = @p2",
			"@p1 nvarchar(64),@p2 nvarchar(16)",
			[]string{"@p1", "@p2"},
			[]string{u, day},
		)
	}
	mkLargeAns := func(tag string, sz int) []byte {
		pref := fmt.Sprintf(`{"tag":%q,"pad":"`, tag)
		suff := "\"}\n"
		padLen := sz - len(pref) - len(suff)
		if padLen < 16 {
			padLen = 16
		}
		return []byte(pref + strings.Repeat("X", padLen) + suff)
	}

	type protoSpec struct {
		name  string
		mkReq func(u, day string) []byte
	}
	protos := []protoSpec{
		{name: "generic", mkReq: mkGenericReq},
		{name: "mssql", mkReq: mkTDSReq},
	}

	for _, pr := range protos {
		for _, sz := range []int{20 * 1024, 100 * 1024} {
			for _, onDisk := range []bool{false, true} {
				for _, callers := range []int{1, 200} {
					storeTag := "ram"
					if onDisk {
						storeTag = "disk"
					}
					name := fmt.Sprintf("%s_%dKiB_%s_%dc", pr.name, sz/1024, storeTag, callers)
					t.Run(name, func(t *testing.T) {
						uStart := makeShapeMatrixUUID("77000001", 1)
						uPause1 := makeShapeMatrixUUID("77000002", 1)
						ansStart := mkLargeAns("start", sz)
						ansPause1 := mkLargeAns("pause1", sz)

						mStart := mkFinalReviewBinMock(
							"big-start", pr.mkReq(uStart, recDay), ansStart,
							recTS.Add(1*time.Second), models.LifetimeSession,
						)
						mPause1 := mkFinalReviewBinMock(
							"big-pause1", pr.mkReq(uPause1, recDay), ansPause1,
							recTS.Add(22*time.Second), models.LifetimeSession,
						)
						t1Own := mkFinalReviewBinMock("t1", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
						t2Own := mkFinalReviewBinMock("t2", []byte("GET /t2"), []byte("t2"), recTS.Add(35*time.Second), models.LifetimePerTest)
						t3Own := mkFinalReviewBinMock("t3", []byte("GET /t3"), []byte("t3"), recTS.Add(55*time.Second), models.LifetimePerTest)

						bgPool := []*models.Mock{mStart, mPause1}
						bgNames := []string{mStart.Name, mPause1.Name}
						allMocks := []*models.Mock{t1Own, t2Own, t3Own, mStart, mPause1}

						mm := proxy.NewMockManager(nil, nil, logger)
						t.Cleanup(mm.Close)
						mm.SetExactMatching(true)
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
						seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second, 50 * time.Second}, 10*time.Second)
						if onDisk {
							disk, err := proxy.NewDiskMocksWithBudget(logger, 0)
							if err != nil {
								t.Fatalf("NewDiskMocksWithBudget: %v", err)
							}
							t.Cleanup(func() { _ = disk.Close() })
							for _, m := range allMocks {
								if err := disk.Add(m); err != nil {
									t.Fatalf("disk.Add %s: %v", m.Name, err)
								}
							}
							if err := disk.Flush(); err != nil {
								t.Fatalf("disk.Flush: %v", err)
							}
							disk.Finalize()
							owners := map[string]string{
								t1Own.Name: "test-1",
								t2Own.Name: "test-2",
								t3Own.Name: "test-3",
							}
							mm.SetColdCacheSource(disk.RangeKeysMeta)
							mm.SetColdCacheOwners(owners, []string{"test-1", "test-2", "test-3"}, bgNames, false)
						} else {
							seedRecordedAllForTest(mm, allMocks)
						}
						mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own, t3Own}, bgPool, models.BaseTime, recTS.Add(time.Hour))
						mm.ServeExactTest("test-1", []*models.Mock{t1Own})
						mm.ServeExactPool("after-test-1", bgNames)
						mm.ServeExactTest("test-2", []*models.Mock{t2Own})

						askAll := func(pauseLabel string, req []byte, want []byte) {
							t.Helper()
							wantStr := strings.TrimSpace(string(want))
							if callers == 1 {
								ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
								if err != nil || !ok {
									t.Fatalf("%s/%s: got ok=%v err=%v, want full %dB answer", name, pauseLabel, ok, err, len(want))
								}
								if got := strings.TrimSpace(decodeGenericRespData(t, resp)); got != wantStr {
									t.Fatalf("%s/%s: answer len=%d want=%d mismatch", name, pauseLabel, len(got), len(wantStr))
								}
								return
							}
							errs := make([]string, callers)
							var wg sync.WaitGroup
							ch := make(chan struct{})
							for c := 0; c < callers; c++ {
								wg.Add(1)
								go func(i int) {
									defer wg.Done()
									<-ch
									ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
									if err != nil || !ok {
										errs[i] = fmt.Sprintf("caller %d ok=%v err=%v", i, ok, err)
										return
									}
									if got := strings.TrimSpace(decodeGenericRespData(t, resp)); got != wantStr {
										errs[i] = fmt.Sprintf("caller %d len=%d want=%d", i, len(got), len(wantStr))
									}
								}(c)
							}
							close(ch)
							wg.Wait()
							for _, e := range errs {
								if e != "" {
									t.Fatalf("%s/%s: %s", name, pauseLabel, e)
								}
							}
						}

						// Ask in Pause 2 (after test-2): both app-start and Pause-1 large answers must repeat.
						mm.ServeExactPool("after-test-2", bgNames)
						askAll("pause2-start", pr.mkReq(uStart, liveDay), ansStart)
						askAll("pause2-pause1", pr.mkReq(uPause1, liveDay), ansPause1)

						// Ask in Pause 3 (after test-3): both app-start and Pause-1 large answers must repeat again.
						mm.ServeExactTest("test-3", []*models.Mock{t3Own})
						mm.ServeExactPool("after-test-3", bgNames)
						askAll("pause3-start", pr.mkReq(uStart, liveDay), ansStart)
						askAll("pause3-pause1", pr.mkReq(uPause1, liveDay), ansPause1)
					})
				}
			}
		}
	}
}

// TestGenericAndTDS_LargeListAndOwnWeekdayMatching provides red-first
// coverage for (>16-item / >512B unchanged list with new request_id on
// read & write), B3 (equal weekday in the open test's own unused recording on
// a moved day), and F2 (reordered JSON number array [3,1,2] vs [1,2,3]).
func TestGenericAndTDS_LargeListAndOwnWeekdayMatching(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recMon := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC) // Monday
	liveTue := recMon.Add(24 * time.Hour)                    // Tuesday
	recDay := "2026-12-28"
	liveDay := "2026-12-29"

	t.Run("B2_20item_list_new_reqid_read_and_write", func(t *testing.T) {
		mkIDs20 := func(seed string, swapLast string) string {
			var b strings.Builder
			b.WriteByte('[')
			for i := 1; i <= 20; i++ {
				if i > 1 {
					b.WriteByte(',')
				}
				u := makeShapeMatrixUUID(seed, i)
				if i == 20 && swapLast != "" {
					u = swapLast
				}
				fmt.Fprintf(&b, "%q", u)
			}
			b.WriteByte(']')
			return b.String()
		}
		mkRead20 := func(reqID, idsJSON, day string) []byte {
			body := fmt.Sprintf(`{"request_id":%q,"ids":%s}`, reqID, idsJSON)
			sql := fmt.Sprintf("SELECT o.value FROM own o JOIN OPENJSON(@p1, '$.ids') f ON o.id = f.value WHERE '%s' = @p2", day)
			return buildTDSPauseRPC(sql, "@p1 nvarchar(4000),@p2 nvarchar(16)", []string{"@p1", "@p2"}, []string{body, day})
		}
		mkWrite20 := func(reqID, idsJSON, day string) []byte {
			body := fmt.Sprintf(`{"request_id":%q,"lines":%s}`, reqID, idsJSON)
			sql := fmt.Sprintf("INSERT INTO orders(body) OUTPUT INSERTED.id SELECT @p1 WHERE '%s' = @p2", day)
			return buildTDSPauseRPC(sql, "@p1 nvarchar(4000),@p2 nvarchar(16)", []string{"@p1", "@p2"}, []string{body, day})
		}

		// 1. Read: 20-item (>512B) unchanged list + new request_id MUST answer;
		// changing item #20 inside the list MUST refuse.
		idsA := mkIDs20("61000001", "")
		idsB := mkIDs20("62000001", "")
		readPool := []*models.Mock{
			mkFinalReviewBinMock("b2-r1", mkRead20(makeShapeMatrixUUID("60000001", 1), idsA, recDay), []byte("ans-r1"), recMon.Add(22*time.Second), models.LifetimeSession),
			mkFinalReviewBinMock("b2-r2", mkRead20(makeShapeMatrixUUID("60000001", 2), idsB, recDay), []byte("ans-r2"), recMon.Add(23*time.Second), models.LifetimeSession),
		}
		mmR := setupGenericBareReceiptEnv(t, recMon, liveTue, readPool, false)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkRead20(makeShapeMatrixUUID("99000001", 1), idsA, liveDay)}, mmR)
		if err != nil || !ok || decodeGenericRespData(t, resp) != "ans-r1" {
			t.Fatalf("B2 read 20-item unchanged list + new request_id MUST answer ans-r1, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
		badIDs := mkIDs20("61000001", makeShapeMatrixUUID("99990001", 99))
		okBad, respBad, errBad := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkRead20(makeShapeMatrixUUID("99000001", 2), badIDs, liveDay)}, mmR)
		if errBad == nil && okBad {
			t.Fatalf("B2 read 20-item list with changed item #20 MUST refuse, got %q", decodeGenericRespData(t, respBad))
		}

		// 2. Write: 20-item (>512B) unchanged list + new request_id MUST answer;
		// changing item #20 inside the list MUST refuse.
		writePool := []*models.Mock{
			mkFinalReviewBinMock("b2-w1", mkWrite20(makeShapeMatrixUUID("60000002", 1), idsA, recDay), []byte(`{"id":"w-1"}`), recMon.Add(22*time.Second), models.LifetimeSession),
			mkFinalReviewBinMock("b2-w2", mkWrite20(makeShapeMatrixUUID("60000002", 2), idsB, recDay), []byte(`{"id":"w-2"}`), recMon.Add(23*time.Second), models.LifetimeSession),
		}
		mmW := setupGenericBareReceiptEnv(t, recMon, liveTue, writePool, false)
		okW, respW, errW := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkWrite20(makeShapeMatrixUUID("99000002", 1), idsA, liveDay)}, mmW)
		if errW != nil || !okW || decodeGenericRespData(t, respW) != `{"id":"w-1"}` {
			t.Fatalf("B2 write 20-item unchanged list + new request_id MUST answer w-1, got ok=%v resp=%q err=%v", okW, decodeGenericRespData(t, respW), errW)
		}
		okWBad, respWBad, errWBad := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkWrite20(makeShapeMatrixUUID("99000002", 2), badIDs, liveDay)}, mmW)
		if errWBad == nil && okWBad {
			t.Fatalf("B2 write 20-item list with changed item #20 MUST refuse, got %q", decodeGenericRespData(t, respWBad))
		}
	})

	t.Run("B3_own_unused_equal_weekday_served_on_tuesday", func(t *testing.T) {
		mkSchedRPC := func(wd, day string) []byte {
			return buildTDSPauseRPC(
				"SELECT hours FROM sched WHERE weekday = @p1 AND valid_from <= @p2",
				"@p1 nvarchar(16),@p2 nvarchar(16)",
				[]string{"@p1", "@p2"},
				[]string{wd, day},
			)
		}
		ownMon := mkFinalReviewBinMock("own-mon", mkSchedRPC("monday", recDay), []byte("mon-hours-09-17"), recMon.Add(32*time.Second), models.LifetimePerTest)
		ownMon.TestModeInfo.IsFiltered = true
		t1Own := mkFinalReviewBinMock("t1", []byte("GET /t1"), []byte("t1"), recMon.Add(15*time.Second), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveTue, true })
		seedGenericPauseSchedule(mm, recMon, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mm, []*models.Mock{t1Own, ownMon})
		mm.SetMocksWithWindow([]*models.Mock{t1Own, ownMon}, nil, models.BaseTime, recMon.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactTest("test-2", []*models.Mock{ownMon})

		// Replay on Tuesday with literal weekday="monday" (e.g. GET /hours?day=monday)
		// and valid_from=today (2026-12-29): MUST serve the test's own unused recording!
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkSchedRPC("monday", liveDay)}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != "mon-hours-09-17" {
			t.Fatalf("B3 own unused equal weekday on Tuesday MUST serve mon-hours-09-17, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
	})

	t.Run("F2_reordered_number_list_pool_20", func(t *testing.T) {
		mkNumRPC := func(payload string) []byte {
			return buildTDSPauseRPC(
				"SELECT value FROM numjobs WHERE payload = @p1",
				"@p1 nvarchar(4000)",
				[]string{"@p1"},
				[]string{payload},
			)
		}
		execMode := func(bypass bool) (bool, string) {
			prev := generic.SetOutsideRuleABypassFastPathForTest(bypass)
			defer generic.SetOutsideRuleABypassFastPathForTest(prev)
			pool := make([]*models.Mock, 0, 20)
			for i := 0; i < 20; i++ {
				cust := fmt.Sprintf("c-%02d", i)
				body := fmt.Sprintf(`{"customer":%q,"nums":[%d,%d,%d]}`, cust, i*10+1, i*10+2, i*10+3)
				pool = append(pool, mkFinalReviewBinMock(
					fmt.Sprintf("num-%02d", i), mkNumRPC(body), []byte("nrow-"+cust),
					recMon.Add(22*time.Second+time.Duration(i)*time.Millisecond), models.LifetimeSession,
				))
			}
			mm := setupGenericBareReceiptEnv(t, recMon, liveTue, pool, true)
			live := mkNumRPC(`{"customer":"c-17","nums":[173,171,172]}`)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
			if err != nil {
				t.Fatalf("bypass=%v err: %v", bypass, err)
			}
			return ok, decodeGenericRespData(t, resp)
		}
		okF, respF := execMode(false)
		okFull, respFull := execMode(true)
		if okF != okFull || respF != respFull || !okF || respF != "nrow-c-17" {
			t.Fatalf("F2 reordered number list: fast=(%v,%q) full=(%v,%q), want (true,nrow-c-17)", okF, respF, okFull, respFull)
		}
	})
}
