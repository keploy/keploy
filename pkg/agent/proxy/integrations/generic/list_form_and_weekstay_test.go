package generic_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGenericAndTDS_ListSearchNeverFallsOntoBareIDStartupRead verifies that
// - Startup read (pause 0):
// READ own <startup-uuid> 2026-12-28\n -> own-679ca37c\n
// - Pause 1 recorded list searches (300 unique + 40 copies of customer 1500001):
// READ own {"filters":[{"field":"customer_id","value":"<uuid>"},{"field":"status","value":"open"}]} 2026-12-28\n
// -> own-3000NNN\n (or own-1500001\n)
// - Live (today's date 2026-12-29, BOTH between tests and open test):
// 1) Recorded list search MUST return its own row (own-3000NNN\n), NEVER
// the startup bare-ID read's answer (own-679ca37c\n).
// 2) Never-recorded list search MUST be refused (ok == false), NEVER
// returning own-679ca37c\n or own-1500001\n.
func TestGenericAndTDS_ListSearchNeverFallsOntoBareIDStartupRead(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	// Recorded Monday 2026-12-28; replayed Tuesday 2026-12-29.
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	startupUUID := "679ca37c-1111-4111-8111-000000000000"
	mkStartupReq := func(day string) []byte {
		return []byte(fmt.Sprintf("READ own %s %s\n", startupUUID, day))
	}
	mkListSearchReq := func(uuidStr, day string) []byte {
		return []byte(fmt.Sprintf(
			"READ own {\"filters\":[{\"field\":\"customer_id\",\"value\":%q},{\"field\":\"status\",\"value\":\"open\"}]} %s\n",
			uuidStr, day,
		))
	}

	for _, openTest := range []bool{false, true} {
		state := "between_tests"
		if openTest {
			state = "open_test"
		}
		t.Run(state, func(t *testing.T) {
			pool := make([]*models.Mock, 0, 341)
			// Startup read at Pause 0 (before test-1 at +10s): bare-ID form.
			pool = append(pool, mkFinalReviewBinMock(
				"list-startup-bare",
				mkStartupReq("2026-12-28"),
				[]byte("own-679ca37c\n"),
				recTS.Add(1*time.Second),
				models.LifetimeSession,
			))
			// 40 copies of customer 1500001 in Pause 1 (after test-1 ends at +20s).
			cust1500001 := makeShapeMatrixUUID("15000010", 1)
			for i := 0; i < 40; i++ {
				pool = append(pool, mkFinalReviewBinMock(
					fmt.Sprintf("list-list-1500001-%02d", i),
					mkListSearchReq(cust1500001, "2026-12-28"),
					[]byte("own-1500001\n"),
					recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond),
					models.LifetimeSession,
				))
			}
			// 300 distinct recorded list searches in Pause 1.
			for i := 1; i <= 300; i++ {
				u := makeShapeMatrixUUID("30000000", i)
				pool = append(pool, mkFinalReviewBinMock(
					fmt.Sprintf("list-list-rec-%04d", i),
					mkListSearchReq(u, "2026-12-28"),
					[]byte(fmt.Sprintf("own-%07d\n", 3000000+i)),
					recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
					models.LifetimeSession,
				))
			}

			mm := setupGenericBareReceiptEnv(t, recTS, liveNow, pool, openTest)

			// 1. Recorded list searches with today's date (2026-12-29):
			// MUST return their own recorded row (own-3000NNN), NEVER own-679ca37c.
			t.Run("recorded_list_search", func(t *testing.T) {
				for _, idx := range []int{1, 150, 300} {
					u := makeShapeMatrixUUID("30000000", idx)
					want := fmt.Sprintf("own-%07d\n", 3000000+idx)
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkListSearchReq(u, "2026-12-29")}, mm)
					if err != nil {
						t.Fatalf("23:46#2 (%s rec #%d) unexpected err: %v", state, idx, err)
					}
					got := decodeGenericRespData(t, resp)
					if !ok || got != want {
						t.Fatalf("23:46#2 RED (%s recorded list search #%d with today's date): got ok=%v resp=%q, want %q (must NEVER fall onto bare-ID startup read own-679ca37c)",
							state, idx, ok, strings.TrimSpace(got), strings.TrimSpace(want))
					}
				}
			})

			// 2. Five never-recorded list searches with today's date (2026-12-29):
			// MUST be refused in both states, NEVER served own-679ca37c or own-1500001.
			t.Run("never_recorded_list_search", func(t *testing.T) {
				for call := 0; call < 5; call++ {
					uNew := makeShapeMatrixUUID("99990000", call+1)
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkListSearchReq(uNew, "2026-12-29")}, mm)
					if err != nil {
						t.Fatalf("23:46#2 (%s new #%d) unexpected err: %v", state, call, err)
					}
					if ok {
						t.Fatalf("23:46#2 RED (%s never-recorded list search #%d with today's date): MUST be refused, but served %q",
							state, call, strings.TrimSpace(decodeGenericRespData(t, resp)))
					}
				}
			})
		})
	}
}

