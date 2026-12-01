#!/usr/bin/env bash
# E2E: an upstream's fault is recorded as itself and replayed as itself.
#
# faults/main.go's upstream answers /reset with a reset, /eof with a close,
# /hang with nothing until the client closes, /truncate with 10 of the 20
# body bytes its Content-Length names, /reason with "402 Pay Up Now", and /ok
# whole. The application calls it on a new connection each time, with a 2s
# client timeout, and answers what its own error handling saw, as JSON (which
# keploy test compares whole in every mode).
#
#   1. Without keploy: the fixture gives each fault (else this proves nothing).
#   2. keploy record: the application sees what it saw without keploy (not a
#      made-up 502/504), keploy writes the four faults as kind HttpFault and
#      says once that it records faults as themselves.
#   3. keploy test with the upstream gone: every test passes (the application
#      saw the same fault again, from the mock), and the summary names each
#      fault it served, as recorded.
#   4. With OLD_BIN (a released keploy that knows no faults): it skips each
#      HttpFault mock, naming the kind, and the four fault tests fail; none is
#      served the recorded head as a whole answer.
#   5. keploy record stopped while the application holds a call open (a long
#      poll the upstream never answers, its client's timeout far off): keploy
#      records the /ok call and records the held call as one HttpFault mock
#      with fault {kind: timeout, open_at_stop: true} (no app_ended_first, no
#      after_head, no body_bytes, no response) and says its fault note once;
#      keploy test with the upstream gone then passes /call/ok while holding
#      /held open (never answering 502) and names the open-at-stop fault.
#   6-8. keploy mock record, the same held call, ended three ways: stopped by
#      SIGINT, stopped by --record-timer, and the command exiting on its own
#      (its /exit) with the call still open. Each records /ok and one
#      open_at_stop timeout HttpFault mock (no app_ended_first, no after_head,
#      no body_bytes, no response) and says the fault note once. A stop's leg
#      also fails if keploy could not tell the agent the stop had begun.
#   9-10. As 6 and 7, with a graceful application: the stop signal cancels
#      its held call, so its client closes the connection while the process
#      still runs, then it exits. Only keploy's notice that the stop began
#      tells the agent that close is the stop's rather than the application
#      giving up: recorded with open_at_stop: true (and no app_ended_first).
#   11-13. keploy mock record of a command whose client gives up on calls the
#      upstream never answers while the command runs on: curl --max-time 1
#      (curl closes the connection, then exits at once), a Go client that
#      exits right after its own timeout, and curl killed by `timeout 1` (as
#      a test runner kills a timed-out test's worker). Each call is the
#      application giving up, not the run's end: each is recorded as a
#      timeout fault, the note is said once, and the /ok call is recorded.
#   14-16. As 11-13, with clients whose end the kernel's release record must
#      not read as their own exit: one that shuts its end down (SHUT_WR) and
#      exits at once on its own (the end keploy reads is the shutdown's, made
#      while it ran), and two that handle the SIGTERM `timeout` or the script
#      sends them and exit with status 143 from their handler: a Go client,
#      and a JVM (its default). Each of the 8 calls is a timeout fault, every
#      run.
#
# Env: RECORD_BIN, REPLAY_BIN (default RECORD_BIN), OLD_BIN (optional). Ports:
# 18090 (app), 18091 (upstream). Runs as a user with passwordless sudo, with
# a JDK (javac and java) on PATH for leg 16.

# keploy runs under sudo, which hands it only the variables its command line
# names (sudo-rs, Ubuntu 26.04's sudo, ignores -E): SUDO_ENV names the
# switches a workflow sets for keploy, each only while it is set.
# shellcheck source=../../sudo_env.sh
source "$(dirname "${BASH_SOURCE[0]}")/../../sudo_env.sh" || exit 1

set -uo pipefail

source "${GITHUB_WORKSPACE:-.}/.github/workflows/test_workflow_scripts/test-iid.sh" 2>/dev/null || true

