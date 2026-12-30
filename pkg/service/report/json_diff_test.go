package report

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateTableDiff_EmptyContainers(t *testing.T) {
	tests := []struct {
		name        string
		expected    string
		actual      string
		exactOutput string
	}{
		{
			name:        "root empty object vs empty array",
			expected:    `{}`,
			actual:      `[]`,
			exactOutput: "Path: $\n  Expected: {}\n  Actual: []",
		},
		{
			name:        "nested empty array vs empty object",
			expected:    `{"items": []}`,
			actual:      `{"items": {}}`,
			exactOutput: "Path: items\n  Expected: []\n  Actual: {}",
		},
		{
			name:        "added empty object",
			expected:    `{"status": "ok"}`,
			actual:      `{"status": "ok", "added": {}}`,
			exactOutput: "Path: added\n  Expected: <added>\n  Actual: {}",
		},
		{
			name:        "removed empty array",
			expected:    `{"status": "ok", "removed": []}`,
			actual:      `{"status": "ok"}`,
			exactOutput: "Path: removed\n  Expected: []\n  Actual: <removed>",
		},
		{
			name:        "empty array gained element",
			expected:    `{"items": []}`,
			actual:      `{"items": [1]}`,
			exactOutput: "Path: items[0]\n  Expected: <added>\n  Actual: 1",
		},
		{
			name:        "populated array emptied",
			expected:    `{"items": [1]}`,
			actual:      `{"items": []}`,
			exactOutput: "Path: items[0]\n  Expected: 1\n  Actual: <removed>",
		},
		{
			name:        "empty object gained field",
			expected:    `{"meta": {}}`,
			actual:      `{"meta": {"a": 1}}`,
			exactOutput: "Path: meta.a\n  Expected: <added>\n  Actual: 1",
		},
		{
			name:        "populated object emptied",
			expected:    `{"meta": {"a": 1}}`,
			actual:      `{"meta": {}}`,
			exactOutput: "Path: meta.a\n  Expected: 1\n  Actual: <removed>",
		},
		{
			name:        "root empty array gained element",
			expected:    `[]`,
			actual:      `[1]`,
			exactOutput: "Path: $[0]\n  Expected: <added>\n  Actual: 1",
		},
		{
			name:        "root empty object gained field",
			expected:    `{}`,
			actual:      `{"a": 1}`,
			exactOutput: "Path: a\n  Expected: <added>\n  Actual: 1",
		},
		{
			name:        "root populated array emptied",
			expected:    `[1]`,
			actual:      `[]`,
			exactOutput: "Path: $[0]\n  Expected: 1\n  Actual: <removed>",
		},
		{
			name:        "root populated object emptied",
			expected:    `{"a": 1}`,
			actual:      `{}`,
			exactOutput: "Path: a\n  Expected: 1\n  Actual: <removed>",
		},
		{
			name:        "prefix boundary safety",
			expected:    `{"item": []}`,
			actual:      `{"items": [1]}`,
			exactOutput: "Path: item\n  Expected: []\n  Actual: <removed>\n\nPath: items[0]\n  Expected: <added>\n  Actual: 1",
		},
		{
			name:        "cross-type empty object vs populated array",
			expected:    `{"items": {}}`,
			actual:      `{"items": [1]}`,
			exactOutput: "Path: items\n  Expected: {}\n  Actual: <removed>\n\nPath: items[0]\n  Expected: <added>\n  Actual: 1",
		},
		{
			name:        "cross-type populated array vs empty object",
			expected:    `{"items": [1]}`,
			actual:      `{"items": {}}`,
			exactOutput: "Path: items\n  Expected: <added>\n  Actual: {}\n\nPath: items[0]\n  Expected: 1\n  Actual: <removed>",
		},
		{
			name:        "identical empty objects",
			expected:    `{}`,
			actual:      `{}`,
			exactOutput: "No differences found in JSON body after flattening.",
		},
		{
			name:        "identical empty arrays",
			expected:    `[]`,
			actual:      `[]`,
			exactOutput: "No differences found in JSON body after flattening.",
		},
		{
			name:        "identical nested empty containers",
			expected:    `{"a": {}, "b": []}`,
			actual:      `{"a": {}, "b": []}`,
			exactOutput: "No differences found in JSON body after flattening.",
		},
		{
			name:        "key with a dot is no child of the empty object",
			expected:    `{"a": {}, "a.b": 1}`,
			actual:      `{"a.b": 1}`,
			exactOutput: "Path: a\n  Expected: {}\n  Actual: <removed>",
		},
		{
			name:        "object removed, key with a dot added",
			expected:    `{"a": {}}`,
			actual:      `{"a.b": 1}`,
			exactOutput: "Path: a\n  Expected: {}\n  Actual: <removed>\n\nPath: a.b\n  Expected: <added>\n  Actual: 1",
		},
		{
			name:        "key with a dot and an empty object hides no nested change",
			expected:    `{"a": {"b": 1}, "a.b": {}}`,
			actual:      `{"a": {"b": 2}, "a.b": {}}`,
			exactOutput: "Path: a.b\n  Expected: 1\n  Actual: 2",
		},
		{
			name:        "root empty object gained a $ key",
			expected:    `{}`,
			actual:      `{"$ref": 1}`,
			exactOutput: "Path: $ref\n  Expected: <added>\n  Actual: 1",
		},
		{
			name:        "empty array gained empty objects",
			expected:    `{"items": []}`,
			actual:      `{"items": [{}, {}]}`,
			exactOutput: "Path: items[0]\n  Expected: <added>\n  Actual: {}\n\nPath: items[1]\n  Expected: <added>\n  Actual: {}",
		},
		{
			name:        "scalar string vs empty object",
			expected:    `{"a": "{}"}`,
			actual:      `{"a": {}}`,
			exactOutput: "Path: a\n  Expected: \"{}\"\n  Actual: {}",
		},
		{
			name:        "null vs empty object",
			expected:    `{"a": null}`,
			actual:      `{"a": {}}`,
			exactOutput: "Path: a\n  Expected: null\n  Actual: {}",
		},
		{
			name:        "empty string vs empty object",
			expected:    `{"a": ""}`,
			actual:      `{"a": {}}`,
			exactOutput: "Path: a\n  Expected: \"\"\n  Actual: {}",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			diff, err := GenerateTableDiff(tc.expected, tc.actual)
			require.NoError(t, err)
			assert.Equal(t, tc.exactOutput, diff)
		})
	}
}

