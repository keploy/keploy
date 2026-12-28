package dynamicval

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// parseTimestampLegacy is the verbatim pre-cure implementation from base
// 80d0c8d0ef, kept strictly in tests as the differential oracle for
// parseTimestamp.
func parseTimestampLegacy(s string, loc *time.Location) (time.Time, tsFormat) {
	if s == "" || len(s) > maxTimestampLen {
		return time.Time{}, tsFormatNone
	}
	if loc == nil {
		loc = time.UTC
	}

	if len(s) == 16 && s[8] == 'T' && s[15] == 'Z' {
		if t, err := time.Parse("20060102T150405Z", s); err == nil {
			return t, tsFormatAmzDate
		}
	}

	if len(s) >= 16 && s[4] == '-' && s[7] == '-' && (s[10] == 'T' || s[10] == 't') {
		iso := s
		if s[10] == 't' {
			iso = s[:10] + "T" + s[11:]
		}
		if strings.HasSuffix(iso, "z") {
			iso = iso[:len(iso)-1] + "Z"
		}
		if br := strings.IndexByte(iso, '['); br >= 16 && strings.HasSuffix(iso, "]") {
			iso = iso[:br]
		}
		if len(iso) >= 20 {
			for _, layout := range []string{
				time.RFC3339Nano,
				time.RFC3339,
				"2006-01-02T15:04:05.999999999-0700",
				"2006-01-02T15:04:05-0700",
				"2006-01-02T15:04:05.999999999-07",
				"2006-01-02T15:04:05-07",
			} {
				if t, err := time.Parse(layout, iso); err == nil {
					return t, tsFormatRFC3339
				}
			}
		}
		if len(iso) >= 17 && iso[13] == ':' && (iso[16] == 'Z' || iso[16] == '+' || iso[16] == '-') {
			for _, layout := range []string{
				"2006-01-02T15:04Z07:00",
				"2006-01-02T15:04-0700",
				"2006-01-02T15:04-07",
			} {
				if t, err := time.Parse(layout, iso); err == nil {
					return t, tsFormatRFC3339
				}
			}
		}
		if len(iso) == 16 && iso[13] == ':' {
			if t, err := time.ParseInLocation("2006-01-02T15:04", iso, loc); err == nil {
				return t, tsFormatNaiveISOT
			}
		}
		if len(iso) >= 19 && iso[13] == ':' && iso[16] == ':' {
			for _, layout := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05"} {
				if t, err := time.ParseInLocation(layout, iso, loc); err == nil {
					return t, tsFormatNaiveISOT
				}
			}
		}
	}

	if len(s) >= 19 && s[4] == '-' && s[7] == '-' && s[10] == ' ' && s[13] == ':' && s[16] == ':' {
		clean := s
		if mIdx := strings.Index(clean, " m="); mIdx > 19 {
			clean = clean[:mIdx]
		}
		for _, layout := range []string{
			"2006-01-02 15:04:05.999999999-07:00",
			"2006-01-02 15:04:05-07:00",
			"2006-01-02 15:04:05.999999999-0700",
			"2006-01-02 15:04:05-0700",
			"2006-01-02 15:04:05.999999999-07",
			"2006-01-02 15:04:05-07",
			"2006-01-02 15:04:05.999999999Z07:00",
			"2006-01-02 15:04:05.999999999 -0700 MST",
			"2006-01-02 15:04:05 -0700 MST",
			"2006-01-02 15:04:05.999999999 -0700 -0700",
			"2006-01-02 15:04:05 -0700 -0700",
			"2006-01-02 15:04:05.999999999 -0700",
			"2006-01-02 15:04:05 -0700",
			"2006-01-02 15:04:05.999999999 -07:00",
			"2006-01-02 15:04:05 -07:00",
			"2006-01-02 15:04:05.999999999 MST",
			"2006-01-02 15:04:05 MST",
		} {
			if t, err := time.Parse(layout, clean); err == nil {
				return t, tsFormatSQLWithTZ
			}
		}
		for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
			if t, err := time.ParseInLocation(layout, s, loc); err == nil {
				return t, tsFormatNaiveDateTime
			}
		}
	}

	if len(s) >= 20 && isASCIIAlpha(s[0]) && hasWeekdayDatePrefix(s) && strings.IndexByte(s, ':') >= 0 {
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
			if t, err := time.Parse(layout, clean); err == nil {
				return t, tsFormatHTTPDate
			}
		}
		if t, err := time.Parse(time.UnixDate, clean); err == nil {
			return t, tsFormatUnixDate
		}
		if t, err := time.Parse(time.RubyDate, clean); err == nil {
			return t, tsFormatRubyDate
		}
		if t, err := time.ParseInLocation(time.ANSIC, clean, loc); err == nil {
			return t, tsFormatANSIC
		}
	}

	if len(s) == 14 && isAllDigits(s) {
		if t, err := time.ParseInLocation("20060102150405", s, loc); err == nil && t.Year() >= 2000 && t.Year() <= 2100 {
			return t, tsFormatCompactDateTime
		}
	}
	if len(s) == 18 && s[14] == '.' && isAllDigits(s[:14]) && isAllDigits(s[15:]) {
		if t, err := time.ParseInLocation("20060102150405.000", s, loc); err == nil && t.Year() >= 2000 && t.Year() <= 2100 {
			return t, tsFormatCompactDateTime
		}
	}

	if dot := strings.IndexByte(s, '.'); (dot == 10 || dot == 13) && len(s) > dot+1 && len(s) <= 30 {
		intPart, fracPart := s[:dot], s[dot+1:]
		if isAllDigits(intPart) && isAllDigits(fracPart) {
			if dot == 10 {
				sec, err := strconv.ParseInt(intPart, 10, 64)
				if err == nil && sec >= 946684800 && sec <= 4102444800 {
					if len(fracPart) > 9 {
						fracPart = fracPart[:9]
					}
					padded := fracPart + strings.Repeat("0", 9-len(fracPart))
					if nsec, nerr := strconv.ParseInt(padded, 10, 64); nerr == nil {
						return time.Unix(sec, nsec).UTC(), tsFormatUnixSec
					}
				}
			} else {
				ms, err := strconv.ParseInt(intPart, 10, 64)
				if err == nil && ms >= 946684800000 && ms <= 4102444800000 {
					if len(fracPart) > 6 {
						fracPart = fracPart[:6]
					}
					padded := fracPart + strings.Repeat("0", 6-len(fracPart))
					if subMsNs, nerr := strconv.ParseInt(padded, 10, 64); nerr == nil {
						return time.Unix(ms/1000, (ms%1000)*1e6+subMsNs).UTC(), tsFormatUnixMilli
					}
				}
			}
		}
	}

	if isAllDigits(s) {
		switch len(s) {
		case 10:
			sec, err := strconv.ParseInt(s, 10, 64)
			if err == nil && sec >= 946684800 && sec <= 4102444800 {
				return time.Unix(sec, 0).UTC(), tsFormatUnixSec
			}
		case 13:
			ms, err := strconv.ParseInt(s, 10, 64)
			if err == nil && ms >= 946684800000 && ms <= 4102444800000 {
				return time.UnixMilli(ms).UTC(), tsFormatUnixMilli
			}
		case 16:
			us, err := strconv.ParseInt(s, 10, 64)
			if err == nil && us >= 946684800000000 && us <= 4102444800000000 {
				return time.UnixMicro(us).UTC(), tsFormatUnixMicro
			}
		case 19:
			ns, err := strconv.ParseInt(s, 10, 64)
			if err == nil && ns >= 946684800000000000 && ns <= 4102444800000000000 {
				return time.Unix(0, ns).UTC(), tsFormatUnixNano
			}
		}
	}
	return time.Time{}, tsFormatNone
}

