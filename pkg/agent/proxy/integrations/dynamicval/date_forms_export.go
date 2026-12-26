package dynamicval

import "time"

// ParseExtraDateForm reports the calendar date spelled in s in one of the
// extra date forms (year=/month=/day= folders, y=/m=/d=, "Dec 26, 2026") and
// whether the form carries an hour. HTTP's path and clock-distance checks call
// it from outside this package.
func ParseExtraDateForm(s string) (t time.Time, hasHour bool, ok bool) {
	f, ok := parseExtraDateForm(s)
	if !ok {
		return time.Time{}, false, false
	}
	return f.t, f.kind == extraDateFormPartitionHour, true
}
