package utils

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestContainerNameFromDockerRun(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want string
	}{
		{"space form", "docker run --rm --name dedup-go-test dedup-go:latest", "dedup-go-test"},
		{"equals form", "docker run --name=my-app img", "my-app"},
		{"name mid-flags", "docker run -d --name x --network y img", "x"},
		{"no name", "docker run --rm img", ""},
		// A --name after the image belongs to the container's own command.
		{"name in the container command", "docker run --rm img --name worker", ""},
		{"name after end of options", "docker run --rm -- img --name worker", ""},
		{"run name before the container command's", "docker run --name app img --name worker", "app"},
		// An empty space-form value is not a value: keep scanning for a real one.
		{"empty space form then a real name", `docker run --name "" --name app img`, "app"},
		// An unmatched quote falls back to the whitespace split.
		{"unmatched quote falls back", "docker run --name app img echo it's", "app"},
		{"quoted value is decoded", "docker run --name 'app' img", "app"},
		{"empty", "", ""},
		// An option's value is no option.
		{"--name as another option's value", "docker run --label \"--name=foo\" --name app img", "app"},
		// The shell runs these, not keploy, so where docker run's options end
		// is not known: a --name that is not among those read is still found.
		{"options in a variable", "docker run $OPTS --name app img", "app"},
		{"options in a cmd.exe variable", "docker run %OPTS% --name app img", "app"},
		{"options from a command", "docker run --rm $(cat opts) --name app img", "app"},
		{"options from backticks", "docker run --rm `cat opts` --name=app img", "app"},
		{"command in an option's value", "docker run -e SHA=$(git rev-parse HEAD) --name app img", "app"},
		{"commands in --user", "docker run --user $(id -u):$(id -g) --name app img", "app"},
		{"options in braces", "docker run {--rm,-d} --name app img", "app"},
		{"redirect among the options", "docker run -d 2>/dev/null --name app img", "app"},
		{"Windows path ending in a backslash", `docker run -w C:\ --name app img`, "app"},
		{"second command names it", "docker run -d redis && docker run --name app img", "app"},
		{"second command after ;", "docker run -d redis; docker run --name app img", "app"},
		{"second command on its own line", "docker run -d redis\ndocker run --name app img", "app"},
		{"quoted name before an image in a variable", "docker run --name \"app\" $IMAGE --name worker", "app"},
		{"line break after the command", "docker run img --name worker\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ContainerNameFromDockerRun(tc.cmd); got != tc.want {
				t.Fatalf("ContainerNameFromDockerRun(%q) = %q, want %q", tc.cmd, got, tc.want)
			}
		})
	}
}

// GetAvailablePort must not hand back a port from the kernel's local port
// range.
//
// The oracle is read straight from /proc, NOT from ephemeralPortRange: using
// the production helper as its own oracle makes the test self-referential, and
// a helper that mis-reports the range (say 32768-40000) would then pass while
// handing out 40001-65534 — most of it inside the real range, i.e. exactly the
// bug this test exists to catch.
func TestGetAvailablePortAvoidsTheEphemeralRange(t *testing.T) {
	raw, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		t.Skipf("no ip_local_port_range on this platform (%v); GetAvailablePort "+
			"correctly falls back to :0 there and there is nothing to assert", err)
	}
	f := strings.Fields(string(raw))
	if len(f) != 2 {
		t.Fatalf("unexpected ip_local_port_range content %q", raw)
	}
	lo64, err1 := strconv.ParseUint(f[0], 10, 32)
	hi64, err2 := strconv.ParseUint(f[1], 10, 32)
	if err1 != nil || err2 != nil {
		t.Fatalf("unparseable ip_local_port_range %q", raw)
	}
	lo, hi := uint32(lo64), uint32(hi64)
	if hi >= 65535 {
		t.Skipf("kernel range reaches %d, leaving no space above it; the fallback is "+
			"correct here and there is nothing to assert", hi)
	}

	for i := 0; i < 50; i++ {
		port, err := GetAvailablePort()
		if err != nil {
			t.Fatalf("GetAvailablePort: %v", err)
		}
		if port == 0 {
			t.Fatal("GetAvailablePort returned port 0")
		}
		if port >= lo && port <= hi {
			t.Fatalf("GetAvailablePort returned %d, inside the kernel's local port range "+
				"%d-%d read from /proc: every other bind(0) allocator on the machine — a "+
				"second keploy process, Docker's host-port publisher — draws from there "+
				"and can take it before the agent binds", port, lo, hi)
		}
	}
}

