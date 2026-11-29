package docker

import (
	"context"
	"maps"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/keploy/shlex"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/telemetry"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// GenerateDockerEnvs must emit -e flags in deterministic sorted key order so
// repeated docker alias builds (e.g. when both INSTALLATION_ID and
// KEPLOY_INTERNAL are present) do not permute argv order.
func TestGenerateDockerEnvs_DeterministicSortedOrder(t *testing.T) {
	if got, err := GenerateDockerEnvs(DockerConfigStruct{}); got != "" || err != nil {
		t.Fatalf("empty Envs = (%q, %v), want empty string", got, err)
	}

	cfg := DockerConfigStruct{
		Envs: map[string]string{
			"Z_KEY":           "z",
			"A_KEY":           "a",
			"KEPLOY_INTERNAL": "1",
			"INSTALLATION_ID": "id-1",
		},
	}
	want := "-e A_KEY='a' -e INSTALLATION_ID='id-1' -e KEPLOY_INTERNAL='1' -e Z_KEY='z'"
	if runtime.GOOS == "windows" {
		want = "-e A_KEY=a -e INSTALLATION_ID=id-1 -e KEPLOY_INTERNAL=1 -e Z_KEY=z"
	}
	for i := 0; i < 20; i++ {
		if got, err := GenerateDockerEnvs(cfg); got != want || err != nil {
			t.Fatalf("iter %d: GenerateDockerEnvs = (%q, %v), want %q", i, got, err, want)
		}
	}
}

// Reproduces the CI failure in TestGetAlias_LinuxCarriesTheProvenSwitch when
// KEPLOY_INTERNAL=1 is set alongside INSTALLATION_ID in DockerConfig.Envs.
func TestGetAlias_DeterministicWithMultipleAgentEnvs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("getAlias linux arm only runs on linux")
	}
	prevEnvs := maps.Clone(DockerConfig.Envs)
	t.Cleanup(func() { DockerConfig.Envs = prevEnvs })

	t.Setenv(telemetry.InternalEnv, "1")
	setAgentEnvs(&config.Config{InstallationID: "inst-1"})

	opts := models.SetupOptions{
		KeployContainer: "keploy-test",
		AgentPort:       16789,
		ProxyPort:       16790,
		DnsPort:         16791,
		ClientNSPID:     4242,
		Mode:            models.MODE_TEST,
	}
	flag := " --" + provenswitch.AgentFlag

	t.Setenv(provenswitch.Env, "")
	off, err := getAlias(context.Background(), zap.NewNop(), opts, &config.Config{})
	if err != nil {
		t.Fatalf("getAlias (off): %v", err)
	}
	t.Setenv(provenswitch.Env, "1")
	on, err := getAlias(context.Background(), zap.NewNop(), opts, &config.Config{})
	if err != nil {
		t.Fatalf("getAlias (on): %v", err)
	}
	if strings.Replace(on, flag, "", 1) != off {
		t.Fatalf("getAlias varied across calls beyond %q:\noff: %s\non:  %s", flag, off, on)
	}
}

