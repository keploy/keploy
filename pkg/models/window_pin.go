package models

// RegisterWindowPin declares that mocks of kind accepted by match must stay
// permanently resident when Pass-2 unfiltered mock windowing is active (never
// evicted off-heap). Call from an init function; several registrations for one
// kind are OR-ed. A nil match panics. The returned function unregisters the
// predicate (used by tests).
func RegisterWindowPin(kind Kind, match func(*Mock) bool) (unregister func()) {
	if match == nil {
		panic("models.RegisterWindowPin(" + string(kind) + "): a nil match")
	}
	return windowPinHooks.add(kind, match)
}

var windowPinHooks mockPredicates

// IsWindowPinned reports whether any RegisterWindowPin predicate accepts m.
func IsWindowPinned(m *Mock) bool {
	if m == nil {
		return false
	}
	return windowPinHooks.match(m)
}
