#!/usr/bin/env bash
# E2E: a docker compose dependency that crashes once, after keploy has set up
# its agent, must not cost the run.
#
# Compose aborts `up` when a service the app depends_on exits before it is
# healthy, and keploy retries the bring-up. That retry used to bring the whole
# stack down first, keploy's agent with it, and the agent compose created again
# had none of the setup the run had already given the first one: its record
# streams, its mocks and their filters, its readiness. Its healthcheck never
# passed, the app behind it never started, and the run recorded nothing (or
# failed every test) and exited 0. Now the retry keeps a running agent, and
# keploy sets up again an agent compose starts again (it stops every container
# when the crash is an attached container's exit) or recreates (a recreate
# flag). The app here calls the dependency on every request, so the outgoing
# mocks are recorded and replayed through all of it; both are Python's
# http.server, which answers in HTTP/1.0:
#
#   1. record, `up app` (only the app attached, as the atg lane runs it): the
#      crash leaves the agent running, and the retry reuses it;
#   2. record, `up` (every service attached): compose either keeps the agent
#      as in 1 or stops every container, and keploy sets the agent compose
#      starts again up as before;
#   3. record, `up --always-recreate-deps app`: the retry recreates the agent,
#      always, so it must be set up again;
#   4. test (replay) of 3's recording, `up --always-recreate-deps app`, with
#      the dependency crashing once again: the recreated agent must get the
#      test set's mocks, their filters and its readiness again;
#   5. 3 under the proven switch (KEPLOY_PROVEN=1): the recreated agent, which
#      runs in a container with no Docker socket, must be given keploy's list
#      of the daemon's containers again before its session is made again, so
#      the app's calls to the dependency carry its container key;
#   6. test (replay) of 5's recording under the proven switch, the dependency
#      crashing once again: the retry recreates the agent while the app's
#      container is only created, so the agent keploy sets up again is the
#      one the app runs against from its start. The set must be judged, and
#      pass, with no test charged agent_started_again (that kind is for an
#      agent started again while the application ran on);
#   7. record, a file that needs a variable only the up's own command gives
#      (--env-file): `docker compose ps` cannot load it, so every ps fails, and
#      the retry's decision must come from the daemon.
#   8. mock record with `--pass-through-ports` and `--always-recreate-deps`:
#      when compose stops and recreates the agent on a dependency crash, the
#      stopped agent ends unheld streams with an unasked end marker; the CLI
#      must resume on the restarted agent and record every test case and mock.
#
# Env: RECORD_BIN and REPLAY_BIN (the keploy binaries under test). The agent
# image must be loaded as ghcr.io/keploy/keploy:v3-dev
# (.github/actions/download-image).
set -uo pipefail

# http_mock_count: the app's calls to its dependency are its Http mocks, by
# their kind whole (an Http2 or HttpFault mock is not one).
# shellcheck source=mock-kinds.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/mock-kinds.sh" || exit 1
# shellcheck source=sudo_env.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/sudo_env.sh" || exit 1
# shellcheck source=hang_guard.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/hang_guard.sh" || exit 1

RECORD_BIN="$(command -v "${RECORD_BIN:-keploy}" || echo "${RECORD_BIN:-keploy}")"
REPLAY_BIN="$(command -v "${REPLAY_BIN:-$RECORD_BIN}" || echo "${REPLAY_BIN:-$RECORD_BIN}")"
WORK="$(mktemp -d)"
cd "$WORK" || exit 1
FAIL=0
fail() { echo "FAIL: $*"; FAIL=$((FAIL + 1)); }

cleanup() {
  sudo docker compose down -v --remove-orphans >/dev/null 2>&1 || true
  [ -f mock-retry.yml ] && sudo docker compose -f mock-retry.yml down -v --remove-orphans >/dev/null 2>&1 || true
}
trap 'cleanup; cd /; sudo rm -rf "$WORK"' EXIT

docker image inspect python:3.11-slim >/dev/null 2>&1 || docker pull -q python:3.11-slim >/dev/null

