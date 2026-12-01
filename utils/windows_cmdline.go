package utils

// windowsCmdLine builds the raw CreateProcessW command line for running userCmd
// through cmd.exe without Go's os/exec backslash-escaping embedded double quotes.
//
// With /S /C, cmd.exe strips only the leading '"' immediately after /C and the
// trailing '"' at the end of the command line, passing everything between them
// verbatim to its command parser. Inner double quotes — such as
// `go test -skip "^(TestA|TestB)$"` or a quoted executable path containing
// spaces — therefore reach the child process intact instead of arriving as
// literal `\"` sequences, and quoted metacharacters such as `|` are not split
// as shell pipes.
func windowsCmdLine(userCmd string) string {
	return `cmd /S /C "` + userCmd + `"`
}
