package yaml

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

// Replay-startup hot-path benchmark (PERF-03): loading a mock set
// streams the mocks file through MockReader and decodes every
// document before any test runs — the decode, not the file read, is
// most of that cost, so the loop decodes the way mockdb's read does
// (its reader + per-document decode; mockdb's own DecodeMocks
// conversion/routing sits above this package and is out of scope
// here). Representative 200-mock YAML set (multi-document, the
// on-disk shape mockdb writes). Run with:
//
//	go test ./pkg/platform/yaml/ -run '^$' -bench . -benchmem

var benchDocSink *NetworkTrafficDoc

func writeBenchMocks(b *testing.B, dir string, mocks int) {
	b.Helper()
	var buf bytes.Buffer
	for i := 0; i < mocks; i++ {
		doc := map[string]interface{}{
			"version": "api.keploy.io/v1beta1",
			"kind":    "Http",
			"name":    fmt.Sprintf("mock-%d", i),
			"spec": map[string]interface{}{
				"reqTimestampMock": "2026-01-01T00:00:00Z",
				"resTimestampMock": "2026-01-01T00:00:01Z",
				"metadata":         map[string]string{"type": "config"},
				"httpReq": map[string]interface{}{
					"method": "GET",
					"url":    fmt.Sprintf("https://api.example.com/items/%d", i),
					"header": map[string]string{"Accept": "application/json"},
				},
				"httpResp": map[string]interface{}{
					"status_code": 200,
					"header":      map[string]string{"Content-Type": "application/json"},
					"body":        `{"id":1,"name":"widget","enabled":true}`,
				},
			},
		}
		raw, err := yaml.Marshal(doc)
		if err != nil {
			b.Fatal(err)
		}
		buf.WriteString("---\n")
		buf.Write(raw)
	}
	if err := os.WriteFile(filepath.Join(dir, "mocks.yaml"), buf.Bytes(), 0o600); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkReadMockSet(b *testing.B) {
	dir := b.TempDir()
	writeBenchMocks(b, dir, 200)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader, err := NewRecordingMockReaderAny(ctx, zap.NewNop(), dir, dir, "mocks", FormatYAML)
		if err != nil {
			b.Fatal(err)
		}
		docs := 0
		for {
			doc, err := reader.ReadNextDoc()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				_ = reader.Close()
				b.Fatal(err)
			}
			benchDocSink = doc
			docs++
		}
		_ = reader.Close()
		if docs != 200 {
			b.Fatalf("decoded %d documents, want the 200 written", docs)
		}
	}
}