RECORD_BIN="${RECORD_BIN:?RECORD_BIN must name the keploy binary under test}"
REPLAY_BIN="${REPLAY_BIN:-$RECORD_BIN}"
OLD_BIN="${OLD_BIN:-}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP=127.0.0.1:18090
UP=127.0.0.1:18091
SHAPES="ok reset eof hang truncate reason"
FAULTS="reset eof hang truncate"
WORK="$(mktemp -d)"
FAIL=0
fail() {
    echo "::error::$*"
    FAIL=$((FAIL + 1))
}

listening() { (exec 3<>"/dev/tcp/${1%:*}/${1##*:}") 2>/dev/null; }
wait_listen() {
    local _i
    for _i in $(seq 1 600); do
        listening "$1" && return 0
        kill -0 "$2" 2>/dev/null || return 1
        sleep 0.1
    done
    return 1
}
# stop_pid PID: SIGINT to the keploy that sudo PID runs, then wait for both.
stop_pid() {
    local child
    child="$(pgrep -P "$1" 2>/dev/null | head -n1)"
    [ -n "$child" ] && sudo kill -INT "$child" 2>/dev/null
    wait "$1" 2>/dev/null
}
UP_PID=""
APP_PID=""
REC_PID=""
cleanup() {
    [ -n "$REC_PID" ] && stop_pid "$REC_PID"
    [ -n "$APP_PID" ] && kill "$APP_PID" 2>/dev/null
    [ -n "$UP_PID" ] && kill "$UP_PID" 2>/dev/null
    cp "$WORK"/*.log "$HERE/" 2>/dev/null
    sudo rm -rf "$WORK"
}
trap cleanup EXIT

(cd "$HERE/faults" && CGO_ENABLED=0 go build -o "$WORK/faults" .) || { echo "::error::building the app failed"; exit 1; }
cd "$WORK" || exit 1
for a in "$APP" "$UP"; do
    listening "$a" && { echo "::error::$a is already in use"; exit 1; }
done
# call_all OUT: each shape's answer, one line each.
call_all() {
    local s
    for s in $SHAPES; do
        curl -s --max-time 30 "http://$APP/call/$s" || echo "{\"shape\":\"$s\",\"curl\":\"failed\"}"
    done > "$1"
}

echo "== 1. without keploy =="
./faults -upstream "$UP" > upstream.log 2>&1 &
UP_PID=$!
wait_listen "$UP" "$UP_PID" || { echo "::error::the upstream did not start"; exit 1; }
./faults -app "$APP" "$UP" > app.log 2>&1 &
APP_PID=$!
wait_listen "$APP" "$APP_PID" || { echo "::error::the app did not start"; exit 1; }
call_all baseline.txt
kill "$APP_PID"; wait "$APP_PID" 2>/dev/null; APP_PID=""
cat baseline.txt
for want in '{"shape":"ok","status":"200 OK","body":"ok","bytes":2,"length":2,"read":"whole"}' \
    '{"shape":"reset","saw":"reset"}' '{"shape":"eof","saw":"eof"}' '{"shape":"hang","saw":"timeout"}' \
    '{"shape":"truncate","status":"200 OK","body":"0123456789","bytes":10,"length":20,"read":"eof"}' \
    '{"shape":"reason","status":"402 Pay Up Now","body":"pay!","bytes":4,"length":4,"read":"whole"}'; do
    grep -qxF "$want" baseline.txt || fail "1: the fixture did not give '$want' without keploy"
done
[ "$FAIL" -eq 0 ] || exit 1

echo "== 2. keploy record =="
# The logs are the runner user's: sudo runs keploy, not the redirect.
# shellcheck disable=SC2024
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" record -c "./faults -app $APP $UP" \
    --generateGithubActions=false --disable-tele > record.log 2>&1 < /dev/null &
REC_PID=$!
wait_listen "$APP" "$REC_PID" || { echo "::error::the app did not start under keploy record"; tail -30 record.log; exit 1; }
call_all recorded.txt
n=0
for _ in $(seq 1 300); do
    n=$(find keploy/test-set-0/tests -maxdepth 1 -name '*.yaml' -size +0c 2>/dev/null | wc -l)
    [ "$n" -ge 6 ] && break
    sleep 0.1
done
stop_pid "$REC_PID"; REC_PID=""
sudo chown -R "$(id -u):$(id -g)" . 2>/dev/null
[ "$n" -eq 6 ] || fail "2: keploy record wrote $n test cases, want 6"
if ! diff -u baseline.txt recorded.txt; then
    fail "2: under keploy record the application saw other answers than without keploy (diff above)"
fi
got=$(grep -c '^kind: HttpFault$' keploy/test-set-0/mocks.yaml 2>/dev/null)
[ "$got" = 4 ] || fail "2: mocks.yaml holds ${got:-0} mocks of kind HttpFault, want 4 (reset, eof, hang, truncate)"
grep -q 'Pay Up Now' keploy/test-set-0/mocks.yaml || fail "2: mocks.yaml does not hold the reason phrase 'Pay Up Now'"
got=$(grep -c 'keploy now records a call that ended in a fault with the fault itself' record.log)
[ "$got" = 1 ] || fail "2: keploy record said its fault note $got times, want once"
if grep -q 'Keploy-Recorded-Upstream-Error' keploy/test-set-0/mocks.yaml; then
    fail "2: keploy record wrote a made-up upstream-error answer"
fi

kill "$UP_PID" 2>/dev/null; wait "$UP_PID" 2>/dev/null; UP_PID=""

# show LOG: what keploy said of its mocks and tests, for a failed step.
show() {
    grep -nE "cannot read mock kind|served a mock's fault|Testrun (passed|failed)|mock miss|no matching mock|ERROR" "$1" | head -40
    tail -n 20 "$1"
}

# replay BIN LOG: keploy test of the recording, the upstream gone; prints
# "SHAPE STATUS" per test from the run's report.
replay() {
    local runs report
    runs=$(find keploy/reports -maxdepth 1 -name 'test-run-*' 2>/dev/null | wc -l)
    # shellcheck disable=SC2024
    sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$1" test -c "./faults -app $APP $UP" --delay 3 \
        --generateGithubActions=false --disable-tele > "$2" 2>&1 < /dev/null
    sudo chown -R "$(id -u):$(id -g)" . 2>/dev/null
    # The run's own report: a run that wrote none must not be read as the
    # one before it.
    [ "$(find keploy/reports -maxdepth 1 -name 'test-run-*' 2>/dev/null | wc -l)" -gt "$runs" ] || { echo "NOREPORT"; return; }
    report="$(ls -1d keploy/reports/test-run-* | sort -V | tail -n1)/test-set-0-report.yaml"
    [ -f "$report" ] || { echo "NOREPORT"; return; }
    python3 - "$report" <<'PY'
import re, sys
# Each entry of the report's top-level tests: list, at whatever indent keploy
# writes it: its own status: key and the /call/SHAPE its request named.
lines = open(sys.argv[1]).read().split("\n")
start = next(i for i, l in enumerate(lines) if l == "tests:") + 1
entries, ind = [], None
for l in lines[start:]:
    if l and not l.startswith((" ", "-")):
        break
    m = re.match(r"^(\s*)- ", l)
    if m and (ind is None or len(m.group(1)) == ind):
        ind = len(m.group(1))
        entries.append([])
        l = " " * (ind + 2) + l[ind + 2:]
    if entries:
        entries[-1].append(l)
for e in entries:
    key = " " * (ind + 2)
    status = next((l.split(":", 1)[1].strip() for l in e if l.startswith(key + "status:")), "?")
    url = next((m.group(1) for l in e for m in [re.search(r"url: \S*/call/(\w+)", l)] if m), "?")
    print(url, status)
PY
}

