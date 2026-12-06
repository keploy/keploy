#!/usr/bin/env bash
# Self-contained e2e for `keploy mock record|replay` against a DOCKER COMPOSE
# project. Compose is the one command type where the agent lives inside the
# thing keploy is wrapping — it is a service in the project keploy generates —
# so the app cannot be started last the way it is natively, and the app service
# is instead held at the agent's healthcheck until keploy has armed the proxy.
#
# That inversion had no coverage at all, which is how both subcommands came to
# be broken end to end without anything noticing. This lane guards that the
# compose path works at all; the ORDER of the agent calls is pinned by
# TestComposeOrdering in pkg/service/mock, which can see it directly.
#
# Without the proven switch: today's default, which the flip deletes with the
# switch. Under KEPLOY_PROVEN=1, which the flip makes the default, this
# release runs a mock record's test command natively only: keploy cannot
# tell, inside a container, which process runs the tests; and this build
# refuses every replay under the switch, as it does not judge each test.
# Step 0 checks both are refused before anything starts: no compose project,
# no agent.
# The runner's harness speaks scope protocol v1 (keploy_v1.py); without the
# switch the agent has no claim route, and it speaks the scope API as it was.
#
# MOCK_LANE_SWITCH (lane_switch.sh) picks the half a run runs; CI runs each in
# a job of its own.
#
# Env: RECORD_BIN / REPLAY_BIN (the keploy binaries under test), set by the
# calling workflow from .github/actions/download-binary's `path` output. The
# agent image must be loaded as ghcr.io/keploy/keploy:v3-dev —
# .github/actions/download-image does that; a source build reports version
# 3-dev and that tag is not published, so without it the compose path cannot
# start an agent at all.
set -uo pipefail

source "${GITHUB_WORKSPACE:-.}/.github/workflows/test_workflow_scripts/test-iid.sh" 2>/dev/null || true
# shellcheck source=../sudo_env.sh
source "$(dirname "${BASH_SOURCE[0]}")/../sudo_env.sh" || exit 1
sudo mkdir -p /root/.keploy && echo "ObjectID('123456789')" | sudo tee /root/.keploy/installation-id.yaml >/dev/null || true

# This lane's directory: the shared harness (keploy_v1.py).
# shellcheck source-path=SCRIPTDIR
MOCK_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RECORD_BIN="${RECORD_BIN:-keploy}"
REPLAY_BIN="${REPLAY_BIN:-keploy}"
WORK="$(mktemp -d)"
cd "$WORK" || exit 1
FAIL=0
# A lane that could not load it would skip both halves and pass: fail instead.
# shellcheck source=lane_switch.sh
if ! source "$MOCK_DIR/lane_switch.sh" || ! declare -F half >/dev/null; then
  echo "FAIL: could not load lane_switch.sh from $MOCK_DIR"
  exit 1
fi
cp "$MOCK_DIR/keploy_v1.py" keploy_v1.py || { echo "FAIL: no keploy_v1.py beside this lane, in $MOCK_DIR"; exit 1; }