// GenerateDockerEnvs and getAlias must quote env values through aliasWord so
// container paths containing single quotes, spaces, or shell metacharacters
// reach the keploy agent intact under both sh -c and shlex.Split (F5).
func TestGenerateDockerEnvs_QuotingRoundTripsOnUnixAndRefusesUnsafeOnWindows(t *testing.T) {
	unixValues := []string{
		"/src/it's app",
		`/workspace/my dir/sub's "project"`,
		"/src/$HOME/$(id)/`uname`",
		"/src/a;b|c&d>e<f",
		`/src/back\slash`,
		"/src/line\nbreak",
	}

	sh, shErr := exec.LookPath("sh")
	for _, val := range unixValues {
		cfg := DockerConfigStruct{Envs: map[string]string{"KEPLOY_MOCK_PROJECT": val}}
		for _, goos := range []string{"linux", "darwin"} {
			got, err := generateDockerEnvsForOS(goos, cfg)
			if err != nil {
				t.Fatalf("generateDockerEnvsForOS(%s, %q): %v", goos, val, err)
			}
			if goos == runtime.GOOS {
				if direct, err := GenerateDockerEnvs(cfg); direct != got || err != nil {
					t.Errorf("GenerateDockerEnvs(%q) = (%q, %v), want %q", val, direct, err, got)
				}
			}
			words, err := shlex.Split(got)
			if err != nil {
				t.Fatalf("shlex.Split(%q) for %s %q: %v", got, goos, val, err)
			}
			wantWords := []string{"-e", "KEPLOY_MOCK_PROJECT=" + val}
			if !slices.Equal(words, wantWords) {
				t.Errorf("%s shlex.Split(%q) = %q, want %q", goos, got, words, wantWords)
			}
			if runtime.GOOS != "windows" && shErr == nil {
				out, err := exec.Command(sh, "-c", `printf '%s\0' `+got).Output()
				if err != nil {
					t.Fatalf("%s sh -c printf %q: %v", goos, got, err)
				}
				shWords := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
				if !slices.Equal(shWords, wantWords) {
					t.Errorf("%s sh -c(%q) = %q, want %q", goos, got, shWords, wantWords)
				}
			}
		}
	}

	// On Windows, clean paths pass through as -e KEY=VALUE, while spaces, tabs,
	// double quotes, and cmd.exe operators are refused so util_windows.go's
	// space-split + cmd.exe /C never emits a broken agent command.
	cleanWin, err := generateDockerEnvsForOS("windows", DockerConfigStruct{
		Envs: map[string]string{"KEPLOY_MOCK_PROJECT": "/src/orders"},
	})
	if err != nil || cleanWin != "-e KEPLOY_MOCK_PROJECT=/src/orders" {
		t.Fatalf("windows clean env = (%q, %v), want (-e KEPLOY_MOCK_PROJECT=/src/orders, nil)", cleanWin, err)
	}
	for _, bad := range []string{
		"/src/my app",
		"/src/my\tapp",
		`/src/"app"`,
		"/src/a&b",
		"/src/a|b",
		"/src/%TEMP%",
		"/src/a\nb",
	} {
		if got, err := generateDockerEnvsForOS("windows", DockerConfigStruct{
			Envs: map[string]string{"KEPLOY_MOCK_PROJECT": bad},
		}); err == nil {
			t.Errorf("windows generateDockerEnvsForOS(%q) = %q, want refusal error", bad, got)
		}
	}

	// Invalid env key names are refused on every OS: anything but a portable
	// env name, including shapes a character denylist would let through (a
	// leading # comments out the rest of the alias under sh, * globs, ~
	// expands, { } brace-expands under macOS's bash-as-sh, ( ) is a syntax
	// error, a leading - is read by docker as a flag).
	for _, goos := range []string{"linux", "darwin", "windows"} {
		for _, badKey := range []string{
			"", "BAD KEY", "A=B", "A'B", "A;touch /tmp/pwned;B",
			"#X", "A(B", "A)B", "*", "A?", "A[B]", "~X", "A{B,C}", "A!B",
			"-e", "1A", "A.B", "A-B", "A\x00B", "Ä",
		} {
			if got, err := generateDockerEnvsForOS(goos, DockerConfigStruct{
				Envs: map[string]string{badKey: "/src/app"},
			}); err == nil {
				t.Errorf("%s generateDockerEnvsForOS(key=%q) = %q, want refusal error", goos, badKey, got)
			}
		}
		for _, goodKey := range []string{"A", "_A", "a_b", "KEPLOY_MOCK_PROJECT", "INSTALLATION_ID", "K1"} {
			if _, err := generateDockerEnvsForOS(goos, DockerConfigStruct{
				Envs: map[string]string{goodKey: "/src/app"},
			}); err != nil {
				t.Errorf("%s generateDockerEnvsForOS(key=%q): %v", goos, goodKey, err)
			}
		}
		// A NUL cannot reach a process as an argument or an env value: refused
		// with a reason rather than left for exec to fail on.
		if got, err := generateDockerEnvsForOS(goos, DockerConfigStruct{
			Envs: map[string]string{"KEPLOY_MOCK_PROJECT": "/src/a\x00b"},
		}); err == nil {
			t.Errorf("%s generateDockerEnvsForOS(NUL value) = %q, want refusal error", goos, got)
		}
	}

	// The exported entry point refuses what generateDockerEnvsForOS refuses:
	// no fallback rendering that hands the shell an unvalidated name or
	// cmd.exe a value it splits.
	for _, cfg := range []DockerConfigStruct{
		{Envs: map[string]string{"A;touch /tmp/pwned;B": "v"}},
		{Envs: map[string]string{"#X": "v"}},
	} {
		if got, err := GenerateDockerEnvs(cfg); err == nil {
			t.Errorf("GenerateDockerEnvs(%q) = %q, want refusal error", cfg.Envs, got)
		}
	}
}

// End-to-end getAlias check on Linux: a DockerConfig.Envs value holding a
// single quote and space reaches sh -c and shlex.Split as the exact -e word.
func TestGetAlias_DockerEnvSingleQuoteAndSpaceReachAgentAsGiven(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("getAlias linux arm only runs on linux")
	}
	prevEnvs := maps.Clone(DockerConfig.Envs)
	t.Cleanup(func() { DockerConfig.Envs = prevEnvs })

	const proj = `/src/it's my "app"`
	DockerConfig.Envs = map[string]string{"KEPLOY_MOCK_PROJECT": proj}

	alias, err := getAlias(context.Background(), zap.NewNop(), models.SetupOptions{
		KeployContainer: "keploy-test",
		AgentPort:       16789,
		ProxyPort:       16790,
		DnsPort:         16791,
		ClientNSPID:     4242,
		Mode:            models.MODE_RECORD,
	}, &config.Config{})
	if err != nil {
		t.Fatalf("getAlias: %v", err)
	}

	wantArg := "KEPLOY_MOCK_PROJECT=" + proj
	words, err := shlex.Split(alias)
	if err != nil {
		t.Fatalf("shlex.Split(alias): %v\nalias: %s", err, alias)
	}
	if !slices.Contains(words, wantArg) {
		t.Errorf("shlex.Split(alias) missing %q in %q", wantArg, words)
	}

	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("no sh: %v", err)
	}
	out, err := exec.Command(sh, "-c", `printf '%s\0' `+alias).Output()
	if err != nil {
		t.Fatalf("sh -c printf <alias>: %v", err)
	}
	shWords := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if !slices.Contains(shWords, wantArg) {
		t.Errorf("sh -c(alias) missing %q in %q", wantArg, shWords)
	}
}
