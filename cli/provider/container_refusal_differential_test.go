package provider

import (
	"context"
	_ "embed"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/platform/engine"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

//go:embed container_classification_corpus.json
var containerClassificationCorpusJSON []byte

// TestContainerClassificationDifferential pins that every OSS container refusal
// caller agrees with engine.RunsInContainer on every command form (bare docker
// and podman, compose chains, leading-env compose with ${...}/escapes, compose
// watch, wrapper forms, foreground/final/piped/trailer exec, setup exec before
// a host command, detached dependency before a host command, nerdctl, shell-
// wrapped forms, newline-split forms, and native host commands), while keeping
// utils.FindDockerCmd byte-identical to main.
func TestContainerClassificationDifferential(t *testing.T) {
	cases := []struct {
		name              string
		cmd               string
		wantContainer     bool
		wantEngine        string
		wantKind          utils.CmdType // utils.FindDockerCmd(cmd), unchanged from main
		wantRefuseUnfixed bool          // refuseEngineCommand(cmd, "") returns non-nil
		wantErrSubstr     string        // optional expected substring in refuseEngineCommand error
	}{
		// Rewriteable Docker commands: FindDockerCmd recognizes them; refuseEngineCommand allows Docker (refuses unsupported Podman).
		{"docker run", "docker run --rm app", true, engine.Docker, utils.DockerRun, false, ""},
		{"sudo docker run", "sudo docker run --rm app", true, engine.Docker, utils.DockerRun, false, ""},
		{"docker container run", "docker container run --rm app", true, engine.Docker, utils.DockerRun, false, ""},
		{"docker compose run", "docker compose run --rm tests", true, engine.Docker, utils.DockerCompose, false, ""},
		{"docker-compose up", "docker-compose up --abort-on-container-exit", true, engine.Docker, utils.DockerCompose, false, ""},
		{"COMPOSE_FILE compose", "COMPOSE_FILE=ci.yml docker compose up", true, engine.Docker, utils.DockerCompose, false, ""},
		{"standalone docker compose up -d", "docker compose up -d", true, engine.Docker, utils.DockerCompose, false, ""},
		{"standalone docker start", "docker start app", true, engine.Docker, utils.DockerStart, false, ""},
		{"sudo podman compose", "sudo podman compose up", true, engine.Podman, utils.DockerCompose, true, "Podman"},

		// Compose chains supported in compose mode on main (must stay DockerCompose and unrefused).
		{"compose build then up", "docker compose build && docker compose up", true, engine.Docker, utils.DockerCompose, false, ""},
		{"compose -f build then up", "docker compose -f sub/compose.yml build && docker compose -f sub/compose.yml up", true, engine.Docker, utils.DockerCompose, false, ""},
		{"compose down -v then up --build", "docker compose down -v && docker compose up --build --abort-on-container-exit", true, engine.Docker, utils.DockerCompose, false, ""},
		{"compose pull then up", "docker compose pull && docker compose up --abort-on-container-exit", true, engine.Docker, utils.DockerCompose, false, ""},
		{"compose build then run", "docker compose build && docker compose run --rm tests", true, engine.Docker, utils.DockerCompose, false, ""},
		{"docker-compose down then up", "docker-compose down && docker-compose up", true, engine.Docker, utils.DockerCompose, false, ""},
		{"docker-compose build then up", "docker-compose build && docker-compose up", true, engine.Docker, utils.DockerCompose, false, ""},
		{"sudo compose build then up", "sudo docker compose build && sudo docker compose up", true, engine.Docker, utils.DockerCompose, false, ""},
		{"compose up -d db then up app", "docker compose up -d db && docker compose up app", true, engine.Docker, utils.DockerCompose, false, ""},
		{"compose -p infra up -d then up", "docker compose -p infra up -d && docker compose -p app up", true, engine.Docker, utils.DockerCompose, false, ""},

		// Leading-env expansions, backslash escapes, and compose watch supported on main (must stay DockerCompose and RunsInContainer=true).
		{"COMPOSE_FILE default expansion", "COMPOSE_FILE=${CI_COMPOSE:-ci.yml} docker compose run --rm tests", true, engine.Docker, utils.DockerCompose, false, ""},
		{"APP_CONTAINER brace expansion", "APP_CONTAINER=${PREFIX}-app docker compose up", true, engine.Docker, utils.DockerCompose, false, ""},
		{"COMPOSE_PROFILES brace expansion", "COMPOSE_PROFILES=${PROFILE} docker compose up", true, engine.Docker, utils.DockerCompose, false, ""},
		{"chained env brace fallback", "A=1 B=${A:-fallback} docker compose up", true, engine.Docker, utils.DockerCompose, false, ""},
		{"escaped space env assignment", `APP_CONTAINER=a\ b docker compose up`, true, engine.Docker, utils.DockerCompose, false, ""},
		{"docker compose watch", "docker compose watch", true, engine.Docker, utils.DockerCompose, false, ""},
		{"docker compose -f watch", "docker compose -f ci.yml watch", true, engine.Docker, utils.DockerCompose, false, ""},
		{"sudo -E docker compose watch", "sudo -E docker compose watch", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"env A=1 docker compose watch", "env A=1 docker compose watch", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"setup exec then compose up", "docker compose exec -T db migrate && docker compose up app", true, engine.Docker, utils.DockerCompose, false, ""},
		{"env brace docker run", "A=${FOO:-bar} docker run --rm app", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"env bslash docker run", `A=a\ b docker run --rm app`, true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"env brace podman run", "A=${FOO:-bar} podman run --rm app", true, engine.Podman, utils.Native, true, "Podman"},
		{"env brace sudo compose", "A=${FOO:-bar} sudo docker compose up", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"cd then env brace compose", "cd . && COMPOSE_FILE=${CI_COMPOSE:-ci.yml} docker compose up", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"env brace compose exec", "COMPOSE_FILE=${CI_COMPOSE:-ci.yml} docker compose exec -T app pytest", true, engine.Docker, utils.DockerCompose, true, "`docker exec`"},
		{"env bslash compose exec", `APP_CONTAINER=a\ b docker compose exec -T app pytest`, true, engine.Docker, utils.DockerCompose, true, "`docker exec`"},
		{"env brace docker exec", "A=${FOO:-bar} docker exec app pytest", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"env bslash docker exec", `A=a\ b docker exec app pytest`, true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"env cmdsub escaped paren compose down", `A=$(echo \() docker compose down`, true, engine.Docker, utils.Native, true, "command substitution"},
		{"env cmdsub escaped paren dep then host", `A=$(echo \() docker compose up -d && ./app`, true, engine.Docker, utils.Native, true, "command substitution"},
		{"env backtick escaped compose down", "A=`echo \\`foo\\`` docker compose down", true, engine.Docker, utils.Native, true, "command substitution"},
		{"env bracket arith compose down", "A=$[1 + 2] docker compose down", true, engine.Docker, utils.Native, true, "command substitution"},
		{"env pid $$ followed by subshell compose down", "A=$$(echo a b) docker compose down", false, "", utils.Native, false, ""},
		{"env pid $$ followed by brace compose down", "A=$${x y} docker compose down", false, "", utils.Native, false, ""},
		{"env pid $$ followed by bracket compose down", "A=$$[1 + 2] docker compose down", false, "", utils.Native, false, ""},
		{"env escaped squote docker run", `A=a\'b docker run --rm app`, true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"env escaped dquote docker run", `A=a\"b docker run --rm app`, true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"env escaped squote compose exec", `APP_CONTAINER=a\'b docker compose exec -T app pytest`, true, engine.Docker, utils.DockerCompose, true, "`docker exec`"},
		{"env escaped dquote compose exec", `APP_CONTAINER=a\"b docker compose exec -T app pytest`, true, engine.Docker, utils.DockerCompose, true, "`docker exec`"},
		{"env ansic unclosed quote compose down", `A=$'a\'b' docker compose down`, false, "", utils.Native, false, ""},
		{"env escaped space compose down", `APP_CONTAINER=a\ b docker compose down`, true, engine.Docker, utils.DockerCompose, false, ""},
		{"env brace default with space compose down", "A=${X:-a b} docker compose down", true, engine.Docker, utils.DockerCompose, false, ""},
		{"escaped backslash before docker run", `A=x\\ docker run app`, true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"escaped backslash before docker run --rm", `A=x\\ docker run --rm app`, true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"escaped backslash MSG before docker run", `MSG=a\\ docker run --rm app`, true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"escaped backslash Windows dir before docker run", `DIR=C:\work\\ docker run --rm app`, true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"escaped backslash before full path docker compose", `A=x\\ /usr/bin/docker compose up`, true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"escaped backslash before podman run", `A=x\\ podman run app`, true, engine.Podman, utils.Native, true, "Podman"},
		{"escaped backslash before quoted value and docker run", `A=x\\"y z" docker run app`, true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"double escaped backslash before docker run", `A=x\\\\ docker run app`, true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"escaped backslash before docker exec", `A=x\\ docker exec app go test ./...`, true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"escaped backslash before compose exec", `A=x\\ docker compose exec -T app pytest`, true, engine.Docker, utils.DockerCompose, true, "`docker exec`"},
		{"background docker exec followed by wait", "docker exec app go test ./... & wait", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"background compose exec followed by wait", "docker compose exec -T app pytest & wait", true, engine.Docker, utils.DockerCompose, true, "`docker exec`"},
		// Keepalive trailers keep detached container starts classified as container.
		{"detached docker run then sleep infinity", "docker run -d app && sleep infinity", true, engine.Docker, utils.DockerRun, false, ""},
		{"detached docker run then sleep +inf", "docker run -d app && sleep +inf", true, engine.Docker, utils.DockerRun, false, ""},
		{"detached compose up -d then tail -f dev null", "docker compose up -d app && tail -f /dev/null", true, engine.Docker, utils.DockerCompose, false, ""},
		{"detached docker run then tail -qf", "docker run -d app && tail -qf app.log", true, engine.Docker, utils.DockerRun, false, ""},
		{"detached docker run then tail -fn0", "docker run -d app && tail -fn0 app.log", true, engine.Docker, utils.DockerRun, false, ""},
		{"sudo docker run -d then sleep infinity", "sudo -E docker run -d app && sleep infinity", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"sudo compose up -d then sleep infinity", "sudo -E docker compose up -d app && sleep infinity", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"escaped backslash docker run -d then sleep infinity", `A=x\\ docker run -d app && sleep infinity`, true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"env docker run -d then sleep infinity", "A=1 docker run -d app && sleep infinity", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"env compose up -d then sleep infinity", "A=1 docker compose up -d app && sleep infinity", true, engine.Docker, utils.DockerCompose, false, ""},
		{"detached compose up -d then compose logs -f", "docker compose up -d app && docker compose logs -f app", true, engine.Docker, utils.DockerCompose, false, ""},
		{"detached docker run then docker logs -f", "docker run -d app && docker logs -f app", true, engine.Docker, utils.DockerRun, false, ""},
		// Background host job ahead of a keepalive-only container tail stays fail-closed (use --cmd-type native to override).
		{"background host before compose up -d and sleep infinity", "./app & docker compose up -d db && sleep infinity", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"background host before docker run -d and tail -f", "go run . & docker run -d db && tail -f /dev/null", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"background host before docker exec and tail -f", "./app & docker exec db seed && tail -f app.log", true, engine.Docker, utils.Native, true, "`docker exec`"},
		// Non-starting compose prefixes followed by a host command are dependencies -> host.
		{"compose ps then host app", "docker compose ps && ./app", false, "", utils.DockerCompose, false, ""},
		{"compose config then host app", "docker compose config && ./app", false, "", utils.DockerCompose, false, ""},
		{"compose logs then host app", "docker compose logs db && ./app", false, "", utils.DockerCompose, false, ""},
		{"compose create then host app", "docker compose create db && ./app", false, "", utils.DockerCompose, false, ""},
		{"compose port then host app", "docker compose port db 5432 && ./app", false, "", utils.DockerCompose, false, ""},
		{"compose version then host app", "docker compose version && ./app", false, "", utils.DockerCompose, false, ""},
		{"compose top then host app", "docker compose top && ./app", false, "", utils.DockerCompose, false, ""},
		{"compose pause then host app", "docker compose pause db && ./app", false, "", utils.DockerCompose, false, ""},
		{"compose unpause then host app", "docker compose unpause db && ./app", false, "", utils.DockerCompose, false, ""},
		{"compose push then host app", "docker compose push app && ./app", false, "", utils.DockerCompose, false, ""},
		// Finite/variable sleep and non-follow tail after detached container stay host commands.
		{"finite sleep after detached compose", "cd . && docker compose up -d db && sleep 1", false, "", utils.Native, false, ""},
		{"variable sleep after detached run", "docker run -d app && sleep $T", false, "", utils.DockerRun, false, ""},
		{"tail double-dash -f after detached run", "docker run -d app && tail -- -f", false, "", utils.DockerRun, false, ""},

		// Newline-split forms classified by FindDockerCmd on main: union invariant keeps RunsInContainer=true.
		{"newline docker compose", "docker\ncompose up -d db\n./app", true, engine.Docker, utils.DockerCompose, false, ""},
		{"newline docker run", "docker\nrun --rm app\n./app", true, engine.Docker, utils.DockerRun, false, ""},
		{"newline podman run", "podman\n run app", true, engine.Podman, utils.DockerRun, true, "Podman"},

		// 5 wrapper forms + Windows .exe + detached-prefix mixed/wrapped chains:
		// FindDockerCmd stays Native for wrapper forms, engine.RunsInContainer is true,
		// and refuseEngineCommand refuses every one.
		{"sudo -E docker compose", "sudo -E docker compose run --rm tests", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"env A=1 docker compose", "env A=1 docker compose run --rm tests", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"full path docker compose", "/usr/bin/docker compose run --rm tests", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"docker --context x compose", "docker --context x compose run --rm tests", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"A=1 docker run", "A=1 docker run --rm app", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"windows docker.exe run", "docker.exe run --rm app", true, engine.Docker, utils.Native, true, "would run as a host process"},
		{"detached compose then podman run", "docker compose up -d db && podman run --rm app", true, engine.Podman, utils.DockerCompose, true, "Podman"},

		// Container exec forms (foreground, final, wrapped, piped, teardown trailer, Windows .exe):
		// FindDockerCmd keeps main's exact kind; engine.RunsInContainer is true and refuseEngineCommand refuses every one.
		{"docker exec", "docker exec app go test ./...", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"docker container exec", "docker container exec app go test ./...", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"docker compose exec", "docker compose exec -T app pytest", true, engine.Docker, utils.DockerCompose, true, "`docker exec`"},
		{"docker-compose exec", "docker-compose exec app pytest", true, engine.Docker, utils.DockerCompose, true, "`docker exec`"},
		{"compose up -d then compose exec", "docker compose up -d && docker compose exec -T app pytest", true, engine.Docker, utils.DockerCompose, true, "`docker exec`"},
		{"docker run -d then docker exec", "docker run -d db && docker exec app go test ./...", true, engine.Docker, utils.DockerRun, true, "`docker exec`"},
		{"docker run -d then podman exec", "docker run -d db && podman exec app pytest", true, engine.Podman, utils.DockerRun, true, "Podman"},
		{"docker start then docker exec", "docker start db && docker exec app go test ./...", true, engine.Docker, utils.DockerStart, true, "`docker exec`"},
		{"sudo -E docker compose exec", "sudo -E docker compose exec -T app pytest", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"cd then docker compose exec", "cd svc && docker compose exec -T app pytest", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"podman exec", "podman exec app go test ./...", true, engine.Podman, utils.Native, true, "Podman"},
		{"podman container exec", "podman container exec app pytest", true, engine.Podman, utils.Native, true, "Podman"},
		{"podman compose exec", "podman compose exec -T app pytest", true, engine.Podman, utils.DockerCompose, true, "Podman"},
		{"podman-compose exec", "podman-compose exec app pytest", true, engine.Podman, utils.DockerCompose, true, "Podman"},
		{"sudo -E podman compose exec", "sudo -E podman compose exec -T app pytest", true, engine.Podman, utils.Native, true, "Podman"},
		{"sudo -E docker exec", "sudo -E docker exec app pytest", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"cd then docker exec", "cd svc && docker exec app go test ./...", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"docker exec then compose down", "docker exec app go test ./... && docker compose down", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"docker exec then piped compose down", "docker exec app go test ./... && docker compose down | tee down.log", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"docker exec || true", "docker exec app go test ./... || true", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"docker exec || /bin/true", "docker exec app go test ./... || /bin/true", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"docker exec rc teardown exit", "docker exec app go test ./...; rc=$?; docker compose down; exit $rc", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"docker exec piped to tee", "docker exec app go test ./... 2>&1 | tee test.log", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"docker exec bash |& tee", "docker exec app go test ./... |& tee test.log", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"docker exec multiline pipe to tee", "docker exec app go test ./... |\n  tee test.log", true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"windows docker.exe exec", `C:\Docker\docker.exe exec app pytest`, true, engine.Docker, utils.Native, true, "`docker exec`"},
		{"windows docker-compose.exe exec", `C:\Docker\docker-compose.exe exec app pytest`, true, engine.Docker, utils.Native, true, "`docker exec`"},

		// Setup exec or detached dependency followed by host command -> HOST in RunsInContainer
		// (FindDockerCmd keeps main's exact kind; bare prefix commands are honoured on host via --cmd-type native).
		{"detached compose up -d dep then go test", "docker compose up -d db && go test ./...", false, "", utils.DockerCompose, false, ""},
		{"detached docker run -d dep then npm test", "docker run -d --name db postgres && npm test", false, "", utils.DockerRun, false, ""},
		{"detached docker start dep then go test", "docker start db && go test ./...", false, "", utils.DockerStart, false, ""},
		{"setup compose exec dep then host app", "docker compose exec -T db psql -c 'select 1' && ./app", false, "", utils.DockerCompose, false, ""},
		{"cd svc detached compose up -d then go test", "cd svc && docker compose up -d db && go test ./...", false, "", utils.Native, false, ""},
		{"cd svc detached docker run -d then npm test", "cd svc && docker run -d --name db postgres && npm test", false, "", utils.Native, false, ""},
		{"cd svc detached docker start then go test", "cd svc && docker start db && go test ./...", false, "", utils.Native, false, ""},
		{"cd svc setup compose exec then host app", "cd svc && docker compose exec -T db psql -c 'select 1' && ./app", false, "", utils.Native, false, ""},
		{"sudo detached compose up -d then go test", "sudo docker compose up -d db && go test ./...", false, "", utils.DockerCompose, false, ""},
		{"docker-compose up -d then go test", "docker-compose up -d && go test ./...", false, "", utils.DockerCompose, false, ""},
		{"compose down then host app", "docker compose down && ./app", false, "", utils.DockerCompose, false, ""},
		{"setup compose exec then host", "cd . && docker compose exec -T db psql -c 'select 1' && ./app", false, "", utils.Native, false, ""},
		{"setup docker exec then host", "docker exec -T db psql -c 'select 1' && go test ./...", false, "", utils.Native, false, ""},
		{"setup docker exec piped then host", "docker exec -T db psql -c 'select 1' | grep -q 1 && ./app", false, "", utils.Native, false, ""},
		{"setup background docker exec wait then host", "docker exec -T db seed & wait && ./app", false, "", utils.Native, false, ""},
		{"docker exec or host report", "docker exec app go test ./... || ./report.sh", false, "", utils.Native, false, ""},
		{"exec followed by report cat", "docker exec app go test ./...; cat results.xml", false, "", utils.Native, false, ""},
		{"exec followed by make report", "docker exec app pytest && make report", false, "", utils.Native, false, ""},
		{"detached compose dep then host", "cd svc && docker compose up -d db && go run .", false, "", utils.Native, false, ""},
		{"detached docker run dep then host", "make deps && docker run -d -p 5432:5432 postgres && ./app", false, "", utils.Native, false, ""},
		{"newline detached compose then host", "FOO=1\ndocker compose up -d && go test ./...", false, "", utils.Native, false, ""},

		// Non-engine CLIs (nerdctl) and shell-wrapped forms stay Native and unrefused (top-level only).
		{"nerdctl exec", "nerdctl exec app go test ./...", false, "", utils.Native, false, ""},
		{"nerdctl run", "nerdctl run --rm app", false, "", utils.Native, false, ""},
		{"sudo nerdctl compose", "sudo nerdctl compose up", false, "", utils.Native, false, ""},
		{"bash -c docker run", "bash -c 'docker run --rm app'", false, "", utils.Native, false, ""},
		{"sh -c docker compose", `sh -c "docker compose up"`, false, "", utils.Native, false, ""},
		{"bash -lc docker compose run", "bash -lc 'docker compose run --rm tests'", false, "", utils.Native, false, ""},
		{"bash -c docker exec", "bash -c 'docker exec app go test ./...'", false, "", utils.Native, false, ""},

		// Native host commands -> HOST across every caller.
		{"go test", "go test -p 1 -json ./...", false, "", utils.Native, false, ""},
		{"pytest", "pytest -q", false, "", utils.Native, false, ""},
		{"host test then compose down", "go test ./... && docker compose down", false, "", utils.Native, false, ""},
		{"DOCKER_HOST native", "DOCKER_HOST=unix:///var/run/docker.sock go test ./...", false, "", utils.Native, false, ""},
		{"npm script docker exec", "npm run docker exec", false, "", utils.Native, false, ""},
		{"docker exec as arg", "python app.py --backend docker exec", false, "", utils.Native, false, ""},
		{"echo docker run", "echo docker run app", false, "", utils.Native, false, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotEngine, gotContainer := engine.RunsInContainer(tc.cmd)
			if gotContainer != tc.wantContainer || gotEngine != tc.wantEngine {
				t.Fatalf("engine.RunsInContainer(%q) = (%q, %v), want (%q, %v)", tc.cmd, gotEngine, gotContainer, tc.wantEngine, tc.wantContainer)
			}

			kind := utils.FindDockerCmd(tc.cmd)
			if kind != tc.wantKind {
				t.Fatalf("FindDockerCmd(%q) = %q, want %q", tc.cmd, kind, tc.wantKind)
			}

			refErr := refuseEngineCommand(cmdWithCmdTypeFlag("", false), tc.cmd)
			if (refErr != nil) != tc.wantRefuseUnfixed {
				t.Fatalf("refuseEngineCommand(%q) err=%v, wantRefuse=%v", tc.cmd, refErr, tc.wantRefuseUnfixed)
			}
			if tc.wantErrSubstr != "" && (refErr == nil || !strings.Contains(refErr.Error(), tc.wantErrSubstr)) {
				t.Fatalf("refuseEngineCommand(%q) err=%v, want substring %q", tc.cmd, refErr, tc.wantErrSubstr)
			}

			// Differential invariant: when FindDockerCmd resolves to Native, CLI refusal
			// must agree with RunsInContainer on every row (no container command silently
			// escapes as native, and no host command is falsely refused).
			if !utils.IsDockerCmd(kind) && (refErr != nil) != gotContainer {
				t.Fatalf("native CLI/classifier mismatch for %q: refErr=%v != RunsInContainer=%v",
					tc.cmd, refErr, gotContainer)
			}
		})
	}

	// Explicit --cmd-type native allows exec (user insists it runs on host);
	// explicit --cmd-type docker-compose allows exec (user overrides container kind);
	// explicit empty --cmd-type="" still refuses exec with ExecUnsupported;
	// explicit --cmd-type docker-compose on a mixed-engine chain still refuses Podman.
	t.Run("explicit_cmd_type_flags", func(t *testing.T) {
		if err := refuseEngineCommand(cmdWithCmdTypeFlag("native", true), "docker exec app go test ./..."); err != nil {
			t.Fatalf("--cmd-type native on docker exec: want nil, got %v", err)
		}
		for _, bgCmd := range []string{
			"./app & docker compose up -d db && sleep infinity",
			"go run . & docker run -d db && tail -f /dev/null",
			"./app & docker exec db seed && tail -f app.log",
		} {
			if err := refuseEngineCommand(cmdWithCmdTypeFlag("native", true), bgCmd); err != nil {
				t.Fatalf("--cmd-type native on %q: want nil, got %v", bgCmd, err)
			}
		}
		if err := refuseEngineCommand(cmdWithCmdTypeFlag("docker-compose", true), "docker compose exec -T app pytest"); err != nil {
			t.Fatalf("--cmd-type docker-compose on docker compose exec: want nil, got %v", err)
		}
		if err := refuseEngineCommand(cmdWithCmdTypeFlag("", true), "docker exec app go test ./..."); err == nil || !strings.Contains(err.Error(), "`docker exec`") {
			t.Fatalf("--cmd-type=\"\" on docker exec: want ExecUnsupported, got %v", err)
		}
		if err := refuseEngineCommand(cmdWithCmdTypeFlag("docker-compose", true), "docker compose up -d db && podman run --rm app"); err == nil || !strings.Contains(err.Error(), "Podman") {
			t.Fatalf("--cmd-type docker-compose on mixed docker+podman chain: want Podman refusal, got %v", err)
		}
		if got := explicitCmdType(cmdWithCmdTypeFlag("native", true)); got != "native" {
			t.Fatalf("explicitCmdType(native, changed=true) = %q, want native", got)
		}
		if got := explicitCmdType(cmdWithCmdTypeFlag("native", false)); got != "" {
			t.Fatalf("explicitCmdType(native, changed=false) = %q, want empty", got)
		}
		if got := explicitCmdType(cmdWithCmdTypeFlag("", true)); got != "" {
			t.Fatalf("explicitCmdType(\"\", changed=true) = %q, want empty", got)
		}
	})
}