// TestGenericAndTDS_WeekstayFittedMondayStaleOnTuesdayRefused verifies that
// - Recorded on Monday 2026-12-28 with weekday="monday" (FITTED recorded Monday!)
// and day="2026-12-28".
// - Replayed on Tuesday 2026-12-29 with STALE weekday="monday" (equal string,
// but misfits Tuesday!) and day="2026-12-29": MUST be refused at both n=24
// and n=300 (between tests and open test), while weekday="tuesday" answers.
func TestGenericAndTDS_WeekstayFittedMondayStaleOnTuesdayRefused(t *testing.T) {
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

	for _, poolSize := range []int{24, 300} {
		for _, openTest := range []bool{false, true} {
			state := "between_tests"
			if openTest {
				state = "open_test"
			}
			t.Run(fmt.Sprintf("n=%d/%s", poolSize, state), func(t *testing.T) {
				pool := make([]*models.Mock, 0, poolSize)
				for i := 0; i < poolSize; i++ {
					store := "store-alpha"
					if i%2 == 1 {
						store = "store-beta"
					}
					pool = append(pool, mkFinalReviewBinMock(
						fmt.Sprintf("list-weekstay-%04d", i),
						mkTDSWeekdayQuery(store, "monday", "2026-12-28"),
						[]byte("row-"+store+"-fitted"),
						recTS.Add(21*time.Second+time.Duration(i)*time.Millisecond),
						models.LifetimeSession,
					))
				}
				mm := setupGenericBareReceiptEnv(t, recTS, liveNow, pool, openTest)

				// Stale weekday "monday" on Tuesday 2026-12-29 MUST be refused (weekstay-).
				okStale, respStale, errStale := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSWeekdayQuery("store-alpha", "monday", "2026-12-29")}, mm)
				if errStale != nil {
					t.Fatalf("weekstay n=%d %s stale err: %v", poolSize, state, errStale)
				}
				if okStale {
					t.Fatalf("B1 RED (weekstay n=%d %s): stale weekday 'monday' on Tuesday (recorded fitted 'monday' on Monday) MUST be refused, got %q",
						poolSize, state, decodeGenericRespData(t, respStale))
				}

				// Control: fitting weekday "tuesday" on Tuesday 2026-12-29 MUST still answer.
				okFit, respFit, errFit := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSWeekdayQuery("store-alpha", "tuesday", "2026-12-29")}, mm)
				if errFit != nil || !okFit || decodeGenericRespData(t, respFit) != "row-store-alpha-fitted" {
					t.Fatalf("weekstay control n=%d %s: fitting 'tuesday' MUST answer, got ok=%v err=%v resp=%q",
						poolSize, state, okFit, errFit, decodeGenericRespData(t, respFit))
				}
			})
		}
	}
}
