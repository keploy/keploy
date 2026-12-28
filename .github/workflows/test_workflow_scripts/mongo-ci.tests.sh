#!/usr/bin/env bash
# Tests for mongo-ci.sh (start_mongo readiness budget and failure paths)
# against a fake docker binary and a stubbed docker_pull_retry.
# Run by linux-ci-scripts.yml, or locally:
#
#   bash .github/workflows/test_workflow_scripts/mongo-ci.tests.sh
#
# Why these cases exist:
# - start_mongo previously set deadline=$((SECONDS + 60)) BEFORE calling
#   docker_pull_retry. When `docker pull mongo` took >60 s on a CI runner
#   (e.g. keploy#5671 job 161787299402: 63.9 s pull), the readiness budget was
#   already spent before `docker run` even finished, so the ping loop ran 0
#   times ("The last probe (exit none) said:") and failed before Keploy ran.
# - The 60 s ping budget must start AFTER the pull and `docker run` finish,
#   while still bounding a container that never answers a ping, failing fast
#   when the container exits during startup, and returning on `docker run`
#   failure.
set -uo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FAILS=0
TMP=$(mktemp -d)
cleanup() { rm -rf "$TMP"; }
trap cleanup EXIT

fail() {
  echo "FAIL: $*"
  FAILS=$((FAILS + 1))
}
pass() { echo "ok: $*"; }

# Build a fake `docker` executable in $TMP/bin that records every call and
# behaves according to FAKE_DOCKER_* environment variables.
mkdir -p "$TMP/bin"
FAKE_PATH="$TMP/bin:$PATH"
cat > "$TMP/bin/docker" <<'EOF'
#!/usr/bin/env bash
set -uo pipefail
cmd="${1:-}"
shift || true
printf '%s %s\n' "$cmd" "$*" >> "$FAKE_STATE/calls.log"

case "$cmd" in
  rm)
    exit 0
    ;;
  run)
    if [ "${FAKE_RUN_RC:-0}" != "0" ]; then
      echo "docker: Error response from daemon: simulated run failure" >&2
      exit "${FAKE_RUN_RC}"
    fi
    echo "fake-container-id"
    exit 0
    ;;
  exec)
    count_file="$FAKE_STATE/ping_count"
    n=0
    [ -f "$count_file" ] && n=$(cat "$count_file")
    n=$((n + 1))
    printf '%s\n' "$n" > "$count_file"
    pass_on="${FAKE_PING_PASS_ON:-1}"
    if [ "$pass_on" != "0" ] && [ "$n" -ge "$pass_on" ]; then
      echo "1"
      exit 0
    fi
    echo "MongoNetworkError: connect ECONNREFUSED 127.0.0.1:27017" >&2
    exit 1
    ;;
  inspect)
    echo "${FAKE_INSPECT_STATE:-running exit=0 oomkilled=false error=\"\"}"
    exit 0
    ;;
  logs)
    echo "${FAKE_LOGS_LINE:-fake-mongod-log}"
    exit 0
    ;;
  *)
    echo "unexpected fake docker subcommand: $cmd" >&2
    exit 99
    ;;
esac
EOF
chmod +x "$TMP/bin/docker"

# run_case <name> <pull_secs> <sleep_step> <ping_pass_on> <inspect_state> <run_rc> <logs_line> [extra start_mongo args...]
# Runs start_mongo in an isolated subshell with virtual clock jumps in
# docker_pull_retry and sleep so every case tests the real 60 s budget in <1 s.
run_case() {
  local case_name=$1 pull_secs=$2 sleep_step=$3 ping_pass_on=$4 inspect_state=$5 run_rc=$6 logs_line=$7
  shift 7
  local state_dir="$TMP/$case_name"
  mkdir -p "$state_dir"
  LAST_STATE="$state_dir"
  LAST_OUT="$state_dir/output.log"
  LAST_RC=0
  (
    export PATH="$FAKE_PATH"
    export FAKE_STATE="$state_dir"
    export FAKE_PING_PASS_ON="$ping_pass_on"
    export FAKE_INSPECT_STATE="$inspect_state"
    export FAKE_RUN_RC="$run_rc"
    export FAKE_LOGS_LINE="$logs_line"
    # shellcheck source=mongo-ci.sh
    source "$DIR/mongo-ci.sh"
    docker_pull_retry() {
      printf 'pull %s\n' "$*" >> "$FAKE_STATE/calls.log"
      SECONDS=$((SECONDS + pull_secs))
    }
    sleep() {
      SECONDS=$((SECONDS + sleep_step))
    }
    start_mongo "$@"
  ) >"$LAST_OUT" 2>&1 || LAST_RC=$?
  LAST_PINGS=0
  [ -f "$state_dir/ping_count" ] && LAST_PINGS=$(cat "$state_dir/ping_count")
}