echo "== 3. keploy test, the upstream gone =="
before=$FAIL
replay "$REPLAY_BIN" test.log > statuses.txt
cat statuses.txt
for s in $SHAPES; do
    grep -qx "$s PASSED" statuses.txt || fail "3: test of /call/$s did not pass under keploy test (the application saw another answer than at record)"
done
for want in 'upstream reset after 0 bytes, as recorded' 'upstream closed with no answer, as recorded' \
    'no answer until the application closed, as recorded' 'upstream sent the head and 10 body bytes, then closed, as recorded'; do
    grep -q "served a mock's fault.*$want" test.log || fail "3: keploy test's summary does not name '$want'"
done
[ "$FAIL" -eq "$before" ] || show test.log

if [ -n "$OLD_BIN" ]; then
    echo "== 4. a keploy that knows no faults ($("$OLD_BIN" --version 2>/dev/null | tail -n1)) =="
    before=$FAIL
    replay "$OLD_BIN" old.log > old_statuses.txt
    cat old_statuses.txt
    got=$(grep -c 'cannot read mock kind' old.log)
    [ "$got" -ge 4 ] || fail "4: the old keploy said it cannot read a mock's kind $got times, want one per HttpFault mock (4)"
    for s in $FAULTS; do
        grep -qx "$s FAILED" old_statuses.txt || fail "4: the old keploy's test of /call/$s did not fail: a fault mock was served as a whole answer"
    done
    grep -qx "ok PASSED" old_statuses.txt || fail "4: the old keploy's test of /call/ok did not pass, so its misses prove nothing"
    [ "$FAIL" -eq "$before" ] || show old.log