// The returned port must be one the function VERIFIED, not merely a number in
// the right band.
//
// Asserting "the returned port is bindable" is not enough: on an idle box
// almost any port above the ephemeral range binds, so that assertion holds by
// luck even if the bindability probe is deleted entirely. Instead, hold a port
// with a real listener, put it at the bottom of the band, draw it, and require
// the function to pass over it. One port, the kernel's pick: not a block of
// ports above the range, which every process on the host draws from (another
// test binary's draws met at the first free port past such a block).
func TestGetAvailablePortSkipsPortsAlreadyHeld(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("hold a port: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	held := uint32(ln.Addr().(*net.TCPAddr).Port)

	if free, err := probePort(held, false); free || err != nil {
		t.Fatalf("probePort(%d) = %v, %v while this test listens on it; want false, nil", held, free, err)
	}

	defer func(r func() (uint32, uint32, bool)) { hostEphemeralRange = r }(hostEphemeralRange)
	hostEphemeralRange = func() (uint32, uint32, bool) { return 1024, held - 1, true }
	probed := drawsAndProbes(t, []uint32{0}, func(p uint32) (bool, error) { return probePort(p, false) }) // the draw lands on held, as does the scan's start
	port, err := GetAvailablePort()
	if err != nil {
		t.Fatalf("GetAvailablePort: %v", err)
	}
	if port == held || len(*probed) < 2 || (*probed)[0] != held || (*probed)[1] != held {
		t.Fatalf("GetAvailablePort returned %d after probing %v; want a port other than %d, "+
			"which THIS TEST holds and which the draw and the scan probed first: a "+
			"candidate not verified bindable hands callers ports already in use", port, *probed, held)
	}
}

// Successive callers must not all be handed the SAME port.
//
// Scanning upward from a fixed floor returns the lowest free port every time,
// so two keploy processes started moments apart — the ordinary CI pattern —
// are handed an identical number, each having verified it free. Whichever
// binds second loses, and the agent's bind retry cannot recover because the
// winner is a live holder, not a departing one.
//
// Sequential rather than concurrent: concurrent callers are separated anyway
// by the brief hold of the verification listener, so a concurrent test passes
// even with a fixed floor and proves nothing.
func TestGetAvailablePortDoesNotHandEveryCallerTheSamePort(t *testing.T) {
	const n = 12
	seen := map[uint32]int{}
	for i := 0; i < n; i++ {
		p, err := GetAvailablePort()
		if err != nil {
			t.Fatalf("GetAvailablePort: %v", err)
		}
		seen[p]++
	}
	if len(seen) < 2 {
		t.Fatalf("%d successive calls returned %d distinct port(s): candidates are not "+
			"randomised, so keploy processes started moments apart are handed the same "+
			"port and one of them fails to bind", n, len(seen))
	}
}

func TestEphemeralPortRangeIsSane(t *testing.T) {
	lo, hi, known := ephemeralPortRange()
	if !known {
		// Correct on any platform without ip_local_port_range. It MUST report
		// unknown rather than guessing: macOS and Windows both default to
		// 49152-65535, so assuming the Linux range would allocate entirely
		// inside the real ephemeral range there.
		if lo != 0 || hi != 0 {
			t.Fatalf("unknown range still reported %d-%d; callers must not act on it", lo, hi)
		}
		return
	}
	if lo == 0 || hi == 0 || hi < lo || hi > 65535 {
		t.Fatalf("ephemeralPortRange returned %d-%d, want a sane range", lo, hi)
	}
}

// The fallback branches are unreachable on a normal Linux box — the /proc read
// always succeeds — so they are tested through the pure parser instead. Without
// this, a broken default would be dead code that no test can reach.
func TestParseEphemeralPortRange(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		lo, hi uint32
	}{
		{"normal", "32768\t60999\n", 32768, 60999},
		{"widened", "1024 65000\n", 1024, 65000},
		{"one field", "32768\n", defaultEphemeralLo, defaultEphemeralHi},
		{"three fields", "1 2 3\n", defaultEphemeralLo, defaultEphemeralHi},
		{"empty", "", defaultEphemeralLo, defaultEphemeralHi},
		{"non-numeric", "lo hi\n", defaultEphemeralLo, defaultEphemeralHi},
		{"inverted", "60999 32768\n", defaultEphemeralLo, defaultEphemeralHi},
		{"zero low", "0 60999\n", defaultEphemeralLo, defaultEphemeralHi},
		{"out of range high", "32768 70000\n", defaultEphemeralLo, defaultEphemeralHi},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lo, hi, ok := parseEphemeralPortRange(tc.in)
			if !ok {
				t.Fatal("parseEphemeralPortRange reported unknown; it is only called " +
					"when the file was read, so it must always resolve to a range")
			}
			if lo != tc.lo || hi != tc.hi {
				t.Fatalf("parseEphemeralPortRange(%q) = %d-%d, want %d-%d", tc.in, lo, hi, tc.lo, tc.hi)
			}
		})
	}

	// The Linux default must leave usable space above it, or GetAvailablePort
	// has nowhere to draw from on a host whose file is malformed and silently
	// falls back to the racy :0 path. This constrains the LINUX default only —
	// unknown platforms report known=false and fall back deliberately.
	if defaultEphemeralHi >= 65535 {
		t.Fatalf("Linux default high-water mark %d leaves no room above it",
			defaultEphemeralHi)
	}
}

// The agent, proxy and DNS ports are all allocated before ANY of them is bound,
// so a later draw can legitimately return a port an earlier one already
// claimed — isPortAvailable says yes, because nothing is listening on it yet.
// Narrowing allocation to above the ephemeral range shrinks the pool and makes
// that coincidence correspondingly more likely.
func TestEnsureAvailablePortsHonoursTheExclusionSet(t *testing.T) {
	// A port that IS free: without the exclusion set it is returned unchanged.
	// This test holds it from the kernel's pick on, so that no other process
	// takes it before the check, and the check's probe says it is free
	// (EnsureFreePort).
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("hold a free port: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	free := uint32(ln.Addr().(*net.TCPAddr).Port)
	isFree := func(port uint32) bool { return port == free }

	if got, err := EnsureFreePort(isFree, free); err != nil || got != free {
		t.Fatalf("precondition: a free port must be returned unchanged, got %d (%v)", got, err)
	}

	got, err := EnsureFreePort(isFree, free, free)
	if err != nil {
		t.Fatalf("EnsureAvailablePorts: %v", err)
	}
	if got == free {
		t.Fatalf("EnsureAvailablePorts returned %d, which the caller had already claimed: "+
			"nothing is bound to it yet, so isPortAvailable says free and two subsystems "+
			"end up racing for the same port", got)
	}
}

// EnsureAvailablePorts is EnsureFreePort with a TCP probe listener on the port:
// a port this test holds is taken, and another is drawn in its place.
func TestEnsureAvailablePortsMovesOffAHeldPort(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("hold a free port: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	held := uint32(ln.Addr().(*net.TCPAddr).Port)
	if got, err := EnsureAvailablePorts(held); err != nil || got == held || got == 0 {
		t.Fatalf("EnsureAvailablePorts(%d) = %d, %v while this test holds it; want another port", held, got, err)
	}
}

// A platform without ip_local_port_range must report UNKNOWN, not guess.
//
// This is the branch that decides whether the allocator acts at all, and on
// Linux the read always succeeds so it is dead code no ordinary test reaches.
// Guessing the Linux range there is actively harmful: macOS and Windows both
// default to 49152-65535, so 61000-65534 would be entirely INSIDE their real
// ephemeral range while shrinking the pool from 16384 to 4535 — strictly worse
// than the plain :0 the fallback gives them.
func TestEphemeralPortRangeReportsUnknownWhenUnreadable(t *testing.T) {
	lo, hi, known := ephemeralPortRangeFrom(func(string) ([]byte, error) {
		return nil, os.ErrNotExist
	})
	if known {
		t.Fatalf("reported a known range %d-%d on a platform with no "+
			"ip_local_port_range; GetAvailablePort would then allocate from a band that "+
			"is inside the real ephemeral range on macOS and Windows", lo, hi)
	}
	if lo != 0 || hi != 0 {
		t.Fatalf("unknown range still returned %d-%d; callers must not act on it", lo, hi)
	}

	// A readable-but-malformed file is a different case: the platform IS Linux,
	// so the documented default is the right answer.
	lo, hi, known = ephemeralPortRangeFrom(func(string) ([]byte, error) {
		return []byte("garbage\n"), nil
	})
	if !known || lo != defaultEphemeralLo || hi != defaultEphemeralHi {
		t.Fatalf("malformed content gave %d-%d known=%v, want the Linux default %d-%d known=true",
			lo, hi, known, defaultEphemeralLo, defaultEphemeralHi)
	}
}

func TestNetworkNameFromDockerRun(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want string
	}{
		{"space form", "docker run --name app --network keploy-network img", "keploy-network"},
		{"equals form", "docker run --name=app --network=keploy-network img", "keploy-network"},
		{"net alias, space form", "docker run --net keploy-network img", "keploy-network"},
		{"net alias, equals form", "docker run --net=keploy-network img", "keploy-network"},
		{"no network", "docker run --name app img", ""},
		// A --network after the image belongs to the container's own command.
		{"network in the container command", "docker run --name app img --network host", ""},
		{"net in the container command", "docker run --name app img --net=host", ""},
		{"network after options in a variable", "docker run $OPTS --network mynet img", "mynet"},
		{"network after a command in a value", "docker run --name app -e D=`date +%s` --network mynet img", "mynet"},
		// An empty "--flag=" must not be taken as the value and stop the scan.
		{"empty equals then a real flag", "docker run --net= --network mynet img", "mynet"},
		{"flag with no value", "docker run --network", ""},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NetworkNameFromDockerRun(tc.cmd); got != tc.want {
				t.Fatalf("NetworkNameFromDockerRun(%q) = %q, want %q", tc.cmd, got, tc.want)
			}
		})
	}
}

