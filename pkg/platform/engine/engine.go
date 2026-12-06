// Package engine names the container engine a docker-mode command runs its
// containers on, and holds what keploy needs to drive that engine itself: the
// CLI for its own container commands, the compose command, the Engine API
// endpoint, and the security options its agent container needs there.
//
// Docker is built in. Any other engine is supported only when a build
// registers it (Register); this build registers none, and a command for an
// engine that is not registered is refused (Unsupported) instead of being run
// as a native process, where keploy would capture nothing from it.
package engine

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// Engine names.
const (
	Docker = "docker"
	Podman = "podman"
)

// Runtime is what keploy needs to drive one container engine.
type Runtime struct {
	// Name is the engine's name (Docker, Podman).
	Name string
	// CLI is the binary keploy runs its own container commands with: the
	// agent container, and the diagnostics and stop around it.
	CLI string
	// Compose is the command keploy runs its own compose commands with, where
	// the compose library is not linked: {"docker", "compose"}.
	Compose []string
	// Host is the Engine API endpoint, exported as DOCKER_HOST so the Docker
	// SDK client and the compose library both reach it. Empty keeps the
	// environment's own (DOCKER_HOST, else the Docker socket).
	Host string
	// AgentSecurityOpts are the --security-opt values keploy's agent
	// container needs on this engine, for `run` and for the compose service.
	AgentSecurityOpts []string
}

// Preparer readies an engine for one keploy run and says how to drive it. It
// may start what the run needs (an API service); whatever it starts must not
// outlive the keploy process.
type Preparer func(ctx context.Context, logger *zap.Logger) (Runtime, error)

// dockerRuntime is Docker's. The agent loads eBPF programs, which an SELinux
// policy denies to a container by default (container_t may not call bpf(2)),
// so on an SELinux host the agent never starts. label=disable lifts SELinux
// confinement for the agent container alone, and Docker accepts it where
// SELinux is off.
var dockerRuntime = Runtime{
	Name:              Docker,
	CLI:               "docker",
	Compose:           []string{"docker", "compose"},
	AgentSecurityOpts: []string{"label=disable"},
}

var (
	mu        sync.RWMutex
	preparers = map[string]Preparer{}
	active    = dockerRuntime
)

// Register makes an engine available to docker-mode commands. Call it from an
// init function, before the CLI runs.
func Register(name string, p Preparer) {
	mu.Lock()
	defer mu.Unlock()
	preparers[name] = p
}

// Supported reports whether this build can drive the engine.
func Supported(name string) bool {
	if name == Docker {
		return true
	}
	mu.RLock()
	defer mu.RUnlock()
	_, ok := preparers[name]
	return ok
}

// Prepare readies the engine for this run and makes it the active one. For
// an engine other than Docker it exports the engine's API endpoint as
// DOCKER_HOST, which every Engine API client keploy builds reads.
func Prepare(ctx context.Context, logger *zap.Logger, name string) error {
	if name == "" || name == Docker {
		mu.Lock()
		active = dockerRuntime
		mu.Unlock()
		return nil
	}
	mu.RLock()
	p, ok := preparers[name]
	mu.RUnlock()
	if !ok {
		return Unsupported(name)
	}
	rt, err := p(ctx, logger)
	if err != nil {
		return fmt.Errorf("failed to prepare %s: %w", name, err)
	}
	// What keploy runs its own commands with must never be empty.
	if rt.Name == "" {
		rt.Name = name
	}
	if rt.CLI == "" {
		rt.CLI = name
	}
	if len(rt.Compose) == 0 {
		rt.Compose = []string{rt.CLI, "compose"}
	}
	if rt.Host != "" {
		if err := os.Setenv("DOCKER_HOST", rt.Host); err != nil {
			return fmt.Errorf("failed to point the Engine API client at %s: %w", name, err)
		}
		// DOCKER_HOST is the engine's now, not a docker context's: the
		// processes keploy starts must not be told it came from one.
		clearContextEnv(logger)
	}
	mu.Lock()
	active = rt
	mu.Unlock()
	return nil
}

// Active is the engine this run drives; Docker until Prepare says otherwise.
func Active() Runtime {
	mu.RLock()
	defer mu.RUnlock()
	return active
}

// Unsupported is the error for a command on an engine this build cannot
// drive.
func Unsupported(name string) error {
	if name == Podman {
		return fmt.Errorf("this keploy build cannot record or test applications that run in Podman. "+
			"Keploy from keploy.io (free with an account) can: %s", models.InstallCommand)
	}
	return fmt.Errorf("container engine %q is not supported", name)
}

// StartUnsupported is the error for a command that resumes a container with
// `start` (the docker-start kind): the container was created without keploy's
// network and PID namespaces, and they cannot be added to it.
func StartUnsupported(name string) error {
	return fmt.Errorf("keploy cannot capture an application that `%[1]s start` resumes: its container was "+
		"created without keploy's network and PID namespaces, and they cannot be added to it. "+
		"Start the application with `%[1]s run` instead (`keploy mock record` and `mock replay` can also "+
		"take the container with --from-container, which runs a copy of it that has them), "+
		"or pass --cmd-type native if the application itself runs on the host", name)
}

// ExecUnsupported is the error for a command that runs its application or test
// suite inside an already-running container with `exec`: the container was
// created without keploy's network and PID namespaces, and they cannot be added
// to it.
func ExecUnsupported(name string) error {
	return fmt.Errorf("keploy cannot capture traffic from `%[1]s exec`: its container was "+
		"created without keploy's network and PID namespaces, and they cannot be added to it. "+
		"Start the application with `%[1]s run` or `%[1]s compose up` instead, "+
		"or pass --cmd-type native if the application itself runs on the host", name)
}

