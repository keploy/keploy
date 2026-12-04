package utils

import (
	"os"
	"path/filepath"
	"testing"
)

// The command line keploy starts a test command with on Windows: what the
// user typed, between the two quotes cmd /S takes off, with the slashes of an
// existing program turned for cmd.exe. Mutation: escape the quotes, or turn
// the slashes of a word that names no file.
func TestWindowsCommandLine(t *testing.T) {
	files := map[string]bool{
		`.venv\Scripts\python.exe`:     true,
		`.\node_modules\.bin\jest.cmd`: true,
		`C:\path\python.exe`:           true,
		`d:\tools\bin\runner.bat`:      true,
		`\usr\bin\env`:                 true,
	}
	for _, tc := range []struct{ name, cmd, want string }{
		{"a plain command", `go test -p 1 -json ./...`, `cmd /S /C "go test -p 1 -json ./..."`},
		{"a quoted argument", `pytest -m "not slow"`, `cmd /S /C "pytest -m "not slow""`},
		{"a quoted program", `"C:\a b\python.exe" -m pytest`, `cmd /S /C ""C:\a b\python.exe" -m pytest"`},
		{"a program with slashes", `.venv/Scripts/python -m pytest tests/unit`, `cmd /S /C ".venv\Scripts\python -m pytest tests/unit"`},
		{"a program with slashes and its extension", `.venv/Scripts/python.exe -m pytest`, `cmd /S /C ".venv\Scripts\python.exe -m pytest"`},
		{"a program in this folder", `./node_modules/.bin/jest -i`, `cmd /S /C ".\node_modules\.bin\jest -i"`},
		{"a drive-letter path with extension and slash flags", `C:/path/python.exe -m pytest --rootdir=a/b -k "not https"`, `cmd /S /C "C:\path\python.exe -m pytest --rootdir=a/b -k "not https""`},
		{"a drive-letter path without extension", `C:/path/python -m pytest tests/unit`, `cmd /S /C "C:\path\python -m pytest tests/unit"`},
		{"a lowercase drive-letter bat path", `d:/tools/bin/runner --config=cfg/dev.yml`, `cmd /S /C "d:\tools\bin\runner --config=cfg/dev.yml"`},
		{"a nonexistent drive-letter path", `C:/missing/python.exe -m pytest`, `cmd /S /C "C:/missing/python.exe -m pytest"`},
		{"a quoted drive-letter path with slashes", `"C:/a b/python.exe" -m pytest`, `cmd /S /C ""C:/a b/python.exe" -m pytest"`},
		{"a word that names no file", `docker/compose up`, `cmd /S /C "docker/compose up"`},
		{"an option's slash", `/usr/bin/env pytest`, `cmd /S /C "/usr/bin/env pytest"`},
		{"spaces first", `  .venv/Scripts/python -V`, `cmd /S /C "  .venv\Scripts\python -V"`},
		{"two commands", `npm run build && npm test`, `cmd /S /C "npm run build && npm test"`},
		{"none", ``, `cmd /S /C ""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := windowsCommandLine(tc.cmd, func(p string) bool { return files[p] }); got != tc.want {
				t.Errorf("windowsCommandLine(%q)\n got %s\nwant %s", tc.cmd, got, tc.want)
			}
		})
	}
}

func TestWindowsCommandLineWithDir(t *testing.T) {
	// Create a subdirectory outside the current working directory to simulate
	// exec.Cmd.Dir being set to a project directory.
	cmdDir := t.TempDir()
	otherDir := t.TempDir()
	t.Chdir(otherDir)

	pyPath := filepath.Join(cmdDir, ".venv", "Scripts", "python.exe")
	if err := os.MkdirAll(filepath.Dir(pyPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pyPath, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}

	jestPath := filepath.Join(cmdDir, "node_modules", ".bin", "jest.cmd")
	if err := os.MkdirAll(filepath.Dir(jestPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jestPath, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A directory (not a regular file) must not trigger rewriting.
	if err := os.MkdirAll(filepath.Join(cmdDir, "scripts", "run"), 0o755); err != nil {
		t.Fatal(err)
	}

	isFile := regularFileIn(cmdDir)

	for _, tc := range []struct {
		name string
		cmd  string
		want string
	}{
		{
			name: "relative venv python resolved in cmd.Dir",
			cmd:  `.venv/Scripts/python -m pytest -m "not https" tests/unit`,
			want: `cmd /S /C ".venv\Scripts\python -m pytest -m "not https" tests/unit"`,
		},
		{
			name: "dot-slash jest resolved in cmd.Dir",
			cmd:  `./node_modules/.bin/jest -i -t "user name"`,
			want: `cmd /S /C ".\node_modules\.bin\jest -i -t "user name""`,
		},
		{
			name: "directory is not rewritten as a file",
			cmd:  `scripts/run --flag=a/b`,
			want: `cmd /S /C "scripts/run --flag=a/b"`,
		},
		{
			name: "missing relative program is left unchanged",
			cmd:  `.venv/Scripts/missing -V`,
			want: `cmd /S /C ".venv/Scripts/missing -V"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := windowsCommandLine(tc.cmd, isFile); got != tc.want {
				t.Errorf("windowsCommandLine(%q) with cmd.Dir=%q\n got %s\nwant %s", tc.cmd, cmdDir, got, tc.want)
			}
		})
	}

	// Without cmd.Dir (CWD is otherDir which lacks .venv), relative lookup must
	// not match files inside cmdDir.
	if got := windowsCommandLine(`.venv/Scripts/python -m pytest`, regularFileIn("")); got != `cmd /S /C ".venv/Scripts/python -m pytest"` {
		t.Errorf("regularFileIn(\"\") unexpectedly matched file outside CWD: %s", got)
	}

	// Absolute paths must not be joined with cmd.Dir.
	for _, abs := range []string{`C:\path\python.exe`, `c:/path/python.exe`, `\rooted\tool.exe`, `\\server\share\tool.exe`} {
		if !isWindowsAbs(abs) {
			t.Errorf("isWindowsAbs(%q) = false, want true", abs)
		}
	}
	for _, rel := range []string{`.venv\Scripts\python.exe`, `.\node_modules\.bin\jest.cmd`, `..\bin\tool.exe`, `python.exe`} {
		if isWindowsAbs(rel) {
			t.Errorf("isWindowsAbs(%q) = true, want false", rel)
		}
	}
}
