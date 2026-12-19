package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The committed schema is generated, never hand-edited: if the
// Config struct changes, this test fails until keploy.schema.json
// is regenerated (go run the generator in schema.go's doc —
// `keploy config schema > config/keploy.schema.json`).
func TestCommittedSchemaMatchesGenerator(t *testing.T) {
	want, err := GenerateSchema()
	require.NoError(t, err)
	got, err := os.ReadFile("keploy.schema.json")
	require.NoError(t, err, "committed schema missing — regenerate it (see schema.go)")
	assert.Equal(t, string(want), string(got), "config/keploy.schema.json drifted from the Config struct; regenerate it")
}

func TestGenerateSchemaDeterministicAndStrict(t *testing.T) {
	a, err := GenerateSchema()
	require.NoError(t, err)
	b, err := GenerateSchema()
	require.NoError(t, err)
	assert.Equal(t, string(a), string(b), "generation must be byte-stable")

	var doc map[string]any
	require.NoError(t, json.Unmarshal(a, &doc))
	assert.Equal(t, false, doc["additionalProperties"], "root must forbid unknown keys")
	props := doc["properties"].(map[string]any)
	assert.Equal(t, map[string]any{"type": "string"}, props["appName"])

	defs := doc["$defs"].(map[string]any)
	testDef := defs["Test"].(map[string]any)
	assert.Equal(t, false, testDef["additionalProperties"], "nested objects must forbid unknown keys too")
	testProps := testDef["properties"].(map[string]any)
	assert.Equal(t, map[string]any{"type": "integer"}, testProps["delay"])
	// Durations accept the string form keploy.yml writes.
	assert.Contains(t, testProps, "healthPollTimeout")
}

func TestValidateConfigFile(t *testing.T) {
	write := func(t *testing.T, body string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "keploy.yml")
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		return p
	}

	t.Run("valid minimal file passes", func(t *testing.T) {
		p := write(t, "appName: demo\ntest:\n  delay: 5\n")
		assert.NoError(t, ValidateConfigFile(p))
	})

	t.Run("unknown key is named", func(t *testing.T) {
		p := write(t, "appName: demo\nbogusKey: 1\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bogusKey")
	})

	t.Run("wrong type names the path", func(t *testing.T) {
		p := write(t, "test:\n  delay: soon\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.True(t, strings.Contains(err.Error(), "/test/delay") || strings.Contains(err.Error(), "delay"),
			"error should name the field: %v", err)
	})

	t.Run("missing file errors", func(t *testing.T) {
		assert.Error(t, ValidateConfigFile(filepath.Join(t.TempDir(), "keploy.yml")))
	})

	t.Run("malformed yaml errors", func(t *testing.T) {
		p := write(t, ":\n\t- [")
		assert.Error(t, ValidateConfigFile(p))
	})
}
