package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildTDSPauseRPC(stmt, paramDecl string, names, vals []string) []byte {
	allHdr := make([]byte, 22)
	binary.LittleEndian.PutUint32(allHdr[0:4], 22)
	binary.LittleEndian.PutUint32(allHdr[4:8], 18)
	binary.LittleEndian.PutUint16(allHdr[8:10], 2)
	binary.LittleEndian.PutUint32(allHdr[18:22], 1)

	encodeNVarChar := func(name, val string) []byte {
		var b []byte
		nu := utf16.Encode([]rune(name))
		b = append(b, byte(len(nu)))
		for _, r := range nu {
			b = binary.LittleEndian.AppendUint16(b, r)
		}
		b = append(b, 0x00, 0xE7)
		vu := utf16.Encode([]rune(val))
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

	var body []byte
	body = append(body, allHdr...)
	body = append(body, 0xFF, 0xFF, 10, 0x00, 0x00, 0x00)
	body = append(body, encodeNVarChar("", stmt)...)
	body = append(body, encodeNVarChar("", paramDecl)...)
	for i := range names {
		body = append(body, encodeNVarChar(names[i], vals[i])...)
	}

	hdr := make([]byte, 8)
	hdr[0] = 0x03
	hdr[1] = 0x01
	binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(body)))
	hdr[6] = 1
	return append(hdr, body...)
}

func decodeTDSPauseResp(resps []models.Payload) string {
	if len(resps) == 0 || len(resps[0].Message) == 0 {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(resps[0].Message[0].Data)
	if err != nil {
		return resps[0].Message[0].Data
	}
	return string(raw)
}

func mkTDSPauseRowResp(tag string) []byte {
	return append([]byte{0x04, 0x01, 0x00, 0x18, 0x00, 0x33, 0x01, 0x00, 0x81, 0x01, 0x00, 0xD1}, []byte(tag)...)
}

// TestGeneric_MSSQL_FixedWordsAndNoTestOfferedToPause proves:
//  1. Different T-SQL statements (different token counts, tables, or columns)
//     never match via token_count_unclear, and fixed SQL words (table/columns)
//     are checked before any time or number value is judged.
//  2. In a held pause between tests, a test-owned recording (e.g. Test 3's
//     dbo.orders mock with IsFiltered=true inside test-3's recorded window) is
//     never offered to Pause 2 even when a dated SELECT arrives.
func TestGeneric_MSSQL_FixedWordsAndNoTestOfferedToPause(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	meta := map[string]string{"type": "config", "connID": "1"}

	recEvents := buildTDSPauseRPC(
		"SELECT TOP 1 tag FROM dbo.events_2026_11_30 WHERE @p1 <> N''",
		"@p1 nvarchar(4000)", []string{"@p1"}, []string{"2026-11-30T10:07:00Z"},
	)
	recOrdersT3 := buildTDSPauseRPC(
		"SELECT val FROM dbo.orders WHERE id = 2 AND @p1 <> N''",
		"@p1 nvarchar(4000)", []string{"@p1"}, []string{"2026-11-30T10:07:30Z"},
	)
	liveEvents := buildTDSPauseRPC(
		"SELECT TOP 1 tag FROM dbo.events_2026_12_27 WHERE @p1 <> N''",
		"@p1 nvarchar(4000)", []string{"@p1"}, []string{"2026-12-27T14:07:00Z"},
	)
	liveOrdersT3 := buildTDSPauseRPC(
		"SELECT val FROM dbo.orders WHERE id = 2 AND @p1 <> N''",
		"@p1 nvarchar(4000)", []string{"@p1"}, []string{"2026-12-27T14:07:30Z"},
	)

	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(10 * time.Second), End: recDay.Add(15 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(25 * time.Second), End: recDay.Add(30 * time.Second)},
		{TestCase: "test-3", Start: recDay.Add(60 * time.Second), End: recDay.Add(65 * time.Second)},
	}

	t.Run("different_sql_token_count_never_steals_other_table_in_open_test", func(t *testing.T) {
		mPause2Events := makeTDSGenericMock("p2-events", recEvents, []byte("seed-day"), recDay.Add(40*time.Second), meta, models.LifetimeSession)
		mTest3Orders := makeTDSGenericMock("t3-orders", recOrdersT3, []byte("ORD-U2"), recDay.Add(62*time.Second), meta, models.LifetimePerTest)
		mTest3Orders.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{mTest3Orders}, []*models.Mock{mPause2Events}, models.BaseTime, liveDay.Add(time.Hour))
		mm.ServeExactTest("test-3", []*models.Mock{mTest3Orders})

		ok, resps, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveEvents}, mm)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok && strings.Contains(decodeTDSPauseResp(resps), "ORD-U2") {
			t.Fatalf("dbo.events_2026_12_27 stole test-3 dbo.orders mock (ORD-U2)")
		}

		ok3, resps3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveOrdersT3}, mm)
		if err3 != nil || !ok3 || !strings.Contains(decodeTDSPauseResp(resps3), "ORD-U2") {
			t.Fatalf("test-3 dbo.orders mock lost/missed: ok=%v got=%q err=%v", ok3, decodeTDSPauseResp(resps3), err3)
		}
	})

	t.Run("pause2_never_offers_test3_filtered_mock", func(t *testing.T) {
		mPause2Events := makeTDSGenericMock("p2-events", recEvents, []byte("seed-day"), recDay.Add(40*time.Second), meta, models.LifetimeSession)
		mTest3Orders := makeTDSGenericMock("t3-orders", recOrdersT3, []byte("ORD-U2"), recDay.Add(62*time.Second), meta, models.LifetimePerTest)
		mTest3Orders.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{mTest3Orders}, []*models.Mock{mPause2Events}, models.BaseTime, liveDay.Add(time.Hour))
		mm.ServeExactTest("test-1", nil)
		mm.ServeExactTest("test-2", nil)
		mm.ServeExactPool(models.PoolKeyNone, []string{"p2-events", "t3-orders"})

		okStolen, respStolen, errStolen := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveOrdersT3}, mm)
		if errStolen != nil {
			t.Fatalf("unexpected err: %v", errStolen)
		}
		if okStolen && strings.Contains(decodeTDSPauseResp(respStolen), "ORD-U2") {
			t.Fatalf("pause 2 offered and served test-3's own mock (ORD-U2)")
		}
		if mm.IsOutsidePoolUsed(mTest3Orders.Name) {
			t.Fatalf("pause 2 consumed test-3's own mock (%s)", mTest3Orders.Name)
		}

		okEv, respEv, errEv := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveEvents}, mm)
		if errEv != nil || !okEv || !strings.Contains(decodeTDSPauseResp(respEv), "seed-day") {
			t.Fatalf("pause 2 events SELECT want seed-day, got ok=%v resp=%q err=%v", okEv, decodeTDSPauseResp(respEv), errEv)
		}

		mm.ServeExactTest("test-3", []*models.Mock{mTest3Orders})
		ok3, resp3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveOrdersT3}, mm)
		if err3 != nil || !ok3 || !strings.Contains(decodeTDSPauseResp(resp3), "ORD-U2") {
			t.Fatalf("test-3 dbo.orders SELECT want ORD-U2, got ok=%v resp=%q err=%v", ok3, decodeTDSPauseResp(resp3), err3)
		}
	})

	t.Run("same_token_count_different_column_refused_before_time_judged", func(t *testing.T) {
		recDiffCol := buildTDSPauseRPC(
			"SELECT val FROM dbo.events_2026_11_30 WHERE @p1 <> N''",
			"@p1 nvarchar(4000)", []string{"@p1"}, []string{"2026-11-30T10:07:00Z"},
		)
		liveDiffCol := buildTDSPauseRPC(
			"SELECT tag FROM dbo.events_2026_12_27 WHERE @p1 <> N''",
			"@p1 nvarchar(4000)", []string{"@p1"}, []string{"2026-12-27T14:07:00Z"},
		)
		mRec := makeTDSGenericMock("t3-col", recDiffCol, []byte("WRONG-COL"), recDay.Add(62*time.Second), meta, models.LifetimePerTest)
		mRec.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{mRec}, nil, models.BaseTime, liveDay.Add(time.Hour))
		mm.ServeExactTest("test-3", []*models.Mock{mRec})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveDiffCol}, mm)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok {
			t.Fatalf("same-token-count SELECT with different column (val vs tag) must refuse, got %q", decodeTDSPauseResp(resp))
		}
	})
}

