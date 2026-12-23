#!/usr/bin/env bash
# E2E: keploy.yml mock.real is the one way to keep a dependency real (live,
# never recorded and never mocked) in keploy record and keploy test; the
# deleted passthrough CLI flags (--pass-through-ports, --passThroughPorts)
# refuse at start with a clear message naming mock.real, and deprecated
# keploy.yml passthrough keys (bypassRules, record.passThroughPorts) log a
# clear migration notice and are ignored.
#
# The app (./app) answers GET /n with its dependency's body (port 9094) and
# the status of a metric it posts to its telemetry service (port 9095), plus
# optional plain TCP (port 9096), mTLS (port 9097, server CN mtls.internal),
# and hostless HTTP/1.0 (port 9098) calls.
#
#   1. mock.real with address entries (127.0.0.1:9094 and localhost:9094):
#      keploy record reaches the real dependency live, records nothing for it,
#      and DOES record the non-real telemetry call (/metrics). keploy test,
#      with the telemetry service down, passes: the two dependency calls reach
#      the real dependency live, and the telemetry calls are served from mocks.
#   2. mock.real with a plain TCP destination (127.0.0.1:9096), both when the
#      client speaks first (raw) and when the server greets first (rawgreet,
#      as SMTP and MySQL do): reached live in record and test, nothing
#      recorded for it, while DEP and TEL are recorded and replayed from mocks.
#   3. mock.real with an mTLS destination (127.0.0.1:9097, server cert CN
#      mtls.internal pinned by the client, client cert ptp-client required by
#      the server): reached live in record and test without TLS interception,
#      nothing recorded for it, while DEP and TEL are recorded and mocked.
#   4. Deleted CLI flags (--pass-through-ports and --passThroughPorts) on both
#      keploy record and keploy test: exit non-zero and print the clear
#      refusal message naming keploy.yml mock.real.
#   5. Deprecated keploy.yml keys (bypassRules and record.passThroughPorts):
#      log the clear migration notice ("deprecated passthrough settings in
#      keploy.yml are ignored: ...") and are ignored so both DEP and TEL are
#      recorded and replayed from mocks.
#   6. Invalid mock.real entry (wildcard): keploy record refuses it at start.
#   7. Control (no mock.real): both DEP and TEL are recorded as mocks; keploy
#      test passes with both services down; hostless HTTP/1.0 replay names the
#      dialled address (127.0.0.1:9098) under unmatched_calls.
#
# Readiness is each port listening, keploy's test files, and keploy's own
# probe of the app (--health-path) while replaying. The script stops only the
# processes it started. Ports: 8094 (app), 9094 (dependency), 9095
# (telemetry), 9096 (plain TCP), 9097 (mTLS), 9098 (HTTP/1.0, never recorded).
# Env: RECORD_BIN, REPLAY_BIN.

# keploy runs under sudo, which hands it only the variables its command line
# names (sudo-rs, Ubuntu 26.04's sudo, ignores -E): SUDO_ENV names the
# switches a workflow sets for keploy, each only while it is set.
# shellcheck source=../../sudo_env.sh
source "$(dirname "${BASH_SOURCE[0]}")/../../sudo_env.sh" || exit 1

set -uo pipefail
RECORD_BIN="${RECORD_BIN:-keploy}"
REPLAY_BIN="${REPLAY_BIN:-$RECORD_BIN}"
SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP=8094
DEP=9094
TEL=9095
RAW=9096
MTLS=9097
HOSTLESS=9098
FAIL=0
fail() {
    echo "::error::$*"
    FAIL=$((FAIL + 1))
}