// TestContainerClassificationCorpusGuard runs the full embedded command corpus
// extracted from repo tests, workflows, and targeted container/host forms
// against baseline FindDockerCmd kinds and refusal invariants:
//   - utils.FindDockerCmd must match main's baseline kind on every single row;
//   - engine.RunsInContainer must cover every Invocation row and every
//     IsDockerCmd(FindDockerCmd) row except explicitly listed dependency-prefix
//     host commands (allowedDepPrefixBeforeHost);
//   - no previously accepted native or compose-launch command may be newly
//     refused unless explicitly listed (container exec and allowlisted wrapped/
//     detached/keepalive container starts);
//   - on native-kind rows, CLI refusal must agree with engine.RunsInContainer
//     on every single row.
func TestContainerClassificationCorpusGuard(t *testing.T) {
	var rows []struct {
		Cmd         string `json:"cmd"`
		BaseKind    string `json:"baseKind"`
		BaseRefused bool   `json:"baseRefused"`
	}
	if err := json.Unmarshal(containerClassificationCorpusJSON, &rows); err != nil {
		t.Fatalf("unmarshal corpus: %v", err)
	}
	if len(rows) < 1760 {
		t.Fatalf("corpus unexpectedly small: %d rows", len(rows))
	}

	// Non-exec container starts newly refused via RunsInContainer (wrapped starts,
	// compose watch behind wrappers, standalone/keepalive wrapped detached starts,
	// escaped-backslash starts, Windows .exe compose, and mixed-engine chains
	// whose foreground app runs in Podman).
	allowedNonExecNewRefusals := map[string]bool{
		"PORT=1 docker run -dp 8080:80 img":                                      true,
		"A=${FOO:-bar} docker run --rm app":                                      true,
		"A=${FOO:-bar} podman run --rm app":                                      true,
		"A=${FOO:-bar} sudo docker compose up":                                   true,
		"A=${X} docker run app":                                                  true,
		`A=a\ b docker run --rm app`:                                             true,
		`A=a\"b docker run --rm app`:                                             true,
		`A=a\'b docker run --rm app`:                                             true,
		`A=x\\ docker run -d img`:                                                true,
		"sudo -E docker run -d img":                                              true,
		`A=x\\${Y} docker run app`:                                               true,
		`A=x\\\"y docker run app`:                                                true,
		`C:\Docker\docker-compose.exe up`:                                        true,
		"cd . && COMPOSE_FILE=${CI_COMPOSE:-ci.yml} docker compose up":           true,
		"docker compose up -d && sudo -E podman run app":                         true,
		"docker compose up -d db && podman run --rm app":                         true,
		"docker run -d db && podman run app":                                     true,
		"env A=1 docker compose up -d && docker compose logs -f":                 true,
		"env A=1 docker compose watch":                                           true,
		"go test ./... && docker compose up -d db":                               true,
		"sudo -E docker compose up -d app && sudo -E docker compose logs -f app": true,
		"sudo -E docker compose watch":                                           true,
		"sudo -E docker run -d app && docker logs -f app":                        true,
		"sudo -E docker run -d app && sleep infinity":                            true,
		"sudo -E docker compose up -d app && sleep infinity":                     true,
		`A=x\\ docker run -d app && sleep infinity`:                              true,
		"A=1 docker run -d app && sleep infinity":                                true,
		"./app & docker compose up -d db && sleep infinity":                      true,
		"go run . & docker run -d db && tail -f /dev/null":                       true,
	}

	// Dependency-prefix commands where FindDockerCmd sees the leading docker/podman
	// prefix, while RunsInContainer classifies the foreground host app command as host.
	allowedDepPrefixBeforeHost := map[string]bool{
		"docker compose exec -T db psql -c 'select 1' && ./app":                                 true,
		"docker compose exec -T db sh -c 'until pg_isready; do sleep 1; done' && go test ./...": true,
		"docker compose ps -a\n// --format json":                                                true,
		"docker-compose up -d && go test ./...":                                                 true,
		"docker compose up -d db && go test ./...":                                              true,
		"docker compose up --build -d && sleep 10 && npm test":                                  true,
		"docker compose -f deps.yml -p deps up -d && ./app":                                     true,
		"docker compose -f deps.yml up --detach && ./app":                                       true,
		"docker compose up --wait db && ./app":                                                  true,
		"docker compose up -d && nerdctl exec app pytest":                                       true,
		"docker run --use-api-socket -d img && ./app":                                           true,
		"docker run -d --name db postgres && npm test":                                          true,
		"docker run -dp 5432:5432 postgres && ./app":                                            true,
		"docker start db && go test ./...":                                                      true,
		"podman compose down && ./app":                                                          true,
		"podman compose restart db && ./app":                                                    true,
		"podman compose up -d && ./app":                                                         true,
		"podman container start pg && go run .":                                                 true,
		"podman run --detach postgres; ./app":                                                   true,
		"podman run -itd postgres; ./app":                                                       true,
		"podman start pg && go run .":                                                           true,
	}

	seenNewRefusals := make(map[string]bool, len(allowedNonExecNewRefusals))
	seenDepPrefix := make(map[string]bool, len(allowedDepPrefixBeforeHost))
	for _, r := range rows {
		gotKind := utils.FindDockerCmd(r.Cmd)
		if gotKind != utils.CmdType(r.BaseKind) {
			t.Errorf("FindDockerCmd(%q) = %q, want baseline %q", r.Cmd, gotKind, r.BaseKind)
		}

		ricEngine, ricOK := engine.RunsInContainer(r.Cmd)
		if utils.IsDockerCmd(gotKind) && !ricOK && !allowedDepPrefixBeforeHost[r.Cmd] {
			t.Errorf("union invariant broken for %q: IsDockerCmd(FindDockerCmd=%q)=true but RunsInContainer=(%q, false)", r.Cmd, gotKind, ricEngine)
		}
		if allowedDepPrefixBeforeHost[r.Cmd] {
			seenDepPrefix[r.Cmd] = true
			if ricOK {
				t.Errorf("dependency-prefix host command %q should have RunsInContainer=false, got (%q, true)", r.Cmd, ricEngine)
			}
		}
		if invEng, invOK := engine.Invocation(r.Cmd); invOK && (!ricOK || ricEngine != invEng) {
			t.Errorf("Invocation union broken for %q: Invocation=(%q, true) but RunsInContainer=(%q, %v)", r.Cmd, invEng, ricEngine, ricOK)
		}

		refErr := refuseEngineCommand(cmdWithCmdTypeFlag("", false), r.Cmd)
		_, isExec := engine.ExecInvocation(r.Cmd)

		if !r.BaseRefused && refErr != nil {
			if !isExec {
				if !allowedNonExecNewRefusals[r.Cmd] {
					t.Errorf("previously accepted command newly refused: %q (kind=%q, err=%v)", r.Cmd, gotKind, refErr)
				} else {
					seenNewRefusals[r.Cmd] = true
				}
			}
		}
		if r.BaseRefused && refErr == nil {
			t.Errorf("previously refused command newly allowed: %q (kind=%q)", r.Cmd, gotKind)
		}

		if !utils.IsDockerCmd(gotKind) && (refErr != nil) != ricOK {
			t.Errorf("native CLI/RunsInContainer mismatch for %q: refErr=%v != RunsInContainer=(%q, %v)",
				r.Cmd, refErr, ricEngine, ricOK)
		}
	}
	for cmd := range allowedNonExecNewRefusals {
		if !seenNewRefusals[cmd] {
			t.Errorf("stale allowedNonExecNewRefusals entry (not newly refused in corpus): %q", cmd)
		}
	}
	for cmd := range allowedDepPrefixBeforeHost {
		if !seenDepPrefix[cmd] {
			t.Errorf("stale allowedDepPrefixBeforeHost entry (not present in corpus): %q", cmd)
		}
	}
}

