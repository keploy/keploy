package generic_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeShapeMatrixUUID(prefix string, seq int) string {
	node := (uint64(seq)*0x9e3779b1 + 0x123456789abc) & 0xffffffffffff
	return fmt.Sprintf("%s-%04x-4%03x-9%03x-%012x",
		prefix, (seq*37+0x1a2b)&0xffff, (seq*13+0x3c4)&0xfff, (seq*29+0x5e6)&0xfff, node)
}

func r29DecodeTDSUTF16Row(t *testing.T, resps []models.Payload) string {
	t.Helper()
	raw := []byte(decodeGenericRespData(t, resps))
	// buildTDSRowRespUTF16 layout: 8B TDS header + 6B token header (0x81 0x01 0x00 0xd1 lenLo lenHi) + UTF-16LE + 3B DONE
	if len(raw) < 17 {
		return string(raw)
	}
	byteLen := int(raw[12]) | int(raw[13])<<8
	if 14+byteLen > len(raw) || byteLen%2 != 0 {
		return string(raw)
	}
	u16 := make([]uint16, byteLen/2)
	for i := range u16 {
		u16[i] = uint16(raw[14+2*i]) | uint16(raw[14+2*i+1])<<8
	}
	return string(utf16.Decode(u16))
}

// TestGenericAndTDS_B1_TDSUTF16LE_ForeignEchoedUUID_RefusedBetweenTests proves B1 on
// 89139895da: on SQL Server (TDS UTF-16LE parameters and UTF-16LE row
// responses), a 300-row data-bearing list write whose response echoes the
// recorded request UUID MUST refuse a brand-new never-recorded UUID between
// tests (never serving recording #0's UTF-16LE foreign UUID), while still
// serving recorded #150 when the 2-item list order is flipped.
func TestGenericAndTDS_B1_TDSUTF16LE_ForeignEchoedUUID_RefusedBetweenTests(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	mkTDSListWrite := func(seq int, flipped bool) []byte {
		a := fmt.Sprintf(`{"id":%q,"name":"alpha"}`, makeShapeMatrixUUID("c94f82e1", seq*2+1))
		b := fmt.Sprintf(`{"id":%q,"name":"beta"}`, makeShapeMatrixUUID("7d2e61b4", seq*2+2))
		items := a + "," + b
		if flipped {
			items = b + "," + a
		}
		payload := fmt.Sprintf(`{"op":"place","items":[%s]}`, items)
		return buildTDSPauseRPC(
			"INSERT INTO orders (payload) VALUES (@p1)",
			"@p1 nvarchar(4000)",
			[]string{"@p1"},
			[]string{payload},
		)
	}

	pool := make([]*models.Mock, 0, 300)
	for i := 0; i < 300; i++ {
		uA := makeShapeMatrixUUID("c94f82e1", i*2+1)
		pool = append(pool, mkFinalReviewBinMock(
			fmt.Sprintf("mat-b1-tds-%04d", i),
			mkTDSListWrite(i, false),
			buildTDSRowRespUTF16("wrote-"+uA),
			recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond),
			models.LifetimeSession,
		))
	}
	mm := setupGenericBareReceiptEnv(t, recTS, liveNow, pool, false)

	// Control: recorded #150 with flipped 2-item list order MUST serve #150.
	want150 := "wrote-" + makeShapeMatrixUUID("c94f82e1", 150*2+1)
	ok150, resp150, err150 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSListWrite(150, true)}, mm)
	if err150 != nil || !ok150 || r29DecodeTDSUTF16Row(t, resp150) != want150 {
		t.Fatalf("B1 control #150 flipped: got ok=%v err=%v row=%q, want %q", ok150, err150, r29DecodeTDSUTF16Row(t, resp150), want150)
	}

	// Red on 89139895da: brand-new never-recorded UUID in TDS UTF-16LE list
	// write MUST be refused between tests (never return recording #0's UUID).
	okNew, respNew, errNew := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSListWrite(9999, false)}, mm)
	if errNew != nil {
		t.Fatalf("B1 new TDS UUID unexpected err: %v", errNew)
	}
	if okNew {
		t.Fatalf("B1 RED: TDS UTF-16LE new list UUID between tests MUST be refused, but served foreign row %q", r29DecodeTDSUTF16Row(t, respNew))
	}
}