// uniqueProcessGroups returns each process's group, as read, once: the
// interrupt signals groups, and a group signalled twice is waited on twice.
func TestUniqueProcessGroups(t *testing.T) {
	groups := map[int]int{10: 10, 11: 10, 12: 12, 13: 10}
	got, err := uniqueProcessGroups([]int{11, 12, 13, 10}, func(pid int) (int, error) { return groups[pid], nil })
	if err != nil || fmt.Sprint(got) != "[10 12]" {
		t.Fatalf("uniqueProcessGroups = %v, %v; want [10 12]", got, err)
	}
	failed := fmt.Errorf("process 12 is not in the process table")
	if _, err := uniqueProcessGroups([]int{10, 12}, func(pid int) (int, error) {
		if pid == 12 {
			return 0, failed
		}
		return groups[pid], nil
	}); err != failed {
		t.Fatalf("uniqueProcessGroups with an unreadable group returned %v, want %v", err, failed)
	}
}

// The shell runs `docker  run` and `docker<TAB>run` as `docker run`, so the
// kind is the same.
func TestFindDockerCmdReadsWordsNotSpacing(t *testing.T) {
	for cmd, want := range map[string]CmdType{
		"docker  run --name app img":     DockerRun,
		"docker\trun --name app img":     DockerRun,
		"  sudo   docker   compose  up ": DockerCompose,
		"podman\n run app":               DockerRun,
		"docker  start -a app":           DockerStart,
		"python app.py":                  Native,
	} {
		if got := FindDockerCmd(cmd); got != want {
			t.Errorf("FindDockerCmd(%q) = %q, want %q", cmd, got, want)
		}
	}
}

func TestFindDockerCmdSkipsLeadingEnvAssignments(t *testing.T) {
	t.Setenv("C", "true")
	for cmd, want := range map[string]CmdType{
		"COMPOSE_COMPATIBILITY=true docker compose up":            DockerCompose,
		"COMPOSE_COMPATIBILITY=$C docker compose up":              DockerCompose,
		`APP_CONTAINER="my app" docker compose -f compose.yml up`: DockerCompose,
		"A=1 B='two words' docker-compose up":                     DockerCompose,
		"COMPOSE_FILE=prod.yml docker compose up":                 DockerCompose,
		`DB_PASS="secret$" docker compose up`:                     DockerCompose,
		"COMPOSE_PROJECT_NAME=p sudo docker compose up":           Native,
		"env FOO=bar docker compose up":                           Native,
		"FOO=bar; docker compose up":                              Native,
		"FOO=bar && docker compose up":                            Native,
		"FOO=bar\ndocker compose up":                              Native,
		`'FOO=bar' docker compose up`:                             Native,
		"1FOO=bar docker compose up":                              Native,
		`FOO="unclosed docker compose up`:                         Native,
		"FOO=bar":                                                 Native,
		"FOO=bar docker run --name app img":                       Native,
		"APP_CONTAINER=$(whoami) docker compose up":               Native,
		"APP_CONTAINER=`whoami` docker compose up":                Native,
	} {
		if got := FindDockerCmd(cmd); got != want {
			t.Errorf("FindDockerCmd(%q) = %q, want %q", cmd, got, want)
		}
	}
}

