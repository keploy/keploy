package engine

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// withRegistry runs the test against an empty registry and Docker active, and
// puts back whatever was there.
func withRegistry(t *testing.T) {
	t.Helper()
	mu.Lock()
	saved, savedActive := preparers, active
	preparers, active = map[string]Preparer{}, dockerRuntime
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		preparers, active = saved, savedActive
		mu.Unlock()
	})
}

func TestDetect(t *testing.T) {
	for cmd, want := range map[string]string{
		"docker run --name app img":             Docker,
		"docker compose up":                     Docker,
		"podman run --name app img":             Podman,
		"PODMAN run app":                        Podman,
		"sudo podman start -a app":              Podman,
		"sudo -E podman compose up":             Podman,
		"env FOO=bar /usr/bin/podman run img":   Podman,
		"podman-compose -f c.yml up":            Podman,
		"/usr/local/bin/podman-compose up":      Podman,
		"make up":                               Docker,
		"./run-podman.sh":                       Docker,
		"npm run podman":                        Docker,
		"podman ps":                             Podman, // the engine it runs, starting nothing
		"":                                      Docker,
		"sudo docker run --pid=host podman-img": Docker,
		"sudo -u alice podman run img":          Podman,
		"timeout 600 podman compose up":         Podman,
		"/usr/bin/sudo podman start -a app":     Podman,
		"podman --remote run img":               Podman,
		"docker --context remote compose up":    Docker,
		"podman -c machine run img":             Podman,
		"podman --connection machine run img":   Podman,
		"podman --log-level debug run img":      Podman,
		"podman kube play app.yaml":             Podman,
		"podman pod start app":                  Podman,
		// run's command after its service is the container's, not compose's.
		"sudo -E docker compose run --rm migrate ./migrate -d": "docker",
		"sudo -E docker compose up web -t 30":                  "docker",
		"docker -H tcp://h:2375 run app":                       "docker",
	} {
		if got := Detect(cmd); got != want {
			t.Errorf("Detect(%q) = %q, want %q", cmd, got, want)
		}
	}
}

