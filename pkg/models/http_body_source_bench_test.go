package models

import (
	"strings"
	"testing"
)

// BenchmarkBodyText measures reading the flat body of a streamed response
// with many frames, the shape BodyText is called on in matching and learning.
func BenchmarkBodyText(b *testing.B) {
	const frames = 1000
	const value = `{"id":"chatcmpl-123","object":"chat.completion.chunk","choices":[{"delta":{"content":"hello"}}]}`

	for _, tc := range []struct {
		name        string
		contentType string
		chunk       HTTPStreamChunk
	}{
		{
			name:        "sse",
			contentType: "text/event-stream",
			chunk:       HTTPStreamChunk{Data: []HTTPStreamDataField{{Key: "data", Value: value}}},
		},
		{
			name:        "ndjson",
			contentType: "application/x-ndjson",
			chunk:       HTTPStreamChunk{Data: []HTTPStreamDataField{{Key: "raw", Value: value}}},
		},
	} {
		b.Run(tc.name, func(b *testing.B) {
			resp := HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": tc.contentType},
				StreamBody: make([]HTTPStreamChunk, frames),
			}
			for i := range resp.StreamBody {
				resp.StreamBody[i] = tc.chunk
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if got := resp.BodyText(); !strings.Contains(got, "hello") {
					b.Fatalf("BodyText() = %q", got)
				}
			}
		})
	}
}