fi

# check_open_at_stop_mock LEG MOCKS LOG: asserts MOCKS holds exactly one
# HttpFault mock for /held with fault {kind: timeout, open_at_stop: true} and
# no app_ended_first, after_head, body_bytes, or recorded response, and LOG
# logged the fault note once with the open-at-stop description.
check_open_at_stop_mock() {
    local leg="$1" mocks="$2" log="$3" err got
    err="$(python3 - "$mocks" <<'PY'
import re, sys

path = sys.argv[1]
try:
    text = open(path).read()
except OSError as exc:
    print(f"cannot read {path}: {exc}")
    sys.exit(1)

docs = [d for d in re.split(r"(?m)^---\s*$", text) if d.strip()]
fault_docs = [d for d in docs if re.search(r"(?m)^kind:\s*HttpFault\s*$", d)]
if len(fault_docs) != 1:
    print(f"wrote {len(fault_docs)} HttpFault mocks, want exactly 1")
    sys.exit(1)

doc = fault_docs[0]

def extract_section(doc_text, parent_key):
    lines = doc_text.splitlines()
    out = {}
    in_sec = False
    sec_ind = None
    for line in lines:
        if not in_sec:
            m = re.match(rf"^(\s*){re.escape(parent_key)}:\s*$", line)
            if m:
                in_sec = True
                sec_ind = len(m.group(1))
            continue
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        ind = len(line) - len(line.lstrip(" "))
        if ind <= sec_ind:
            break
        m = re.match(r"^\s*([A-Za-z0-9_]+):\s*(.*)$", line)
        if m and ind == sec_ind + 4 or (m and m.group(1) not in out):
            # Capture direct children (at minimum indent inside this block).
            out.setdefault("_min_ind", ind)
            if ind == out["_min_ind"]:
                out[m.group(1)] = m.group(2).strip().strip("'\"")
    out.pop("_min_ind", None)
    return out

req = extract_section(doc, "req")
resp = extract_section(doc, "resp")
fault = extract_section(doc, "fault")

problems = []
if "/held" not in req.get("url", ""):
    problems.append(f"req.url={req.get('url', '')!r}, want /held")
if fault.get("kind") != "timeout":
    problems.append(f"fault.kind={fault.get('kind')!r}, want 'timeout'")
if fault.get("open_at_stop") != "true":
    problems.append(f"fault.open_at_stop={fault.get('open_at_stop')!r}, want 'true'")
if fault.get("app_ended_first") in ("true", "True"):
    problems.append("fault.app_ended_first is true, want absent/false")
if fault.get("after_head") in ("true", "True"):
    problems.append("fault.after_head is true, want absent/false")
if "body_bytes" in fault and fault["body_bytes"] not in ("", "0"):
    problems.append(f"fault.body_bytes={fault['body_bytes']!r}, want absent")
if "body_bytes" in fault:
    problems.append(f"unexpected fault.body_bytes={fault['body_bytes']!r} on no-head open_at_stop mock")
if resp.get("status_code") not in (None, "", "0"):
    problems.append(f"resp.status_code={resp.get('status_code')!r}, want absent/0")
if resp.get("body") not in (None, ""):
    problems.append(f"resp.body={resp.get('body')!r}, want absent/empty")

if problems:
    print("; ".join(problems))
    sys.exit(1)
PY
    )" || fail "$leg: open_at_stop HttpFault mock shape mismatch: $err"

    got=$(grep -c 'keploy now records a call that ended in a fault' "$log" 2>/dev/null)
    [ "${got:-0}" = 1 ] || fail "$leg: keploy said its fault note ${got:-0} times for an open-at-stop call, want once"
    grep -q 'open when the recording stopped: no answer, held until the application closed' "$log" 2>/dev/null || \
        fail "$leg: log does not name the open-at-stop fault description"
}