// Invocation finds the container engine a command runs its application in.
//
// A command runs its application in a container when one of its commands
// (split at sh's list operators and pipes, outside quotes) starts one in the
// foreground. That is a command whose program is the engine: first, or behind
// wrappers (sudo -u alice, env FOO=bar, timeout 600, a full path) with their
// options and arguments, and followed, past its own global flags, by a
// subcommand that starts containers: run, start, container run|start,
// compose up|run|start|restart (docker-compose and podman-compose by name),
// and Podman's pod start and kube play. Other subcommands start nothing
// (compose down, pull, build, exec; container rm). An argument is not enough:
// `npm run docker start` runs a script, `python app.py --backend docker run` a
// program.
//
// A detached start (run -d, compose up -d or --wait, start without -a) is not
// the application: it returns at once, and keploy refuses it as one. It
// starts a dependency, as in `cd svc && docker compose down && docker compose
// up -d db && go run .`, where the application runs on the host. Detaching is
// read from the options before the image or service, not from the
// container's own arguments.
//
// It names the engine, for refusing one. Whether keploy can rewrite the
// command is a stricter question (the CLI's mentionsDockerBinary).
func Invocation(command string) (name string, ok bool) {
	for _, words := range commands(command) {
		if name, detached, ok := engineIn(words); ok && !detached {
			return name, true
		}
	}
	return "", false
}

// ExecInvocation reports whether command runs its application or test suite via
// a container `exec` (`docker exec`, `podman exec`, `docker container exec`,
// `docker compose exec`, `docker-compose exec`, and wrapped forms) with no
// foreground container start and no host command following it.
func ExecInvocation(command string) (name string, ok bool) {
	if _, ok := Invocation(command); ok {
		return "", false
	}
	cmds := parsedCommands(command, false)
	for i, c := range cmds {
		if name, ok := engineExec(c.words); ok && !hasHostCommandAfter(cmds, i) {
			return name, true
		}
	}
	return "", false
}

// RunsInContainer is the single source of truth for whether command runs its
// foreground application or test suite inside a container (Docker or Podman)
// rather than natively on the host. A detached start (-d/--detach, compose
// up -d/--wait, docker start without -a/-i), a finished exec, or one of the
// listed non-starting compose subcommands (down, rm, stop, kill, build, pull,
// ps, config, logs, create, ls, version, images, top, pause, unpause, push,
// cp, or port) earlier in the chain is a dependency rather than the application
// when a real foreground host command follows it. Keepalive trailers (such as `sleep
// infinity`, `tail -f /dev/null`, `docker logs -f`, and `wait`) do not turn a
// detached container start into a host run. Attached foreground runs such as
// `docker run --rm X && host` remain container commands (fail-closed via
// Invocation) because they are syntactically indistinguishable from a container
// test suite followed by host post-processing; callers running a one-shot
// setup container before a host test suite can pass `--cmd-type native`.
//
// RunsInContainer returns true for:
//   - any foreground container start anywhere in the command (Invocation),
//     including wrapper forms such as `sudo -E docker compose`, `env A=1 docker
//     compose`, `/usr/bin/docker compose`, `docker --context x compose`, and
//     `A=1 docker run`;
//   - a container `exec` (`docker exec`, `podman exec`, `docker container
//     exec`, `docker compose exec`, `docker-compose exec`, and wrapped forms)
//     when no host command follows it (including `docker exec ... & wait`,
//     while `docker compose exec -T db psql ... && ./app` remains a host
//     command);
//   - any command matched by the CLI's direct container prefixes (`docker run`,
//     `docker start`, `docker compose`, `docker-compose`, their `sudo` and
//     `podman` spellings, and leading shell `NAME=value` assignments directly
//     before compose) unless its leading container command is a dependency
//     followed by a foreground host command;
//   - a standalone detached container start (`sudo -E docker run -d img`,
//     `PORT=1 docker run -dp 8080:80 img`) or one followed only by status,
//     engine-follower, or keepalive trailers (`sleep infinity`, `tail -f`,
//     `docker logs -f`, `wait`).
func RunsInContainer(command string) (name string, ok bool) {
	if name, ok := Invocation(command); ok {
		return name, true
	}
	if name, ok := ExecInvocation(command); ok {
		return name, true
	}
	cmds := parsedCommands(command, false)
	if name, ok := findDockerPrefix(command); ok && !isDependencyPrefixBeforeHost(cmds) {
		return name, true
	}
	for i, c := range cmds {
		if name, detached, ok := engineIn(c.words); ok && detached && !hasHostCommandAfter(cmds, i) {
			return name, true
		}
	}
	return "", false
}

// isDependencyPrefixBeforeHost reports whether cmds starts with a container
// dependency/setup command (a detached start, a container exec, or one of
// these non-starting compose subcommands: down, rm, stop, kill, build, pull,
// ps, config, logs, create, ls, version, images, top, pause, unpause, push,
// cp, or port) followed by a foreground host command later in the chain.
// Attached foreground container runs (`docker run --rm X && host`, `docker
// compose run --rm X && host`) are intentionally excluded and stay container
// via Invocation so container test runs with host post-processing fail closed.
func isDependencyPrefixBeforeHost(cmds []shellCommand) bool {
	if len(cmds) < 2 {
		return false
	}
	words := cmds[0].words
	if _, detached, ok := engineIn(words); ok {
		return detached && hasHostCommandAfter(cmds, 0)
	}
	if _, ok := engineExec(words); ok {
		return hasHostCommandAfter(cmds, 0)
	}
	if args, ok := composeArgs(words); ok {
		subAt := composeSubcommandAt(args)
		if subAt < len(args) {
			switch strings.ToLower(args[subAt]) {
			case "down", "rm", "stop", "kill", "build", "pull",
				"ps", "config", "logs", "create", "ls", "version",
				"images", "top", "pause", "unpause", "push", "cp", "port":
				return hasHostCommandAfter(cmds, 0)
			}
		}
	}
	return false
}

