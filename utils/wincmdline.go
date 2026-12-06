package utils

import (
	"os"
	"path/filepath"
	"strings"
)

// windowsCommandLine is the command line that runs userCmd through cmd.exe as
// the user typed it. os/exec would escape the one argument `cmd /C` takes as
// a C program reads its arguments, each double quote as \", which cmd.exe
// does not undo: `pytest -m "not slow"` reached pytest as -m, \"not, slow\",
// and a quoted program path was not found at all. Under /S cmd.exe takes off
// the first and the last quote of what follows /C, and reads the rest as it
// is. isFile reports whether a candidate path is a regular file in the folder
// the command starts in.
func windowsCommandLine(userCmd string, isFile func(string) bool) string {
	return `cmd /S /C "` + backslashProgram(userCmd, isFile) + `"`
}

// backslashProgram is userCmd with the slashes of the program it starts with
// turned to backslashes, when that names a file there: cmd.exe ends an
// unquoted program's name at its first slash (an option's), so
// `.venv/Scripts/python -m pytest`, `./node_modules/.bin/jest`, and
// `C:/path/python.exe`, which PowerShell and Git Bash run, fail under cmd.exe
// without conversion. Only the leading program token is rewritten; flags and
// arguments are left intact. Anything else is left as it is: a quoted program,
// which cmd.exe finds with slashes too, a leading-slash token, and a word that
// names no file.
func backslashProgram(userCmd string, isFile func(string) bool) string {
	rest := strings.TrimLeft(userCmd, " \t")
	lead := userCmd[:len(userCmd)-len(rest)]
	end := strings.IndexAny(rest, " \t&|<>()\"")
	if end < 0 {
		end = len(rest)
	}
	word := rest[:end]
	if strings.HasPrefix(word, "/") || !strings.Contains(word, "/") {
		return userCmd
	}
	name := strings.ReplaceAll(word, "/", `\`)
	for _, ext := range []string{"", ".com", ".exe", ".bat", ".cmd"} {
		if isFile(name + ext) {
			return lead + name + rest[end:]
		}
	}
	return userCmd
}

// isWindowsAbs reports whether path is an absolute or drive-qualified Windows
// path (such as C:\..., C:/..., C:..., \..., or /...).
func isWindowsAbs(path string) bool {
	if len(path) >= 2 && path[1] == ':' && ((path[0] >= 'a' && path[0] <= 'z') || (path[0] >= 'A' && path[0] <= 'Z')) {
		return true
	}
	return strings.HasPrefix(path, `\`) || strings.HasPrefix(path, "/")
}

// regularFileIn returns a file predicate that resolves relative paths against
// dir (matching exec.Cmd.Dir) and reports whether the target is a regular
// file. When dir is empty, relative paths resolve against the current working
// directory. Absolute or drive-qualified Windows paths are checked as-is.
func regularFileIn(dir string) func(string) bool {
	return func(path string) bool {
		target := path
		if os.PathSeparator != '\\' {
			target = strings.ReplaceAll(target, `\`, string(os.PathSeparator))
		}
		if dir != "" && !isWindowsAbs(path) {
			target = filepath.Join(dir, target)
		}
		st, err := os.Stat(target)
		return err == nil && st.Mode().IsRegular()
	}
}