# dep crashes 10s into its first start (after keploy's agent is set up), and
# serves data.json on every later one; the marker lives in a volume, so the
# restart sees it. The app answers each request with dep's data.json.
cat > docker-compose.yml <<'EOF'
services:
  dep:
    image: python:3.11-slim
    command:
      - sh
      - -c
      - |
        if [ -f /data/marker ]; then
          mkdir -p /srv && printf '{"answer": 42}' > /srv/data.json
          exec python -m http.server 8000 --directory /srv
        fi
        touch /data/marker; sleep 10; exit 3
    volumes: ["flaky:/data"]
    healthcheck:
      test: ["CMD", "python", "-c", "import urllib.request; urllib.request.urlopen('http://127.0.0.1:8000/data.json', timeout=2)"]
      interval: 1s
      timeout: 3s
      retries: 20
      start_period: 1s
  app:
    image: python:3.11-slim
    container_name: retryapp
    command:
      - python
      - -c
      - |
        import http.server, urllib.request
        class H(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                body = urllib.request.urlopen("http://dep:8000/data.json", timeout=5).read()
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
            def log_message(self, *a):
                pass
        http.server.ThreadingHTTPServer(("0.0.0.0", 8080), H).serve_forever()
    ports: ["8080:8080"]
    depends_on:
      dep: {condition: service_healthy}
volumes:
  flaky: {}
EOF

# pid_running PID: whether PID still runs, by its state in /proc, which shows
# root's processes to this user too: gone, or a zombie, is not running. Not
# kill -0: keploy runs under sudo here, and while sudo checks its policy it
# holds every uid as root, so kill -0 from this user fails (EPERM) on a sudo
# that is alive, and keploy would be taken for ended before it started.
pid_running() {
  local st
  case $1 in "" | *[!0-9]*) return 1 ;; esac
  { read -r st <"/proc/$1/stat"; } 2>/dev/null || return 1
  st=${st##*) }
  [ "${st%% *}" != Z ]
}

# requests: three requests once the app answers, while keploy runs as $1.
requests() {
  local pid=$1 i
  for i in $(seq 1 120); do
    if curl -s -m 2 -o /dev/null http://localhost:8080/ 2>/dev/null; then break; fi
    pid_running "$pid" || return
    sleep 1
  done
  for i in 1 2 3; do curl -s -m 5 -o /dev/null "http://localhost:8080/?r=$i" 2>/dev/null; done
}

# retried CASE: says how keploy's agent fared in the retry of the dependency
# crash; fails when the crash was not retried. It runs in $(...), so the
# caller records the failure.
retried() {
  local name=$1
  grep -q 'failed to start transiently' "$name.log" || return 1
  if setup_again "$name"; then
    echo "compose started keploy's agent again, and keploy set it up again"
  else
    echo "compose kept keploy's agent running, and the retry reused it"
  fi
}

# setup_again CASE: keploy set up the agent compose started again.
setup_again() { grep -q 'started again by docker compose; set it up again' "$1.log"; }

# record CASE COMMAND: record three requests through a dependency crash.
record() {
  local name=$1 cmd=$2 test_sets tests mocks how rc before=$FAIL
  local debug_args=()
  # verify_ran inspects keploy/agent-debug.log when compose attaches only to app;
  # the agent writes that file only when asked (--debug).
  if [ "${KEPLOY_PROVEN:-}" = 1 ] && [ "${KEPLOY_EXACT_VIEW_VERIFY:-}" = 1 ]; then
    debug_args=(--debug)
  fi
  cleanup
  sudo rm -rf keploy
  # shellcheck disable=SC2024 # the log is this user's, so the shell redirects
  hang_start -k 10 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_PROVEN="${KEPLOY_PROVEN:-}" "$RECORD_BIN" record -c "$cmd" --container-name retryapp \
    --record-timer 60s --disable-tele "${debug_args[@]}" > "$name.log" 2>&1
  local pid=$HANG_PID
  requests "$pid"
  hang_wait "$pid"
  rc=$?
  [ "$rc" -eq 0 ] || fail "$name: keploy record exited $rc"
  # keploy record exits 0 on the guard's TERM too, so a record still
  # running at 180 s is told by the guard, not by its code.
  [ "$HANG_FIRED" = 0 ] || fail "$name: keploy record still ran after 180 s; the hang guard ended it"
  # The commands that attach to the app alone print none of the agent's
  # lines: its debug log holds them.
  verify_ran "${KEPLOY_PROVEN:-}" "$name.log" keploy/agent-debug.log || FAIL=$((FAIL + 1))
  if ! how=$(retried "$name"); then
    fail "$name: the dependency crash was not retried"
    tail -60 "$name.log"
    return
  fi
  test_sets=$( (sudo find keploy -maxdepth 1 -mindepth 1 -type d -name 'test-set-*' 2>/dev/null || true) | wc -l)
  tests=$( (sudo find keploy -path '*/tests/*.yaml' 2>/dev/null || true) | wc -l)
  mocks=$(http_mock_count <(sudo cat keploy/test-set-0/mocks.yaml 2>/dev/null))
  [ "$test_sets" -eq 1 ] || fail "$name: $test_sets test-set(s) recorded after the retry, want 1"
  [ "$tests" -ge 3 ] || fail "$name: $tests test case(s) recorded after the retry, want at least 3"
  [ "$mocks" -ge 3 ] || fail "$name: $mocks HTTP mock(s) of the app's calls to its dependency, want at least 3"
  if [ "$FAIL" -ne "$before" ]; then
    tail -60 "$name.log"
  else
    echo "ok: $name: $how; $test_sets test-set, $tests test cases and $mocks mocks recorded"
  fi
}

record app-attached "docker compose up app"
record all-attached "docker compose up"
record recreated "docker compose up --always-recreate-deps app"
setup_again recreated || fail "recreated: the agent compose recreated was not set up again"

# 4. Replay 3's recording, the dependency crashing once again (a new volume)
# and the agent recreated by the retry.
cleanup
before=$FAIL
# shellcheck disable=SC2024 # the log is this user's, so the shell redirects
bounded -k 10 300 sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test -c "docker compose up --always-recreate-deps app" \
  --container-name retryapp --delay 10 --disable-tele > replay.log 2>&1
rc=$?
[ "$rc" -eq 0 ] || fail "replay: keploy test exited $rc"
how=$(retried replay) || fail "replay: the dependency crash was not retried"
setup_again replay || fail "replay: the agent compose recreated was not set up again"
summary=$(sed -E 's/\x1b\[[0-9;]*m//g' replay.log | { grep -E 'Total test (passed|failed):' || true; } | tr -s ' \t' ' ' | tr '\n' ' ')
if ! grep -q 'Total test failed: 0' <<<"$summary" || grep -q 'Total test passed: 0' <<<"$summary"; then
  fail "replay: want every test passed on the recreated agent: ${summary:-no summary}"
fi
if [ "$FAIL" -ne "$before" ]; then
  tail -80 replay.log
else
  echo "ok: replay: $how; $summary"
fi

# 5. The recreated agent under the proven switch.
before=$FAIL
KEPLOY_PROVEN=1 record recreated-proven "docker compose up --always-recreate-deps app"
setup_again recreated-proven || fail "recreated-proven: the agent compose recreated was not set up again"
mocks=$(http_mock_count <(sudo cat keploy/test-set-0/mocks.yaml 2>/dev/null))
# The dependency's key: its repository (no tag), its port and its
# configuration's fingerprint; one key on every mock.
keys=$( (sudo cat keploy/test-set-0/mocks.yaml 2>/dev/null || true) | grep -oE 'containerKey: container:python:8000@s[0-9a-f]{12}$')
keyed=$(grep -c . <<<"$keys")
if [ "$mocks" -lt 3 ] || [ "$keyed" -ne "$mocks" ] || [ "$(sort -u <<<"$keys" | wc -l)" -ne 1 ]; then
  fail "recreated-proven: $keyed mock(s) carry the dependency's container key, and $mocks Http mock(s) were recorded; want 3 or more Http mocks, each with the one key, and no other mock keyed"
fi
[ "$FAIL" -eq "$before" ] && echo "ok: recreated-proven: all $mocks mocks carry the dependency's container key"

# 6. Replay 5's recording under the proven switch, the dependency crashing
# once again (a new volume) and the agent recreated by the retry before the
# app starts.
cleanup
before=$FAIL
replay_debug_args=()
if [ "${KEPLOY_EXACT_VIEW_VERIFY:-}" = 1 ]; then
  replay_debug_args=(--debug)
fi
# shellcheck disable=SC2024 # the log is this user's, so the shell redirects
bounded -k 10 300 sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_PROVEN=1 "$REPLAY_BIN" test -c "docker compose up --always-recreate-deps app" \
  --container-name retryapp --delay 10 --disable-tele "${replay_debug_args[@]}" > replay-proven.log 2>&1
rc=$?
[ "$rc" -eq 0 ] || fail "replay-proven: keploy test exited $rc"
verify_ran 1 replay-proven.log keploy/agent-debug.log || FAIL=$((FAIL + 1))
how=$(retried replay-proven) || fail "replay-proven: the dependency crash was not retried"
setup_again replay-proven || fail "replay-proven: the agent compose recreated was not set up again"
summary=$(sed -E 's/\x1b\[[0-9;]*m//g' replay-proven.log | { grep -E 'Total test (passed|failed):' || true; } | tr -s ' \t' ' ' | tr '\n' ' ')
if ! grep -q 'Total test failed: 0' <<<"$summary" || grep -q 'Total test passed: 0' <<<"$summary"; then
  fail "replay-proven: want every test passed on the recreated agent: ${summary:-no summary}"
fi
report=$(sudo sh -c 'ls -1dt keploy/reports/test-run-*/test-set-0-report.yaml 2>/dev/null | head -n1')
status=$( (sudo grep -m1 '^status:' "${report:-/nonexistent}" 2>/dev/null || true) | awk '{print $2}')
charged=$( (sudo grep -c 'kind: agent_started_again' "${report:-/nonexistent}" 2>/dev/null || true) | head -n1)
[ "$status" = PASSED ] || fail "replay-proven: test-set-0's report ${report:-(none)} says status ${status:-(none)}, want PASSED: the retry's agent is the one the app ran against"
[ "${charged:-0}" -eq 0 ] || fail "replay-proven: $charged test(s) charged agent_started_again, want none: the agent was recreated before the app started"
if [ "$FAIL" -ne "$before" ]; then
  [ -z "$report" ] || sudo grep -m1 '^failure_reason:' "$report" | cut -c1-700
  tail -80 replay-proven.log
else
  echo "ok: replay-proven: $how; $summary; test-set-0 $status, none charged agent_started_again"
fi

# 7. The dependency crashes on a project `docker compose ps` cannot load: the
# file needs a variable only this up's --env-file gives. The ps of a compose
# that loads it after all would prove nothing here.
# shellcheck disable=SC2016 # the variable is compose's, in the file
sed 's/image: python:3.11-slim/image: python:${PY_TAG:?}/' docker-compose.yml > needs-var.yml
echo 'PY_TAG=3.11-slim' > needs-var.env
if docker compose -f needs-var.yml ps >/dev/null 2>&1; then
  fail "needs-var: docker compose ps loaded a file whose variable it was not given"
fi
record needs-var "docker compose -f needs-var.yml --env-file needs-var.env up"

# 8. mock record with --pass-through-ports and --always-recreate-deps: compose
# recreates the agent after the dependency crashes once, and the stopped agent
# flushes unasked end markers on unheld streams. The CLI must resume on the
# recreated agent and record all 5 test cases and HTTP mocks.
cat > mock-retry.yml <<'EOF'
services:
  dep:
    image: python:3.11-slim
    command:
      - sh
      - -c
      - |
        if [ -f /data/marker ]; then
          mkdir -p /srv && printf '{"answer": 42}' > /srv/data.json
          exec python -m http.server 8000 --directory /srv
        fi
        touch /data/marker; sleep 10; exit 3
    volumes: ["flaky:/data"]
    healthcheck:
      test: ["CMD", "python", "-c", "import urllib.request; urllib.request.urlopen('http://127.0.0.1:8000/data.json', timeout=2)"]
      interval: 1s
      timeout: 3s
      retries: 20
      start_period: 1s
  runner:
    image: python:3.11-slim
    container_name: retryrunner
    command:
      - sh
      - -c
      - |
        cat > /app.py <<'PY'
        import http.server, urllib.request
        class H(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                body = urllib.request.urlopen("http://dep:8000/data.json", timeout=5).read()
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
            def log_message(self, *a):
                pass
        http.server.ThreadingHTTPServer(("0.0.0.0", 8080), H).serve_forever()
        PY
        python /app.py &
        sleep 2
        python -c 'import urllib.request; n=sum(b"42" in urllib.request.urlopen("http://127.0.0.1:8080/?r=%d" % i, timeout=9).read() for i in range(5)); print("RETRYRUNNER done", n)'
        sleep 2
    depends_on:
      dep: {condition: service_healthy}
volumes:
  flaky: {}
EOF
sudo docker compose -f mock-retry.yml down -v --remove-orphans >/dev/null 2>&1 || true
sudo rm -rf keploy
before=$FAIL
# shellcheck disable=SC2024 # the log is this user's, so the shell redirects
bounded -k 10 240 sudo env PATH="$PATH" "${SUDO_ENV[@]}" env -u KEPLOY_PROVEN "$RECORD_BIN" mock record \
  -c "docker compose -f mock-retry.yml up --always-recreate-deps runner" \
  --container-name retryrunner --name mock-retry --pass-through-ports 8080 --disable-tele > mock-recreated.log 2>&1
rc=$?
[ "$rc" -eq 0 ] || fail "mock-recreated: keploy mock record exited $rc"
how=$(retried mock-recreated) || fail "mock-recreated: the dependency crash was not retried"
setup_again mock-recreated || fail "mock-recreated: the agent compose recreated was not set up again"
tests=$( (sudo find keploy -path '*/tests/*.yaml' 2>/dev/null || true) | wc -l)
mocks=$(http_mock_count <(sudo cat keploy/*/mocks*.yaml 2>/dev/null))
[ "$tests" -ge 5 ] || fail "mock-recreated: $tests test case(s) recorded after the retry, want at least 5"
[ "$mocks" -ge 5 ] || fail "mock-recreated: $mocks HTTP mock(s) recorded after the retry, want at least 5"
sudo docker compose -f mock-retry.yml down -v --remove-orphans >/dev/null 2>&1 || true
if [ "$FAIL" -ne "$before" ]; then
  tail -80 mock-recreated.log
else
  echo "ok: mock-recreated: $how; $tests test cases and $mocks mocks recorded"
fi

if [ "$FAIL" -ne 0 ]; then
  echo "compose-dep-retry e2e: FAILED"
  exit 1
fi
echo "compose-dep-retry e2e: all cases passed"