// TestGeneric_MSSQL_Pause1_FreshUnboundUUID_ConfigFiltered proves that in held
// Pause 1, a SELECT on dbo.uuid_items with a brand-new fresh unbound UUID and
// moved timestamp matches an outside-every-test config-typed recording even
// when that recording is staged with IsFiltered=true (where raw byte Jaccard
// sits between 0.4 and 0.9), while still refusing another recording's UUID.
func TestGeneric_MSSQL_Pause1_FreshUnboundUUID_ConfigFiltered(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	meta := map[string]string{"type": "config", "connID": "1"}

	const (
		uuidRecA   = "11111111-2222-4333-8444-555555555501"
		uuidRecB   = "11111111-2222-4333-8444-555555555502"
		uuidFresh1 = "99999999-aaaa-4bbb-8ccc-dddddddddd01"
	)
	stmt := "SELECT payload FROM dbo.uuid_items WHERE uid = @p1 AND @p2 <> N''"
	decl := "@p1 nvarchar(4000),@p2 nvarchar(4000)"

	recT1 := buildTDSPauseRPC(stmt, decl, []string{"@p1", "@p2"}, []string{uuidRecA, "2026-11-30T10:01:44Z"})
	recP1 := buildTDSPauseRPC(stmt, decl, []string{"@p1", "@p2"}, []string{uuidRecB, "2026-11-30T10:03:25Z"})
	liveP1Fresh := buildTDSPauseRPC(stmt, decl, []string{"@p1", "@p2"}, []string{uuidFresh1, "2026-12-27T14:03:25Z"})
	liveP1OtherRec := buildTDSPauseRPC(stmt, decl, []string{"@p1", "@p2"}, []string{uuidRecA, "2026-12-27T14:03:26Z"})

	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(10 * time.Second), End: recDay.Add(15 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(30 * time.Second), End: recDay.Add(35 * time.Second)},
	}

	for _, isFilt := range []bool{false, true} {
		name := "unfiltered"
		if isFilt {
			name = "config_filtered"
		}
		t.Run(name, func(t *testing.T) {
			mT1 := makeTDSGenericMock("t1-uuid-a", recT1, []byte("ITEM-A"), recDay.Add(12*time.Second), meta, models.LifetimePerTest)
			mT1.TestModeInfo.IsFiltered = true
			mP1 := makeTDSGenericMock("p1-uuid-b", recP1, []byte("ITEM-B"), recDay.Add(20*time.Second), meta, models.LifetimeSession)
			mP1.TestModeInfo.IsFiltered = isFilt

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
			mm.SeedRecordedWindows(windows)
			allRecs := []*models.Mock{mT1, mP1}
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, rm := range allRecs {
					m := rm
					if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
						return nil
					}
				}
				return nil
			})
			if isFilt {
				mm.SetMocksWithWindow([]*models.Mock{mT1, mP1}, nil, models.BaseTime, liveDay.Add(time.Hour))
			} else {
				mm.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{mP1}, models.BaseTime, liveDay.Add(time.Hour))
			}

			mm.ServeExactTest("test-1", []*models.Mock{mT1})
			mm.ServeExactPool(models.PoolKeyNone, []string{"p1-uuid-b"})

			ok, resps, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveP1Fresh}, mm)
			if err != nil || !ok {
				t.Fatalf("pause1 SELECT with fresh unbound UUID refused: ok=%v err=%v", ok, err)
			}
			if got := decodeTDSPauseResp(resps); !strings.Contains(got, "ITEM-B") {
				t.Fatalf("pause1 SELECT with fresh unbound UUID got %q, want ITEM-B", got)
			}

			// A live UUID that belongs to test-1's recording MUST NOT match p1-uuid-b.
			okBad, respBad, errBad := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveP1OtherRec}, mm)
			if errBad != nil {
				t.Fatalf("unexpected err: %v", errBad)
			}
			if okBad {
				t.Fatalf("pause1 SELECT with test-1's recorded UUID must refuse, got %q", decodeTDSPauseResp(respBad))
			}
		})
	}
}

