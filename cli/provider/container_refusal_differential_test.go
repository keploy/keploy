package provider

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/platform/engine"
	"go.keploy.io/server/v3/utils"
)

// TestContainerClassificationDifferential pins that every OSS container refusal
// caller agrees with engine.RunsInContainer on every command form (bare docker
// and podman, wrapper forms, foreground/final/piped/trailer exec, setup exec
// before a host command, detached dependency before a host command, and native
// host commands), while keeping utils.FindDockerCmd scoped strictly to
// rewriteable forms.
func TestContainerClassificationDifferential(t *testing.T) {
	cases := []struct {
		name              string
		cmd               string
		wantContainer     bool
		wantEngine        string
		wantRewriteable   bool   // utils.IsDockerCmd(utils.FindDockerCmd(cmd))
		wantRefuseUnfixed bool   // refuseEngineCommand(cmd, "") returns non-nil
		wantErrSubstr     string // optional expected substring in refuseEngineCommand error
	}{
		// Rewriteable Docker commands: FindDockerCmd recognizes them; refuseEngineCommand allows Docker (refuses unsupported Podman).
		{"docker run", "docker run --rm app", true, engine.Docker, true, false, ""},
		{"sudo docker run", "sudo docker run --rm app", true, engine.Docker, true, false, ""},
		{"docker container run", "docker container run --rm app", true, engine.Docker, true, false, ""},
		{"docker compose run", "docker compose run --rm tests", true, engine.Docker, true, false, ""},
		{"docker-compose up", "docker-compose up --abort-on-container-exit", true, engine.Docker, true, false, ""},
		{"COMPOSE_FILE compose", "COMPOSE_FILE=ci.yml docker compose up", true, engine.Docker, true, false, ""},
		{"standalone docker compose up -d", "docker compose up -d", true, engine.Docker, true, false, ""},
		{"standalone docker start", "docker start app", true, engine.Docker, true, false, ""},
		{"sudo podman compose", "sudo podman compose up", true, engine.Podman, true, true, "Podman"},

		// 5 wrapper forms + Windows .exe + detached-prefix mixed/wrapped chains:
		// FindDockerCmd stays Native (not directly rewriteable), engine.RunsInContainer is true,
		// and refuseEngineCommand refuses every one.
		{"sudo -E docker compose", "sudo -E docker compose run --rm tests", true, engine.Docker, false, true, "would run as a host process"},
		{"env A=1 docker compose", "env A=1 docker compose run --rm tests", true, engine.Docker, false, true, "would run as a host process"},
		{"full path docker compose", "/usr/bin/docker compose run --rm tests", true, engine.Docker, false, true, "would run as a host process"},
		{"docker --context x compose", "docker --context x compose run --rm tests", true, engine.Docker, false, true, "would run as a host process"},
		{"A=1 docker run", "A=1 docker run --rm app", true, engine.Docker, false, true, "would run as a host process"},
		{"windows docker.exe run", "docker.exe run --rm app", true, engine.Docker, false, true, "would run as a host process"},
		{"detached compose then podman run", "docker compose up -d db && podman run --rm app", true, engine.Podman, false, true, "Podman"},
		{"detached compose then wrapped docker run", "docker compose up -d db && sudo -E docker run --rm app", true, engine.Docker, false, true, "would run as a host process"},

		// Container exec forms (foreground, final, wrapped, piped, teardown trailer, Windows .exe):
		// none are rewriteable by FindDockerCmd; every one is caught by
		// engine.RunsInContainer and refused by refuseEngineCommand.
		{"docker exec", "docker exec app go test ./...", true, engine.Docker, false, true, "`docker exec`"},
		{"docker container exec", "docker container exec app go test ./...", true, engine.Docker, false, true, "`docker exec`"},
		{"docker compose exec", "docker compose exec -T app pytest", true, engine.Docker, false, true, "`docker exec`"},
		{"docker-compose exec", "docker-compose exec app pytest", true, engine.Docker, false, true, "`docker exec`"},
		{"compose up -d then compose exec", "docker compose up -d && docker compose exec -T app pytest", true, engine.Docker, false, true, "`docker exec`"},
		{"docker run -d then docker exec", "docker run -d db && docker exec app go test ./...", true, engine.Docker, false, true, "`docker exec`"},
		{"docker run -d then podman exec", "docker run -d db && podman exec app pytest", true, engine.Podman, false, true, "Podman"},
		{"docker start then docker exec", "docker start db && docker exec app go test ./...", true, engine.Docker, false, true, "`docker exec`"},
		{"sudo -E docker compose exec", "sudo -E docker compose exec -T app pytest", true, engine.Docker, false, true, "`docker exec`"},
		{"cd then docker compose exec", "cd svc && docker compose exec -T app pytest", true, engine.Docker, false, true, "`docker exec`"},
		{"podman exec", "podman exec app go test ./...", true, engine.Podman, false, true, "Podman"},
		{"podman container exec", "podman container exec app pytest", true, engine.Podman, false, true, "Podman"},
		{"podman compose exec", "podman compose exec -T app pytest", true, engine.Podman, false, true, "Podman"},
		{"podman-compose exec", "podman-compose exec app pytest", true, engine.Podman, false, true, "Podman"},
		{"sudo -E podman compose exec", "sudo -E podman compose exec -T app pytest", true, engine.Podman, false, true, "Podman"},
		{"sudo -E docker exec", "sudo -E docker exec app pytest", true, engine.Docker, false, true, "`docker exec`"},
		{"cd then docker exec", "cd svc && docker exec app go test ./...", true, engine.Docker, false, true, "`docker exec`"},
		{"docker exec then compose down", "docker exec app go test ./... && docker compose down", true, engine.Docker, false, true, "`docker exec`"},
		{"docker exec then piped compose down", "docker exec app go test ./... && docker compose down | tee down.log", true, engine.Docker, false, true, "`docker exec`"},
		{"docker exec || true", "docker exec app go test ./... || true", true, engine.Docker, false, true, "`docker exec`"},
		{"docker exec || /bin/true", "docker exec app go test ./... || /bin/true", true, engine.Docker, false, true, "`docker exec`"},
		{"docker exec rc teardown exit", "docker exec app go test ./...; rc=$?; docker compose down; exit $rc", true, engine.Docker, false, true, "`docker exec`"},
		{"docker exec piped to tee", "docker exec app go test ./... 2>&1 | tee test.log", true, engine.Docker, false, true, "`docker exec`"},
		{"docker exec bash |& tee", "docker exec app go test ./... |& tee test.log", true, engine.Docker, false, true, "`docker exec`"},
		{"docker exec multiline pipe to tee", "docker exec app go test ./... |\n  tee test.log", true, engine.Docker, false, true, "`docker exec`"},
		{"windows docker.exe exec", `C:\Docker\docker.exe exec app pytest`, true, engine.Docker, false, true, "`docker exec`"},
		{"windows docker-compose.exe exec", `C:\Docker\docker-compose.exe exec app pytest`, true, engine.Docker, false, true, "`docker exec`"},

		// Setup exec or detached dependency followed by host command -> HOST across every caller.
		{"setup compose exec then host", "cd . && docker compose exec -T db psql -c 'select 1' && ./app", false, "", false, false, ""},
		{"bare setup compose exec then host", "docker compose exec -T db psql -c 'select 1' && ./app", false, "", false, false, ""},
		{"setup docker exec then host", "docker exec -T db psql -c 'select 1' && go test ./...", false, "", false, false, ""},
		{"setup docker exec piped then host", "docker exec -T db psql -c 'select 1' | grep -q 1 && ./app", false, "", false, false, ""},
		{"detached compose dep then host", "cd svc && docker compose up -d db && go run .", false, "", false, false, ""},
		{"bare detached compose dep then host", "docker compose up -d db && ./app", false, "", false, false, ""},
		{"case-sensitive -P -d docker run dep then host", "docker run -P -d --name db postgres && ./app", false, "", false, false, ""},
		{"case-sensitive -V -d compose up dep then host", "docker compose up -V -d db && ./app", false, "", false, false, ""},
		{"case-sensitive -T -d compose run dep then host", "docker compose run -T -d migrate && ./app", false, "", false, false, ""},
		{"case-sensitive COMPOSE_FILE -V -d dep then host", "COMPOSE_FILE=ci.yml docker compose up -V -d db && ./app", false, "", false, false, ""},
		{"case-sensitive -Vd compose up dep then host", "docker compose up -Vd db && ./app", false, "", false, false, ""},
		{"newline detached start dep then host -a", "docker start db\n./app -a", false, "", false, false, ""},
		{"detached docker run dep then host", "make deps && docker run -d -p 5432:5432 postgres && ./app", false, "", false, false, ""},
		{"bare detached docker run dep then host", "docker run -d -p 5432:5432 postgres && ./app", false, "", false, false, ""},
		{"bare detached docker start dep then host", "docker start db && ./app", false, "", false, false, ""},
		{"newline detached compose then host", "FOO=1\ndocker compose up -d && go test ./...", false, "", false, false, ""},

		// Native host commands -> HOST across every caller.
		{"go test", "go test -p 1 -json ./...", false, "", false, false, ""},
		{"pytest", "pytest -q", false, "", false, false, ""},
		{"docker compose down", "docker compose down", false, "", false, false, ""},
		{"host test then compose down", "go test ./... && docker compose down", false, "", false, false, ""},
		{"DOCKER_HOST native", "DOCKER_HOST=unix:///var/run/docker.sock go test ./...", false, "", false, false, ""},
		{"npm script docker exec", "npm run docker exec", false, "", false, false, ""},
		{"docker exec as arg", "python app.py --backend docker exec", false, "", false, false, ""},
		{"echo docker run", "echo docker run app", false, "", false, false, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotEngine, gotContainer := engine.RunsInContainer(tc.cmd)
			if gotContainer != tc.wantContainer || gotEngine != tc.wantEngine {
				t.Fatalf("engine.RunsInContainer(%q) = (%q, %v), want (%q, %v)", tc.cmd, gotEngine, gotContainer, tc.wantEngine, tc.wantContainer)
			}

			kind := utils.FindDockerCmd(tc.cmd)
			gotRewriteable := utils.IsDockerCmd(kind)
			if gotRewriteable != tc.wantRewriteable {
				t.Fatalf("IsDockerCmd(FindDockerCmd(%q)) = %v (kind=%q), want %v", tc.cmd, gotRewriteable, kind, tc.wantRewriteable)
			}

			refErr := refuseEngineCommand(cmdWithCmdTypeFlag("", false), tc.cmd)
			if (refErr != nil) != tc.wantRefuseUnfixed {
				t.Fatalf("refuseEngineCommand(%q) err=%v, wantRefuse=%v", tc.cmd, refErr, tc.wantRefuseUnfixed)
			}
			if tc.wantErrSubstr != "" && (refErr == nil || !strings.Contains(refErr.Error(), tc.wantErrSubstr)) {
				t.Fatalf("refuseEngineCommand(%q) err=%v, want substring %q", tc.cmd, refErr, tc.wantErrSubstr)
			}

			// Differential invariant: every command RunsInContainer flags must either be
			// directly classified by FindDockerCmd OR refused by refuseEngineCommand,
			// and every host command must be neither.
			caughtByCLI := gotRewriteable || refErr != nil
			if caughtByCLI != gotContainer {
				t.Fatalf("CLI/classifier mismatch for %q: caughtByCLI=%v (rewriteable=%v, refErr=%v) != RunsInContainer=%v",
					tc.cmd, caughtByCLI, gotRewriteable, refErr, gotContainer)
			}
		})
	}

	// Explicit --cmd-type native allows exec (user insists it runs on host);
	// explicit empty --cmd-type="" still refuses exec with ExecUnsupported;
	// explicit --cmd-type docker-compose on a mixed-engine chain still refuses Podman.
	t.Run("explicit_cmd_type_flags", func(t *testing.T) {
		if err := refuseEngineCommand(cmdWithCmdTypeFlag("native", true), "docker exec app go test ./..."); err != nil {
			t.Fatalf("--cmd-type native on docker exec: want nil, got %v", err)
		}
		if err := refuseEngineCommand(cmdWithCmdTypeFlag("", true), "docker exec app go test ./..."); err == nil || !strings.Contains(err.Error(), "`docker exec`") {
			t.Fatalf("--cmd-type=\"\" on docker exec: want ExecUnsupported, got %v", err)
		}
		if err := refuseEngineCommand(cmdWithCmdTypeFlag("docker-compose", true), "docker compose up -d db && podman run --rm app"); err == nil || !strings.Contains(err.Error(), "Podman") {
			t.Fatalf("--cmd-type docker-compose on mixed docker+podman chain: want Podman refusal, got %v", err)
		}
	})
}
