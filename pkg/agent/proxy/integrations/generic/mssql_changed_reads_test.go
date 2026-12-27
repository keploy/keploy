package generic_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// buildTDSPauseRPCBigInt builds a real MS-TDS 0x03 sp_executesql RPC packet
// with a BIGINT (INTNTYPE 0x26, 8-byte LE) @p1 parameter, matching go-mssqldb
// for SELECT n FROM v_more_rdc1/rdc6 WHERE n = 1 AND cnt <> @p1.
func buildTDSPauseRPCBigInt(stmt, paramDecl, paramName string, val int64) []byte {
	allHdr := make([]byte, 22)
	binary.LittleEndian.PutUint32(allHdr[0:4], 22)
	binary.LittleEndian.PutUint32(allHdr[4:8], 18)
	binary.LittleEndian.PutUint16(allHdr[8:10], 2)
	binary.LittleEndian.PutUint32(allHdr[18:22], 1)

	encodeNVarChar := func(name, v string) []byte {
		var b []byte
		nu := utf16.Encode([]rune(name))
		b = append(b, byte(len(nu)))
		for _, r := range nu {
			b = binary.LittleEndian.AppendUint16(b, r)
		}
		b = append(b, 0x00, 0xE7)
		vu := utf16.Encode([]rune(v))
		vBytes := make([]byte, len(vu)*2)
		for i, r := range vu {
			binary.LittleEndian.PutUint16(vBytes[i*2:], r)
		}
		b = binary.LittleEndian.AppendUint16(b, uint16(len(vBytes)))
		b = append(b, 0x09, 0x04, 0xD0, 0x00, 0x34)
		b = binary.LittleEndian.AppendUint16(b, uint16(len(vBytes)))
		b = append(b, vBytes...)
		return b
	}

	encodeBigInt := func(name string, v int64) []byte {
		var b []byte
		nu := utf16.Encode([]rune(name))
		b = append(b, byte(len(nu)))
		for _, r := range nu {
			b = binary.LittleEndian.AppendUint16(b, r)
		}
		b = append(b, 0x00, 0x26, 0x08, 0x08) // status=0, INTNTYPE, maxLen=8, actLen=8
		b = binary.LittleEndian.AppendUint64(b, uint64(v))
		return b
	}

	var body []byte
	body = append(body, allHdr...)
	body = append(body, 0xFF, 0xFF, 10, 0x00, 0x00, 0x00) // sp_executesql (procID 10)
	body = append(body, encodeNVarChar("", stmt)...)
	body = append(body, encodeNVarChar("", paramDecl)...)
	body = append(body, encodeBigInt(paramName, val)...)

	hdr := make([]byte, 8)
	hdr[0] = 0x03
	hdr[1] = 0x01
	binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(body)))
	hdr[6] = 1
	return append(hdr, body...)
}

// buildTDSTabularResp builds a valid MS-TDS 0x04 tabular result packet carrying
// payload, with caller-chosen SPID and packetID so tests cover varying TDS
// packet headers across connections for identical row data.
func buildTDSTabularResp(spid uint16, pktID byte, payload string) []byte {
	hdr := make([]byte, 8)
	hdr[0] = 0x04
	hdr[1] = 0x01
	binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(payload)))
	binary.BigEndian.PutUint16(hdr[4:6], spid)
	hdr[6] = pktID
	hdr[7] = 0
	return append(hdr, []byte(payload)...)
}