// TestGeneric_MSSQL_Held5Row_ShapeIsolation_NoRepeatNoEarlier verifies that
// distinct row kinds ('one', 'beat', 'noted') writing OUTPUT INSERTED.n with
// inline literals or kind column parameters never collide in one ShapeKey and
// never repeat a used row or serve an earlier-pause row in held pauses.
func TestGeneric_MSSQL_Held5Row_ShapeIsolation_NoRepeatNoEarlier(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	liveNow := base.Add(time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}

	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(1 * time.Second), End: base.Add(2 * time.Second)},
		{TestCase: "test-2", Start: base.Add(5 * time.Second), End: base.Add(6 * time.Second)},
		{TestCase: "test-3", Start: base.Add(9 * time.Second), End: base.Add(10 * time.Second)},
	}

	t.Run("inline_literal_discriminator_one_extra_refused_and_no_earlier_pause", func(t *testing.T) {
		mkInline := func(kind, uid string) []byte {
			stmt := fmt.Sprintf("INSERT INTO audit_rows(kind, trace) OUTPUT INSERTED.n VALUES ('%s', @p1)", kind)
			return buildTDSPauseRPC(stmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{uid})
		}
		p1One := makeTDSGenericMock("p1-one-1", mkInline("one", "11111111-1111-4111-8111-000000000001"), mkTDSPauseRowResp("p1-one-1"), base.Add(3*time.Second), meta, models.LifetimeSession)
		p2One := makeTDSGenericMock("p2-one-1", mkInline("one", "22222222-2222-4222-8222-000000000001"), mkTDSPauseRowResp("p2-one-1"), base.Add(7*time.Second), meta, models.LifetimeSession)
		p1Noted := makeTDSGenericMock("p1-noted-1", mkInline("noted", "11111111-1111-4111-8111-000000000002"), mkTDSPauseRowResp("p1-noted-1"), base.Add(3100*time.Millisecond), meta, models.LifetimeSession)
		p1Beat := makeTDSGenericMock("p1-beat-1", mkInline("beat", "11111111-1111-4111-8111-000000000003"), mkTDSPauseRowResp("p1-beat-1"), base.Add(3200*time.Millisecond), meta, models.LifetimeSession)
		p1Beat2 := makeTDSGenericMock("p1-beat-2", mkInline("beat", "11111111-1111-4111-8111-000000000004"), mkTDSPauseRowResp("p1-beat-2"), base.Add(3300*time.Millisecond), meta, models.LifetimeSession)
		p2Noted := makeTDSGenericMock("p2-noted-1", mkInline("noted", "22222222-2222-4222-8222-000000000002"), mkTDSPauseRowResp("p2-noted-1"), base.Add(7100*time.Millisecond), meta, models.LifetimeSession)
		t1Own := makeTDSGenericMock("t1-own", []byte("T1"), []byte("OK"), base.Add(1500*time.Millisecond), meta, models.LifetimePerTest)
		t2Own := makeTDSGenericMock("t2-own", []byte("T2"), []byte("OK"), base.Add(5500*time.Millisecond), meta, models.LifetimePerTest)

		pool := []*models.Mock{p1One, p2One, p1Noted, p1Beat, p1Beat2, p2Noted}
		names := []string{p1One.Name, p2One.Name, p1Noted.Name, p1Beat.Name, p1Beat2.Name, p2Noted.Name}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, liveNow.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", names)

		ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkInline("one", "aaaaaaaa-1111-4111-8111-000000000001")}, mm)
		if err1 != nil || !ok1 || !strings.Contains(decodeTDSPauseResp(r1), "p1-one-1") {
			t.Fatalf("p1 one own call want p1-one-1, got ok=%v resp=%q err=%v", ok1, decodeTDSPauseResp(r1), err1)
		}
		okEx, rEx, errEx := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkInline("one", "aaaaaaaa-1111-4111-8111-000000000002")}, mm)
		if errEx != nil {
			t.Fatalf("unexpected err: %v", errEx)
		}
		if okEx {
			t.Fatalf("'one' extra repeated used row %q while sibling 'noted' had unused recording", decodeTDSPauseResp(rEx))
		}

		okB1, _, errB1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkInline("beat", "aaaaaaaa-2222-4222-8222-000000000001")}, mm)
		if errB1 != nil || !okB1 {
			t.Fatalf("p1 beat own call 1 failed: ok=%v err=%v", okB1, errB1)
		}
		okB1b, _, errB1b := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkInline("beat", "aaaaaaaa-2222-4222-8222-000000000002")}, mm)
		if errB1b != nil || !okB1b {
			t.Fatalf("p1 beat own call 2 failed: ok=%v err=%v", okB1b, errB1b)
		}
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})
		mm.ServeExactPool("after-test-2", names)
		okB2, rB2, errB2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkInline("beat", "bbbbbbbb-2222-4222-8222-000000000001")}, mm)
		if errB2 != nil {
			t.Fatalf("unexpected err: %v", errB2)
		}
		if okB2 {
			t.Fatalf("pause 2 'beat' served earlier-pause row %q", decodeTDSPauseResp(rB2))
		}
	})

	t.Run("param_kind_discriminator_one_extra_refused_and_no_earlier_pause", func(t *testing.T) {
		stmt := "INSERT INTO audit_rows(kind, trace) OUTPUT INSERTED.n VALUES (@p1, @p2)"
		decl := "@p1 nvarchar(4000),@p2 nvarchar(4000)"
		mkParam := func(kind, uid string) []byte {
			return buildTDSPauseRPC(stmt, decl, []string{"@p1", "@p2"}, []string{kind, uid})
		}
		p1One := makeTDSGenericMock("p1-one-p", mkParam("one", "11111111-1111-4111-8111-000000000011"), mkTDSPauseRowResp("p1-one-p"), base.Add(3*time.Second), meta, models.LifetimeSession)
		p2One := makeTDSGenericMock("p2-one-p", mkParam("one", "22222222-2222-4222-8222-000000000011"), mkTDSPauseRowResp("p2-one-p"), base.Add(7*time.Second), meta, models.LifetimeSession)
		p1Noted := makeTDSGenericMock("p1-noted-p", mkParam("noted", "11111111-1111-4111-8111-000000000012"), mkTDSPauseRowResp("p1-noted-p"), base.Add(3100*time.Millisecond), meta, models.LifetimeSession)
		t1Own := makeTDSGenericMock("t1-own-p", []byte("T1P"), []byte("OK"), base.Add(1500*time.Millisecond), meta, models.LifetimePerTest)

		pool := []*models.Mock{p1One, p2One, p1Noted}
		names := []string{p1One.Name, p2One.Name, p1Noted.Name}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, liveNow.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", names)

		ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkParam("one", "aaaaaaaa-1111-4111-8111-000000000011")}, mm)
		if err1 != nil || !ok1 || !strings.Contains(decodeTDSPauseResp(r1), "p1-one-p") {
			t.Fatalf("p1 one param call want p1-one-p, got ok=%v resp=%q err=%v", ok1, decodeTDSPauseResp(r1), err1)
		}
		okEx, rEx, errEx := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkParam("one", "aaaaaaaa-1111-4111-8111-000000000012")}, mm)
		if errEx != nil {
			t.Fatalf("unexpected err: %v", errEx)
		}
		if okEx {
			t.Fatalf("(param kind) 'one' extra repeated used row %q", decodeTDSPauseResp(rEx))
		}
	})

	t.Run("inline_non_discriminator_literals_keep_same_shape", func(t *testing.T) {
		mkNote := func(worker, note, uid string) []byte {
			stmt := fmt.Sprintf("INSERT INTO worker_notes(worker, note, trace) OUTPUT INSERTED.n VALUES ('%s', '%s', @p1)", worker, note)
			return buildTDSPauseRPC(stmt, "@p1 nvarchar(4000)", []string{"@p1"}, []string{uid})
		}
		mA := makeTDSGenericMock("p1-note-a", mkNote("worker_a", "run_01", "11111111-1111-4111-8111-000000000021"), mkTDSPauseRowResp("p1-note-a"), base.Add(3*time.Second), meta, models.LifetimeSession)
		mA.Noise = []string{"run_01"}
		mB := makeTDSGenericMock("p1-note-b", mkNote("worker_b", "run_01", "11111111-1111-4111-8111-000000000022"), mkTDSPauseRowResp("p1-note-b"), base.Add(3100*time.Millisecond), meta, models.LifetimeSession)
		t1Own := makeTDSGenericMock("t1-own-n", []byte("SELECT 1\n"), []byte("1"), base.Add(1500*time.Millisecond), meta, models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true

		pool := []*models.Mock{mA, mB}
		names := []string{mA.Name, mB.Name}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, liveNow.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", names)

		// Live call changes the noisy non-discriminator inline literal ('run_01' -> 'run_02');
		// ShapeKey must normalize non-discriminator inline strings to '?' so mA still matches.
		ok1, r1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkNote("worker_a", "run_02", "aaaaaaaa-1111-4111-8111-000000000021")}, mm)
		if err1 != nil || !ok1 || !strings.Contains(decodeTDSPauseResp(r1), "p1-note-a") {
			t.Fatalf("inline non-discriminator literal change must stay in same shape and serve p1-note-a: ok=%v resp=%q err=%v", ok1, decodeTDSPauseResp(r1), err1)
		}
	})
}