// A command runs its application in a container when one of its commands
// starts one in the foreground, with the engine as its program. A detached
// start only starts a dependency, and the engine as an argument is no start
// at all.
func TestInvocationIsTheApplications(t *testing.T) {
	for cmd, want := range map[string]string{
		// The application runs in the container.
		"docker build -t app . && docker run --name app app":           Docker,
		"cd svc && podman run --name app img":                          Podman,
		"podman compose up 2>&1 | tee up.log":                          Podman,
		"echo starting; nohup podman run app &":                        Podman,
		"podman run --rm app || true":                                  Podman,
		"podman run app ; echo done":                                   Podman,
		"podman-compose up && echo finished":                           Podman,
		"podman run \\\n  --rm --name app img":                         Podman,
		"podman run \\\r\n  --rm app":                                  Podman,
		"podman run app | grep ready && ./app":                         Podman,
		"timeout -k 5 10m docker run app":                              Docker,
		"nice -n 10 env -u DOCKER_HOST FOO=1 docker run app":           Docker,
		"sudo -u docker docker run app":                                Docker,
		"sudo -H docker run app":                                       Docker,
		"sudo -Eu alice podman run app":                                Podman,
		"sudo --preserve-env=PATH podman run app":                      Podman,
		`C:\Docker\docker.exe run app`:                                 Docker,
		`"C:\Program Files\Docker\docker.exe" run app`:                 Docker,
		"'podman' run app":                                             Podman,
		"taskset 0x3 podman run app":                                   Podman,
		"cd svc&&podman-compose up":                                    Podman,
		"(cd svc && podman compose up)":                                Podman,
		"podman run app > run.log 2>&1":                                Podman,
		"FOO='a b' podman run app":                                     Podman,
		"podman start -a app":                                          Podman,
		"podman container run --rm app":                                Podman,
		"podman kube play app.yaml":                                    Podman,
		"docker compose run --rm migrate && go run .":                  Docker,
		"docker compose watch":                                         Docker,
		"sudo -E docker compose watch":                                 Docker,
		"env A=1 docker compose watch":                                 Docker,
		"A=${FOO:-bar} docker run --rm app":                            Docker,
		`A=a\ b docker run --rm app`:                                   Docker,
		"A=${FOO:-bar} podman run --rm app":                            Podman,
		"A=${FOO:-bar} sudo docker compose up":                         Docker,
		"cd . && COMPOSE_FILE=${CI_COMPOSE:-ci.yml} docker compose up": Docker,
		// Detaching is read before the image or service, not after it.
		"sudo -E docker compose up start":             "docker",
		"sudo -E docker run --rm img ./server -dev":   "docker",
		"docker run -p 8080:80 -e X=-d img":           "docker",
		"docker run -p8080:80 --name app img":         "docker",
		"docker compose -p proj up --scale web=2 web": "docker",
		"taskset -c 0-3 sudo -E docker run img":       "docker",
		"podman pod start app":                        Podman,
		// The application runs on the host; the engine starts a dependency,
		// detached, or is an argument.
		"cd svc && podman compose up -d db && go run .":                                "",
		"make deps && podman run -d -p 5432:5432 postgres && ./app":                    "",
		"podman run -itd postgres; ./app":                                              "",
		"podman run --detach postgres; ./app":                                          "",
		"docker compose up --wait db && ./app":                                         "",
		"docker compose -f deps.yml up --detach && ./app":                              "",
		"podman start pg && go run .":                                                  "",
		"podman container start pg && go run .":                                        "",
		"npm run podman start":                                                         "",
		"yarn docker start":                                                            "",
		"go run ./cmd/podman start":                                                    "",
		"python app.py --backend podman run":                                           "",
		"sudo -E ./manage.sh docker start":                                             "",
		"sudo -E node docker run":                                                      "",
		"cd svc && docker compose down -v && docker compose up -d db && go run .":      "",
		"cd svc && docker compose pull && docker compose up -d db && go run .":         "",
		"make build && docker compose build && docker compose up -d && ./app":          "",
		"cd . && docker compose exec -T db psql -c 'select 1' && ./app":                "",
		"cd . && docker container rm -f pg; docker run -d --name pg postgres && ./app": "",
		"cd . && docker-compose down && docker-compose up -d && ./app":                 "",
		"cd . && podman pod rm -f mypod && ./app":                                      "",
		"podman kube down app.yaml && ./app":                                           "",
		"docker compose -f deps.yml -p deps up -d && ./app":                            "",
		"docker run -dp 5432:5432 postgres && ./app":                                   "",
		"podman compose restart db && ./app":                                           "",
		// compose up takes options after its services; options keep their case.
		"cd svc && docker compose up db -d && go run .":                     "",
		"cd svc && docker compose up db redis --detach && go run .":         "",
		"cd svc && docker compose up db --wait && go run .":                 "",
		"cd svc && docker-compose up db -d && go run .":                     "",
		"cd . && docker run -P -d --name db postgres && ./app":              "",
		"cd . && docker compose up -V -d db && ./app":                       "",
		"cd . && docker compose run -T -d migrate && ./app":                 "",
		"cd . && docker compose up -dV db && ./app":                         "",
		"docker run --use-api-socket -d img && ./app":                       "",
		"podman --log-level=debug run -d db && ./app":                       "",
		"cd . && podman run --tls-verify -d img && ./app":                   "",
		"cd . && podman run --no-hostname --rootfs -d /srv/rootfs && ./app": "",
		"sh -c 'podman run app'":                                            "",
		"echo 'podman run app'":                                             "",
		"cafe podman run app":                                               "",
		"":                                                                  "",
	} {
		got, _ := Invocation(cmd)
		if got != want {
			t.Errorf("Invocation(%q) = %q, want %q", cmd, got, want)
		}
	}
}