# Tear down only this project, by name. Never a blanket prune.
cleanup() {
  for f in docker-compose.yml docker-compose.nodep.yml docker-compose.fail.yml docker-compose.miss.yml docker-compose.linger.yml docker-compose.reclinger.yml docker-compose.neverran.yml; do
    [ -f "$f" ] && sudo docker compose -f "$f" down --remove-orphans >/dev/null 2>&1
  done
  # After the project is down, so a dependency still starting cannot write its
  # ready file again for the next case.
  rm -f release dep-ready ./*.done
}
trap cleanup EXIT

cat > dep.py <<'PY'
import json, http.server, os
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        b = json.dumps({"path": self.path, "price": 42}).encode()
        self.send_response(200); self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(b))); self.end_headers(); self.wfile.write(b)
    def log_message(self, *a): pass
srv = http.server.HTTPServer(("0.0.0.0", 9411), H)  # bound and listening here
# Say so to the runner, which waits for it (the shared /w volume).
open("/w/dep-ready", "w").close()
srv.serve_forever()
PY

# The wrapped "test runner": makes its dependency calls and exits, which is
# what ends a mock recording. It waits for the dependency service to say it is
# listening (dep-ready), so its first call does not race that service's own
# startup.
cat > runner.py <<'PY'
import json, os, sys, time, urllib.request
DEP = os.environ.get("DEP_URL", "http://dep:9411")
EXIT = int(os.environ.get("RUNNER_EXIT", "0"))

def get(path):
    with urllib.request.urlopen(DEP + path, timeout=5) as r:
        return json.load(r)

# The agent must refuse a control-plane caller with no credential. Its token
# reaches it through compose: the generated agent service names it without a
# value and compose copies it from the environment keploy runs compose in. An
# agent of this release that got no token refuses to start; an older agent
# image, or a regression, would serve everything while every assertion below
# still passed — so it is checked here directly, from inside the agent's
# network namespace, at the address keploy exports for exactly this kind of
# caller.
import urllib.error
# Under `keploy record` (RECORD_APP=1) the runner is just the recorded app:
# keploy exports no mock agent address for it, so it skips the mock
# control-plane checks and scopes.
RECORD_APP = os.environ.get("RECORD_APP") == "1"
AGENT = os.environ.get("KEPLOY_MOCK_AGENT")
if not AGENT and not RECORD_APP:
    print("FAILED: keploy did not export KEPLOY_MOCK_AGENT", flush=True)
    sys.exit(1)
if not RECORD_APP:
    try:
        urllib.request.urlopen(urllib.request.Request(
            AGENT + "/agent/scope/begin", data=json.dumps({"name": "unauthenticated-probe"}).encode(),
            headers={"Content-Type": "application/json"}, method="POST"), timeout=5).read()
        print("FAILED: the agent served /agent/scope/begin to a caller with no token", flush=True)
        sys.exit(1)
    except urllib.error.HTTPError as e:
        if e.code != 401:
            print("FAILED: expected 401 for an unauthenticated scope call, got", e.code, flush=True)
            sys.exit(1)
    print("AGENT REFUSED AN UNAUTHENTICATED CALLER", flush=True)

# keploy rewrites the app's depends_on to condition: service_started, so the
# dependency may not be listening yet. The first call is /warmup, which the
# assertions below do NOT count.
# When the dependency is a service in the project (DEP_IN_PROJECT=1), wait,
# with no count or clock, until it says it is listening (dep.py creates
# /w/dep-ready once bound): one that never comes up exits, and compose aborts
# the project over it, which stops this runner. Then -- and at once when keploy's
# mocks answer it, staged before compose releases this runner -- one try,
# final: a /warmup that fails then is keploy's proxy or mock failing.
if os.environ.get("DEP_IN_PROJECT") == "1":
    while not os.path.exists("/w/dep-ready"):
        time.sleep(0.2)
try:
    get("/warmup")
except Exception as e:
    print("FAILED to reach the dependency:", type(e).__name__, e, flush=True)
    sys.exit(1)

# The priced calls are one test, scoped the way a harness scopes it, with its
# verdict sent at the end: under compose the agent is stopped with the runner,
# so what the replay knows about the test comes from the account it leaves.
# Any answer the harness cannot trust fails the runner.
# No pid on the scope API without the switch: this process's pid is its
# container's, and the agent (--pid=host) scopes a worker by the host pid it
# sees on each connection, so a worker scope keyed on it would never apply
# and the runner would be served the whole pool. Its test narrows the one
# pid-less scope instead.
# The recorded app under `keploy record` (RECORD_APP) has no run to claim and
# no test to scope.
import keploy_v1 as k
if not RECORD_APP:
    print("CLAIM=" + k.claim(".", os.getcwd()), flush=True)
    assert k.begin("compose_test", "runner.py", pid=None) is None, "keploy told the runner to skip compose_test"
for p in ["/price/aapl", "/price/msft", "/price/goog"]:
    body = get(p)
    assert body["path"] == p, body
    print("ok", p, body, flush=True)
if not RECORD_APP:
    reason = k.end("compose_test", "passed", file="runner.py", pid=None)
    assert reason is None, "keploy failed compose_test: %s" % reason
# A call the recording does not have, made only when asked. The runner does not
# depend on its answer: it is there for keploy to report as missed.
if os.environ.get("UNRECORDED"):
    try:
        get(os.environ["UNRECORDED"])
    except Exception as e:
        print("unrecorded call failed as expected:", type(e).__name__, flush=True)
print("RUNNER PASSED 3", flush=True)
# Stay up after the calls when asked, for a step that needs the runner alive
# while something else happens to the project: until that step ends it, or
# releases it (the file LINGER_UNTIL names appears) when it could not act.
UNTIL = os.environ.get("LINGER_UNTIL")
while UNTIL and not os.path.exists(UNTIL):
    time.sleep(0.2)
sys.exit(EXIT)
PY

# $1, if given, is one more environment entry for the runner.
runner_service() {
  cat <<YML
  runner:
    image: python:3.11-slim
    container_name: mockc-runner
    working_dir: /w
    volumes: [".:/w"]
    command: python runner.py
    environment:
      # Passed through by name, as a user's own compose file would: the
      # runner needs the agent's address to call its control plane.
      - KEPLOY_MOCK_AGENT
YML
  if [ -n "${1:-}" ]; then echo "      - $1"; fi
}

{ echo "services:"; runner_service DEP_IN_PROJECT=1; cat <<'YML'
    depends_on: [dep]
  dep:
    image: python:3.11-slim
    container_name: mockc-dep
    working_dir: /w
    volumes: [".:/w"]
    command: python dep.py
YML
} > docker-compose.yml

# Replay runs the SAME runner with the dependency service deleted outright, so
# every answer it gets can only have come from the recorded set.
{ echo "services:"; runner_service; } > docker-compose.nodep.yml

# Same again, but the runner exits non-zero after passing its assertions.
{ echo "services:"; runner_service RUNNER_EXIT=7; } > docker-compose.fail.yml

# Same again, plus one call the recording does not have.
{ echo "services:"; runner_service UNRECORDED=/price/tsla; } > docker-compose.miss.yml

# Same again, but the runner stays up after its calls.
{ echo "services:"; runner_service LINGER_UNTIL=/w/release; } > docker-compose.linger.yml

# The recorded project (with its dependency), the runner staying up after its
# calls: what `keploy record` records, while something happens to the project.
{ echo "services:"; runner_service LINGER_UNTIL=/w/release; echo "      - RECORD_APP=1"; echo "      - DEP_IN_PROJECT=1"; cat <<'YML'
    depends_on: [dep]
  dep:
    image: python:3.11-slim
    container_name: mockc-dep
    working_dir: /w
    volumes: [".:/w"]
    command: python dep.py
YML
} > docker-compose.reclinger.yml

# The runner proves the agent refused it (AGENT REFUSED ...). The agent and the
# CLI each say so too when the token did not arrive, so a run is failed on
# either of those lines as well.
assert_agent_guarded() {
  local log=$1
  grep -q "AGENT REFUSED AN UNAUTHENTICATED CALLER" "$log" || { echo "FAIL: $log: the runner never saw the agent refuse an unauthenticated call"; FAIL=1; }
  if grep -qE "running WITHOUT authentication|NOT enforcing control-plane authentication|no control-plane token" "$log"; then
    echo "FAIL: $log: the agent had no control-plane token (it came up without one, or refused to start) — the compose handoff is broken"; FAIL=1
  fi
}

priced_mocks() {
  local n
  n=$(sudo grep -c 'url: /price/' keploy/e2e/mocks.yaml 2>/dev/null)
  echo "${n:-0}"
}

# no_project_started LOG WHAT: keploy refused before compose or its agent ran.
no_project_started() {
  if [ -n "$(sudo docker ps -aq --filter name=mockc-runner)" ] || [ -n "$(sudo docker ps -aq --filter name=keploy-v3)" ]; then
    echo "FAIL: $2 started a container before refusing:"; sudo docker ps -a; FAIL=1
  fi
  grep -q "RUNNER PASSED 3\|AGENT REFUSED" "$1" && { echo "FAIL: $2 ran the runner"; FAIL=1; }
}

if half on; then
echo "== 0. under the proven switch, a compose record and replay are refused before anything starts =="
for verb in record replay; do
  BIN=$RECORD_BIN
  [ "$verb" = replay ] && BIN=$REPLAY_BIN
  sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_PROVEN=1 "$BIN" mock "$verb" \
    -c "docker compose up" --container-name mockc-runner --name e2e-proven --disable-tele > "proven-$verb.log" 2>&1
  RC=$?
  echo "$verb under the switch exit=$RC"
  [ "$RC" -eq 1 ] || { echo "FAIL: under the switch a compose $verb should be refused with exit 1, got $RC"; tail -20 "proven-$verb.log"; FAIL=1; }
  WHY="keploy mock record with KEPLOY_PROVEN runs the test command natively in this release"
  [ "$verb" = replay ] && WHY="keploy mock replay under KEPLOY_PROVEN needs a keploy build that judges each test (keploy enterprise)"
  grep -qF "$WHY" "proven-$verb.log" || { echo "FAIL: the refused compose $verb does not say: $WHY"; FAIL=1; }
  no_project_started "proven-$verb.log" "a compose $verb under the switch"
done
cleanup
fi

if half off; then
echo "== 1. record a compose project =="
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" mock record \
  -c "docker compose up" --container-name mockc-runner --name e2e --disable-tele 2>&1 | tee rec.log
grep -q "RUNNER PASSED 3" rec.log || { echo "FAIL: the runner never completed under record"; FAIL=1; }
assert_agent_guarded rec.log
MOCKS=$(priced_mocks)
echo "recorded /price/ mocks: $MOCKS"
[ "$MOCKS" -eq 3 ] || { echo "FAIL: expected 3 recorded /price/ calls, got $MOCKS — the app was released before the proxy was armed"; FAIL=1; }
# Compose stops the agent with the project, and it closes its mock stream
# without a word that it handed over every mock: the recording is saved, and
# keploy says it cannot confirm it whole, naming the set.
grep "keploy cannot confirm this recording holds them all" rec.log | grep '"mock-set": "e2e"' >/dev/null ||
  { echo "FAIL: a compose recording whose agent closed its stream unconfirmed was saved without saying so"; FAIL=1; }
cleanup

# Step 2 runs the form keploy's docs give, `sudo docker compose up`. keploy is
# root here, as it is for every compose command on its Linux command line (main
# re-executes it under sudo first), so that sudo elevates nothing: keploy drops
# it, and compose gets the agent's token straight from keploy. Running it
# instead would lose the token through a sudo-rs before 0.2.7, and a
# pass-through stand-in would never start compose at all. This `sudo`, first on
# keploy's own PATH, fails loudly if keploy runs one; assert_agent_guarded then
# proves the token still got to the agent.
TRIPWIRE="$(mktemp -d)"
printf '#!/bin/sh\necho "keploy ran sudo as root: sudo $*" >&2\nexit 97\n' > "$TRIPWIRE/sudo"
chmod +x "$TRIPWIRE/sudo"

echo "== 2. replay with the dependency service DELETED (must serve from mocks), under sudo docker compose =="
sudo env PATH="$TRIPWIRE:$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay \
  -c "sudo docker compose -f docker-compose.nodep.yml up" --container-name mockc-runner --name e2e --disable-tele 2>&1 | tee rep.log
RC=${PIPESTATUS[0]}
echo "replay exit=$RC"
[ "$RC" -eq 0 ] || { echo "FAIL: replay should pass entirely from mocks (exit 0), got $RC"; FAIL=1; }
grep -q "RUNNER PASSED 3" rep.log || { echo "FAIL: the runner did not get all 3 answers from the mock set"; FAIL=1; }
grep -q "keploy ran sudo as root" rep.log && { echo "FAIL: keploy, as root, ran the sudo in front of docker compose instead of dropping it"; FAIL=1; }
assert_agent_guarded rep.log
# --abort-on-container-exit stops the agent with the app, so the agent is gone
# before keploy can ask it what it served. It leaves that account as it is
# stopped, and keploy reads it out of the stopped container: the outcome must be
# known, and this run -- every answer from the recording -- must be PROVEN.
grep -q 'mock replay summary.*"missed": 0' rep.log || { echo "FAIL: the replay's outcome was not read back from the stopped agent (consumed/missed unknown)"; FAIL=1; }
grep -q 'mock replay summary.*"consumed": [1-9]' rep.log || { echo "FAIL: the replay served every answer from the recording, and its outcome says it served none"; FAIL=1; }
grep -qF 'mock replay summary (incomplete' rep.log && { echo "FAIL: the replay summary is incomplete under compose"; FAIL=1; }
sudo grep -q '^isolated: true' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt does not prove the run isolated:"; sudo cat keploy/e2e/last-replay.yaml; FAIL=1; }
# The test's verdict and window reached the CLI from the stopped agent.
sudo grep -A1 -x '    - name: compose_test' keploy/e2e/last-replay-tests.yaml | grep -x '      outcome: passed' >/dev/null || { echo "FAIL: the replay does not know the scoped test passed under compose:"; sudo cat keploy/e2e/last-replay-tests.yaml; FAIL=1; }
cleanup

echo "== 3. --strict passes a compose replay it can now verify =="
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay \
  -c "docker compose -f docker-compose.nodep.yml up" --container-name mockc-runner --name e2e --disable-tele --strict 2>&1 | tee strict.log
RC=${PIPESTATUS[0]}
echo "strict replay exit=$RC"
grep -q "RUNNER PASSED 3" strict.log || { echo "FAIL: the runner did not complete under --strict"; FAIL=1; }
[ "$RC" -eq 0 ] || { echo "FAIL: --strict failed a compose replay that missed nothing (exit $RC)"; FAIL=1; }
grep -q "could not be proven" strict.log && { echo "FAIL: --strict could not read the miss list under compose"; FAIL=1; }
cleanup

echo "== 3b. --strict fails on a call the recording lacks, read back from the stopped agent =="
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay \
  -c "docker compose -f docker-compose.miss.yml up" --container-name mockc-runner --name e2e --disable-tele --strict 2>&1 | tee miss.log
RC=${PIPESTATUS[0]}
echo "strict replay with an unrecorded call exit=$RC"
grep -q "RUNNER PASSED 3" miss.log || { echo "FAIL: the runner did not complete"; FAIL=1; }
[ "$RC" -eq 1 ] || { echo "FAIL: --strict must fail a replay that missed a call (exit 1), got $RC"; FAIL=1; }
grep -q 'mock replay summary.*"missed": 1' miss.log || { echo "FAIL: the missed call was not read back from the stopped agent"; FAIL=1; }
sudo grep -q '^failedBy: strict' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt does not blame --strict:"; sudo cat keploy/e2e/last-replay.yaml; FAIL=1; }
cleanup

echo "== 4. exit-code propagation: a failing runner must fail keploy =="
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay \
  -c "docker compose -f docker-compose.fail.yml up" --container-name mockc-runner --name e2e --disable-tele 2>&1 | tee fail.log
RC=${PIPESTATUS[0]}
echo "failing-runner replay exit=$RC"
[ "$RC" -eq 7 ] || { echo "FAIL: keploy must mirror the runner's exit code 7, got $RC"; FAIL=1; }
cleanup

# when_runner_passed <log> <done> <cmd...>: a case's background helper. Once
# the runner has made its calls (said in <log>), runs <cmd...>, which ends the
# lingering runner; if <cmd...> could not act, it releases the runner
# (./release) instead, so the case ends and fails on its own assertions. If
# the case's keploy run ended first (<done> exists), it does nothing. Every
# wait is on an event: no clock decides anything.
when_runner_passed() {
  local log=$1 done=$2
  shift 2
  until grep -q "RUNNER PASSED 3" "$log" 2>/dev/null || [ -e "$done" ]; do sleep 0.5; done
  [ -e "$done" ] && return 0
  "$@" || touch release
}

echo "== 5. an agent that dies mid-run is keploy's failure, not the runner's =="
# The agent is a service in the project: when it dies, compose aborts the
# project and stops the runner, whose exit is then compose's stop (137/143),
# not its verdict. keploy must say its agent died and exit with its own 1.
( when_runner_passed agentdies.log agentdies.done sh -c 'agent=$(sudo docker ps --format "{{.Names}}" | grep "^keploy-v3-" | head -1)
  echo "killing the agent container ${agent:-<none found>}"
  [ -n "$agent" ] && sudo docker kill "$agent" >/dev/null' ) &
KILLER=$!
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay \
  -c "docker compose -f docker-compose.linger.yml up" --container-name mockc-runner --name e2e --disable-tele 2>&1 | tee agentdies.log
RC=${PIPESTATUS[0]}
touch agentdies.done
wait "$KILLER"
echo "replay whose agent was killed exit=$RC"
grep -q "RUNNER PASSED 3" agentdies.log || { echo "FAIL: the runner never got as far as the kill"; FAIL=1; }
[ "$RC" -eq 1 ] || { echo "FAIL: keploy must exit its own 1 when its agent dies, got $RC (compose stopping the runner, mirrored as the runner's own exit)"; FAIL=1; }
grep -q "the keploy agent stopped while the app was running" agentdies.log || { echo "FAIL: keploy did not say its agent died"; FAIL=1; }
sudo grep -q '^failedBy: keploy' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt does not blame keploy:"; sudo cat keploy/e2e/last-replay.yaml; FAIL=1; }
sudo grep -q '^runnerExitCode: -1' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt gives the runner an exit of its own:"; sudo cat keploy/e2e/last-replay.yaml; FAIL=1; }
# Killed, the agent left no account of what it served: what it served and
# missed is unknown, and must read so. Read as 0 and 0, it proves a run nobody
# saw -- --strict passes it, and it is metered as zero.
grep -q 'mock replay summary.*"missed": "unknown"' agentdies.log || { echo "FAIL: the replay summary gives a killed agent's outcome as known"; FAIL=1; }
sudo grep -q '^missed: -1' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt gives a killed agent's misses as known:"; sudo cat keploy/e2e/last-replay.yaml; FAIL=1; }

cleanup

echo "== 6. keploy record: an agent that crashes after it was ready fails the recording (#4772) =="
# keploy record records the project's runner. A Go crash of the agent
# (SIGQUIT: a goroutine dump, exit 2) is keploy's failure, whatever compose
# then does to the runner: exit 1, naming the agent -- not 0, and not the
# runner's 143 or 137.
( when_runner_passed recdies.log recdies.done sh -c 'agent=$(sudo docker ps --format "{{.Names}}" | grep "^keploy-v3-" | head -1)
  echo "crashing the agent container ${agent:-<none found>} (SIGQUIT)"
  [ -n "$agent" ] && sudo docker kill -s QUIT "$agent" >/dev/null' ) &
KILLER=$!
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" record \
  -c "docker compose -f docker-compose.reclinger.yml up" --container-name mockc-runner --disable-tele 2>&1 | tee recdies.log
RC=${PIPESTATUS[0]}
touch recdies.done
wait "$KILLER"
echo "record whose agent crashed exit=$RC"
grep -q "RUNNER PASSED 3" recdies.log || { echo "FAIL: the runner never got as far as the crash"; FAIL=1; }
[ "$RC" -eq 1 ] || { echo "FAIL: keploy record must exit its own 1 when its agent crashes after it was ready, got $RC"; FAIL=1; }
grep -q "the compose project stopped after the keploy-agent was ready" recdies.log || { echo "FAIL: keploy record did not say its agent stopped the project"; FAIL=1; }
grep -q "the keploy agent stopped while the app was running" recdies.log || { echo "FAIL: keploy record did not name the agent's crash"; FAIL=1; }
cleanup

echo "== 7. keploy record: the app stopped (docker stop) ends the recording normally =="
# A SIGTERM to the recorded app is a stop, not a death: exit 0, and compose's
# own stop of the agent with it is not the agent's failure.
( when_runner_passed recstop.log recstop.done sh -c 'echo "stopping the runner (docker stop)"; sudo docker stop mockc-runner >/dev/null' ) &
STOPPER=$!
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" record \
  -c "docker compose -f docker-compose.reclinger.yml up" --container-name mockc-runner --disable-tele 2>&1 | tee recstop.log
RC=${PIPESTATUS[0]}
touch recstop.done
wait "$STOPPER"
echo "record whose app was stopped exit=$RC"
grep -q "RUNNER PASSED 3" recstop.log || { echo "FAIL: the runner never got as far as the stop"; FAIL=1; }
[ "$RC" -eq 0 ] || { echo "FAIL: keploy record must end normally (exit 0) when its app is stopped by SIGTERM, got $RC"; FAIL=1; }
grep -q '"app_exit_code": 143' recstop.log || { echo "FAIL: keploy record did not take the app's SIGTERM for a stop"; FAIL=1; }
grep -q "failed to record" recstop.log && { echo "FAIL: keploy record says a stopped recording failed"; FAIL=1; }
cleanup

echo "== 8. keploy mock record: a test command compose never started fails the run =="
# dep exits 0 before it is ever healthy, so compose stops the project and
# never starts the runner, and dep did not crash, so keploy has no retry to
# make. Compose then exits 1 or 0 by a race: v5.1.3, on GitHub's runners, stops
# the project in a goroutine that overwrites the failed start's error. Either
# way nothing ran, so the run must fail and the recording of step 1 must stand.
cat > docker-compose.neverran.yml <<'YML'
services:
  runner:
    image: python:3.11-slim
    container_name: mockc-runner
    working_dir: /w
    volumes: [".:/w"]
    command: ["sh", "-c", "touch /w/runner-ran"]
    environment:
      - KEPLOY_MOCK_AGENT
    depends_on:
      dep: {condition: service_healthy}
  dep:
    image: python:3.11-slim
    container_name: mockc-dep
    command: ["sh", "-c", "sleep 6; exit 0"]
    healthcheck:
      test: ["CMD", "false"]
      interval: 1s
      timeout: 3s
      retries: 60
YML
SET_BEFORE=$(sudo cat keploy/e2e/mocks.yaml | md5sum)
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" mock record \
  -c "docker compose -f docker-compose.neverran.yml up" --container-name mockc-runner --name e2e --disable-tele 2>&1 | tee neverran.log
RC=${PIPESTATUS[0]}
echo "mock record of a test command compose never started exit=$RC"
[ ! -e runner-ran ] || { echo "FAIL: the case is void: compose started the runner"; FAIL=1; }
[ "$RC" -ne 0 ] || { echo "FAIL: keploy mock record must fail a run whose test command never ran, got exit 0"; FAIL=1; }
grep -q "test command finished successfully" neverran.log && { echo "FAIL: keploy says a test command it never ran finished successfully"; FAIL=1; }
[ "$(sudo cat keploy/e2e/mocks.yaml | md5sum)" = "$SET_BEFORE" ] || { echo "FAIL: a run that ran nothing changed the mock set"; FAIL=1; }
fi

if [ "$FAIL" -eq 0 ]; then echo "MOCK COMPOSE E2E: PASSED"; else echo "MOCK COMPOSE E2E: FAILED"; fi
exit "$FAIL"