echo "== 5. keploy record stopped with a call in flight =="
before=$FAIL
mkdir -p "$WORK/stop" && cd "$WORK/stop" || exit 1
"$WORK/faults" -upstream "$UP" > held_upstream.log 2>&1 &
UP_PID=$!
wait_listen "$UP" "$UP_PID" || { echo "::error::the upstream did not start"; exit 1; }
# shellcheck disable=SC2024
sudo env PATH="$PATH" "${SUDO_ENV[@]}" HELD_CALL=1 "$RECORD_BIN" record -c "$WORK/faults -app $APP $UP" \
    --generateGithubActions=false --disable-tele > held_record.log 2>&1 < /dev/null &
REC_PID=$!
wait_listen "$APP" "$REC_PID" || { echo "::error::the app did not start under keploy record"; tail -30 held_record.log; exit 1; }
curl -s --max-time 30 "http://$APP/call/ok" > /dev/null
n=0
for _ in $(seq 1 300); do
    n=$(find keploy/test-set-0/tests -maxdepth 1 -name '*.yaml' -size +0c 2>/dev/null | wc -l)
    [ "$n" -ge 1 ] && break
    sleep 0.1
done
held=0
for _ in $(seq 1 300); do
    grep -q 'upstream: holding /held' held_upstream.log && held=1 && break
    sleep 0.1
done
[ "$held" = 1 ] || fail "5: the application's held call did not reach the upstream"
# The stop, while the call is held: the upstream answers it never.
stop_pid "$REC_PID"; REC_PID=""
kill "$UP_PID" 2>/dev/null; wait "$UP_PID" 2>/dev/null; UP_PID=""
sudo chown -R "$(id -u):$(id -g)" . 2>/dev/null
if grep -q 'held call: timeout' held_record.log; then
    fail "5: the application's own client gave up on the held call, so this proves nothing"
fi
[ "$n" -eq 1 ] || fail "5: keploy record wrote $n test cases, want 1 (/call/ok)"
grep -q '/ok' keploy/test-set-0/mocks.yaml 2>/dev/null || fail "5: keploy record did not record the /ok call, so this proves nothing"
check_open_at_stop_mock 5 keploy/test-set-0/mocks.yaml held_record.log
# Replay with the upstream gone: /call/ok must pass and /held must be held open
# via the open_at_stop fault mock rather than answered with 502.
runs=$(find keploy/reports -maxdepth 1 -name 'test-run-*' 2>/dev/null | wc -l)
# shellcheck disable=SC2024
sudo env PATH="$PATH" "${SUDO_ENV[@]}" HELD_CALL=1 "$REPLAY_BIN" test -c "$WORK/faults -app $APP $UP" --delay 3 \
    --generateGithubActions=false --disable-tele > held_test.log 2>&1 < /dev/null
