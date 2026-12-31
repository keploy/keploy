package replayer_test

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func mkBareOKExecWriteMock(name, sqlText string, params []mysql.Parameter, ts time.Time, sortOrder int64) *models.Mock {
	m := mkMySQLExecMock(name, sqlText, params, 1, ts)
	m.TestModeInfo.SortOrder = sortOrder
	m.TestModeInfo.Lifetime = models.LifetimeSession
	makeBareOKMock(m)
	return m
}

// TestMySQL_BareReceiptWrite_RepeatingUUIDRefused_DistinctUUIDConfirmed verifies
// recording-driven UUID classification on bare-receipt writes (both between
// tests and with a test open, 1 and 200 callers):
//
//	(a) one customer UUID recorded repeatedly across recordings, other customers
//	    write -> refused (plain column and JSON object),
//	(b) recorded customer UUID + new per-call request_id -> confirmed,
//	(c) INSERT with a distinct app-minted UUID per recording alongside a
//	    recorded customer -> confirmed 40/40 in both states,
//	(d) list of three items in a JSON payload: repeating customer UUID refused
//	    for unrecorded customers, confirmed for recorded customer + fresh IDs.
func TestMySQL_BareReceiptWrite_RepeatingUUIDRefused_DistinctUUIDConfirmed(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const recDay = "2026-12-28"
	const liveDay = "2026-12-29"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{t0.Add(20 * time.Second), t0.Add(50 * time.Second), t0.Add(80 * time.Second)}

	for _, openTest := range []bool{false, true} {
		mode := "between"
		if openTest {
			mode = "open"
		}

		// (a0) Ordinary number repeated 300 times in plain column: an ordinary
		// number stays on the existing refusal path, never app-made per start.
		t.Run("a_plain_one_customer_refused_"+mode, func(t *testing.T) {
			const sqlText = "INSERT INTO audit_log(id) VALUES (?)"
			const recCustNum = "1001"
			const nRecs = 300
			allMocks := make([]*models.Mock, 0, nRecs)
			poolNames := make([]string, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				name := fmt.Sprintf("ordnum-%03d", i)
				ts := pauseAt[i%len(pauseAt)].Add(time.Duration(i) * time.Millisecond)
				m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: recCustNum},
				}, ts, int64(i+1))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}
			mm, _, _, _ := setupMySQLBodyKeyDiskEnv(t, allMocks, poolNames, windows, t0, liveNow, openTest, 64<<20)

			for c := 0; c < 5; c++ {
				req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf("%d", 2002+c)},
				})
				dc.Database = "shop"
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil {
					t.Fatalf("a_plain_one_customer (%s) 1x5 caller %d err: %v", mode, c, err)
				}
				if ok && resp != nil {
					t.Fatalf("a_plain_one_customer (%s) 1x5 caller %d: unrecorded ordinary-number customer write was confirmed, want refused", mode, c)
				}
			}

			const callers = 200
			var wg sync.WaitGroup
			var confirmed atomic.Int64
			errCh := make(chan error, callers)
			for c := 0; c < callers; c++ {
				wg.Add(1)
				go func(cid int) {
					defer wg.Done()
					req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf("%d", 3000+cid)},
					})
					dc.Database = "shop"
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						errCh <- err
						return
					}
					if ok && resp != nil {
						confirmed.Add(1)
					}
				}(c)
			}
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatalf("a_plain_one_customer (%s) 200c err: %v", mode, err)
			}
			if got := confirmed.Load(); got != 0 {
				t.Fatalf("a_plain_one_customer (%s) 200c: confirmed=%d, want 0", mode, got)
			}
		})

		// (a1) ONE single boot/instance UUID across all 300 bare-OK recordings:
		// a new boot UUID confirms (matching the released version hbeat- 7/7: start, 5/5
		// pauses, open).
		t.Run("a_plain_single_boot_uuid_confirmed_"+mode, func(t *testing.T) {
			const sqlText = "INSERT INTO audit_log(id) VALUES (?)"
			recBoot := r11UUID(1600001)
			const nRecs = 300
			allMocks := make([]*models.Mock, 0, nRecs)
			poolNames := make([]string, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				name := fmt.Sprintf("bootw-%03d", i)
				ts := pauseAt[i%len(pauseAt)].Add(time.Duration(i) * time.Millisecond)
				m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: recBoot},
				}, ts, int64(i+1))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}
			mm, _, _, _ := setupMySQLBodyKeyDiskEnv(t, allMocks, poolNames, windows, t0, liveNow, openTest, 64<<20)

			for c := 0; c < 5; c++ {
				req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8900100 + c)},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("a_plain_single_boot (%s) 1x5 caller %d: want confirmed, got ok=%v err=%v miss=%s", mode, c, ok, err, miss)
				}
			}
		})

		// (a2) Repeating customer UUID alongside singleton other customers
		// (onew- shape: main customer repeated + 5 singletons): other
		// unrecorded customers (1x5 and 200x1) must be refused.
		t.Run("a_plain_onew_refused_"+mode, func(t *testing.T) {
			const sqlText = "INSERT INTO audit_log(id) VALUES (?)"
			recCust := r11UUID(1600001)
			const nRecs = 300
			allMocks := make([]*models.Mock, 0, nRecs)
			poolNames := make([]string, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				name := fmt.Sprintf("onew-%03d", i)
				ts := pauseAt[i%len(pauseAt)].Add(time.Duration(i) * time.Millisecond)
				custVal := recCust
				if i >= nRecs-5 {
					custVal = r11UUID(1600100 + i)
				}
				m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: custVal},
				}, ts, int64(i+1))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}
			mm, _, _, _ := setupMySQLBodyKeyDiskEnv(t, allMocks, poolNames, windows, t0, liveNow, openTest, 64<<20)

			// 1-caller sequential (5 other customers)
			for c := 0; c < 5; c++ {
				req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8900100 + c)},
				})
				dc.Database = "shop"
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil {
					t.Fatalf("1x5 caller %d err: %v", c, err)
				}
				if ok && resp != nil {
					t.Fatalf("a_plain (%s) 1x5 caller %d: unrecorded customer write was confirmed, want refused", mode, c)
				}
			}

			// 200 concurrent callers with 200 other customers
			const callers = 200
			var wg sync.WaitGroup
			var confirmed atomic.Int64
			errCh := make(chan error, callers)
			for c := 0; c < callers; c++ {
				wg.Add(1)
				go func(cid int) {
					defer wg.Done()
					req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8910000 + cid)},
					})
					dc.Database = "shop"
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						errCh <- err
						return
					}
					if ok && resp != nil {
						confirmed.Add(1)
					}
				}(c)
			}
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatalf("200x1 err: %v", err)
			}
			if confirmed.Load() != 0 {
				t.Fatalf("a_plain (%s) 200x1: %d/200 unrecorded customer writes confirmed, want 0", mode, confirmed.Load())
			}
		})

		// (b)+(c) Plain two-column INSERT: repeating customer + distinct per-call
		// order/request UUID. Other customer -> refused; recorded customer +
		// fresh per-call UUID -> confirmed 40/40 (and 200 concurrent callers).
		t.Run("bc_recorded_customer_new_id_40of40_"+mode, func(t *testing.T) {
			const sqlText = "INSERT INTO customer_orders(customer_id, order_id) VALUES (?, ?)"
			recCust := r11UUID(1600010)
			const nRecs = 300
			allMocks := make([]*models.Mock, 0, nRecs)
			poolNames := make([]string, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				name := fmt.Sprintf("ordw-%03d", i)
				ts := pauseAt[i%len(pauseAt)].Add(time.Duration(i) * time.Millisecond)
				cust := recCust
				if i >= nRecs-5 {
					cust = r11UUID(1600200 + i)
				}
				m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: cust},
					{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(2000000 + i)},
				}, ts, int64(i+1))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}
			mm, _, _, _ := setupMySQLBodyKeyDiskEnv(t, allMocks, poolNames, windows, t0, liveNow, openTest, 64<<20)

			// (a) Different customer must be refused
			badReq, badDC := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8920001)},
				{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8930001)},
			})
			badDC.Database = "shop"
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), badReq, mm, badDC); err != nil {
				t.Fatalf("bad customer err: %v", err)
			} else if ok && resp != nil {
				t.Fatalf("bc (%s): unrecorded customer_id write was confirmed, want refused", mode)
			}

			// (b)+(c) Recorded customer + 40 fresh order_id UUIDs must all be confirmed (40/40)
			for c := 0; c < 40; c++ {
				req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: recCust},
					{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(9100000 + c)},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("bc (%s) call %d/40 (recorded customer + fresh order_id): ok=%v err=%v miss=%s",
						mode, c+1, ok, err, miss)
				}
			}
		})

		// (d) List of three items in a JSON payload: repeating customer UUID
		// inside the list refuses an unrecorded customer, while recorded
		// customer + fresh per-call request_id & item UUIDs stay confirmed.
		t.Run("d_list_of_three_json_"+mode, func(t *testing.T) {
			const sqlText = "INSERT INTO batch_events(payload, made) VALUES (?, ?)"
			recCust := r11UUID(1600020)
			const nRecs = 300
			allMocks := make([]*models.Mock, 0, nRecs)
			poolNames := make([]string, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				name := fmt.Sprintf("list3-%03d", i)
				ts := pauseAt[i%len(pauseAt)].Add(time.Duration(i) * time.Millisecond)
				payload := fmt.Sprintf(
					`{"request_id":"%s","items":[{"customer_id":"%s","line_id":"%s"},{"customer_id":"%s","line_id":"%s"},{"customer_id":"%s","line_id":"%s"}]}`,
					r11UUID(3000000+i),
					recCust, r11UUID(3100000+3*i),
					recCust, r11UUID(3100000+3*i+1),
					recCust, r11UUID(3100000+3*i+2),
				)
				m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: payload},
					{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
				}, ts, int64(i+1))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}
			mm, _, _, _ := setupMySQLBodyKeyDiskEnv(t, allMocks, poolNames, windows, t0, liveNow, openTest, 64<<20)

			// Unrecorded customer inside the list of three -> refused (1 and 200 callers)
			const callers = 200
			var wg sync.WaitGroup
			var confirmed atomic.Int64
			errCh := make(chan error, callers)
			for c := 0; c < callers; c++ {
				wg.Add(1)
				go func(cid int) {
					defer wg.Done()
					badCust := r11UUID(8950000 + cid)
					payload := fmt.Sprintf(
						`{"request_id":"%s","items":[{"customer_id":"%s","line_id":"%s"},{"customer_id":"%s","line_id":"%s"},{"customer_id":"%s","line_id":"%s"}]}`,
						r11UUID(8960000+cid),
						badCust, r11UUID(8970000+3*cid),
						badCust, r11UUID(8970000+3*cid+1),
						badCust, r11UUID(8970000+3*cid+2),
					)
					req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: payload},
						{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
					})
					dc.Database = "shop"
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						errCh <- err
						return
					}
					if ok && resp != nil {
						confirmed.Add(1)
					}
				}(c)
			}
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatalf("d_list3 200c err: %v", err)
			}
			if confirmed.Load() != 0 {
				t.Fatalf("d_list3 (%s) 200x1: %d/200 unrecorded customer list writes confirmed, want 0", mode, confirmed.Load())
			}

			// Recorded customer & item UUIDs inside the list of three + fresh top-level request_id -> confirmed 40/40
			for c := 0; c < 40; c++ {
				payload := fmt.Sprintf(
					`{"request_id":"%s","items":[{"customer_id":"%s","line_id":"%s"},{"customer_id":"%s","line_id":"%s"},{"customer_id":"%s","line_id":"%s"}]}`,
					r11UUID(9200000+c),
					recCust, r11UUID(3100000+3*c),
					recCust, r11UUID(3100000+3*c+1),
					recCust, r11UUID(3100000+3*c+2),
				)
				req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: payload},
					{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("d_list3 (%s) call %d/40 (recorded list UUIDs + fresh request_id): ok=%v err=%v miss=%s",
						mode, c+1, ok, err, miss)
				}
			}
		})
	}
}