// TestMSSQLChangedReads_HeldAndNotHeld_RDUAndRDC verifies SQL Server changed
// reads (UUID filter rdu1/rdu6 and BIGINT counter filter rdc1/rdc6) recorded
// at Pause 0 and asked in Pauses 1..3 both when the runner is HELD (outside
// every test) and when NOT HELD (next test is already open), with and without
// mappings, plus one-notice deduplication, present-pause priority, and
// negative guards (known other customer, different-answer entity ID, two
// customers with different answers, TDS error response, static word, and
// another test's own recording stay refused).
func TestMSSQLChangedReads_HeldAndNotHeld_RDUAndRDC(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	liveNow := base.Add(time.Hour)
	meta := map[string]string{"type": "mocks", "connID": "1"}

	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
		{TestCase: "test-3", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
	}

	rdu1Stmt := "SELECT n FROM v_more_rdu1 WHERE n = 1 AND uid <> @p1"
	rdu6Stmt := "SELECT n FROM v_more_rdu6 WHERE n = 1 AND uid <> @p1"
	rdc1Stmt := "SELECT n FROM v_more_rdc1 WHERE n = 1 AND cnt <> @p1"
	rdc6Stmt := "SELECT n FROM v_more_rdc6 WHERE n = 1 AND cnt <> @p1"

	buildSet := func() (p0Mocks []*models.Mock, t1Own *models.Mock, t2Own *models.Mock) {
		addP0 := func(name string, req, resp []byte, dt time.Duration) {
			m := makeTDSGenericMock(name, req, resp, base.Add(dt), meta, models.LifetimeSession)
			m.TestModeInfo.IsFiltered = false
			p0Mocks = append(p0Mocks, m)
		}
		// Pause 0: rdu1 (1 rec), rdu6 (6 recs), rdc1 (1 rec), rdc6 (6 recs).
		addP0("p0-rdu1-1",
			buildTDSPauseRPC(rdu1Stmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"22222222-2222-4222-8222-000000000201"}),
			buildTDSTabularResp(51, 1, "row-rdu1"), 100*time.Millisecond)
		for j := 1; j <= 6; j++ {
			addP0(fmt.Sprintf("p0-rdu6-%d", j),
				buildTDSPauseRPC(rdu6Stmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{fmt.Sprintf("22222222-2222-4222-8222-0000000002%02d", j)}),
				buildTDSTabularResp(uint16(50+j), byte(j), "row-rdu6"), time.Duration(200+j)*time.Millisecond)
		}
		addP0("p0-rdc1-1",
			buildTDSPauseRPCBigInt(rdc1Stmt, "@p1 bigint", "@p1", 101),
			buildTDSTabularResp(61, 1, "row-rdc1"), 300*time.Millisecond)
		for j := 1; j <= 6; j++ {
			addP0(fmt.Sprintf("p0-rdc6-%d", j),
				buildTDSPauseRPCBigInt(rdc6Stmt, "@p1 bigint", "@p1", int64(100+j)),
				buildTDSTabularResp(uint16(70+j), byte(j), "row-rdc6"), time.Duration(400+j)*time.Millisecond)
		}

		// Open-test own recordings so Test 1 and Test 2 are distinct tests.
		t1Own = makeTDSGenericMock("t1-own-sel",
			buildTDSPauseRPC("SELECT val FROM dbo.t1_items WHERE id = @p1", "@p1 nvarchar(4000)", []string{"@p1"}, []string{"1001"}),
			buildTDSTabularResp(81, 1, "t1-val"), base.Add(11*time.Second), meta, models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true

		t2Own = makeTDSGenericMock("t2-own-sel",
			buildTDSPauseRPC("SELECT val FROM dbo.t2_secret WHERE id = @p1", "@p1 nvarchar(4000)", []string{"@p1"}, []string{"2002"}),
			buildTDSTabularResp(82, 1, "t2-secret-val"), base.Add(26*time.Second), meta, models.LifetimePerTest)
		t2Own.TestModeInfo.IsFiltered = true
		return p0Mocks, t1Own, t2Own
	}

	t.Run("held_outside_pauses_fast_and_full_parity", func(t *testing.T) {
		for _, bypass := range []bool{false, true} {
			name := "fast"
			if bypass {
				name = "full"
			}
			t.Run(name, func(t *testing.T) {
				prev := generic.SetOutsideRuleABypassFastPathForTest(bypass)
				defer generic.SetOutsideRuleABypassFastPathForTest(prev)

				p0Mocks, t1Own, t2Own := buildSet()
				p0Names := make([]string, 0, len(p0Mocks))
				for _, m := range p0Mocks {
					p0Names = append(p0Names, m.Name)
				}

				mm := proxy.NewMockManager(nil, nil, logger)
				defer mm.Close()
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.StageExactBackground(models.RecordedWithS12Routing)
				mm.SeedRecordedWindows(windows)
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, p0Mocks, models.BaseTime, liveNow.Add(time.Hour))
				mm.ServeExactBackground(models.RecordedWithS12Routing, p0Names, p0Names)
				mm.ServeExactPool(models.PoolKeyNone, p0Names)
				// Advance past Test 1 into Pause 1 (HELD outside every test).
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool(models.PoolKeyNone, p0Names)

				for pause := 1; pause <= 3; pause++ {
					checks := []struct {
						label string
						req   []byte
						want  string
					}{
						{"rdu1", buildTDSPauseRPC(rdu1Stmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{fmt.Sprintf("99999999-9999-4999-8999-0000000001%02d", pause)}), "row-rdu1"},
						{"rdu6", buildTDSPauseRPC(rdu6Stmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{fmt.Sprintf("99999999-9999-4999-8999-0000000006%02d", pause)}), "row-rdu6"},
						{"rdc1", buildTDSPauseRPCBigInt(rdc1Stmt, "@p1 bigint", "@p1", int64(50000+pause*10+1)), "row-rdc1"},
						{"rdc6", buildTDSPauseRPCBigInt(rdc6Stmt, "@p1 bigint", "@p1", int64(50000+pause*10+6)), "row-rdc6"},
					}
					for _, ck := range checks {
						ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ck.req}, mm)
						if err != nil || !ok {
							t.Fatalf("HELD %s pause=%d (%s): refused (ok=%v err=%v), want %q", ck.label, pause, name, ok, err, ck.want)
						}
						if got := decodeTDSPauseResp(resp); len(got) < 8 || got[8:] != ck.want {
							t.Fatalf("HELD %s pause=%d (%s): got %q, want suffix %q", ck.label, pause, name, got, ck.want)
						}
					}
				}
			})
		}
	})

	for _, withMappings := range []bool{true, false} {
		modeName := "not_held_with_mappings"
		if !withMappings {
			modeName = "not_held_no_mappings"
		}
		t.Run(modeName, func(t *testing.T) {
			p0Mocks, t1Own, t2Own := buildSet()
			p0Names := make([]string, 0, len(p0Mocks))
			for _, m := range p0Mocks {
				p0Names = append(p0Names, m.Name)
			}

			mm := proxy.NewMockManager(nil, nil, logger)
			defer mm.Close()
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)
			if withMappings {
				mm.StageExactBackground(models.RecordedWithS12Routing)
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, p0Mocks, models.BaseTime, liveNow.Add(time.Hour))
				mm.ServeExactBackground(models.RecordedWithS12Routing, p0Names, p0Names)
				mm.ServeExactPool(models.PoolKeyNone, p0Names)
			}
			// NOT HELD: Test 1 is ALREADY OPEN when Pause 0/1 background reads arrive,
			// then Test 2 is ALREADY OPEN when Pause 1 background reads arrive.
			for round, tc := range []struct {
				testName string
				own      *models.Mock
				win      models.TestWindow
			}{
				{"test-1", t1Own, windows[0]},
				{"test-2", t2Own, windows[1]},
			} {
				if withMappings {
					mm.ServeExactTest(tc.testName, []*models.Mock{tc.own})
				} else {
					// Without mappings.yaml, keploy stages per-test + unfiltered
					// recordings via SetMocksWithWindow (no ServeExactTest).
					mm.SetMocksWithWindow([]*models.Mock{tc.own}, p0Mocks, tc.win.Start, tc.win.End)
				}
				pause := round + 1
				checks := []struct {
					label string
					req   []byte
					want  string
				}{
					{"rdu1", buildTDSPauseRPC(rdu1Stmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-0000000001%02d", pause)}), "row-rdu1"},
					{"rdu6", buildTDSPauseRPC(rdu6Stmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-0000000006%02d", pause)}), "row-rdu6"},
					{"rdc1", buildTDSPauseRPCBigInt(rdc1Stmt, "@p1 bigint", "@p1", int64(50000+pause*10+1)), "row-rdc1"},
					{"rdc6", buildTDSPauseRPCBigInt(rdc6Stmt, "@p1 bigint", "@p1", int64(50000+pause*10+6)), "row-rdc6"},
				}
				for _, ck := range checks {
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ck.req}, mm)
					if err != nil || !ok {
						t.Fatalf("%s %s open=%s: refused (ok=%v err=%v), want %q", modeName, ck.label, tc.testName, ok, err, ck.want)
					}
					if got := decodeTDSPauseResp(resp); len(got) < 8 || got[8:] != ck.want {
						t.Fatalf("%s %s open=%s: got %q, want suffix %q", modeName, ck.label, tc.testName, got, ck.want)
					}
				}
				// Verify another test's own recording is NEVER borrowed by this test.
				otherOwn := t2Own
				if tc.testName == "test-2" {
					otherOwn = t1Own
				}
				otherReq := buildTDSPauseRPC("SELECT val FROM dbo.t2_secret WHERE id = @p1", "@p1 nvarchar(4000)", []string{"@p1"}, []string{"9999"})
				if tc.testName == "test-2" {
					otherReq = buildTDSPauseRPC("SELECT val FROM dbo.t1_items WHERE id = @p1", "@p1 nvarchar(4000)", []string{"@p1"}, []string{"9999"})
				}
				if okOther, respOther, _ := generic.FuzzyMatchForTest(ctx, logger, [][]byte{otherReq}, mm); okOther {
					t.Fatalf("%s open=%s: MUST NOT borrow other test's recording %s, got %q", modeName, tc.testName, otherOwn.Name, decodeTDSPauseResp(respOther))
				}
			}
		})
	}

	t.Run("shared_pause_function_picks_present_pause_first_when_next_test_open", func(t *testing.T) {
		p0RDU6 := makeTDSGenericMock("p0-rdu6-old",
			buildTDSPauseRPC(rdu6Stmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"11111111-1111-4111-8111-111111111111"}),
			buildTDSTabularResp(70, 1, "rdu6-from-pause-0"), base.Add(900*time.Millisecond), meta, models.LifetimeSession)
		p1RDU6 := makeTDSGenericMock("p1-rdu6-present",
			buildTDSPauseRPC(rdu6Stmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"22222222-2222-4222-8222-222222222222"}),
			buildTDSTabularResp(70, 1, "rdu6-from-pause-1"), base.Add(19*time.Second+500*time.Millisecond), meta, models.LifetimeSession)
		p0Rec := makeTDSGenericMock("p0-rdc6-old",
			buildTDSPauseRPCBigInt(rdc6Stmt, "@p1 bigint", "@p1", 101),
			buildTDSTabularResp(71, 1, "row-rdc6"), base.Add(time.Second), meta, models.LifetimeSession)
		p1Rec := makeTDSGenericMock("p1-rdc6-present",
			buildTDSPauseRPCBigInt(rdc6Stmt, "@p1 bigint", "@p1", 201),
			buildTDSTabularResp(72, 1, "row-rdc6"), base.Add(20*time.Second), meta, models.LifetimeSession)
		t1Own := makeTDSGenericMock("t1-own",
			buildTDSPauseRPC("SELECT val FROM dbo.t1_items WHERE id = @p1", "@p1 nvarchar(4000)", []string{"@p1"}, []string{"1001"}),
			buildTDSTabularResp(81, 1, "t1-val"), base.Add(11*time.Second), meta, models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true
		t2Own := makeTDSGenericMock("t2-own",
			buildTDSPauseRPC("SELECT val FROM dbo.t2_items WHERE id = @p1", "@p1 nvarchar(4000)", []string{"@p1"}, []string{"2002"}),
			buildTDSTabularResp(82, 1, "t2-val"), base.Add(26*time.Second), meta, models.LifetimePerTest)
		t2Own.TestModeInfo.IsFiltered = true

		pool := []*models.Mock{p0RDU6, p1RDU6, p0Rec, p1Rec}
		poolNames := []string{p0RDU6.Name, p1RDU6.Name, p0Rec.Name, p1Rec.Name}
		pollNow := base.Add(time.Hour + 21*time.Second)
		mm := proxy.NewMockManager(nil, nil, logger)
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return pollNow, true })
		mm.StageExactBackground(models.RecordedWithS12Routing)
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, pollNow.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, poolNames)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		// Advance through Test 1 -> Pause 1 -> Test 2 so present pause is Pause 1.
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})

		liveRDU6 := buildTDSPauseRPC(rdu6Stmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"99999999-9999-4999-8999-999999999999"})
		okU, respU, errU := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveRDU6}, mm)
		if errU != nil || !okU {
			t.Fatalf("open=test-2 rdu6: refused (ok=%v err=%v), want rdu6-from-pause-1", okU, errU)
		}
		if got := decodeTDSPauseResp(respU); len(got) < 8 || got[8:] != "rdu6-from-pause-1" {
			t.Fatalf("open=test-2 rdu6: shared pause function must pick Pause 1 first, got %q", got)
		}

		liveReq := buildTDSPauseRPCBigInt(rdc6Stmt, "@p1 bigint", "@p1", 50021)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm)
		if err != nil || !ok {
			t.Fatalf("open=test-2 rdc6: refused (ok=%v err=%v), want row-rdc6 from Pause 1 (SPID 72)", ok, err)
		}
		gotRaw := decodeTDSPauseResp(resp)
		if len(gotRaw) < 8 || gotRaw[8:] != "row-rdc6" || binary.BigEndian.Uint16([]byte(gotRaw[4:6])) != 72 {
			t.Fatalf("open=test-2 rdc6: must pick Pause 1 (SPID 72) with row-rdc6, got spid=%d suffix=%q",
				binary.BigEndian.Uint16([]byte(gotRaw[4:6])), gotRaw[8:])
		}
	})

	t.Run("negative_guards_stay_refused_held_and_not_held", func(t *testing.T) {
		// 1. Different-answer entity ID lookup (SELECT value FROM own WHERE id = @p1)
		//    with distinct answers own-1000001 vs own-1000002 -> live 9999999 MUST stay refused.
		// 2. Two customers with different answers (WHERE cust = @p1: alice & bob -> live charlie MUST stay refused).
		// 3. Known other customer from recorded set (WHERE acct = @p1: acct-alice recorded, acct-bob known -> MUST stay refused).
		// 4. Different static word (WHERE env = @p1: ci & prod recorded, live staging) MUST stay refused.
		idStmt := "SELECT value FROM dbo.own WHERE id = @p1"
		custStmt := "SELECT val FROM dbo.orders WHERE cust = @p1"
		acctStmt := "SELECT val FROM dbo.accounts WHERE acct = @p1"
		envStmt := "SELECT val FROM dbo.settings WHERE env = @p1"

		mID1 := makeTDSGenericMock("p0-id-1", buildTDSPauseRPCBigInt(idStmt, "@p1 bigint", "@p1", 1000001),
			buildTDSTabularResp(51, 1, "own-1000001"), base.Add(100*time.Millisecond), meta, models.LifetimeSession)
		mID2 := makeTDSGenericMock("p0-id-2", buildTDSPauseRPCBigInt(idStmt, "@p1 bigint", "@p1", 1000002),
			buildTDSTabularResp(52, 1, "own-1000002"), base.Add(110*time.Millisecond), meta, models.LifetimeSession)
		mCustAlice := makeTDSGenericMock("p0-cust-alice", buildTDSPauseRPC(custStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"alice-corp"}),
			buildTDSTabularResp(53, 1, "alice-orders"), base.Add(120*time.Millisecond), meta, models.LifetimeSession)
		mCustBob := makeTDSGenericMock("p0-cust-bob", buildTDSPauseRPC(custStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"bob-corp"}),
			buildTDSTabularResp(54, 1, "bob-orders"), base.Add(125*time.Millisecond), meta, models.LifetimeSession)
		mAcctAlice := makeTDSGenericMock("p0-acct-alice", buildTDSPauseRPC(acctStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"acct-alice"}),
			buildTDSTabularResp(55, 1, "acct-alice-data"), base.Add(128*time.Millisecond), meta, models.LifetimeSession)
		mEnvCI := makeTDSGenericMock("p0-env-ci", buildTDSPauseRPC(envStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"ci"}),
			buildTDSTabularResp(56, 1, "same-cfg"), base.Add(130*time.Millisecond), meta, models.LifetimeSession)
		mEnvProd := makeTDSGenericMock("p0-env-prod", buildTDSPauseRPC(envStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"prod"}),
			buildTDSTabularResp(57, 1, "same-cfg"), base.Add(140*time.Millisecond), meta, models.LifetimeSession)
		// Another recorded mock carrying "acct-bob" so IsKnownRecordedValue("acct-bob") == true.
		t1Own := &models.Mock{
			Version: models.GetVersion(),
			Name:    "t1-other-acct",
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: base.Add(11 * time.Second),
				ResTimestampMock: base.Add(11*time.Second + 2*time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: `{"op":"profile","acct":"acct-bob"}`}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: `{"ok":true}`}},
				}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}

		pool := []*models.Mock{mID1, mID2, mCustAlice, mCustBob, mAcctAlice, mEnvCI, mEnvProd}
		poolNames := []string{mID1.Name, mID2.Name, mCustAlice.Name, mCustBob.Name, mAcctAlice.Name, mEnvCI.Name, mEnvProd.Name}
		allRecorded := append(append([]*models.Mock(nil), pool...), t1Own)

		for _, openTest := range []bool{false, true} {
			mode := "held"
			if openTest {
				mode = "not_held"
			}
			mm := proxy.NewMockManager(nil, nil, logger)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.StageExactBackground(models.RecordedWithS12Routing)
			mm.SeedRecordedWindows(windows)
			mm.SetRecordedAll(func(visit func(string, func() (*models.Mock, error)) bool) error {
				for _, rec := range allRecorded {
					cur := rec.DeepCopy()
					if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, liveNow.Add(time.Hour))
			mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, poolNames)
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			if !openTest {
				mm.ServeExactPool(models.PoolKeyNone, poolNames)
			}

			refusals := []struct {
				label string
				req   []byte
			}{
				{"different_answer_entity_id", buildTDSPauseRPCBigInt(idStmt, "@p1 bigint", "@p1", 9999999)},
				{"two_customers_different_answers", buildTDSPauseRPC(custStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"charlie-corp"})},
				{"known_other_customer", buildTDSPauseRPC(acctStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"acct-bob"})},
				{"different_static_word", buildTDSPauseRPC(envStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"staging"})},
			}
			for _, rf := range refusals {
				if ok, resp, _ := generic.FuzzyMatchForTest(ctx, logger, [][]byte{rf.req}, mm); ok {
					mm.Close()
					t.Fatalf("NEGATIVE %s (%s): MUST stay refused, but served %q", rf.label, mode, decodeTDSPauseResp(resp))
				}
			}
			mm.Close()
		}
	})

	t.Run("one_notice_per_shape_and_tds_error_response_refused", func(t *testing.T) {
		p0Mocks, t1Own, _ := buildSet()
		p0Names := make([]string, 0, len(p0Mocks))
		for _, m := range p0Mocks {
			p0Names = append(p0Names, m.Name)
		}
		core, obs := observer.New(zapcore.InfoLevel)
		obsLogger := zap.New(core)

		mm := proxy.NewMockManager(nil, nil, obsLogger)
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.StageExactBackground(models.RecordedWithS12Routing)
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, p0Mocks, models.BaseTime, liveNow.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, p0Names, p0Names)
		mm.ServeExactPool(models.PoolKeyNone, p0Names)
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		obs.TakeAll()

		for i := 1; i <= 3; i++ {
			req := buildTDSPauseRPCBigInt(rdc6Stmt, "@p1 bigint", "@p1", int64(60000+i))
			ok, resp, err := generic.FuzzyMatchForTest(ctx, obsLogger, [][]byte{req}, mm)
			if err != nil || !ok {
				t.Fatalf("repeat rdc6 call %d: refused (ok=%v err=%v)", i, ok, err)
			}
			if got := decodeTDSPauseResp(resp); len(got) < 8 || got[8:] != "row-rdc6" {
				t.Fatalf("repeat rdc6 call %d: got %q, want row-rdc6", i, got)
			}
		}
		if n := obs.FilterMessage("generic: call outside every test answered non-consumingly by second look").Len(); n != 1 {
			t.Fatalf("3 repeated open-test rdc6 calls must emit exactly 1 second-look notice, got %d (all=%v)", n, obs.All())
		}

		// If one recording of a multi-counter query carries a TDS 0xAA ERROR
		// packet, the same-answer plain-counter allowance must refuse.
		errStmt := "SELECT n FROM v_more_rdc_err WHERE n = 1 AND cnt <> @p1"
		tdsErrPkt := []byte{0x04, 0x01, 0x00, 0x0c, 0x00, 0x33, 0x01, 0x00, 0xaa, 0x00, 0x00, 0x00}
		e1 := makeTDSGenericMock("p0-err-1", buildTDSPauseRPCBigInt(errStmt, "@p1 bigint", "@p1", 101),
			buildTDSTabularResp(51, 1, "row-ok"), base.Add(100*time.Millisecond), meta, models.LifetimeSession)
		e2 := makeTDSGenericMock("p0-err-2", buildTDSPauseRPCBigInt(errStmt, "@p1 bigint", "@p1", 102),
			tdsErrPkt, base.Add(110*time.Millisecond), meta, models.LifetimeSession)
		mmErr := proxy.NewMockManager(nil, nil, logger)
		defer mmErr.Close()
		mmErr.SetExactMatching(true)
		mmErr.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmErr.StageExactBackground(models.RecordedWithS12Routing)
		mmErr.SeedRecordedWindows(windows)
		mmErr.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{e1, e2}, models.BaseTime, liveNow.Add(time.Hour))
		mmErr.ServeExactBackground(models.RecordedWithS12Routing, []string{e1.Name, e2.Name}, []string{e1.Name, e2.Name})
		mmErr.ServeExactPool(models.PoolKeyNone, []string{e1.Name, e2.Name})
		liveErrReq := buildTDSPauseRPCBigInt(errStmt, "@p1 bigint", "@p1", 50099)
		if ok, resp, _ := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveErrReq}, mmErr); ok {
			t.Fatalf("TDS 0xAA error response in pool must stay refused, got %q", decodeTDSPauseResp(resp))
		}
	})
}

