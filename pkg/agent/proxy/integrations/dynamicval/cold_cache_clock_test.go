package dynamicval

import (
	"testing"
	"time"
)

func TestMatchColdCacheClockValue(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 10, 0, time.UTC)
	t1 := t0.Add(15 * time.Second)

	if !MatchColdCacheClockValue("checked_at", t0.Format(time.RFC3339), t0, t1.Format(time.RFC3339), t1) {
		t.Fatalf("expected moving clock timestamps to match")
	}
	if !MatchColdCacheClockValue("checked_at", t1.Format(time.RFC3339), t1, t0.Format(time.RFC3339), t0) {
		t.Fatalf("expected symmetric reverse order to match")
	}
	if !MatchColdCacheClockValue("expires_at", t0.Add(time.Hour).Format(time.RFC3339), t0, t1.Add(time.Hour).Format(time.RFC3339), t1) {
		t.Fatalf("expected equal relative TTL timestamps to match")
	}
	if MatchColdCacheClockValue("created_at", t0.Add(-30*time.Second).Format(time.RFC3339), t0, t1.Add(-5*time.Second).Format(time.RFC3339), t1) {
		t.Fatalf("expected distinct historical timestamps (-30s vs -5s) to be rejected")
	}
	if MatchColdCacheClockValue("created_at", "2020-01-01T00:00:00Z", t0, "2021-06-15T00:00:00Z", t1) {
		t.Fatalf("expected static historical dates to be rejected")
	}
	if MatchColdCacheClockValue("role", "admin", t0, "viewer", t1) {
		t.Fatalf("expected plain words to be rejected")
	}
	if MatchColdCacheClockValue("id", "521", t0, "522", t1) {
		t.Fatalf("expected plain numbers to be rejected")
	}
	if MatchColdCacheClockValue("checked_at", t0.Format(time.RFC3339), time.Time{}, t1.Format(time.RFC3339), t1) {
		t.Fatalf("expected zero anchor timestamp to fail closed")
	}
}