// TestValidateMockFlagsSetsExplicitCommandType verifies that ValidateFlags sets
// cfg.ExplicitCommandType only when --cmd-type is passed with a non-empty value,
// so mock's proven-mode gate honours explicit --cmd-type native just as the CLI does.
func TestValidateMockFlagsSetsExplicitCommandType(t *testing.T) {
	original := NativeCommandSupported
	t.Cleanup(func() { NativeCommandSupported = original })
	RegisterNativeCommandSupport(func(string, string) bool { return true })
	t.Cleanup(viper.Reset)

	cases := []struct {
		name         string
		flags        []string
		wantType     string
		wantExplicit bool
	}{
		{
			name:         "explicit --cmd-type native on dependency-prefix host run",
			flags:        []string{"-c", "docker compose up -d db && go test ./...", "--cmd-type", "native"},
			wantType:     string(utils.Native),
			wantExplicit: true,
		},
		{
			name:         "auto-detected native without --cmd-type flag",
			flags:        []string{"-c", "cd svc && docker compose up -d db && go test ./..."},
			wantType:     string(utils.Native),
			wantExplicit: false,
		},
		{
			name:         "explicitly empty --cmd-type= falls back to detection",
			flags:        []string{"-c", "go test ./...", "--cmd-type="},
			wantType:     string(utils.Native),
			wantExplicit: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			dir := t.TempDir()
			t.Chdir(dir)
			cmd, cfg, c := mockVerbCmd(t, dir, "record")
			if err := cmd.ParseFlags(append(tc.flags, "-p", dir)); err != nil {
				t.Fatalf("ParseFlags: %v", err)
			}
			if err := c.PreProcessFlags(cmd); err != nil {
				t.Fatalf("PreProcessFlags: %v", err)
			}
			if err := c.ValidateFlags(context.Background(), cmd); err != nil {
				t.Fatalf("ValidateFlags: %v", err)
			}
			if cfg.CommandType != tc.wantType || cfg.ExplicitCommandType != tc.wantExplicit {
				t.Fatalf("got (CommandType=%q, ExplicitCommandType=%v), want (%q, %v)",
					cfg.CommandType, cfg.ExplicitCommandType, tc.wantType, tc.wantExplicit)
			}
		})
	}
}