// TestMSSQLChangedReads_R2_BlockersAndParity verifies canonical digest parity
// for between-test TDS UPDATE writes, present-pause consumption and second-look
// rotation (r1, r2, r3, r3) for time-parameter polls and UUID reads, A/A/B
// isolation, concurrent -race safety, cross-pause distinct entity ID refusal,
// read-only TDS 0xAA error detection, and randomized fast-vs-full parity.
func TestMSSQLChangedReads_R2_BlockersAndParity(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	liveNow := base.Add(time.Hour)
	meta := map[string]string{"type": "mocks", "connID": "1"}

	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
	}

	t1Own := makeTDSGenericMock("t1-own",
		buildTDSPauseRPC("SELECT val FROM dbo.t1_items WHERE id = @p1", "@p1 nvarchar(4000)", []string{"@p1"}, []string{"1001"}),
		buildTDSTabularResp(81, 1, "t1-val"), base.Add(11*time.Second), meta, models.LifetimePerTest)
	t1Own.TestModeInfo.IsFiltered = true
	t2Own := makeTDSGenericMock("t2-own",
		buildTDSPauseRPC("SELECT val FROM dbo.t2_items WHERE id = @p1", "@p1 nvarchar(4000)", []string{"@p1"}, []string{"2002"}),
		buildTDSTabularResp(82, 1, "t2-val"), base.Add(26*time.Second), meta, models.LifetimePerTest)
	t2Own.TestModeInfo.IsFiltered = true

	t.Run("between_test_tds_update_canonical_digest_served", func(t *testing.T) {
		updStmt := "UPDATE job_state SET state = @p1 WHERE job = @p2"
		u1 := makeTDSGenericMock("p0-upd-1",
			buildTDSPauseRPC(updStmt, "@p1 nvarchar(4000),@p2 nvarchar(4000)", []string{"@p1", "@p2"}, []string{"finished", "cleanup"}),
			buildTDSTabularResp(51, 1, "1-row-affected"), base.Add(100*time.Millisecond), meta, models.LifetimeSession)
		u2 := makeTDSGenericMock("p0-upd-2",
			buildTDSPauseRPC(updStmt, "@p1 nvarchar(4000),@p2 nvarchar(4000)", []string{"@p1", "@p2"}, []string{"skipped", "refresh"}),
			buildTDSTabularResp(52, 2, "1-row-affected"), base.Add(200*time.Millisecond), meta, models.LifetimeSession)
		pool := []*models.Mock{u1, u2}
		poolNames := []string{u1.Name, u2.Name}

		mm := proxy.NewMockManager(nil, nil, logger)
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.StageExactBackground(models.RecordedWithS12Routing)
		mm.SeedRecordedWindows(windows)
		knownValRec := &models.Mock{
			Version: models.GetVersion(),
			Name:    "t1-known-job-states",
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: base.Add(11 * time.Second),
				ResTimestampMock: base.Add(11*time.Second + 2*time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: `{"state":"skipped","job":"cleanup"}`}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: `{"ok":true}`}},
				}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		allRec := []*models.Mock{u1, u2, knownValRec}
		mm.SetRecordedAll(func(visit func(string, func() (*models.Mock, error)) bool) error {
			for _, rec := range allRec {
				cp := rec.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, liveNow.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, poolNames)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		liveUpd := buildTDSPauseRPC(updStmt, "@p1 nvarchar(4000),@p2 nvarchar(4000)", []string{"@p1", "@p2"}, []string{"skipped", "cleanup"})
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveUpd}, mm)
		if err != nil || !ok {
			t.Fatalf("between-test TDS UPDATE with real non-zero TDS headers must be served, got ok=%v err=%v", ok, err)
		}
		if got := decodeTDSPauseResp(resp); len(got) < 8 || got[8:] != "1-row-affected" {
			t.Fatalf("between-test TDS UPDATE got %q, want 1-row-affected", got)
		}
	})

	t.Run("open_test_time_poll_and_uuid_advance_r1_r2_r3_r3_and_aab", func(t *testing.T) {
		pollStmt := "SELECT id FROM dbo.outbox WHERE next_run_at <= @p1"
		p1 := makeTDSGenericMock("p1-poll-1",
			buildTDSPauseRPC(pollStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"2026-12-27T12:00:18Z"}),
			buildTDSTabularResp(61, 1, "row-A"), base.Add(18*time.Second), meta, models.LifetimeSession)
		p2 := makeTDSGenericMock("p1-poll-2",
			buildTDSPauseRPC(pollStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"2026-12-27T12:00:19Z"}),
			buildTDSTabularResp(62, 1, "empty-1"), base.Add(19*time.Second), meta, models.LifetimeSession)
		p3 := makeTDSGenericMock("p1-poll-3",
			buildTDSPauseRPC(pollStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"2026-12-27T12:00:20Z"}),
			buildTDSTabularResp(63, 1, "empty-2"), base.Add(20*time.Second), meta, models.LifetimeSession)

		uuidStmt := "SELECT n FROM v_more_rdu_seq WHERE n = 1 AND uid <> @p1"
		u1 := makeTDSGenericMock("p1-uuid-1",
			buildTDSPauseRPC(uuidStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"11111111-1111-4111-8111-000000000001"}),
			buildTDSTabularResp(64, 1, "u-r1"), base.Add(18*time.Second+100*time.Millisecond), meta, models.LifetimeSession)
		u2 := makeTDSGenericMock("p1-uuid-2",
			buildTDSPauseRPC(uuidStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"11111111-1111-4111-8111-000000000002"}),
			buildTDSTabularResp(65, 1, "u-r2"), base.Add(19*time.Second+100*time.Millisecond), meta, models.LifetimeSession)
		u3 := makeTDSGenericMock("p1-uuid-3",
			buildTDSPauseRPC(uuidStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"11111111-1111-4111-8111-000000000003"}),
			buildTDSTabularResp(66, 1, "u-r3"), base.Add(20*time.Second+100*time.Millisecond), meta, models.LifetimeSession)

		// Pause-0 UUID reads used in fallback stage when present pause has none.
		p0UUIDStmt := "SELECT n FROM v_more_rdu_p0 WHERE n = 1 AND uid <> @p1"
		f1 := makeTDSGenericMock("p0-fb-1",
			buildTDSPauseRPC(p0UUIDStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"33333333-3333-4333-8333-000000000001"}),
			buildTDSTabularResp(67, 1, "fb-r1"), base.Add(100*time.Millisecond), meta, models.LifetimeSession)
		f2 := makeTDSGenericMock("p0-fb-2",
			buildTDSPauseRPC(p0UUIDStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"33333333-3333-4333-8333-000000000002"}),
			buildTDSTabularResp(68, 1, "fb-r2"), base.Add(200*time.Millisecond), meta, models.LifetimeSession)
		f3 := makeTDSGenericMock("p0-fb-3",
			buildTDSPauseRPC(p0UUIDStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"33333333-3333-4333-8333-000000000003"}),
			buildTDSTabularResp(69, 1, "fb-r3"), base.Add(300*time.Millisecond), meta, models.LifetimeSession)

		// Separate shape B for A, A, B isolation.
		bStmt := "SELECT n FROM v_more_rdu_b WHERE n = 1 AND uid <> @p1"
		b1 := makeTDSGenericMock("p1-b-1",
			buildTDSPauseRPC(bStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"44444444-4444-4444-8444-000000000001"}),
			buildTDSTabularResp(70, 1, "b-only"), base.Add(21*time.Second), meta, models.LifetimeSession)

		pool := []*models.Mock{p1, p2, p3, u1, u2, u3, f1, f2, f3, b1}
		poolNames := make([]string, 0, len(pool))
		for _, m := range pool {
			poolNames = append(poolNames, m.Name)
		}

		pollNow := base.Add(time.Hour + 21*time.Second)
		mm := proxy.NewMockManager(nil, nil, logger)
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return pollNow, true })
		mm.StageExactBackground(models.RecordedWithS12Routing)
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, pollNow.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, poolNames)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})

		// (a) Time-parameter poll in Pause 1: MUST advance row-A, empty-1, empty-2, empty-2.
		wantPolls := []string{"row-A", "empty-1", "empty-2", "empty-2"}
		for i, want := range wantPolls {
			ts := fmt.Sprintf("2026-12-27T13:00:%02dZ", 18+i)
			req := buildTDSPauseRPC(pollStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{ts})
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
			if err != nil || !ok {
				t.Fatalf("time poll call %d: refused (ok=%v err=%v), want %q", i+1, ok, err, want)
			}
			if got := decodeTDSPauseResp(resp); len(got) < 8 || got[8:] != want {
				t.Fatalf("time poll call %d: got %q, want %q", i+1, got[8:], want)
			}
		}

		// (b) Present-pause UUID read + A, A, B isolation: u-r1, u-r2, u-r3, u-r3 then b-only.
		wantUUIDs := []string{"u-r1", "u-r2", "u-r3", "u-r3"}
		for i, want := range wantUUIDs {
			req := buildTDSPauseRPC(uuidStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{fmt.Sprintf("99999999-9999-4999-8999-0000000001%02d", i+1)})
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
			if err != nil || !ok {
				t.Fatalf("present-pause UUID call %d: refused (ok=%v err=%v), want %q", i+1, ok, err, want)
			}
			if got := decodeTDSPauseResp(resp); len(got) < 8 || got[8:] != want {
				t.Fatalf("present-pause UUID call %d: got %q, want %q", i+1, got[8:], want)
			}
		}
		bReq := buildTDSPauseRPC(bStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{"99999999-9999-4999-8999-000000000999"})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{bReq}, mm); err != nil || !ok || decodeTDSPauseResp(resp)[8:] != "b-only" {
			t.Fatalf("A/A/B shape B call: got ok=%v err=%v resp=%q, want b-only", ok, err, decodeTDSPauseResp(resp))
		}

		// (c) Non-consuming fallback UUID read (Pause 0 only): MUST rotate fb-r1, fb-r2, fb-r3, fb-r3.
		// Pre-consume all 3 in store to prove already-used startup recordings still rotate and repeat.
		for _, fm := range []*models.Mock{f1, f2, f3} {
			mm.MarkMockAsUsed(*fm)
		}
		wantFB := []string{"fb-r1", "fb-r2", "fb-r3", "fb-r3"}
		for i, want := range wantFB {
			req := buildTDSPauseRPC(p0UUIDStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{fmt.Sprintf("88888888-8888-4888-8888-0000000002%02d", i+1)})
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
			if err != nil || !ok {
				t.Fatalf("fallback UUID call %d: refused (ok=%v err=%v), want %q", i+1, ok, err, want)
			}
			if got := decodeTDSPauseResp(resp); len(got) < 8 || got[8:] != want {
				t.Fatalf("fallback UUID call %d: got %q, want %q", i+1, got[8:], want)
			}
		}

		// (d) Concurrent -race safety: 8 goroutines calling the open-test read door concurrently.
		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				req := buildTDSPauseRPC(p0UUIDStmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{fmt.Sprintf("77777777-7777-4777-8777-0000000003%02d", id)})
				ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
				if err != nil || !ok {
					errCh <- fmt.Errorf("concurrent goroutine %d failed: ok=%v err=%v", id, ok, err)
				}
			}(g)
		}
		wg.Wait()
		close(errCh)
		for cerr := range errCh {
			t.Fatal(cerr)
		}
	})

	t.Run("cross_pause_distinct_entity_id_refused_in_open_test", func(t *testing.T) {
		idStmt := "SELECT value FROM dbo.own WHERE id = @p1"
		p0ID := makeTDSGenericMock("p0-id-1", buildTDSPauseRPCBigInt(idStmt, "@p1 bigint", "@p1", 1000001),
			buildTDSTabularResp(51, 1, "own-1000001"), base.Add(100*time.Millisecond), meta, models.LifetimeSession)
		p1ID := makeTDSGenericMock("p1-id-2", buildTDSPauseRPCBigInt(idStmt, "@p1 bigint", "@p1", 1000002),
			buildTDSTabularResp(52, 1, "own-1000002"), base.Add(20*time.Second), meta, models.LifetimeSession)
		pool := []*models.Mock{p0ID, p1ID}
		poolNames := []string{p0ID.Name, p1ID.Name}

		pollNow := base.Add(time.Hour + 21*time.Second)
		mm := proxy.NewMockManager(nil, nil, logger)
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return pollNow, true })
		mm.StageExactBackground(models.RecordedWithS12Routing)
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, pollNow.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, poolNames)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})

		liveUnknown := buildTDSPauseRPCBigInt(idStmt, "@p1 bigint", "@p1", 9999999)
		if ok, resp, _ := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveUnknown}, mm); ok {
			t.Fatalf("cross-pause distinct entity IDs (Pause 0 own-1000001 vs Pause 1 own-1000002) MUST refuse live 9999999 in Test 2, got %q", decodeTDSPauseResp(resp))
		}
	})

	t.Run("random_fast_vs_full_parity_held_and_open_test", func(t *testing.T) {
		rdc6Stmt := "SELECT n FROM v_more_rdc6 WHERE n = 1 AND cnt <> @p1"
		idStmt := "SELECT value FROM dbo.own WHERE id = @p1"
		var pool []*models.Mock
		for j := 1; j <= 10; j++ {
			pool = append(pool, makeTDSGenericMock(fmt.Sprintf("p0-rdc-%d", j),
				buildTDSPauseRPCBigInt(rdc6Stmt, "@p1 bigint", "@p1", int64(100+j)),
				buildTDSTabularResp(uint16(50+j), byte(j), "row-rdc6"), base.Add(time.Duration(100+j)*time.Millisecond), meta, models.LifetimeSession))
		}
		pool = append(pool,
			makeTDSGenericMock("p0-own-1", buildTDSPauseRPCBigInt(idStmt, "@p1 bigint", "@p1", 1000001),
				buildTDSTabularResp(71, 1, "own-1000001"), base.Add(200*time.Millisecond), meta, models.LifetimeSession),
			makeTDSGenericMock("p1-own-2", buildTDSPauseRPCBigInt(idStmt, "@p1 bigint", "@p1", 1000002),
				buildTDSTabularResp(72, 1, "own-1000002"), base.Add(20*time.Second), meta, models.LifetimeSession),
		)
		poolNames := make([]string, 0, len(pool))
		for _, m := range pool {
			poolNames = append(poolNames, m.Name)
		}

		runSeq := func(bypass bool) []string {
			prev := generic.SetOutsideRuleABypassFastPathForTest(bypass)
			defer generic.SetOutsideRuleABypassFastPathForTest(prev)

			mm := proxy.NewMockManager(nil, nil, logger)
			defer mm.Close()
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.StageExactBackground(models.RecordedWithS12Routing)
			mm.SeedRecordedWindows(windows)
			mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, liveNow.Add(time.Hour))
			mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, poolNames)
			mm.ServeExactPool(models.PoolKeyNone, poolNames)

			rng := rand.New(rand.NewSource(20261227))
			results := make([]string, 0, 40)
			for step := 0; step < 40; step++ {
				if step == 20 {
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					mm.ServeExactPool(models.PoolKeyNone, poolNames)
					mm.ServeExactTest("test-2", []*models.Mock{t2Own})
				}
				var req []byte
				if rng.Intn(2) == 0 {
					req = buildTDSPauseRPCBigInt(rdc6Stmt, "@p1 bigint", "@p1", int64(50000+rng.Intn(1000)))
				} else {
					req = buildTDSPauseRPCBigInt(idStmt, "@p1 bigint", "@p1", int64(9000000+rng.Intn(1000)))
				}
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
				if err != nil {
					t.Fatalf("bypass=%v step=%d unexpected err=%v", bypass, step, err)
				}
				if !ok {
					results = append(results, "REFUSED")
				} else {
					results = append(results, decodeTDSPauseResp(resp)[8:])
				}
			}
			return results
		}

		fastRes := runSeq(false)
		fullRes := runSeq(true)
		for i := range fastRes {
			if fastRes[i] != fullRes[i] {
				t.Fatalf("random parity mismatch at step %d: fast=%q full=%q", i, fastRes[i], fullRes[i])
			}
		}
	})
}