// TestMySQL_BareReceiptWrite_SingleDistinctUUID_40of40 verifies that an INSERT
// whose sole UUID column is distinct in every recording (app-minted ID per
// call) stays confirmed 40/40 in both between-tests and open-test modes, and
// also verifies that the 65,536 distinct-value tracker cap marks a slot as
// unclear rather than repeating so everyday unique-ID INSERTs are never refused.
func TestMySQL_BareReceiptWrite_SingleDistinctUUID_40of40(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{t0.Add(20 * time.Second), t0.Add(50 * time.Second), t0.Add(80 * time.Second)}

	const sqlText = "INSERT INTO generated_events(event_id) VALUES (?)"
	for _, openTest := range []bool{false, true} {
		mode := "between"
		if openTest {
			mode = "open"
		}
		t.Run(mode, func(t *testing.T) {
			const nRecs = 300
			allMocks := make([]*models.Mock, 0, nRecs)
			poolNames := make([]string, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				name := fmt.Sprintf("uniq-%03d", i)
				ts := pauseAt[i%len(pauseAt)].Add(time.Duration(i) * time.Millisecond)
				m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(4500000 + i)},
				}, ts, int64(i+1))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}
			mm, _, _, _ := setupMySQLBodyKeyDiskEnv(t, allMocks, poolNames, windows, t0, liveNow, openTest, 64<<20)

			for c := 0; c < 40; c++ {
				req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(9500000 + c)},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("distinct-uuid (%s) call %d/40: ok=%v err=%v miss=%s", mode, c+1, ok, err, miss)
				}
			}
		})
	}
}

