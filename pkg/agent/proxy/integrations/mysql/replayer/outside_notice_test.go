package replayer

import (
	"strings"
	"testing"
)

func TestMySQL_R37_TablePairMayBeDynamic_CalendarTokensAndStaticSiblings(t *testing.T) {
	dynamicPairs := [][2]string{
		{"events_2026_january", "events_2026_february"},
		{"events_2026_june", "events_2026_july"},
		{"events_2026_saturday", "events_2026_sunday"},
		{"events_2026_tuesday", "events_2026_thursday"},
		{"events_2026_march", "events_2026_may"},
		{"events_november", "events_october"},
		{"events_tue", "events_thu"},
		{"eventsJan", "eventsFeb"},
		{"events_abcdef", "events_abfedc"},
		{"tmp_aabbccddeeffaabb", "tmp_aabbccddeeffccdd"},
	}
	for _, tc := range dynamicPairs {
		if !mysqlTablePairMayBeDynamic(tc[0], tc[1]) {
			t.Errorf("mysqlTablePairMayBeDynamic(%q, %q) = false, want true", tc[0], tc[1])
		}
		// Exercise the exact outsideSnap.hasOtherMatchingExecStmt gate called at
		// match.go:5734 for pairs containing digits (where tablePairCouldBeDynamic
		// defers to the clock-aware judge and mysqlTablePairMayBeDynamic decides).
		if strings.Contains(tc[0], "2026") {
			recSQL := "SELECT v FROM " + tc[0] + " WHERE id = ?"
			liveSQL := "SELECT v FROM " + tc[1] + " WHERE id = ?"
			snap := &mysqlOutsideSnapshot{
				execStmts: []string{foldKey(sqlStatementIdentity(recSQL))},
			}
			snap.execOnce.Do(func() {})
			if !snap.hasOtherMatchingExecStmt(liveSQL, false) {
				t.Errorf("hasOtherMatchingExecStmt(%q -> %q) = false, want true", tc[0], tc[1])
			}
		}
	}

	staticPairs := [][2]string{
		{"list2357_flat_r", "list2357_nested_r"},
		{"orders_active", "orders_archived"},
		{"users_primary", "users_replica"},
	}
	for _, tc := range staticPairs {
		if mysqlTablePairMayBeDynamic(tc[0], tc[1]) {
			t.Errorf("mysqlTablePairMayBeDynamic(%q, %q) = true, want false (must keep 200-caller fast path)", tc[0], tc[1])
		}
		recSQL := "SELECT v FROM " + tc[0] + " WHERE id = ?"
		liveSQL := "SELECT v FROM " + tc[1] + " WHERE id = ?"
		snap := &mysqlOutsideSnapshot{
			execStmts: []string{foldKey(sqlStatementIdentity(recSQL))},
		}
		snap.execOnce.Do(func() {})
		if snap.hasOtherMatchingExecStmt(liveSQL, false) {
			t.Errorf("hasOtherMatchingExecStmt(%q -> %q) = true, want false", tc[0], tc[1])
		}
	}
}
