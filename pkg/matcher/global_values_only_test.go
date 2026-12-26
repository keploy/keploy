package matcher

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Global noise `body: {"*": []}` (issue #3492) ignores every value but still
// compares the structure of the body.
func TestJSONDiffWithNoiseControl_GlobalStarIgnoresValuesKeepsStructure(t *testing.T) {
	valuesOnly := map[string][]string{"*": {}}

	tests := []struct {
		name      string
		expected  string
		actual    string
		noise     map[string][]string
		wantMatch bool
	}{
		{
			name:      "every value changed, same shape",
			expected:  `{"id":1,"name":"a","ok":true,"tags":["x","y"],"meta":{"at":"2025-01-01","n":null}}`,
			actual:    `{"id":2,"name":"b","ok":false,"tags":["p","q"],"meta":{"at":"2026-12-22","n":null}}`,
			noise:     valuesOnly,
			wantMatch: true,
		},
		{
			name:      "objects nested in arrays, values changed",
			expected:  `{"data":[{"id":1,"v":"a"},{"id":2,"v":"b"}]}`,
			actual:    `{"data":[{"id":9,"v":"z"},{"id":8,"v":"y"}]}`,
			noise:     valuesOnly,
			wantMatch: true,
		},
		{
			name:      "key removed",
			expected:  `{"id":1,"name":"a"}`,
			actual:    `{"id":1}`,
			noise:     valuesOnly,
			wantMatch: false,
		},
		{
			name:      "key added",
			expected:  `{"id":1}`,
			actual:    `{"id":1,"name":"a"}`,
			noise:     valuesOnly,
			wantMatch: false,
		},
		{
			name:      "key renamed in a nested object",
			expected:  `{"meta":{"createdAt":"x"}}`,
			actual:    `{"meta":{"created_at":"x"}}`,
			noise:     valuesOnly,
			wantMatch: false,
		},
		{
			name:      "scalar replaced by an object",
			expected:  `{"user":"a"}`,
			actual:    `{"user":{"name":"a"}}`,
			noise:     valuesOnly,
			wantMatch: false,
		},
		{
			name:      "string replaced by a number",
			expected:  `{"id":"1"}`,
			actual:    `{"id":1}`,
			noise:     valuesOnly,
			wantMatch: false,
		},
		{
			name:      "array length changed",
			expected:  `{"tags":["x","y"]}`,
			actual:    `{"tags":["x"]}`,
			noise:     valuesOnly,
			wantMatch: false,
		},
		{
			name:      "null replaced by a scalar",
			expected:  `{"a":null}`,
			actual:    `{"a":"x"}`,
			noise:     valuesOnly,
			wantMatch: true,
		},
		{
			name:      "null replaced by an object",
			expected:  `{"a":null}`,
			actual:    `{"a":{"b":1}}`,
			noise:     valuesOnly,
			wantMatch: false,
		},
		{
			name:      "null replaced by an array",
			expected:  `{"a":null}`,
			actual:    `{"a":[1]}`,
			noise:     valuesOnly,
			wantMatch: false,
		},
		{
			name:      "without the entry a changed value still fails",
			expected:  `{"id":1}`,
			actual:    `{"id":2}`,
			noise:     map[string][]string{},
			wantMatch: false,
		},
		{
			name:      "a pattern-guarded star is not the values-only entry",
			expected:  `{"id":1}`,
			actual:    `{"id":2}`,
			noise:     map[string][]string{"*": {"^never$"}},
			wantMatch: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exp, act := tt.expected, tt.actual
			v, err := ValidateAndMarshalJSON(zap.NewNop(), &exp, &act)
			require.NoError(t, err)

			res, err := JSONDiffWithNoiseControl(v, tt.noise, false, nil)
			require.NoError(t, err)
			got := res.Matches()
			assert.Truef(t, got == tt.wantMatch, "JSONDiffWithNoiseControl matches: got %v, want %v", got, tt.wantMatch)
		})
	}
}

// The containment check reads the same entry: values are ignored, a field the
// recording had and the replay lacks is still a difference.
func TestJSONContainsWithNoiseControl_GlobalStarIgnoresValues(t *testing.T) {
	tests := []struct {
		name         string
		expected     string
		actual       string
		wantContains bool
	}{
		{name: "values changed, new field added", expected: `{"id":1}`, actual: `{"id":2,"extra":true}`, wantContains: true},
		{name: "recorded field missing", expected: `{"id":1,"name":"a"}`, actual: `{"id":2}`, wantContains: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exp, act := tt.expected, tt.actual
			v, err := ValidateAndMarshalJSON(zap.NewNop(), &exp, &act)
			require.NoError(t, err)

			contains, decided, err := JSONContainsWithNoiseControl(v, map[string][]string{"*": {}}, false, nil)
			require.NoError(t, err)
			assert.Truef(t, decided, "decided: got %v, want true", decided)
			assert.Truef(t, contains == tt.wantContains, "contains: got %v, want %v", contains, tt.wantContains)
		})
	}
}

// The flat key a global `body: {"*": []}` config produces reaches the JSON
// matcher as the body key "*" with no patterns.
func TestSplitNoise_GlobalBodyStarBecomesBodyKey(t *testing.T) {
	bodyNoise, _, skipBody := SplitNoise(map[string][]string{"body.*": {}}, zap.NewNop())

	regs, ok := bodyNoise["*"]
	assert.Truef(t, ok, "bodyNoise[\"*\"] present: got %v, want true (bodyNoise=%v)", ok, bodyNoise)
	assert.Truef(t, len(regs) == 0, "patterns: got %v, want none", regs)
	assert.Truef(t, !skipBody, "skipBody: got %v, want false", skipBody)
}

// A test that ignores every value can only fail on structure, so the failure
// report must not name a value change as the cause.
func TestComputeFailureAssessmentJSON_GlobalStarLeavesOutValueChanges(t *testing.T) {
	assess, err := ComputeFailureAssessmentJSON(`{"a":[1,2],"t":"x"}`, `{"a":[1],"t":"y"}`, map[string][]string{"*": {}}, false)
	require.NoError(t, err)
	require.NotNil(t, assess)

	assert.Truef(t, len(assess.ValueChanges) == 0, "ValueChanges: got %v, want none", assess.ValueChanges)
	for _, r := range assess.Reasons {
		assert.Truef(t, r != "Schema identical; only values changed.", "Reasons: got %v, want no value-only reason", assess.Reasons)
	}
}

// Auto-noise must not propose paths a values-only entry already covers.
func TestBodyNoiseFromJSONDiff_GlobalStarCoversEveryValue(t *testing.T) {
	tests := []struct {
		name      string
		known     map[string][]string
		wantPaths bool
	}{
		{name: "values-only entry covers the drift", known: map[string][]string{"*": {}}, wantPaths: false},
		{name: "without it the drift is proposed", known: map[string][]string{}, wantPaths: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			paths, _ := BodyNoiseFromJSONDiff(`{"id":1,"name":"a"}`, `{"id":2,"name":"b"}`, tt.known, false)
			got := len(paths) > 0
			assert.Truef(t, got == tt.wantPaths, "paths proposed: got %v (%v), want %v", got, paths, tt.wantPaths)
		})
	}
}