func TestLeadingEnvAssignmentsExpansionAndRefusal(t *testing.T) {
	t.Setenv("C", "true")
	t.Setenv("PREFIX", "stage")
	t.Setenv("EMPTY_VAR", "")
	t.Setenv("HOME", "/home/tester")

	for _, tc := range []struct {
		cmd      string
		wantKey  string
		wantVal  string
		wantErr  bool
		wantRest string
	}{
		{"COMPOSE_COMPATIBILITY=$C docker compose up", "COMPOSE_COMPATIBILITY", "true", false, "docker compose up"},
		{`COMPOSE_COMPATIBILITY="$C" docker compose up`, "COMPOSE_COMPATIBILITY", "true", false, "docker compose up"},
		{"A=1 B=$A docker compose up", "B", "1", false, "docker compose up"},
		{"C=false COMPOSE_COMPATIBILITY=$C docker compose up", "COMPOSE_COMPATIBILITY", "false", false, "docker compose up"},
		{"A=1 B=${A:-fallback} docker compose up", "B", "1", false, "docker compose up"},
		{`APP_CONTAINER="${PREFIX}-app" docker compose up`, "APP_CONTAINER", "stage-app", false, "docker compose up"},
		{`APP_CONTAINER="${UNSET_VAR:-fallback}-app" docker compose up`, "APP_CONTAINER", "fallback-app", false, "docker compose up"},
		{`APP_CONTAINER="${EMPTY_VAR:-fallback}-app" docker compose up`, "APP_CONTAINER", "fallback-app", false, "docker compose up"},
		{`APP_CONTAINER="${EMPTY_VAR-fallback}-app" docker compose up`, "APP_CONTAINER", "-app", false, "docker compose up"},
		{`APP_CONTAINER="${UNSET_VAR-fallback}-app" docker compose up`, "APP_CONTAINER", "fallback-app", false, "docker compose up"},
		{`APP_CONTAINER='$C' docker compose up`, "APP_CONTAINER", "$C", false, "docker compose up"},
		{`APP_CONTAINER="\$C" docker compose up`, "APP_CONTAINER", "$C", false, "docker compose up"},
		{`APP_CONTAINER='` + "`cmd`" + `' docker compose up`, "APP_CONTAINER", "`cmd`", false, "docker compose up"},
		{"X=~/f docker compose up", "X", "/home/tester/f", false, "docker compose up"},
		{"X=~/a:~/b docker compose up", "X", "/home/tester/a:/home/tester/b", false, "docker compose up"},
		{"X=~ docker compose up", "X", "/home/tester", false, "docker compose up"},
		{`X="~/f" docker compose up`, "X", "~/f", false, "docker compose up"},
		{`X="foo$" docker compose up`, "X", "foo$", false, "docker compose up"},
		{`X="foo$'bar" docker compose up`, "X", "foo$'bar", false, "docker compose up"},
		{`X="${UNSET_VAR:-~/f}" docker compose up`, "X", "~/f", false, "docker compose up"},
		{`APP_CONTAINER=$(whoami) docker compose up`, "", "", true, "docker compose up"},
		{`APP_CONTAINER="$(whoami)" docker compose up`, "", "", true, "docker compose up"},
		{"APP_CONTAINER=`whoami` docker compose up", "", "", true, "docker compose up"},
		{"APP_CONTAINER=\"`whoami`\" docker compose up", "", "", true, "docker compose up"},
		{`APP_CONTAINER=${PREFIX:+alt} docker compose up`, "", "", true, "docker compose up"},
		{`APP_CONTAINER=${UNCLOSED docker compose up`, "", "", true, ""},
		{`X=${UNSET_VAR:-"a b"} docker compose up`, "", "", true, "docker compose up"},
		{`X=${UNSET_VAR:-'q'} docker compose up`, "", "", true, "docker compose up"},
		{`X=${UNSET_VAR:-a\}b} docker compose up`, "", "", true, "docker compose up"},
		{`X=${UNSET_VAR:-~/f} docker compose up`, "", "", true, "docker compose up"},
		{`X=${UNSET_VAR-~} docker compose up`, "", "", true, "docker compose up"},
		{`X=${UNSET_VAR:-~root/f} docker compose up`, "", "", true, "docker compose up"},
		{`X=${UNSET_VAR:-a:~/f} docker compose up`, "", "", true, "docker compose up"},
		{`X=$'ab' docker compose up`, "", "", true, "docker compose up"},
		{`X=$"ab" docker compose up`, "", "", true, "docker compose up"},
		{`X=$[2+3] docker compose up`, "", "", true, "docker compose up"},
		{`X="$[2+3]" docker compose up`, "", "", true, "docker compose up"},
		{"X=~alice/f docker compose up", "", "", true, "docker compose up"},
	} {
		env, rest, err := LeadingEnvAssignments(tc.cmd)
		if rest != tc.wantRest {
			t.Errorf("LeadingEnvAssignments(%q) rest = %q, want %q", tc.cmd, rest, tc.wantRest)
		}
		if tc.wantErr {
			if !errors.Is(err, ErrUnsupportedInlineEnvExpansion) {
				t.Errorf("LeadingEnvAssignments(%q) = %v, %v; want ErrUnsupportedInlineEnvExpansion", tc.cmd, env, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("LeadingEnvAssignments(%q) unexpected error: %v", tc.cmd, err)
			continue
		}
		if got := env[tc.wantKey]; got != tc.wantVal {
			t.Errorf("LeadingEnvAssignments(%q)[%q] = %q, want %q", tc.cmd, tc.wantKey, got, tc.wantVal)
		}
	}
}

// keploy's flags for the container go right after its engine's run
// subcommand, wherever that is.
func TestRunSubcommandEnd(t *testing.T) {
	for cmd, want := range map[string]string{
		"docker run img":                            "docker run",
		"sudo docker run img":                       "sudo docker run",
		"docker container run img":                  "docker container run",
		"sudo -u docker docker run img":             "sudo -u docker docker run",
		"DOCKER_CONFIG=/srv/docker docker run img":  "DOCKER_CONFIG=/srv/docker docker run",
		"/run/current-system/sw/bin/docker run img": "/run/current-system/sw/bin/docker run",
		"docker pull img && docker run img":         "docker pull img && docker run",
		"podman\n  run img":                         "podman\n  run",
		`C:\Docker\docker.exe run img`:              `C:\Docker\docker.exe run`,
		"docker start -a app":                       "",
		"docker --log-level debug run img":          "",
		"./run.sh":                                  "",
	} {
		at := RunSubcommandEnd(cmd)
		got := ""
		if at >= 0 {
			got = cmd[:at]
		}
		if got != want {
			t.Errorf("RunSubcommandEnd(%q) ends after %q, want after %q", cmd, got, want)
		}
	}
}

// A release lookup that GitHub did not answer with a release is an error, not
// an empty release: a rate-limited answer decoded to a tag of "", which read
// as a newer version than the running one, and the update went ahead.
func TestGetGitHubRelease_RefusesAnythingButARelease(t *testing.T) {
	for name, answer := range map[string]func(http.ResponseWriter){
		"rate limited": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
		},
		"no tag": func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"body":"notes"}`)) },
		"an error that looks like a release": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"tag_name":"v9.9.9"}`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { answer(w) }))
			defer srv.Close()
			if got, err := getGitHubRelease(context.Background(), zap.NewNop(), srv.URL); err == nil {
				t.Errorf("getGitHubRelease = %+v; want an error", got)
			}
		})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v3.6.200","assets":[{"name":"keploy_linux_amd64.tar.gz","digest":"sha256:ab"}]}`))
	}))
	defer srv.Close()
	got, err := getGitHubRelease(context.Background(), zap.NewNop(), srv.URL)
	if err != nil || got.TagName != "v3.6.200" || len(got.Assets) != 1 || got.Assets[0].Digest != "sha256:ab" {
		t.Errorf("getGitHubRelease = %+v, %v; want the release with its asset digest", got, err)
	}
}

func TestMakeDirectory(t *testing.T) {
	if runtime.GOOS != "windows" {
		oldMask := SetUmask()
		defer RestoreUmask(oldMask)
	}
	base := t.TempDir()
	parent := filepath.Join(base, "testdir")
	dir := filepath.Join(parent, "nested")
	if err := makeDirectory(dir); err != nil {
		t.Fatalf("makeDirectory failed: %v", err)
	}
	for _, p := range []string{parent, dir} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat on created directory %q failed: %v", p, err)
		}
		if !info.IsDir() {
			t.Fatalf("expected directory at %q, got file", p)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
			t.Errorf("makeDirectory(%q) mode = %o, want 0o755", p, info.Mode().Perm())
		}
	}
}