// findDockerPrefix matches the exact direct container command prefixes and
// leading-env compose forms that utils.FindDockerCmd classifies as container
// commands, keeping RunsInContainer aligned with utils.FindDockerCmd on every
// non-dependency container command without importing utils.
func findDockerPrefix(command string) (string, bool) {
	if strings.TrimSpace(command) == "" {
		return "", false
	}
	cmdLower := strings.Join(strings.Fields(strings.ToLower(command)), " ")
	for _, p := range []struct {
		prefix string
		engine string
	}{
		{"docker-compose", Docker}, {"sudo docker-compose", Docker},
		{"docker compose", Docker}, {"sudo docker compose", Docker},
		{"podman-compose", Podman}, {"sudo podman-compose", Podman},
		{"podman compose", Podman}, {"sudo podman compose", Podman},
		{"docker start", Docker}, {"sudo docker start", Docker},
		{"docker container start", Docker}, {"sudo docker container start", Docker},
		{"podman start", Podman}, {"sudo podman start", Podman},
		{"podman container start", Podman}, {"sudo podman container start", Podman},
		{"docker run", Docker}, {"sudo docker run", Docker},
		{"docker container run", Docker}, {"sudo docker container run", Docker},
		{"podman run", Podman}, {"sudo podman run", Podman},
		{"podman container run", Podman}, {"sudo podman container run", Podman},
	} {
		if strings.HasPrefix(cmdLower, p.prefix) {
			return p.engine, true
		}
	}
	if rest, ok := skipLeadingEnvAssignments(command); ok {
		restLower := strings.Join(strings.Fields(strings.ToLower(rest)), " ")
		for _, p := range []struct {
			prefix string
			engine string
		}{
			{"docker-compose", Docker}, {"docker compose", Docker},
			{"podman-compose", Podman}, {"podman compose", Podman},
		} {
			if strings.HasPrefix(restLower, p.prefix) {
				return p.engine, true
			}
		}
	}
	return "", false
}

// skipLeadingEnvAssignments skips one or more leading shell NAME=value
// assignments on the first line (stopping at `;`, `&`, `|`, or `\n`) and
// returns the remaining command starting at the program word. It mirrors
// utils.LeadingEnvAssignments's scanning rules (single/double quotes, unquoted
// backslash escapes, `${...}`, `$(...)`, `$[...]`, and backticks with `\`
// escapes) so findDockerPrefix matches CLI env-prefix handling.
func skipLeadingEnvAssignments(cmd string) (string, bool) {
	i, n := 0, len(cmd)
	count := 0
	for i < n {
		for i < n && (cmd[i] == ' ' || cmd[i] == '\t' || cmd[i] == '\r') {
			i++
		}
		if i >= n {
			return "", false
		}
		if cmd[i] == '\n' || cmd[i] == ';' || cmd[i] == '&' || cmd[i] == '|' {
			return "", false
		}
		start := i
		if (cmd[i] < 'a' || cmd[i] > 'z') && (cmd[i] < 'A' || cmd[i] > 'Z') && cmd[i] != '_' {
			break
		}
		i++
		for i < n && ((cmd[i] >= 'a' && cmd[i] <= 'z') || (cmd[i] >= 'A' && cmd[i] <= 'Z') || (cmd[i] >= '0' && cmd[i] <= '9') || cmd[i] == '_') {
			i++
		}
		if i >= n || cmd[i] != '=' {
			i = start
			break
		}
		i++ // skip '='
		quote := byte(0)
		for i < n {
			c := cmd[i]
			switch quote {
			case 0:
				if c == ' ' || c == '\t' || c == '\r' || c == '\n' ||
					c == ';' || c == '&' || c == '|' || c == '(' || c == ')' || c == '<' || c == '>' {
					goto endAssign
				}
				if c == '\'' || c == '"' {
					quote = c
					i++
					continue
				}
				if c == '\\' && i+1 < n {
					i += 2
					continue
				}
				if c == '`' {
					i = skipEnvBacktick(cmd, i)
					continue
				}
				if c == '$' {
					i = skipEnvDollar(cmd, i)
					continue
				}
				i++
			case '\'':
				if c == '\'' {
					quote = 0
				}
				i++
			case '"':
				if c == '"' {
					quote = 0
					i++
					continue
				}
				if c == '\\' && i+1 < n {
					next := cmd[i+1]
					if next == '\n' || next == '"' || next == '\\' || next == '$' || next == '`' {
						i += 2
						continue
					}
				}
				if c == '`' {
					i = skipEnvBacktick(cmd, i)
					continue
				}
				if c == '$' {
					i = skipEnvDollar(cmd, i)
					continue
				}
				i++
			}
		}
	endAssign:
		if quote != 0 {
			return "", false
		}
		count++
	}
	if count == 0 || i >= n {
		return "", false
	}
	return cmd[i:], true
}

func skipEnvBacktick(cmd string, i int) int {
	for j := i + 1; j < len(cmd); j++ {
		if cmd[j] == '\\' && j+1 < len(cmd) {
			j++
			continue
		}
		if cmd[j] == '`' {
			return j + 1
		}
	}
	return len(cmd)
}

func skipEnvBalanced(cmd string, i int, open, closeByte byte) int {
	depth := 0
	for j := i; j < len(cmd); j++ {
		if cmd[j] == '\\' && j+1 < len(cmd) {
			j++
			continue
		}
		switch cmd[j] {
		case open:
			depth++
		case closeByte:
			depth--
			if depth == 0 {
				return j + 1
			}
		}
	}
	return len(cmd)
}

