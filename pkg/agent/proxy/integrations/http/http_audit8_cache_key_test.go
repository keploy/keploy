package http

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

type audit8BaseWithRev struct {
	*mockMemDb
	rev uint64
}

func (b *audit8BaseWithRev) OutsidePoolRevision(models.Kind) uint64 { return b.rev }

type audit8HeldScopeWrapper struct {
	integrations.MockMemDb
	base integrations.MockMemDb
}

func (w *audit8HeldScopeWrapper) BaseMockDb() integrations.MockMemDb {
	return w.base
}

func (w *audit8HeldScopeWrapper) OutsidePoolRevision(k models.Kind) uint64 {
	rev, _ := integrations.OutsidePoolRevision(w.base, k)
	return rev
}

type audit9ScopedConnWrapper struct {
	integrations.MockMemDb
	base integrations.MockMemDb
	rev  uint64
}

func (w *audit9ScopedConnWrapper) BaseMockDb() integrations.MockMemDb    { return w.base }
func (w *audit9ScopedConnWrapper) RootMockMemDb() integrations.MockMemDb { return w.base }
func (w *audit9ScopedConnWrapper) OutsidePoolRevision(models.Kind) uint64 {
	return w.rev
}

// TestHTTP_Audit8_CacheKeyBaseUnwrapsTwoHeldScopesToOneBase verifies that two
// distinct per-call BaseMockDb() wrappers (like *heldScope) over the same base
// store resolve to the exact same cache key in both cacheKeyBase and
// unwrapHTTPRootMockDb, while per-connection views with their own
// OutsidePoolRevision (like *scopedMockDb) stop at themselves and never share
// cache slots across connections.
func TestHTTP_Audit8_CacheKeyBaseUnwrapsTwoHeldScopesToOneBase(t *testing.T) {
	base := &audit8BaseWithRev{mockMemDb: &mockMemDb{}, rev: 100}
	w1 := &audit8HeldScopeWrapper{MockMemDb: base, base: base}
	w2 := &audit8HeldScopeWrapper{MockMemDb: base, base: base}

	k1, ok1 := cacheKeyBase(w1)
	k2, ok2 := cacheKeyBase(w2)
	if !ok1 || !ok2 {
		t.Fatalf("cacheKeyBase returned ok1=%v ok2=%v (want both true)", ok1, ok2)
	}
	if k1 != base || k2 != base || k1 != k2 {
		t.Fatalf("cacheKeyBase failed to unwrap heldScope wrappers: k1=%p k2=%p base=%p", k1, k2, base)
	}

	r1 := unwrapHTTPRootMockDb(w1)
	r2 := unwrapHTTPRootMockDb(w2)
	if r1 != base || r2 != base || r1 != r2 {
		t.Fatalf("unwrapHTTPRootMockDb failed to unwrap heldScope wrappers: r1=%p r2=%p base=%p", r1, r2, base)
	}

	// Audit 9: two per-connection scoped views carrying distinct
	// OutsidePoolRevision values on the same base MUST keep distinct cache keys
	// in cacheKeyBase (and outsidePauseClaimsFor), stopping before base.
	s1 := &audit9ScopedConnWrapper{MockMemDb: base, base: base, rev: 1<<62 + 1}
	s2 := &audit9ScopedConnWrapper{MockMemDb: base, base: base, rev: 1<<62 + 2}
	sk1, sok1 := cacheKeyBase(s1)
	sk2, sok2 := cacheKeyBase(s2)
	if !sok1 || !sok2 {
		t.Fatalf("cacheKeyBase returned sok1=%v sok2=%v (want both true)", sok1, sok2)
	}
	if sk1 != s1 || sk2 != s2 || sk1 == sk2 {
		t.Fatalf("Audit 9: cacheKeyBase must stop at scopedMockDb (distinct OutsidePoolRevision): sk1=%p s1=%p sk2=%p s2=%p base=%p",
			sk1, s1, sk2, s2, base)
	}
}