func TestMkdirAllForUser_EdgeCases(t *testing.T) {
	t.Run("empty path returns error", func(t *testing.T) {
		if err := MkdirAllForUser(zap.NewNop(), "", 0o755); err == nil {
			t.Fatal("MkdirAllForUser(\"\") succeeded; want error")
		}
	})

	t.Run("pre-existing directory preserves mode", func(t *testing.T) {
		existing := filepath.Join(t.TempDir(), "existing")
		if err := os.Mkdir(existing, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := MkdirAllForUser(zap.NewNop(), existing, 0o755); err != nil {
			t.Fatalf("MkdirAllForUser on existing dir failed: %v", err)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(existing)
			if err != nil {
				t.Fatalf("stat: %v", err)
			}
			if got := info.Mode().Perm(); got != 0o700 {
				t.Errorf("existing dir mode = %o, want 0o700 preserved", got)
			}
		}
	})

	t.Run("existing regular file at target or ancestor returns error", func(t *testing.T) {
		base := t.TempDir()
		filePath := filepath.Join(base, "regular-file")
		if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
			t.Fatalf("write file: %v", err)
		}
		if err := MkdirAllForUser(zap.NewNop(), filePath, 0o755); err == nil {
			t.Error("MkdirAllForUser on existing file succeeded; want error")
		}
		if err := MkdirAllForUser(zap.NewNop(), filepath.Join(filePath, "child"), 0o755); err == nil {
			t.Error("MkdirAllForUser beneath existing file succeeded; want error")
		}
	})

	t.Run("symlink escaping base directory is refused", func(t *testing.T) {
		base := t.TempDir()
		outside := t.TempDir()
		work := filepath.Join(base, "work")
		if err := os.MkdirAll(work, 0o755); err != nil {
			t.Fatalf("mkdir work: %v", err)
		}
		link := filepath.Join(work, "target")
		if err := os.Symlink(outside, link); err != nil {
			t.Skipf("cannot create symlink: %v", err)
		}
		t.Chdir(work)
		if err := MkdirAllForUser(zap.NewNop(), filepath.Join("target", "site", "keployE2E"), 0o755); err == nil {
			t.Fatal("MkdirAllForUser followed escaping symlink; want error")
		}
		if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
			t.Fatalf("escaping symlink created entries outside base: %v (err=%v)", entries, err)
		}
	})

	t.Run("existing child beneath read-only parent succeeds", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("read-only parent permission test requires non-root POSIX")
		}
		parent := filepath.Join(t.TempDir(), "ro-parent")
		child := filepath.Join(parent, "existing-child")
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatalf("mkdir child: %v", err)
		}
		if err := os.Chmod(parent, 0o555); err != nil {
			t.Fatalf("chmod parent: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
		if err := MkdirAllForUser(zap.NewNop(), child, 0o755); err != nil {
			t.Fatalf("MkdirAllForUser on existing child under read-only parent failed: %v", err)
		}
	})
}

func TestReplaceHost(t *testing.T) {
	cases := []struct {
		name       string
		currentURL string
		ipAddress  string
		want       string
		wantErr    bool
	}{
		{
			name:       "valid http URL",
			currentURL: "http://example.com/api/v1",
			ipAddress:  "192.168.1.100",
			want:       "http://192.168.1.100/api/v1",
			wantErr:    false,
		},
		{
			name:       "valid http URL with port",
			currentURL: "http://example.com:8080/api/v1",
			ipAddress:  "10.0.0.1",
			want:       "http://10.0.0.1:8080/api/v1",
			wantErr:    false,
		},
		{
			name:       "empty ip address",
			currentURL: "http://example.com/api/v1",
			ipAddress:  "",
			want:       "http://example.com/api/v1",
			wantErr:    true,
		},
		{
			name:       "invalid URL",
			currentURL: "://invalid-url",
			ipAddress:  "10.0.0.1",
			want:       "://invalid-url",
			wantErr:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReplaceHost(tc.currentURL, tc.ipAddress)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ReplaceHost(%q, %q) error = %v, wantErr = %v", tc.currentURL, tc.ipAddress, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("ReplaceHost(%q, %q) = %q, want %q", tc.currentURL, tc.ipAddress, got, tc.want)
			}
		})
	}
}

func TestReplaceGrpcHost(t *testing.T) {
	cases := []struct {
		name      string
		authority string
		ipAddress string
		want      string
		wantErr   bool
	}{
		{
			name:      "valid authority with hostname",
			authority: "localhost:50051",
			ipAddress: "127.0.0.1",
			want:      "127.0.0.1:50051",
			wantErr:   false,
		},
		{
			name:      "valid authority with ipv6",
			authority: "[::1]:50051",
			ipAddress: "10.0.0.1",
			want:      "10.0.0.1:50051",
			wantErr:   false,
		},
		{
			name:      "empty ip address",
			authority: "localhost:50051",
			ipAddress: "",
			want:      "localhost:50051",
			wantErr:   true,
		},
		{
			name:      "invalid authority format",
			authority: "[fd00::1",
			ipAddress: "127.0.0.1",
			want:      "[fd00::1",
			wantErr:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReplaceGrpcHost(tc.authority, tc.ipAddress)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ReplaceGrpcHost(%q, %q) error = %v, wantErr = %v", tc.authority, tc.ipAddress, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("ReplaceGrpcHost(%q, %q) = %q, want %q", tc.authority, tc.ipAddress, got, tc.want)
			}
		})
	}
}

func TestReplaceGrpcPort(t *testing.T) {
	cases := []struct {
		name      string
		authority string
		port      string
		want      string
		wantErr   bool
	}{
		{
			name:      "authority with port",
			authority: "localhost:50051",
			port:      "9090",
			want:      "localhost:9090",
			wantErr:   false,
		},
		{
			name:      "authority without port fallback",
			authority: "localhost",
			port:      "9090",
			want:      "localhost:9090",
			wantErr:   false,
		},
		{
			name:      "empty port",
			authority: "localhost:50051",
			port:      "",
			want:      "localhost:50051",
			wantErr:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReplaceGrpcPort(tc.authority, tc.port)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ReplaceGrpcPort(%q, %q) error = %v, wantErr = %v", tc.authority, tc.port, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("ReplaceGrpcPort(%q, %q) = %q, want %q", tc.authority, tc.port, got, tc.want)
			}
		})
	}
}

