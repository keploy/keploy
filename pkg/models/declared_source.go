package models

import (
	"cmp"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The kinds of DeclaredSource.Kind this keploy knows.
const (
	// DeclaredSourceClock: the application reads the field's value from
	// its clock for the call, within DeclaredSource.Clock of the call's
	// span (keploy.yml's kind: clock).
	DeclaredSourceClock = "clock"
	// DeclaredSourceMinted: the application makes the field's whole value
	// anew at the call (keploy.yml's kind: minted).
	DeclaredSourceMinted = "minted"
)

// DeclaredSource is the source a rule the user declared in keploy.yml gives
// one field of a recording's request (MockEntry.Sources): keploy mock record
// marks each recording a source rule matched before its full round, and the
// learn step decides the field by it where learning alone could not tell
// which source the value has (learn.Source). Rule is the rule as
// "<id>@<first 8 hex of its digest>", Kind one of DeclaredSourceClock and
// DeclaredSourceMinted, Field the place it names (keploy's place grammar:
// body.<path>, url.path[n], url.query.<name>, header.<name>), and Clock, on
// a clock source only, the range the read lies in around the call's span
// and the cut it is read at. Minted, on a minted source only, is the form of
// every value the set's recordings hold at the rule's places (MintedForm),
// which round F's value and a replay's must keep.
type DeclaredSource struct {
	Rule   string       `json:"rule" yaml:"rule" bson:"rule"`
	Kind   string       `json:"kind" yaml:"kind" bson:"kind"`
	Field  string       `json:"field" yaml:"field" bson:"field"`
	Clock  *ClockOffset `json:"clock,omitempty" yaml:"clock,omitempty" bson:"clock,omitempty"`
	Minted *MintedForm  `json:"minted,omitempty" yaml:"minted,omitempty" bson:"minted,omitempty"`
}

// Check is why s is no source this keploy can decide a field by, nil when
// it is one: a rule and a field named, a kind this keploy knows, a clock
// range with a cut on a clock source, no wider than two cuts and a second
// (keploy.yml's own bound), and no form; a form keploy can check a value by
// (MintedForm.Check) and no range on a minted one. A source a
// newer keploy wrote of a kind this one does not know is refused, never
// read as no source: the recording was judged with it.
func (s DeclaredSource) Check() error {
	switch {
	case s.Rule == "":
		return errors.New("a declared source names no rule")
	case s.Field == "":
		return fmt.Errorf("rule %s's declared source names no field", s.Rule)
	}
	switch s.Kind {
	case DeclaredSourceClock:
		if strings.Contains(s.Field, "|") {
			if _, _, ok := ParseDeclaredJWTClaimField(s.Field); !ok {
				return fmt.Errorf("rule %s declares %s with an invalid JWT claim path", s.Rule, s.Field)
			}
		}
		var c ClockOffset // none: no cut
		if s.Clock != nil {
			c = *s.Clock
		}
		if c.Res <= 0 || c.Min > c.Max {
			return fmt.Errorf("rule %s declares %s a read of the clock with no range and cut to read it at", s.Rule, s.Field)
		}
		if c.Max-c.Min > 2*c.Res+time.Second {
			return fmt.Errorf("rule %s declares %s a read of the clock over a range wider than two cuts and a second", s.Rule, s.Field)
		}
		if s.Minted != nil {
			return fmt.Errorf("rule %s declares %s a read of the clock with a minted form", s.Rule, s.Field)
		}
	case DeclaredSourceMinted:
		if strings.Contains(s.Field, "|") {
			return fmt.Errorf("rule %s declares %s minted on a part of a value", s.Rule, s.Field)
		}
		if s.Clock != nil {
			return fmt.Errorf("rule %s declares %s minted with a clock range", s.Rule, s.Field)
		}
		// No form is the empty one, which leaves no byte after its prefix.
		if err := cmp.Or(s.Minted, &MintedForm{}).Check(); err != nil {
			return fmt.Errorf("rule %s declares %s minted: %w", s.Rule, s.Field, err)
		}
	default:
		return fmt.Errorf("rule %s declares %s of a kind this keploy does not know (%q)", s.Rule, s.Field, s.Kind)
	}
	return nil
}

// CheckSources is why sources, one recording's (MockEntry.Sources), are no
// sources this keploy can decide fields by, nil when they are: each one is
// (DeclaredSource.Check), and no two name one field, which would leave the
// field's source to their order.
func CheckSources(sources []DeclaredSource) error {
	fields := make(map[string]string, len(sources))
	claimParents := make(map[string]string)
	for _, s := range sources {
		if err := s.Check(); err != nil {
			return err
		}
		if other, ok := fields[s.Field]; ok {
			return fmt.Errorf("rules %s and %s both declare the source of %s", other, s.Rule, s.Field)
		}
		if parent, _, isJWT := splitDeclaredJWTClaim(s.Field); isJWT {
			if other, ok := fields[parent]; ok {
				return fmt.Errorf("rules %s and %s declare both %s and a JWT claim inside it (%s)", other, s.Rule, parent, s.Field)
			}
			if _, ok := claimParents[parent]; !ok {
				claimParents[parent] = s.Rule
			}
		} else if other, ok := claimParents[s.Field]; ok {
			return fmt.Errorf("rules %s and %s declare both %s and a JWT claim inside it", s.Rule, other, s.Field)
		}
		fields[s.Field] = s.Rule
	}
	return nil
}

// ParseDeclaredJWTClaimField splits a declared clock target naming a single
// top-level JWT claim inside a body leaf ("body.<leaf>|jwt.<claim>"). ok is
// true only when field has a single "|jwt.<claim>" suffix, a non-empty
// "body.<...>" parent holding no '|' or '#', and a non-empty claim holding
// no '|', '#' or '\'.
func ParseDeclaredJWTClaimField(field string) (parent, claim string, ok bool) {
	parent, claim, isJWT := splitDeclaredJWTClaim(field)
	if !isJWT || !strings.HasPrefix(parent, "body.") || len(parent) <= len("body.") || claim == "" || strings.ContainsAny(parent, "|#") || strings.ContainsAny(claim, "|#\\") {
		return "", "", false
	}
	return parent, claim, true
}

func splitDeclaredJWTClaim(field string) (parent, claim string, isJWT bool) {
	i := strings.Index(field, "|jwt.")
	if i < 0 {
		return "", "", false
	}
	return field[:i], field[i+len("|jwt."):], true
}
