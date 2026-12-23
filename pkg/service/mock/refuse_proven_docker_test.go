package mock

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/platform/engine"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
)

// TestRefuseProvenDockerMatchesRunsInContainer verifies that refuseProvenDocker
// agrees with engine.RunsInContainer across every bare, wrapped, exec, setup-
// before-host, and native command form for both record and replay when
// KEPLOY_PROVEN=1 (whether CommandType was auto-detected via FindDockerCmd or
// explicitly set to native), refuses from-container with empty Command, and
// returns nil when KEPLOY_PROVEN is unset.
func TestRefuseProvenDockerMatchesRunsInContainer(t *testing.T) {
	commands := []string{
		"docker run --rm app",
		"sudo docker run --rm app",
		"docker container run --rm app",
		"docker compose run --rm tests",
		"docker-compose up --abort-on-container-exit",
		"COMPOSE_FILE=ci.yml docker compose up",
		"COMPOSE_FILE=${CI_COMPOSE:-ci.yml} docker compose run --rm tests",
		"APP_CONTAINER=${PREFIX}-app docker compose up",
		"COMPOSE_PROFILES=${PROFILE} docker compose up",
		"A=1 B=${A:-fallback} docker compose up",
		`APP_CONTAINER=a\ b docker compose up`,
		"docker compose watch",
		"docker compose -f ci.yml watch",
		"sudo -E docker compose watch",
		"env A=1 docker compose watch",
		"docker compose exec -T db migrate && docker compose up app",
		"COMPOSE_FILE=${CI_COMPOSE:-ci.yml} docker compose exec -T app pytest",
		`APP_CONTAINER=a\ b docker compose exec -T app pytest`,
		"A=${FOO:-bar} docker run --rm app",
		`A=a\ b docker run --rm app`,
		"A=${FOO:-bar} docker exec app pytest",
		`A=a\ b docker exec app pytest`,
		"A=${FOO:-bar} podman run --rm app",
		"A=${FOO:-bar} sudo docker compose up",
		"cd . && COMPOSE_FILE=${CI_COMPOSE:-ci.yml} docker compose up",
		`A=$(echo \() docker compose down`,
		"A=`echo \\`foo\\`` docker compose down",
		"A=$[1 + 2] docker compose down",
		"A=$$(echo a b) docker compose down",
		"A=$${x y} docker compose down",
		"A=$$[1 + 2] docker compose down",
		`A=a\'b docker run --rm app`,
		`A=a\"b docker run --rm app`,
		`APP_CONTAINER=a\'b docker compose exec -T app pytest`,
		`APP_CONTAINER=a\"b docker compose exec -T app pytest`,
		`A=$'a\'b' docker compose down`,
		`APP_CONTAINER=a\ b docker compose down`,
		"A=${X:-a b} docker compose down",
		`A=x\\ docker run app`,
		`A=x\\ docker run --rm app`,
		`MSG=a\\ docker run --rm app`,
		`DIR=C:\work\\ docker run --rm app`,
		`A=x\\ /usr/bin/docker compose up`,
		`A=x\\ podman run app`,
		`A=x\\"y z" docker run app`,
		`A=x\\\\ docker run app`,
		`A=x\\ docker exec app go test ./...`,
		`A=x\\ docker compose exec -T app pytest`,
		"docker exec app go test ./... & wait",
		"docker compose exec -T app pytest & wait",
		"docker compose build && docker compose up",
		"docker compose down -v && docker compose up --build --abort-on-container-exit",
		"docker compose pull && docker compose up --abort-on-container-exit",
		"docker compose up -d db && docker compose up app",
		"docker\ncompose up -d db\n./app",
		"docker\nrun --rm app\n./app",
		"podman\n run app",
		"docker compose up -d",
		"docker start app",
		"sudo podman compose up",
		"sudo -E docker compose run --rm tests",
		"env A=1 docker compose run --rm tests",
		"/usr/bin/docker compose run --rm tests",
		"docker --context x compose run --rm tests",
		"A=1 docker run --rm app",
		"docker.exe run --rm app",
		"docker compose up -d db && podman run --rm app",
		"docker compose up -d db && sudo -E docker run --rm app",
		"docker exec app go test ./...",
		"docker container exec app go test ./...",
		"docker compose exec -T app pytest",
		"docker-compose exec app pytest",
		"docker compose up -d && docker compose exec -T app pytest",
		"docker run -d db && docker exec app go test ./...",
		"docker run -d db && podman exec app pytest",
		"docker start db && docker exec app go test ./...",
		"sudo -E docker compose exec -T app pytest",
		"cd svc && docker compose exec -T app pytest",
		"podman exec app go test ./...",
		"podman container exec app pytest",
		"podman compose exec -T app pytest",
		"podman-compose exec app pytest",
		"sudo -E podman compose exec -T app pytest",
		"sudo -E docker exec app pytest",
		"cd svc && docker exec app go test ./...",
		"docker exec app go test ./... && docker compose down",
		"docker exec app go test ./... && docker compose down | tee down.log",
		"docker exec app go test ./... || true",
		"docker exec app go test ./... || /bin/true",
		"docker exec app go test ./...; rc=$?; docker compose down; exit $rc",
		"docker exec app go test ./... 2>&1 | tee test.log",
		"docker exec app go test ./... |& tee test.log",
		"docker exec app go test ./... |\n  tee test.log",
		`C:\Docker\docker.exe exec app pytest`,
		`C:\Docker\docker-compose.exe exec app pytest`,
		"cd . && docker compose exec -T db psql -c 'select 1' && ./app",
		"docker exec -T db psql -c 'select 1' && go test ./...",
		"docker exec -T db psql -c 'select 1' | grep -q 1 && ./app",
		"docker exec -T db seed & wait && ./app",
		"docker exec app go test ./... || ./report.sh",
		"docker compose up -d db && go test ./...",
		"docker compose ps && ./app",
		"docker compose config && ./app",
		"docker compose logs db && ./app",
		"docker compose create db && ./app",
		"docker run -d app && sleep infinity",
		"docker compose up -d app && tail -f /dev/null",
		"sudo -E docker run -d app && sleep infinity",
		"docker run --rm migrate && go test ./...",
		"docker run -d --name db postgres && npm test",
		"docker start db && go test ./...",
		"docker compose exec -T db psql -c 'select 1' && ./app",
		"cd svc && docker compose up -d db && go test ./...",
		"cd svc && docker run -d --name db postgres && npm test",
		"cd svc && docker start db && go test ./...",
		"cd svc && docker compose exec -T db psql -c 'select 1' && ./app",
		"docker exec app go test ./...; cat results.xml",
		"docker exec app pytest && make report",
		"cd svc && docker compose up -d db && go run .",
		"make deps && docker run -d -p 5432:5432 postgres && ./app",
		"FOO=1\ndocker compose up -d && go test ./...",
		"nerdctl exec app go test ./...",
		"nerdctl run --rm app",
		"sudo nerdctl compose up",
		"bash -c 'docker run --rm app'",
		`sh -c "docker compose up"`,
		"bash -lc 'docker compose run --rm tests'",
		"go test -p 1 -json ./...",
		"pytest -q",
		"go test ./... && docker compose down",
		"DOCKER_HOST=unix:///var/run/docker.sock go test ./...",
		"npm run docker exec",
		"python app.py --backend docker exec",
		"echo docker run app",
	}

	for _, cmd := range commands {
		t.Run(cmd, func(t *testing.T) {
			_, inContainer := engine.RunsInContainer(cmd)
			detected := utils.FindDockerCmd(cmd)
			for _, tc := range []struct {
				cmdType    string
				wantRefuse bool
			}{
				{string(detected), utils.IsDockerCmd(detected) || inContainer},
				{string(utils.Native), inContainer},
			} {
				svc := &mockService{
					config: &config.Config{
						Command:     cmd,
						CommandType: tc.cmdType,
					},
				}

				t.Setenv(provenswitch.Env, "1")
				for _, verb := range []string{"record", "replay"} {
					err := svc.refuseProvenDocker(verb)
					if (err != nil) != tc.wantRefuse {
						t.Fatalf("PROVEN=1 cmdType=%q verb=%s cmd=%q: refuseProvenDocker err=%v, wantRefuse=%v", tc.cmdType, verb, cmd, err, tc.wantRefuse)
					}
				}

				t.Setenv(provenswitch.Env, "")
				for _, verb := range []string{"record", "replay"} {
					if err := svc.refuseProvenDocker(verb); err != nil {
						t.Fatalf("PROVEN=\"\" cmdType=%q verb=%s cmd=%q: unexpected error %v", tc.cmdType, verb, cmd, err)
					}
				}
			}
		})
	}

	// Dependency-prefix host runs with native CommandType must be accepted under KEPLOY_PROVEN=1
	// (foreground app runs on the host; detached start or finished exec is a dependency).
	t.Run("dependency-prefix-host-native-allowed", func(t *testing.T) {
		depHostCmds := []string{
			"docker compose up -d db && go test ./...",
			"docker compose ps && ./app",
			"docker compose config && ./app",
			"docker compose logs db && ./app",
			"docker compose create db && ./app",
			"docker run -d --name db postgres && npm test",
			"docker start db && go test ./...",
			"docker compose exec -T db psql -c 'select 1' && ./app",
			"cd svc && docker compose up -d db && go test ./...",
			"cd svc && docker run -d --name db postgres && npm test",
			"cd svc && docker start db && go test ./...",
			"cd svc && docker compose exec -T db psql -c 'select 1' && ./app",
		}
		t.Setenv(provenswitch.Env, "1")
		for _, cmd := range depHostCmds {
			svc := &mockService{
				config: &config.Config{
					Command:     cmd,
					CommandType: string(utils.Native),
				},
			}
			for _, verb := range []string{"record", "replay"} {
				if err := svc.refuseProvenDocker(verb); err != nil {
					t.Fatalf("PROVEN=1 native dep-prefix verb=%s cmd=%q: want nil, got %v", verb, cmd, err)
				}
			}
		}
	})

	// Escaped-backslash container commands must be refused under KEPLOY_PROVEN=1 even when CommandType is native.
	t.Run("escaped-backslash-container-refused", func(t *testing.T) {
		escapedBslashCmds := []string{
			`A=x\\ docker run app`,
			`A=x\\ docker run --rm app`,
			`MSG=a\\ docker run --rm app`,
			`DIR=C:\work\\ docker run --rm app`,
			`A=x\\ /usr/bin/docker compose up`,
			`A=x\\ podman run app`,
			`A=x\\"y z" docker run app`,
			`A=x\\\\ docker run app`,
		}
		t.Setenv(provenswitch.Env, "1")
		for _, cmd := range escapedBslashCmds {
			svc := &mockService{
				config: &config.Config{
					Command:     cmd,
					CommandType: string(utils.Native),
				},
			}
			for _, verb := range []string{"record", "replay"} {
				err := svc.refuseProvenDocker(verb)
				if err == nil {
					t.Fatalf("PROVEN=1 native escaped-backslash verb=%s cmd=%q: want refusal, got nil", verb, cmd)
				}
				if !strings.Contains(err.Error(), "--cmd-type native") {
					t.Fatalf("PROVEN=1 refusal for verb=%s cmd=%q should name --cmd-type native, got %v", verb, cmd, err)
				}
			}
		}
	})

	// Explicit --cmd-type native is honoured in mock under KEPLOY_PROVEN=1 just as in the CLI,
	// while explicit --cmd-type docker-compose stays refused.
	t.Run("explicit-cmd-type-native-honoured", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		for _, cmd := range []string{
			"docker compose up -d db && go test ./...",
			"docker compose ps && ./app",
			"docker compose config && ./app",
			"docker compose logs db && ./app",
			"docker compose create db && ./app",
			"docker run -d app && sleep infinity",
			"docker compose up -d app && tail -f /dev/null",
			"sudo -E docker run -d app && sleep infinity",
			"docker run --rm migrate && go test ./...",
			"docker run -d --name db postgres && npm test",
			"docker start db && go test ./...",
			"docker compose exec -T db psql -c 'select 1' && ./app",
			"docker compose up",
			"sudo -E docker compose run --rm tests",
			"docker exec app go test ./...",
		} {
			svc := &mockService{
				config: &config.Config{
					Command:             cmd,
					CommandType:         string(utils.Native),
					ExplicitCommandType: true,
				},
			}
			for _, verb := range []string{"record", "replay"} {
				if err := svc.refuseProvenDocker(verb); err != nil {
					t.Fatalf("PROVEN=1 explicit --cmd-type native verb=%s cmd=%q: want nil, got %v", verb, cmd, err)
				}
			}
		}

		// Explicit docker-compose stays refused under KEPLOY_PROVEN=1.
		svcDC := &mockService{
			config: &config.Config{
				Command:             "docker compose up",
				CommandType:         string(utils.DockerCompose),
				ExplicitCommandType: true,
			},
		}
		for _, verb := range []string{"record", "replay"} {
			if err := svcDC.refuseProvenDocker(verb); err == nil {
				t.Fatalf("PROVEN=1 explicit --cmd-type docker-compose verb=%s: want refusal, got nil", verb)
			}
		}
	})

	// from-container with empty Command stays refused under KEPLOY_PROVEN=1 and allowed when unset.
	t.Run("from-container-empty-command", func(t *testing.T) {
		svc := &mockService{
			config: &config.Config{
				Command:     "",
				CommandType: string(utils.FromContainer),
			},
		}
		t.Setenv(provenswitch.Env, "1")
		for _, verb := range []string{"record", "replay"} {
			if err := svc.refuseProvenDocker(verb); err == nil {
				t.Fatalf("PROVEN=1 verb=%s from-container: want refusal, got nil", verb)
			}
		}
		t.Setenv(provenswitch.Env, "")
		for _, verb := range []string{"record", "replay"} {
			if err := svc.refuseProvenDocker(verb); err != nil {
				t.Fatalf("PROVEN=\"\" verb=%s from-container: unexpected error %v", verb, err)
			}
		}
	})
}