func skipEnvDollar(cmd string, i int) int {
	n := len(cmd)
	if i+1 >= n {
		return i + 1
	}
	next := cmd[i+1]
	switch next {
	case '(':
		return skipEnvBalanced(cmd, i+1, '(', ')')
	case '[':
		return skipEnvBalanced(cmd, i+1, '[', ']')
	case '{':
		if closeIdx := strings.IndexByte(cmd[i+2:], '}'); closeIdx >= 0 {
			return i + 2 + closeIdx + 1
		}
		return n
	case '?', '$', '!', '@', '*', '#', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return i + 2
	}
	return i + 1
}

// hasHostCommandAfter reports whether any simple command after cmds[idx] is a
// foreground host command rather than:
//   - a pipe consumer of cmds[idx]'s or a teardown/follower engine command's
//     own pipeline;
//   - an engine teardown/follower command (`docker compose logs -f`, `docker
//     logs -f`, `docker wait`, `docker compose down`, ...);
//   - a shell status, logging, wait, or keepalive trailer (`true`, `false`,
//     `:`, `echo`, `printf`, `exit`, `wait`, `sleep infinity`/`sleep inf`, or
//     `tail -f`/`tail -F`/`tail --follow`); or
//   - a dash-led option continuation (such as a newline-split `docker run -d\n
//     --name=app img`).
func hasHostCommandAfter(cmds []shellCommand, idx int) bool {
	inPipeline := true
	for j := idx + 1; j < len(cmds); j++ {
		if inPipeline && cmds[j].piped {
			continue
		}
		if _, isEngine := engineOf(cmds[j].words); isEngine {
			inPipeline = true
			continue
		}
		inPipeline = false
		if isStatusTrailer(cmds[j].words) {
			continue
		}
		return true
	}
	return false
}

func isStatusTrailer(words []string) bool {
	i := program(words)
	if i < 0 {
		return true
	}
	if strings.HasPrefix(words[i], "-") {
		return true
	}
	switch programName(strings.ToLower(words[i])) {
	case "true", "false", ":", "echo", "printf", "exit", "wait":
		return true
	case "sleep":
		return isSleepKeepalive(words[i+1:])
	case "tail":
		return isTailFollow(words[i+1:])
	}
	return false
}

// isSleepKeepalive reports whether sleep's arguments specify an indefinite
// keepalive (`infinity`, `inf`, `+infinity`, `+inf`). Finite sleeps such as
// `sleep 1` or `sleep 10` return false.
func isSleepKeepalive(args []string) bool {
	endOpts := false
	for _, a := range args {
		if !endOpts && a == "--" {
			endOpts = true
			continue
		}
		if !endOpts && strings.HasPrefix(a, "-") {
			continue
		}
		switch strings.ToLower(a) {
		case "inf", "+inf", "infinity", "+infinity":
			return true
		}
	}
	return false
}

// isTailFollow reports whether tail is invoked in follow mode (`-f`, `-F`,
// `--follow`, `--follow=...`, or a short flag cluster containing `f`/`F`).
func isTailFollow(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--follow" || strings.HasPrefix(a, "--follow=") {
			return true
		}
		if len(a) > 1 && a[0] == '-' && a[1] != '-' {
			if strings.ContainsAny(a[1:], "fF") {
				return true
			}
		}
	}
	return false
}

// engineExec reports whether words invokes a container engine's exec
// subcommand (`exec`, `container exec`, `compose exec`, or `*-compose exec`).
func engineExec(words []string) (name string, ok bool) {
	name, isEngine := engineOf(words)
	if !isEngine {
		return "", false
	}
	i := program(words)
	args := words[i+1:]
	if strings.HasSuffix(programName(strings.ToLower(words[i])), "-compose") {
		return name, composeExec(args)
	}
	sub, at, found := subcommand(args)
	if !found {
		return "", false
	}
	rest := args[at+1:]
	switch strings.ToLower(sub) {
	case "exec":
		return name, true
	case "container":
		if len(rest) > 0 && strings.EqualFold(rest[0], "exec") {
			return name, true
		}
	case "compose":
		return name, composeExec(rest)
	}
	return "", false
}

func composeExec(args []string) bool {
	i := composeSubcommandAt(args)
	return i < len(args) && strings.EqualFold(args[i], "exec")
}

// program is the index of a simple command's program word, past wrappers
// with their options and arguments and NAME=value assignments; -1 when there
// are only those.
func program(words []string) int {
	wrapper, needsValue := "", false
	for i, w := range words {
		base := programName(strings.ToLower(w))
		switch {
		case needsValue:
			needsValue = false // the value of the option before: sudo -u docker
		case wrappers[base] != nil && (wrapper == "" || !strings.HasPrefix(w, "-")):
			wrapper = base
		case wrapper != "" && strings.HasPrefix(w, "-"):
			needsValue = optionTakesValue(wrappers[wrapper], w)
		case isAssignment(w), wrapper != "" && isWrapperArgument(strings.ToLower(w)):
			// FOO=bar; timeout's 600; taskset's 0-3.
		default:
			return i
		}
	}
	return -1
}

// engineOf is the engine a simple command runs as its program, whatever it
// asks of it.
func engineOf(words []string) (string, bool) {
	i := program(words)
	if i < 0 {
		return "", false
	}
	switch base := programName(strings.ToLower(words[i])); base {
	case Docker, Podman:
		return base, true
	case "docker-compose", "podman-compose":
		return strings.TrimSuffix(base, "-compose"), true
	}
	return "", false
}

// engineIn finds the engine a simple command runs as its program to start
// containers, and whether it detaches from them. The engine's options are
// read as written: they are case-sensitive (-P is not -p).
func engineIn(words []string) (name string, detached, ok bool) {
	name, isEngine := engineOf(words)
	if !isEngine {
		return "", false, false
	}
	i := program(words)
	args := words[i+1:]
	if strings.HasSuffix(programName(strings.ToLower(words[i])), "-compose") {
		detached, ok = composeStart(args)
		return name, detached, ok
	}
	sub, at, found := subcommand(args)
	if !found {
		return "", false, false
	}
	detached, ok = engineStart(strings.ToLower(sub), args[at+1:])
	return name, detached, ok
}