// TestValidateMockFlagsProductionDefaultsExplicitCommandType builds the
// configurator from config.New(), whose cmdType default is "native" so the
// --cmd-type flag's default value is "native". This pins that cobra's Changed
// guard prevents the production default or keploy.yml cmdType from spoofing
// ExplicitCommandType.
func TestValidateMockFlagsProductionDefaultsExplicitCommandType(t *testing.T) {
	original := NativeCommandSupported
	t.Cleanup(func() { NativeCommandSupported = original })
	RegisterNativeCommandSupport(func(string, string) bool { return true })
	t.Cleanup(viper.Reset)

	cases := []struct {
		name, yml    string
		flags        []string
		wantType     string
		wantExplicit bool
	}{
		{"default-noflag-compose", "", []string{"-c", "docker compose up -d app && docker compose logs -f app"}, "docker-compose", false},
		{"default-noflag-cdsvc-dep", "", []string{"-c", "cd svc && docker compose up -d db && go test ./..."}, "native", false},
		{"yml-native-noflag", "cmdType: native\n", []string{"-c", "docker run -d app && sleep infinity"}, "docker-run", false},
		{"yml-native-noflag-host", "cmdType: native\n", []string{"-c", "go test ./..."}, "native", false},
		{"flag-empty", "", []string{"-c", "cd svc && docker compose up -d db && go test ./...", "--cmd-type="}, "native", false},
		{"flag-native", "", []string{"-c", "docker compose up -d db && go test ./...", "--cmd-type", "native"}, "native", true},
	}

	for _, tc := range cases {
		for _, verb := range []string{"record", "replay"} {
			t.Run(tc.name+"/"+verb, func(t *testing.T) {
				viper.Reset()
				dir := t.TempDir()
				t.Chdir(dir)
				if tc.yml != "" {
					if err := os.WriteFile(filepath.Join(dir, "keploy.yml"), []byte(tc.yml), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				cfg := config.New()
				c := NewCmdConfigurator(zap.NewNop(), cfg)
				root := &cobra.Command{Use: "keploy"}
				root.PersistentFlags().String("config-path", dir, "")
				mockCmd := &cobra.Command{Use: "mock"}
				sub := &cobra.Command{Use: verb}
				mockCmd.AddCommand(sub)
				root.AddCommand(mockCmd)
				if err := c.addMockFlags(sub); err != nil {
					t.Fatal(err)
				}
				if def := sub.Flags().Lookup("cmd-type").DefValue; def != string(utils.Native) {
					t.Fatalf("production --cmd-type default = %q, want %q", def, utils.Native)
				}
				if err := sub.ParseFlags(append(tc.flags, "-p", dir)); err != nil {
					t.Fatalf("ParseFlags: %v", err)
				}
				if err := c.PreProcessFlags(sub); err != nil {
					t.Fatalf("PreProcessFlags: %v", err)
				}
				cfg.ExplicitCommandType = true // must be overwritten from the flag alone
				if err := c.ValidateFlags(context.Background(), sub); err != nil {
					t.Fatalf("ValidateFlags: %v", err)
				}
				if cfg.CommandType != tc.wantType || cfg.ExplicitCommandType != tc.wantExplicit {
					t.Fatalf("got (CommandType=%q, Explicit=%v), want (%q, %v)", cfg.CommandType, cfg.ExplicitCommandType, tc.wantType, tc.wantExplicit)
				}
			})
		}
	}
}