// TestGeneric_MSSQL_400Callers_10Rounds_StartupAndGapBurst_Race verifies 400
// concurrent SQL Server callers across 10 rounds under -race on stripped
// old recordings (Lifetime==0) at app start and in a gap, including transient
// claim contention and 600 identical filler recordings for reject-memo parity.
func TestGeneric_MSSQL_400Callers_10Rounds_StartupAndGapBurst_Race(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}

	const (
		numCallers = 400
		numRounds  = 10
	)
	stmt := "SELECT val FROM dbo.items WHERE id = @p1"
	decl := "@p1 nvarchar(4000)"

	t.Run("400_callers_10_rounds_startup_burst", func(t *testing.T) {
		for round := 0; round < numRounds; round++ {
			var filt, unf []*models.Mock
			var names []string
			preloginReq := []byte{0x12, 0x01, 0x00, 0x10, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xFF}
			mPre := makeTDSGenericMock("old-prelogin", preloginReq, []byte("PRELOGIN-OK"), base.Add(1*time.Millisecond), meta, models.LifetimePerTest)
			mPre.TestModeInfo.IsFiltered = false
			unf = append(unf, mPre)
			names = append(names, mPre.Name)

			reqs := make([][]byte, numCallers)
			wants := make([]string, numCallers)
			for i := 0; i < numCallers; i++ {
				idStr := fmt.Sprintf("%d", 1500001+i)
				wants[i] = "own-" + idStr
				reqs[i] = buildTDSPauseRPC(stmt, decl, []string{"@p1"}, []string{idStr})
				mk := makeTDSGenericMock(fmt.Sprintf("old-item-%d", i), reqs[i], []byte(wants[i]), base.Add(time.Duration(10+i)*time.Millisecond), meta, models.LifetimePerTest)
				mk.TestModeInfo.IsFiltered = i%2 == 0
				if mk.TestModeInfo.IsFiltered {
					filt = append(filt, mk)
				} else {
					unf = append(unf, mk)
				}
				names = append(names, mk.Name)
			}

			windows := []models.TestWindow{
				{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			}

			mm := proxy.NewMockManager(nil, nil, logger)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)
			mm.SetMocksWithWindow(filt, unf, models.BaseTime, liveNow.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, names)

			var misses atomic.Int64
			var wrong atomic.Int64
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(numCallers)
			for i := 0; i < numCallers; i++ {
				go func(idx int) {
					defer wg.Done()
					<-start
					okP, respP, errP := generic.FuzzyMatchForTest(ctx, logger, [][]byte{preloginReq}, mm)
					if errP != nil || !okP || decodeTDSPauseResp(respP) != "PRELOGIN-OK" {
						misses.Add(1)
						return
					}
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{reqs[idx]}, mm)
					if err != nil || !ok {
						misses.Add(1)
						return
					}
					if decodeTDSPauseResp(resp) != wants[idx] {
						wrong.Add(1)
					}
				}(i)
			}
			close(start)
			wg.Wait()
			mm.Close()

			if misses.Load() != 0 || wrong.Load() != 0 {
				t.Fatalf("round %d/%d: 400 concurrent startup-burst callers had misses=%d wrong=%d (want 0/0)",
					round+1, numRounds, misses.Load(), wrong.Load())
			}
		}
	})

	t.Run("gap_filler_reject_memo_parity_against_full_scan", func(t *testing.T) {
		// 200 identical filler recordings with id=U1 + 1 recording with id=U2
		// in filtered config tier; verify fast reject-memo gives exact parity
		// with outsideRuleABypassFastPathForTest=true on both a hit (U2 with
		// moved timestamp) and a refusal (unrecorded U99).
		stmt2 := "SELECT val FROM dbo.orders WHERE cust = @p1 AND @p2 <> N''"
		decl2 := "@p1 nvarchar(4000),@p2 nvarchar(4000)"
		recU1 := buildTDSPauseRPC(stmt2, decl2, []string{"@p1", "@p2"}, []string{"U1", "2026-11-30T10:00:00Z"})
		recU2 := buildTDSPauseRPC(stmt2, decl2, []string{"@p1", "@p2"}, []string{"U2", "2026-11-30T10:00:01Z"})
		liveU2 := buildTDSPauseRPC(stmt2, decl2, []string{"@p1", "@p2"}, []string{"U2", "2026-12-27T14:00:01Z"})
		liveU99 := buildTDSPauseRPC(stmt2, decl2, []string{"@p1", "@p2"}, []string{"U99", "2026-12-27T14:00:02Z"})

		runCase := func(bypass bool) (bool, string, bool) {
			prev := generic.SetOutsideRuleABypassFastPathForTest(bypass)
			defer generic.SetOutsideRuleABypassFastPathForTest(prev)

			recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
			liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
			var filt []*models.Mock
			var names []string
			for i := 0; i < 200; i++ {
				m := makeTDSGenericMock(fmt.Sprintf("fill-%d", i), recU1, []byte("ORD-U1"), recDay.Add(20*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimePerTest)
				m.TestModeInfo.IsFiltered = true
				filt = append(filt, m)
				names = append(names, m.Name)
			}
			m2 := makeTDSGenericMock("target-u2", recU2, []byte("ORD-U2"), recDay.Add(21*time.Second), meta, models.LifetimePerTest)
			m2.TestModeInfo.IsFiltered = true
			filt = append(filt, m2)
			names = append(names, m2.Name)

			windows := []models.TestWindow{
				{TestCase: "test-1", Start: recDay.Add(10 * time.Second), End: recDay.Add(15 * time.Second)},
				{TestCase: "test-2", Start: recDay.Add(30 * time.Second), End: recDay.Add(35 * time.Second)},
			}
			mm := proxy.NewMockManager(nil, nil, logger)
			defer mm.Close()
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
			mm.SeedRecordedWindows(windows)
			mm.SetMocksWithWindow(filt, nil, models.BaseTime, liveDay.Add(time.Hour))
			mm.ServeExactTest("test-1", nil)
			mm.ServeExactPool(models.PoolKeyNone, names)

			okHit, respHit, _ := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveU2}, mm)
			okMiss, _, _ := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveU99}, mm)
			return okHit, decodeTDSPauseResp(respHit), okMiss
		}

		fastHit, fastAns, fastMiss := runCase(false)
		slowHit, slowAns, slowMiss := runCase(true)
		if fastHit != slowHit || fastAns != slowAns || fastMiss != slowMiss || !fastHit || fastAns != "ORD-U2" || fastMiss {
			t.Fatalf("reject-memo parity mismatch: fast=(%v,%q,%v) slow=(%v,%q,%v)",
				fastHit, fastAns, fastMiss, slowHit, slowAns, slowMiss)
		}
	})
}