// engineStart reports whether an engine subcommand, with its args, starts
// containers (ok), and whether it returns at once once it has (detached).
// Anything else (ps, pull, rm, compose down, ...) starts nothing.
func engineStart(sub string, args []string) (detached, ok bool) {
	switch sub {
	case "run":
		return runDetached(args), true
	case "start":
		for _, a := range args {
			if a == "--attach" || a == "--interactive" ||
				(len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.ContainsAny(a[1:], "ai")) {
				return false, true
			}
		}
		return true, true
	case "container":
		if len(args) == 0 {
			return false, false
		}
		if next := strings.ToLower(args[0]); next == "run" || next == "start" {
			return engineStart(next, args[1:])
		}
		return false, false
	case "compose":
		return composeStart(args)
	case "pod":
		// What they start is the application: keploy cannot drive either, so
		// they count, attached.
		return false, len(args) > 0 && strings.EqualFold(args[0], "start")
	case "kube":
		return false, len(args) > 0 && strings.EqualFold(args[0], "play")
	}
	return false, false
}

// runDetached reports whether run's options, up to the image, detach it:
// -d, --detach, or a cluster of short flags with d in it (-itd). The image's
// own arguments after it are the container's, and are not read.
func runDetached(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" || a == "--" {
			return false // the image
		}
		detaches, takesNext := readOption(a, runBoolFlags, nil, runValueLetters)
		if detaches {
			return true
		}
		if takesNext {
			i++
		}
	}
	return false
}

// readOption reads one option word: whether it detaches (-d, --detach, or d
// among the booleans of a short cluster), and whether it takes the next word
// as its value. A long option takes one when listed in valued, or when
// bools is given and it is not in it; a short cluster's letters before the
// first in valueLetters take none, and that one takes the rest of the word
// (-p8080:80) or, when it ends it, the next word.
func readOption(a string, bools, valued map[string]bool, valueLetters string) (detaches, takesNext bool) {
	if a == "--detach" || a == "--detach=true" {
		return true, false
	}
	if strings.HasPrefix(a, "--") {
		if strings.Contains(a, "=") {
			return false, false
		}
		if bools != nil {
			return false, !bools[a]
		}
		return false, valued[a]
	}
	letters := a[1:]
	at := strings.IndexAny(letters, valueLetters)
	booleans := letters
	if at >= 0 {
		booleans = letters[:at]
	}
	return strings.ContainsRune(booleans, 'd'), at >= 0 && at == len(letters)-1
}

// runValueLetters are the short options of docker and podman run that take a
// value; the others (-d -i -t -P) take none.
const runValueLetters = "acehlmpuvw"

// Publishes are the port mappings (-p, --publish) the command gives the
// containers it creates: each of its commands whose program is docker or
// podman (behind wrappers and assignments, as Invocation reads it) running
// run, create, container run or container create, or compose's run, read
// from that subcommand's own options, before its image or service. A word
// after the image is the container's own argument, and a word of any other
// program is that program's: neither is a mapping (./app -p <password>,
// docker run img --port -p, docker compose -p <project> up). Each mapping is
// the word as the command writes it (rawCommands), its quotes kept, for the
// caller to read as the shell hands it to the engine.
func Publishes(command string) []string {
	var out []string
	for _, words := range rawCommands(command) {
		i := program(words)
		if i < 0 {
			continue
		}
		args := words[i+1:]
		switch programName(strings.ToLower(words[i])) {
		case Docker, Podman:
			if sub, at, found := subcommand(args); found {
				out = append(out, enginePublishes(strings.ToLower(sub), args[at+1:])...)
			}
		case "docker-compose", "podman-compose":
			out = append(out, composeRunPublishes(args)...)
		}
	}
	return out
}

// enginePublishes are the mappings an engine subcommand, with its args,
// gives the container it creates.
func enginePublishes(sub string, args []string) []string {
	switch sub {
	case "run", "create":
		return optionPublishes(args, runBoolFlags, nil, runValueLetters)
	case "container":
		if len(args) > 0 {
			if next := strings.ToLower(args[0]); next == "run" || next == "create" {
				return enginePublishes(next, args[1:])
			}
		}
	case "compose":
		return composeRunPublishes(args)
	}
	return nil
}

// composeRunPublishes are the mappings of compose's run, read from its
// options before its service; compose's global options (-p is its project
// there) come first, and no other subcommand takes one.
func composeRunPublishes(args []string) []string {
	i := composeSubcommandAt(args)
	if i >= len(args) || !strings.EqualFold(args[i], "run") {
		return nil
	}
	return optionPublishes(args[i+1:], nil, composeFlagsWithValue, composeValueLetters)
}

// optionPublishes are the -p and --publish values among options, up to the
// first word that is none (the image or service): -p v, -pv, -p=v, a short
// cluster that ends in p (-itp v), --publish v and --publish=v. Every other
// option is passed over with its value (readOption), so a value is never
// read as an option: -e -p=1, --name -p.
func optionPublishes(args []string, bools, valued map[string]bool, valueLetters string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" || a == "--" {
			return out
		}
		_, takesNext := readOption(a, bools, valued, valueLetters)
		switch {
		case a == "--publish":
			if i+1 < len(args) {
				out = append(out, args[i+1])
			}
		case strings.HasPrefix(a, "--publish="):
			out = append(out, a[len("--publish="):])
		case !strings.HasPrefix(a, "--"):
			letters := a[1:]
			if at := strings.IndexAny(letters, valueLetters); at >= 0 && letters[at] == 'p' {
				if v := strings.TrimPrefix(letters[at+1:], "="); v != "" {
					out = append(out, v)
				} else if i+1 < len(args) {
					out = append(out, args[i+1])
				}
			}
		}
		if takesNext {
			i++
		}
	}
	return out
}