WORK="$(mktemp -d)"
echo "work dir: $WORK"
(cd "$SRC" && go build -o "$WORK/ptp-app" ./app) || { echo "::error::build failed"; exit 1; }
cd "$WORK" || exit 1
APP_CMD="env DEP_URL=http://127.0.0.1:$DEP TEL_URL=http://127.0.0.1:$TEL ./ptp-app"
APP_CMD_BASE="$APP_CMD"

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
test_files() { find keploy/test-set-0/tests -maxdepth 1 -name '*.yaml' -size +0c 2>/dev/null | wc -l; }
wait_tests() {
    until [ "$(test_files)" -ge "$1" ]; do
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
REPORT() { echo "$(newest_run)/test-set-0-report.yaml"; }
set_status() { grep -m1 '^status:' "$(REPORT)" 2>/dev/null | awk '{print $2}'; }

for p in "$APP" "$DEP" "$TEL" "$RAW" "$MTLS"; do
    if listening "$p"; then echo "::error::port $p is in use"; exit 1; fi
done

# srv.py dep PORT: GET /n answers {"n":7} and is counted, GET /count says the
# count. srv.py tel PORT: POST /metrics answers 200.
cat >srv.py <<'PY'
import http.server, sys
role, port, hits = sys.argv[1], int(sys.argv[2]), 0
class H(http.server.BaseHTTPRequestHandler):
    def answer(self, body):
        self.send_response(200); self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
    def do_GET(self):
        global hits
        if self.path == "/count":
            return self.answer(str(hits).encode())
        hits += 1
        self.answer(b'{"n":7}')
    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        self.answer(b"")
    def log_message(self, *a): pass
http.server.HTTPServer(("127.0.0.1", port), H).serve_forever()
PY
# raw.py PORT [greet]: a plain TCP service, not HTTP: a line answers "pong:"
# and the line, and is counted; "count" says the count. With greet, each
# connection is greeted first ("220 raw ready").
cat >raw.py <<'PY'
import socketserver, sys
port, greet, hits = int(sys.argv[1]), len(sys.argv) > 2, 0
class H(socketserver.StreamRequestHandler):
    def handle(self):
        global hits
        if greet:
            self.wfile.write(b"220 raw ready\n")
        line = self.rfile.readline()
        if line.strip() == b"count":
            self.wfile.write(b"%d\n" % hits)
            return
        hits += 1
        self.wfile.write(b"pong:" + line)
socketserver.TCPServer.allow_reuse_address = True
socketserver.TCPServer(("127.0.0.1", port), H).serve_forever()
PY
DEP_PID=""
TEL_PID=""
RAW_PID=""
RAW_GREET=""
MTLS_PID=""
REC_PID=""
start_srv() { # start_srv ROLE PORT: sets SRV_PID
    python3 -u srv.py "$1" "$2" >"$1.out" 2>&1 &
    SRV_PID=$!
    wait_listen "$2" "$SRV_PID" || { echo "::error::the $1 service did not start"; cat "$1.out"; exit 1; }
}
stop_srv() { [ -n "$1" ] && kill "$1" 2>/dev/null && wait "$1" 2>/dev/null; }
cleanup() {
    [ -n "$REC_PID" ] && stop_pid "$REC_PID"
    stop_srv "$DEP_PID"
    stop_srv "$TEL_PID"
    stop_srv "$RAW_PID"
    stop_srv "$MTLS_PID"
}
trap cleanup EXIT
dep_hits() { curl -s "http://127.0.0.1:$DEP/count"; }
raw_hits() {
    local n
    exec 3<>"/dev/tcp/127.0.0.1/$RAW" || return 1
    # -t: a stalled service fails the leg instead of hanging it.
    [ -z "$RAW_GREET" ] || read -r -t 10 _ <&3
    printf 'count\n' >&3
    read -r -t 10 n <&3
    exec 3<&-
    echo "$n"
}

# record NAME [FLAG...]: keploy record of two GET /n, both services up, each
# answering WANT_N.
WANT_N='{"dep":{"n":7},"telemetry":"200"}'
record() {
    local name="$1"
    shift
    rm -rf keploy
    [ -n "$DEP_PID" ] || { start_srv dep "$DEP"; DEP_PID=$SRV_PID; }
    [ -n "$TEL_PID" ] || { start_srv tel "$TEL"; TEL_PID=$SRV_PID; }
    # shellcheck disable=SC2024 # the log is the runner's file, opened by this shell
    sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" record -c "$APP_CMD" "$@" \
        --generateGithubActions=false --disable-tele >"record-$name.log" 2>&1 </dev/null &
    REC_PID=$!
    if ! wait_listen "$APP" "$REC_PID"; then
        fail "$name: the app did not start under keploy record $*"
        grep -a -m5 -E 'ERROR|WARN|mock\.real' "record-$name.log"
        REC_PID=""
        return 1
    fi
    for _ in 1 2; do
        out="$(curl -s "http://127.0.0.1:$APP/n")"
        [ "$out" = "$WANT_N" ] || fail "$name: GET /n answered '$out' while recording, want '$WANT_N'"
    done
    wait_tests 2 "$REC_PID" || fail "$name: keploy record wrote $(test_files) test cases, want 2"
    stop_pid "$REC_PID"
    REC_PID=""
    own
}
# mocked TEXT: whether a recorded mock holds TEXT: the dependency's answer
# ('"n":7') or the telemetry call's path ('/metrics').
mocked() { grep -qsF "$1" keploy/test-set-0/mocks.yaml; }
show_mocks() { grep -asE '^kind:|url:' keploy/test-set-0/mocks.yaml | head -20; }

# replay NAME [FLAG...]: keploy test of the recording; RC is its exit code.
replay() {
    local name="$1" before
    shift
    before="$(newest_run)"
    # shellcheck disable=SC2024 # the log is the runner's file, opened by this shell
    sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test -c "$APP_CMD" "$@" \
        --delay 1 --health-path /healthz --generateGithubActions=false --disable-tele >"test-$name.log" 2>&1 </dev/null
    RC=$?
    own
    if [ "$(newest_run)" = "$before" ] || [ ! -f "$(REPORT)" ]; then
        fail "$name: keploy test wrote no report (exit $RC)"
        grep -a -m5 -E 'ERROR|WARN|mock\.real' "test-$name.log"
        return 1
    fi
    if [ "$RC" -ne 0 ] || [ "$(set_status)" != PASSED ]; then
        fail "$name: the set must pass (exit $RC, status $(set_status))"
    fi
}

# 1. mock.real with an address entry (127.0.0.1:$DEP and localhost:$DEP):
# DEP is reached live and never recorded; TEL (not listed in mock.real) IS
# recorded and served from mocks when TEL is stopped during keploy test.
for entry in "127.0.0.1:$DEP" "localhost:$DEP"; do
    leg="real-${entry%%:*}"
    cat >keploy.yml <<YML
mock:
  real:
    - $entry
YML
    [ -n "$DEP_PID" ] || { start_srv dep "$DEP"; DEP_PID=$SRV_PID; }
    before="$(dep_hits)"
    if record "$leg"; then
        after="$(dep_hits)"
        [ "$((after - before))" -ge 2 ] ||
            fail "$leg: keploy record sent $((after - before)) calls to the real dependency, want >= 2"
        ! mocked '"n":7' || { fail "$leg: keploy record recorded mock.real destination $entry"; show_mocks; }
        mocked /metrics || { fail "$leg: keploy record did not record non-real dependency /metrics"; show_mocks; }
        stop_srv "$TEL_PID"
        TEL_PID=""
        before="$(dep_hits)"
        replay "$leg"
        after="$(dep_hits)"
        [ "$((after - before))" -eq 2 ] ||
            fail "$leg: keploy test sent $((after - before)) calls to mock.real destination $entry, want 2"
    fi
done

# 2. mock.real with a plain TCP destination (not HTTP): both when the client
# speaks first (raw) and when the server greets first (rawgreet, as SMTP and
# MySQL do). RAW is reached live and never recorded; DEP and TEL ARE recorded
# and replayed from mocks with both HTTP services stopped.
cat >keploy.yml <<YML
mock:
  real:
    - 127.0.0.1:$RAW
YML
WANT_N='{"dep":{"n":7},"telemetry":"200","raw":"pong:ping"}'
for leg in real-raw real-rawgreet; do
    RAW_GREET=""
    [ "$leg" = real-rawgreet ] && RAW_GREET=1
    python3 -u raw.py "$RAW" ${RAW_GREET:+greet} >"raw-$leg.out" 2>&1 &
    RAW_PID=$!
    wait_listen "$RAW" "$RAW_PID" || { echo "::error::$leg: the plain TCP service did not start"; cat "raw-$leg.out"; exit 1; }
    APP_CMD="env RAW_ADDR=127.0.0.1:$RAW RAW_GREET=$RAW_GREET $APP_CMD_BASE"
    before="$(raw_hits)"
    if record "$leg"; then
        [ "$(($(raw_hits) - before))" -ge 2 ] ||
            fail "$leg: keploy record sent $(($(raw_hits) - before)) calls to the plain TCP service, want >= 2"
        ! grep -qs '^kind: Generic' keploy/test-set-0/mocks.yaml ||
            { fail "$leg: keploy record recorded the plain TCP calls listed in mock.real"; show_mocks; }
        mocked '"n":7' || { fail "$leg: keploy record did not record non-real DEP"; show_mocks; }
        mocked /metrics || { fail "$leg: keploy record did not record non-real TEL"; show_mocks; }
        stop_srv "$DEP_PID"
        DEP_PID=""
        stop_srv "$TEL_PID"
        TEL_PID=""
        before="$(raw_hits)"
        replay "$leg"
        [ "$(($(raw_hits) - before))" -eq 2 ] ||
            fail "$leg: keploy test sent $(($(raw_hits) - before)) calls to mock.real plain TCP service, want 2"
    fi
    stop_srv "$RAW_PID"
    RAW_PID=""
done
RAW_GREET=""
APP_CMD="$APP_CMD_BASE"
WANT_N='{"dep":{"n":7},"telemetry":"200"}'

# 3. mock.real with mTLS: a TLS service (CN=mtls.internal) that requires its
# client's certificate (CN=ptp-client), and whose client trusts only the
# server's own pinned certificate. Listing 127.0.0.1:$MTLS in mock.real relays
# the raw TCP stream before keploy's TLS MITM, so both sides verify each
# other's real certificates in record and test, and nothing of it is recorded.
mkdir -p mtls
for who in server:mtls.internal client:ptp-client; do
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=${who#*:}" \
        -addext "subjectAltName=DNS:${who#*:}" -keyout "mtls/${who%%:*}-key.pem" -out "mtls/${who%%:*}.pem" 2>/dev/null ||
        { echo "::error::real-mtls: openssl could not make the ${who%%:*} certificate"; exit 1; }
done
# mtls.py PORT DIR: the TLS service: a line answers "pong:" and the client
# certificate's name; DIR/hits counts the lines answered.
cat >mtls.py <<'PY'
import socket, ssl, sys, threading
port, d, hits, lock = int(sys.argv[1]), sys.argv[2], 0, threading.Lock()
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(d + "/server.pem", d + "/server-key.pem")
ctx.verify_mode = ssl.CERT_REQUIRED
ctx.load_verify_locations(d + "/client.pem")
def serve(c):
    global hits
    try:
        with ctx.wrap_socket(c, server_side=True) as s:
            f = s.makefile("rwb")
            f.readline()
            name = dict(x[0] for x in s.getpeercert()["subject"])["commonName"]
            with lock:
                hits += 1
                open(d + "/hits", "w").write("%d\n" % hits)
            f.write(b"pong:" + name.encode() + b"\n")
            f.flush()
    except Exception as e:
        print("mtls:", repr(e), flush=True)
        c.close()
srv = socket.create_server(("127.0.0.1", port))
while True:
    c, _ = srv.accept()
    threading.Thread(target=serve, args=(c,), daemon=True).start()
PY
mtls_hits() { cat mtls/hits 2>/dev/null || echo 0; }
python3 -u mtls.py "$MTLS" "$PWD/mtls" >mtls.out 2>&1 &
MTLS_PID=$!
wait_listen "$MTLS" "$MTLS_PID" || { echo "::error::real-mtls: the TLS service did not start"; cat mtls.out; exit 1; }
cat >keploy.yml <<YML
mock:
  real:
    - 127.0.0.1:$MTLS
YML
APP_CMD="env MTLS_ADDR=127.0.0.1:$MTLS MTLS_NAME=mtls.internal MTLS_DIR=$PWD/mtls $APP_CMD_BASE"
WANT_N='{"dep":{"n":7},"telemetry":"200","mtls":"pong:ptp-client"}'
before="$(mtls_hits)"
if record real-mtls; then
    [ "$(($(mtls_hits) - before))" -ge 2 ] || { fail "real-mtls: the mTLS service answered $(($(mtls_hits) - before)) calls in keploy record, want >= 2"; cat mtls.out; }
    ! grep -qs '^kind: Generic' keploy/test-set-0/mocks.yaml ||
        { fail "real-mtls: keploy record recorded the mTLS calls listed in mock.real"; show_mocks; }
    mocked '"n":7' || { fail "real-mtls: keploy record did not record non-real DEP"; show_mocks; }
    mocked /metrics || { fail "real-mtls: keploy record did not record non-real TEL"; show_mocks; }
    stop_srv "$DEP_PID"
    DEP_PID=""
    stop_srv "$TEL_PID"
    TEL_PID=""
    before="$(mtls_hits)"
    replay real-mtls
    [ "$(($(mtls_hits) - before))" -eq 2 ] ||
        { fail "real-mtls: keploy test sent $(($(mtls_hits) - before)) calls to the mTLS service, want 2"; cat mtls.out; }
fi
stop_srv "$MTLS_PID"
MTLS_PID=""
APP_CMD="$APP_CMD_BASE"
WANT_N='{"dep":{"n":7},"telemetry":"200"}'

# 4. Deleted CLI flags (--pass-through-ports and --passThroughPorts) must exit
# non-zero and print the clear refusal message naming keploy.yml mock.real.
: >keploy.yml
REFUSE_MSG="--pass-through-ports is deleted: list the destinations keploy reaches for real in keploy.yml mock.real"
for subcmd in record test; do
    bin="$RECORD_BIN"
    [ "$subcmd" = test ] && bin="$REPLAY_BIN"
    for spelling in pass-through-ports passThroughPorts; do
        log="deleted-${subcmd}-${spelling}.log"
        # shellcheck disable=SC2024 # the log is the runner's file, opened by this shell
        sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$bin" "$subcmd" -c "$APP_CMD" "--$spelling" "$DEP" \
            --generateGithubActions=false --disable-tele >"$log" 2>&1 </dev/null
        rc=$?
        own
        if [ "$rc" -eq 0 ]; then
            fail "deleted-$subcmd-$spelling: keploy $subcmd --$spelling $DEP exited 0, want non-zero"
        fi
        if ! grep -aqF -- "$REFUSE_MSG" "$log"; then
            fail "deleted-$subcmd-$spelling: missing clear refusal message '$REFUSE_MSG'"
            tail -n 10 "$log"
        fi
    done
done

# 5. Deprecated keploy.yml passthrough keys (bypassRules, record.passThroughPorts)
# must log the clear migration notice and be ignored (both DEP and TEL recorded
# and replayed from mocks).
NOTICE_MSG="deprecated passthrough settings in keploy.yml are ignored: list the destinations keploy reaches for real in keploy.yml mock.real"
cat >keploy.yml <<YML
record:
  passThroughPorts:
    - port: $TEL
      mode: skip
bypassRules:
  - host: '^127\.0\.0\.1:'
    port: $DEP
YML
if record deprecated-yml; then
    if ! grep -aqF -- "$NOTICE_MSG" record-deprecated-yml.log; then
        fail "deprecated-yml: keploy record did not log migration notice '$NOTICE_MSG'"
        tail -n 10 record-deprecated-yml.log
    fi
    grep -aqF "bypassRules" record-deprecated-yml.log ||
        fail "deprecated-yml: keploy record notice did not name ignored key bypassRules"
    grep -aqF "record.passThroughPorts/passThroughHosts" record-deprecated-yml.log ||
        fail "deprecated-yml: keploy record notice did not name ignored key record.passThroughPorts/passThroughHosts"
    mocked '"n":7' || { fail "deprecated-yml: ignored bypassRules still passed DEP through instead of recording it"; show_mocks; }
    mocked /metrics || { fail "deprecated-yml: ignored record.passThroughPorts still skipped TEL instead of recording it"; show_mocks; }
    stop_srv "$DEP_PID"
    DEP_PID=""
    stop_srv "$TEL_PID"
    TEL_PID=""
    replay deprecated-yml
    if ! grep -aqF -- "$NOTICE_MSG" test-deprecated-yml.log; then
        fail "deprecated-yml: keploy test did not log migration notice '$NOTICE_MSG'"
        tail -n 10 test-deprecated-yml.log
    fi
fi

# 6. Invalid mock.real entry (wildcard) is refused at start, naming the entry.
cat >keploy.yml <<YML
mock:
  real:
    - '*.example.com:$DEP'
YML
rm -rf keploy
# shellcheck disable=SC2024 # the log is the runner's file, opened by this shell
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" record -c "$APP_CMD" \
    --generateGithubActions=false --disable-tele >record-badreal.log 2>&1 </dev/null &
REC_PID=$!
if wait_listen "$APP" "$REC_PID"; then
    fail "badreal: keploy record started with an invalid wildcard mock.real entry"
    stop_pid "$REC_PID"
else
    wait "$REC_PID"
    rc=$?
    [ "$rc" -ne 0 ] || fail "badreal: keploy record refused the invalid mock.real entry but exited 0"
    grep -aqF -- "*.example.com:$DEP" record-badreal.log ||
        { fail "badreal: keploy record stopped without naming the invalid mock.real entry"; tail -n 10 record-badreal.log; }
fi
REC_PID=""
own
: >keploy.yml

# 7. Control: with no mock.real, both DEP and TEL are recorded as mocks, and
# keploy test passes with both services down.
if record control; then
    mocked '"n":7' || { fail "control: keploy record did not record the dependency's call"; show_mocks; }
    mocked /metrics || { fail "control: keploy record did not record the telemetry call"; show_mocks; }
    stop_srv "$DEP_PID"
    DEP_PID=""
    stop_srv "$TEL_PID"
    TEL_PID=""
    replay control

    # hostless: the control's recording, replayed by an app that also sends
    # port $HOSTLESS an HTTP/1.0 GET /v10 with no Host header, which no mock
    # answers. Its miss in the report names the address it was dialled at.
    before="$(newest_run)"
    # shellcheck disable=SC2024 # the log is the runner's file, opened by this shell
    sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test -c "env HTTP10_ADDR=127.0.0.1:$HOSTLESS $APP_CMD_BASE" \
        --delay 1 --health-path /healthz --generateGithubActions=false --disable-tele >test-hostless.log 2>&1 </dev/null
    rc=$?
    own
    if [ "$(newest_run)" = "$before" ] || [ ! -f "$(REPORT)" ]; then
        fail "hostless: keploy test wrote no report (exit $rc)"
        grep -a -m3 ERROR test-hostless.log
    elif ! grep -aqE "^[ -]*destination: \"?127\.0\.0\.1:$HOSTLESS\"?\$" "$(REPORT)"; then
        fail "hostless: no miss in the report names the address the HTTP/1.0 call was dialled at, 127.0.0.1:$HOSTLESS"
        grep -a -A8 'unmatched_calls:' "$(REPORT)" | head -24
    fi
fi

if [ "$FAIL" -eq 0 ]; then
    echo "pass-through-ports (mock.real) e2e passed"
else
    echo "pass-through-ports (mock.real) e2e FAILED ($FAIL)"
    for f in record-*.log test-*.log deleted-*.log; do
        [ -f "$f" ] || continue
        echo "== $f"
        grep -aE 'ERROR|WARN|status|PASSED|FAILED|deleted|ignored' "$f" | tail -5
    done
fi
exit "$FAIL"
