package http

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

func TestHTTP_SharedDate_NowVsMinus1h_No2MinDrift_NoShortShiftGate(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)

	// 1. now() vs now()-1h on the same day MUST NOT match as same clock distance.
	nowSameDay := recAt.Add(3 * time.Second)
	optsSameDay := dynamicval.Options{FieldName: "query.since", RecordedAt: recAt, Now: nowSameDay}
	if moved, _ := isMovedClockTimePairExact("query.since", "2026-12-25T14:00:00Z", "2026-12-25T13:00:03Z", optsSameDay); moved {
		t.Fatalf("HTTP isMovedClockTimePairExact must reject now() vs now()-1h on same day")
	}
	if same, _ := sameClockDistanceStrict("query.since", "2026-12-25T14:00:00Z", "2026-12-25T13:00:03Z", optsSameDay); same {
		t.Fatalf("HTTP sameClockDistanceStrict must reject now() vs now()-1h on same day")
	}

	// 2. Old 2-minute tolerance is GONE: 90s drift (non-step) MUST return false.
	nowNextDay := time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)
	optsNextDay := dynamicval.Options{FieldName: "query.since", RecordedAt: recAt, Now: nowNextDay}
	if moved, _ := isMovedClockTimePairExact("query.since", "2026-12-25T14:00:15Z", "2026-12-26T14:01:45Z", optsNextDay); moved {
		t.Fatalf("HTTP isMovedClockTimePairExact must reject 90s drift (>10s, non-step)")
	}
	if equalValueAtSameClockDistance("2026-12-25T14:00:15Z", recAt, recAt.Add(90*time.Second)) {
		t.Fatalf("HTTP equalValueAtSameClockDistance must reject 90s clock shift (>10s, non-step)")
	}

	// 3. Old <1m clockShift gate is GONE: 15s replay shift with moving now() confirms!
	now15s := recAt.Add(15 * time.Second)
	opts15s := dynamicval.Options{FieldName: "query.ts", RecordedAt: recAt, Now: now15s}
	if moved, exactTZ := isMovedClockTimePairExact("query.ts", "2026-12-25T14:00:00Z", "2026-12-25T14:00:15Z", opts15s); !moved || !exactTZ {
		t.Fatalf("HTTP isMovedClockTimePairExact must confirm 15s replay shift of now(): moved=%v exactTZ=%v", moved, exactTZ)
	}

	// 4. Whole-step 60m bucket (:05 -> :55) confirms cleanly.
	rec05 := time.Date(2026, 12, 25, 10, 5, 0, 0, time.UTC)
	now55 := time.Date(2026, 12, 25, 11, 55, 0, 0, time.UTC)
	optsStep := dynamicval.Options{FieldName: "query.bucket", RecordedAt: rec05, Now: now55}
	if moved, _ := isMovedClockTimePairExact("query.bucket", "2026-12-25T10:00:00Z", "2026-12-25T11:00:00Z", optsStep); !moved {
		t.Fatalf("HTTP isMovedClockTimePairExact must confirm 60m rounded step (:05 -> :55)")
	}

	// 5. Untyped 10-digit order numbers MUST NEVER be treated as moving dates.
	optsOrder := dynamicval.Options{FieldName: "query.order_id", RecordedAt: recAt, Now: nowNextDay}
	if moved, _ := isMovedClockTimePairExact("query.order_id", "1798200000", "1798286400", optsOrder); moved {
		t.Fatalf("HTTP isMovedClockTimePairExact must NEVER treat order_id 10-digit numbers as Unix epochs")
	}
	// Time-named epoch param (created_at) still works.
	optsCreated := dynamicval.Options{FieldName: "query.created_at", RecordedAt: recAt, Now: nowNextDay}
	if moved, _ := isMovedClockTimePairExact("query.created_at", "1766671200", "1766757600", optsCreated); !moved {
		t.Fatalf("HTTP isMovedClockTimePairExact must confirm time-named created_at Unix epoch moved by 1 day")
	}
}
