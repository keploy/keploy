package integrations

// WholeRunChangingValuesReader is an optional MockMemDb capability enabled
// ONLY for whole-run (non-per-test) `keploy mock replay` sessions.
//
// Strict matching always runs first with zero extra work on exact hits. Only
// when a call misses strict exact matching in whole-run mode, the matcher
// checks unconsumed recordings in strict recorded order against the closed
// per-run dynamic allowlist (UUID, ULID, ObjectID, KSUID, prefixed ID,
// high-entropy opaque token >= 20 chars not seen in clear elsewhere, clock/
// timestamp near recording & replay time, and standard correlation headers).
type WholeRunChangingValuesReader interface {
	WholeRunChangingValues() bool
	// RecordWholeRunClearValues stores scalar values seen in clear in live
	// requests of this replay session so that a value sent in clear elsewhere
	// in the run is rejected as application data rather than matched as a
	// generic high-entropy opaque token.
	RecordWholeRunClearValues(values []string)
	// SeenWholeRunClearValue reports whether v was recorded as a clear value
	// in an earlier request of this replay session (or whether the clear-value
	// tracker overflowed / skipped an oversized body and must fail closed).
	SeenWholeRunClearValue(value string) bool
	// MarkWholeRunClearOverflow marks that the clear-value tracker skipped an
	// oversized body or reached its entry bound so SeenWholeRunClearValue fails
	// closed for generic opaque tokens while structured IDs and clocks stay on.
	MarkWholeRunClearOverflow()
	// RecordWholeRunMatchedFields records human-readable field paths (e.g.
	// "body.id", "path[2]", "header.x-request-id") matched via the whole-run
	// changing-values allowlist and returns true for fields seen for the first
	// time in this session.
	RecordWholeRunMatchedFields(fields []string) []string
}

// WholeRunChangingValuesFor returns db's WholeRunChangingValuesReader facet
// when implemented, or nil otherwise.
func WholeRunChangingValuesFor(db MockMemDb) WholeRunChangingValuesReader {
	if db == nil {
		return nil
	}
	r, _ := db.(WholeRunChangingValuesReader)
	return r
}
