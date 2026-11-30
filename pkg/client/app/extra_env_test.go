package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

func TestWithAgentToken_NativeExtraEnvAndSudoPreserve(t *testing.T) {
	opts := models.SetupOptions{
		MockMode: true,
		ExtraEnv: []string{"TZ=UTC"},
	}

	t.Run("plain native command receives ExtraEnv", func(t *testing.T) {
		setEffectiveUID(t, 1000)
		gotCmd, gotEnv := (&App{kind: utils.Native, opts: opts}).withAgentToken("go test ./...")
		if gotCmd != "go test ./..." {
			t.Errorf("cmd = %q, want %q", gotCmd, "go test ./...")
		}
		if !slices.Equal(gotEnv, []string{"TZ=UTC"}) {
			t.Errorf("env = %v, want [TZ=UTC]", gotEnv)
		}
	})

	t.Run("native command with sudo non-root preserves TZ", func(t *testing.T) {
		setEffectiveUID(t, 1000)
		gotCmd, gotEnv := (&App{kind: utils.Native, opts: opts}).withAgentToken("sudo go test ./...")
		if want := "sudo --preserve-env=TZ go test ./..."; gotCmd != want {
			t.Errorf("cmd = %q, want %q", gotCmd, want)
		}
		if !slices.Equal(gotEnv, []string{"TZ=UTC"}) {
			t.Errorf("env = %v, want [TZ=UTC]", gotEnv)
		}
	})

	t.Run("native command with sudo as root drops plain sudo", func(t *testing.T) {
		setEffectiveUID(t, 0)
		gotCmd, gotEnv := (&App{kind: utils.Native, opts: opts}).withAgentToken("sudo go test ./...")
		if want := "go test ./..."; gotCmd != want {
			t.Errorf("cmd = %q, want %q", gotCmd, want)
		}
		if !slices.Equal(gotEnv, []string{"TZ=UTC"}) {
			t.Errorf("env = %v, want [TZ=UTC]", gotEnv)
		}
	})

	t.Run("native command without ExtraEnv keeps legacy nil env", func(t *testing.T) {
		setEffectiveUID(t, 1000)
		gotCmd, gotEnv := (&App{kind: utils.Native, opts: models.SetupOptions{MockMode: true}}).withAgentToken("sudo go test ./...")
		if gotCmd != "sudo go test ./..." {
			t.Errorf("cmd = %q, want unchanged", gotCmd)
		}
		if gotEnv != nil {
			t.Errorf("env = %v, want nil", gotEnv)
		}
	})

	t.Run("docker and container kinds never receive ExtraEnv", func(t *testing.T) {
		setEffectiveUID(t, 1000)
		for _, k := range []utils.CmdType{utils.DockerRun, utils.DockerStart, utils.DockerCompose, utils.FromContainer} {
			a := &App{kind: k, logger: zap.NewNop(), opts: opts}
			_, gotEnv := a.withAgentToken("docker run --rm img")
			for _, e := range gotEnv {
				if strings.HasPrefix(e, "TZ=") {
					t.Errorf("kind=%s unexpectedly received %q in env %v", k, e, gotEnv)
				}
			}
		}
	})
}

func TestExecuteCommand_ExtraEnvPrecedence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell precedence test")
	}
	t.Setenv("TZ", "Asia/Kolkata")
	noopCancel := func(*exec.Cmd) func() error { return func() error { return nil } }

	t.Run("ExtraEnv TZ overrides ambient host TZ", func(t *testing.T) {
		outFile := filepath.Join(t.TempDir(), "tz.txt")
		a := NewApp(zap.NewNop(), `printf '%s' "$TZ" > "`+outFile+`"`, nil, models.SetupOptions{
			CommandType: string(utils.Native),
			ExtraEnv:    []string{"TZ=UTC"},
		})
		runCmd, runEnv := a.withAgentToken(a.cmd.WholeUnredacted())
		if ce := a.executeCommand(context.Background(), runCmd, runEnv, noopCancel); ce.Err != nil {
			t.Fatalf("executeCommand failed: %v", ce.Err)
		}
		got, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(got)) != "UTC" {
			t.Fatalf("child saw TZ=%q, want UTC", string(got))
		}
	})

	t.Run("explicit inline TZ in command overrides ExtraEnv TZ", func(t *testing.T) {
		outFile := filepath.Join(t.TempDir(), "tz.txt")
		a := NewApp(zap.NewNop(), `TZ=America/New_York sh -c 'printf "%s" "$TZ"' > "`+outFile+`"`, nil, models.SetupOptions{
			CommandType: string(utils.Native),
			ExtraEnv:    []string{"TZ=UTC"},
		})
		runCmd, runEnv := a.withAgentToken(a.cmd.WholeUnredacted())
		if ce := a.executeCommand(context.Background(), runCmd, runEnv, noopCancel); ce.Err != nil {
			t.Fatalf("executeCommand failed: %v", ce.Err)
		}
		got, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(got)) != "America/New_York" {
			t.Fatalf("child saw TZ=%q, want America/New_York", string(got))
		}
	})

	if runtime.GOOS == "linux" {
		t.Run("child formats wall-clock epoch in recorded zone without mutating keploy TZ", func(t *testing.T) {
			cases := []struct{ host, rec, want string }{
				{"Asia/Kolkata", "UTC", "1970-01-01T00:00:00+00:00"},
				{"UTC", "Asia/Kolkata", "1970-01-01T05:30:00+05:30"},
				{"Asia/Kolkata", "", "1970-01-01T05:30:00+05:30"},
			}
			for _, tc := range cases {
				t.Setenv("TZ", tc.host)
				outFile := filepath.Join(t.TempDir(), "epoch.txt")
				var extra []string
				if tc.rec != "" {
					extra = []string{"TZ=" + tc.rec}
				}
				a := NewApp(zap.NewNop(), `date -d @0 +%Y-%m-%dT%H:%M:%S%:z > "`+outFile+`"`, nil, models.SetupOptions{
					CommandType: string(utils.Native),
					MockMode:    true,
					ExtraEnv:    extra,
				})
				runCmd, runEnv := a.withAgentToken(a.cmd.WholeUnredacted())
				if ce := a.executeCommand(context.Background(), runCmd, runEnv, noopCancel); ce.Err != nil {
					t.Fatalf("executeCommand host=%s rec=%q: %v", tc.host, tc.rec, ce.Err)
				}
				got, err := os.ReadFile(outFile)
				if err != nil {
					t.Fatal(err)
				}
				if strings.TrimSpace(string(got)) != tc.want {
					t.Errorf("host=%s rec=%q: child wrote %q, want %q", tc.host, tc.rec, strings.TrimSpace(string(got)), tc.want)
				}
				if os.Getenv("TZ") != tc.host {
					t.Errorf("keploy's own TZ changed to %q, want %q", os.Getenv("TZ"), tc.host)
				}
			}
		})
	}
}
