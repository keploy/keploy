package mock

import (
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
			_, wantRefuse := engine.RunsInContainer(cmd)
			for _, cmdType := range []string{string(utils.FindDockerCmd(cmd)), string(utils.Native)} {
				svc := &mockService{
					config: &config.Config{
						Command:     cmd,
						CommandType: cmdType,
					},
				}

				t.Setenv(provenswitch.Env, "1")
				for _, verb := range []string{"record", "replay"} {
					err := svc.refuseProvenDocker(verb)
					if (err != nil) != wantRefuse {
						t.Fatalf("PROVEN=1 cmdType=%q verb=%s cmd=%q: refuseProvenDocker err=%v, wantRefuse=%v", cmdType, verb, cmd, err, wantRefuse)
					}
				}

				t.Setenv(provenswitch.Env, "")
				for _, verb := range []string{"record", "replay"} {
					if err := svc.refuseProvenDocker(verb); err != nil {
						t.Fatalf("PROVEN=\"\" cmdType=%q verb=%s cmd=%q: unexpected error %v", cmdType, verb, cmd, err)
					}
				}
			}
		})
	}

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
