package pkg

import (
	"io"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// frames is a recorded stream of chunks, each one field.
func frames(key string, values ...string) []models.HTTPStreamChunk {
	out := make([]models.HTTPStreamChunk, len(values))
	for i, v := range values {
		out[i] = models.HTTPStreamChunk{Data: []models.HTTPStreamDataField{{Key: key, Value: v}}}
	}
	return out
}

// A streamed answer stops once every recorded frame has matched strictly so
// open streams do not hang waiting for EOF; any mismatch in frames 0..N-1
// still fails strictly.
func TestCompareHTTPStream_StopsAtLastRecordedFrame(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cfg      HTTPStreamConfig
		expected models.HTTPResp
		same     string
		goesOn   []string
		mismatch string
	}{
		{
			name:     "SSE",
			cfg:      HTTPStreamConfig{Mode: HTTPStreamModeSSE},
			expected: models.HTTPResp{StreamBody: frames("data", "a", "b")},
			same:     "data: a\n\ndata: b\n\n",
			goesOn:   []string{"data: a\n\ndata: b\n\n", "event: error\ndata: boom\n\n"},
			mismatch: "data: a\n\ndata: WRONG\n\n",
		},
		{
			name:     "NDJSON",
			cfg:      HTTPStreamConfig{Mode: HTTPStreamModeNDJSON},
			expected: models.HTTPResp{StreamBody: frames("raw", `{"id":1}`, `{"id":2}`)},
			same:     "{\"id\":1}\n{\"id\":2}\n",
			goesOn:   []string{"{\"id\":1}\n{\"id\":2}\n", "{\"error\":\"boom\"}\n"},
			mismatch: "{\"id\":1}\n{\"id\":999}\n",
		},
		{
			name:     "plain text",
			cfg:      HTTPStreamConfig{Mode: HTTPStreamModePlainText},
			expected: models.HTTPResp{StreamBody: frames("raw", "line 1", "line 2")},
			same:     "line 1\nline 2\n",
			goesOn:   []string{"line 1\nline 2\n", "line 3\n"},
			mismatch: "line 1\nline WRONG\n",
		},
		{
			name:     "binary",
			cfg:      HTTPStreamConfig{Mode: HTTPStreamModeBinary},
			expected: models.HTTPResp{StreamBody: frames("raw", "abcd")},
			same:     "abcd",
			goesOn:   []string{"abcd", "ef"},
			mismatch: "abXd",
		},
		{
			name:     "multipart",
			cfg:      HTTPStreamConfig{Mode: HTTPStreamModeMultipart, Boundary: "b"},
			expected: models.HTTPResp{Body: "--b\r\nContent-Type: text/plain\r\n\r\none\r\n--b--\r\n"},
			same:     "--b\r\nContent-Type: text/plain\r\n\r\none\r\n--b--\r\n",
			goesOn:   []string{"--b\r\nContent-Type: text/plain\r\n\r\none\r\n", "--b\r\nContent-Type: text/plain\r\n\r\ntwo\r\n--b--\r\n"},
			mismatch: "--b\r\nContent-Type: text/plain\r\n\r\nWRONG\r\n--b--\r\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compare := func(reads ...string) (bool, *StreamMismatchInfo) {
				parts := make([]io.Reader, len(reads))
				for i, r := range reads {
					parts[i] = strings.NewReader(r)
				}
				ok, _, info, err := CompareHTTPStream(tc.expected, io.MultiReader(parts...), tc.cfg, map[string]struct{}{}, zap.NewNop())
				if err != nil {
					t.Fatalf("compare: %v", err)
				}
				return ok, info
			}

			if ok, info := compare(tc.same); !ok {
				t.Fatalf("recorded stream did not match: %+v", info)
			}
			if ok, info := compare(tc.goesOn...); !ok {
				t.Fatalf("open stream after all recorded frames matched failed: %+v", info)
			}
			if ok, info := compare(tc.mismatch); ok || info == nil {
				t.Fatalf("mismatched recorded frame must fail strictly: ok=%v info=%+v", ok, info)
			}
		})
	}
}

// Once every recorded SSE frame has matched, comparison stops immediately
// without reading trailing keepalives or hanging on an open stream.
func TestCompareHTTPStream_StopsBeforeTrailingSSEKeepalive(t *testing.T) {
	expected := models.HTTPResp{StreamBody: frames("data", "a", "b")}
	for _, body := range []string{
		"data: a\n\ndata: b\n\n: ping\n\n",
		"data: a\n\ndata: b\n\n: ping\n\nevent: error\ndata: boom\n\n",
	} {
		ok, _, info, err := CompareHTTPStream(expected, strings.NewReader(body), HTTPStreamConfig{Mode: HTTPStreamModeSSE}, map[string]struct{}{}, zap.NewNop())
		if !ok || info != nil || err != nil {
			t.Fatalf("%q: %v, %+v, %v; want match stopping at last recorded frame", body, ok, info, err)
		}
	}
}