// runBoolFlags are the long options of docker and podman run that take no
// value.
var runBoolFlags = map[string]bool{
	"--rm": true, "--interactive": true, "--tty": true, "--privileged": true, "--init": true,
	"--read-only": true, "--publish-all": true, "--no-healthcheck": true, "--oom-kill-disable": true,
	"--disable-content-trust": true, "--quiet": true, "--help": true, "--replace": true, "--rmi": true,
	"--no-hosts": true, "--env-host": true, "--read-only-tmpfs": true, "--http-proxy": true,
	"--sig-proxy": true, "--use-api-socket": true, "--tls-verify": true, "--no-hostname": true,
	"--passwd": true, "--rootfs": true, "--unsetenv-all": true,
}

// composeStart reports whether compose arguments (after `compose`, or after
// docker-compose/podman-compose) start the project's containers, and whether
// detached: up with -d, --detach or --wait anywhere among its arguments (up
// takes options after its services too), run with -d before its service
// (after it comes the container's command), start and restart. down, build,
// pull, ps, logs, exec, stop and the rest start nothing.
func composeStart(args []string) (detached, ok bool) {
	i := composeSubcommandAt(args)
	if i >= len(args) {
		return false, false
	}
	sub, opts := strings.ToLower(args[i]), args[i+1:]
	switch sub {
	case "start", "restart":
		return true, true
	case "watch":
		return false, true
	case "up", "run":
		for j := 0; j < len(opts); j++ {
			o := opts[j]
			if !strings.HasPrefix(o, "-") || o == "-" || o == "--" {
				if sub == "run" || o == "--" {
					return false, true // run's service: its command follows
				}
				continue // up's services, and its options after them
			}
			if sub == "up" && (o == "--wait" || strings.HasPrefix(o, "--wait=")) {
				return true, true
			}
			detaches, takesNext := readOption(o, nil, composeFlagsWithValue, composeValueLetters)
			if detaches {
				return true, true
			}
			if takesNext {
				j++
			}
		}
		return false, true
	}
	return false, false
}

// composeSubcommandAt is the index in args, a compose command's arguments
// (after `compose`, or after docker-compose/podman-compose), of its
// subcommand: the first word past compose's own options and their values
// (-p up up is the project "up", then up); len(args) when there is none.
func composeSubcommandAt(args []string) int {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		if !strings.Contains(args[i], "=") && composeGlobalFlagsWithValue[args[i]] {
			i++
		}
		i++
	}
	return min(i, len(args))
}

// ComposeOptions are compose's own options in command: the words of the
// compose command that runs the application from its first argument up to
// its subcommand (docker compose -p shop -f a.yml up gives -p shop -f a.yml),
// each as the shell hands it on, its quotes removed. The compose command is
// docker's or podman's (past the engine's own global options),
// docker-compose or podman-compose, behind wrappers and assignments as
// Invocation reads it, also inside a shell's command (sh -c '...'); of
// several, the first that starts the application attached (as Invocation
// picks it), else the first that starts containers, else the first. A word
// after the subcommand is the subcommand's or a container's own (docker
// compose run app ./tool -p <password>), and a word of any other program is
// that program's (./seed.sh -p <password> && docker compose up): neither is
// compose's. nil when command runs no compose.
func ComposeOptions(command string) []string {
	var first, starting, attached []string
	found, foundStarting, foundAttached := false, false, false
	var read func(command string, depth int)
	read = func(command string, depth int) {
		for _, words := range commands(command) {
			if script, ok := shellScript(words); ok {
				if depth < 4 {
					read(script, depth+1)
				}
				continue
			}
			args, ok := composeArgs(words)
			if !ok {
				continue
			}
			opts := args[:composeSubcommandAt(args)]
			detached, starts := composeStart(args)
			switch {
			case starts && !detached && !foundAttached:
				attached, foundAttached = opts, true
			case starts && !foundStarting:
				starting, foundStarting = opts, true
			}
			if !found {
				first, found = opts, true
			}
		}
	}
	read(command, 0)
	switch {
	case foundAttached:
		return attached
	case foundStarting:
		return starting
	}
	return first
}

// composeArgs are a simple command's compose arguments, after `compose`
// (docker's or podman's, past the engine's global options) or after
// docker-compose or podman-compose; ok is false for any other command.
func composeArgs(words []string) ([]string, bool) {
	i := program(words)
	if i < 0 {
		return nil, false
	}
	args := words[i+1:]
	switch programName(strings.ToLower(words[i])) {
	case Docker, Podman:
		if sub, at, found := subcommand(args); found && strings.EqualFold(sub, "compose") {
			return args[at+1:], true
		}
	case "docker-compose", "podman-compose":
		return args, true
	}
	return nil, false
}

// shells are the programs whose -c takes a command line.
var shells = map[string]bool{"sh": true, "bash": true, "dash": true, "zsh": true, "ksh": true, "ash": true}

// shellScript is the command line a shell runs from its -c (sh -c '...',
// bash -lc "...", behind wrappers): its first argument that is no option,
// once an option cluster holding c is read; ok is false for any other
// command, and for a shell that runs a file.
func shellScript(words []string) (string, bool) {
	i := program(words)
	if i < 0 || !shells[programName(strings.ToLower(words[i]))] {
		return "", false
	}
	c := false
	for j := i + 1; j < len(words); j++ {
		w := words[j]
		switch {
		case w == "-o" || w == "+o" || w == "-O" || w == "+O":
			j++ // set -o's option name
		case w == "--":
		case strings.HasPrefix(w, "--"):
		case len(w) > 1 && (w[0] == '-' || w[0] == '+'):
			if w[0] == '-' && strings.ContainsRune(w[1:], 'c') {
				c = true
			}
		default:
			return w, c
		}
	}
	return "", false
}