func TestReplaceBaseURL(t *testing.T) {
	cases := []struct {
		name       string
		currentURL string
		baseURL    string
		want       string
		wantErr    bool
	}{
		{
			name:       "valid baseURL replacement",
			currentURL: "http://old-domain.com:8080/api/v1/resource?id=123",
			baseURL:    "https://new-domain.com:9000",
			want:       "https://new-domain.com:9000/api/v1/resource?id=123",
			wantErr:    false,
		},
		{
			name:       "empty baseURL",
			currentURL: "http://old-domain.com/api",
			baseURL:    "",
			want:       "http://old-domain.com/api",
			wantErr:    true,
		},
		{
			name:       "invalid currentURL",
			currentURL: "://invalid-url",
			baseURL:    "http://new-domain.com",
			want:       "://invalid-url",
			wantErr:    true,
		},
		{
			name:       "invalid baseURL",
			currentURL: "http://old-domain.com/api",
			baseURL:    "://invalid-base",
			want:       "http://old-domain.com/api",
			wantErr:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReplaceBaseURL(tc.currentURL, tc.baseURL)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ReplaceBaseURL(%q, %q) error = %v, wantErr = %v", tc.currentURL, tc.baseURL, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("ReplaceBaseURL(%q, %q) = %q, want %q", tc.currentURL, tc.baseURL, got, tc.want)
			}
		})
	}
}

func TestReplacePort(t *testing.T) {
	cases := []struct {
		name       string
		currentURL string
		port       string
		want       string
		wantErr    bool
	}{
		{
			name:       "URL without port",
			currentURL: "http://example.com/api",
			port:       "8080",
			want:       "http://example.com:8080/api",
			wantErr:    false,
		},
		{
			name:       "URL with existing port",
			currentURL: "http://example.com:8080/api",
			port:       "9090",
			want:       "http://example.com:9090/api",
			wantErr:    false,
		},
		{
			name:       "empty port",
			currentURL: "http://example.com/api",
			port:       "",
			want:       "http://example.com/api",
			wantErr:    true,
		},
		{
			name:       "invalid URL",
			currentURL: "://invalid-url",
			port:       "8080",
			want:       "://invalid-url",
			wantErr:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReplacePort(tc.currentURL, tc.port)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ReplacePort(%q, %q) error = %v, wantErr = %v", tc.currentURL, tc.port, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("ReplacePort(%q, %q) = %q, want %q", tc.currentURL, tc.port, got, tc.want)
			}
		})
	}
}