# Case 1: Exact keploy#5671 job 161787299402 scenario: pull takes 65 s (>60 s),
# then mongod answers on the 2nd ping. Must pass and forward extra run flags.
run_case "slow-pull-over-60s" 65 1 2 'running exit=0 oomkilled=false error=""' 0 "ok-log" --net keploy-network
if [ "$LAST_RC" -ne 0 ]; then
  fail "slow-pull-over-60s: expected rc=0, got rc=$LAST_RC (pings=$LAST_PINGS); output: $(cat "$LAST_OUT")"
elif [ "$LAST_PINGS" -ne 2 ]; then
  fail "slow-pull-over-60s: expected 2 pings, got $LAST_PINGS"
elif ! grep -qF -- "run -d --name mongoDb -p 27017:27017 --net keploy-network mongo" "$LAST_STATE/calls.log"; then
  fail "slow-pull-over-60s: docker run flags mismatch: $(cat "$LAST_STATE/calls.log")"
elif ! grep -qF -- "exec -e HOME=/tmp mongoDb mongosh" "$LAST_STATE/calls.log"; then
  fail "slow-pull-over-60s: docker exec HOME=/tmp mismatch: $(cat "$LAST_STATE/calls.log")"
else
  pass "slow-pull-over-60s"
fi

# Case 2: Pull takes 75 s and container takes 45 s (3 failed probes @ 15 s)
# after start before answering ping on the 4th probe. Must still pass.
run_case "slow-pull-and-slow-start" 75 15 4 'running exit=0 oomkilled=false error=""' 0 "ok-log"
if [ "$LAST_RC" -ne 0 ] || [ "$LAST_PINGS" -ne 4 ]; then
  fail "slow-pull-and-slow-start: expected rc=0 pings=4, got rc=$LAST_RC pings=$LAST_PINGS; output: $(cat "$LAST_OUT")"
else
  pass "slow-pull-and-slow-start"
fi

# Case 3: Pull takes 70 s and container NEVER answers ping. Must still wait
# the full 60 s post-pull budget (3 probes @ 20 s), fail with exit 1, report
# the last probe error, and print container logs.
run_case "slow-pull-never-ready" 70 20 0 'running exit=0 oomkilled=false error=""' 0 "fake-mongod-startup-log"
if [ "$LAST_RC" -ne 1 ]; then
  fail "slow-pull-never-ready: expected rc=1, got rc=$LAST_RC"
elif [ "$LAST_PINGS" -lt 3 ]; then
  fail "slow-pull-never-ready: expected >=3 pings during 60s post-pull wait, got $LAST_PINGS; output: $(cat "$LAST_OUT")"
elif ! grep -qF "did not answer a ping within 60 seconds" "$LAST_OUT"; then
  fail "slow-pull-never-ready: missing timeout message: $(cat "$LAST_OUT")"
elif ! grep -qF "ECONNREFUSED" "$LAST_OUT"; then
  fail "slow-pull-never-ready: missing last probe error: $(cat "$LAST_OUT")"
elif ! grep -qF "fake-mongod-startup-log" "$LAST_OUT"; then
  fail "slow-pull-never-ready: missing container logs: $(cat "$LAST_OUT")"
else
  pass "slow-pull-never-ready"
fi

# Case 4: Pull takes 65 s and container exits during startup. Must probe once,
# detect exited state immediately, and print state + logs.
run_case "exited-after-slow-pull" 65 1 0 'exited exit=14 oomkilled=false error=""' 0 "fake-mongod-crash-log"
if [ "$LAST_RC" -ne 1 ]; then
  fail "exited-after-slow-pull: expected rc=1, got rc=$LAST_RC"
