package dynamicval

import (
	"strings"
	"time"
)

// Calendar-date zone-match ranks used strictly to ORDER candidates within the
// same group (known-zone match ahead of phantom-offset match ahead of
// mismatched dates), never to refuse an unlearned cross-midnight timezone.
const (
	DateZoneRankKnownZone   uint8 = 0 // every changed date fits in a known zone (or non-day / unset)
	DateZoneRankOtherOffset uint8 = 1 // fits only through another IANA timezone offset
	DateZoneRankMismatch    uint8 = 2 // calendar dates do not stand at the same clock distance
)

// parseCalendarDayToken parses a standalone day-only calendar date token
// across plain ISO/slash/dot/underscore/compact dates, named dates, additional
// numeric dates, and extra date forms (excluding hour-bearing forms).
func parseCalendarDayToken(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if dk := plainDateKind(s); dk != plainDateNone {
		if t, err := time.Parse(dk.layout(), s); err == nil {
			return t, true
		}
	}
	if len(s) >= 10 && len(s) <= 12 {
		for _, layout := range crossZoneNamedDateLayouts {
			if t, err := time.Parse(layout, s); err == nil && t.Format(layout) == s {
				return t, true
			}
		}
	}
	if isAdditionalNumericDate(s) {
		for _, layout := range additionalNumericDateLayouts {
			if t, err := time.Parse(layout, s); err == nil && t.Format(layout) == s {
				return t, true
			}
		}
	}
	if t, hasHour, ok := ParseExtraDateForm(s); ok && !hasHour {
		return t, true
	}
	return time.Time{}, false
}

// parseCalendarDayPair parses recVal and liveVal as a pair of same-family
// day-only calendar dates (matching SameClockDistance's calendar-day forms).
func parseCalendarDayPair(recVal, liveVal string) (time.Time, time.Time, bool) {
	recVal = strings.TrimSpace(recVal)
	liveVal = strings.TrimSpace(liveVal)
	if recVal == "" || liveVal == "" {
		return time.Time{}, time.Time{}, false
	}
	if rDK, lDK := plainDateKind(recVal), plainDateKind(liveVal); rDK != plainDateNone && rDK == lDK {
		layout := rDK.layout()
		if rt, err1 := time.Parse(layout, recVal); err1 == nil {
			if lt, err2 := time.Parse(layout, liveVal); err2 == nil {
				return rt, lt, true
			}
		}
	}
	if rt, lt, ok := parseExtraDateFormDayPair(recVal, liveVal); ok {
		return rt, lt, true
	}
	rt, okR := parseCalendarDayToken(recVal)
	lt, okL := parseCalendarDayToken(liveVal)
	if okR && okL {
		return rt, lt, true
	}
	return time.Time{}, time.Time{}, false
}

// SameClockDateInKnownZones reports whether recVal and liveVal stand at the
// exact same calendar-day distance in at least one known clock zone (UTC,
// local, recording zone, replay Now zone, learned AppZone, or each side's own
// explicit zone). Non-day timestamps and non-date strings return true.
//
// Used strictly to ORDER known-zone matches ahead of phantom IANA-offset
// matches across known vs unlearned time zones, never to refuse an unlearned
// cross-midnight timezone such as an app in +05:30 beside a UTC agent.
func SameClockDateInKnownZones(recVal, liveVal string, opts Options) bool {
	if opts.RecordedAt.IsZero() || opts.Now.IsZero() {
		return true
	}
	rt, lt, ok := parseCalendarDayPair(recVal, liveVal)
	if !ok {
		return true
	}
	sameIn := func(loc *time.Location) bool {
		if loc == nil {
			return false
		}
		ry, rm, rd := opts.RecordedAt.In(loc).Date()
		ny, nm, nd := opts.Now.In(loc).Date()
		return lt.Sub(time.Date(ny, nm, nd, 0, 0, 0, 0, time.UTC)) ==
			rt.Sub(time.Date(ry, rm, rd, 0, 0, 0, 0, time.UTC))
	}
	if sameIn(time.UTC) || sameIn(time.Local) || sameIn(opts.RecordedAt.Location()) || sameIn(opts.Now.Location()) || sameIn(opts.AppZone) {
		return true
	}
	ry, rm, rd := opts.RecordedAt.Date()
	ny, nm, nd := opts.Now.Date()
	return lt.Sub(time.Date(ny, nm, nd, 0, 0, 0, 0, time.UTC)) ==
		rt.Sub(time.Date(ry, rm, rd, 0, 0, 0, 0, time.UTC))
}

// ClockDateZoneRank classifies a pair of values into the 3-tier ordering rank:
//   - DateZoneRankKnownZone (0): non-day pair, missing clocks, or same calendar
//     day distance in a known clock zone (UTC, Local, RecordedAt, Now, AppZone).
//   - DateZoneRankOtherOffset (1): fits SameClockDistance only via another
//     timezone offset (e.g. phantom UTC+13:45 or unlearned +05:30 across midnight).
//   - DateZoneRankMismatch (2): both are calendar-day tokens that do not stand
//     at the same clock distance in any timezone.
func ClockDateZoneRank(recVal, liveVal string, opts Options) uint8 {
	if opts.RecordedAt.IsZero() || opts.Now.IsZero() {
		return DateZoneRankKnownZone
	}
	if _, _, ok := parseCalendarDayPair(recVal, liveVal); !ok {
		return DateZoneRankKnownZone
	}
	if SameClockDateInKnownZones(recVal, liveVal, opts) {
		return DateZoneRankKnownZone
	}
	if SameClockDistance(recVal, liveVal, opts) {
		return DateZoneRankOtherOffset
	}
	return DateZoneRankMismatch
}