// TestGenericAndTDS_B2_ListOnlyIDs_DistinctServerMintedReceipts_NewIDRefused proves B2 on
// When 300 writes of
// one shape carry IDs only inside a 2-item JSON list and return distinct
// server-minted receipts ({"reservation_id":"res-N"}, NOT echoing a 36-char
// request UUID), brand-new never-recorded reservations between tests MUST be
// refused (both without a date and with today's date), never returning res-0000.
func TestGenericAndTDS_B2_ListOnlyIDs_DistinctServerMintedReceipts_NewIDRefused(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	cases := []struct {
		name    string
		recDay  string
		liveDay string
	}{
		{name: "no_date", recDay: "", liveDay: ""},
		{name: "with_today_date", recDay: "2026-12-27", liveDay: "2026-12-28"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mkReq := func(seq int, day string, flipped bool) []byte {
				a := fmt.Sprintf(`{"id":%q,"name":"alpha"}`, makeShapeMatrixUUID("d41e9a20", seq*2+1))
				b := fmt.Sprintf(`{"id":%q,"name":"beta"}`, makeShapeMatrixUUID("8f3b5c12", seq*2+2))
				items := a + "," + b
				if flipped {
					items = b + "," + a
				}
				if day == "" {
					return []byte(fmt.Sprintf("WRITE reservations {\"op\":\"reserve\",\"items\":[%s]}\n", items))
				}
				return []byte(fmt.Sprintf("WRITE reservations {\"op\":\"reserve\",\"day\":%q,\"items\":[%s]}\n", day, items))
			}

			pool := make([]*models.Mock, 0, 300)
			for i := 0; i < 300; i++ {
				resp := fmt.Sprintf("{\"reservation_id\":\"res-%04d\"}\n", i)
				pool = append(pool, mkFinalReviewBinMock(
					fmt.Sprintf("mat-b2-%s-%04d", tc.name, i),
					mkReq(i, tc.recDay, false),
					[]byte(resp),
					recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond),
					models.LifetimeSession,
				))
			}
			mm := setupGenericBareReceiptEnv(t, recTS, liveNow, pool, false)

			// Control: recorded #150 with flipped 2-item list order (same day) MUST serve res-0150.
			want150 := "{\"reservation_id\":\"res-0150\"}\n"
			ok150, resp150, err150 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(150, tc.recDay, true)}, mm)
			if err150 != nil || !ok150 || decodeGenericRespData(t, resp150) != want150 {
				t.Fatalf("B2 %s control #150 flipped: got ok=%v err=%v resp=%q, want %q", tc.name, ok150, err150, decodeGenericRespData(t, resp150), want150)
			}

			// Red on 89139895da: 5 brand-new never-recorded reservations between tests
			// MUST all be refused (never served res-0000..res-0004).
			for call := 0; call < 5; call++ {
				okNew, respNew, errNew := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkReq(9000+call, tc.liveDay, false)}, mm)
				if errNew != nil {
					t.Fatalf("B2 %s new call %d unexpected err: %v", tc.name, call, errNew)
				}
				if okNew {
					t.Fatalf("B2 RED (%s call %d): never-recorded list-only reservation MUST be refused between tests, but served foreign receipt %q",
						tc.name, call, strings.TrimSpace(decodeGenericRespData(t, respNew)))
				}
			}
		})
	}
}