elif [ "$LAST_PINGS" -ne 1 ]; then
  fail "exited-after-slow-pull: expected 1 ping before exit detection, got $LAST_PINGS; output: $(cat "$LAST_OUT")"
elif ! grep -qF "stopped while it started: exited exit=14" "$LAST_OUT"; then
  fail "exited-after-slow-pull: missing exited state message: $(cat "$LAST_OUT")"
elif ! grep -qF "fake-mongod-crash-log" "$LAST_OUT"; then
  fail "exited-after-slow-pull: missing container logs: $(cat "$LAST_OUT")"
else
  pass "exited-after-slow-pull"
fi

# Case 5: docker run fails -> start_mongo returns 1 immediately with 0 pings.
run_case "docker-run-fails" 10 1 1 'running exit=0 oomkilled=false error=""' 125 "unused-log"
if [ "$LAST_RC" -ne 1 ] || [ "$LAST_PINGS" -ne 0 ]; then
  fail "docker-run-fails: expected rc=1 pings=0, got rc=$LAST_RC pings=$LAST_PINGS; output: $(cat "$LAST_OUT")"
else
  pass "docker-run-fails"
fi

# Case 6: Custom MONGO_NAME and MONGO_IMAGE with slow pull.
MONGO_NAME=mongo_custom MONGO_IMAGE=mongo:7 run_case "custom-name-image" 65 1 1 'running exit=0 oomkilled=false error=""' 0 "ok-log" --net custom-net
if [ "$LAST_RC" -ne 0 ] || [ "$LAST_PINGS" -ne 1 ]; then
  fail "custom-name-image: expected rc=0 pings=1, got rc=$LAST_RC pings=$LAST_PINGS; output: $(cat "$LAST_OUT")"
elif ! grep -qF -- "pull mongo:7" "$LAST_STATE/calls.log"; then
  fail "custom-name-image: expected pull mongo:7: $(cat "$LAST_STATE/calls.log")"
elif ! grep -qF -- "run -d --name mongo_custom -p 27017:27017 --net custom-net mongo:7" "$LAST_STATE/calls.log"; then
  fail "custom-name-image: docker run mismatch: $(cat "$LAST_STATE/calls.log")"
elif ! grep -qF -- "exec -e HOME=/tmp mongo_custom mongosh" "$LAST_STATE/calls.log"; then
  fail "custom-name-image: docker exec mismatch: $(cat "$LAST_STATE/calls.log")"
else
  pass "custom-name-image"
fi

# Case 7: Caller runs under `bash -euo pipefail` (as GitHub Actions steps do):
# a >60 s pull followed by a failed ping and then a passing ping must not trip
# errexit or nounset.
state_dir="$TMP/errexit-nounset-slow-pull"
mkdir -p "$state_dir"
LAST_RC=0
PATH="$FAKE_PATH" \
  FAKE_STATE="$state_dir" \
  FAKE_PING_PASS_ON=2 \
  FAKE_INSPECT_STATE='running exit=0 oomkilled=false error=""' \
  FAKE_RUN_RC=0 \
  FAKE_LOGS_LINE="ok-log" \
  bash -euo pipefail -c '
    source "$1/mongo-ci.sh"
    docker_pull_retry() { SECONDS=$((SECONDS + 65)); }
    sleep() { SECONDS=$((SECONDS + 1)); }
    start_mongo
  ' _ "$DIR" >"$state_dir/output.log" 2>&1 || LAST_RC=$?
LAST_PINGS=0
[ -f "$state_dir/ping_count" ] && LAST_PINGS=$(cat "$state_dir/ping_count")
if [ "$LAST_RC" -ne 0 ] || [ "$LAST_PINGS" -ne 2 ]; then
  fail "errexit-nounset-slow-pull: expected rc=0 pings=2, got rc=$LAST_RC pings=$LAST_PINGS; output: $(cat "$state_dir/output.log")"
else
  pass "errexit-nounset-slow-pull"
fi

if [ "$FAILS" -ne 0 ]; then
  echo "$FAILS case(s) failed"
  exit 1
fi
echo "all mongo-ci.sh cases passed"