func TestRunsInContainer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cmd    string
		want   string
		wantOK bool
	}{
		// Bare container commands
		{"docker run", "docker run --rm app", Docker, true},
		{"sudo docker run", "sudo docker run --rm app", Docker, true},
		{"docker compose run", "docker compose run --rm tests", Docker, true},
		{"docker-compose up", "docker-compose up --abort-on-container-exit", Docker, true},
		{"inline env compose", "COMPOSE_FILE=ci.yml docker compose up", Docker, true},
		{"sudo podman compose", "sudo podman compose up", Podman, true},
		{"standalone docker start", "docker start app", Docker, true},
		{"standalone docker compose up -d", "docker compose up -d", Docker, true},
		{"standalone sudo -E docker run -d", "sudo -E docker run -d img", Docker, true},

		// Wrapper forms
		{"sudo -E docker compose", "sudo -E docker compose run --rm tests", Docker, true},
		{"env A=1 docker compose", "env A=1 docker compose run --rm tests", Docker, true},
		{"full path docker compose", "/usr/bin/docker compose run --rm tests", Docker, true},
		{"docker --context x compose", "docker --context x compose run --rm tests", Docker, true},
		{"A=1 docker run", "A=1 docker run --rm app", Docker, true},
		{"env A=1 podman run", "env A=1 podman run --rm app", Podman, true},

		// Container exec (foreground, wrapped, final, or followed only by teardown/trailer)
		{"docker exec", "docker exec app go test ./...", Docker, true},
		{"docker exec with flags", "docker exec -it -e CI=1 -w /app app pytest -q", Docker, true},
		{"docker container exec", "docker container exec app go test ./...", Docker, true},
		{"docker compose exec", "docker compose exec -T app pytest", Docker, true},
		{"docker compose -f exec", "docker compose -f ci.yml exec -T -e FOO=1 app pytest", Docker, true},
		{"docker-compose exec", "docker-compose exec app go test ./...", Docker, true},
		{"podman exec", "podman exec app go test ./...", Podman, true},
		{"podman container exec", "podman container exec app pytest", Podman, true},
		{"podman compose exec", "podman compose exec -T app pytest", Podman, true},
		{"podman-compose exec", "podman-compose exec app pytest", Podman, true},
		{"wrapped sudo -E docker exec", "sudo -E docker exec app pytest", Docker, true},
		{"wrapped env path context exec", "env A=1 /usr/bin/docker --context prod exec -e K=V app go test ./...", Docker, true},
		{"A=1 docker exec", "A=1 docker exec app go test ./...", Docker, true},
		{"cd then docker exec", "cd svc && docker exec app go test ./...", Docker, true},
		{"docker exec then compose down", "docker exec app go test ./... && docker compose down", Docker, true},
		{"docker exec with || true trailer", "docker exec app go test ./... || true", Docker, true},
		{"docker exec with || /bin/true trailer", "docker exec app go test ./... || /bin/true", Docker, true},
		{"docker exec with ; echo done trailer", "docker exec app go test ./... ; echo done", Docker, true},
		{"docker exec with rc teardown exit trailer", "docker exec app go test ./...; rc=$?; docker compose down; exit $rc", Docker, true},
		{"docker exec piped to tee", "docker exec app go test ./... 2>&1 | tee test.log", Docker, true},
		{"docker exec bash |& tee", "docker exec app go test ./... |& tee test.log", Docker, true},
		{"docker exec multiline pipe to tee", "docker exec app go test ./... |\n  tee test.log", Docker, true},
		{"docker exec piped to tee then compose down", "docker exec app go test ./... | tee out.log && docker compose down", Docker, true},
		{"docker exec then piped compose down", "docker exec app go test ./... && docker compose down | tee down.log", Docker, true},
		{"compose up -d then compose exec", "docker compose up -d && docker compose exec -T app pytest", Docker, true},
		{"docker run -d then docker exec", "docker run -d db && docker exec app go test ./...", Docker, true},
		{"docker run -d then podman exec", "docker run -d db && podman exec app pytest", Podman, true},
		{"compose up -d then podman run", "docker compose up -d db && podman run --rm app", Podman, true},
		{"windows docker.exe exec", `C:\Docker\docker.exe exec app pytest`, Docker, true},
		{"windows docker-compose.exe exec", `C:\Docker\docker-compose.exe exec app pytest`, Docker, true},
		{"windows docker-compose.exe up", `C:\Docker\docker-compose.exe up`, Docker, true},
		{"standalone docker exec -d", "docker exec -d app worker", Docker, true},

		// Compose chains, leading-env brace expansions/escapes, watch, and newline-split direct prefixes (union with FindDockerCmd)
		{"compose build then up", "docker compose build && docker compose up", Docker, true},
		{"compose down -v then up --build", "docker compose down -v && docker compose up --build --abort-on-container-exit", Docker, true},
		{"compose pull then up", "docker compose pull && docker compose up --abort-on-container-exit", Docker, true},
		{"compose up -d db then up app", "docker compose up -d db && docker compose up app", Docker, true},
		{"COMPOSE_FILE default expansion", "COMPOSE_FILE=${CI_COMPOSE:-ci.yml} docker compose run --rm tests", Docker, true},
		{"APP_CONTAINER brace expansion", "APP_CONTAINER=${PREFIX}-app docker compose up", Docker, true},
		{"chained env brace fallback", "A=1 B=${A:-fallback} docker compose up", Docker, true},
		{"escaped space env assignment", `APP_CONTAINER=a\ b docker compose up`, Docker, true},
		{"docker compose watch", "docker compose watch", Docker, true},
		{"docker compose -f watch", "docker compose -f ci.yml watch", Docker, true},
		{"sudo -E docker compose watch", "sudo -E docker compose watch", Docker, true},
		{"env A=1 docker compose watch", "env A=1 docker compose watch", Docker, true},
		{"env brace docker run", "A=${FOO:-bar} docker run --rm app", Docker, true},
		{"env bslash docker run", `A=a\ b docker run --rm app`, Docker, true},
		{"env brace docker exec", "A=${FOO:-bar} docker exec app pytest", Docker, true},
		{"env bslash docker exec", `A=a\ b docker exec app pytest`, Docker, true},
		{"env brace compose exec", "COMPOSE_FILE=${CI_COMPOSE:-ci.yml} docker compose exec -T app pytest", Docker, true},
		{"env bslash compose exec", `APP_CONTAINER=a\ b docker compose exec -T app pytest`, Docker, true},
		{"env brace podman run", "A=${FOO:-bar} podman run --rm app", Podman, true},
		{"env brace sudo compose", "A=${FOO:-bar} sudo docker compose up", Docker, true},
		{"cd then env brace compose", "cd . && COMPOSE_FILE=${CI_COMPOSE:-ci.yml} docker compose up", Docker, true},
		{"setup exec then compose up", "docker compose exec -T db migrate && docker compose up app", Docker, true},
		{"env cmdsub escaped paren compose down", `A=$(echo \() docker compose down`, Docker, true},
		{"env backtick escaped compose down", "A=`echo \\`foo\\`` docker compose down", Docker, true},
		{"env bracket arith compose down", "A=$[1 + 2] docker compose down", Docker, true},
		{"env pid $$ followed by subshell compose down", "A=$$(echo a b) docker compose down", "", false},
		{"env pid $$ followed by brace compose down", "A=$${x y} docker compose down", "", false},
		{"env pid $$ followed by bracket compose down", "A=$$[1 + 2] docker compose down", "", false},
		{"env escaped squote docker run", `A=a\'b docker run --rm app`, Docker, true},
		{"env escaped dquote docker run", `A=a\"b docker run --rm app`, Docker, true},
		{"env escaped squote compose exec", `APP_CONTAINER=a\'b docker compose exec -T app pytest`, Docker, true},
		{"env escaped dquote compose exec", `APP_CONTAINER=a\"b docker compose exec -T app pytest`, Docker, true},
		{"env ansic unclosed quote compose down", `A=$'a\'b' docker compose down`, "", false},
		{"env escaped space compose down", `APP_CONTAINER=a\ b docker compose down`, Docker, true},
		{"env brace default with space compose down", "A=${X:-a b} docker compose down", Docker, true},
		{"escaped backslash before docker run", `A=x\\ docker run app`, Docker, true},
		{"escaped backslash before docker run --rm", `A=x\\ docker run --rm app`, Docker, true},
		{"escaped backslash MSG before docker run", `MSG=a\\ docker run --rm app`, Docker, true},
		{"escaped backslash Windows dir before docker run", `DIR=C:\work\\ docker run --rm app`, Docker, true},
		{"escaped backslash before full path docker compose", `A=x\\ /usr/bin/docker compose up`, Docker, true},
		{"escaped backslash before podman run", `A=x\\ podman run app`, Podman, true},
		{"escaped backslash before quoted value and docker run", `A=x\\"y z" docker run app`, Docker, true},
		{"double escaped backslash before docker run", `A=x\\\\ docker run app`, Docker, true},
		{"escaped backslash before docker exec", `A=x\\ docker exec app go test ./...`, Docker, true},
		{"escaped backslash before compose exec", `A=x\\ docker compose exec -T app pytest`, Docker, true},
		{"background docker exec followed by wait", "docker exec app go test ./... & wait", Docker, true},
		{"background compose exec followed by wait", "docker compose exec -T app pytest & wait", Docker, true},
		// Keepalive trailers mean the container IS the foreground application.
		{"detached docker run then sleep infinity", "docker run -d app && sleep infinity", Docker, true},
		{"detached docker run then sleep inf", "docker run -d app && sleep inf", Docker, true},
		{"detached docker run then sleep +inf", "docker run -d app && sleep +inf", Docker, true},
		{"detached docker run then sleep +infinity", "docker run -d app && sleep +infinity", Docker, true},
		{"detached compose up -d then sleep infinity", "docker compose up -d app && sleep infinity", Docker, true},
		{"detached compose up -d then tail -f dev null", "docker compose up -d app && tail -f /dev/null", Docker, true},
		{"detached docker run then tail -F dev null", "docker run -d app && tail -F /dev/null", Docker, true},
		{"detached docker run then tail --follow dev null", "docker run -d app && tail --follow=name /dev/null", Docker, true},
		{"detached docker run then tail -qf", "docker run -d app && tail -qf app.log", Docker, true},
		{"detached docker run then tail -fn0", "docker run -d app && tail -fn0 app.log", Docker, true},
		{"detached docker run then tail -c +1 -f", "docker run -d app && tail -c +1 -f app.log", Docker, true},
		{"docker start then sleep infinity", "docker start app && sleep infinity", Docker, true},
		{"docker container run -d then sleep infinity", "docker container run -d app && sleep infinity", Docker, true},
		{"sudo docker run -d then sleep infinity", "sudo -E docker run -d app && sleep infinity", Docker, true},
		{"sudo compose up -d then sleep infinity", "sudo -E docker compose up -d app && sleep infinity", Docker, true},
		{"escaped backslash docker run -d then sleep infinity", `A=x\\ docker run -d app && sleep infinity`, Docker, true},
		{"env compose up -d then sleep infinity", "A=1 docker compose up -d app && sleep infinity", Docker, true},
		{"detached docker run then wait", "docker run -d app && wait", Docker, true},
		{"detached docker run then docker logs -f", "docker run -d --name app img && docker logs -f app", Docker, true},
		{"background host before compose up -d and sleep infinity", "./app & docker compose up -d db && sleep infinity", Docker, true},
		{"background host before docker run -d and tail -f", "go run . & docker run -d db && tail -f /dev/null", Docker, true},
		{"background host before docker exec and tail -f", "./app & docker exec db seed && tail -f app.log", Docker, true},
		// Foreground attached run --rm before host stays container (fail-closed via Invocation).
		{"foreground docker run --rm migrate then go test", "docker run --rm migrate && go test ./...", Docker, true},
		{"foreground compose run --rm migrate then go test", "docker compose run --rm migrate && go test ./...", Docker, true},
		{"standalone compose ps", "docker compose ps", Docker, true},
		{"compose ps then echo trailer stays container", "docker compose ps && echo ok", Docker, true},
		{"standalone compose logs -f", "docker compose logs -f", Docker, true},
		{"newline docker compose", "docker\ncompose up -d db\n./app", Docker, true},
		{"newline docker run", "docker\nrun --rm app\n./app", Docker, true},
		{"newline podman run", "podman\n run app", Podman, true},

		// Setup exec or detached dependency followed by host command -> HOST
		{"detached compose up -d dep then go test", "docker compose up -d db && go test ./...", "", false},
		{"detached docker run -d dep then npm test", "docker run -d --name db postgres && npm test", "", false},
		{"detached docker start dep then go test", "docker start db && go test ./...", "", false},
		{"setup compose exec dep then host app", "docker compose exec -T db psql -c 'select 1' && ./app", "", false},
		{"cd svc detached compose up -d then go test", "cd svc && docker compose up -d db && go test ./...", "", false},
		{"cd svc detached docker run -d then npm test", "cd svc && docker run -d --name db postgres && npm test", "", false},
		{"cd svc detached docker start then go test", "cd svc && docker start db && go test ./...", "", false},
		{"cd svc setup compose exec then host app", "cd svc && docker compose exec -T db psql -c 'select 1' && ./app", "", false},
		{"sudo detached compose up -d then go test", "sudo docker compose up -d db && go test ./...", "", false},
		{"docker-compose up -d then go test", "docker-compose up -d && go test ./...", "", false},
		{"compose down then host app", "docker compose down && ./app", "", false},
		{"compose rm then host app", "docker compose rm -f && ./app", "", false},
		{"compose stop then host app", "docker compose stop db && ./app", "", false},
		{"compose kill then host app", "docker compose kill db && ./app", "", false},
		{"compose build then host test", "docker compose build && go test ./...", "", false},
		{"compose pull then host test", "docker compose pull && go test ./...", "", false},
		{"compose ps then host app", "docker compose ps && ./app", "", false},
		{"compose config then host app", "docker compose config && ./app", "", false},
		{"compose logs then host app", "docker compose logs db && ./app", "", false},
		{"compose create then host app", "docker compose create db && ./app", "", false},
		{"compose ls then host app", "docker compose ls && ./app", "", false},
		{"compose version then host app", "docker compose version && ./app", "", false},
		{"compose images then host app", "docker compose images && ./app", "", false},
		{"compose top then host app", "docker compose top && ./app", "", false},
		{"compose pause then host app", "docker compose pause db && ./app", "", false},
		{"compose unpause then host app", "docker compose unpause db && ./app", "", false},
		{"compose push then host app", "docker compose push app && ./app", "", false},
		{"compose cp then host app", "docker compose cp db:/out . && ./app", "", false},
		{"compose port then host app", "docker compose port db 5432 && ./app", "", false},
		{"finite sleep after detached compose is host", "cd . && docker compose up -d db && sleep 1", "", false},
		{"variable sleep after detached run is host", "docker run -d app && sleep $T", "", false},
		{"finite sleep before host test is host", "docker compose up --build -d && sleep 10 && npm test", "", false},
		{"tail double-dash -f after detached run is host", "docker run -d app && tail -- -f", "", false},
		{"finite tail after exec is host", "docker exec -T db psql -c 'select 1' && tail -n 20 report.txt", "", false},
		{"setup compose exec then host app", "cd . && docker compose exec -T db psql -c 'select 1' && ./app", "", false},
		{"setup docker exec piped then host app", "docker exec -T db psql -c 'select 1' | grep -q 1 && ./app", "", false},
		{"setup docker exec then host tests", "docker exec -T db psql -c 'select 1' && go test ./...", "", false},
		{"setup background docker exec wait then host app", "docker exec -T db seed & wait && ./app", "", false},
		{"docker exec or host report", "docker exec app go test ./... || ./report.sh", "", false},
		{"detached docker exec then host tests", "docker exec -d app worker && go test ./...", "", false},
		{"exec followed by report cat", "docker exec app go test ./...; cat results.xml", "", false},
		{"exec followed by make report", "docker exec app pytest && make report", "", false},
		{"detached compose dep then host app", "cd svc && docker compose up -d db && go run .", "", false},
		{"detached docker run dep then host app", "make deps && docker run -d -p 5432:5432 postgres && ./app", "", false},
		{"newline detached compose then host tests", "FOO=1\ndocker compose up -d && go test ./...", "", false},
		{"setup exec then echo piped to host app", "docker exec -T db psql -c 'select 1' && echo ready | ./app", "", false},

		// Non-engine CLIs (nerdctl) and shell-wrapped commands (top-level only)
		{"nerdctl exec", "nerdctl exec app go test ./...", "", false},
		{"nerdctl run", "nerdctl run --rm app", "", false},
		{"sudo nerdctl compose", "sudo nerdctl compose up", "", false},
		{"bash -c docker run", "bash -c 'docker run --rm app'", "", false},
		{"sh -c docker compose", `sh -c "docker compose up"`, "", false},
		{"bash -lc docker compose run", "bash -lc 'docker compose run --rm tests'", "", false},

		// Native host commands
		{"empty", "", "", false},
		{"go test", "go test -p 1 -json ./...", "", false},
		{"pytest", "pytest -q", "", false},
		{"host test then compose down", "go test ./... && docker compose down", "", false},
		{"DOCKER_HOST env native", "DOCKER_HOST=unix:///var/run/docker.sock go test ./...", "", false},
		{"npm script docker exec", "npm run docker exec", "", false},
		{"docker exec as arg", "python app.py --backend docker exec", "", false},
		{"echo docker run", "echo docker run app", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := RunsInContainer(tc.cmd)
			if ok != tc.wantOK || got != tc.want {
				t.Errorf("RunsInContainer(%q) = (%q, %v), want (%q, %v)", tc.cmd, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// The engine a docker-mode command drives is the first one it runs to launch
// containers, detached or not.
func TestDetectTakesDetachedStartsToo(t *testing.T) {
	for cmd, want := range map[string]string{
		"podman compose up -d && ./app":                 Podman,
		"cd svc && podman compose up -d db && go run .": Podman,
		"podman run app || true":                        Podman,
		"sudo -E podman run img || true":                Podman,
		"podman compose down && ./app":                  Podman, // the engine it runs, starting nothing
		"make up":                                       Docker,
	} {
		if got := Detect(cmd); got != want {
			t.Errorf("Detect(%q) = %q, want %q", cmd, got, want)
		}
	}
}

func TestDockerIsAlwaysSupportedAndPodmanOnlyWhenRegistered(t *testing.T) {
	withRegistry(t)
	if !Supported(Docker) {
		t.Fatal("Docker must be supported without registration")
	}
	if Supported(Podman) {
		t.Fatal("Podman must not be supported until a build registers it")
	}
	Register(Podman, func(context.Context, *zap.Logger) (Runtime, error) { return Runtime{Name: Podman}, nil })
	if !Supported(Podman) {
		t.Fatal("a registered engine must be supported")
	}
}

// The refusal for a Podman app names the install command keploy prints
// everywhere, which writes nothing in the directory it runs in. The one it
// named before saved the installer as ./install.sh first.
func TestThePodmanRefusalNamesTheInstallCommand(t *testing.T) {
	err := Unsupported(Podman)
	if !strings.Contains(err.Error(), models.InstallCommand) {
		t.Fatalf("the refusal must name the install command %q, got %q", models.InstallCommand, err)
	}
	if strings.Contains(err.Error(), "-O") {
		t.Fatalf("the refusal names a command that saves the installer in the working directory: %q", err)
	}
}

func TestPrepareRefusesAnUnregisteredEngine(t *testing.T) {
	withRegistry(t)
	err := Prepare(context.Background(), zap.NewNop(), Podman)
	if err == nil {
		t.Fatal("preparing an unregistered engine must fail")
	}
	if !strings.Contains(err.Error(), "Podman") || !strings.Contains(err.Error(), "https://keploy.io/install.sh") {
		t.Fatalf("the refusal must name Podman and say where to get a keploy that supports it, got %q", err)
	}
	if got := Active(); got.Name != Docker {
		t.Fatalf("a failed Prepare must leave Docker active, got %q", got.Name)
	}
}

func TestPrepareMakesARegisteredEngineActiveAndExportsItsEndpoint(t *testing.T) {
	withRegistry(t)
	t.Setenv("DOCKER_HOST", "unix:///var/run/docker.sock")
	// DOCKER_HOST was keploy's, from a docker context (UseDockerContext).
	t.Setenv(ContextEnv, "rancher-desktop")
	t.Setenv(ContextHostEnv, "unix:///var/run/docker.sock")
	want := Runtime{
		Name:              Podman,
		CLI:               "/usr/bin/podman",
		Compose:           []string{"/usr/bin/podman", "compose"},
		Host:              "unix:///run/podman/podman.sock",
		AgentSecurityOpts: []string{"label=disable", "seccomp=unconfined"},
	}
	Register(Podman, func(context.Context, *zap.Logger) (Runtime, error) { return want, nil })

	if err := Prepare(context.Background(), zap.NewNop(), Podman); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	got := Active()
	if got.Name != want.Name || got.CLI != want.CLI || strings.Join(got.Compose, " ") != strings.Join(want.Compose, " ") ||
		strings.Join(got.AgentSecurityOpts, ",") != strings.Join(want.AgentSecurityOpts, ",") {
		t.Fatalf("Active() = %+v, want %+v", got, want)
	}
	if h := os.Getenv("DOCKER_HOST"); h != want.Host {
		t.Fatalf("DOCKER_HOST = %q, want the engine's endpoint %q", h, want.Host)
	}
	// The engine's endpoint is no docker context's: the markers that said
	// so are gone, for this process and the ones it starts.
	if got := DockerHostContext(); got != "" {
		t.Fatalf("DockerHostContext() = %q after Prepare, want \"\"", got)
	}
	for _, k := range []string{ContextEnv, ContextHostEnv} {
		if v, set := os.LookupEnv(k); set {
			t.Fatalf("%s = %q after Prepare, want it unset", k, v)
		}
	}

	// Back to Docker: its runtime, and the environment's endpoint is left as
	// it is (Docker's Host is empty).
	if err := Prepare(context.Background(), zap.NewNop(), Docker); err != nil {
		t.Fatalf("Prepare(Docker): %v", err)
	}
	if got := Active(); got.Name != Docker || got.CLI != "docker" {
		t.Fatalf("after Prepare(Docker), Active() = %+v", got)
	}
}

func TestPrepareReportsAPreparerFailure(t *testing.T) {
	withRegistry(t)
	boom := errors.New("no podman binary")
	Register(Podman, func(context.Context, *zap.Logger) (Runtime, error) { return Runtime{}, boom })
	err := Prepare(context.Background(), zap.NewNop(), Podman)
	if !errors.Is(err, boom) {
		t.Fatalf("Prepare must wrap the preparer's error, got %v", err)
	}
	if got := Active(); got.Name != Docker {
		t.Fatalf("a failed Prepare must leave Docker active, got %q", got.Name)
	}
}

// Docker's agent needs label=disable: on an SELinux host the agent container
// is otherwise denied bpf(2) and never starts.
func TestDockerAgentRunsWithoutSELinuxConfinement(t *testing.T) {
	withRegistry(t)
	opts := Active().AgentSecurityOpts
	if len(opts) != 1 || opts[0] != "label=disable" {
		t.Fatalf("Docker's agent security options = %v, want [label=disable]", opts)
	}
}

// What keploy runs its own commands with is never empty, whatever a preparer
// returns: an empty compose argv would make every compose teardown panic.
func TestPrepareFillsWhatAPreparerLeftEmpty(t *testing.T) {
	withRegistry(t)
	t.Setenv("DOCKER_HOST", "")
	Register(Podman, func(context.Context, *zap.Logger) (Runtime, error) { return Runtime{}, nil })
	if err := Prepare(context.Background(), zap.NewNop(), Podman); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	got := Active()
	if got.Name != Podman || got.CLI != Podman || strings.Join(got.Compose, " ") != "podman compose" {
		t.Fatalf("Active() = %+v, want name, CLI and compose filled from the engine's name", got)
	}
}

// A port mapping is read from a docker or podman run's (or create's, or
// compose run's) own options, before its image or service: a native app's
// -p, a container's own argument after its image, another program's -p and
// compose's project are none. A mapping is the word as the command writes
// it, its quotes and its variables kept.
func TestPublishesAreTheRunsOwnOptions(t *testing.T) {
	for _, c := range []struct {
		cmd  string
		want []string
	}{
		{"docker run -p 8080:80 img", []string{"8080:80"}},
		{"docker run --rm -p 8080:80 --name app img -p S3CR3T", []string{"8080:80"}},
		{"docker run -p8080:80 -p=9090:90 --publish 7070:70 --publish=6060:60 img", []string{"8080:80", "9090:90", "7070:70", "6060:60"}},
		{"sudo -E docker run -itp 8080:80 img", []string{"8080:80"}},
		{"PORT=1 docker run -dp 8080:80 img", []string{"8080:80"}},
		{"docker --context prod container run -p 8080:80 img", []string{"8080:80"}},
		{"podman container create -p 8080:80 img", []string{"8080:80"}},
		{"docker create -p 8080:80 img", []string{"8080:80"}},
		{"docker network create n && docker run --network n -p 8080:80 img", []string{"8080:80"}},
		{`docker run -p "${PORT:-8080}:80" -p ${PORT}:81 -p '$PORT:82' img`, []string{`"${PORT:-8080}:80"`, "${PORT}:81", "'$PORT:82'"}},
		{"docker compose run --rm -p 8080:80 app -p S3CR3T", []string{"8080:80"}},
		{"docker-compose -p shop run --publish=9090:90 app", []string{"9090:90"}},
		// No mapping.
		{"./app --user admin -p S3CR3T", nil},
		{`./app -p "$APP_PASSWORD"`, nil},
		{"java -jar app.jar -p S3CR3T", nil},
		{"sshpass -p S3CR3T ./app", nil},
		{"docker run --rm img -p S3CR3T", nil},
		{`docker run img sh -c "./app -p S3CR3T"`, nil},
		{"docker run -e -p=1 --name -p img", nil},
		{"docker exec app ./cli -p S3CR3T", nil},
		{"docker compose -p shop up", nil},
		{"docker-compose -p shop up -d", nil},
		{"docker start -a app", nil},
		{"mysql -uroot -p S3CR3T shop && docker ps", nil},
	} {
		if got := Publishes(c.cmd); !slices.Equal(got, c.want) {
			t.Errorf("Publishes(%q) = %q, want %q", c.cmd, got, c.want)
		}
	}
}

// Compose's own options are the words between compose and its subcommand,
// of the compose command that runs the application: a later program's
// words, a container's own arguments after compose run's service, and a
// subcommand's options are none of them. So a -p there is no project.
func TestComposeOptionsAreComposesOwn(t *testing.T) {
	for _, c := range []struct {
		cmd  string
		want []string
	}{
		{"docker compose -p shop -f a.yml up", []string{"-p", "shop", "-f", "a.yml"}},
		{`docker compose -p "quoted" --project-directory '/srv/q' -f - up`, []string{"-p", "quoted", "--project-directory", "/srv/q", "-f", "-"}},
		{"docker compose -p up up --build", []string{"-p", "up"}},
		{"docker compose -pshop up", []string{"-pshop"}},
		{"docker compose --workdir /srv -p shop up", []string{"--workdir", "/srv", "-p", "shop"}},
		{"docker compose --insecure-registry r.example -p shop up", []string{"--insecure-registry", "r.example", "-p", "shop"}},
		{"docker-compose -p v1 up", []string{"-p", "v1"}},
		{"podman compose --project-name=pod up", []string{"--project-name=pod"}},
		{"podman-compose -p pc up", []string{"-p", "pc"}},
		{"docker --context prod compose -p ctx up", []string{"-p", "ctx"}},
		{"sudo -E COMPOSE_X=1 docker compose -p s up", []string{"-p", "s"}},
		// A shell's command is read as the command line it is.
		{"sh -c 'docker compose -p shop up'", []string{"-p", "shop"}},
		{`bash -lc "cd /srv && docker compose --project-directory /srv -p shop up"`, []string{"--project-directory", "/srv", "-p", "shop"}},
		// Another program's -p, a container's and a subcommand's: none.
		{"docker compose run --rm app ./tool -p S3CR3T", []string{}},
		{"./seed.sh -p S3CR3T && docker compose up", []string{}},
		{"docker compose up -d db && mysql -uroot -p S3CR3T shop && docker compose up app", []string{}},
		{"docker compose up app -p S3CR3T", []string{}},
		{"docker compose exec app sh -c 'tool -p S3CR3T'", []string{}},
		{"sshpass -p S3CR3T docker compose up", nil},
		// Of several, the one that runs the application attached.
		{"docker compose -p infra up -d && docker compose -p app up", []string{"-p", "app"}},
		{"docker compose -p old down && docker compose up", []string{}},
		{"docker compose -p deps up -d", []string{"-p", "deps"}},
		{"docker compose -p x ps", []string{"-p", "x"}},
		// Parameter expansions, escaped spaces, escaped backslashes, and compose watch.
		{"docker compose -f ${FILE} up", []string{"-f", "${FILE}"}},
		{"docker compose -f ${COMPOSE_FILE:-docker-compose.yml} -p app up --build", []string{"-f", "${COMPOSE_FILE:-docker-compose.yml}", "-p", "app"}},
		{"docker compose --project-directory ${PWD} up", []string{"--project-directory", "${PWD}"}},
		{"docker compose -p ${PROJECT:-shop} up", []string{"-p", "${PROJECT:-shop}"}},
		{`docker compose -f my\ file.yml up`, []string{"-f", "my file.yml"}},
		{"docker compose -f a.yml watch && docker compose -f b.yml up", []string{"-f", "a.yml"}},
		{"docker compose -f a.yml up -d && docker compose -f b.yml watch", []string{"-f", "b.yml"}},
		{"bash -c 'docker compose -f ${F} up'", []string{"-f", "${F}"}},
		{`A=x\\ docker compose -f a.yml up`, []string{"-f", "a.yml"}},
		{`docker compose -f C:\\work\\dc.yml up`, []string{"-f", `C:\\work\\dc.yml`}},
		// No compose.
		{"./app -p S3CR3T", nil},
		{"docker run -p 8080:80 img", nil},
		{"sh ./start.sh -p S3CR3T", nil},
	} {
		got := ComposeOptions(c.cmd)
		if !slices.Equal(got, c.want) || (got == nil) != (c.want == nil) {
			t.Errorf("ComposeOptions(%q) = %q, want %q", c.cmd, got, c.want)
		}
	}
}
