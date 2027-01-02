package report

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A key's own "." or "[" is part of its name, not path syntax: a document
// holding the key "a.b" is not a document holding a member "b" of an object
// "a", and the diff must not read the two as the same field.
func TestGenerateTableDiffKeepsAKeyApartFromNesting(t *testing.T) {
	for _, tc := range []struct {
		name        string
		expected    string
		actual      string
		exactOutput string
	}{
		{
			name:        "dotted key against a nested member",
			expected:    `{"a.b": 1}`,
			actual:      `{"a": {"b": 1}}`,
			exactOutput: "Path: a.b\n  Expected: <added>\n  Actual: 1\n\nPath: a.b\n  Expected: 1\n  Actual: <removed>",
		},
		{
			name:        "bracket key against an array element",
			expected:    `{"a[0]": 1}`,
			actual:      `{"a": [1]}`,
			exactOutput: "Path: a[0]\n  Expected: <added>\n  Actual: 1\n\nPath: a[0]\n  Expected: 1\n  Actual: <removed>",
		},
		{
			name:        "the same dotted key on both sides is no difference",
			expected:    `{"a.b": 1}`,
			actual:      `{"a.b": 1}`,
			exactOutput: "No differences found in JSON body after flattening.",
		},
		{
			name:        "a changed value under a dotted key is reported",
			expected:    `{"a.b": 1}`,
			actual:      `{"a.b": 2}`,
			exactOutput: "Path: a.b\n  Expected: 1\n  Actual: 2",
		},
		{
			name:        "a key holding a backslash keeps its own path",
			expected:    `{"a\\b": 1}`,
			actual:      `{"a": {"\\b": 1}}`,
			exactOutput: "Path: a.\\b\n  Expected: <added>\n  Actual: 1\n\nPath: a\\b\n  Expected: 1\n  Actual: <removed>",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diff, err := GenerateTableDiff(tc.expected, tc.actual)
			require.NoError(t, err)
			assert.Equal(t, tc.exactOutput, diff)
		})
	}
}