func plainDateKindLegacy(s string) plainDateFmt {
	switch len(s) {
	case 11:
		if s[2] == '-' && s[6] == '-' {
			if _, err := time.Parse("02-Jan-2006", s); err == nil {
				return plainDateNamedDMY
			}
		}
		if s[4] == '-' && s[8] == '-' {
			if _, err := time.Parse("2006-Jan-02", s); err == nil {
				return plainDateNamedYMD
			}
		}
	case 10:
		if s[4] == '-' && s[7] == '-' {
			if _, err := time.Parse("2006-01-02", s); err == nil {
				return plainDateISO
			}
		}
		if s[2] == '/' && s[5] == '/' {
			if _, err := time.Parse("02/01/2006", s); err == nil {
				return plainDateDMY
			}
		}
		if s[4] == '.' && s[7] == '.' {
			if _, err := time.Parse("2006.01.02", s); err == nil {
				return plainDateDotYMD
			}
		}
		if s[2] == '.' && s[5] == '.' {
			if _, err := time.Parse("02.01.2006", s); err == nil {
				return plainDateDotDMY
			}
		}
	case 8:
		if isAllDigits(s) {
			if t, err := time.Parse("20060102", s); err == nil && t.Year() >= 2000 && t.Year() <= 2100 {
				return plainDateCompact
			}
		}
	}
	return plainDateNone
}

