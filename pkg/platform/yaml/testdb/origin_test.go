package testdb

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
)

// A test case's origin (proven switch: the clock its window start is on) is
// written as its document's top-level origin block and read back, in YAML
// and in JSON, whatever the switch.
func TestATestCasesOriginRoundTrips(t *testing.T) {
	origin := models.Origin{Clock: "proxy:run-1"}
	for _, format := range []yaml.Format{yaml.FormatYAML, yaml.FormatJSON} {
		ext := format.FileExtension()
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			ts := NewWithFormat(zap.NewNop(), dir, format)
			for _, tc := range goldenTestCases() {
				tc.Origin = &origin
				f, err := ts.TestCaseFile(context.Background(), tc, "test-set-0")
				if err != nil {
					t.Fatalf("%s: %v", tc.Name, err)
				}
				want := "\norigin:\n  clock: proxy:run-1\n"
				if format == yaml.FormatJSON {
					want = "\"origin\": {\n    \"clock\": \"proxy:run-1\"\n  }"
				}
				if !strings.Contains(string(f.Data), want) {
					t.Fatalf("%s's file holds no origin block:\n%s", tc.Name, f.Data)
				}
				if err := os.MkdirAll(filepath.Dir(f.Path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(f.Path, f.Data, 0o644); err != nil {
					t.Fatal(err)
				}
				back, err := ts.GetTestCase(context.Background(), "test-set-0", tc.Name)
				if err != nil {
					t.Fatalf("%s: read back: %v", tc.Name, err)
				}
				if back.Origin == nil || *back.Origin != origin {
					t.Fatalf("%s read back with origin %+v; want %+v", tc.Name, back.Origin, origin)
				}
				off, err := ts.GetTestCase(context.Background(), "test-set-0", tc.Name)
				if err != nil {
					t.Fatalf("%s: read back without the switch: %v", tc.Name, err)
				}
				if off.Origin == nil || *off.Origin != origin {
					t.Fatalf("%s read back without the switch with origin %+v; want %+v", tc.Name, off.Origin, origin)
				}
			}
		})
	}
}
