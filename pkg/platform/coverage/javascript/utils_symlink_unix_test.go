//go:build !windows

package javascript

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A symlinked process-info file pointing outside the coverage
// directory must not be read: the walk stays inside the directory
// the caller named. (Walk does not descend symlinked dirs; the
// file-level skip is what this pins.)
func TestGetCoverageFilePathsJavascriptSkipsSymlinkedFiles(t *testing.T) {
	root := t.TempDir()
	covDir := filepath.Join(root, "coverage")
	outsideDir := filepath.Join(root, "outside")

	writeTestFile(t, filepath.Join(covDir, "processinfo1.json"), `{"coverageFilename":"/real/coverage.json","files":["index.js"]}`)
	writeTestFile(t, filepath.Join(outsideDir, "processinfo2.json"), `{"coverageFilename":"/outside/coverage.json","files":["index.js"]}`)
	if err := os.Symlink(filepath.Join(outsideDir, "processinfo2.json"), filepath.Join(covDir, "link.json")); err != nil {
		t.Fatal(err)
	}

	got, err := getCoverageFilePathsJavascript(covDir)
	if err != nil {
		t.Fatalf("getCoverageFilePathsJavascript: %v", err)
	}
	want := []string{"/real/coverage.json"}
	if !slices.Equal(got, want) {
		t.Fatalf("coverage paths = %v, want %v (symlinked file must be skipped)", got, want)
	}
}