var timestampDiffSamples = []string{
	// 1. AWS X-Amz-Date
	"20261227T150405Z",
	"20240229T235959Z",
	"20250229T235959Z", // non-leap invalid
	"20261227T240000Z", // bad hour

	// 2. ISO-8601 / RFC3339 / Java ZonedDateTime / naive ISO-T
	"2026-12-27T11:00:00Z",
	"2026-12-27t11:00:00z",
	"2026-12-27T11:00:00.123Z",
	"2026-12-27T11:00:00.123456789Z",
	"2026-12-27T11:00:00,500Z",
	"2026-12-27T11:00:00+05:30",
	"2026-12-27T11:00:00.25-04:00",
	"2026-12-27T11:00:00+00:00",
	"2026-12-27T11:00:00-00:00",
	"2026-12-27T11:00:00+0530",
	"2026-12-27T11:00:00.123456-0700",
	"2026-12-27T11:00:00+05",
	"2026-12-27T11:00:00.5-07",
	"2026-12-27T11:00:00+05:30[Asia/Kolkata]",
	"2026-12-27T11:00:00Z[UTC]",
	"2026-12-27T11:00:00z[UTC]",
	"2026-12-27T11:00Z",
	"2026-12-27T11:00z",
	"2026-12-27T11:00+05:30",
	"2026-12-27T11:00+0530",
	"2026-12-27T11:00-07",
	"2026-12-27T11:00",
	"2026-12-27t11:00",
	"2026-12-27T11:00:00",
	"2026-12-27T11:00:00.000",
	"2026-12-27T11:00:00.123456789",
	"2026-03-08T02:30:00", // US DST spring-forward gap
	"2026-11-01T01:30:00", // US DST fall-back overlap

	// 3. SQL / PostgreSQL timestamptz / Ruby / Go time.String() / naive SQL
	"2026-12-27 11:00:00",
	"2026-12-27 11:00:00.000",
	"2026-12-27 11:00:00.123456",
	"2026-12-27 11:00:00.123456789",
	"2026-12-27 11:00:00,123",
	"2026-12-27 11:00:00+00:00",
	"2026-12-27 11:00:00.123+05:30",
	"2026-12-27 11:00:00-0700",
	"2026-12-27 11:00:00.5+0530",
	"2026-12-27 11:00:00+05",
	"2026-12-27 11:00:00.5-07",
	"2026-12-27 11:00:00Z",
	"2026-12-27 11:00:00.123Z",
	"2026-12-27 11:00:00 +0000 UTC",
	"2026-12-27 11:00:00.123456 +0000 UTC m=+0.001234567",
	"2026-12-27 11:00:00 +0530 IST",
	"2026-12-27 11:00:00.123 +0530 IST m=+1.25",
	"2026-12-27 11:00:00 +0530 +0530",
	"2026-12-27 11:00:00.5 -0400 -0400",
	"2026-12-27 11:00:00 +0530",
	"2026-12-27 11:00:00.123 -0700",
	"2026-12-27 11:00:00 +05:30",
	"2026-12-27 11:00:00.123 -04:00",
	"2026-12-27 11:00:00 UTC",
	"2026-12-27 11:00:00.123 UTC",
	"2026-12-27 11:00:00 MST",
	"2026-12-27 11:00:00.123 EST",
	"2026-12-27 11:00:00 m=+0.001", // invalid: no zone before m=
	"2026-12-27 11:00:00 +05:37",   // odd non-quarter-hour offset

	// 4. Alpha-starting dates
	"Sun, 27 Dec 2026 12:00:00 GMT",
	"Sun, 27 Dec 2026 12:00:00 UTC",
	"Sun, 27 Dec 2026 12:00:00 MST",
	"Sun, 27 Dec 2026 12:00:00 +0530",
	"Sun, 27 Dec 2026 12:00:00 -0700",
	"Sun, 7 Dec 2026 12:00:00 GMT",
	"Sun, 7 Dec 2026 12:00:00 MST",
	"Sun, 7 Dec 2026 12:00:00 +0530",
	"Sunday, 27-Dec-26 12:00:00 GMT",
	"Monday, 02-Jan-06 15:04:05 MST",
	"Sun Dec 27 2026 12:00:00 GMT+0530 (India Standard Time)",
	"Sun Dec 27 2026 12:00:00 GMT-0700",
	"Sun Dec 7 2026 12:00:00 GMT-0700",
	"Sun Dec 27 12:00:00 UTC 2026",
	"Sun Dec  7 12:00:00 MST 2026",
	"Sun Dec 27 12:00:00 +0530 2026",
	"Sun Dec 27 12:00:00 2026",
	"Sun Dec  7 12:00:00 2026",

	// 5. Compact 14 / 18
	"20261227110000",
	"20261227110000.123",
	"19991231235959",      // out of 2000..2100 range
	"21010101000000",      // out of 2000..2100 range
	"20261227110000.12",   // short frac
	"20261227110000.1234", // long frac

	// 6 & 7. Fractional & integer Unix epochs
	"1798365600.123456",
	"1798365600.123456789999",
	"1798365600000.123",
	"1798365600000.123456789",
	"1798365600",
	"1798365600000",
	"1798365600000000",
	"1798365600000000000",
	"946684799",  // below min epoch
	"4102444801", // above max epoch

	// Wrong, boundary, leap-year, and adversarial inputs
	"",
	"not a timestamp",
	"order-1001",
	"2026-12-27",
	"2026-00-01T00:00:00Z",
	"2026-13-01T00:00:00Z",
	"2026-02-29T00:00:00Z",
	"2024-02-29T00:00:00Z",
	"2000-02-29T00:00:00Z",
	"1900-02-29T00:00:00Z",
	"0000-02-29T00:00:00Z",
	"2026-12-27T24:00:00Z",
	"2026-12-27T11:60:00Z",
	"2026-12-27T11:00:60Z",
	"2026-12-27T11:00:00.Z",
	"2026-12-27T11:00:00.1234567890Z",
	"2026-12-27T11:00:00+24:00",
	"2026-12-27T11:00:00+05:60",
	"2026-12-27T11:00:00+05:3",
	"2026-12-27T11:00:00+053",
	"2026-12-27T11:00:00+5",
	"2026-12-27 11:00:00 bad",
	"2026-12-27 11:00:00.1234567890",
	"2026-12-27 11:00:00.",
	"2026-12-27 11:00:00 ",
	"2026-12-27 11:00:00 +05:30 extra",
	"2026-12-27 11:00:00 +05",
	"2026-12-27 11:00:00+05:30 trailing",
	"2026-12-27T11:00:00+05:30[unclosed",
	"Monday morning meeting at 10:00:00 in room 2026",
	"Sun, 99 Dec 2026 12:00:00 GMT",
	"Sun, 27 Xxx 2026 12:00:00 GMT",
	"Sun, 27 Dec 2026 12:00:00 +05",
	"Sun, 27 Dec 2026 12:00:00 +0015",
	"Sun, 7 Dec 2026 12:00:00 +0015",
	"Sun, 1  DeC 0000 00:00:00 GMT",
	"Sun DeC 1 0:00:00 0000",
	"Sun Dec 27 12:00:00 +0015 2026",
	"Sun Dec 27 12:00:00 GMT+05 2026",
	"0000-01-01 00:00:00  AAA",
	"0000-01-01T0:00:00+00",
	"0000-01-01 0:00:00 +00",
	"0000-01-01  0:00:00",
	"0000-01-01 00:00:00 +1000 +0000",
	strings.Repeat("2", maxTimestampLen+1),
}

