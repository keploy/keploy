package dynamicval

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestParseTimestampWeekdayGuardMatchesUnguarded verifies that the section-4
// weekday + ':' fast guard in parseTimestamp never changes any parse result
// across all alpha-starting date layouts (including mixed/upper/lower case,
// RFC850 full weekday names, JS parenthesized zone suffixes, near-misses, and
// multi-word log lines).
func TestParseTimestampWeekdayGuardMatchesUnguarded(t *testing.T) {
	unguardedSection4 := func(s string, loc *time.Location) (time.Time, tsFormat) {
		if len(s) < 20 || !isASCIIAlpha(s[0]) {
			return time.Time{}, tsFormatNone
		}
		clean := s
		if paren := strings.Index(clean, " ("); paren > 20 && strings.HasSuffix(clean, ")") {
			clean = clean[:paren]
		}
		for _, layout := range []string{
			http.TimeFormat,
			time.RFC1123,
			time.RFC1123Z,
			"Mon, 2 Jan 2006 15:04:05 -0700",
			"Mon, 2 Jan 2006 15:04:05 MST",
			time.RFC850,
			time.RFC822,
			time.RFC822Z,
			"Mon Jan 02 2006 15:04:05 GMT-0700",
			"Mon Jan 2 2006 15:04:05 GMT-0700",
		} {
			if tm, err := time.Parse(layout, clean); err == nil {
				return tm, tsFormatHTTPDate
			}
		}
		if tm, err := time.Parse(time.UnixDate, clean); err == nil {
			return tm, tsFormatUnixDate
		}
		if tm, err := time.Parse(time.RubyDate, clean); err == nil {
			return tm, tsFormatRubyDate
		}
		if tm, err := time.ParseInLocation(time.ANSIC, clean, loc); err == nil {
			return tm, tsFormatANSIC
		}
		return time.Time{}, tsFormatNone
	}

	samples := []string{
		// All reachable section-4 formats + case variations + all 7 weekdays.
		"Mon, 02 Jan 2006 15:04:05 GMT",
		"Tue, 25 Dec 2026 10:20:30 UTC",
		"Wed, 25 Dec 2026 10:20:30 +0530",
		"Thu, 2 Jan 2026 15:04:05 -0700",
		"Fri, 2 Jan 2026 15:04:05 MST",
		"Sat, 26 Dec 2026 04:00:00 GMT",
		"Sun, 27 Dec 2026 04:00:00 GMT",
		"MON, 02 JAN 2006 15:04:05 GMT",
		"mon, 02 jan 2006 15:04:05 gmt",
		"Monday, 02-Jan-06 15:04:05 MST",
		"Tuesday, 25-Dec-26 15:04:05 UTC",
		"Wednesday, 26-Dec-26 15:04:05 UTC",
		"Thursday, 27-Dec-26 15:04:05 UTC",
		"Friday, 28-Dec-26 15:04:05 UTC",
		"Saturday, 26-Dec-26 15:04:05 UTC",
		"SUNDAY, 27-DEC-26 15:04:05 UTC",
		"wednesday, 26-dec-26 15:04:05 utc",
		"Mon Jan 02 2006 15:04:05 GMT-0700 (Pacific Standard Time)",
		"Tue Jan 2 2006 15:04:05 GMT+0530 (India Standard Time)",
		"Wed Dec 25 15:04:05 UTC 2026",
		"Thu Dec 25 15:04:05 +0530 2026",
		"Fri Dec  2 15:04:05 2026",
		// Near-misses and log sentences that must be rejected quickly.
		"User Yasmin logged in from the mobile app with session c6j0f0u6s0",
		"Import finished for Yasmin, 10848 rows written to the archive",
		"Money transfer completed at 10:20:30 for account 12345",
		"Monday, the archive job completed without errors",
		"Monday, archive failed at 10:20:30 for account 12345",
		"Sunday morning batch finished 2000 items",
		"Satellites synced: 14 nodes online",
		"Tuebingen mirror synced at 10:20:30 UTC",
		"Friendly reminder: order 10023 shipped",
	}

	for _, s := range samples {
		wantT, wantFmt := unguardedSection4(s, time.UTC)
		gotT, gotFmt := parseTimestamp(s, time.UTC)
		if wantFmt != tsFormatNone {
			if gotFmt != wantFmt || !gotT.Equal(wantT) {
				t.Fatalf("parseTimestamp(%q) = (%v, %v); want (%v, %v)", s, gotT, gotFmt, wantT, wantFmt)
			}
		} else if gotFmt == tsFormatHTTPDate || gotFmt == tsFormatUnixDate || gotFmt == tsFormatRubyDate || gotFmt == tsFormatANSIC {
			t.Fatalf("parseTimestamp(%q) unexpectedly matched section-4 format %v (%v)", s, gotFmt, gotT)
		}
	}

	// Prove zero allocations when rejecting non-weekday English log sentences.
	logLine := "Import finished for Yasmin, 10848 rows written to the archive"
	allocs := testing.AllocsPerRun(100, func() {
		_, fmtKind := parseTimestamp(logLine, time.UTC)
		if fmtKind != tsFormatNone {
			t.Fatalf("unexpected format %v", fmtKind)
		}
	})
	if allocs != 0 {
		t.Fatalf("parseTimestamp(%q) allocated %.1f allocs/op; want 0", logLine, allocs)
	}
}

func BenchmarkParseTimestampLogLine(b *testing.B) {
	lines := []string{
		"User Yasmin logged in from the mobile app with session c6j0f0u6s0",
		"Import finished for Yasmin, 10848 rows written to the archive",
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = parseTimestamp(lines[i&1], time.UTC)
	}
}
