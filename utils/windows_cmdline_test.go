package utils

import (
	"strings"
	"testing"
)

func TestWindowsCmdLine(t *testing.T) {
	cases := []struct {
		name    string
		userCmd string
		want    string
	}{
		{
			name:    "go test skip alternation regex",
			userCmd: `go test -skip "^(TestSkipA|TestSkipB)$" ./...`,
			want:    `cmd /S /C "go test -skip "^(TestSkipA|TestSkipB)$" ./..."`,
		},
		{
			name:    "quoted executable path with spaces and quoted args",
			userCmd: `"C:\Program Files\Go\bin\go.exe" test -skip "^(TestA|TestB)$" -run "^TestSuite$"`,
			want:    `cmd /S /C ""C:\Program Files\Go\bin\go.exe" test -skip "^(TestA|TestB)$" -run "^TestSuite$""`,
		},
		{
			name:    "quoted executable path alone",
			userCmd: `"C:\Program Files\My App\app.exe"`,
			want:    `cmd /S /C ""C:\Program Files\My App\app.exe""`,
		},
		{
			name:    "plain command without quotes",
			userCmd: `echo hello world`,
			want:    `cmd /S /C "echo hello world"`,
		},
		{
			name:    "trailing backslash preserved without escaping",
			userCmd: `dir C:\tmp\`,
			want:    `cmd /S /C "dir C:\tmp\"`,
		},
		{
			name:    "env assignment and chained command with quoted pipe",
			userCmd: `set FOO=bar && app.exe --filter "a|b" --name "hello world"`,
			want:    `cmd /S /C "set FOO=bar && app.exe --filter "a|b" --name "hello world""`,
		},
		{
			name:    "empty command",
			userCmd: ``,
			want:    `cmd /S /C ""`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := windowsCmdLine(tc.userCmd)
			if got != tc.want {
				t.Errorf("windowsCmdLine(%q)\n got: %s\nwant: %s", tc.userCmd, got, tc.want)
			}
			inner := strings.TrimSuffix(strings.TrimPrefix(got, `cmd /S /C "`), `"`)
			if inner != tc.userCmd {
				t.Errorf("inner command of windowsCmdLine(%q) = %q, want verbatim %q", tc.userCmd, inner, tc.userCmd)
			}
		})
	}
}

func TestWindowsCmdArgsStillRedactSecrets(t *testing.T) {
	got := RedactCmdArgs([]string{"cmd", "/S", "/C", `go test --token S3CR3T -skip "^(TestA|TestB)$"`})
	if strings.Contains(got, "S3CR3T") {
		t.Fatalf("RedactCmdArgs leaked secret with /S /C prefix: %q", got)
	}
	if !strings.Contains(got, `^(TestA|TestB)$`) {
		t.Fatalf("RedactCmdArgs dropped non-secret -skip regex: %q", got)
	}
}