func TestGenerateTableDiff_TrailingContent(t *testing.T) {
	tests := []struct {
		name     string
		expected string
		actual   string
		wantDiff bool
	}{
		{
			name:     "trailing whitespace stays valid JSON",
			expected: "{}\n\t ",
			actual:   `{}`,
			wantDiff: false,
		},
		{
			name:     "trailing closing brace is not valid JSON",
			expected: `{} }`,
			actual:   `{}`,
			wantDiff: true,
		},
		{
			name:     "trailing closing bracket is not valid JSON",
			expected: `[1]]`,
			actual:   `[1]`,
			wantDiff: true,
		},
		{
			name:     "trailing garbage is not valid JSON",
			expected: `{} garbage`,
			actual:   `{}`,
			wantDiff: true,
		},
		{
			name:     "trailing second document is not valid JSON",
			expected: `{} {}`,
			actual:   `{}`,
			wantDiff: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			diff, err := GenerateTableDiff(tc.expected, tc.actual)
			require.NoError(t, err)
			if tc.wantDiff {
				assert.NotEqual(t, "No differences found in JSON body after flattening.", diff)
			} else {
				assert.Equal(t, "No differences found in JSON body after flattening.", diff)
			}
		})
	}
}

// BenchmarkGenerateTableDiffEmptyContainers diffs a list whose every element
// went from an empty array to a filled one. Four times the elements should cost
// about four times as much, not sixteen.
func BenchmarkGenerateTableDiffEmptyContainers(b *testing.B) {
	list := func(n int, tags string) string {
		return `{"items":[` + strings.TrimSuffix(strings.Repeat(`{"tags":`+tags+`},`, n), ",") + `]}`
	}
	for _, n := range []int{1000, 4000, 16000} {
		expected, actual := list(n, `[]`), list(n, `["x"]`)
		b.Run(fmt.Sprintf("elements=%d", n), func(b *testing.B) {
			for b.Loop() {
				if _, err := GenerateTableDiff(expected, actual); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