func TestKeys(t *testing.T) {
	m := map[string][]string{
		"header-a": {"val1", "val2"},
		"header-b": {"val3"},
		"header-c": {},
	}
	got := Keys(m)
	sort.Strings(got)
	want := []string{"header-a", "header-b", "header-c"}
	if len(got) != len(want) {
		t.Fatalf("Keys() returned %d keys, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Keys()[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	emptyGot := Keys(nil)
	if len(emptyGot) != 0 {
		t.Errorf("Keys(nil) = %v, want empty slice", emptyGot)
	}
}

func TestIsDockerCmdAndHasUserCommand(t *testing.T) {
	cases := []struct {
		name       string
		kind       CmdType
		isDocker   bool
		hasUserCmd bool
	}{
		{"docker-run", DockerRun, true, true},
		{"docker-start", DockerStart, true, true},
		{"docker-compose", DockerCompose, true, true},
		{"from-container", FromContainer, true, false},
		{"native", Native, false, true},
		{"empty", Empty, false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsDockerCmd(tc.kind); got != tc.isDocker {
				t.Errorf("IsDockerCmd(%q) = %v, want %v", tc.kind, got, tc.isDocker)
			}
			if got := HasUserCommand(tc.kind); got != tc.hasUserCmd {
				t.Errorf("HasUserCommand(%q) = %v, want %v", tc.kind, got, tc.hasUserCmd)
			}
		})
	}
}

func TestHash(t *testing.T) {
	emptyHash := Hash([]byte(""))
	wantEmpty := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if emptyHash != wantEmpty {
		t.Errorf("Hash(\"\") = %q, want %q", emptyHash, wantEmpty)
	}

	dataHash := Hash([]byte("keploy"))
	wantKeploy := "787009cfb43f5e53579a025af080167b9b32519140d8b42c48d32cee7a9baf3a"
	if dataHash != wantKeploy {
		t.Errorf("Hash(\"keploy\") = %q, want %q", dataHash, wantKeploy)
	}
}

func TestTrimSpaces(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "trims spaces around equal and comma",
			input: "foo = bar , baz = qux",
			want:  "foo=bar,baz=qux",
		},
		{
			name:  "respects escaped comma",
			input: "foo\\, bar = 1",
			want:  "foo\\, bar=1",
		},
		{
			name:  "respects escaped equal",
			input: "foo\\= bar = 1",
			want:  "foo\\= bar=1",
		},
		{
			name:  "handles already trimmed string",
			input: "a=1,b=2",
			want:  "a=1,b=2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := TrimSpaces(tc.input); got != tc.want {
				t.Errorf("TrimSpaces(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestParseMetadata(t *testing.T) {
	t.Run("empty string returns nil", func(t *testing.T) {
		m, err := ParseMetadata("")
		if err != nil || m != nil {
			t.Fatalf("ParseMetadata(\"\") = %v, %v; want nil, nil", m, err)
		}
	})

	t.Run("valid key-value string parses into map", func(t *testing.T) {
		m, err := ParseMetadata("name=keploy,env=test")
		if err != nil {
			t.Fatalf("ParseMetadata failed: %v", err)
		}
		if len(m) != 2 || m["name"] != "keploy" || m["env"] != "test" {
			t.Errorf("ParseMetadata returned unexpected map: %v", m)
		}
	})

	t.Run("invalid syntax returns error", func(t *testing.T) {
		if m, err := ParseMetadata("invalid[unclosed=1"); err == nil {
			t.Errorf("ParseMetadata invalid syntax = %v, nil; want error", m)
		}
	})
}

func TestExtractFlagsFromArgs(t *testing.T) {
	t.Run("ExtractCmdTypeFromArgs", func(t *testing.T) {
		cases := []struct {
			args []string
			want string
		}{
			{[]string{"keploy", "record", "--cmd-type", "Docker"}, "docker"},
			{[]string{"keploy", "record", "--cmdType=DOCKER"}, "docker"},
			{[]string{"keploy", "record", "--cmd-type", "Native"}, "native"},
			{[]string{"keploy", "record", "--cmd-type", "Docker", "--cmd-type", "Native"}, "native"},
			{[]string{"keploy", "record", "--cmd-type"}, ""},
			{[]string{"keploy", "record"}, ""},
			{[]string{"keploy", "record", "--", "--cmd-type", "Docker"}, ""},
		}
		for _, tc := range cases {
			if got := ExtractCmdTypeFromArgs(tc.args); got != tc.want {
				t.Errorf("ExtractCmdTypeFromArgs(%v) = %q, want %q", tc.args, got, tc.want)
			}
		}
	})

	t.Run("ExtractFromContainerFromArgs", func(t *testing.T) {
		cases := []struct {
			args []string
			want string
		}{
			{[]string{"keploy", "record", "--from-container", "MyContainer"}, "MyContainer"},
			{[]string{"keploy", "record", "--fromContainer=App1"}, "App1"},
			{[]string{"keploy", "record"}, ""},
			{[]string{"keploy", "record", "--", "--from-container", "App1"}, ""},
		}
		for _, tc := range cases {
			if got := ExtractFromContainerFromArgs(tc.args); got != tc.want {
				t.Errorf("ExtractFromContainerFromArgs(%v) = %q, want %q", tc.args, got, tc.want)
			}
		}
	})
}

func TestIsXMLResponse(t *testing.T) {
	cases := []struct {
		name string
		resp *models.HTTPResp
		want bool
	}{
		{
			name: "nil response",
			resp: nil,
			want: false,
		},
		{
			name: "response with no headers",
			resp: &models.HTTPResp{},
			want: false,
		},
		{
			name: "response with application/xml",
			resp: &models.HTTPResp{
				Header: map[string]string{"Content-Type": "application/xml; charset=utf-8"},
			},
			want: true,
		},
		{
			name: "response with text/xml",
			resp: &models.HTTPResp{
				Header: map[string]string{"Content-Type": "text/xml"},
			},
			want: true,
		},
		{
			name: "response with application/json",
			resp: &models.HTTPResp{
				Header: map[string]string{"Content-Type": "application/json"},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsXMLResponse(tc.resp); got != tc.want {
				t.Errorf("IsXMLResponse() = %v, want %v", got, tc.want)
			}
		})
	}
}

// A replay's test host may be IPv6: a Kubernetes Pod IP is reported bare
// ("fd00::1"), and a host given next to a port comes bracketed ("[fd00::1]").
// An IPv6 host has to be bracketed in a URL; "http://fd00::1:8080/" is none
// (url.Parse: invalid port "::1:8080" after host), so before this every HTTP
// test of a replay against an IPv6 host failed before it was sent.
func TestReplaceHostBracketsAnIPv6Host(t *testing.T) {
	const rec = "http://localhost:8080/api/items?id=1"
	for _, c := range []struct{ url, ip, want string }{
		{rec, "fd00::1", "http://[fd00::1]:8080/api/items?id=1"},
		{rec, "[fd00::1]", "http://[fd00::1]:8080/api/items?id=1"},
		{rec, "::1", "http://[::1]:8080/api/items?id=1"},
		{rec, "::ffff:127.0.0.1", "http://[::ffff:127.0.0.1]:8080/api/items?id=1"},
		{rec, "fe80::1%eth0", "http://[fe80::1%25eth0]:8080/api/items?id=1"},
		{rec, "10.244.0.7", "http://10.244.0.7:8080/api/items?id=1"},
		{rec, "host.docker.internal", "http://host.docker.internal:8080/api/items?id=1"},
		{"http://example.com/api", "fd00::1", "http://[fd00::1]/api"},
		{"http://example.com/api", "10.244.0.7", "http://10.244.0.7/api"},
		// A URL recorded against an IPv6 host, replayed against IPv4: the old
		// text replace kept the brackets, and "[10.0.0.1]" is no URL host.
		{"http://[::1]:8080/x", "10.0.0.1", "http://10.0.0.1:8080/x"},
		{"http://[::1]:8080/x", "fd00::1", "http://[fd00::1]:8080/x"},
		// The same text replace kept them for a bracketed host
		// ("http://[[fd00::1]]:8080/x"), and for the default test host,
		// localhost ("http://[localhost]:8080/x"): every test recorded
		// against an IPv6 address failed its replay.
		{"http://[::1]:8080/x", "[fd00::1]", "http://[fd00::1]:8080/x"},
		{"http://[::1]:8080/x", "localhost", "http://localhost:8080/x"},
	} {
		got, err := ReplaceHost(c.url, c.ip)
		if err != nil || got != c.want {
			t.Errorf("ReplaceHost(%q, %q) = %q, %v; want %q", c.url, c.ip, got, err, c.want)
			continue
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Errorf("ReplaceHost(%q, %q) = %q, which is no URL: %v", c.url, c.ip, got, err)
			continue
		}
		if want := UnbracketHost(c.ip); u.Hostname() != want {
			t.Errorf("ReplaceHost(%q, %q) addresses %q, want %q", c.url, c.ip, u.Hostname(), want)
		}
	}
}

// A gRPC authority is host:port with no URL around it, and net.JoinHostPort
// brackets an IPv6 host: a bare one was right already, a bracketed one came
// out bracketed twice ("[[fd00::1]]:50051").
func TestReplaceGrpcHostTakesAnIPv6HostBareOrBracketed(t *testing.T) {
	for _, c := range []struct{ authority, ip, want string }{
		{"localhost:50051", "fd00::1", "[fd00::1]:50051"},
		{"localhost:50051", "[fd00::1]", "[fd00::1]:50051"},
		{"localhost:50051", "::1", "[::1]:50051"},
		{"localhost:50051", "[::1]", "[::1]:50051"},
		{"localhost:50051", "::ffff:127.0.0.1", "[::ffff:127.0.0.1]:50051"},
		{"[::1]:50051", "10.244.0.7", "10.244.0.7:50051"},
		{"localhost:50051", "10.244.0.7", "10.244.0.7:50051"},
	} {
		got, err := ReplaceGrpcHost(c.authority, c.ip)
		if err != nil || got != c.want {
			t.Errorf("ReplaceGrpcHost(%q, %q) = %q, %v; want %q", c.authority, c.ip, got, err, c.want)
		}
	}
}

// A recorded authority may have no port ("my-svc"). Its host is replaced all
// the same, and the test host comes back alone, an IPv6 one bracketed, for
// ResolveTestTarget to give its port. It was refused ("missing port in
// address") whatever the host, and a replay always has a test host
// (localhost by default), so every such gRPC test failed its replay.
func TestReplaceGrpcHostTakesAnAuthorityWithNoPort(t *testing.T) {
	for _, c := range []struct{ authority, ip, want string }{
		{"my-svc", "localhost", "localhost"},
		{"example.com", "10.244.0.7", "10.244.0.7"},
		{"10.0.0.5", "localhost", "localhost"},
		{"[fd00::1]", "localhost", "localhost"},
		{"[fd00::1]", "10.244.0.7", "10.244.0.7"},
		{"[fd00::1]", "fd00::2", "[fd00::2]"},
		{"my-svc", "fd00::2", "[fd00::2]"},
		{"my-svc", "[fd00::2]", "[fd00::2]"},
		{"my-svc", "::ffff:127.0.0.1", "[::ffff:127.0.0.1]"},
		{"fd00::1", "localhost", "localhost"},
	} {
		got, err := ReplaceGrpcHost(c.authority, c.ip)
		if err != nil || got != c.want {
			t.Errorf("ReplaceGrpcHost(%q, %q) = %q, %v; want %q", c.authority, c.ip, got, err, c.want)
		}
	}
	// An authority that is neither host:port nor a host alone is refused.
	for _, a := range []string{"[fd00::1", "a:b:c", "[fd00::1]x"} {
		if got, err := ReplaceGrpcHost(a, "localhost"); err == nil {
			t.Errorf("ReplaceGrpcHost(%q, localhost) = %q; want it refused", a, got)
		}
	}
}

// An authority with no port takes the new one as its port, an IPv6 host
// bracketed once whichever way it came.
func TestReplaceGrpcPortBracketsAnIPv6HostOnce(t *testing.T) {
	for _, c := range []struct{ authority, want string }{
		{"[fd00::1]:50051", "[fd00::1]:50052"},
		{"[fd00::1]", "[fd00::1]:50052"},
		{"fd00::1", "[fd00::1]:50052"},
		{"localhost", "localhost:50052"},
		{"localhost:50051", "localhost:50052"},
	} {
		got, err := ReplaceGrpcPort(c.authority, "50052")
		if err != nil || got != c.want {
			t.Errorf("ReplaceGrpcPort(%q, 50052) = %q, %v; want %q", c.authority, got, err, c.want)
		}
	}
}

// The port is replaced, never the same digits in the host: the old text
// replace changed the first occurrence of the port's digits, which can be in
// the host.
func TestReplacePortChangesOnlyThePort(t *testing.T) {
	for _, c := range []struct{ url, port, want string }{
		{"http://10.0.0.80:80/x", "9000", "http://10.0.0.80:9000/x"},
		{"http://[fd00::8080]:8080/x", "9090", "http://[fd00::8080]:9090/x"},
		{"http://[::1]/x", "8080", "http://[::1]:8080/x"},
		{"http://example.com/x", "8080", "http://example.com:8080/x"},
		{"http://example.com:80/x?y=80", "8080", "http://example.com:8080/x?y=80"},
	} {
		got, err := ReplacePort(c.url, c.port)
		if err != nil || got != c.want {
			t.Errorf("ReplacePort(%q, %q) = %q, %v; want %q", c.url, c.port, got, err, c.want)
		}
	}
}

// A test report records the command keploy was run with (cmdUsed), and
// reports are committed and uploaded: the command given with -c, and
// keploy's own flags, are written with their secrets redacted, its hosts and
// paths kept, a word with a space or a quote still Go-quoted.
func TestAReportsCommandUsedHasItsSecretsRedacted(t *testing.T) {
	saved := os.Args
	t.Cleanup(func() { os.Args = saved })
	os.Args = []string{"/usr/local/bin/keploy", "test",
		"-c", "python app.py --password S3CR3T --db scott/S3CR3T@db.keploy.test:1521/XE",
		"--delay", "10", "--api-key=S3CR3T", "--path", "./keploy"}
	const want = `/usr/local/bin/keploy test -c "python app.py --password <redacted> --db scott/<redacted>@db.keploy.test:1521/XE" --delay 10 --api-key=<redacted> --path ./keploy`
	if got := GetFullCommandUsed(); got != want {
		t.Errorf("GetFullCommandUsed()\n got %q\nwant %q", got, want)
	}
	// A shell's -c after an image named git is the shell's, not git's.
	os.Args = []string{"keploy", "test", "-c", `docker run --rm alpine/git sh -c 'mysql -uroot -pS3CR3T -e "select 1"'`}
	const wantGit = `keploy test -c "docker run --rm alpine/git sh -c 'mysql -uroot -p<redacted> -e '\\''select 1'\\'''"`
	if got := GetFullCommandUsed(); got != wantGit {
		t.Errorf("GetFullCommandUsed()\n got %q\nwant %q", got, wantGit)
	}
	// git's setting in an image with a tag: its header's token redacted.
	os.Args = []string{"keploy", "test", "-c", `docker run --rm alpine/git:2.43.0 -c http.extraHeader="Authorization: Bearer S3CR3T" clone https://github.com/o/r`}
	const wantTagged = `keploy test -c "docker run --rm alpine/git:2.43.0 -c 'http.extraHeader=Authorization: <redacted>' clone https://github.com/{}/{}"`
	if got := GetFullCommandUsed(); got != wantTagged {
		t.Errorf("GetFullCommandUsed()\n got %q\nwant %q", got, wantTagged)
	}
	// A command whose first word holds a dot is recorded whole: no git URL
	// section names java, python3, node or mvnw.
	for _, c := range []string{"java.exe -jar app.jar --spring.profiles.active=dev --server.port=8080", "python3 -m a.b --x.y=1 z",
		"node.exe server.js --db.host=db --db.user=app", "mvnw.cmd spring-boot:run -Dspring-boot.run.profiles=dev"} {
		os.Args = []string{"keploy", "test", "-c", c}
		if got, want := GetFullCommandUsed(), `keploy test -c "`+c+`"`; got != want {
			t.Errorf("GetFullCommandUsed()\n got %q\nwant %q", got, want)
		}
	}
}

func TestUnbracketHost(t *testing.T) {
	cases := []struct {
		name string
		host string
		want string
	}{
		{"empty", "", ""},
		{"bracketed IPv6", "[fd00::1]", "fd00::1"},
		{"bracketed IPv6 with zone", "[fe80::1%eth0]", "fe80::1%eth0"},
		{"square brackets only", "[]", ""},
		{"single bracket", "[", "["},
		{"unbracketed", "localhost", "localhost"},
		{"IPv4", "192.168.1.1", "192.168.1.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := UnbracketHost(tc.host); got != tc.want {
				t.Errorf("UnbracketHost(%q) = %q, want %q", tc.host, got, tc.want)
			}
		})
	}
}

func TestNetworkToHostShort(t *testing.T) {
	cases := []struct {
		net  uint16
		want uint16
	}{
		{0x0000, 0x0000},
		{0x0102, 0x0201},
		{0x0304, 0x0403},
		{0x1234, 0x3412},
		{0xffff, 0xffff},
	}
	for _, tc := range cases {
		if got := NetworkToHostShort(tc.net); got != tc.want {
			t.Errorf("NetworkToHostShort(0x%04x) = 0x%04x, want 0x%04x", tc.net, got, tc.want)
		}
	}
}
