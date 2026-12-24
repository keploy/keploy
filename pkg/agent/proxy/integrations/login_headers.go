package integrations

import "go.keploy.io/server/v3/pkg/models"

// LoginHeaderPairStore is implemented by MockManager, heldScope, and
// scopedMockDb to expose a set-scoped models.LoginHeaderPairs table shared
// across HTTP/1.1, HTTP/2, and gRPC.
type LoginHeaderPairStore interface {
	LoginHeaderPairs() *models.LoginHeaderPairs
}

// LoginHeaderPairsFor returns db's set-scoped models.LoginHeaderPairs, or nil
// if db does not implement LoginHeaderPairStore or returned nil (e.g. a moved
// heldScope or dry-match wrapper).
func LoginHeaderPairsFor(db MockMemDb) *models.LoginHeaderPairs {
	if s, ok := db.(LoginHeaderPairStore); ok {
		return s.LoginHeaderPairs()
	}
	return nil
}

// HasLoginHeaderPairStore reports whether db implements LoginHeaderPairStore.
// Callers distinguish (HasLoginHeaderPairStore==true, LoginHeaderPairsFor==nil)
// as fail-closed / dry-match from an unimplemented stub store.
func HasLoginHeaderPairStore(db MockMemDb) bool {
	_, ok := db.(LoginHeaderPairStore)
	return ok
}
