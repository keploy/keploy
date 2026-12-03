package http

import (
	"fmt"

	"go.keploy.io/server/v3/pkg/variables"
)

// tokenFormProblem returns a refusal problem when d carries an auto-learned
// prefixed token shape (varDecl.tokenForm) that value fails to satisfy at bind
// time, or nil when d carries no token form or value satisfies it.
func tokenFormProblem(mock string, d varDecl, value string) *varProblem {
	if d.tokenForm == nil || d.bind == nil {
		return nil
	}
	b := variables.Binding{
		Name:      d.name,
		Value:     value,
		Recorded:  d.recorded,
		Mock:      mock,
		Place:     d.bind.raw,
		TokenForm: d.tokenForm,
	}
	return tokenFormBindingProblem(mock, b, d.bind.place)
}

// tokenFormBindingProblem formats a redaction-safe refusal problem for a
// binding rejected by variables.TokenFormWhy, passing the live value only via
// said{b.Value, place} so diffAt redacts secret headers and body fields.
func tokenFormBindingProblem(mock string, b variables.Binding, place variables.Place) *varProblem {
	if b.TokenForm == nil || variables.TokenFormWhy(b) == "" {
		return nil
	}
	f := b.TokenForm
	p := &varProblem{
		mock:     mock,
		name:     b.Name,
		place:    b.Place,
		expected: f.Where(),
		actual:   b.Value,
		next:     fmt.Sprintf("variable %s at %s did not keep its learned token form: fix the application, or re-record the test if the token format changed", b.Name, b.Place),
	}
	if err := f.Check(); err != nil {
		p.expected = "a valid token form"
		return p.say("token value of another shape: variable %s at %s of %s has an invalid token form (%v), so keploy cannot check the value this call sends there", b.Name, b.Place, mock, err)
	}
	if !f.Keeps(b.Value) {
		return p.say("token value of another shape: variable %s at %s of %s sends %q there, which does not keep its learned form: %s", b.Name, b.Place, mock, said{b.Value, place}, f.Where())
	}
	return p.say("token value reused: variable %s at %s of %s sends the recorded token %q verbatim instead of a fresh value", b.Name, b.Place, mock, said{b.Value, place})
}