// TestGenericAndTDS_PlainWeekdayRecordedOnMonday_AnsweredOnTuesday_AndFittedTwinRefused
// proves B3 on 89139895da:
// - "friday" recorded on Monday 2026-12-28 (did NOT fit recorded Monday) is
// an ordinary plain search value and MUST be answered on Tuesday 2026-12-29
// with today's date (both between tests and open test, 24 & 300 recs), NOT
// refused by genericLiveWeekdayImpossibleForDate (shape_bucket_wire.go:2769).
// - Twin: "monday" recorded on Monday 2026-12-28 (FITTED recorded Monday)
// MUST still refuse "friday" on Tuesday 2026-12-29 and answer "tuesday".
func TestGenericAndTDS_PlainWeekdayRecordedOnMonday_AnsweredOnTuesday_AndFittedTwinRefused(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	// Recorded Monday 2026-12-28; replayed Tuesday 2026-12-29.
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	mkTDSWeekdayQuery := func(store, weekday, day string) []byte {
		return buildTDSPauseRPC(
			"SELECT value FROM schedules WHERE store = @p1 AND weekday = @p2 AND day = @p3",
			"@p1 nvarchar(4000),@p2 nvarchar(4000),@p3 nvarchar(4000)",
			[]string{"@p1", "@p2", "@p3"},
			[]string{store, weekday, day},
		)
	}

	// 1. Plain weekday: "friday" recorded on Monday 2026-12-28 -> MUST answer on Tuesday 2026-12-29.
	for _, poolSize := range []int{24, 300} {
		for _, openTest := range []bool{false, true} {
			state := "between_tests"
			if openTest {
				state = "open_test"
			}
			t.Run(fmt.Sprintf("plain_friday_on_monday/n=%d/%s", poolSize, state), func(t *testing.T) {
				pool := make([]*models.Mock, 0, poolSize)
				for i := 0; i < poolSize; i++ {
					store := "store-alpha"
					if i%2 == 1 {
						store = "store-beta"
					}
					pool = append(pool, mkFinalReviewBinMock(
						fmt.Sprintf("mat-b3-plain-%04d", i),
						mkTDSWeekdayQuery(store, "friday", "2026-12-28"),
						[]byte("row-"+store+"-friday"),
						recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond),
						models.LifetimeSession,
					))
				}
				mm := setupGenericBareReceiptEnv(t, recTS, liveNow, pool, openTest)

				for call := 0; call < 5; call++ {
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSWeekdayQuery("store-alpha", "friday", "2026-12-29")}, mm)
					if err != nil {
						t.Fatalf("call %d unexpected err: %v", call, err)
					}
					if !ok || decodeGenericRespData(t, resp) != "row-store-alpha-friday" {
						t.Fatalf("B3 RED (n=%d %s call %d): plain weekday 'friday' recorded on Monday MUST be answered on Tuesday 2026-12-29, got ok=%v resp=%q",
							poolSize, state, call, ok, decodeGenericRespData(t, resp))
					}
				}
			})
		}
	}

	// 2. Fitted-at-record twin (both n=24 and n=300): "monday" recorded on
	// Monday 2026-12-28 -> "friday" on Tuesday 2026-12-29 MUST be refused;
	// "tuesday" MUST answer.
	for _, poolSize := range []int{24, 300} {
		t.Run(fmt.Sprintf("fitted_monday_twin/n=%d", poolSize), func(t *testing.T) {
			pool := make([]*models.Mock, 0, poolSize)
			for i := 0; i < poolSize; i++ {
				store := "store-alpha"
				if i%2 == 1 {
					store = "store-beta"
				}
				pool = append(pool, mkFinalReviewBinMock(
					fmt.Sprintf("mat-b3-fitted-%04d", i),
					mkTDSWeekdayQuery(store, "monday", "2026-12-28"),
					[]byte("row-"+store+"-fitted"),
					recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond),
					models.LifetimeSession,
				))
			}
			mm := setupGenericBareReceiptEnv(t, recTS, liveNow, pool, false)

			// Misfit weekday "friday" on Tuesday 2026-12-29 MUST be refused.
			okMisfit, respMisfit, errMisfit := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSWeekdayQuery("store-alpha", "friday", "2026-12-29")}, mm)
			if errMisfit != nil {
				t.Fatalf("fitted twin n=%d misfit err: %v", poolSize, errMisfit)
			}
			if okMisfit {
				t.Fatalf("fitted twin n=%d: weekday 'friday' on Tuesday (recorded fitted 'monday' on Monday) MUST be refused, got %q", poolSize, decodeGenericRespData(t, respMisfit))
			}

			// Fitting weekday "tuesday" on Tuesday 2026-12-29 MUST be answered.
			okFit, respFit, errFit := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSWeekdayQuery("store-alpha", "tuesday", "2026-12-29")}, mm)
			if errFit != nil || !okFit || decodeGenericRespData(t, respFit) != "row-store-alpha-fitted" {
				t.Fatalf("fitted twin n=%d: weekday 'tuesday' on Tuesday MUST be answered, got ok=%v err=%v resp=%q", poolSize, okFit, errFit, decodeGenericRespData(t, respFit))
			}
		})
	}
}
