package pkg

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestParseStrictWindowEnv pins the KEPLOY_STRICT_MOCK_WINDOW value
// language: enabling values force strict on, disabling values force
// it off (the escape hatch), and anything else — including unset —
// follows the per-call/config decision.
func TestParseStrictWindowEnv(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      string
		wantOn  bool
		wantOff bool
	}{
		{name: "one", in: "1", wantOn: true},
		{name: "true", in: "true", wantOn: true},
		{name: "TRUE upper", in: "TRUE", wantOn: true},
		{name: "yes padded", in: "  yes  ", wantOn: true},
		{name: "on", in: "on", wantOn: true},

		{name: "zero", in: "0", wantOff: true},
		{name: "false", in: "false", wantOff: true},
		{name: "no", in: "no", wantOff: true},
		{name: "OFF upper", in: "OFF", wantOff: true},

		{name: "unset empty", in: ""},
		{name: "garbage follows per-call", in: "truthy"},
		{name: "two follows per-call", in: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			on, off := parseStrictWindowEnv(tc.in)
			assert.Equal(t, tc.wantOn, on, "forceOn for %q", tc.in)
			assert.Equal(t, tc.wantOff, off, "explicitOff for %q", tc.in)
			assert.False(t, on && off, "a value cannot force both ways")
		})
	}
}

// TestStrictWindowEnabledPrecedence pins the resolution order:
// explicit env disable > (per-call OR env force-on). The env-derived
// package vars are set directly (same-package test) and restored.
func TestStrictWindowEnabledPrecedence(t *testing.T) {
	restoreOn, restoreOff := strictWindowEnvOverride, strictWindowEnvExplicitOff
	t.Cleanup(func() {
		strictWindowEnvOverride, strictWindowEnvExplicitOff = restoreOn, restoreOff
	})

	for _, tc := range []struct {
		name    string
		envOn   bool
		envOff  bool
		perCall bool
		want    bool
	}{
		{name: "explicit env off beats per-call on", envOff: true, perCall: true, want: false},
		{name: "explicit env off with per-call off", envOff: true, perCall: false, want: false},
		{name: "env force-on beats per-call off", envOn: true, perCall: false, want: true},
		{name: "per-call on stands without env", perCall: true, want: true},
		{name: "both off stays off", perCall: false, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			strictWindowEnvOverride = tc.envOn
			strictWindowEnvExplicitOff = tc.envOff
			assert.Equal(t, tc.want, strictWindowEnabled(tc.perCall))
			assert.Equal(t, tc.want, IsStrictMockWindow(tc.perCall))
		})
	}
}
