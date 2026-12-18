package cli

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDoctorJSONOutput runs the real command tree with the global
// --json flag: stdout must be one parseable JSON document whose
// checks include the os probe. (Exit status is host-dependent: a
// non-root Linux host fails the required privileges check.)
func TestDoctorJSONOutput(t *testing.T) {
	root := newRealRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"--json", "doctor"})
	err := root.Execute()
	if err != nil {
		require.Contains(t, err.Error(), "required check")
	}

	var result struct {
		Checks []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
			Detail string `json:"detail"`
		} `json:"checks"`
		Summary map[string]int `json:"summary"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &result), "stdout must be pure JSON:\n%s", out.String())
	require.NotEmpty(t, result.Checks)
	assert.Equal(t, "os", result.Checks[0].Name)
	assert.Contains(t, result.Summary, "pass")
}

// TestDoctorHumanOutput runs without --json: one line per check plus
// the summary line, exit status host-dependent as above.
func TestDoctorHumanOutput(t *testing.T) {
	root := newRealRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"doctor"})
	err := root.Execute()
	if err != nil {
		require.Contains(t, err.Error(), "required check")
	}
	assert.Contains(t, out.String(), "os:")
	assert.Contains(t, out.String(), "summary:")
}