// TestMySQL_BareReceiptWrite_RepeatTracker_65536UnclearCap verifies that once
// a write slot exceeds 65,536 distinct UUIDs without repeating, the tracker
// marks the slot as unclear (not repeating) so unique-ID INSERTs stay confirmed.
func TestMySQL_BareReceiptWrite_RepeatTracker_65536UnclearCap(t *testing.T) {
	const total = 65538
	vals := make([]string, total)
	for i := 0; i < total; i++ {
		vals[i] = r11UUID(7000000 + i)
	}
	recCount, repeats, unclear := replayer.MySQLWriteUUIDRepeatSlotSummaryForTest(vals)
	if recCount != total || repeats || !unclear {
		t.Fatalf("65538 distinct UUIDs: got recCount=%d repeats=%v unclear=%v, want recCount=%d repeats=false unclear=true",
			recCount, repeats, unclear, total)
	}
	// Repeating value before the cap sets repeats=true, unclear=false.
	repVals := []string{r11UUID(1600001), r11UUID(1600002), r11UUID(1600001)}
	rc2, rep2, unc2 := replayer.MySQLWriteUUIDRepeatSlotSummaryForTest(repVals)
	if rc2 != 3 || !rep2 || unc2 {
		t.Fatalf("repeating UUID: got recCount=%d repeats=%v unclear=%v, want recCount=3 repeats=true unclear=false",
			rc2, rep2, unc2)
	}
}

// TestMySQL_BareReceiptWrite_ThreeTestsThenWrite_WithStartupAndOwn mirrors the
// live multi-test sequence: 3 tests in a row (T1..T3) with their own writes,
// a startup write carrying one UUID plus 300 pause writes repeating another
// customer UUID, followed by unrecorded-customer writes both between tests
// (after T3) and with T4 open (T4 has 1 own write that must be served once
// before the 199 remaining unrecorded-customer callers are refused).
func TestMySQL_BareReceiptWrite_ThreeTestsThenWrite_WithStartupAndOwn(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const sqlText = "INSERT INTO log(id) VALUES (?)"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{t0.Add(20 * time.Second), t0.Add(50 * time.Second), t0.Add(80 * time.Second)}
	startupCust := r11UUID(1900001)
	pauseCust := r11UUID(1600001)

	for _, openTest := range []bool{false, true} {
		mode := "between_after_3_tests"
		if openTest {
			mode = "open_test4_after_3_tests"
		}
		t.Run(mode, func(t *testing.T) {
			var allMocks []*models.Mock
			var poolNames []string

			// 1 startup write with a distinct UUID (so naive varies[0] is true!)
			su := mkBareOKExecWriteMock("su-0", sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: startupCust},
			}, t0.Add(1*time.Second), 1)
			allMocks = append(allMocks, su)
			poolNames = append(poolNames, su.Name)

			// 300 pause writes all repeating pauseCust
			for i := 0; i < 300; i++ {
				name := fmt.Sprintf("pw-%03d", i)
				ts := pauseAt[i%len(pauseAt)].Add(time.Duration(i) * time.Millisecond)
				m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: pauseCust},
				}, ts, int64(i+2))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}

			// Own write mocks for T1..T4
			ownMocks := make([]*models.Mock, 4)
			for ti := 0; ti < 4; ti++ {
				m := mkMySQLExecMock(fmt.Sprintf("own-tw-%d", ti+1), sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(1000001 + ti)},
				}, 1, windows[ti].Start.Add(1*time.Second))
				m.TestModeInfo.SortOrder = int64(1000 + ti)
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				makeBareOKMock(m)
				ownMocks[ti] = m
				allMocks = append(allMocks, m)
			}

			mm, _, _, _ := setupMySQLBodyKeyDiskEnv(t, allMocks, poolNames, windows, t0, liveNow, false, 64<<20)

			// Run 3 full tests in a row (T1 -> gap -> T2 -> gap -> T3 -> gap),
			// exercising both open-test writes and test transitions so any
			// per-test cache wipe manifests before T4.
			for ti := 0; ti < 3; ti++ {
				mm.ServeExactWorker(poolNames)
				mm.ServeExactTest(windows[ti].TestCase, []*models.Mock{ownMocks[ti]})
				// Trigger an open-test write miss in T1 so ShapeBucketIndex("open|disk")
				// is built during T1 before T2/T3/T4 transitions!
				if ti == 0 {
					probeReq, probeDC := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8800001)},
					})
					probeDC.Database = "shop"
					_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), probeReq, mm, probeDC)
					probeReq2, probeDC2 := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8800002)},
					})
					probeDC2.Database = "shop"
					_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), probeReq2, mm, probeDC2)
				} else {
					twReq, twDC := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(1000001 + ti)},
					})
					twDC.Database = "shop"
					if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), twReq, mm, twDC); err != nil || !ok || resp == nil {
						t.Fatalf("T%d own write: ok=%v err=%v", ti+1, ok, err)
					}
				}
				mm.ReleaseExactTest(windows[ti].TestCase, windows[ti].End)
				mm.ServeExactPool(fmt.Sprintf("gap-%d", ti+1), poolNames)
			}

			wantMaxConfirmed := int64(0)
			if openTest {
				mm.ServeExactWorker(poolNames)
				mm.ServeExactTest("T4", []*models.Mock{ownMocks[3]})
				wantMaxConfirmed = 1 // T4 has 1 own write recording
			}

			// 200 concurrent callers with unrecorded customer UUIDs
			const callers = 200
			var wg sync.WaitGroup
			var confirmed atomic.Int64
			errCh := make(chan error, callers)
			for c := 0; c < callers; c++ {
				wg.Add(1)
				go func(cid int) {
					defer wg.Done()
					req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8900200 + cid)},
					})
					dc.Database = "shop"
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						errCh <- err
						return
					}
					if ok && resp != nil {
						confirmed.Add(1)
					}
				}(c)
			}
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatalf("200x1 err: %v", err)
			}
			if got := confirmed.Load(); got > wantMaxConfirmed {
				t.Fatalf("%s 200x1: confirmed %d/200 unrecorded customer writes, want <= %d", mode, got, wantMaxConfirmed)
			}
		})
	}
}