func assertParsedEqual(t testing.TB, s string, loc *time.Location) {
	t.Helper()
	gotT, gotFmt := parseTimestamp(s, loc)
	wantT, wantFmt := parseTimestampLegacy(s, loc)
	if gotFmt != wantFmt {
		t.Fatalf("parseTimestamp(%q, %v) fmt=%v, legacy=%v (gotT=%v wantT=%v)", s, loc, gotFmt, wantFmt, gotT, wantT)
	}
	if wantFmt == tsFormatNone {
		if !gotT.IsZero() {
			t.Fatalf("parseTimestamp(%q, %v) non-zero time %v on tsFormatNone", s, loc, gotT)
		}
		return
	}
	if !gotT.Equal(wantT) {
		t.Fatalf("parseTimestamp(%q, %v) time=%v, legacy=%v (fmt=%v)", s, loc, gotT, wantT, gotFmt)
	}
	gotName, gotOff := gotT.Zone()
	wantName, wantOff := wantT.Zone()
	if gotOff != wantOff || gotName != wantName {
		t.Fatalf("parseTimestamp(%q, %v) zone=(%q,%d), legacy=(%q,%d) (gotT=%v wantT=%v)", s, loc, gotName, gotOff, wantName, wantOff, gotT, wantT)
	}
}

