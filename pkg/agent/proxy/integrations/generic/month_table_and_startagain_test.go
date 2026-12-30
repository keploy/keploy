package generic

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

// TestGeneric_MonthInTableNames_AllDayTableSites proves that every place
// handling day tables (maskOutsideTargetName, isOutsideGuardIgnorableToken,
// outsideRuleAViolatesKnownCustomerGuard, and normalizeTDSSQLForShapeKey)
// also handles monthly tables (YYYY_MM, YYYY-MM, YYYY.MM, and compact YYYYMM).
func TestGeneric_MonthInTableNames_AllDayTableSites(t *testing.T) {
	t.Run("maskOutsideTargetName_masks_year_month", func(t *testing.T) {
		for _, tc := range []struct {
			in   string
			want string
		}{
			{"events_2026_11", "events_<ym>"},
			{"events_2026_12", "events_<ym>"},
			{"events-2026-12", "events-<ym>"},
			{"events_2026.12", "events_<ym>"},
			{"events_202612", "events_<ym>"},
			// Daily tables remain <date> (not truncated to <ym>).
			{"clicks_2026_12_27", "clicks_<date>"},
			{"clicks_20261227", "clicks_<date>"},
		} {
			if got := maskOutsideTargetName(tc.in); got != tc.want {
				t.Errorf("maskOutsideTargetName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("isOutsideGuardIgnorableToken_ignores_year_month", func(t *testing.T) {
		for _, tok := range []string{"events_2026_12", "2026-12", "events_2026.12", "events_202612"} {
			if !isOutsideGuardIgnorableToken(tok) {
				t.Errorf("isOutsideGuardIgnorableToken(%q) = false, want true", tok)
			}
		}
		if isOutsideGuardIgnorableToken("customer_acme") {
			t.Errorf("isOutsideGuardIgnorableToken(\"customer_acme\") = true, want false")
		}
	})

	t.Run("knownCustomerGuard_allows_moved_month_table_token", func(t *testing.T) {
		recRaw := []byte("GET /metrics/events_2026_11 code=m0")
		liveRaw := []byte("GET /metrics/events_2026_12 code=m0")
		opts := dynamicval.Options{
			IsKnownRecordedValue: func(v string) bool {
				return v == "events_2026_12" || v == "events_2026_11"
			},
		}
		if outsideRuleAViolatesKnownCustomerGuard(recRaw, liveRaw, opts) {
			t.Fatalf("known customer guard refused moved monthly table events_2026_11 -> events_2026_12")
		}
	})

	t.Run("normalizeTDSSQLForShapeKey_masks_day_and_month_tables", func(t *testing.T) {
		kMon1 := normalizeTDSSQLForShapeKey("INSERT INTO events_2026_09(worker, trace) VALUES (@p1, @p2)")
		kMon2 := normalizeTDSSQLForShapeKey("INSERT INTO events_2026_10(worker, trace) VALUES (@p1, @p2)")
		if kMon1 != kMon2 {
			t.Fatalf("monthly TDS shape key mismatch: %q vs %q", kMon1, kMon2)
		}
		kDay1 := normalizeTDSSQLForShapeKey("INSERT INTO clicks_2026_12_09(worker, trace) VALUES (@p1, @p2)")
		kDay2 := normalizeTDSSQLForShapeKey("INSERT INTO clicks_2026_12_10(worker, trace) VALUES (@p1, @p2)")
		if kDay1 != kDay2 {
			t.Fatalf("daily TDS shape key mismatch: %q vs %q", kDay1, kDay2)
		}
		kOther := normalizeTDSSQLForShapeKey("INSERT INTO invoices_2026_10(worker, trace) VALUES (@p1, @p2)")
		if kMon2 == kOther {
			t.Fatalf("distinct tables must not collide: %q", kMon2)
		}
	})
}