// TestMySQL_BareReceiptWrite_ExactDuplicateRetriesDoNotTripRepeat verifies that
// identical whole-request duplicate recordings (e.g. exact retries) do not
// falsely mark an otherwise unique per-call UUID column as repeating, while a
// shape where ALL recordings share one constant UUID still refuses unknown IDs.
func TestMySQL_BareReceiptWrite_ExactDuplicateRetriesDoNotTripRepeat(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	const sqlText = "INSERT INTO req_audit(id, day) VALUES (?, ?)"
	eqID := r11UUID(5100001)
	var allMocks []*models.Mock
	var poolNames []string
	// 20 exact whole-request duplicates + 40 distinct UUIDs
	for i := 0; i < 20; i++ {
		name := fmt.Sprintf("eq-%02d", i)
		m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: eqID},
			{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-28"},
		}, t0.Add(20*time.Second+time.Duration(i)*time.Millisecond), int64(i+1))
		allMocks = append(allMocks, m)
		poolNames = append(poolNames, name)
	}
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("un-%02d", i)
		m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(5200001 + i)},
			{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-28"},
		}, t0.Add(21*time.Second+time.Duration(i)*time.Millisecond), int64(100+i))
		allMocks = append(allMocks, m)
		poolNames = append(poolNames, name)
	}
	mm, _, _, _ := setupMySQLBodyKeyDiskEnv(t, allMocks, poolNames, windows, t0, liveNow, false, 64<<20)
	req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(9800001)},
		{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
	})
	dc.Database = "shop"
	if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || resp == nil {
		t.Fatalf("exact duplicate retries must not trip repeat refusal for unique ID column: ok=%v err=%v miss=%s", ok, err, miss)
	}
}

// TestMySQL_BareReceiptWrite_OpenTestOwnFirst_PlainAndList_1And200Callers
// verifies that in an open test, the open test's own write recordings are
// always served first (once each) for both plain UUID columns and JSON-list
// UUID payloads (1 caller and 200 callers), before the outside write guard
// refuses excess unrecorded-customer calls.
func TestMySQL_BareReceiptWrite_OpenTestOwnFirst_PlainAndList_1And200Callers(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}

	for _, isList := range []bool{false, true} {
		for _, nOwn := range []int{1, 200} {
			kind := "plain"
			if isList {
				kind = "list"
			}
			t.Run(fmt.Sprintf("%s_%dcallers", kind, nOwn), func(t *testing.T) {
				sqlText := "INSERT INTO own_first_plain(id) VALUES (?)"
				mkParam := func(u string) string { return u }
				if isList {
					sqlText = "INSERT INTO own_first_list(payload) VALUES (?)"
					mkParam = func(u string) string {
						return fmt.Sprintf(`{"items":[{"id":"%s"}]}`, u)
					}
				}
				recCust := r11UUID(1600050)
				var allMocks []*models.Mock
				var poolNames []string
				for i := 0; i < 300; i++ {
					name := fmt.Sprintf("pool-%03d", i)
					custVal := recCust
					if i >= 295 {
						custVal = r11UUID(1600300 + i)
					}
					m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: mkParam(custVal)},
					}, t0.Add(20*time.Second+time.Duration(i)*time.Millisecond), int64(i+1))
					allMocks = append(allMocks, m)
					poolNames = append(poolNames, name)
				}
				ownMocks := make([]*models.Mock, 0, nOwn)
				for i := 0; i < nOwn; i++ {
					name := fmt.Sprintf("own-%03d", i)
					m := mkMySQLExecMock(name, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: mkParam(r11UUID(6100000 + i))},
					}, 1, windows[1].Start.Add(time.Duration(i+1)*time.Millisecond))
					m.TestModeInfo.SortOrder = int64(500 + i)
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					makeBareOKMock(m)
					ownMocks = append(ownMocks, m)
					allMocks = append(allMocks, m)
				}
				mm, _, _, _ := setupMySQLBodyKeyDiskEnv(t, allMocks, poolNames, windows, t0, liveNow, false, 64<<20)
				mm.ServeExactWorker(poolNames)
				mm.ServeExactTest("T2", ownMocks)

				// nOwn callers with fresh request UUIDs: every caller must get one own recording.
				var wg sync.WaitGroup
				var answered atomic.Int64
				errCh := make(chan error, nOwn)
				for c := 0; c < nOwn; c++ {
					wg.Add(1)
					go func(cid int) {
						defer wg.Done()
						req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeVarString), Value: mkParam(r11UUID(9700000 + cid))},
						})
						dc.Database = "shop"
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						if err != nil {
							errCh <- err
							return
						}
						if ok && resp != nil {
							answered.Add(1)
						}
					}(c)
				}
				wg.Wait()
				close(errCh)
				for err := range errCh {
					t.Fatalf("own callers err: %v", err)
				}
				if got := answered.Load(); got != int64(nOwn) {
					t.Fatalf("%s (%d callers): got %d own writes answered, want %d", kind, nOwn, got, nOwn)
				}

				// Once own recordings are spent, the next unrecorded-UUID write must be refused.
				extraReq, extraDC := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: mkParam(r11UUID(9799999))},
				})
				extraDC.Database = "shop"
				if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), extraReq, mm, extraDC); err != nil {
					t.Fatalf("extra call err: %v", err)
				} else if ok && resp != nil {
					t.Fatalf("%s (%d callers): excess unrecorded write after own spent was confirmed, want refused", kind, nOwn)
				}
			})
		}
	}
}

