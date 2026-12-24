package integrations

// OutsideTestView reports whether db is currently serving NO test's view
// (before the first test, between tests, or after the last test — Case 39).
//
// All parsers share this single predicate so outside-of-test fallback
// selection never fires while an open test's view is being served (sv.Test != "")
// and never fires on a non-exact store.
func OutsideTestView(db MockMemDb) bool {
	if db == nil {
		return false
	}
	sv, exact := SequenceViewOf(db)
	return exact && sv.Test == ""
}
