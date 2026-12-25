package generic_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestGeneric_SharedDate_NowVsMinus1hSameDay(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
	now := recAt.Add(3 * time.Second)

	// Two same-day JSON reads: one for now() (14:00:00Z) and one for now()-1h (13:00:00Z).
	// Under the old calendar-day truncation in SameClockDistance, both looked equal-distance.
	// With strict moving-time rules, live now()-1h (13:00:03Z) MUST match rec-minus1h (not rec-now).
	mNow := mkGenericTextMock("rec-now", `{"op":"events","since":"2026-12-25T14:00:00Z"}`, "RESP-NOW", models.LifetimePerTest, true, recAt)
	mMinus1h := mkGenericTextMock("rec-minus1h", `{"op":"events","since":"2026-12-25T13:00:00Z"}`, "RESP-MINUS1H", models.LifetimePerTest, true, recAt.Add(time.Second))

	if dynamicval.SameClockDistance("2026-12-25T14:00:00Z", "2026-12-25T13:00:03Z", dynamicval.Options{FieldName: "since", RecordedAt: recAt, Now: now}) {
		t.Fatalf("SameClockDistance must reject now() vs now()-1h on the same day")
	}

	mm := setupExactGenericMM(t, []*models.Mock{mNow, mMinus1h})
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })

	// Ask for now()-1h FIRST: must serve RESP-MINUS1H (exact clock distance), NOT RESP-NOW!
	ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"events","since":"2026-12-25T13:00:03Z"}`)}, mm)
	if err1 != nil || !ok1 || string(decodeMockRespBytes(t, resp1)) != "RESP-MINUS1H" {
		t.Fatalf("live now()-1h must serve RESP-MINUS1H: ok=%v got=%q err=%v", ok1, string(decodeMockRespBytes(t, resp1)), err1)
	}
	ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"events","since":"2026-12-25T14:00:03Z"}`)}, mm)
	if err2 != nil || !ok2 || string(decodeMockRespBytes(t, resp2)) != "RESP-NOW" {
		t.Fatalf("live now() must serve RESP-NOW: ok=%v got=%q err=%v", ok2, string(decodeMockRespBytes(t, resp2)), err2)
	}
}

func TestGeneric_SharedDate_RepeatedWriteMovedDateSameVerdictAsEqual(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	// Single recorded Redis write: SET last_run <ts>
	recCmd := fmt.Sprintf("SET last_run %s", recAt.Format(time.RFC3339))
	liveEqCmd := recCmd
	liveMv1Cmd := fmt.Sprintf("SET last_run %s", now.Format(time.RFC3339))
	liveMv2Cmd := fmt.Sprintf("SET last_run %s", now.Add(2*time.Second).Format(time.RFC3339))

	mmEq := setupExactGenericMM(t, []*models.Mock{
		mkGenericTextMock("set-eq", recCmd, "+OK\r\n", models.LifetimePerTest, true, recAt),
	})
	mmEq.SetAppClock(func(time.Time) (time.Time, bool) { return recAt, true })
	okEq1, _, errEq1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveEqCmd)}, mmEq)
	okEq2, _, errEq2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveEqCmd)}, mmEq)
	if errEq1 != nil || !okEq1 || errEq2 != nil {
		t.Fatalf("equal-date write setup unexpected: ok1=%v err1=%v err2=%v", okEq1, errEq1, errEq2)
	}

	mmMv := setupExactGenericMM(t, []*models.Mock{
		mkGenericTextMock("set-mv", recCmd, "+OK\r\n", models.LifetimePerTest, true, recAt),
	})
	mmMv.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
	okMv1, _, errMv1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveMv1Cmd)}, mmMv)
	okMv2, _, errMv2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveMv2Cmd)}, mmMv)
	if errMv1 != nil || !okMv1 || errMv2 != nil {
		t.Fatalf("moved-date write setup unexpected: ok1=%v err1=%v err2=%v", okMv1, errMv1, errMv2)
	}
	if okEq2 != okMv2 {
		t.Fatalf("repeated write with moved date MUST have the same verdict as equal date: equal ok2=%v, moved ok2=%v", okEq2, okMv2)
	}
}
