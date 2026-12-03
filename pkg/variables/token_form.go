package variables

import "fmt"

// TokenFormWhy reports why b, a binding carrying an auto-learned prefixed
// random token shape (Binding.TokenForm), may not be bound at replay, or ""
// when b keeps its shape (or carries no TokenForm). A malformed TokenForm
// fails closed, and any value that alters the prefix, length, or tail alphabet
// (or repeats the recorded value verbatim) is refused.
//
// The returned text quotes b.Value verbatim, so callers must never surface it
// directly in user-facing or replay reports; check TokenFormWhy(b) != "" and
// format a redacted refusal message instead (as HTTP's tokenFormBindingProblem
// does via said{}).
func TokenFormWhy(b Binding) string {
	if b.TokenForm == nil {
		return ""
	}
	where := "variable " + b.Name + " at " + b.Place + " of " + b.Mock
	if err := b.TokenForm.Check(); err != nil {
		return fmt.Sprintf("token value of another shape: %s has an invalid token form (%v), so keploy cannot check the value this call sends there", where, err)
	}
	if !b.TokenForm.Keeps(b.Value) {
		return fmt.Sprintf("token value of another shape: %s sends %q there, which does not keep its learned form: %s", where, b.Value, b.TokenForm.Where())
	}
	if b.Recorded != "" && b.Value == b.Recorded {
		return fmt.Sprintf("token value reused: %s sends the recorded token %q verbatim instead of a fresh value", where, b.Value)
	}
	return ""
}