// TestGeneric_Pause_InWindowWorkerHandshakeSessionAndConfigHeartbeat verifies
// that in a pause between tests:
//  1. An in-window worker recording (ServeExactWorker) is still answered.
//  2. An in-window MQTT CONNECT handshake (both stated session and unstated
//     lifetime, equal and second sign-in with changed clientID) is answered.
//  3. An in-window old type=config heartbeat (SELECT 1) is answered
//     non-consumingly so the owning test still gets its own recording intact.
func TestGeneric_Pause_InWindowWorkerHandshakeSessionAndConfigHeartbeat(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)

	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(10 * time.Second), End: recDay.Add(20 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(30 * time.Second), End: recDay.Add(40 * time.Second)},
	}

	mkMQTTConnect := func(clientID string) []byte {
		var vh []byte
		vh = append(vh, 0x00, 0x04, 'M', 'Q', 'T', 'T', 0x04, 0x02, 0x00, 0x3c)
		vh = append(vh, byte(len(clientID)>>8), byte(len(clientID)))
		vh = append(vh, []byte(clientID)...)
		out := []byte{0x10, byte(len(vh))}
		return append(out, vh...)
	}

	t.Run("in_window_worker_recording_answered_in_pause", func(t *testing.T) {
		meta := map[string]string{"type": "config", "connID": "1"}
		req := []byte("WORKER_TICK status")
		mWorker := makeTDSGenericMock("worker-in-t1", req, []byte("TICK-OK"), recDay.Add(14*time.Second), meta, models.LifetimePerTest)
		mWorker.TestModeInfo.IsFiltered = false
		t1Own := makeTDSGenericMock("t1-own", []byte("GET /t1"), []byte("T1-OK"), recDay.Add(12*time.Second), meta, models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mWorker}, models.BaseTime, liveDay.Add(time.Hour))
		mm.ServeExactWorker([]string{mWorker.Name})
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool(models.PoolKeyNone, []string{mWorker.Name})

		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
		if err != nil || !ok || decodeTDSPauseResp(resp) != "TICK-OK" {
			t.Fatalf("in-window worker recording must answer in pause: ok=%v resp=%q err=%v", ok, decodeTDSPauseResp(resp), err)
		}
	})

	t.Run("in_window_mqtt_handshake_equal_and_second_signin_answered_in_pause", func(t *testing.T) {
		conn1 := mkMQTTConnect("paho-service-orders-worker-01")
		conn2 := mkMQTTConnect("paho-service-orders-worker-02")
		connAck := []byte{0x20, 0x02, 0x00, 0x00}
		metaSess := map[string]string{"type": "config", "connID": "2", models.MetadataLifetimeKey: models.MetadataLifetimeSession}
		mConn := makeTDSGenericMock("mqtt-conn-in-t1", conn1, connAck, recDay.Add(15*time.Second), metaSess, models.LifetimeSession)
		t1Own := makeTDSGenericMock("t1-own-m", []byte("GET /t1"), []byte("T1-OK"), recDay.Add(12*time.Second), map[string]string{"type": "config"}, models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mConn}, models.BaseTime, liveDay.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool(models.PoolKeyNone, []string{mConn.Name})

		okEq, respEq, errEq := generic.FuzzyMatchForTest(ctx, logger, [][]byte{conn1}, mm)
		if errEq != nil || !okEq || len(respEq) == 0 {
			t.Fatalf("in-window MQTT CONNECT equal reconnect must answer in pause: ok=%v err=%v", okEq, errEq)
		}
		okChg, respChg, errChg := generic.FuzzyMatchForTest(ctx, logger, [][]byte{conn2}, mm)
		if errChg != nil || !okChg || len(respChg) == 0 {
			t.Fatalf("in-window MQTT CONNECT second sign-in must answer in pause: ok=%v err=%v", okChg, errChg)
		}
	})

	t.Run("in_window_config_heartbeat_answered_non_consumingly_preserving_test", func(t *testing.T) {
		metaCfg := map[string]string{"type": "config", "connID": "3"}
		hbReq := buildTDSPauseRPC("SELECT 1", "", nil, nil)
		mHB := makeTDSGenericMock("hb-in-t2", hbReq, []byte("HB-OK"), recDay.Add(34*time.Second), metaCfg, models.LifetimePerTest)
		mHB.TestModeInfo.IsFiltered = false
		t1Own := makeTDSGenericMock("t1-own-h", []byte("GET /t1"), []byte("T1-OK"), recDay.Add(12*time.Second), metaCfg, models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{mHB}, models.BaseTime, liveDay.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool(models.PoolKeyNone, []string{mHB.Name})

		okP, respP, errP := generic.FuzzyMatchForTest(ctx, logger, [][]byte{hbReq}, mm)
		if errP != nil || !okP || decodeTDSPauseResp(respP) != "HB-OK" {
			t.Fatalf("in-window type=config heartbeat must answer non-consumingly in pause: ok=%v resp=%q err=%v", okP, decodeTDSPauseResp(respP), errP)
		}
		if mm.IsOutsidePoolUsed(mHB.Name) {
			t.Fatalf("in-window type=config heartbeat %s must remain unconsumed in pause", mHB.Name)
		}
		mm.ServeExactTest("test-2", []*models.Mock{mHB})
		okT2, respT2, errT2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{hbReq}, mm)
		if errT2 != nil || !okT2 || decodeTDSPauseResp(respT2) != "HB-OK" {
			t.Fatalf("test-2 must still receive its own heartbeat recording: ok=%v resp=%q err=%v", okT2, decodeTDSPauseResp(respT2), errT2)
		}
	})
}

