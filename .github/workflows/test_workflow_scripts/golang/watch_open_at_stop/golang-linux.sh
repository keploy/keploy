#!/usr/bin/env bash
# E2E: an HTTP long-poll watch still open when keploy record stops is recorded
# as an open-at-stop timeout fault and held on replay instead of returning 502
# (without a lane) or a synthetic 204 (with an httpPoll async lane).
#
# Scenarios (E1-E7):
#   E1: No async lane. Record 2x GET /hello while GET /v1/buckets/app-config?watch=true
#       stays open until SIGINT. Assert mocks.yaml has the watch mock with
#       fault {kind: timeout, open_at_stop: true} and no response. Replay with
#       dep down: both tests PASS, no FATAL, rc=0, and replay logs the
#       open-at-stop fault summary line.
#   E6: Timing and clean teardown on E1: first-to-last test verdict < 5s with
#       --api-timeout 10, keploy test exits within 15s of the last test, and
#       no app or agent process remains after the run.
#   E2: With an httpPoll async lane matching ^/v1/buckets/.*$ + watch=true:
#       the recorded watch mock is unstamped (no async: block), and replay
#       passes both tests.
#   E3: Old recording (copy of E1's set with the watch=true mock deleted):
#       - with the httpPoll lane: replay passes both tests and logs
#         "no recorded answer: holding";
#       - without a lane (negative control): replay fails with 502, proving
#         old recordings need either a re-record or the httpPoll lane.
#   E4: Replay E1's set under KEPLOY_PROVEN=1: both tests PASS.
#   E5: Replay E1's set with --remove-unused-mocks: both tests PASS and the
#       open-at-stop watch mock is kept; a second plain replay also PASSes.
#   E8: The watch's upstream sends its response head at once (200, chunked)
#       and holds the body (dep -watch-sends-head). The watch stays held for
#       more than openAtStopAfterHeadQuiet (2s) before the stop. Assert
#       mocks.yaml has the watch mock with fault {kind: timeout, open_at_stop:
#       true, after_head: true} and the 200 head. Replay with dep down (plain,
#       KEPLOY_PROVEN=1 in E8b, narrow httpPoll lane in E8c, and broad httpPoll
#       lane matching both plain fetch and watch=true in E8d): both tests PASS,
#       no FATAL, and replay logs the after-head open-at-stop fault line.
#       Before, the half-answered watch was left out and replay failed with 502.
#   E7: Answered + open-at-stop twin: app also polls GET /status every 200ms;
#       dep answers the first polls with 200, then holds the last /status poll
#       open at record stop so mocks.yaml has both answered and open-at-stop
#       /status mocks with the identical request. Replay with dep down: every
#       /status poll is answered 200 (never held by the open-at-stop mock) and
#       both /hello tests PASS.
#
# Matrix: E1-E8 run in every record/replay pairing. E8/E8b/E8c/E8d need
# after-head support on both sides (introduced in E8_FIXED_IN=3.7.42). A side
# that is a release before E8_FIXED_IN is asserted to do what that release does
# (recorder leaves the watch out; replayer skips the after-head mock; watch
# fails with 502), with a ::notice::; once latest carries E8_FIXED_IN, the full
# E8/E8b/E8c/E8d assertions hold in all three pairings.
#
# Ports: 8099 (app), 9099 (dep), overridable via APP_PORT / DEP_PORT.
# Env: RECORD_BIN, REPLAY_BIN, WORK.

# keploy runs under sudo, which hands it only the variables its command line
# names (sudo-rs, Ubuntu 26.04's sudo, ignores -E): SUDO_ENV names the
# switches a workflow sets for keploy, each only while it is set.
# shellcheck source=../../sudo_env.sh
source "$(dirname "${BASH_SOURCE[0]}")/../../sudo_env.sh" || exit 1
# Each replay whose exit code is checked is bounded by the hang guard, never
# timeout(1): Ubuntu 26.04's timeout exits 128+signal or 124 where keploy
# exited 0 (hang_guard.sh).
# shellcheck source=../../hang_guard.sh
source "$(dirname "${BASH_SOURCE[0]}")/../../hang_guard.sh" || exit 1

set -uo pipefail

RECORD_BIN="${RECORD_BIN:-keploy}"
REPLAY_BIN="${REPLAY_BIN:-$RECORD_BIN}"
SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP="${APP_PORT:-8099}"
DEP="${DEP_PORT:-9099}"
FAIL=0

fail() {
    echo "::error::$*"
    FAIL=$((FAIL + 1))
}


WORK_OWNED=0
if [ -z "${WORK:-}" ]; then
    WORK="$(mktemp -d "${TMPDIR:-/tmp}/watch-open-at-stop.XXXXXX")" || exit 1
    WORK_OWNED=1
else
    mkdir -p "$WORK" || exit 1
fi
echo "work dir: $WORK"

(cd "$SRC" && go build -o "$WORK/dep" ./dep && go build -o "$WORK/app" ./app) || {
    echo "::error::build failed"
    exit 1
}

APP_BASE_CMD="$WORK/app -listen 127.0.0.1:$APP -dep http://127.0.0.1:$DEP"
DEP_CMD="$WORK/dep -listen 127.0.0.1:$DEP"
OPEN_AT_STOP_SUMMARY="open when the recording stopped: no answer, held until the application closed, as recorded"

listening() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }

# pid_running PID: whether PID still runs, via /proc/<pid>/stat so it works on
# root-owned sudo processes where kill -0 returns EPERM.
pid_running() {
    local st
    case $1 in "" | *[!0-9]*) return 1 ;; esac
    { read -r st <"/proc/$1/stat"; } 2>/dev/null || return 1
    st=${st##*) }
    [ "${st%% *}" != Z ]
}

# wait_listen <port> <pid>: until something listens on port; fails immediately
# if pid exits or after 120s.
wait_listen() {
    local n=0
    until listening "$1"; do
        pid_running "$2" || return 1
        n=$((n + 1))
        [ "$n" -gt 600 ] && return 1
        sleep 0.2
    done
}

test_files() {
    find keploy/test-set-0/tests -maxdepth 1 -name '*.yaml' -size +0c 2>/dev/null | wc -l
}

wait_tests() {
    local want="$1" pid="$2" n=0
    until [ "$(test_files)" -ge "$want" ]; do
        pid_running "$pid" || return 1
        n=$((n + 1))
        [ "$n" -gt 300 ] && return 1
        sleep 0.2
    done
}

wait_grep() {
    local pattern="$1" file="$2" pid="$3" n=0
    until grep -qE "$pattern" "$file" 2>/dev/null; do
        pid_running "$pid" || return 1
        n=$((n + 1))
        [ "$n" -gt 200 ] && return 1
        sleep 0.2
    done
}

own() { sudo chown -R "$(id -u):$(id -g)" . 2>/dev/null || true; }

