package openapidb

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"
)

const validSchema = "openapi: 3.0.0\ninfo:\n  title: test-1\n  version: \"1\"\npaths: {}\n"

// A schema folder holds whatever an editor or the OS left in it as well as the
// schemas: only .yaml files are schemas, so the rest is passed over instead of
// failing the whole set, as a stray .DS_Store used to.
func TestGetTestCasesSchema_PassesOverEntriesThatAreNotYamlFiles(t *testing.T) {
	write := func(t *testing.T, path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mkdir := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	strays := map[string]func(t *testing.T, path string){
		".DS_Store":                    func(t *testing.T, path string) { write(t, path, "stray") },
		"notes.txt":                    func(t *testing.T, path string) { write(t, path, "stray") },
		"test-1.yaml.bak":              func(t *testing.T, path string) { write(t, path, validSchema) },
		"a subfolder":                  func(t *testing.T, path string) { mkdir(t, path) },
		"a folder named like a schema": func(t *testing.T, path string) { mkdir(t, path+".yaml") },
	}
	for name, plant := range strays {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			set := filepath.Join(root, "test-set-0")
			write(t, filepath.Join(set, "test-1.yaml"), validSchema)
			plant(t, filepath.Join(set, name))

			got, err := New(zap.NewNop(), root).GetTestCasesSchema(context.Background(), "test-set-0", "")
			if err != nil || len(got) != 1 || got[0] == nil || got[0].Info.Title != "test-1" {
				t.Fatalf("GetTestCasesSchema with %q beside the schemas = %d schemas, %v; want the one schema, nil", name, len(got), err)
			}
		})
	}

	t.Run("all of them at once", func(t *testing.T) {
		root := t.TempDir()
		set := filepath.Join(root, "test-set-0")
		write(t, filepath.Join(set, "test-1.yaml"), validSchema)
		for name, plant := range strays {
			plant(t, filepath.Join(set, name))
		}

		got, err := New(zap.NewNop(), root).GetTestCasesSchema(context.Background(), "test-set-0", "")
		if err != nil || len(got) != 1 || got[0] == nil || got[0].Info.Title != "test-1" {
			t.Fatalf("GetTestCasesSchema with %d stray entries = %d schemas, %v; want the one schema, nil", len(strays), len(got), err)
		}
	})
}

// Only entries that are not .yaml files are passed over: a .yaml entry that
// cannot be read as a schema is still an error, so a broken set is not
// reported as a smaller one.
func TestGetTestCasesSchema_ABrokenYamlSchemaIsAnError(t *testing.T) {
	write := func(t *testing.T, path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	broken := map[string]func(t *testing.T, path string){
		"malformed yaml": func(t *testing.T, path string) { write(t, path, "openapi: [unclosed") },
		"a link to nothing": func(t *testing.T, path string) {
			if err := os.Symlink(filepath.Join(filepath.Dir(path), "missing.yaml"), path); err != nil {
				t.Skipf("cannot make a symbolic link here: %v", err)
			}
		},
	}
	for name, breakIt := range broken {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			set := filepath.Join(root, "test-set-0")
			write(t, filepath.Join(set, "test-1.yaml"), validSchema)
			breakIt(t, filepath.Join(set, "test-2.yaml"))

			got, err := New(zap.NewNop(), root).GetTestCasesSchema(context.Background(), "test-set-0", "")
			if err == nil {
				t.Fatalf("GetTestCasesSchema with %s = %d schemas, nil; want an error", name, len(got))
			}
		})
	}
}