func TestParseTimestamp_ZoneNameParityWithLocalAndWriteAdmit(t *testing.T) {
	// Verify numeric-offset zone names match Go time.Parse under the active
	// process time.Local (e.g. TZ=UTC -> ("UTC",0), TZ=Asia/Kolkata ->
	// ("IST",+19800)) so write_admit.go zone-name comparisons stay identical.
	pairs := [][2]string{
		{"2026-12-27T11:17:06Z", "2026-12-27T11:17:36+00:00"},
		{"2026-12-27 11:17:06Z", "2026-12-27 11:17:36+00:00"},
		{"2026-12-27 11:17:06 +0530 IST", "2026-12-28 11:17:06 +0530"},
		{"2026-12-27T11:17:06+05:30", "2026-12-28T11:17:06+05:30"},
		{"2026-12-27T11:17:06-05:00", "2026-12-28T11:17:06-05:00"},
	}
	for _, p := range pairs {
		assertParsedEqual(t, p[0], time.UTC)
		assertParsedEqual(t, p[1], time.UTC)
	}
	recAt := time.Date(2026, 12, 27, 11, 17, 6, 0, time.UTC)
	now := recAt.Add(30 * time.Second)
	for _, tc := range []struct {
		rec, live string
		recAt     time.Time
		now       time.Time
	}{
		{"2026-12-27T11:17:06Z", "2026-12-27T11:17:36+00:00", recAt, now},
		{"2026-12-27 11:17:06Z", "2026-12-27 11:17:36+00:00", recAt, now},
		{"2026-12-27 11:17:06 +0530 IST", "2026-12-28 11:17:06 +0530", recAt, recAt.Add(24 * time.Hour)},
	} {
		// Compare fast parseTimestamp against legacy on write_admit's exact
		// zone-name equality check.
		rFast, _ := parseTimestamp(tc.rec, time.UTC)
		lFast, _ := parseTimestamp(tc.live, time.UTC)
		rLeg, _ := parseTimestampLegacy(tc.rec, time.UTC)
		lLeg, _ := parseTimestampLegacy(tc.live, time.UTC)
		rnF, roF := rFast.Zone()
		lnF, loF := lFast.Zone()
		rnL, roL := rLeg.Zone()
		lnL, loL := lLeg.Zone()
		fastSame := roF == loF && rnF == lnF
		legSame := roL == loL && rnL == lnL
		if fastSame != legSame {
			t.Fatalf("zone-name match mismatch for (%q, %q): fast=(%q,%d vs %q,%d) legacy=(%q,%d vs %q,%d)",
				tc.rec, tc.live, rnF, roF, lnF, loF, rnL, roL, lnL, loL)
		}
		_ = matchBareReceiptLockTableTime("locks.locked_at", tc.rec, tc.live, tc.recAt)
		_ = matchBareReceiptClockTimestampDateOffset(tc.rec, tc.live, Options{RecordedAt: tc.recAt, Now: tc.now})
	}
}

