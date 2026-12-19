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
// is regenerated from a binary built out of THIS checkout (the
// keploy on PATH may predate the struct change, and a shell
// redirect truncates the tracked file before the command runs):
//
//	tmp=$(mktemp -d) && go build -tags=viper_bind_struct -o $tmp/keploy . && \
//	  $tmp/keploy config schema > $tmp/schema.json && \
//	  mv $tmp/schema.json config/keploy.schema.json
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
	// appName alone is nullable (YAML null reads as no name at runtime).
	assert.Equal(t, map[string]any{"anyOf": []any{
		map[string]any{"type": "string"},
		map[string]any{"type": "null"},
	}}, props["appName"])

	defs := doc["$defs"].(map[string]any)
	testDef := defs["Test"].(map[string]any)
	assert.Equal(t, false, testDef["additionalProperties"], "nested objects must forbid unknown keys too")
	testProps := testDef["properties"].(map[string]any)
	delaySchema := testProps["delay"].(map[string]any)
	assert.Equal(t, "integer", delaySchema["type"])
	assert.Contains(t, delaySchema, "minimum", "integer fields carry exact destination bounds")
	assert.Contains(t, delaySchema, "maximum", "integer fields carry exact destination bounds")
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
		assert.Contains(t, strings.ToLower(err.Error()), "boguskey")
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

	// Numeric YAML keys decode as map[any]any; validation must
	// normalize them to strings instead of rejecting the file,
	// and the port map's value schema (integer) must apply.
	t.Run("numeric-keyed port map passes", func(t *testing.T) {
		p := write(t, "test:\n  replaceWith:\n    global:\n      port:\n        8080: 8081\n")
		assert.NoError(t, ValidateConfigFile(p))
	})

	t.Run("non-numeric port key fails", func(t *testing.T) {
		p := write(t, "test:\n  replaceWith:\n    global:\n      port:\n        abc: 8081\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "port")
	})

	t.Run("numeric-keyed port map wrong value type fails", func(t *testing.T) {
		p := write(t, "test:\n  replaceWith:\n    global:\n      port:\n        8080: soon\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "port")
	})

	t.Run("stringified key collision errors", func(t *testing.T) {
		// int 8080 and string "8080" are distinct YAML keys but one
		// JSON object key: yaml.v3 rejects the duplicate at parse;
		// had it not, normalizeYAMLKeys' collision guard would.
		// Either way the file errors — never a silent overwrite.
		p := write(t, "test:\n  replaceWith:\n    global:\n      port:\n        8080: 8081\n        \"8080\": 8082\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.True(t,
			strings.Contains(err.Error(), "collide") || strings.Contains(err.Error(), "already defined") ||
				strings.Contains(err.Error(), "duplicate"),
			"want a duplicate/collision error, got: %v", err)
	})

	// The read is bounded like the loader's: the SAME valid document
	// padded past the limit must fail AT THE READ STEP with the
	// size refusal (an all-comments fixture would fail schema
	// validation anyway and prove nothing about the bound; the
	// unpadded control discriminates parser errors from the limit).
	t.Run("oversize file refused", func(t *testing.T) {
		valid := "appName: demo\n"
		require.NoError(t, ValidateConfigFile(write(t, valid)), "unpadded control must pass")
		padded := valid + strings.Repeat("# padding comment padding comment\n", (1<<20)/33+1)
		err := ValidateConfigFile(write(t, padded))
		require.Error(t, err, "same document over the byte limit must be refused at read")
		assert.Contains(t, strings.ToLower(err.Error()), "larger than", "failure must be the safeyaml size refusal, got: %v", err)
	})

	// A recursive YAML alias must error promptly, not hang or
	// overflow the stack in any walk.
	t.Run("recursive alias errors instead of hanging", func(t *testing.T) {
		p := write(t, "appName: demo\ntest:\n  replaceWith: &rw\n    global: *rw\n")
		assert.Error(t, ValidateConfigFile(p))
	})

	// A float spelling that rounds to a different integer must not
	// pass an integer destination (65535.000000000001 -> 65535).
	t.Run("fractional spelling rounding into range fails", func(t *testing.T) {
		p := write(t, "incomingProxyPort: 65535.000000000001\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "incomingProxyPort")
	})

	t.Run("exact float spelling for integer destination passes", func(t *testing.T) {
		p := write(t, "incomingProxyPort: 65535.0\n")
		assert.NoError(t, ValidateConfigFile(p))
	})

	t.Run("fractional duration rounds into range fails", func(t *testing.T) {
		p := write(t, "test:\n  healthPollTimeout: 9007199254740993.0\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "healthPollTimeout")
	})

	// Dotted keys inside sequences are leaf map keys viper does not
	// split (filters is one leaf), so they validate.
	t.Run("dotted key inside sequence passes", func(t *testing.T) {
		p := write(t, "record:\n  filters:\n    - filterPolicy: ignore\n      headers:\n        X.Trace: abc\n")
		assert.NoError(t, ValidateConfigFile(p))
	})

	// test.globalNoise user keys keep dots and case (the loader's
	// verbatim subtree), including dotted field paths.
	t.Run("globalNoise dotted keys pass", func(t *testing.T) {
		p := write(t, "test:\n  globalNoise:\n    global:\n      body:\n        data.id:\n          - x\n        Data.Name:\n          - y\n")
		assert.NoError(t, ValidateConfigFile(p))
	})

	// Struct field spellings resolve within their own struct:
	// Record's opportunisticTlsIntercept vs Agent's
	// opportunisticTLSIntercept are different fields.
	t.Run("per-struct field spellings resolve", func(t *testing.T) {
		p := write(t, "agent:\n  opportunisticTLSIntercept: true\nrecord:\n  opportunisticTlsIntercept: true\n")
		assert.NoError(t, ValidateConfigFile(p))
	})

	t.Run("invalid duration string fails", func(t *testing.T) {
		p := write(t, "test:\n  healthPollTimeout: soon\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "healthPollTimeout")
	})

	t.Run("valid duration string passes", func(t *testing.T) {
		p := write(t, "test:\n  healthPollTimeout: 3m\n")
		assert.NoError(t, ValidateConfigFile(p))
	})

	t.Run("integer beyond destination width fails", func(t *testing.T) {
		p := write(t, "incomingProxyPort: 65536\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, strings.ToLower(err.Error()), "incomingproxyport")
	})

	t.Run("second YAML document fails", func(t *testing.T) {
		p := write(t, "appName: demo\n---\nbogusKey: 1\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "multiple")
	})

	t.Run("same key spelled twice fails", func(t *testing.T) {
		p := write(t, "test:\n  replaceWith:\n    global:\n      port:\n        8080: 8081\n        0x1f90: 8082\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate")
	})

	t.Run("non-finite number fails", func(t *testing.T) {
		p := write(t, "mock:\n  minCoverage: .nan\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "non-finite")
	})

	// time.ParseDuration accepts a leading + and a bare fraction;
	// the schema pattern and the runtime walk must too.
	t.Run("signed and fractional durations pass", func(t *testing.T) {
		for _, v := range []string{"+3m", ".5s", "1.s"} {
			p := write(t, "test:\n  healthPollTimeout: "+v+"\n")
			assert.NoError(t, ValidateConfigFile(p), "duration %q", v)
		}
	})

	// An integer duration past int64 wraps negative in the runtime
	// conversion; validate must reject it, not wave it through.
	t.Run("overflowing integer duration fails", func(t *testing.T) {
		p := write(t, "test:\n  healthPollTimeout: 9223372036854775808\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "healthPollTimeout")
	})

	// appName: (YAML null) is a supported no-name spelling at
	// runtime; only appName gets the null allowance.
	t.Run("null appName passes", func(t *testing.T) {
		p := write(t, "appName:\ntest:\n  delay: 5\n")
		assert.NoError(t, ValidateConfigFile(p))
	})

	// Quoted keys parse base-0 at runtime: "080" is invalid octal
	// there, and "010" + "8" are the same key after conversion.
	t.Run("octal-invalid quoted port key fails", func(t *testing.T) {
		p := write(t, "test:\n  replaceWith:\n    global:\n      port:\n        \"080\": 8081\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "port")
	})

	t.Run("base-0 colliding port keys fail", func(t *testing.T) {
		p := write(t, "test:\n  replaceWith:\n    global:\n      port:\n        \"010\": 8081\n        \"8\": 8082\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "port")
	})

	// Base-0 parsing accepts one separator right after the prefix
	// ("0x_1f90" is 8080 in strconv base 0); the schema pattern
	// must accept the same quoted spelling the CLI check accepts.
	t.Run("base-prefix separator port key passes", func(t *testing.T) {
		p := write(t, "test:\n  replaceWith:\n    global:\n      port:\n        \"0x_1f90\": 8081\n")
		assert.NoError(t, ValidateConfigFile(p))
	})

	// In a mixed-key mapping (quoted spellings beside an unquoted
	// int), lowercasing must not silently overwrite a case-variant
	// key before the numeric collision check can see both.
	t.Run("mixed-key case collision fails", func(t *testing.T) {
		p := write(t, "test:\n  replaceWith:\n    global:\n      port:\n        \"0x1f90\": 8081\n        \"0X1F90\": 8082\n        1234: 8083\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "collide")
	})

	// A fraction far past fixed float precision (100 zeros then a
	// 1) still rounds to 65535 as float64; the exact-spelling
	// comparison must catch what a 256-bit parse rounds away.
	t.Run("long fraction rounding into range fails", func(t *testing.T) {
		p := write(t, "incomingProxyPort: 65535."+strings.Repeat("0", 100)+"1\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "incomingProxyPort")
	})

	// -9223372036854775808.0 is exactly MinInt64 as a float64, but
	// its %v spelling (-9.223372036854776e+18) reparses below the
	// schema minimum; integral floats reach the schema checker as
	// exact integers.
	t.Run("exact MinInt64 float duration passes", func(t *testing.T) {
		p := write(t, "test:\n  healthPollTimeout: -9223372036854775808.0\n")
		assert.NoError(t, ValidateConfigFile(p))
	})

	// A key written once as an anchored scalar and once as its
	// alias resolves to the same key twice; the decoder's own
	// duplicate check (kind + written value) misses the pair.
	t.Run("alias-written duplicate key fails", func(t *testing.T) {
		p := write(t, "test:\n  replaceWith:\n    global:\n      port:\n        &k 8080: 8081\n        *k: 8082\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate")
	})

	// Float precision is judged at the destination it feeds: the
	// same rounding spelling the integer check rejects for a port
	// is exactly what the runtime accepts for a float64 field.
	t.Run("rounding spelling at float destination passes", func(t *testing.T) {
		p := write(t, "mock:\n  minCoverage: 99.999999999999999\n")
		assert.NoError(t, ValidateConfigFile(p))
	})

	// Anchored at a float destination (skipped there), the same
	// scalar aliased into an integer field is judged there.
	t.Run("alias into integer destination still fails precision", func(t *testing.T) {
		p := write(t, "mock:\n  minCoverage: &mc 99.999999999999999\nincomingProxyPort: *mc\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "incomingProxyPort")
	})

	// Exponent extremes must not overflow the shift arithmetic
	// into a bogus slice index: a nonzero value underflowing to
	// float64 zero is a precision failure, an all-zero mantissa
	// is exact zero.
	t.Run("underflowing exponent fails precision instead of panicking", func(t *testing.T) {
		p := write(t, "incomingProxyPort: 1e-999999999999999999\n")
		err := ValidateConfigFile(p)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "incomingProxyPort")
	})

	t.Run("zero mantissa with huge exponent is exact zero", func(t *testing.T) {
		p := write(t, "incomingProxyPort: 0e999999999999999999\n")
		assert.NoError(t, ValidateConfigFile(p))
	})
}