// TestMySQL_BareReceiptWrite_NonRepeatingInListUUID_RefusedBothStates verifies
// that a never-recorded UUID inside a JSON list on a bare-receipt write is
// refused in BOTH between-tests and open-test states even when every recording
// carried distinct (non-repeating) UUIDs inside the list.
func TestMySQL_BareReceiptWrite_NonRepeatingInListUUID_RefusedBothStates(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const sqlText = "INSERT INTO nonrep_list(payload, made) VALUES (?, ?)"
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}

	for _, openTest := range []bool{false, true} {
		mode := "between"
		if openTest {
			mode = "open"
		}
		t.Run(mode, func(t *testing.T) {
			var allMocks []*models.Mock
			var poolNames []string
			for i := 0; i < 300; i++ {
				name := fmt.Sprintf("nrl-%03d", i)
				payload := fmt.Sprintf(`{"items":[{"id":"%s","duration_ms":%d,"k":"a"}]}`, r11UUID(7100000+i), 10+i)
				m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: payload},
					{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-28"},
				}, t0.Add(20*time.Second+time.Duration(i)*time.Millisecond), int64(i+1))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}
			mm, _, _, _ := setupMySQLBodyKeyDiskEnv(t, allMocks, poolNames, windows, t0, liveNow, openTest, 64<<20)

			// Unrecorded UUID inside list -> refused even though recorded UUIDs never repeated
			badReq, badDC := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf(`{"items":[{"id":"%s","duration_ms":999,"k":"a"}]}`, r11UUID(9910001))},
				{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
			})
			badDC.Database = "shop"
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), badReq, mm, badDC); err != nil {
				t.Fatalf("bad list write err: %v", err)
			} else if ok && resp != nil {
				t.Fatalf("non-repeating in-list new UUID (%s) was confirmed, want refused", mode)
			}

			// Recorded UUID inside list + changed duration_ms + next day -> confirmed
			goodReq, goodDC := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf(`{"items":[{"id":"%s","duration_ms":1234,"k":"a"}]}`, r11UUID(7100010))},
				{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
			})
			goodDC.Database = "shop"
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), goodReq, mm, goodDC); err != nil || !ok || resp == nil {
				t.Fatalf("recorded in-list UUID + new duration_ms (%s): ok=%v err=%v miss=%s", mode, ok, err, miss)
			}
		})
	}
}

// TestMySQL_BareReceiptWrite_MaskedRecordingPeerNotRefused verifies that when
// a write shape has 20 unmasked recordings (customer 1 repeating) plus 1
// masked recording (customer 2 with a masked secret token), the UUID guard
// marks the shape incomplete and never refuses customer 2's recorded write
// across RAM and disk, between tests and open test, plain slot and JSON list.
func TestMySQL_BareReceiptWrite_MaskedRecordingPeerNotRefused(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	cust1 := r11UUID(1600101)
	cust2 := r11UUID(1600102)

	for _, isList := range []bool{false, true} {
		for _, useDisk := range []bool{false, true} {
			for _, openTest := range []bool{false, true} {
				kind := "plain"
				if isList {
					kind = "list"
				}
				store := "ram"
				if useDisk {
					store = "disk"
				}
				state := "between"
				if openTest {
					state = "open"
				}
				t.Run(fmt.Sprintf("%s_%s_%s", kind, store, state), func(t *testing.T) {
					sqlText := "INSERT INTO audit_masked_plain(customer_id, note) VALUES (?, ?)"
					mkCol := func(c string) string { return c }
					if isList {
						sqlText = "INSERT INTO audit_masked_list(payload, note) VALUES (?, ?)"
						mkCol = func(c string) string {
							return fmt.Sprintf(`{"items":[{"customer_id":"%s"}]}`, c)
						}
					}
					var allMocks []*models.Mock
					for i := 0; i < 20; i++ {
						m := mkBareOKExecWriteMock(fmt.Sprintf("unmasked-%02d", i), sqlText, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeVarString), Value: mkCol(cust1)},
							{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf("plain-note-%02d", i)},
						}, t0.Add(20*time.Second+time.Duration(i)*time.Millisecond), int64(i+1))
						allMocks = append(allMocks, m)
					}
					// Customer 2's recording carried a masked secret in note -> HasProvenMasks / Undecided.
					masked := mkBareOKExecWriteMock("masked-cust2", sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: mkCol(cust2)},
						{Type: uint16(mysql.FieldTypeVarString), Value: "[REDACTED]"},
					}, t0.Add(21*time.Second), 21)
					masked.Noise = []string{"[REDACTED]"}
					allMocks = append(allMocks, masked)

					mgr := setupMySQLMeasuredListMockManager(t, allMocks, openTest, false, useDisk, t0, liveNow)

					req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: mkCol(cust2)},
						{Type: uint16(mysql.FieldTypeVarString), Value: "live-secret-token-value-xyz"},
					})
					dc.Database = "shop"
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mgr, dc)
					if err != nil || !ok || resp == nil {
						t.Fatalf("%s/%s/%s: customer 2 masked write must be answered, got ok=%v err=%v miss=%s",
							kind, store, state, ok, err, miss)
					}
				})
			}
		}
	}
}

