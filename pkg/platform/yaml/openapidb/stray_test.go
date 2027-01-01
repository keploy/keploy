package openapidb

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"
)

const straySchemaDoc = "openapi: 3.0.0\ninfo:\n  title: test-1\n  version: \"1\"\npaths: {}\n"

// A schema folder is a folder a user's editor or OS touches: a stray file or
// a folder beside the schemas is passed over, and the schemas that are there
// are read, rather than keploy contract validate failing over all of them.
func TestGetTestCasesSchema_SkipsAStrayFile(t *testing.T) {
	root := t.TempDir()
	set := filepath.Join(root, "test-set-0")
	if err := os.MkdirAll(filepath.Join(set, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(set, "test-1.yaml"), []byte(straySchemaDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, stray := range []string{".DS_Store", "notes.txt", "test-1.yaml.bak"} {
		if err := os.WriteFile(filepath.Join(set, stray), []byte("stray\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := New(zap.NewNop(), root).GetTestCasesSchema(context.Background(), "test-set-0", "")
	if err != nil || len(got) != 1 || got[0].Info.Title != "test-1" {
		t.Fatalf("GetTestCasesSchema = %d schemas, %v; want the one schema", len(got), err)
	}
}

// A .yaml file that is there but is not a schema is still an error: only the
// entries that are not .yaml files are passed over.
func TestGetTestCasesSchema_ABrokenSchemaIsStillAnError(t *testing.T) {
	root := t.TempDir()
	set := filepath.Join(root, "test-set-0")
	if err := os.MkdirAll(set, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(set, "test-1.yaml"), []byte(straySchemaDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(set, "broken.yaml"), []byte("openapi: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(set, ".DS_Store"), []byte("stray\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := New(zap.NewNop(), root).GetTestCasesSchema(context.Background(), "test-set-0", "")
	if err == nil {
		t.Fatalf("GetTestCasesSchema = %d schemas, nil; want the broken schema refused", len(got))
	}
}
