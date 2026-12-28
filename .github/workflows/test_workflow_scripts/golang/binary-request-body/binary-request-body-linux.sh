#!/usr/bin/env bash
# E2E: a request body that is not text is replayed as the bytes its client
# sent (keploy/enterprise-ui#2331).
#
# The app (app/main.go) unzips what it is sent and answers the size and
# sha256 of what it read, so a test passes only when keploy test sends the
# recorded bytes. Three requests are recorded:
#   - PUT /packs/small: a small gzip file sent as application/gzip with no
#     Content-Encoding, as the enterprise CLI uploads an e2e pack. Its bytes
#     are not UTF-8 and hold NULs.
#   - PUT /packs/large: the same over 1 MB, which keploy keeps beside the test
#     case (assets/<test>/body.txt); the asset must be the file's bytes.
#   - POST /traces: binary bytes under Content-Encoding: gzip, as an OTLP
#     exporter sends a protobuf.
# Each leg records them, checks the recording, and replays it with the app
# alone: every test must pass, and neither keploy run may log an ERROR.
#   1. The default YAML store.
#   2. storageFormat: json, when RECORD_BIN is this checkout's build. Plain
#      JSON cannot hold such a body as text: keploy refused to store the two
#      smaller requests' test cases ("not UTF-8"), and on the agent's JSON
#      stream to the k8s-proxy their bytes turned into U+FFFD, which made the
#      app answer 400 "pack body is not valid gzip" at replay. A body kept as
#      its bytes (body_raw) is stored and replayed exactly. A released keploy
#      from before that fix fails this leg, so it is skipped for one.
# Run with RECORD_BIN and REPLAY_BIN of either build; a recording of an older
# keploy (its body as YAML !!binary) still replays with this build, and this
# build's body_raw with a release that reads it.
#
# The script stops only the processes it started. Port: 8096 (app). Env:
# RECORD_BIN, REPLAY_BIN.
set -uo pipefail

source "${GITHUB_WORKSPACE:-.}/.github/workflows/test_workflow_scripts/test-iid.sh" 2>/dev/null || true
# shellcheck source=../../sudo_env.sh
source "$(dirname "${BASH_SOURCE[0]}")/../../sudo_env.sh" || exit 1

RECORD_BIN="${RECORD_BIN:-keploy}"
REPLAY_BIN="${REPLAY_BIN:-$RECORD_BIN}"
SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP=8096
FAIL=0
fail() {
    echo "::error::$*"
    FAIL=$((FAIL + 1))
}

WORK="$(mktemp -d)"
echo "work dir: $WORK"
(cd "$SRC" && go build -o "$WORK/binary-app" ./app) || { echo "::error::build failed"; exit 1; }
cd "$WORK" || exit 1

listening() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
# pid_running PID: whether PID still runs, by its state in /proc, which shows
# root's processes to this user too (kill -0 fails on a sudo that is alive).
pid_running() {
    local st
    case $1 in "" | *[!0-9]*) return 1 ;; esac
    { read -r st <"/proc/$1/stat"; } 2>/dev/null || return 1
    st=${st##*) }
    [ "${st%% *}" != Z ]
}
wait_listen() {
    until listening "$1"; do
        pid_running "$2" || return 1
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
newest_run() { ls -1d keploy/reports/test-run-* 2>/dev/null | sort -t- -k3 -n | tail -n1; }

# EXT is the store's file extension: yaml, or json under storageFormat: json.
EXT=yaml
test_files() { find keploy/test-set-0/tests -maxdepth 1 -name "*.$EXT" -size +0c 2>/dev/null | wc -l; }
# wait_tests N PID: until N test cases are written, PID ends, or 60 s pass.
wait_tests() {
    local deadline=$((SECONDS + 60))
    until [ "$(test_files)" -ge "$1" ]; do
        pid_running "$2" || return 1
        [ "$SECONDS" -lt "$deadline" ] || return 1
        sleep 0.2
    done
}
report() { echo "$(newest_run)/test-set-0-report.$EXT"; }
set_status() {
    local r
    r="$(report)"
    [ -f "$r" ] || return 0
    if [ "$EXT" = json ]; then
        python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("status",""))' "$r"
    else
        grep -m1 '^status:' "$r" | awk '{print $2}'
    fi
}
# bad_lines LOG: an ERROR keploy logged, or a data race.
bad_lines() {
    awk '(/ERROR/ && !/failed to read from connection.*use of closed network connection/) || /WARNING: DATA RACE/ { print; found = 1 } END { exit !found }' "$1"
}

if listening "$APP"; then
    echo "::error::port $APP is in use"
    exit 1
fi

