package variables

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestTwoValues_ClockKindCompressedGap verifies that:
//   - Under the time default (ClockNow: true), two plain reads of now recorded
//     more than a second apart across calls (e.g. 2s or 15s apart) that land in
//     the same second during faster mocked replay are permitted, and a ClockNow
//     binding beside a patched test-clock ClockForm binding is also permitted.
//   - Under strict times (ClockNow: false), ReadInOneSecond is strictly
//     enforced: two reads 2s or 1h apart are refused.
//   - An offset expiry (such as expiresAt = createdAt + 1h, which never sets
//     ClockNow) is ALWAYS refused when written as createdAt, even beside a
//     ClockNow creation timestamp.
//   - Non-clock variables (or a ClockNow variable beside a non-clock variable)
//     remain strictly refused.
func TestTwoValues_ClockKindCompressedGap(t *testing.T) {
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	const liveSec = "1796205600"

	mkClock := func(name, rec string, offset time.Duration, clockNow bool) Binding {
		return Binding{
			Name:     name,
			Value:    liveSec,
			Recorded: rec,
			Mock:     "mock-" + name,
			Place:    "body.cmd.documents.0." + name,
			Clock:    []models.ClockRead{{At: t0.Add(offset), Res: time.Second}},
			ClockNow: clockNow,
		}
	}

	t.Run("two plain now reads 2s apart share live second under time default", func(t *testing.T) {
		createdAt := mkClock("createdAt", "1796200000", 0, true)
		auditedAt := mkClock("auditedAt", "1796200002", 2*time.Second, true)
		if TwoValues(createdAt, auditedAt) {
			t.Fatalf("TwoValues(createdAt, auditedAt 2s apart, ClockNow=true) = true; want false")
		}
		var tb Table
		tb.Start(nil)
		if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{createdAt}); !ok {
			t.Fatal("failed to bind createdAt")
		}
		if bad, with, _, ok := tb.BindAll(tb.Gen(), []Binding{auditedAt}); !ok {
			t.Fatalf("BindAll refused auditedAt (plain now read recorded 2s after createdAt) when replay compressed gap: bad=%+v with=%+v", bad, with)
		}
	})

	t.Run("under strict times (ClockNow=false) reads 2s or 1h apart stay refused", func(t *testing.T) {
		createdAt := mkClock("createdAt", "1796200000", 0, false)
		later := mkClock("auditedAt", "1796200002", 2*time.Second, false)
		expiresAt := mkClock("expiresAt", "1796203600", time.Hour, false)
		if !TwoValues(createdAt, later) {
			t.Fatalf("strict times must refuse reads 2s apart")
		}
		if !TwoValues(createdAt, expiresAt) {
			t.Fatalf("strict times must refuse expiry 1h later written as creation time")
		}
	})

	t.Run("offset expiry 1h later (ClockNow=false) stays refused beside ClockNow creation time", func(t *testing.T) {
		createdAt := mkClock("createdAt", "1796200000", 0, true)
		expiresAt := mkClock("expiresAt", "1796203600", time.Hour, false)
		if !TwoValues(createdAt, expiresAt) || !TwoValues(expiresAt, createdAt) {
			t.Fatalf("offset expiry (ClockNow=false) written as ClockNow creation time must be refused")
		}
		var tb Table
		tb.Start(nil)
		if _, _, _, ok := tb.BindAll(tb.Gen(), []Binding{createdAt, expiresAt}); ok {
			t.Fatal("BindAll accepted expiry 1h later sharing live value with createdAt")
		}
	})

	t.Run("ClockForm binding beside ClockNow binding passes, beside strict Clock fails", func(t *testing.T) {
		fromReq := Binding{Name: "reqTs", Value: liveSec, Recorded: "1796200000", Mock: "test case t1", Place: "request body.ts", ClockForm: "number 9999999999"}
		auditedNow := mkClock("auditedAt", "1796200005", 5*time.Second, true)
		if TwoValues(fromReq, auditedNow) || TwoValues(auditedNow, fromReq) {
			t.Fatal("ClockForm beside ClockNow must not collide")
		}
		auditedStrict := mkClock("auditedAt", "1796200005", 5*time.Second, false)
		if !TwoValues(fromReq, auditedStrict) || !TwoValues(auditedStrict, fromReq) {
			t.Fatal("strict Clock (ClockNow=false) beside ClockForm must remain refused")
		}
	})

	t.Run("clock-kind beside non-clock variable stays strictly refused", func(t *testing.T) {
		createdAt := mkClock("createdAt", "1796200000", 0, true)
		nonClock := Binding{Name: "orderCount", Value: liveSec, Recorded: "1796200002", Mock: "mock-order", Place: "body.count"}
		if !TwoValues(createdAt, nonClock) || !TwoValues(nonClock, createdAt) {
			t.Fatal("clock-kind beside non-clock variable must remain refused")
		}
	})

	t.Run("two non-clock variables sharing live value stay strictly refused", func(t *testing.T) {
		a := Binding{Name: "idA", Value: liveSec, Recorded: "1796200000", Mock: "mock-a", Place: "body.a"}
		b := Binding{Name: "idB", Value: liveSec, Recorded: "1796200002", Mock: "mock-b", Place: "body.b"}
		if !TwoValues(a, b) {
			t.Fatal("two non-clock variables sharing live value must remain refused")
		}
	})
}