// TestMySQL_IndexedVsUnindexed_RandomCallsParity runs the exact same
// deterministic sequence of random calls across EVERY MySQL indexed door
// (reads with BodyKey/ShapeBucket, bare-receipt repeating/distinct/in-list
// writes, background writes) down BOTH the indexed fast path (ON) and the
// unindexed reference path (OFF via SetMySQLGiantExactBypassForTest) in
// between-tests and open-test states, at both >64 and >256 pool sizes,
// mixing: a shape recorded ONCE, a new pod/host name, an app-made key, a
// moved date, one masked recording peer, and a never-recorded customer,
// comparing answered/refused outcome, returned row value, and exact spent-mock
// state across every recording.
func TestMySQL_IndexedVsUnindexed_RandomCallsParity(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const (
		sqlRead       = "SELECT payload FROM par_reads WHERE body = ? AND made < ?"
		sqlReadOnce   = "SELECT payload FROM par_once_read WHERE body = ? AND made < ?"
		sqlWriteRep   = "INSERT INTO par_write_rep(customer_id, order_id, made) VALUES (?, ?, ?)"
		sqlWriteAppID = "INSERT INTO par_write_appid(event_id, made) VALUES (?, ?)"
		sqlWriteList  = "INSERT INTO par_write_list(payload, made) VALUES (?, ?)"
		sqlWriteMask  = "INSERT INTO par_write_mask(customer_id, note) VALUES (?, ?)"
		sqlWritePod   = "UPDATE par_heartbeats SET pod_name = ?, updated_at = ? WHERE service = ?"
		sqlWriteOnce  = "INSERT INTO par_once_write(id, made) VALUES (?, ?)"
	)
	recCust := r11UUID(1600201)
	recListU1 := r11UUID(1600211)
	recListU2 := r11UUID(1600212)
	maskCust1 := r11UUID(1600221)
	maskCust2 := r11UUID(1600222)
	onceReadCust := r11UUID(1600231)

	type callSpec struct {
		desc   string
		sql    string
		params []mysql.Parameter
	}

	rng := rand.New(rand.NewSource(20261229))
	const nCust = 8
	calls := make([]callSpec, 0, 64)
	for step := 0; step < 64; step++ {
		switch rng.Intn(10) {
		case 0: // Read recorded customer with fresh request_id + moved date
			ci := rng.Intn(nCust)
			body := fmt.Sprintf(`{"customer":"%s","request_id":"%s"}`, r11UUID(1600300+ci), r11UUID(9400000+step))
			calls = append(calls, callSpec{
				desc: fmt.Sprintf("step%d_read_rec_c%d", step, ci),
				sql:  sqlRead,
				params: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: body},
					{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
				},
			})
		case 1: // Read never-recorded customer
			body := fmt.Sprintf(`{"customer":"%s","request_id":"%s"}`, r11UUID(8800000+step), r11UUID(9410000+step))
			calls = append(calls, callSpec{
				desc: fmt.Sprintf("step%d_read_unrec", step),
				sql:  sqlRead,
				params: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: body},
					{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
				},
			})
		case 2: // Shape recorded ONCE (read with fresh request_id + moved date)
			body := fmt.Sprintf(`{"customer":"%s","request_id":"%s"}`, onceReadCust, r11UUID(9415000+step))
			calls = append(calls, callSpec{
				desc: fmt.Sprintf("step%d_read_once", step),
				sql:  sqlReadOnce,
				params: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: body},
					{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
				},
			})
		case 3: // Write repeating customer + fresh app-made order_id + moved date -> confirmed
			calls = append(calls, callSpec{
				desc: fmt.Sprintf("step%d_write_rec_cust", step),
				sql:  sqlWriteRep,
				params: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: recCust},
					{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(9420000 + step)},
					{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
				},
			})
		case 4: // Write never-recorded customer -> refused
			calls = append(calls, callSpec{
				desc: fmt.Sprintf("step%d_write_unrec_cust", step),
				sql:  sqlWriteRep,
				params: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(8820000 + step)},
					{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(9430000 + step)},
					{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
				},
			})
		case 5: // Write app-made key (distinct UUID in every recording) + moved date -> confirmed
			calls = append(calls, callSpec{
				desc: fmt.Sprintf("step%d_write_appid", step),
				sql:  sqlWriteAppID,
				params: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(9435000 + step)},
					{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
				},
			})
		case 6: // Write JSON list with recorded UUIDs + fresh top-level request_id -> confirmed
			body := fmt.Sprintf(`{"request_id":"%s","items":[{"id":"%s"},{"id":"%s"}]}`,
				r11UUID(9440000+step), recListU1, recListU2)
			calls = append(calls, callSpec{
				desc: fmt.Sprintf("step%d_write_list_rec", step),
				sql:  sqlWriteList,
				params: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: body},
					{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
				},
			})
		case 7: // Write JSON list with never-recorded UUID inside items[] -> refused
			body := fmt.Sprintf(`{"request_id":"%s","items":[{"id":"%s"},{"id":"%s"}]}`,
				r11UUID(9450000+step), recListU1, r11UUID(8850000+step))
			calls = append(calls, callSpec{
				desc: fmt.Sprintf("step%d_write_list_unrec", step),
				sql:  sqlWriteList,
				params: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: body},
					{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
				},
			})
		case 8: // Masked recording peer (customer 2 recorded once with masked note) -> confirmed
			calls = append(calls, callSpec{
				desc: fmt.Sprintf("step%d_write_masked_peer", step),
				sql:  sqlWriteMask,
				params: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: maskCust2},
					{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf("live-secret-%02d", step)},
				},
			})
		case 9: // Background heartbeat with new pod/host name + moved date, plus shape recorded ONCE
			if step%2 == 0 {
				calls = append(calls, callSpec{
					desc: fmt.Sprintf("step%d_bg_new_pod", step),
					sql:  sqlWritePod,
					params: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf("api-pod-live-%02d", step)},
						{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29 12:00:00"},
						{Type: uint16(mysql.FieldTypeVarString), Value: "checkout"},
					},
				})
			} else {
				calls = append(calls, callSpec{
					desc: fmt.Sprintf("step%d_write_once", step),
					sql:  sqlWriteOnce,
					params: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(9460000 + step)},
						{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-29"},
					},
				})
			}
		}
	}

	buildMocks := func(poolTarget int) ([]*models.Mock, []string) {
		var mocks []*models.Mock
		var names []string
		seq := int64(1)
		perCust := 3
		if poolTarget >= 256 {
			perCust = 20 // 8*20 = 160 reads + writes > 256 total
		}
		for ci := 0; ci < nCust; ci++ {
			for k := 0; k < perCust; k++ {
				name := fmt.Sprintf("par-r-%d-%d", ci, k)
				body := fmt.Sprintf(`{"customer":"%s","request_id":"%s"}`, r11UUID(1600300+ci), r11UUID(3100000+int(seq)))
				m := mkCountedSelectExecMock(name, sqlRead, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: body},
					{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-28"},
				}, fmt.Sprintf("row-c%d-%d", ci, k), t0.Add(22*time.Second+time.Duration(seq)*time.Millisecond), seq)
				mocks = append(mocks, m)
				names = append(names, name)
				seq++
			}
		}
		// Shape recorded ONCE (read)
		{
			name := "par-r-once"
			body := fmt.Sprintf(`{"customer":"%s","request_id":"%s"}`, onceReadCust, r11UUID(3190001))
			m := mkCountedSelectExecMock(name, sqlReadOnce, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: body},
				{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-28"},
			}, "row-once", t0.Add(22*time.Second+time.Duration(seq)*time.Millisecond), seq)
			mocks = append(mocks, m)
			names = append(names, name)
			seq++
		}
		writeCount := 20
		if poolTarget >= 256 {
			writeCount = 40
		}
		for i := 0; i < writeCount; i++ {
			name := fmt.Sprintf("par-wr-%02d", i)
			m := mkBareOKExecWriteMock(name, sqlWriteRep, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: recCust},
				{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(3200000 + i)},
				{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-28"},
			}, t0.Add(24*time.Second+time.Duration(i)*time.Millisecond), seq)
			mocks = append(mocks, m)
			names = append(names, name)
			seq++
		}
		for i := 0; i < writeCount; i++ {
			name := fmt.Sprintf("par-wa-%02d", i)
			m := mkBareOKExecWriteMock(name, sqlWriteAppID, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(3250000 + i)},
				{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-28"},
			}, t0.Add(24*time.Second+time.Duration(writeCount+i)*time.Millisecond), seq)
			mocks = append(mocks, m)
			names = append(names, name)
			seq++
		}
		for i := 0; i < writeCount; i++ {
			name := fmt.Sprintf("par-wl-%02d", i)
			body := fmt.Sprintf(`{"request_id":"%s","items":[{"id":"%s"},{"id":"%s"}]}`,
				r11UUID(3300000+i), recListU1, recListU2)
			m := mkBareOKExecWriteMock(name, sqlWriteList, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: body},
				{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-28"},
			}, t0.Add(25*time.Second+time.Duration(i)*time.Millisecond), seq)
			mocks = append(mocks, m)
			names = append(names, name)
			seq++
		}
		// 20 unmasked repeating writes + 1 masked peer recording
		for i := 0; i < 20; i++ {
			name := fmt.Sprintf("par-wm-%02d", i)
			m := mkBareOKExecWriteMock(name, sqlWriteMask, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: maskCust1},
				{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf("note-%02d", i)},
			}, t0.Add(26*time.Second+time.Duration(i)*time.Millisecond), seq)
			mocks = append(mocks, m)
			names = append(names, name)
			seq++
		}
		{
			name := "par-wm-masked"
			m := mkBareOKExecWriteMock(name, sqlWriteMask, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: maskCust2},
				{Type: uint16(mysql.FieldTypeVarString), Value: "[REDACTED]"},
			}, t0.Add(26*time.Second+30*time.Millisecond), seq)
			m.Noise = []string{"[REDACTED]"}
			mocks = append(mocks, m)
			names = append(names, name)
			seq++
		}
		// Background heartbeat recordings with distinct pod names
		for i := 0; i < 4; i++ {
			name := fmt.Sprintf("par-pod-%d", i)
			m := mkBareOKExecWriteMock(name, sqlWritePod, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: fmt.Sprintf("api-pod-rec-%d", i)},
				{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-28 12:00:00"},
				{Type: uint16(mysql.FieldTypeVarString), Value: "checkout"},
			}, t0.Add(27*time.Second+time.Duration(i)*time.Millisecond), seq)
			mocks = append(mocks, m)
			names = append(names, name)
			seq++
		}
		// Shape recorded ONCE (write)
		{
			name := "par-w-once"
			m := mkBareOKExecWriteMock(name, sqlWriteOnce, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: r11UUID(3400001)},
				{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-28"},
			}, t0.Add(28*time.Second), seq)
			mocks = append(mocks, m)
			names = append(names, name)
		}
		return mocks, names
	}

	type callOut struct {
		ok   bool
		row  string
		miss string
	}
	runPath := func(t *testing.T, poolTarget int, useDisk, openTest, bypass bool) ([]callOut, map[string]bool) {
		t.Helper()
		replayer.SetMySQLGiantExactBypassForTest(bypass)
		defer replayer.SetMySQLGiantExactBypassForTest(false)
		mocks, names := buildMocks(poolTarget)
		if len(mocks) <= poolTarget {
			t.Fatalf("pool size %d must exceed %d", len(mocks), poolTarget)
		}
		mm := setupMySQLMeasuredListMockManager(t, mocks, openTest, false, useDisk, t0, liveNow)
		outs := make([]callOut, len(calls))
		for i, cs := range calls {
			req, dc := mkMySQLExecLive(1, cs.sql, cs.params)
			dc.Database = "shop"
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil {
				t.Fatalf("bypass=%v %s err: %v", bypass, cs.desc, err)
			}
			row := ""
			if ok && resp != nil && (cs.sql == sqlRead || cs.sql == sqlReadOnce) {
				row = firstRowString(resp)
			}
			outs[i] = callOut{ok: ok, row: row, miss: miss}
		}
		spent := make(map[string]bool, len(names))
		for _, n := range names {
			spent[n] = mm.MockSpent(n)
		}
		return outs, spent
	}

	for _, poolTarget := range []int{64, 256} {
		for _, useDisk := range []bool{false, true} {
			store := "ram"
			if useDisk {
				store = "disk"
			}
			for _, openTest := range []bool{false, true} {
				mode := "between"
				if openTest {
					mode = "open"
				}
				t.Run(fmt.Sprintf("gt%d_%s_%s", poolTarget, store, mode), func(t *testing.T) {
					idxOut, idxSpent := runPath(t, poolTarget, useDisk, openTest, false)
					refOut, refSpent := runPath(t, poolTarget, useDisk, openTest, true)
					for i, cs := range calls {
						if idxOut[i].ok != refOut[i].ok || idxOut[i].row != refOut[i].row {
							t.Fatalf("gt%d/%s/%s %s mismatch: indexed={ok:%v row:%q miss:%s} vs unindexed={ok:%v row:%q miss:%s}",
								poolTarget, store, mode, cs.desc, idxOut[i].ok, idxOut[i].row, idxOut[i].miss, refOut[i].ok, refOut[i].row, refOut[i].miss)
						}
					}
					for name, refS := range refSpent {
						if idxSpent[name] != refS {
							t.Fatalf("gt%d/%s/%s spent state mismatch on %s: indexed=%v vs unindexed=%v", poolTarget, store, mode, name, idxSpent[name], refS)
						}
					}
				})
			}
		}
	}
}