# The payloads, the same bytes on every run.
python3 - <<'PY' || { echo "::error::could not write the payloads"; exit 1; }
import gzip, random
rnd = random.Random(2331)
open("pack-small.gz", "wb").write(gzip.compress(b'{"pack":"e2e","steps":[1,2,3]}' + bytes(range(256)), mtime=0))
open("pack-large.gz", "wb").write(gzip.compress(rnd.randbytes(1_600_000), mtime=0))
open("trace.gz", "wb").write(gzip.compress(b"\x0a\x00\x12\xff" + rnd.randbytes(4000), mtime=0))
PY
[ "$(stat -c %s pack-large.gz)" -gt 1048576 ] || { echo "::error::the large pack is not over 1 MB"; exit 1; }

# send <name>: the three requests; each must get the app's answer.
send() {
    local code
    code="$(curl -s -o small.out -w '%{http_code}' -X PUT -H 'Content-Type: application/gzip' --data-binary @pack-small.gz "http://127.0.0.1:$APP/packs/small")"
    [ "$code" = 201 ] || fail "$1: PUT /packs/small answered $code while recording: $(cat small.out)"
    code="$(curl -s -o large.out -w '%{http_code}' -X PUT -H 'Content-Type: application/gzip' --data-binary @pack-large.gz "http://127.0.0.1:$APP/packs/large")"
    [ "$code" = 201 ] || fail "$1: PUT /packs/large answered $code while recording: $(cat large.out)"
    code="$(curl -s -o trace.out -w '%{http_code}' -X POST -H 'Content-Type: application/x-protobuf' -H 'Content-Encoding: gzip' --data-binary @trace.gz "http://127.0.0.1:$APP/traces")"
    [ "$code" = 200 ] || fail "$1: POST /traces answered $code while recording: $(cat trace.out)"
}

REC_PID=""
cleanup() { [ -n "$REC_PID" ] && stop_pid "$REC_PID"; }
trap cleanup EXIT

# leg <name>: record the three requests and replay them, in the store of EXT.
leg() {
    local name="$1" asset large_case
    rm -rf keploy
    sudo env -u KEPLOY_PROVEN PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" record -c "env PORT=$APP ./binary-app" \
        --generateGithubActions=false --disable-tele >"$name-record.log" 2>&1 </dev/null &
    REC_PID=$!
    if ! wait_listen "$APP" "$REC_PID"; then
        fail "$name: the app did not start under keploy record"
        tail -30 "$name-record.log"
        REC_PID=""
        return
    fi
    send "$name"
    wait_tests 3 "$REC_PID" || fail "$name: keploy record wrote $(test_files) test cases, want 3"
    stop_pid "$REC_PID"
    REC_PID=""
    own
    if bad_lines "$name-record.log" >"$name-record.bad"; then
        fail "$name: keploy record logged an ERROR:"
        head -5 "$name-record.bad"
    fi

    # The large pack is kept beside its test case as the file's bytes, not
    # inline in it.
    asset="$(find keploy/test-set-0 -path '*/assets/*' -name body.txt 2>/dev/null | head -n1)"
    if [ -z "$asset" ]; then
        fail "$name: the large pack was not kept beside its test case"
    elif ! cmp -s "$asset" pack-large.gz; then
        fail "$name: the large pack's asset is not the file's bytes ($(stat -c %s "$asset") bytes, want $(stat -c %s pack-large.gz))"
    fi
    large_case="$(grep -l 'packs/large' keploy/test-set-0/tests/*."$EXT" 2>/dev/null | head -n1)"
    if [ -n "$large_case" ] && [ "$(stat -c %s "$large_case")" -gt 65536 ]; then
        fail "$name: the large pack's test case holds its body inline ($(stat -c %s "$large_case") bytes)"
    fi

    local before
    before="$(newest_run)"
    sudo env -u KEPLOY_PROVEN PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test -c "env PORT=$APP ./binary-app" \
        --delay 1 --health-path /healthz --generateGithubActions=false --disable-tele >"$name-test.log" 2>&1 </dev/null
    local rc=$?
    own
    if [ "$(newest_run)" = "$before" ] || [ ! -f "$(report)" ]; then
        fail "$name: keploy test wrote no report (exit $rc)"
        tail -30 "$name-test.log"
        return
    fi
    if [ "$rc" -ne 0 ] || [ "$(set_status)" != PASSED ]; then
        fail "$name: the replay must pass (exit $rc, status $(set_status))"
        grep -aE 'not valid gzip|status_code|FAILED' "$(report)" | head -10
    fi
    if bad_lines "$name-test.log" >"$name-test.bad"; then
        fail "$name: keploy test logged an ERROR:"
        head -5 "$name-test.bad"
    fi
}

EXT=yaml
rm -f keploy.yml
leg yaml

case "$RECORD_BIN" in
*/build/keploy | */build-no-race/keploy)
    EXT=json
    cat >keploy.yml <<'KEPLOY_CFG'
storageFormat: json
KEPLOY_CFG
    leg json
    ;;
*)
    echo "storageFormat: json leg skipped: RECORD_BIN ($RECORD_BIN) is not this checkout's build"
    ;;
esac

if [ "$FAIL" -eq 0 ]; then
    echo "binary-request-body e2e passed"
else
    echo "binary-request-body e2e FAILED ($FAIL)"
fi
exit "$FAIL"
