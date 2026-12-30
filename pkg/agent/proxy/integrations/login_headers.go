package integrations

import "go.keploy.io/server/v3/pkg/models"

// HeaderPreferencePairStore is implemented by MockManager, heldScope, and
// scopedMockDb to expose a set-scoped models.HeaderPreferencePairs table
// shared across HTTP/1.1, HTTP/2, and gRPC.
type HeaderPreferencePairStore interface {
	HeaderPreferencePairs() *models.HeaderPreferencePairs
}

// HeaderPreferencePairsFor returns db's set-scoped models.HeaderPreferencePairs,
// or nil if db does not implement HeaderPreferencePairStore or returned nil
// (e.g. a moved heldScope or dry-match wrapper).
func HeaderPreferencePairsFor(db MockMemDb) *models.HeaderPreferencePairs {
	if s, ok := db.(HeaderPreferencePairStore); ok {
		return s.HeaderPreferencePairs()
	}
	return nil
}

// HasHeaderPreferencePairStore reports whether db implements
// HeaderPreferencePairStore. Callers distinguish
// (HasHeaderPreferencePairStore==true, HeaderPreferencePairsFor==nil) as
// fail-closed / dry-match from an unimplemented stub store.
func HasHeaderPreferencePairStore(db MockMemDb) bool {
	_, ok := db.(HeaderPreferencePairStore)
	return ok
}