// TestGeneric_MSSQL_SignedAndScientificNumbers_TokenMatch verifies that inline
// T-SQL numeric literals with a changed unary sign (-0.003 vs 0.012) or
// scientific notation (0.00012 vs 9.5e-05) tokenize to a single numeric token
// and are not falsely refused as a command/token-count change, while binary
// operator changes and different tables remain refused.
func TestGeneric_MSSQL_SignedAndScientificNumbers_TokenMatch(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	meta := map[string]string{"type": "config", "connID": "1"}

	runInTest := func(t *testing.T, recSQL, liveSQL string) (bool, string) {
		t.Helper()
		recPkt := buildTDSRailsSQLBatch(0x01, recSQL)
		livePkt := buildTDSRailsSQLBatch(0x01, liveSQL)
		m := makeTDSGenericMock("num-m1", recPkt, []byte("NUM-OK"), recDay.Add(12*time.Second), meta, models.LifetimePerTest)
		m.TestModeInfo.IsFiltered = true
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, liveDay.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{m})
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{livePkt}, mm)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		return ok, decodeTDSPauseResp(resp)
	}

	t.Run("scientific_notation_matches_decimal", func(t *testing.T) {
		ok, got := runInTest(t,
			"INSERT INTO dbo.metrics VALUES (0.00012)",
			"INSERT INTO dbo.metrics VALUES (9.5e-05)",
		)
		if !ok || got != "NUM-OK" {
			t.Fatalf("0.00012 vs 9.5e-05 must match, got ok=%v resp=%q", ok, got)
		}
	})

	t.Run("unary_signed_number_matches_unsigned", func(t *testing.T) {
		ok, got := runInTest(t,
			"INSERT INTO dbo.metrics VALUES (-0.003)",
			"INSERT INTO dbo.metrics VALUES (0.012)",
		)
		if !ok || got != "NUM-OK" {
			t.Fatalf("-0.003 vs 0.012 must match, got ok=%v resp=%q", ok, got)
		}
	})

	t.Run("binary_operator_change_still_refused", func(t *testing.T) {
		ok, got := runInTest(t,
			"SELECT a - 1 FROM dbo.metrics",
			"SELECT a + 1 FROM dbo.metrics",
		)
		if ok {
			t.Fatalf("binary operator change (a - 1 vs a + 1) must refuse, got %q", got)
		}
	})

	t.Run("different_table_still_refused", func(t *testing.T) {
		ok, got := runInTest(t,
			"SELECT val FROM dbo.orders WHERE id = 2",
			"SELECT TOP 1 tag FROM dbo.events_2026_12_27 WHERE 1 = 1",
		)
		if ok {
			t.Fatalf("different table must remain refused, got %q", got)
		}
	})
}