sudo chown -R "$(id -u):$(id -g)" . 2>/dev/null
if [ "$(find keploy/reports -maxdepth 1 -name 'test-run-*' 2>/dev/null | wc -l)" -le "$runs" ]; then
    fail "5: keploy test wrote no report when replaying open-at-stop recording"
else
    held_report="$(ls -1d keploy/reports/test-run-* | sort -V | tail -n1)/test-set-0-report.yaml"
    if ! grep -q 'status: PASSED' "$held_report" 2>/dev/null; then
        fail "5: keploy test of /call/ok did not pass alongside held open_at_stop call"
    fi
fi
grep -q "served a mock's fault.*open when the recording stopped: no answer, held until the application closed, as recorded" held_test.log || \
    fail "5: keploy test did not report serving the open_at_stop fault for /held"
if grep -q 'held call:' held_test.log; then
    fail "5: the application's held call ended during replay ($(grep -m1 'held call:' held_test.log)): replay must hold /held open until the application closes"
fi
[ "$FAIL" -eq "$before" ] || { grep -n -A 8 'fault:' keploy/test-set-0/mocks.yaml | head -30; tail -40 held_record.log; tail -40 held_test.log; }
cp held_upstream.log held_record.log held_test.log "$WORK/" 2>/dev/null
cd "$WORK" || exit 1

# mock_record_held LEG HOW [graceful]: keploy mock record of the application
# with a call held open, ended HOW (sigint, timer or exit), and verifies the
# held no-head call is recorded as a single HttpFault (kind timeout,
# open_at_stop true). graceful: the application closes the held call itself on
# the stop signal while it still runs, then exits (GRACEFUL=1), so keploy's
# notice that the stop began classifies that close as open_at_stop rather than
# an application-initiated timeout (app_ended_first).
mock_record_held() {
    local leg="$1" how="$2" graceful="${3:-}" extra=() held=0 mocks dir="mock-$2"
    [ -n "$graceful" ] && dir="mock-$how-graceful"
    echo "== $leg. keploy mock record ended by $how with a call in flight${graceful:+ (a graceful application)} =="
    local before=$FAIL
    mkdir -p "$WORK/$dir" && cd "$WORK/$dir" || exit 1
    "$WORK/faults" -upstream "$UP" > upstream.log 2>&1 &
    UP_PID=$!
    wait_listen "$UP" "$UP_PID" || { echo "::error::the upstream did not start"; exit 1; }
    [ "$how" = timer ] && extra=(--record-timer 30s)
    # shellcheck disable=SC2024
    sudo env PATH="$PATH" "${SUDO_ENV[@]}" HELD_CALL=1 GRACEFUL="${graceful:+1}" "$RECORD_BIN" mock record -c "$WORK/faults -app $APP $UP" --name held \
        --disable-tele "${extra[@]}" > record.log 2>&1 < /dev/null &
    REC_PID=$!
    wait_listen "$APP" "$REC_PID" || { echo "::error::the app did not start under keploy mock record"; tail -30 record.log; exit 1; }
    curl -s --max-time 30 "http://$APP/call/ok" > /dev/null
    for _ in $(seq 1 300); do
        grep -q 'upstream: holding /held' upstream.log && held=1 && break
        sleep 0.1
    done
    [ "$held" = 1 ] || fail "$leg: the application's held call did not reach the upstream"
    case "$how" in
    sigint) stop_pid "$REC_PID" ;;
    timer) wait "$REC_PID" 2>/dev/null ;;
    exit)
        curl -s --max-time 30 "http://$APP/exit" > /dev/null
        wait "$REC_PID" 2>/dev/null
        ;;
    esac
    REC_PID=""
    kill "$UP_PID" 2>/dev/null; wait "$UP_PID" 2>/dev/null; UP_PID=""
    sudo chown -R "$(id -u):$(id -g)" . 2>/dev/null
    if grep -q 'held call: timeout' record.log; then
        fail "$leg: the application's own client gave up on the held call, so this proves nothing"
    fi
    if [ "$how" = exit ] && ! grep -q 'app: exiting on its own' record.log; then
        fail "$leg: the application did not exit on its own"
    fi
    if [ -n "$graceful" ] && ! grep -q 'app: closed its held call on the stop signal' record.log; then
        fail "$leg: the application did not close its held call itself on the stop signal, so this proves nothing"
    fi
    # A stop keploy could not tell the agent of leaves the decision to the
    # application dying with its call: this leg must not pass that way.
    if [ "$how" != exit ] && grep -q 'keploy could not tell the agent the recording is stopping' record.log; then
        fail "$leg: keploy mock record could not tell the agent its stop had begun"
    fi
    mocks=keploy/held/mocks.yaml
    grep -q '/ok' "$mocks" 2>/dev/null || fail "$leg: keploy mock record did not record the /ok call, so this proves nothing"
    check_open_at_stop_mock "$leg" "$mocks" record.log
    [ "$FAIL" -eq "$before" ] || { grep -n -A 8 'fault:' "$mocks" | head -30; tail -40 record.log; }
    cp upstream.log "$WORK/$dir-upstream.log" 2>/dev/null
    cp record.log "$WORK/$dir-record.log" 2>/dev/null
    cd "$WORK" || exit 1
}
mock_record_held 6 sigint
mock_record_held 7 timer
mock_record_held 8 exit
mock_record_held 9 sigint graceful
mock_record_held 10 timer graceful

