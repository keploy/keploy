package integrations

// DynamicScopeKeyReader is an optional MockMemDb capability returning a stable,
// comparable scope identifier for the caller's open test or worker process
// (for example a worker's active scope key in keploy mock replay or a live
// process-start scope key when starts.Default is active). It returns "" when
// no per-worker or per-process scope is active (e.g. single-test keploy test
// serving or an unscoped bare store).
//
// Unlike pointer identity on transient call/connection wrappers (such as
// HoldToRound or per-connection scoped views), DynamicScopeKey stays identical
// across calls within the same open test/worker and changes when a different
// worker runs or the same test reruns.
type DynamicScopeKeyReader interface {
	DynamicScopeKey() string
}

// DynamicScopeKeyOf returns db's stable scope key when implemented, else "".
func DynamicScopeKeyOf(db MockMemDb) string {
	if r, ok := db.(DynamicScopeKeyReader); ok {
		return r.DynamicScopeKey()
	}
	return ""
}
