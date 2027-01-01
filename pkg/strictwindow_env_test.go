package pkg

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The KEPLOY_STRICT_MOCK_WINDOW parsers are the seam where process
// env meets the strict-window decision (nowhere else reads the
// variable). They are case- and whitespace-insensitive, and
// unrecognized values enable/disable nothing.
func TestParseStrictWindowEnvOverride(t *testing.T) {
	for _, tc := range []struct {
		v    string
		want bool
	}{
		{"1", true}, {"true", true}, {"TRUE", true}, {" yes ", true}, {"on", true}, {"On", true},
		{"0", false}, {"false", false}, {"no", false}, {"off", false}, {"", false}, {"garbage", false}, {"2", false},
	} {
		assert.Equalf(t, tc.want, parseStrictWindowEnvOverride(tc.v), "parseStrictWindowEnvOverride(%q)", tc.v)
	}
}

func TestParseStrictWindowExplicitOff(t *testing.T) {
	for _, tc := range []struct {
		v    string
		want bool
	}{
		{"0", true}, {"false", true}, {"FALSE", true}, {" no ", true}, {"off", true},
		{"1", false}, {"true", false}, {"", false}, {"garbage", false}, {"yes", false},
	} {
		assert.Equalf(t, tc.want, parseStrictWindowExplicitOff(tc.v), "parseStrictWindowExplicitOff(%q)", tc.v)
	}
}

// The resolved precedence IsStrictMockWindow applies on top of the
// per-call (config-resolved) decision: an explicit env disable
// beats everything — including an enabling env value, which
// cannot co-occur from one variable but is pinned here because
// the fold order is the contract — and an env enable ORs in.
func TestIsStrictMockWindowPrecedence(t *testing.T) {
	prevOverride, prevExplicitOff := strictWindowEnvOverride, strictWindowEnvExplicitOff
	t.Cleanup(func() {
		strictWindowEnvOverride, strictWindowEnvExplicitOff = prevOverride, prevExplicitOff
	})

	for _, tc := range []struct {
		name        string
		override    bool
		explicitOff bool
		perCall     bool
		want        bool
	}{
		{"explicit off beats per-call true", false, true, true, false},
		{"explicit off beats env enable", true, true, true, false},
		{"explicit off beats per-call false", false, true, false, false},
		{"env enable turns per-call false on", true, false, false, true},
		{"per-call true stands alone", false, false, true, true},
		{"nothing enables", false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			strictWindowEnvOverride, strictWindowEnvExplicitOff = tc.override, tc.explicitOff
			assert.Equal(t, tc.want, IsStrictMockWindow(tc.perCall))
		})
	}
}