func TestParseTimestamp_DifferentialAllLayoutsZonesAndTruncations(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		ny = time.FixedZone("EST", -5*3600)
	}
	ist, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		ist = time.FixedZone("IST", 5*3600+30*60)
	}
	nz, err := time.LoadLocation("Pacific/Auckland")
	if err != nil {
		nz = time.FixedZone("NZDT", 13*3600)
	}
	zones := []*time.Location{
		nil,
		time.UTC,
		time.FixedZone("FIXED_P0530", 5*3600+30*60),
		time.FixedZone("FIXED_M0400", -4*3600),
		ny,
		ist,
		nz,
	}

	for _, loc := range zones {
		for _, sample := range timestampDiffSamples {
			assertParsedEqual(t, sample, loc)
			// Test EVERY prefix truncation of every sample to catch cut-off bugs.
			for cut := 0; cut < len(sample) && cut <= maxTimestampLen+1; cut++ {
				assertParsedEqual(t, sample[:cut], loc)
			}
		}
	}
}

func TestPlainDateKind_Differential(t *testing.T) {
	samples := []string{
		"", "2026-12-27", "2024-02-29", "2025-02-29", "2026-13-01", "2026-00-10",
		"27/12/2026", "29/02/2024", "29/02/2025", "32/01/2026",
		"2026.12.27", "27.12.2026", "2026.02.29", "29.02.2024",
		"27-Dec-2026", "27-dec-2026", "27-DEC-2026", "2026-Dec-27", "2026-Feb-29", "2024-Feb-29",
		"27-Xxx-2026", "2026-Xxx-27",
		"20261227", "20000229", "21000228", "21000229", "19991231", "21010101",
		"order-1001", "2026-12-27 11:00:00",
	}
	for _, s := range samples {
		if got, want := plainDateKind(s), plainDateKindLegacy(s); got != want {
			t.Fatalf("plainDateKind(%q) = %v, legacy = %v", s, got, want)
		}
		for cut := 0; cut < len(s); cut++ {
			sub := s[:cut]
			if got, want := plainDateKind(sub), plainDateKindLegacy(sub); got != want {
				t.Fatalf("plainDateKind(%q) = %v, legacy = %v", sub, got, want)
			}
		}
	}
}

func FuzzParseTimestampDifferential(f *testing.F) {
	for _, s := range timestampDiffSamples {
		f.Add(s)
	}
	ist := time.FixedZone("IST", 5*3600+30*60)
	f.Fuzz(func(t *testing.T, s string) {
		assertParsedEqual(t, s, time.UTC)
		assertParsedEqual(t, s, ist)
		if got, want := plainDateKind(s), plainDateKindLegacy(s); got != want {
			t.Fatalf("plainDateKind(%q) = %v, legacy = %v", s, got, want)
		}
	})
}