// composeGlobalFlagsWithValue are compose's global options (docker compose,
// docker-compose, podman-compose) whose value can be the next argument.
var composeGlobalFlagsWithValue = map[string]bool{
	"-f": true, "--file": true, "-p": true, "--project-name": true, "--profile": true, "--env-file": true,
	"--project-directory": true, "--ansi": true, "--progress": true, "--parallel": true,
	// compose's hidden ones: --workdir (--project-directory's old name),
	// --insecure-registry.
	"--workdir": true, "--insecure-registry": true,
	"--in-pod": true, "--pod-args": true, "--podman-path": true, "--podman-args": true,
	"--podman-pull-args": true, "--podman-push-args": true, "--podman-build-args": true,
	"--podman-inspect-args": true, "--podman-run-args": true, "--podman-start-args": true,
	"--podman-stop-args": true, "--podman-rm-args": true, "--podman-volume-args": true,
}

// composeFlagsWithValue are compose up's and run's long options whose value
// can be the next argument; composeValueLetters their short ones (up's -t,
// run's -e -u -w -v -p -l). The other short ones (-d -V -T -i) take none.
var composeFlagsWithValue = map[string]bool{
	"--scale": true, "--timeout": true, "--exit-code-from": true, "--attach": true,
	"--no-attach": true, "--pull": true, "--wait-timeout": true, "--env": true, "--user": true,
	"--workdir": true, "--name": true, "--entrypoint": true, "--volume": true, "--publish": true,
	"--label": true, "--cap-add": true, "--cap-drop": true,
}

const composeValueLetters = "teuwvpl"

// wrappers run the command that follows their own options and arguments; each
// maps to its options that take the next word as their value.
var wrappers = map[string][]string{
	"sudo":     {"-u", "-g", "-h", "-p", "-C", "-D", "-r", "-t", "-U", "-T", "--user", "--group", "--host", "--prompt", "--close-from", "--chdir", "--role", "--type", "--other-user", "--command-timeout"},
	"doas":     {"-u", "-C"},
	"env":      {"-u", "-C", "-S", "--unset", "--chdir", "--split-string"},
	"timeout":  {"-s", "-k", "--signal", "--kill-after"},
	"nice":     {"-n", "--adjustment"},
	"ionice":   {"-c", "-n", "-p", "--class", "--classdata", "--pid"},
	"stdbuf":   {"-i", "-o", "-e", "--input", "--output", "--error"},
	"nohup":    {},
	"time":     {"-o", "-f", "--output", "--format"},
	"setsid":   {},
	"exec":     {"-a"},
	"command":  {},
	"taskset":  {"--cpu-list"},
	"chrt":     {},
	"unbuffer": {},
}

// optionTakesValue reports whether a wrapper's option word takes the next
// word as its value: one of valued as given (case matters: sudo's -H takes
// none, its -h one), or a cluster of short options ending in one (-Eu).
func optionTakesValue(valued []string, opt string) bool {
	if strings.Contains(opt, "=") {
		return false
	}
	for _, v := range valued {
		if opt == v {
			return true
		}
	}
	if len(opt) > 2 && opt[0] == '-' && opt[1] != '-' {
		last := "-" + opt[len(opt)-1:]
		for _, v := range valued {
			if last == v {
				return true
			}
		}
	}
	return false
}