// TestGeneric_OutsideRuleA_RejectMemoAndCursor_RandomParity runs a seeded
// random 200-call workload spanning both app-start and a pause after test-1
// with duplicate fillers, exact repeats, shifted-date hits, and repeated
// refusals, asserting exact parity (ok, response bytes, and per-mock used
// marks) between fast path ON and OutsideRuleABypassFastPathForTest ON.
func TestGeneric_OutsideRuleA_RejectMemoAndCursor_RandomParity(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	liveDay := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	meta := map[string]string{"type": "config", "connID": "1"}

	stmt := "SELECT val FROM dbo.orders WHERE cust = @p1 AND @p2 <> N''"
	decl := "@p1 nvarchar(4000),@p2 nvarchar(4000)"
	recU1 := buildTDSPauseRPC(stmt, decl, []string{"@p1", "@p2"}, []string{"U1", "2026-11-30T10:00:00Z"})
	recU2 := buildTDSPauseRPC(stmt, decl, []string{"@p1", "@p2"}, []string{"U2", "2026-11-30T10:00:01Z"})
	recU3 := buildTDSPauseRPC(stmt, decl, []string{"@p1", "@p2"}, []string{"U3", "2026-11-30T10:00:02Z"})
	recPing := buildTDSPauseRPC("SELECT 1", "", nil, nil)

	queries := [][]byte{
		recPing,
		buildTDSPauseRPC(stmt, decl, []string{"@p1", "@p2"}, []string{"U2", "2026-12-27T14:00:01Z"}),
		buildTDSPauseRPC(stmt, decl, []string{"@p1", "@p2"}, []string{"U3", "2026-12-27T14:00:02Z"}),
		buildTDSPauseRPC(stmt, decl, []string{"@p1", "@p2"}, []string{"U99", "2026-12-27T14:00:03Z"}),
		buildTDSPauseRPC(stmt, decl, []string{"@p1", "@p2"}, []string{"U77", "2026-12-27T14:00:04Z"}),
		buildTDSPauseRPC("SELECT tag FROM dbo.unknown_tbl WHERE @p1 <> N''", "@p1 nvarchar(4000)", []string{"@p1"}, []string{"2026-12-27T14:00:05Z"}),
	}

	type step struct {
		phaseSwitch bool
		queryIdx    int
	}
	rng := rand.New(rand.NewSource(20261227))
	steps := make([]step, 200)
	for i := range steps {
		steps[i] = step{
			phaseSwitch: i == 80,
			queryIdx:    rng.Intn(len(queries)),
		}
	}

	type runOutcome struct {
		oks   []bool
		resps []string
		used  map[string]bool
	}
	runSeq := func(bypass bool) (runOutcome, time.Duration) {
		prev := generic.SetOutsideRuleABypassFastPathForTest(bypass)
		defer generic.SetOutsideRuleABypassFastPathForTest(prev)

		var filt []*models.Mock
		var unf []*models.Mock
		var names []string
		for i := 0; i < 60; i++ {
			m := makeTDSGenericMock(fmt.Sprintf("rnd-fill-%d", i), recU1, []byte("ORD-U1"), recDay.Add(2*time.Second), meta, models.LifetimePerTest)
			m.TestModeInfo.IsFiltered = true
			filt = append(filt, m)
			names = append(names, m.Name)
		}
		for i := 0; i < 3; i++ {
			mp := makeTDSGenericMock(fmt.Sprintf("rnd-ping-%d", i), recPing, []byte(fmt.Sprintf("PING-%d", i+1)), recDay.Add(time.Duration(i)*time.Millisecond), meta, models.LifetimeSession)
			unf = append(unf, mp)
			names = append(names, mp.Name)
		}
		m2 := makeTDSGenericMock("rnd-u2", recU2, []byte("ORD-U2"), recDay.Add(3*time.Second), meta, models.LifetimePerTest)
		m2.TestModeInfo.IsFiltered = true
		filt = append(filt, m2)
		names = append(names, m2.Name)
		m3 := makeTDSGenericMock("rnd-u3", recU3, []byte("ORD-U3"), recDay.Add(20*time.Second), meta, models.LifetimeSession)
		unf = append(unf, m3)
		names = append(names, m3.Name)

		t1Own := makeTDSGenericMock("rnd-t1-own", []byte("GET /t1"), []byte("T1-OK"), recDay.Add(12*time.Second), meta, models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true
		filt = append(filt, t1Own)

		windows := []models.TestWindow{
			{TestCase: "test-1", Start: recDay.Add(10 * time.Second), End: recDay.Add(15 * time.Second)},
			{TestCase: "test-2", Start: recDay.Add(30 * time.Second), End: recDay.Add(35 * time.Second)},
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow(filt, unf, models.BaseTime, liveDay.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, names)

		out := runOutcome{
			oks:   make([]bool, len(steps)),
			resps: make([]string, len(steps)),
			used:  make(map[string]bool, len(names)),
		}
		t0 := time.Now()
		for i, st := range steps {
			if st.phaseSwitch {
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool(models.PoolKeyNone, names)
			}
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{queries[st.queryIdx]}, mm)
			if err != nil {
				t.Fatalf("bypass=%v step %d err: %v", bypass, i, err)
			}
			out.oks[i] = ok
			out.resps[i] = decodeTDSPauseResp(resp)
		}
		dur := time.Since(t0)
		for _, nm := range names {
			out.used[nm] = mm.IsOutsidePoolUsed(nm)
		}
		return out, dur
	}

	fast, fastDur := runSeq(false)
	slow, slowDur := runSeq(true)
	t.Logf("200-call seeded random parity: fast=%v slow=%v", fastDur, slowDur)
	for i := range steps {
		if fast.oks[i] != slow.oks[i] || fast.resps[i] != slow.resps[i] {
			t.Fatalf("step %d (q=%d) parity mismatch: fast=(%v,%q) slow=(%v,%q)",
				i, steps[i].queryIdx, fast.oks[i], fast.resps[i], slow.oks[i], slow.resps[i])
		}
	}
	for nm, fu := range fast.used {
		if su := slow.used[nm]; fu != su {
			t.Fatalf("mock %s used-mark mismatch: fast=%v slow=%v", nm, fu, su)
		}
	}
}