func TestParseTimestamp_ZeroAllocsHotPaths(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	zeroAllocCases := []struct {
		name string
		s    string
		loc  *time.Location
	}{
		{"naive_sql_ms", "2026-12-27 11:00:00.000", time.UTC},
		{"naive_sql_sec", "2026-12-27 11:00:00", ist},
		{"rfc3339_z", "2026-12-27T11:00:00.123Z", time.UTC},
		{"rfc3339_offset", "2026-12-27T11:00:00.123+05:30", time.UTC},
		{"rfc3339_java_zdt", "2026-12-27T11:00:00+05:30[Asia/Kolkata]", time.UTC},
		{"naive_iso_t", "2026-12-27T11:00:00.000", time.UTC},
		{"sql_with_offset", "2026-12-27 11:00:00.123+05:30", time.UTC},
		{"sql_go_utc_mono", "2026-12-27 11:00:00.123456 +0000 UTC m=+0.001", time.UTC},
		{"amz_date", "20261227T150405Z", time.UTC},
		{"compact_14", "20261227110000", time.UTC},
		{"compact_18", "20261227110000.123", time.UTC},
		{"frac_epoch_sec", "1798365600.123456", time.UTC},
		{"bare_epoch_ms", "1798365600000", time.UTC},
		{"invalid_sql_like", "2026-12-27 11:00:00 bad", time.UTC},
		{"invalid_order", "order-1001", time.UTC},
	}
	for _, tc := range zeroAllocCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			allocs := testing.AllocsPerRun(200, func() {
				_, _ = parseTimestamp(tc.s, tc.loc)
			})
			if allocs != 0 {
				t.Fatalf("parseTimestamp(%q) allocs/op = %.1f, want 0", tc.s, allocs)
			}
		})
	}

	t.Run("match_timestamp_naive_sql_frozen_and_shifted_zero_allocs", func(t *testing.T) {
		recAt := time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC)
		now := time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC)
		opts := Options{FieldName: "lock_until", RecordedAt: recAt, Now: now}
		allocsFrozen := testing.AllocsPerRun(100, func() {
			_ = MatchTimestamp("2026-12-27 11:01:00.000", "2026-12-27 11:01:30.500", opts)
		})
		allocsMoved := testing.AllocsPerRun(100, func() {
			_ = MatchTimestamp("2026-12-27 11:01:00.000", "2026-12-28 11:01:00.000", opts)
		})
		t.Logf("MatchTimestamp naive SQL allocs/op: frozen=%.1f moved=%.1f", allocsFrozen, allocsMoved)
		if allocsFrozen != 0 || allocsMoved != 0 {
			t.Fatalf("MatchTimestamp naive SQL allocs/op: frozen=%.1f moved=%.1f, want 0", allocsFrozen, allocsMoved)
		}
	})
}

func BenchmarkParseTimestamp(b *testing.B) {
	inputs := []struct {
		name string
		s    string
	}{
		{"naive_sql_ms", "2026-12-27 11:00:00.000"},
		{"rfc3339_z", "2026-12-27T11:00:00.123Z"},
		{"sql_with_tz", "2026-12-27 11:00:00.123+05:30"},
		{"http_date", "Sun, 27 Dec 2026 12:00:00 GMT"},
	}
	for _, in := range inputs {
		b.Run("fast/"+in.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_, _ = parseTimestamp(in.s, time.UTC)
			}
		})
		b.Run("legacy/"+in.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_, _ = parseTimestampLegacy(in.s, time.UTC)
			}
		})
	}
}

func BenchmarkMatchTimestamp_NaiveSQL(b *testing.B) {
	recAt := time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC)
	opts := Options{FieldName: "lock_until", RecordedAt: recAt, Now: now}
	b.Run("frozen_mismatch", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = MatchTimestamp("2026-12-27 11:01:00.000", "2026-12-27 11:01:30.500", opts)
		}
	})
	b.Run("moved_match", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = MatchTimestamp("2026-12-27 11:01:00.000", "2026-12-28 11:01:00.000", opts)
		}
	})
}
