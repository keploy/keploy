package models

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yamlLib "gopkg.in/yaml.v3"
)

// TestSSE_PreservesSpaceAfterColonOnRoundTrip verifies that SSE streams stored
// as structured StreamBody chunks reconstruct standard "field: value" lines
// (keeping the single space after ':' for non-empty values, preserving leading
// value spaces with an extra space, omitting trailing space on empty values,
// and leaving comment lines untouched) so both WHATWG EventSource clients and
// naive prefix parsers ("data: ") read the recorded events intact.
func TestSSE_PreservesSpaceAfterColonOnRoundTrip(t *testing.T) {
	ts := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		wire string
		want string
	}{
		{
			name: "llm_stream_with_done",
			wire: "data: {\"delta\":\"Hel\"}\n\ndata: {\"delta\":\"lo\"}\n\ndata: [DONE]\n\n",
			want: "data: {\"delta\":\"Hel\"}\n\ndata: {\"delta\":\"lo\"}\n\ndata: [DONE]\n\n",
		},
		{
			name: "all_sse_fields_and_comment",
			wire: "id: 1\nevent: delta\nretry: 3000\ndata: {\"t\":\"Hel\"}\n\n: keepalive\n\nid: 2\ndata: line one\ndata: line two\n\n",
			want: "id: 1\nevent: delta\nretry: 3000\ndata: {\"t\":\"Hel\"}\n\n: keepalive\n\nid: 2\ndata: line one\ndata: line two\n\n",
		},
		{
			name: "leading_space_and_single_space_values",
			wire: "data:  indented\n\ndata:  \n\ndata:   two\n\n",
			want: "data:  indented\n\ndata:  \n\ndata:   two\n\n",
		},
		{
			name: "empty_data_lines_have_no_trailing_space",
			wire: "data: before\ndata:\ndata: after\n\nevent: tick\ndata:\n\n",
			want: "data: before\ndata:\ndata: after\n\nevent: tick\ndata:\n\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "text/event-stream"},
				Body:       tc.wire,
				Timestamp:  ts,
			}
			raw, err := yamlLib.Marshal(in)
			require.NoError(t, err)

			var got HTTPResp
			require.NoError(t, yamlLib.Unmarshal(raw, &got))
			require.NotEmpty(t, got.StreamBody)
			assert.Equal(t, tc.want, got.Body)

			// Verify strict WHATWG round-trip AND naive "data: " prefix checks
			// for every non-empty data line.
			assert.Equal(t, sseEventsDispatched(tc.wire), sseEventsDispatched(got.Body))
			for _, line := range strings.Split(got.Body, "\n") {
				if strings.HasPrefix(line, "data:") && line != "data:" {
					assert.True(t, strings.HasPrefix(line, "data: "),
						"non-empty data line lost space after colon: %q", line)
				}
			}

			// Re-marshaling the decoded response preserves identical chunks.
			raw2, err := yamlLib.Marshal(got)
			require.NoError(t, err)
			var got2 HTTPResp
			require.NoError(t, yamlLib.Unmarshal(raw2, &got2))
			assert.Equal(t, got.Body, got2.Body)
			assert.Equal(t, framesData(got.StreamBody), framesData(got2.StreamBody))
		})
	}
}

// TestSSE_LegacyUnspacedMarksRemappedOnUnmarshal proves that an older recording
// on disk whose HTTPAnswerMarks offsets were recorded against the legacy
// unspaced SSE body ("data:a\n\ndata:b\n\ndata:c\n\n", lengths 8/16/24) is
// cleanly remapped onto the spaced body ("data: a\n\ndata: b\n\ndata: c\n\n",
// lengths 9/18/27) on unmarshal, while corrupted marks that match neither
// layout are left untouched.
func TestSSE_LegacyUnspacedMarksRemappedOnUnmarshal(t *testing.T) {
	legacyYAML := `
status_code: 200
header:
  Content-Type: text/event-stream
body:
  - ts: 2026-12-26T10:00:01Z
    data:
      data: a
  - ts: 2026-12-26T10:00:02Z
    data:
      data: b
  - ts: 2026-12-26T10:00:03Z
    data:
      data: c
status_message: OK
proto_major: 1
proto_minor: 1
timestamp: 2026-12-26T10:00:03Z
marks:
  head: 2026-12-26T10:00:00Z
  writes:
    - {offset: 8, ts: 2026-12-26T10:00:01Z}
    - {offset: 16, ts: 2026-12-26T10:00:02Z}
    - {offset: 24, ts: 2026-12-26T10:00:03Z}
`
	var got HTTPResp
	require.NoError(t, yamlLib.Unmarshal([]byte(legacyYAML), &got))
	assert.Equal(t, "data: a\n\ndata: b\n\ndata: c\n\n", got.Body)
	require.NotNil(t, got.Marks)
	require.Len(t, got.Marks.Writes, 3)
	assert.Equal(t, 9, got.Marks.Writes[0].Offset)
	assert.Equal(t, 18, got.Marks.Writes[1].Offset)
	assert.Equal(t, 27, got.Marks.Writes[2].Offset)
	assert.Equal(t, len(got.Body), got.Marks.Writes[2].Offset)

	// Corrupted marks matching neither spaced nor legacy unspaced boundaries
	// must NOT be altered.
	corruptYAML := strings.Replace(legacyYAML, "offset: 24", "offset: 21", 1)
	var corrupt HTTPResp
	require.NoError(t, yamlLib.Unmarshal([]byte(corruptYAML), &corrupt))
	require.NotNil(t, corrupt.Marks)
	assert.Equal(t, 21, corrupt.Marks.Writes[2].Offset)
}
