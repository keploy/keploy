package variables

import (
	"fmt"

	"go.keploy.io/server/v3/pkg/models"
)

// isMintedBinding reports whether b carries a minted-freshness check, either
// from a keploy.yml rule (Binding.Minted) or an auto-learned whole-id format
// (Binding.Format).
func isMintedBinding(b Binding) bool {
	return b.Minted != nil || b.Format != ""
}

// isUUIDv4Format reports whether format is one of the auto-learned RFC 4122 v4
// UUID formats (dashed text or 16-byte standard base64).
func isUUIDv4Format(format string) bool {
	return format == models.VariableFormatUUID4 || format == models.VariableFormatUUID4Base64
}

// canonicalFreshKey returns the canonical 16-byte identity key (lowercase
// 8-4-4-4-12 form) when val is a dashed or base64 RFC 4122 v4 UUID, and val
// unchanged otherwise. Comparing keys matches UUIDs across case and
// text/base64 spellings.
func canonicalFreshKey(val string) string {
	if c, ok := models.CanonicalUUIDv4(val); ok {
		return c
	}
	return val
}

// sameMintedValue reports whether a and b represent the same value for
// freshness checks, comparing RFC 4122 v4 UUIDs canonically across case and
// dashed/base64 encodings.
func sameMintedValue(a, b string) bool {
	if a == b {
		return true
	}
	ca, okA := models.CanonicalUUIDv4(a)
	if !okA {
		return false
	}
	cb, okB := models.CanonicalUUIDv4(b)
	return okB && ca == cb
}

// MintedWhy is why b, the binding a call makes of a minted variable
// (Binding.Minted: an id keploy.yml's rule declares the application makes
// anew at that call; or Binding.Format: an auto-learned whole-id format such
// as VariableFormatUUID4 or VariableFormatUUID4Base64), may not be bound: ""
// where it may, or where b is no minted variable's. The value must not be its
// recorded one (an id the application did not make anew), must keep its rule's
// form or learned format there (models.MintedForm.Keeps, models.IsUUIDv4, or
// models.IsUUIDv4Base64; a form or format keploy cannot check fails closed),
// and must not be the value of any of earlier that is a minted variable's
// binding, a test given, or an id served earlier in the replay: an id made
// anew is never one the run had already. Each text leads with what the
// replay's miss says: "minted value reused" or "minted value of another shape".
func MintedWhy(b Binding, earlier ...Binding) string {
	if !isMintedBinding(b) {
		return ""
	}
	if b.Minted != nil {
		rule := "keploy.yml's rule " + b.Minted.Rule + " declares variable " + b.Name + " made anew at " + b.Place + " of " + b.Mock
		if sameMintedValue(b.Value, b.Recorded) {
			return fmt.Sprintf("minted value reused: %s, and this call sends the value it was recorded with there, %q", rule, b.Value)
		}
		for _, e := range earlier {
			if (isMintedBinding(e) || e.Given) && sameMintedValue(e.Value, b.Value) {
				return fmt.Sprintf("minted value reused: %s, and this call sends %q there, the value variable %s was bound to earlier in this run, at %s of %s", rule, b.Value, e.Name, e.Place, e.Mock)
			}
		}
		f := b.Minted.MintedForm
		if err := f.Check(); err != nil {
			return fmt.Sprintf("minted value of another shape: %s, in %v, so keploy cannot check the value this call sends there", rule, err)
		}
		if !f.Keeps(b.Value) {
			return fmt.Sprintf("minted value of another shape: %s, and this call sends %q there, which does not keep the rule's form: %s", rule, b.Value, f.Where())
		}
		return ""
	}
	where := "variable " + b.Name + " bound as a fresh " + b.Format + " at " + b.Place + " of " + b.Mock
	if sameMintedValue(b.Value, b.Recorded) {
		return fmt.Sprintf("minted value reused: %s, and this call sends the value it was recorded with there, %q", where, b.Value)
	}
	for _, e := range earlier {
		if !sameMintedValue(e.Value, b.Value) {
			continue
		}
		if e.Place == "served answer" {
			return fmt.Sprintf("minted value reused: %s, and this call sends %q there, an id the replay served earlier in %s", where, b.Value, e.Mock)
		}
		if isMintedBinding(e) || e.Given {
			return fmt.Sprintf("minted value reused: %s, and this call sends %q there, the value variable %s was bound to earlier in this run, at %s of %s", where, b.Value, e.Name, e.Place, e.Mock)
		}
	}
	switch b.Format {
	case models.VariableFormatUUID4:
		if !models.IsUUIDv4(b.Value) {
			return fmt.Sprintf("minted value of another shape: %s, and this call sends %q there, which is not an RFC 4122 v4 UUID", where, b.Value)
		}
	case models.VariableFormatUUID4Base64:
		if !models.IsUUIDv4Base64(b.Value) {
			return fmt.Sprintf("minted value of another shape: %s, and this call sends %q there, which is not a 16-byte base64 RFC 4122 v4 UUID", where, b.Value)
		}
	default:
		return fmt.Sprintf("minted value of another shape: %s, whose format %q keploy cannot check", where, b.Format)
	}
	return ""
}
