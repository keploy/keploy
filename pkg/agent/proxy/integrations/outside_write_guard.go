package integrations

// AllowOutsideChangedWriteReuse reports whether an outside-of-test changed
// write (a mutating request whose content differs from the recorded
// invocation, including by an app-minted ID or clock timestamp) may reuse an
// already-used recording when no unused fitting recording remains.
//
// Reads (isWrite == false), exact repeats (changed == false), and unused
// recordings (used == false) are unaffected and return true. When an outside
// write is changed and only used recordings remain (used == true), reuse is
// allowed only for plain protocol receipts (answerHasData == false); writes
// whose recorded answer carries data (answerHasData == true) are refused so
// a background write never receives an earlier write's answer data.
func AllowOutsideChangedWriteReuse(isWrite, changed, used, answerHasData bool) bool {
	if !isWrite || !changed || !used {
		return true
	}
	return !answerHasData
}