stop_pid() {
    local sudo_pid="$1" child
    child="$(pgrep -P "$sudo_pid" 2>/dev/null | head -n1)"
    [ -n "$child" ] && sudo kill -INT "$child" 2>/dev/null
    wait "$sudo_pid" 2>/dev/null
}

newest_run() { find keploy/reports -maxdepth 1 -type d -name 'test-run-*' 2>/dev/null | sort -t- -k3 -n | tail -n1; }
REPORT() { echo "$(newest_run)/test-set-0-report.yaml"; }
set_status() { yq -r '.status' "$(REPORT)" 2>/dev/null; }
set_success() { yq -r '.success' "$(REPORT)" 2>/dev/null; }
set_failure() { yq -r '.failure' "$(REPORT)" 2>/dev/null; }

DEP_PID=""
REC_PID=""
cleanup() {
    [ -n "${REC_PID:-}" ] && stop_pid "$REC_PID"
    [ -n "${DEP_PID:-}" ] && { kill "$DEP_PID" 2>/dev/null || true; wait "$DEP_PID" 2>/dev/null || true; }
    if [ "$WORK_OWNED" -eq 1 ] && [ -n "${WORK:-}" ] && [ -d "$WORK" ]; then
        rm -rf "$WORK" 2>/dev/null || sudo rm -rf "$WORK" 2>/dev/null || true
    fi
}
trap cleanup EXIT

for p in "$APP" "$DEP"; do
    if listening "$p"; then
        echo "::error::port $p is in use"
        exit 1
    fi
done

write_httppoll_lane() {
    cat >keploy.yml <<'YML'
async:
    lanes:
        - name: config-watch
          type: httpPoll
          match:
              pathRegex: "^/v1/buckets/.*$"
          matchQuery:
              watch: "true"
YML
}

write_broad_httppoll_lane() {
    cat >keploy.yml <<'YML'
async:
    lanes:
        - name: config-bucket
          type: httpPoll
          match:
              pathRegex: "^/v1/buckets/.*$"
YML
}

# bin_version <bin>: prints the version token from `<bin> --version` (the token
# after `Keploy `). Fails if the binary cannot execute or prints no version.
bin_version() {
    local out ver
    out="$("$1" --version 2>/dev/null)" || return 1
    ver="$(printf '%s\n' "$out" | sed -nE 's/^Keploy[[:space:]]+v?([^[:space:]]+).*/\1/p' | tail -n1)"
    [ -n "$ver" ] || return 1
    printf '%s\n' "$ver"
}