// TestMySQL_Heartbeat_SingleBootUUID_Confirmed_StartGapOpen mirrors the live
// hbeat- lane (20 prepared INSERT INTO beats (instance_id, at) VALUES (?, ?)
// recordings with ONE boot UUID across all recordings, changing timestamp, and
// bare OK receipt): replay with a NEW boot UUID must confirm at app start,
// between tests (pauses), and with a test open (even without an own test
// mock), matching the released version (7/7), while a shape with >=2 distinct repeating
// UUIDs still refuses a 3rd unrecorded UUID.
func TestMySQL_Heartbeat_SingleBootUUID_Confirmed_StartGapOpen(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 17, 38, 0, 0, time.UTC)
	liveNow := t0.Add(2 * time.Hour)
	const sqlText = "INSERT INTO beats (instance_id, at) VALUES (?, ?)"
	bootRec := r11UUID(8100001)
	bootLive := r11UUID(8200001)

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(20 * time.Second), End: t0.Add(25 * time.Second)},
		{TestCase: "T2", Start: t0.Add(50 * time.Second), End: t0.Add(55 * time.Second)},
		{TestCase: "T3", Start: t0.Add(80 * time.Second), End: t0.Add(85 * time.Second)},
		{TestCase: "T4", Start: t0.Add(110 * time.Second), End: t0.Add(115 * time.Second)},
		{TestCase: "T5", Start: t0.Add(140 * time.Second), End: t0.Add(145 * time.Second)},
	}
	pauseAt := []time.Time{
		t0.Add(5 * time.Second),   // app start (pause 0)
		t0.Add(35 * time.Second),  // pause 1
		t0.Add(65 * time.Second),  // pause 2
		t0.Add(95 * time.Second),  // pause 3 (gap3)
		t0.Add(125 * time.Second), // pause 4
	}

	buildBeatsList := func(seq []string) ([]*models.Mock, []string) {
		allMocks := make([]*models.Mock, 0, len(seq))
		poolNames := make([]string, 0, len(seq))
		for i, u := range seq {
			name := fmt.Sprintf("hbeat-%03d", i)
			ts := pauseAt[i%len(pauseAt)].Add(time.Duration(i) * time.Second)
			m := mkBareOKExecWriteMock(name, sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeVarString), Value: u},
				{Type: uint16(mysql.FieldTypeVarString), Value: ts.Format(time.RFC3339)},
			}, ts, int64(i+1))
			allMocks = append(allMocks, m)
			poolNames = append(poolNames, name)
		}
		return allMocks, poolNames
	}

	repeatN := func(u string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = u
		}
		return out
	}
	interleaveTwo := func(u1, u2 string, n int) []string {
		out := make([]string, n)
		for i := range out {
			if i%2 == 0 {
				out[i] = u1
			} else {
				out[i] = u2
			}
		}
		return out
	}
	mixRepeatAndSingletons := func(rep string, nRep, nSingle, base int) []string {
		out := make([]string, 0, nRep+nSingle)
		for i := 0; i < nRep; i++ {
			out = append(out, rep)
		}
		for i := 0; i < nSingle; i++ {
			out = append(out, r11UUID(base+i))
		}
		return out
	}
	allDistinct := func(n, base int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = r11UUID(base + i)
		}
		return out
	}

	rows := []struct {
		name        string
		seq         []string
		wantConfirm bool
	}{
		{name: "hbeat_one_id_20x", seq: repeatN(bootRec, 20), wantConfirm: true},
		{name: "hbeatonce_one_id_1x", seq: []string{bootRec}, wantConfirm: true},
		{name: "hbeattwo_two_pods_10x_each", seq: interleaveTwo(r11UUID(8300001), r11UUID(8300002), 20), wantConfirm: true},
		{name: "onew_repeat_plus_singletons", seq: mixRepeatAndSingletons(r11UUID(8300010), 15, 5, 8301000), wantConfirm: false},
		{name: "hbeatmix_10_repeat_10_singletons", seq: mixRepeatAndSingletons(r11UUID(8300020), 10, 10, 8302000), wantConfirm: false},
		{name: "neww_all_distinct_20", seq: allDistinct(20, 8303000), wantConfirm: true},
	}

	for _, openTest := range []bool{false, true} {
		mode := "between"
		if openTest {
			mode = "open"
		}
		for _, tc := range rows {
			// Single-recording outside shape has <2 outside mocks so open-test
			// background write intentionally requires >=2 outside recordings;
			// hbeatonce runs at start/between.
			if openTest && len(tc.seq) < 2 {
				continue
			}
			t.Run(tc.name+"_"+mode, func(t *testing.T) {
				allMocks, poolNames := buildBeatsList(tc.seq)
				mm, _, _, _ := setupMySQLBodyKeyDiskEnv(t, allMocks, poolNames, windows, t0, liveNow, openTest, 64<<20)
				req, dc := mkMySQLExecLive(1, sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: bootLive},
					{Type: uint16(mysql.FieldTypeVarString), Value: liveNow.Format(time.RFC3339)},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil {
					t.Fatalf("%s (%s) err: %v", tc.name, mode, err)
				}
				confirmed := ok && resp != nil
				if confirmed != tc.wantConfirm {
					t.Fatalf("%s (%s): confirmed=%v, want %v (miss=%s)", tc.name, mode, confirmed, tc.wantConfirm, miss)
				}
			})
		}
	}
}

var _ = (*wire.DecodeContext)(nil)