# mock_record_gave_up LEG HOW: keploy mock record of a command (a script)
# whose client gives up, HOW, on GAVE_UP calls to /hang, which the upstream
# never answers, then calls /ok and exits 0 on its own. The kernel says each
# connection was closed while its process ran, or by a signal, or holds no
# record of it (a shut-down end): each call is recorded as a timeout fault,
# however soon the client exits after.
GAVE_UP=8
# mock_kind MOCKS TAG: the kind of the mock whose request names TAG, with
# "/timeout" when its fault is a timeout (and "/open_at_stop" if open_at_stop
# is set, so gave-up legs fail if misclassified as open_at_stop), or "-" when
# no mock names TAG.
mock_kind() {
    [ -f "$1" ] || { printf '%s\n' -; return; }
    awk -v tag="$2" 'BEGIN { RS = "\n---\n"; out = "-" }
        index($0, tag) {
            out = "?"
            if (match($0, /(^|\n)kind: [A-Za-z]+/)) { out = substr($0, RSTART, RLENGTH); sub(/^\n?kind: /, "", out) }
            if ($0 ~ /\n +kind: timeout(\n|$)/) out = out "/timeout"
            if ($0 ~ /\n +open_at_stop: true(\n|$)/) out = out "/open_at_stop"
            exit
        }
        END { print out }' "$1"
}
mock_record_gave_up() {
    local leg="$1" how="$2" dir="gaveup-$2" call want i got before=$FAIL
    echo "== $leg. keploy mock record of a client that gives up ($how) =="
    mkdir -p "$WORK/$dir" && cd "$WORK/$dir" || exit 1
    case "$how" in
    maxtime) call="curl -s -o /dev/null --max-time 1" want="call ${how}[0-9] rc=28" ;;
    go) call="$WORK/faults -get" want="get: timeout" ;;
    killed) call="timeout -s TERM 1 curl -s -o /dev/null" want="call ${how}[0-9] rc=124" ;;
    halfclose) call="$WORK/faults -halfclose" want="halfclose: shut" ;;
    trap) call="timeout -s TERM 1 $WORK/faults -trap" want="trap: exiting on SIGTERM" ;;
    jvm) call="$WORK/jvm-held.sh" want="jvm: stopping" ;;
    esac
    {
        echo '#!/bin/sh'
        for i in $(seq 1 "$GAVE_UP"); do
            echo "$call 'http://$UP/hang?c=$how$i'; echo \"call $how$i rc=\$?\""
        done
        echo "curl -s -o /dev/null 'http://$UP/ok?c=${how}ok'; echo \"call ${how}ok rc=\$?\""
        echo 'exit 0'
    } > cmd.sh
    chmod +x cmd.sh
    "$WORK/faults" -upstream "$UP" > upstream.log 2>&1 &
    UP_PID=$!
    wait_listen "$UP" "$UP_PID" || { echo "::error::the upstream did not start"; exit 1; }
    # shellcheck disable=SC2024
    sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" mock record -c "$WORK/$dir/cmd.sh" --name gaveup --disable-tele \
        > record.log 2>&1 < /dev/null &
    REC_PID=$!
    wait "$REC_PID" 2>/dev/null
    REC_PID=""
    kill "$UP_PID" 2>/dev/null; wait "$UP_PID" 2>/dev/null; UP_PID=""
    sudo chown -R "$(id -u):$(id -g)" . 2>/dev/null
    got=$(grep -c "$want" record.log)
    [ "$got" = "$GAVE_UP" ] || fail "$leg: the client gave up ($want) on $got of its $GAVE_UP calls, so this proves nothing"
    grep -q "call ${how}ok rc=0" record.log || fail "$leg: the command's /ok call failed"
    grep -q "c=${how}ok" keploy/gaveup/mocks.yaml 2>/dev/null || fail "$leg: keploy mock record did not record the /ok call"
    for i in $(seq 1 "$GAVE_UP"); do
        got=$(mock_kind keploy/gaveup/mocks.yaml "c=$how$i")
        [ "$got" = HttpFault/timeout ] || fail "$leg: the call $how$i was recorded as '$got', want a timeout fault (HttpFault/timeout)"
    done
    got=$(grep -c 'keploy now records a call that ended in a fault with the fault itself' record.log)
    [ "$got" = 1 ] || fail "$leg: keploy mock record said its fault note $got times, want once"
    [ "$FAIL" -eq "$before" ] || { grep -n 'fault' keploy/gaveup/mocks.yaml | head -20; tail -40 record.log; }
    cp record.log "$WORK/$dir-record.log" 2>/dev/null
    cd "$WORK" || exit 1
}
mock_record_gave_up 11 maxtime
mock_record_gave_up 12 go
mock_record_gave_up 13 killed
mock_record_gave_up 14 halfclose
mock_record_gave_up 15 trap

# The JVM client of leg 16: jvm-held.sh URL runs HeldCall, waits until it
# has sent its request, then sends it SIGTERM, as a test runner stops a JVM
# worker; the JVM's own handler exits it with status 143.
mkdir -p "$WORK/jcls"
if javac -d "$WORK/jcls" "$HERE/faults/HeldCall.java"; then
    cat > "$WORK/jvm-held.sh" <<JVM
#!/bin/sh
out=\$(mktemp)
java -cp '$WORK/jcls' HeldCall "\$1" > "\$out" 2>&1 &
p=\$!
i=0
until grep -q '^sent\$' "\$out"; do
    kill -0 "\$p" 2>/dev/null || break
    i=\$((i + 1))
    [ "\$i" -le 1200 ] || break
    sleep 0.1
done
kill -TERM "\$p"
wait "\$p"
echo "jvm: rc=\$?"
cat "\$out"
rm -f "\$out"
JVM
    chmod +x "$WORK/jvm-held.sh"
    mock_record_gave_up 16 jvm
else
    fail "16: no JDK to build the JVM client (javac)"
fi

if [ "$FAIL" -ne 0 ]; then
    echo "::error::$FAIL check(s) failed"
    exit 1
fi
echo "all checks passed"
