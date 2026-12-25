package report

import (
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
