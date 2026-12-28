package dynamicval

import "time"

// TimestampShape summarizes the timestamp/date format of a single scalar value
// using the exact same parser rules as MatchFieldValueVerdict and
// MatchTimestamp. Callers that build time-erased shape indexes (such as
// app-start hidden background buckets) use KindTag to map compatible timestamp
// values to the same bucket without duplicating dynamicval's parser tables.
type TimestampShape struct {
	// KindTag identifies the compatible format family (including any leading
	// '+'/'-' sign). Two values that can match under MatchFieldValueVerdict as
	// KindTimestamp share the same KindTag.
	KindTag uint32
	// Sec is the parsed UTC Unix seconds (or UTC midnight for calendar dates).
	Sec int64
	// AltSec, when HasAltSec is true, holds an alternate Unix-epoch timestamp
	// interpretation for 10-digit values that are both valid compact YYYYMMDDHH
	// and valid Unix seconds.
	AltSec    int64
	HasAltSec bool
	// HasClock reports whether the form carries a time-of-day (checked via
	// relative clock offset) rather than a calendar day only.
	HasClock bool
	// IsEpoch reports whether the value is a bare/fractional/signed Unix epoch
	// (or 10-digit compact YYYYMMDDHH) that can overlap with long numeric IDs.
	IsEpoch bool
}

// ClassifyTimestampShape classifies a single scalar value according to
// MatchFieldValueVerdict's KindTimestamp grammar.
func ClassifyTimestampShape(fieldName, val string) (TimestampShape, bool) {
	if len(val) < 8 || len(val) > maxTimestampLen {
		return TimestampShape{}, false
	}

	var signTag uint32
	s := val
	if len(s) >= 9 && (s[0] == '+' || s[0] == '-') &&
		isUnsignedNumber(s[1:]) &&
		!isTimezoneFieldName(fieldName) &&
		clockRelativeDaysSign(fieldName) == 0 {
		if s[0] == '+' {
			signTag = 1 << 28
		} else {
			signTag = 2 << 28
		}
		s = s[1:]
	}

	if dk := plainDateKind(s); dk != plainDateNone {
		if t, err := time.Parse(dk.layout(), s); err == nil {
			return TimestampShape{
				KindTag:  signTag | (1 << 24) | uint32(dk),
				Sec:      t.Unix(),
				HasClock: false,
				IsEpoch:  false,
			}, true
		}
	}

	if signTag == 0 {
		if f, ok := parseExtraDateForm(s); ok {
			var tag uint32
			if f.kind == extraDateFormNamedMonthDay {
				// monthStyleMayBoth matches both short and full English month
				// names, so share one tag per caseStyle and let MatchTimestamp
				// enforce exact month-style compatibility.
				tag = (2 << 24) | (uint32(f.caseStyle) << 8) | 1
			} else {
				tag = (3 << 24) | (uint32(f.kind) << 20) | (f.sig & 0xfffff)
			}
			return TimestampShape{
				KindTag:  tag,
				Sec:      f.t.Unix(),
				HasClock: f.kind == extraDateFormPartitionHour,
				IsEpoch:  false,
			}, true
		}
	}

	if len(s) == 10 && !isNonCalendarFieldName(fieldName) {
		if dt, ok := parseCompactDateHour(s); ok {
			shape := TimestampShape{
				KindTag:  signTag | (4 << 24) | uint32(tsFormatUnixSec),
				Sec:      dt.Unix(),
				HasClock: true,
				IsEpoch:  true,
			}
			if unixT, fmtKind := parseTimestamp(s, time.UTC); fmtKind == tsFormatUnixSec {
				shape.AltSec = unixT.Unix()
				shape.HasAltSec = true
			}
			return shape, true
		}
	}

	if t, fmtKind := parseTimestamp(s, time.UTC); fmtKind != tsFormatNone {
		return TimestampShape{
			KindTag:  signTag | (4 << 24) | uint32(fmtKind),
			Sec:      t.Unix(),
			HasClock: true,
			IsEpoch:  isNumericEpochFormat(fmtKind),
		}, true
	}

	return TimestampShape{}, false
}