// programName is a command word's program: the base of a path (either
// separator), without Windows' .exe.
func programName(w string) string {
	if j := strings.LastIndexAny(w, `/\`); j >= 0 {
		w = w[j+1:]
	}
	return strings.TrimSuffix(w, ".exe")
}

// isAssignment reports whether w is an environment assignment, NAME=value.
func isAssignment(w string) bool {
	eq := strings.IndexByte(w, '=')
	if eq <= 0 {
		return false
	}
	for i, c := range w[:eq] {
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// isWrapperArgument reports whether w is a wrapper's own positional argument:
// a number, duration or CPU list (timeout 600, timeout 10m, taskset -c 0-3,
// chrt 50), or a hex mask (taskset 0x3).
func isWrapperArgument(w string) bool {
	if hex, ok := strings.CutPrefix(w, "0x"); ok {
		return hex != "" && strings.Trim(hex, "0123456789abcdef") == ""
	}
	if n := len(w); n > 1 && strings.ContainsRune("smhd", rune(w[n-1])) {
		w = w[:n-1]
	}
	return w != "" && w[0] >= '0' && w[0] <= '9' && strings.Trim(w, "0123456789.,-") == ""
}

type shellCommand struct {
	words []string
	piped bool // preceded by a pipe operator (| or |&)
}

// commands is command's simple commands, as words, split the way sh splits
// them: at ; & && || | and newlines, outside quotes, with the quotes removed.
// Grouping parentheses and braces separate words, except inside a parameter
// expansion (${PORT}, ${PORT:-8080}), which stays one part of its word; an &
// or | inside a redirection (2>&1, &>, >|) does not split, and a backslash
// before a newline continues the line. Inside double quotes a backslash escapes
// `"`, `\`, `$`, and “ ` “, as sh's does there; outside quotes, `\\` is kept
// as one literal unit (so a following space or quote still splits/quotes) and
// a single backslash before space, tab, `'` or `"` escapes that character into
// the word, while any other backslash is kept so a Windows path stays one.
func commands(command string) [][]string { return splitCommands(command, false) }

// rawCommands is commands with each word as the command writes it: its quotes,
// double-quoted backslash escapes, and outside-quotes `\\` / `\<space|tab|'|">`
// escapes kept, and a parameter's expansion (${PORT}, ${PORT:-8080}) one part
// of its word, so that a caller can read the word as the shell hands it on
// (which variables it expands, and which a single quote keeps).
func rawCommands(command string) [][]string { return splitCommands(command, true) }

func splitCommands(command string, raw bool) [][]string {
	parsed := parsedCommands(command, raw)
	out := make([][]string, len(parsed))
	for i, c := range parsed {
		out[i] = c.words
	}
	return out
}

func parsedCommands(command string, raw bool) []shellCommand {
	var (
		all          []shellCommand
		words        []string // the current command's words so far
		word         strings.Builder
		inWord       bool
		quote        rune
		prev         rune
		currentPiped bool
		runes        = []rune(command)
		endWord      = func() {
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		}
		endCommand = func(nextPiped bool) {
			endWord()
			if len(words) > 0 {
				all = append(all, shellCommand{words: words, piped: currentPiped})
				words = nil
				currentPiped = nextPiped
			} else if !nextPiped {
				currentPiped = false
			}
		}
	)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		next := rune(0)
		if i+1 < len(runes) {
			next = runes[i+1]
		}
		switch {
		case c == '\\' && (next == '\n' || (next == '\r' && i+2 < len(runes) && runes[i+2] == '\n')):
			// A continued line, in quotes or out.
			if next == '\r' {
				i++
			}
			i++
			if quote == 0 {
				endWord()
			}
			continue
		case quote != 0:
			if c == quote {
				quote = 0
				if raw {
					word.WriteRune(c)
				}
			} else if c == '\\' && quote == '"' && strings.ContainsRune("\"\\$`", next) {
				if raw {
					word.WriteRune(c)
				}
				word.WriteRune(next)
				i++
			} else {
				word.WriteRune(c)
			}
		case c == '\'' || c == '"':
			quote, inWord = c, true
			if raw {
				word.WriteRune(c)
			}
		case c == '$' && next == '{':
			// ${NAME...}: one part of the word, its braces no group's.
			end := i + 1
			for end < len(runes) && runes[end] != '}' {
				end++
			}
			if end == len(runes) {
				end--
			}
			word.WriteString(string(runes[i : end+1]))
			inWord = true
			i, c = end, runes[end]
		case c == '\\' && next == '\\':
			// An escaped backslash outside quotes is one literal unit so
			// `A=x\\ docker run app` does not let the second backslash escape
			// the following space or quote. Both backslashes are kept in raw
			// and non-raw modes alike so Windows paths stay intact.
			word.WriteRune(c)
			word.WriteRune(next)
			inWord = true
			i++
			c = next
		case c == '\\' && (next == ' ' || next == '\t' || next == '\'' || next == '"'):
			// Escaped horizontal space or quote stays part of the current word
			// (e.g. `APP_CONTAINER=a\ b`, `A=a\'b`), while keeping Windows path
			// backslashes intact.
			if raw {
				word.WriteRune(c)
			}
			word.WriteRune(next)
			inWord = true
			i++
			c = next
		case c == ' ' || c == '\t' || c == '\r' || c == '(' || c == ')' || c == '{' || c == '}':
			endWord()
		case c == '&' && (prev == '>' || prev == '<' || next == '>'):
			word.WriteRune(c) // 2>&1, &>log
			inWord = true
		case c == '|' && prev == '>':
			word.WriteRune(c) // >|
			inWord = true
		case c == '|' && next == '|':
			endCommand(false)
			i++
		case c == '|' && next == '&':
			endCommand(true)
			i++
		case c == '|':
			endCommand(true)
		case c == '\n':
			if len(words) == 0 && !inWord && currentPiped {
				continue // newline immediately after `|` or `|&` continues the pipeline
			}
			endCommand(false)
		case c == ';' || c == '&':
			endCommand(false)
		default:
			word.WriteRune(c)
			inWord = true
		}
		prev = c
	}
	endCommand(false)
	return all
}

// subcommand is the first argument after an engine's global flags, and its
// index in args. A flag that takes its value as the next argument (podman
// --connection m run, docker --context prod run) consumes it.
func subcommand(args []string) (string, int, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			return a, i, true
		}
		if !strings.Contains(a, "=") && globalFlagsWithValue[a] {
			i++
		}
	}
	return "", 0, false
}

// globalFlagsWithValue are the docker and podman global flags whose value can
// be the next argument.
var globalFlagsWithValue = map[string]bool{
	// docker
	"--config": true, "--context": true, "-c": true, "--host": true, "-H": true,
	"--log-level": true, "-l": true, "--tlscacert": true, "--tlscert": true, "--tlskey": true,
	// podman (-c and --log-level are shared)
	"--connection": true, "--url": true, "--identity": true, "--root": true, "--runroot": true,
	"--storage-driver": true, "--storage-opt": true, "--cgroup-manager": true, "--runtime": true,
	"--runtime-flag": true, "--module": true, "--ssh": true, "--tmpdir": true,
	"--events-backend": true, "--conmon": true, "--network-cmd-path": true,
	"--network-config-dir": true, "--hooks-dir": true, "--imagestore": true, "--volumepath": true,
	"--registries-conf": true, "--cdi-spec-dir": true, "--out": true, "--db-backend": true,
}

// Detect names the engine a docker-mode command runs on: the first one any of
// its commands runs as its program to start containers, attached or not, else
// the first one any of them runs at all, and Docker when there is none, which
// is what a wrapper (make up, a script) given --cmd-type has always meant.
func Detect(command string) string {
	all := commands(command)
	for _, words := range all {
		if name, _, ok := engineIn(words); ok {
			return name
		}
	}
	for _, words := range all {
		if name, ok := engineOf(words); ok {
			return name
		}
	}
	return Docker
}