# version_supports_after_head <ver>:
#   0 -> dev build ("3-dev"), CI SHA build (7..64 hex chars), or release >= 3.7.42
#   1 -> released semver < 3.7.42 (does not carry after-head open-at-stop)
#   2 -> unrecognized version string (caller must fail closed)
version_supports_after_head() {
    local ver="$1" maj min pat rest
    if [[ "$ver" =~ ^([0-9]+)\.([0-9]+)\.([0-9]+)(.*)$ ]]; then
        maj="${BASH_REMATCH[1]}"
        min="${BASH_REMATCH[2]}"
        pat="${BASH_REMATCH[3]}"
        rest="${BASH_REMATCH[4]}"
        if (( 10#$maj != 3 )); then
            (( 10#$maj > 3 )) && return 0 || return 1
        fi
        if (( 10#$min != 7 )); then
            (( 10#$min > 7 )) && return 0 || return 1
        fi
        if (( 10#$pat != 42 )); then
            (( 10#$pat > 42 )) && return 0 || return 1
        fi
        # Exact 3.7.42: pre-release suffix (e.g. 3.7.42-rc1) sorts below release.
        [[ "$rest" != -* ]] && return 0 || return 1
    fi
    if [[ "$ver" =~ ^[0-9]+-dev$ ]] || [[ "$ver" =~ ^[0-9a-fA-F]{7,64}(-dirty)?$ ]]; then
        return 0
    fi
    return 2
}

# count_mocks <file> <yq-select-expr>: count matching YAML documents in a
# multi-document mocks.yaml.
count_mocks() {
    local file="$1" expr="$2"
    yq ea "[.] | map(select($expr)) | length" "$file" 2>/dev/null || echo 0
}

check_no_race() {
    local label="$1"
    if grep -q 'WARNING: DATA RACE' ./*.log 2>/dev/null; then
        fail "$label: data race detected in keploy log"
    fi
}

check_hello_record() {
    local label="$1" i got
    for i in 1 2; do
        got="$(curl -fsS "http://127.0.0.1:$APP/hello")"
        [ "$got" = "docs at http://docs.internal/v1" ] || fail "$label: GET /hello #$i returned '$got', want 'docs at http://docs.internal/v1'"
    done
}

# record_scenario <label> <app_cmd> [status_poll] [hold_secs]
# Starts dep ($DEP_CMD), records 2x /hello while watch=true stays open, waits
# hold_secs (default 1) with the watch open, stops record with watch (and, for
# E7, the last /status poll) open, then stops dep.
record_scenario() {
    local label="$1" app_cmd="$2" status_poll="${3:-0}" hold_secs="${4:-1}"
    rm -rf keploy dep.log record.log
    $DEP_CMD >dep.log 2>&1 &
    DEP_PID=$!
    wait_listen "$DEP" "$DEP_PID" || { fail "$label: dep did not start"; return 1; }

    # shellcheck disable=SC2024
    sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" record -c "$app_cmd" \
        --generateGithubActions=false --disable-tele --debug >record.log 2>&1 </dev/null &
    REC_PID=$!
    if ! wait_listen "$APP" "$REC_PID"; then
        fail "$label: app did not start under keploy record"
        tail -40 record.log
        kill "$DEP_PID" 2>/dev/null || true
        wait "$DEP_PID" 2>/dev/null || true
        DEP_PID=""
        REC_PID=""
        return 1
    fi

    if [ "$status_poll" = 1 ]; then
        # Ensure answered /status mocks are recorded before test 1 (startup pool).
        local n=0 ans=0
        until [ "$ans" -ge 2 ]; do
            pid_running "$REC_PID" || { fail "$label: keploy record exited before /status polls were answered"; break; }
            pid_running "$DEP_PID" || { fail "$label: dep exited before /status polls were answered"; break; }
            ans="$(curl -fsS "http://127.0.0.1:$DEP/status-stats" 2>/dev/null | sed -nE 's/^answered=([0-9]+).*/\1/p')"
            ans="${ans:-0}"
            n=$((n + 1))
            [ "$n" -gt 150 ] && { fail "$label: timed out waiting for 2 answered /status polls (got $ans)"; break; }
            sleep 0.1
        done
    fi

    check_hello_record "$label"
    wait_tests 2 "$REC_PID" || fail "$label: expected 2 recorded tests, got $(test_files)"
    wait_grep 'dep: watch open' dep.log "$DEP_PID" || fail "$label: dep never observed an open watch=true request"

    if [ "$status_poll" = 1 ]; then
        curl -fsS "http://127.0.0.1:$DEP/status-hold" >/dev/null || fail "$label: GET /status-hold failed"
        wait_grep 'dep: status held open' dep.log "$DEP_PID" || fail "$label: dep never observed a held /status request"
    fi

    # Keep the watch (and held /status for E7) cleanly open, then stop record.
    sleep "$hold_secs"
    stop_pid "$REC_PID"
    REC_PID=""
    kill "$DEP_PID" 2>/dev/null || true
    wait "$DEP_PID" 2>/dev/null || true
    DEP_PID=""
    own
}

# replay_expect_pass <label> <log_prefix> <app_cmd> [extra_keploy_args...]
# Sets RC and REPLAY_END_EPOCH.
replay_expect_pass() {
    local label="$1" log_prefix="$2" app_cmd="$3" before
    shift 3
    before="$(newest_run)"
    bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test \
        -c "$app_cmd" --delay 3 --api-timeout 10 \
        --generateGithubActions=false --disable-tele "$@" >"${log_prefix}.log" 2>&1 </dev/null
    RC=$?
    REPLAY_END_EPOCH="$(date +%s)"
    own
    if [ "$(newest_run)" = "$before" ] || [ ! -f "$(REPORT)" ]; then
        fail "$label: keploy test wrote no report (exit $RC)"
        tail -40 "${log_prefix}.log"
        return 1
    fi
    if [ "$RC" -ne 0 ] || [ "$(set_status)" != PASSED ] || [ "$(set_success)" != 2 ] || [ "$(set_failure)" != 0 ]; then
        fail "$label: expected PASS with 2/2 tests (rc=$RC, status=$(set_status), success=$(set_success), failure=$(set_failure))"
        tail -40 "${log_prefix}.log"
        return 1
    fi
    if grep -q 'FATAL:' "${log_prefix}.log"; then
        fail "$label: app logged FATAL during replay"
        grep -n 'FATAL:' "${log_prefix}.log" | head -10
        return 1
    fi
    return 0
}

# ---------------------------------------------------------------------------
# E1 + E6: No lane — record with watch open, replay with dep down, check
#          timing & clean teardown
# ---------------------------------------------------------------------------
echo "== E1 + E6: no lane, record with watch open, replay & teardown timing =="
mkdir -p "$WORK/e1" && cd "$WORK/e1" || exit 1
record_scenario "E1" "$APP_BASE_CMD" 0

E1_MOCKS="keploy/test-set-0/mocks.yaml"
if [ ! -f "$E1_MOCKS" ]; then
    fail "E1: mocks.yaml not found after recording"
else
    watch_open_count="$(count_mocks "$E1_MOCKS" '((.spec.req.url // "") | test("watch=true")) and .spec.fault.kind == "timeout" and .spec.fault.open_at_stop == true and ((.spec.resp.status_code // 0) == 0) and ((.spec.resp.body // "") == "")')"
    echo "E1: recorded watch=true open-at-stop mocks: $watch_open_count"
    [ "$watch_open_count" -ge 1 ] || {
        fail "E1: mocks.yaml missing watch=true mock with fault {kind: timeout, open_at_stop: true} and no response"
        cat "$E1_MOCKS"
    }
fi

if replay_expect_pass "E1" "e1-replay" "$APP_BASE_CMD"; then
    if ! grep -qF "$OPEN_AT_STOP_SUMMARY" e1-replay.log; then
        fail "E1: replay log missing open-at-stop summary line: '$OPEN_AT_STOP_SUMMARY'"
        grep -nE 'fault|open when|served a mock' e1-replay.log | tail -20
    else
        echo "E1: PASS (open-at-stop fault served summary present)"
    fi

    # E6: timing & clean teardown assertions on E1's replay.
    first_started="$(yq -r '[.tests[].started] | min' "$(REPORT)" 2>/dev/null)"
    last_completed="$(yq -r '[.tests[].completed] | max' "$(REPORT)" 2>/dev/null)"
    case "$first_started:$last_completed" in
        [0-9]*:[0-9]*)
            verdict_span=$((last_completed - first_started))
            exit_after_last=$((REPLAY_END_EPOCH - last_completed))
            echo "E6: first-to-last verdict span=${verdict_span}s (limit <5s), exit after last test=${exit_after_last}s (limit <15s)"
            [ "$verdict_span" -lt 5 ] || fail "E6: first-to-last test verdict took ${verdict_span}s, want < 5s (with --api-timeout 10)"
            [ "$exit_after_last" -lt 15 ] || fail "E6: keploy test exited ${exit_after_last}s after last test, want < 15s"
            ;;
        *)
            fail "E6: could not read test timestamps from $(REPORT) (started='$first_started', completed='$last_completed')"
            ;;
    esac

    leftover_app="$(pgrep -af -- "$WORK/app" 2>/dev/null || true)"
    [ -z "$leftover_app" ] || fail "E6: leftover app process after keploy test: $leftover_app"
    if listening "$APP"; then
        fail "E6: port $APP is still listening after keploy test"
    fi
    leftover_agent="$(pgrep -af -- ' agent --port [0-9]+ --proxy-port [0-9]+ ' 2>/dev/null || true)"
    [ -z "$leftover_agent" ] || fail "E6: leftover agent process after keploy test: $leftover_agent"
    echo "E6: PASS (timing and teardown clean)"
fi
check_no_race "E1/E6"

# ---------------------------------------------------------------------------
# E2: httpPoll lane — watch mock recorded unstamped, replay passes
# ---------------------------------------------------------------------------
echo "== E2: httpPoll lane, watch mock unstamped, replay passes =="
mkdir -p "$WORK/e2" && cd "$WORK/e2" || exit 1
write_httppoll_lane
record_scenario "E2" "$APP_BASE_CMD" 0

E2_MOCKS="keploy/test-set-0/mocks.yaml"
if [ ! -f "$E2_MOCKS" ]; then
    fail "E2: mocks.yaml not found after recording"
else
    e2_watch_open="$(count_mocks "$E2_MOCKS" '((.spec.req.url // "") | test("watch=true")) and .spec.fault.kind == "timeout" and .spec.fault.open_at_stop == true')"
    e2_watch_stamped="$(count_mocks "$E2_MOCKS" '((.spec.req.url // "") | test("watch=true")) and .async != null')"
    echo "E2: watch=true open-at-stop=$e2_watch_open, stamped_with_async=$e2_watch_stamped"
    [ "$e2_watch_open" -ge 1 ] || fail "E2: mocks.yaml missing watch=true open-at-stop mock"
    [ "$e2_watch_stamped" -eq 0 ] || {
        fail "E2: watch=true open-at-stop mock must be unstamped (no async: block), found $e2_watch_stamped stamped"
        yq -N 'select((.spec.req.url // "") | test("watch=true"))' "$E2_MOCKS"
    }
fi

if replay_expect_pass "E2" "e2-replay" "$APP_BASE_CMD"; then
    echo "E2: PASS (httpPoll lane, watch mock unstamped, replay green)"
fi
check_no_race "E2"

# ---------------------------------------------------------------------------
# E3: Old recording (E1's set with watch=true mock deleted)
#     E3a: with httpPoll lane -> NEVER fabricates a synthetic 204; logs lane
#          decision (stream_present=false) and falls through to paced 502 miss
#     E3b: without lane -> FAILs with 502 (explicit negative control)
# ---------------------------------------------------------------------------
echo "== E3a: old recording (no watch mock) WITH httpPoll lane (no synthetic 204; falls through to paced 502) =="
mkdir -p "$WORK/e3-lane" && cd "$WORK/e3-lane" || exit 1
rm -rf keploy
cp -a "$WORK/e1/keploy" ./keploy
rm -rf keploy/reports
yq -i 'select((.spec.req.url // "") | test("watch=true") | not)' keploy/test-set-0/mocks.yaml
remaining_watch="$(count_mocks keploy/test-set-0/mocks.yaml '(.spec.req.url // "") | test("watch=true")')"
[ "$remaining_watch" -eq 0 ] || fail "E3a: failed to delete watch=true mock from copied mocks.yaml"
write_httppoll_lane

bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test \
    -c "$APP_BASE_CMD" --delay 3 --api-timeout 10 \
    --generateGithubActions=false --disable-tele >e3-lane-replay.log 2>&1 </dev/null
E3A_RC=$?
own
if grep -qE 'config watch failed: 204|204 No Content' e3-lane-replay.log; then
    fail "E3a: httpPoll lane fabricated a synthetic 204 on an empty stream"
    tail -40 e3-lane-replay.log
elif [ "$E3A_RC" -eq 0 ]; then
    fail "E3a: unexpectedly passed (rc=0) with no watch mock; expected fallthrough 502 miss (not 204)"
    tail -40 e3-lane-replay.log
elif ! grep -qF "async lane decision" e3-lane-replay.log || ! grep -qF '"stream_present": false' e3-lane-replay.log; then
    fail "E3a: replay log missing per-connection 'async lane decision' with stream_present=false"
    grep -nE 'async|lane|502' e3-lane-replay.log | tail -25
elif ! grep -qE 'config watch failed: 502|502 already sent|no matching mock.*502' e3-lane-replay.log; then
    fail "E3a: failed (rc=$E3A_RC) but did not fall through to expected 502 mock miss"
    tail -40 e3-lane-replay.log
else
    echo "E3a: PASS (old recording + httpPoll lane never fabricated 204; fell through to paced 502 miss with lane decision logged)"
fi
check_no_race "E3a"

echo "== E3b: old recording (no watch mock) WITHOUT lane (negative control: must 502) =="
mkdir -p "$WORK/e3-nolane" && cd "$WORK/e3-nolane" || exit 1
rm -rf keploy keploy.yml
cp -a "$WORK/e1/keploy" ./keploy
rm -rf keploy/reports
yq -i 'select((.spec.req.url // "") | test("watch=true") | not)' keploy/test-set-0/mocks.yaml
remaining_watch="$(count_mocks keploy/test-set-0/mocks.yaml '(.spec.req.url // "") | test("watch=true")')"
[ "$remaining_watch" -eq 0 ] || fail "E3b: failed to delete watch=true mock from copied mocks.yaml"

bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test \
    -c "$APP_BASE_CMD" --delay 3 --api-timeout 10 \
    --generateGithubActions=false --disable-tele >e3-nolane-replay.log 2>&1 </dev/null
E3B_RC=$?
own
if [ "$E3B_RC" -eq 0 ]; then
    fail "E3b: negative control unexpectedly passed (rc=0) without watch mock or lane"
elif ! grep -qE 'config watch failed: 502|502 already sent|no matching mock.*502' e3-nolane-replay.log; then
    fail "E3b: negative control failed (rc=$E3B_RC) but did not show expected 502 mock miss"
    tail -40 e3-nolane-replay.log
else
    echo "E3b: PASS (negative control failed rc=$E3B_RC with 502 as expected; old sets need a re-record or the lane)"
fi
check_no_race "E3b"

# ---------------------------------------------------------------------------
# E4: Replay E1's set under KEPLOY_PROVEN=1
# ---------------------------------------------------------------------------
echo "== E4: replay E1's set with KEPLOY_PROVEN=1 =="
mkdir -p "$WORK/e4" && cd "$WORK/e4" || exit 1
rm -rf keploy keploy.yml
cp -a "$WORK/e1/keploy" ./keploy
rm -rf keploy/reports

before="$(newest_run)"
bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_PROVEN=1 "$REPLAY_BIN" test \
    -c "$APP_BASE_CMD" --delay 3 --api-timeout 10 \
    --generateGithubActions=false --disable-tele >e4-replay.log 2>&1 </dev/null
E4_RC=$?
own
verify_ran 1 e4-replay.log || fail "E4: verify_ran failed on e4-replay.log"
if [ "$(newest_run)" = "$before" ] || [ ! -f "$(REPORT)" ]; then
    fail "E4: keploy test wrote no report (rc=$E4_RC)"
    tail -40 e4-replay.log
elif [ "$E4_RC" -ne 0 ] || [ "$(set_status)" != PASSED ] || [ "$(set_success)" != 2 ] || [ "$(set_failure)" != 0 ]; then
    fail "E4: KEPLOY_PROVEN=1 replay failed (rc=$E4_RC, status=$(set_status), success=$(set_success), failure=$(set_failure))"
    tail -40 e4-replay.log
elif grep -q 'FATAL:' e4-replay.log; then
    fail "E4: app logged FATAL under KEPLOY_PROVEN=1"
else
    echo "E4: PASS (KEPLOY_PROVEN=1 replay passed 2/2)"
fi
check_no_race "E4"

# ---------------------------------------------------------------------------
# E5: Replay E1's set with --remove-unused-mocks, assert watch mock kept,
#     then plain replay again
# ---------------------------------------------------------------------------
echo "== E5: --remove-unused-mocks keeps open-at-stop watch mock, second replay passes =="
mkdir -p "$WORK/e5" && cd "$WORK/e5" || exit 1
rm -rf keploy keploy.yml
cp -a "$WORK/e1/keploy" ./keploy
rm -rf keploy/reports
cp keploy/test-set-0/mocks.yaml mocks.before-prune.yaml

if replay_expect_pass "E5 (prune)" "e5-prune" "$APP_BASE_CMD" --remove-unused-mocks --debug; then
    kept_watch="$(count_mocks keploy/test-set-0/mocks.yaml '((.spec.req.url // "") | test("watch=true")) and .spec.fault.kind == "timeout" and .spec.fault.open_at_stop == true')"
    echo "E5: watch=true open-at-stop mocks kept after prune: $kept_watch"
    [ "$kept_watch" -ge 1 ] || {
        fail "E5: --remove-unused-mocks pruned the watch=true open-at-stop mock"
        cat keploy/test-set-0/mocks.yaml
    }
    if replay_expect_pass "E5 (after-prune)" "e5-after-prune" "$APP_BASE_CMD"; then
        if ! grep -qF "$OPEN_AT_STOP_SUMMARY" e5-after-prune.log; then
            fail "E5: second plain replay missing open-at-stop summary line"
        else
            echo "E5: PASS (watch mock kept across prune and second replay green)"
        fi
    fi
fi
check_no_race "E5"

# ---------------------------------------------------------------------------
# E8 / E8b / E8c / E8d: The watch's upstream sends its head at once and holds
# the body: recorded open at the stop after its head, held on replay (plain,
# KEPLOY_PROVEN=1, narrow httpPoll lane, and broad httpPoll lane matching both
# plain fetch and watch=true).
#
# E8 needs after-head support on both sides (introduced in E8_FIXED_IN=3.7.42).
# A side that is a release before E8_FIXED_IN is asserted to do what that
# release does (recorder leaves the watch out; replayer skips the after-head
# mock; watch fails with 502), with a ::notice::. Dev/CI builds and releases >=
# E8_FIXED_IN get the full assertions; an unrecognized version fails closed.
# ---------------------------------------------------------------------------
E8_FIXED_IN="3.7.42"
RECORD_VER="$(bin_version "$RECORD_BIN" || true)"
REPLAY_VER="$(bin_version "$REPLAY_BIN" || true)"
E8_REC_FIXED=0
E8_REP_FIXED=0
if [ -z "$RECORD_VER" ] || [ -z "$REPLAY_VER" ]; then
    echo "::error::E8: could not determine binary version (RECORD_BIN='$RECORD_BIN' -> '$RECORD_VER', REPLAY_BIN='$REPLAY_BIN' -> '$REPLAY_VER')"
    exit 1
fi
version_supports_after_head "$RECORD_VER"
rec_ah=$?
version_supports_after_head "$REPLAY_VER"
rep_ah=$?
if [ "$rec_ah" -eq 2 ] || [ "$rep_ah" -eq 2 ]; then
    echo "::error::E8: unrecognized binary version string (RECORD_BIN='$RECORD_VER', REPLAY_BIN='$REPLAY_VER')"
    exit 1
fi
[ "$rec_ah" -eq 0 ] && E8_REC_FIXED=1
[ "$rep_ah" -eq 0 ] && E8_REP_FIXED=1
echo "E8: record=$RECORD_VER (after_head=$E8_REC_FIXED) replay=$REPLAY_VER (after_head=$E8_REP_FIXED) fixed_in=$E8_FIXED_IN"

E8_SUMMARY="open when the recording stopped: upstream sent the head and 0 body bytes, held until the application closed, as recorded"
E8_LEFT_OUT="a captured exchange was not recorded as a mock"
E8_SKIPPED="skipping a mock whose fault this keploy cannot enact"
E8_WATCH_502="config watch failed: 502"

# e8_replay_known_old <label> <log> <rc>: asserts the known behaviour when at
# least one side is a release before E8_FIXED_IN.
e8_replay_known_old() {
    local label="$1" log="$2" rc="$3"
    [ "$rc" -ne 0 ] || fail "$label: replay passed (rc=0); want the watch's 502 with a release before $E8_FIXED_IN"
    grep -qF "$E8_WATCH_502" "$log" || { fail "$label: want '$E8_WATCH_502' with a release before $E8_FIXED_IN"; tail -40 "$log"; }
    if [ "$E8_REC_FIXED" -eq 1 ]; then
        grep -qF "$E8_SKIPPED" "$log" || fail "$label: release replayer before $E8_FIXED_IN missing '$E8_SKIPPED' for the after-head mock"
    fi
}

echo "== E8: watch head sent, body held at stop (open_at_stop + after_head) =="
mkdir -p "$WORK/e8" && cd "$WORK/e8" || exit 1
rm -f keploy.yml
DEP_CMD_PLAIN="$DEP_CMD"
DEP_CMD="$DEP_CMD_PLAIN -watch-sends-head"
# Hold the watch well past openAtStopAfterHeadQuiet (2s) before the stop.
record_scenario "E8" "$APP_BASE_CMD" 0 4
DEP_CMD="$DEP_CMD_PLAIN"
grep -q 'dep: watch head sent' dep.log 2>/dev/null || fail "E8: dep never sent a watch head (is -watch-sends-head wired?)"

E8_MOCKS="keploy/test-set-0/mocks.yaml"
if [ ! -f "$E8_MOCKS" ]; then
    fail "E8: mocks.yaml not found after recording"
else
    e8_watch="$(count_mocks "$E8_MOCKS" '((.spec.req.url // "") | test("watch=true")) and .spec.fault.kind == "timeout" and .spec.fault.open_at_stop == true and .spec.fault.after_head == true and (.spec.resp.status_code // 0) == 200')"
    echo "E8: recorded watch=true open-at-stop after-head mocks: $e8_watch"
    if [ "$E8_REC_FIXED" -eq 1 ]; then
        [ "$e8_watch" -ge 1 ] || {
            fail "E8: mocks.yaml missing watch=true mock with fault {kind: timeout, open_at_stop: true, after_head: true} and a 200 head"
            grep -nE 'left out|not recorded as a mock' record.log | tail -10
            cat "$E8_MOCKS"
        }
    else
        echo "::notice::E8: recorder ($RECORD_VER) is before $E8_FIXED_IN: asserting it leaves the after-head watch out"
        [ "$e8_watch" -eq 0 ] || fail "E8: recorder ($RECORD_VER < $E8_FIXED_IN) recorded an after-head watch; check E8_FIXED_IN"
        grep -qF "$E8_LEFT_OUT" record.log || fail "E8: recorder ($RECORD_VER < $E8_FIXED_IN) missing '$E8_LEFT_OUT' line for the watch"
    fi
fi

if [ "$E8_REC_FIXED" -eq 1 ] && [ "$E8_REP_FIXED" -eq 1 ]; then
    if replay_expect_pass "E8" "e8-replay" "$APP_BASE_CMD"; then
        if ! grep -qF "$E8_SUMMARY" e8-replay.log; then
            fail "E8: replay log missing after-head open-at-stop summary line: '$E8_SUMMARY'"
            grep -nE 'fault|open when|served a mock' e8-replay.log | tail -20
        else
            echo "E8: PASS (watch head replayed, then held)"
        fi
    fi
else
    echo "::notice::E8: pairing (record=$RECORD_VER, replay=$REPLAY_VER) includes a release before $E8_FIXED_IN: asserting replay fails on watch 502"
    bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test \
        -c "$APP_BASE_CMD" --delay 3 --api-timeout 10 \
        --generateGithubActions=false --disable-tele >e8-replay.log 2>&1 </dev/null
    E8_RC=$?
    own
    e8_replay_known_old "E8" e8-replay.log "$E8_RC"
    echo "E8: known behaviour of release before $E8_FIXED_IN asserted (rc=$E8_RC)"
fi
check_no_race "E8"

echo "== E8b: replay E8's set with KEPLOY_PROVEN=1 =="
mkdir -p "$WORK/e8-proven" && cd "$WORK/e8-proven" || exit 1
rm -rf keploy keploy.yml
cp -a "$WORK/e8/keploy" ./keploy
rm -rf keploy/reports
before="$(newest_run)"
bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_PROVEN=1 "$REPLAY_BIN" test \
    -c "$APP_BASE_CMD" --delay 3 --api-timeout 10 \
    --generateGithubActions=false --disable-tele >e8-proven-replay.log 2>&1 </dev/null
E8B_RC=$?
own
verify_ran 1 e8-proven-replay.log || fail "E8b: verify_ran failed on e8-proven-replay.log"
if [ "$E8_REC_FIXED" -ne 1 ] || [ "$E8_REP_FIXED" -ne 1 ]; then
    e8_replay_known_old "E8b" e8-proven-replay.log "$E8B_RC"
    echo "E8b: known behaviour of release before $E8_FIXED_IN asserted (rc=$E8B_RC)"
elif [ "$(newest_run)" = "$before" ] || [ ! -f "$(REPORT)" ]; then
    fail "E8b: keploy test wrote no report (rc=$E8B_RC)"
    tail -40 e8-proven-replay.log
elif [ "$E8B_RC" -ne 0 ] || [ "$(set_status)" != PASSED ] || [ "$(set_success)" != 2 ] || [ "$(set_failure)" != 0 ]; then
    fail "E8b: KEPLOY_PROVEN=1 replay failed (rc=$E8B_RC, status=$(set_status), success=$(set_success), failure=$(set_failure))"
    tail -40 e8-proven-replay.log
elif grep -q 'FATAL:' e8-proven-replay.log; then
    fail "E8b: app logged FATAL under KEPLOY_PROVEN=1"
elif ! grep -qF "$E8_SUMMARY" e8-proven-replay.log; then
    fail "E8b: KEPLOY_PROVEN=1 replay log missing after-head open-at-stop summary line: '$E8_SUMMARY'"
    grep -nE 'fault|open when|served a mock' e8-proven-replay.log | tail -20
else
    echo "E8b: PASS (KEPLOY_PROVEN=1 replay passed 2/2, after-head watch held)"
fi
check_no_race "E8b"

if [ "$E8_REC_FIXED" -eq 1 ] && [ "$E8_REP_FIXED" -eq 1 ]; then
    echo "== E8c: narrow httpPoll lane (watch=true) with after-head watch =="
    mkdir -p "$WORK/e8c" && cd "$WORK/e8c" || exit 1
    write_httppoll_lane
    DEP_CMD="$DEP_CMD_PLAIN -watch-sends-head"
    record_scenario "E8c" "$APP_BASE_CMD" 0 4
    DEP_CMD="$DEP_CMD_PLAIN"
    grep -q 'dep: watch head sent' dep.log 2>/dev/null || fail "E8c: dep never sent a watch head"

    E8C_MOCKS="keploy/test-set-0/mocks.yaml"
    if [ ! -f "$E8C_MOCKS" ]; then
        fail "E8c: mocks.yaml not found after recording"
    else
        e8c_open="$(count_mocks "$E8C_MOCKS" '((.spec.req.url // "") | test("watch=true")) and .spec.fault.kind == "timeout" and .spec.fault.open_at_stop == true and .spec.fault.after_head == true')"
        e8c_stamped="$(count_mocks "$E8C_MOCKS" '((.spec.req.url // "") | test("watch=true")) and .async != null')"
        echo "E8c: watch=true after-head open-at-stop=$e8c_open, stamped_with_async=$e8c_stamped"
        [ "$e8c_open" -ge 1 ] || fail "E8c: mocks.yaml missing after-head open-at-stop watch=true mock under narrow httpPoll lane"
        [ "$e8c_stamped" -eq 0 ] || fail "E8c: watch=true after-head mock must stay unstamped, found $e8c_stamped stamped"
    fi
    if replay_expect_pass "E8c" "e8c-replay" "$APP_BASE_CMD"; then
        if ! grep -qF "$E8_SUMMARY" e8c-replay.log; then
            fail "E8c: replay log missing after-head open-at-stop summary line: '$E8_SUMMARY'"
            grep -nE 'async lane decision|fault|open when|served a mock' e8c-replay.log | tail -20
        else
            echo "E8c: PASS (narrow httpPoll lane fell through to after-head hold)"
        fi
    fi
    check_no_race "E8c"

    echo "== E8d: broad httpPoll lane (matches both plain fetch and watch=true) with after-head watch =="
    mkdir -p "$WORK/e8d" && cd "$WORK/e8d" || exit 1
    write_broad_httppoll_lane
    DEP_CMD="$DEP_CMD_PLAIN -watch-sends-head"
    record_scenario "E8d" "$APP_BASE_CMD" 0 4
    DEP_CMD="$DEP_CMD_PLAIN"
    grep -q 'dep: watch head sent' dep.log 2>/dev/null || fail "E8d: dep never sent a watch head"

    E8D_MOCKS="keploy/test-set-0/mocks.yaml"
    if [ ! -f "$E8D_MOCKS" ]; then
        fail "E8d: mocks.yaml not found after recording"
    else
        e8d_cfg_stamped="$(count_mocks "$E8D_MOCKS" '((.spec.req.url // "") | test("/v1/buckets/app-config$")) and .async.lane == "config-bucket"')"
        e8d_watch_open="$(count_mocks "$E8D_MOCKS" '((.spec.req.url // "") | test("watch=true")) and .spec.fault.kind == "timeout" and .spec.fault.open_at_stop == true and .spec.fault.after_head == true')"
        e8d_watch_stamped="$(count_mocks "$E8D_MOCKS" '((.spec.req.url // "") | test("watch=true")) and .async != null')"
        echo "E8d: plain fetch stamped=$e8d_cfg_stamped, watch after_head=$e8d_watch_open, watch stamped=$e8d_watch_stamped"
        [ "$e8d_cfg_stamped" -ge 1 ] || {
            fail "E8d: plain config fetch was not stamped into broad httpPoll lane"
            cat "$E8D_MOCKS"
        }
        [ "$e8d_watch_open" -ge 1 ] || {
            fail "E8d: mocks.yaml missing after-head open-at-stop watch=true mock"
            cat "$E8D_MOCKS"
        }
        [ "$e8d_watch_stamped" -eq 0 ] || {
            fail "E8d: watch=true open-at-stop mock must stay unstamped, found $e8d_watch_stamped stamped"
            cat "$E8D_MOCKS"
        }
    fi

    if replay_expect_pass "E8d" "e8d-replay" "$APP_BASE_CMD"; then
        if ! grep -qF '"decision": "fallthrough_open_at_stop"' e8d-replay.log; then
            fail "E8d: replay log missing async lane fallthrough_open_at_stop decision"
            grep -nE 'async lane decision|fault|open when|APP:' e8d-replay.log | tail -30
        elif ! grep -qF "$E8_SUMMARY" e8d-replay.log; then
            fail "E8d: replay log missing after-head open-at-stop summary line: '$E8_SUMMARY'"
            grep -nE 'async lane decision|fault|open when|APP:' e8d-replay.log | tail -30
        elif grep -qF 'APP: watch answered' e8d-replay.log; then
            fail "E8d: broad httpPoll lane hijacked the watch instead of holding it open"
            grep -nE 'async lane decision|APP:' e8d-replay.log | tail -30
        else
            echo "E8d: PASS (broad httpPoll lane served plain fetch and deferred watch=true to after-head hold)"
        fi
    fi
    check_no_race "E8d"

    echo "== E8e: partial-body chunked watch (head + first chunk sent, rest held) =="
    mkdir -p "$WORK/e8e" && cd "$WORK/e8e" || exit 1
    rm -f keploy.yml
    DEP_CMD="$DEP_CMD_PLAIN -watch-sends-partial-chunk"
    # Each /hello loads the config again, so every test window has recordings
    # of its own and replay stages each window's mocks anew (copies, in the
    # default mode): the re-arm legs below then check the serve-once across
    # those stagings, not only across one window's.
    E8E_APP_CMD="$APP_BASE_CMD -fetch-on-hello"
    record_scenario "E8e" "$E8E_APP_CMD" 0 4
    DEP_CMD="$DEP_CMD_PLAIN"
    grep -q 'dep: watch head sent' dep.log 2>/dev/null || fail "E8e: dep never sent a watch head + partial chunk"

    E8E_MOCKS="keploy/test-set-0/mocks.yaml"
    if [ ! -f "$E8E_MOCKS" ]; then
        fail "E8e: mocks.yaml not found after recording"
    else
        e8e_watch="$(count_mocks "$E8E_MOCKS" '((.spec.req.url // "") | test("watch=true")) and .spec.fault.kind == "timeout" and .spec.fault.open_at_stop == true and .spec.fault.after_head == true and (.spec.fault.body_bytes // 0) > 0 and (.spec.resp.status_code // 0) == 200')"
        e8e_bytes="$(yq -N 'select(((.spec.req.url // "") | test("watch=true")) and .spec.fault.open_at_stop == true and .spec.fault.after_head == true) | .spec.fault.body_bytes' "$E8E_MOCKS" | head -n1)"
        echo "E8e: recorded partial-body after-head watch mocks=$e8e_watch body_bytes=${e8e_bytes:-0}"
        [ "$e8e_watch" -ge 1 ] || {
            fail "E8e: mocks.yaml missing partial-body after-head open-at-stop watch=true mock (body_bytes > 0)"
            cat "$E8E_MOCKS"
        }
    fi
    if replay_expect_pass "E8e" "e8e-replay" "$E8E_APP_CMD"; then
        e8e_summary="open when the recording stopped: upstream sent the head and ${e8e_bytes:-0} body bytes, held until the application closed"
        if ! grep -qF "$e8e_summary" e8e-replay.log; then
            fail "E8e: replay log missing partial-body after-head summary line: '$e8e_summary'"
            grep -nE 'fault|open when|served a mock' e8e-replay.log | tail -20
        else
            echo "E8e: PASS (partial-body after-head watch replayed head + ${e8e_bytes} body bytes, then held)"
        fi
    fi
    check_no_race "E8e"

    # E8e re-arm: the recorded body bytes are served ONCE. The app re-arms its
    # watch on each /hello (a new connection in a later test window), so the
    # startup watch gets the head and the recorded body bytes, and every
    # re-armed watch, which falls back to the same mock, gets the head only and
    # is held: the same initial events are never delivered twice. In the
    # default mode (each test window stages copies of the set's mocks) and
    # with KEPLOY_PROVEN=1.
    for e8e_mode in default proven; do
        rm -rf keploy/reports
        e8e_env=()
        [ "$e8e_mode" = proven ] && e8e_env=(KEPLOY_PROVEN=1)
        before="$(newest_run)"
        bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" "${e8e_env[@]}" "$REPLAY_BIN" test \
            -c "$E8E_APP_CMD -rearm-on-hello" --delay 3 --api-timeout 10 \
            --generateGithubActions=false --disable-tele >"e8e-rearm-$e8e_mode.log" 2>&1 </dev/null
        e8e_rc=$?
        own
        if [ "$(newest_run)" = "$before" ] || [ ! -f "$(REPORT)" ] || [ "$e8e_rc" -ne 0 ] || [ "$(set_status)" != PASSED ] || [ "$(set_success)" != 2 ] || grep -q 'FATAL:' "e8e-rearm-$e8e_mode.log"; then
            fail "E8e re-arm ($e8e_mode): expected PASS with 2/2 tests (rc=$e8e_rc, status=$(set_status), success=$(set_success))"
            tail -40 "e8e-rearm-$e8e_mode.log"
            continue
        fi
        e8e_full="$(grep -cE "served a mock's fault.*\"mock\": \"[^\"]*\", \"fault\": \"open when the recording stopped: upstream sent the head and ${e8e_bytes:-0} body bytes" "e8e-rearm-$e8e_mode.log" || true)"
        e8e_head="$(grep -c 'body_bytes_already_delivered' "e8e-rearm-$e8e_mode.log" || true)"
        e8e_rearmed="$(grep -cE 'APP: watch#[0-9]+ re-armed after' "e8e-rearm-$e8e_mode.log" || true)"
        e8e_first="$(sed -nE 's/.*APP: watch#1 re-armed after .*read ([0-9]+) body bytes.*/\1/p' "e8e-rearm-$e8e_mode.log" | head -n1)"
        e8e_later="$(sed -nE 's/.*APP: watch#([2-9]|[1-9][0-9]+) re-armed after .*read ([0-9]+) body bytes.*/\2/p' "e8e-rearm-$e8e_mode.log" | sort -u | tr '\n' ' ')"
        echo "E8e re-arm ($e8e_mode): body served=$e8e_full head-only=$e8e_head re-armed=$e8e_rearmed watch#1 read=${e8e_first:-?} later reads=[${e8e_later}]"
        if [ "$e8e_full" -ne 1 ] || [ "$e8e_head" -lt 2 ] || [ "$e8e_rearmed" -lt 2 ] || [ "${e8e_first:-0}" -le 0 ] || [ "$e8e_later" != "0 " ]; then
            fail "E8e re-arm ($e8e_mode): want the recorded body bytes served once (to watch#1), then head-only and held on every re-arm"
            grep -nE "served a mock's fault|APP: watch" "e8e-rearm-$e8e_mode.log" | tail -20
        else
            echo "E8e re-arm ($e8e_mode): PASS (body bytes served once; re-arms head-only and held)"
        fi
    done
    check_no_race "E8e re-arm"
else
    # A release before E8_FIXED_IN on either side: E8c/E8d/E8e are held to what
    # that release does, as E8 is, never skipped. Its recorder leaves the
    # after-head watch out (with or without a lane, with or without a first
    # chunk); its replayer skips the after-head mock, a partial body's too
    # (skipping a mock whose fault this keploy cannot enact); the watch gets
    # the 502 either way.
    e8_old_leg() { # e8_old_leg LABEL DIR DEP_FLAG LANE(none|narrow|broad)
        local label="$1" dir="$2" depflag="$3" lane="$4" n rc
        echo "== $label (release before $E8_FIXED_IN: record=$RECORD_VER, replay=$REPLAY_VER) =="
        mkdir -p "$WORK/$dir" && cd "$WORK/$dir" || exit 1
        rm -f keploy.yml
        case "$lane" in narrow) write_httppoll_lane ;; broad) write_broad_httppoll_lane ;; esac
        DEP_CMD="$DEP_CMD_PLAIN $depflag"
        record_scenario "$label" "$APP_BASE_CMD" 0 4
        DEP_CMD="$DEP_CMD_PLAIN"
        n="$(count_mocks keploy/test-set-0/mocks.yaml '((.spec.req.url // "") | test("watch=true")) and .spec.fault.kind == "timeout" and .spec.fault.open_at_stop == true and .spec.fault.after_head == true')"
        if [ "$E8_REC_FIXED" -eq 1 ]; then
            [ "$n" -ge 1 ] || fail "$label: recorder ($RECORD_VER) did not record the after-head watch"
        else
            echo "::notice::$label: recorder ($RECORD_VER) is before $E8_FIXED_IN: asserting it leaves the after-head watch out"
            [ "$n" -eq 0 ] || fail "$label: recorder ($RECORD_VER < $E8_FIXED_IN) recorded an after-head watch; check E8_FIXED_IN"
            grep -qF "$E8_LEFT_OUT" record.log || fail "$label: recorder ($RECORD_VER < $E8_FIXED_IN) missing '$E8_LEFT_OUT' line for the watch"
        fi
        echo "::notice::$label: pairing includes a release before $E8_FIXED_IN: asserting replay fails on watch 502"
        bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test \
            -c "$APP_BASE_CMD" --delay 3 --api-timeout 10 \
            --generateGithubActions=false --disable-tele >"$dir-replay.log" 2>&1 </dev/null
        rc=$?
        own
        e8_replay_known_old "$label" "$dir-replay.log" "$rc"
        echo "$label: known behaviour of release before $E8_FIXED_IN asserted (rc=$rc)"
        check_no_race "$label"
    }
    e8_old_leg E8c e8c -watch-sends-head narrow
    e8_old_leg E8d e8d -watch-sends-head broad
    e8_old_leg E8e e8e -watch-sends-partial-chunk none
fi

# ---------------------------------------------------------------------------
# E7: Answered + open-at-stop twin (GET /status every 200ms)
# ---------------------------------------------------------------------------
echo "== E7: answered + open-at-stop twin on GET /status =="
mkdir -p "$WORK/e7" && cd "$WORK/e7" || exit 1
E7_APP_CMD="$APP_BASE_CMD -status-poll"
record_scenario "E7" "$E7_APP_CMD" 1

E7_MOCKS="keploy/test-set-0/mocks.yaml"
status_fault_mock=""
watch_fault_mock=""
if [ ! -f "$E7_MOCKS" ]; then
    fail "E7: mocks.yaml not found after recording"
else
    status_answered_count="$(count_mocks "$E7_MOCKS" '((.spec.req.url // "") | test("/status$")) and .spec.fault == null and (.spec.resp.status_code // 0) == 200')"
    status_open_count="$(count_mocks "$E7_MOCKS" '((.spec.req.url // "") | test("/status$")) and .spec.fault.kind == "timeout" and .spec.fault.open_at_stop == true')"
    watch_open_count="$(count_mocks "$E7_MOCKS" '((.spec.req.url // "") | test("watch=true")) and .spec.fault.kind == "timeout" and .spec.fault.open_at_stop == true')"
    status_fault_mock="$(yq -N 'select(((.spec.req.url // "") | test("/status$")) and .spec.fault.open_at_stop == true) | .name' "$E7_MOCKS" | head -n1)"
    watch_fault_mock="$(yq -N 'select(((.spec.req.url // "") | test("watch=true")) and .spec.fault.open_at_stop == true) | .name' "$E7_MOCKS" | head -n1)"
    echo "E7: recorded /status answered=$status_answered_count, /status open_at_stop=$status_open_count ($status_fault_mock), watch open_at_stop=$watch_open_count ($watch_fault_mock)"
    [ "$status_answered_count" -ge 1 ] || fail "E7: mocks.yaml missing answered 200 GET /status mock"
    [ "$status_open_count" -ge 1 ] || fail "E7: mocks.yaml missing open_at_stop GET /status mock"
    [ "$watch_open_count" -ge 1 ] || fail "E7: mocks.yaml missing open_at_stop watch=true mock"
fi

if replay_expect_pass "E7" "e7-replay" "$E7_APP_CMD"; then
    status_ok_lines="$(grep -cE 'APP: status poll #[0-9]+ answered 200' e7-replay.log || true)"
    echo "E7: replay /status polls answered 200: $status_ok_lines"
    [ "$status_ok_lines" -ge 3 ] || {
        fail "E7: expected at least 3 /status polls answered 200 during replay, got $status_ok_lines (possible hold on /status)"
        grep -nE 'APP:|fault|status' e7-replay.log | tail -30
    }
    if [ -z "$status_fault_mock" ]; then
        fail "E7: could not identify open-at-stop /status mock name from mocks.yaml"
    elif grep -qF "${status_fault_mock}: open when the recording stopped" e7-replay.log; then
        fail "E7: open-at-stop /status mock ($status_fault_mock) was served instead of the answered /status mock"
    fi
    if [ -z "$watch_fault_mock" ]; then
        fail "E7: could not identify open-at-stop watch=true mock name from mocks.yaml"
    elif ! grep -qF "${watch_fault_mock}: ${OPEN_AT_STOP_SUMMARY}" e7-replay.log; then
        fail "E7: watch=true open-at-stop mock ($watch_fault_mock) was not served during replay"
    fi
    echo "E7: PASS (answered /status mocks won every poll; open-at-stop twin never held /status)"
fi
check_no_race "E7"

# ---------------------------------------------------------------------------
# E9: HTTP/2 (h2c + TLS) watch held after its head + negatives (version-gated
#     by E8_FIXED_IN=3.7.42).
# ---------------------------------------------------------------------------
# shellcheck source=./http2-after-head.sh
source "$SRC/http2-after-head.sh" || exit 1
run_http2_after_head_legs

cd "$WORK" || true
if [ "$FAIL" -ne 0 ]; then
    echo "$FAIL check(s) failed"
    exit 1
fi
if [ "$E8_REC_FIXED" -eq 1 ] && [ "$E8_REP_FIXED" -eq 1 ]; then
    echo "all E1-E9 checks passed"
else
    echo "all E1-E9 checks passed (E8/E9 asserted known behaviour for release before $E8_FIXED_IN)"
fi
