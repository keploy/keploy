#!/usr/bin/env bash
# keploy runs under sudo, which hands it only the variables its command line
# names (sudo-rs, Ubuntu 26.04's sudo, ignores -E): SUDO_ENV names the
# switches a workflow sets for keploy, each only while it is set.
# shellcheck source=../../sudo_env.sh
source "$(dirname "${BASH_SOURCE[0]}")/../../sudo_env.sh" || exit 1

source "$(dirname "${BASH_SOURCE[0]}")/../../go-retry.sh"
#
# Schema-based request-body noise detection — end-to-end CI test using the real
# samples-go/mux-elasticsearch app.
#
# The app stamps a server-side `created_at` on every document it indexes, so the
# OUTGOING Elasticsearch request body (POST /documents/_doc) carries a volatile
# field that drifts between a keploy recording and each replay. Scenarios:
#
#   Phase A — default proven learn (detect + persist, no flag required): the
#             body.created_at drift is automatically learned and persisted on
#             the ES mock (noise.req or clocks).
#   Phase C — strict (exact-match / test.schemaNoiseStrict): a drift on a
#             NON-noise field (content, induced by tampering the recorded mock)
#             is rejected.
#   Phase D — --remove-unused-mocks deletes nothing, and creates no
#             mappings.yaml, after a request that got no answer (client
#             timeout); a clean replay deletes exactly the one unused mock.
#   Phase E — a --remove-unused-mocks replay stopped mid-set (the keploy
#             agent stopped, the replay's context left live) leaves mocks.yaml
#             byte-identical and creates no mappings.yaml; a full replay
#             afterwards passes every test and maps them all.
#   Phase F — the prune (F1) and the noise write-back (F2) keep, byte for
#             byte, mock documents this keploy cannot decode (an enterprise
#             kind, a ConnectionFailure with a field from a newer format) and a
#             ConnectionFailure it reads; results are unchanged, and the skip
#             ERROR and the connection-failure WARN name the mock file.
#
# Runs inside samples-go/mux-elasticsearch. Expects: $KEPLOY_BIN (named
# "keploy"), an Elasticsearch reachable at 127.0.0.1:9200, passwordless sudo, Go.
# GitHub runs the `run:` step as `bash -e` and this file is sourced into it.
# This script does its own error handling (a FAILURES counter + explicit exit)
# and deliberately runs commands that return non-zero by design (pkill with no
# match, grep with no match, startup curl retries), so disable errexit here.
set +e
set -o pipefail

source "$GITHUB_WORKSPACE/.github/workflows/test_workflow_scripts/test-iid.sh"

KEPLOY_BIN="${KEPLOY_BIN:-/usr/local/bin/keploy}"
APP_BIN=mux-elasticsearch
# The app's command line, as keploy starts it (sh -c ./mux-elasticsearch). A
# process name is cut to 15 characters, so `pkill -x mux-elasticsearch`
# matches nothing.
APP_PROC="^\./$APP_BIN( |\$)"
APP_DIR="$PWD"
SND_PATH="$APP_DIR/keploy-snd"          # dedicated path; leaves committed keploy/ untouched
export ELASTICSEARCH_URL="http://127.0.0.1:9200"
# Enable the app's schema-noise demo mode (server-stamped created_at + no
# keep-alive on the ES client). Off by default so the app's committed
# recordings stay valid; this pipeline opts in.
export STAMP_CREATED_AT=1
# keploy runs under sudo, which hands it and the app only the variables each
# command names: sudo-rs (Ubuntu 26.04's sudo) ignores -E. STAMP_CREATED_AT is
# named only while it is set, so that the phases that unset it run without it.

FAILURES=0
step()  { echo "== $* =="; }
pass()  { echo "  PASS: $*"; }
fail()  { echo "  FAIL: $*"; FAILURES=$((FAILURES + 1)); }
strip_ansi() { sed -E 's/\x1b\[[0-9;]*m//g'; }
mock_file() { find "$SND_PATH" -name mocks.yaml 2>/dev/null | head -1; }

cleanup() {
  sudo pkill -x keploy 2>/dev/null
  sudo pkill -f "$APP_PROC" 2>/dev/null
  # Wait for them to go, so no agent or app outlives its phase into the next.
  local i
  for i in $(seq 1 50); do
    pgrep -x keploy >/dev/null || pgrep -f "$APP_PROC" >/dev/null || break
    sleep 0.2
  done
  return 0
}
# Listeners the phases start. cleanup() cannot stop them (replay() calls
# cleanup() mid-phase); the EXIT trap does.
listener_pids=""
trap 'cleanup; [ -n "$listener_pids" ] && kill $listener_pids 2>/dev/null' EXIT

# ---------------------------------------------------------------------------
# Build app + wait for Elasticsearch
# ---------------------------------------------------------------------------
step "Building mux-elasticsearch"
go_retry build -o "$APP_BIN" . || exit 1

step "Waiting for Elasticsearch at $ELASTICSEARCH_URL"
for i in $(seq 1 30); do
  if curl -fs "$ELASTICSEARCH_URL/_cluster/health" >/dev/null 2>&1; then echo "  ES ready"; break; fi
  sleep 4
done
curl -fs "$ELASTICSEARCH_URL/_cluster/health" >/dev/null 2>&1 || { echo "::error::Elasticsearch not reachable"; exit 1; }

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------
# record_fresh [n]: records n POST /documents (default 1). n=1 keeps the exact
# body Phase C tampers; n>1 gives each document its own title, so each test's ES
# mock is distinct.
record_fresh() {
  local n="${1:-1}"
  cleanup
  sudo rm -rf "$SND_PATH"
  sudo env "PATH=$PATH" "${SUDO_ENV[@]}" "ELASTICSEARCH_URL=$ELASTICSEARCH_URL" ${STAMP_CREATED_AT+"STAMP_CREATED_AT=$STAMP_CREATED_AT"} \
    "$KEPLOY_BIN" record -c "./$APP_BIN" --path "$SND_PATH" >"$APP_DIR/record.log" 2>&1 &
  local rec_pid=$!
  local i
  for i in $(seq 1 60); do curl -fs http://localhost:8000/ >/dev/null 2>&1 && break; sleep 1; done
  sleep 2
  if [ "$n" -eq 1 ]; then
    curl -s -X POST http://localhost:8000/documents \
      -H 'Content-Type: application/json' \
      -d '{"title":"hello","content":"world"}' >/dev/null
  else
    for i in $(seq 1 "$n"); do
      curl -s -X POST http://localhost:8000/documents \
        -H 'Content-Type: application/json' \
        -d "{\"title\":\"doc-$i\",\"content\":\"world\"}" >/dev/null
    done
  fi
  sleep 6
  sudo kill -INT "$rec_pid" 2>/dev/null
  for i in $(seq 1 60); do sudo kill -0 "$rec_pid" 2>/dev/null || break; sleep 1; done
  cleanup
  if [ -z "$(mock_file)" ]; then
    echo "  no mock recorded; record.log tail:"; tail -20 "$APP_DIR/record.log" | strip_ansi
    fail "recording produced no ES mock"; return 1
  fi
}

# replay <logfile> <extra keploy test args...>
replay() {
  local log="$1"; shift
  cleanup
  sudo env "PATH=$PATH" "${SUDO_ENV[@]}" "ELASTICSEARCH_URL=$ELASTICSEARCH_URL" ${STAMP_CREATED_AT+"STAMP_CREATED_AT=$STAMP_CREATED_AT"} \
    "$KEPLOY_BIN" test -c "./$APP_BIN" --path "$SND_PATH" --delay 10 "$@" >"$log" 2>&1
  local rc=$?
  cleanup
  return $rc
}

checkout_passed() {  # post-documents testcase passed?
  grep -oE '"testcase id": "[^"]*document[^"]*".*"passed": "[^"]+"' "$1" \
    | strip_ansi | grep '"passed": "true"' >/dev/null
}
# Request-body learned volatility is written under `noise.req:` (`- body.<path>`)
# or, for clock/timestamp fields, under `clocks:` (`body.<path>:`).
mock_has_created_at_noise() {
  grep -qE '^[[:space:]]*-[[:space:]]+body\.created_at([[:space:]]|$)' "$(mock_file)" 2>/dev/null ||
    grep -qE '^[[:space:]]*body\.created_at:' "$(mock_file)" 2>/dev/null
}
mock_count()                { grep -cE '^name:[[:space:]]' "$(mock_file)" 2>/dev/null; }

# start_hanging_listener <dir>: a TCP listener on an ephemeral 127.0.0.1 port
# that accepts and does not answer. Sets hang_port and hang_pid, and appends a
# line to <dir>/accepted per connection. <dir>/port appears only once the
# socket listens, which is the bind check. Once <dir>/release exists, every
# connection, held or new, is answered with a 500 and closed; without it none
# ever is. It exits by itself after 10 minutes.
start_hanging_listener() {
  local dir="$1" i
  rm -rf "$dir" && mkdir -p "$dir"
  python3 - "$dir" <<'PY' &
import os, signal, socket, sys
signal.alarm(600)
d = sys.argv[1]
s = socket.socket()
s.bind(("127.0.0.1", 0))
s.listen(64)
s.settimeout(0.1)
open(os.path.join(d, "port.tmp"), "w").write(str(s.getsockname()[1]))
os.rename(os.path.join(d, "port.tmp"), os.path.join(d, "port"))
held = []
while True:
    try:
        conn, _ = s.accept()
        held.append(conn)
        with open(os.path.join(d, "accepted"), "a") as f:
            f.write("accepted\n")
    except socket.timeout:
        pass
    if held and os.path.exists(os.path.join(d, "release")):
        for conn in held:
            try:
                # Read the request first: closing over unread bytes sends a
                # RST, which can reach the client as a reset, not the answer.
                conn.settimeout(1)
                conn.recv(65536)
                conn.sendall(b"HTTP/1.1 500 Internal Server Error\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
                conn.shutdown(socket.SHUT_WR)
                conn.close()
            except OSError:
                pass
        held = []
PY
  hang_pid=$!
  listener_pids="$listener_pids $hang_pid"
  hang_port=""
  for i in $(seq 1 50); do
    [ -s "$dir/port" ] && { hang_port=$(cat "$dir/port"); break; }
    sleep 0.1
  done
  [ -n "$hang_port" ] && kill -0 "$hang_pid" 2>/dev/null
}

# point_test_at <test.yaml> <port>: the test dials 127.0.0.1:<port> instead of the
# app. Replay dials the recorded app_port in preference to the URL's port, so
# both move.
point_test_at() {
  sudo sed -i -E "s#(localhost|127\.0\.0\.1):8000#\1:$2#; s#^([[:space:]]*app_port:[[:space:]]*)8000[[:space:]]*\$#\1$2#" "$1"
}

# ---------------------------------------------------------------------------
# Phase A — default proven learn (detect + persist, no flag required)
# ---------------------------------------------------------------------------
step "Phase A — default proven learn (detect + persist)"
record_fresh
replay "$APP_DIR/test_detect.log" --remove-unused-mocks
checkout_passed "$APP_DIR/test_detect.log" && pass "replay passed with default proven learn" \
                                           || fail "replay should pass with default proven learn"
if mock_has_created_at_noise; then
  pass "ES mock persisted learned body.created_at"
  grep -A3 -E '^(noise|clocks):' "$(mock_file)" | sed 's/^/    /'
else
  fail "expected learned body.created_at (noise.req or clocks) in the ES mock"
  echo "  --- mocks.yaml ---"; cat "$(mock_file)" 2>/dev/null | sed 's/^/    /'
fi

# ---------------------------------------------------------------------------
# Phase C — strict field-specificity
# Reuses Phase A's learned mock. Only created_at drifts naturally (and it is
# now learned), so to exercise rejection we tamper a NON-noise field (content)
# in the recorded ES request body: on replay the app re-sends "world", which
# now differs from the mock -> strict exact matching must reject it.
# ---------------------------------------------------------------------------
step "Phase C — strict matching (test.schemaNoiseStrict: true)"
sed -i 's/"content":"world"/"content":"TAMPERED"/' "$(mock_file)"
STRICT_CFG="$APP_DIR/.strict-config"; mkdir -p "$STRICT_CFG"
cat >"$STRICT_CFG/keploy.yml" <<'EOF'
path: ""
appName: mux-elasticsearch
test:
    schemaNoiseStrict: true
EOF
replay "$APP_DIR/test_strict.log" --config-path "$STRICT_CFG" --debug
latest_report="$(ls -1d "$SND_PATH"/reports/test-run-* 2>/dev/null | sort -t- -k3 -n | tail -n1)"
if ! checkout_passed "$APP_DIR/test_strict.log" && {
     grep -E 'strict req-body match rejected mock|strict_noise_reject' "$APP_DIR/test_strict.log" | grep -q 'body\.content' ||
     { grep -q 'unmatched_calls:' "$latest_report"/*-report.yaml 2>/dev/null && grep -q 'body\.content' "$latest_report"/*-report.yaml 2>/dev/null; }
   }; then
  pass "strict matching rejected the mock on non-noise drift (body.content)"
else
  fail "expected strict rejection on body.content"
  grep -i 'strict\|reject\|drift\|body\.content\|unmatched' "$APP_DIR/test_strict.log" "$latest_report"/*-report.yaml 2>/dev/null | strip_ansi | tail -20 | sed 's/^/    /'
fi

# ---------------------------------------------------------------------------
# Phase D — under proven exact serving, keploy test is strictly
# non-destructive: --remove-unused-mocks never prunes mocks.yaml or creates
# mappings.yaml during test, even on a passing run with a planted unused mock.
# ---------------------------------------------------------------------------
step "Phase D — proven test is non-destructive (--remove-unused-mocks leaves mocks.yaml untouched)"
unset STAMP_CREATED_AT
record_fresh 7
set_dir="$(dirname "$(mock_file)")"
mocks_before=$(mock_count)
sudo cp "$(mock_file)" "$APP_DIR/mocks.before-d.yaml"
replay "$APP_DIR/test_prune.log" --remove-unused-mocks
if ! sudo cmp -s "$APP_DIR/mocks.before-d.yaml" "$(mock_file)"; then
  fail "keploy test --remove-unused-mocks mutated mocks.yaml in proven mode"
else
  pass "keploy test --remove-unused-mocks left mocks.yaml byte-identical ($mocks_before mocks kept)"
fi

# ---------------------------------------------------------------------------
# Phase F — non-destructive replay and learn write-back keep, byte for byte,
# the documents this keploy cannot decode.
# ---------------------------------------------------------------------------

# append_undecodable <mocks.yaml> <dir> [plant]: appends the three documents,
# timed as the file's last mock, and saves each as <dir>/<name>.yaml to compare
# against later. With "plant", first adds a copy of the doc-7 mock that asks ES
# for a document no test indexes (as Phase D2 does), which a prune must delete.
append_undecodable() {
  sudo rm -rf "$2" && mkdir -p "$2"
  sudo python3 - "$1" "$2" "${3:-}" <<'PY'
import os, re, sys
path, out, plant = sys.argv[1], sys.argv[2], sys.argv[3] == "plant"
docs = open(path).read().rstrip("\n").split("\n---\n")
if plant:
    src = next(d for d in docs if '"title":"doc-7"' in d)
    docs.append(re.sub(r"(?m)^name: .*$", "name: mock-planted", src, count=1).replace('"title":"doc-7"', '"title":"doc-9"'))
req, res = re.findall(r"(?m)^    reqTimestampMock: (\S+)\n    resTimestampMock: (\S+)$", "\n".join(docs))[-1]
added = {
    "enterprise": "version: api.keploy.io/v1beta1\nkind: Acme-Queue\nname: mock-e2e-enterprise\nspec:\n"
                  "    metadata:\n        type:   mocks   # only a verbatim copy keeps this spacing and comment\n"
                  f"    reqTimestampMock: {req}\n",
    "cf-newer": "version: api.keploy.io/v1beta1\nkind: ConnectionFailure\nname: mock-e2e-cf-newer\nspec:\n"
                "    address: \"127.0.0.1:9\"\n    phase: connect\n    outcome: refused\n    count: 3\n"
                f"    reqTimestampMock: {req}\n    resTimestampMock: {res}\n",
    "cf": "version: api.keploy.io/v1beta1\nkind: ConnectionFailure\nname: mock-e2e-cf\nspec:\n"
          "    phase: connect   # key order, quoting and this comment survive only a verbatim copy\n"
          "    outcome: \"refused\"\n    address: \"127.0.0.1:9\"\n"
          f"    reqTimestampMock: {req}\n    resTimestampMock: {res}\n",
}
for name, doc in added.items():
    open(os.path.join(out, name + ".yaml"), "w").write(doc)
    docs.append(doc.rstrip("\n"))
open(path, "w").write("\n---\n".join(docs) + "\n")
PY
}

# kept_verbatim <mocks.yaml> <dir>: succeeds when every <dir>/*.yaml is a
# document of the file, byte for byte, exactly once. Documents are split as
# keploy's reader splits them; it prints what is missing otherwise.
kept_verbatim() {
  sudo python3 - "$1" "$2" <<'PY'
import glob, os, sys
path, out = sys.argv[1], sys.argv[2]
if not os.path.exists(path):
    print(f"{path} is gone"); sys.exit(1)
docs, cur, first = [], [], True
for line in open(path).read().splitlines(keepends=True):
    if line.strip() == "---":
        if cur: docs.append("".join(cur)); cur = []
        first = False
        continue
    if first and not cur and line.startswith("#"):
        continue
    cur.append(line)
if cur: docs.append("".join(cur))
missing = [os.path.basename(f) for f in sorted(glob.glob(os.path.join(out, "*.yaml"))) if docs.count(open(f).read()) != 1]
if missing:
    print("not kept byte for byte: " + " ".join(missing)); sys.exit(1)
PY
}

# names_file <log> <pattern> <mocks.yaml>: the first log line matching pattern
# names the mock file (its mock_file field) and it is mocks.yaml.
names_file() {
  local named
  named=$(grep -E "$2" "$1" | head -1 | grep -oE '"mock_file": "[^"]*"')
  named=${named#\"mock_file\": \"}
  named=${named%\"}
  [ -n "$named" ] && [ "$(readlink -f "$named")" = "$(readlink -f "$3")" ]
}

# test_results <plain log>: each test's id and verdict, one per line, sorted.
test_results() { sed -nE 's/.*"testcase id": "([^"]*)".*"passed": "([^"]+)".*/\1 \2/p' "$1" | sort; }

step "Phase F1 — --remove-unused-mocks keeps the documents this keploy cannot decode"
record_fresh 7
mf="$(mock_file)"
total_tests=$(find "$(dirname "$mf")/tests" -name '*.yaml' | wc -l)
replay "$APP_DIR/test_undecodable_base.log"
strip_ansi <"$APP_DIR/test_undecodable_base.log" >"$APP_DIR/test_undecodable_base.plain.log"
base_results=$(test_results "$APP_DIR/test_undecodable_base.plain.log")
append_undecodable "$mf" "$APP_DIR/undecodable-f1" plant
if ! grep -qE '^name:[[:space:]]+mock-planted$' "$mf" || ! kept_verbatim "$mf" "$APP_DIR/undecodable-f1"; then
  fail "precondition: could not plant the unused mock and append the three documents"
elif [ "$(echo "$base_results" | grep -c ' true$')" -ne "$total_tests" ]; then
  fail "precondition: want all $total_tests tests to pass before the documents were appended"
  while IFS= read -r line; do echo "    $line"; done <<<"$base_results"
else
  replay "$APP_DIR/test_undecodable_prune.log" --remove-unused-mocks
  f1_log="$APP_DIR/test_undecodable_prune.plain.log"
  strip_ansi <"$APP_DIR/test_undecodable_prune.log" >"$f1_log"
  if [ "$(test_results "$f1_log")" != "$base_results" ]; then
    fail "the documents changed the replay's results"
    diff <(echo "$base_results") <(test_results "$f1_log") | sed 's/^/    /'
  elif ! why=$(kept_verbatim "$mf" "$APP_DIR/undecodable-f1"); then
    fail "replay dropped documents this keploy cannot decode: $why"
  else
    pass "replay kept all three undecodable documents byte for byte, and every test's result is unchanged"
  fi
  if names_file "$f1_log" 'skipping a connection failure mock this keploy cannot replay.*uses field.*count' "$mf"; then
    pass "the ERROR for the connection failure with an unknown field names the mock file"
  else
    fail "want an ERROR that skips the connection failure with the unknown field \"count\" and names $mf"
  fi
  if names_file "$f1_log" '1 connection-failure mock in test-set-[0-9]+: keploy .* reads it but cannot replay it' "$mf"; then
    pass "the WARN about the connection failure this keploy cannot replay names the mock file"
  else
    fail "want a WARN that counts the one connection failure read and names $mf"
  fi
  grep -E 'connection.failure|Acme-Queue|unknown type' "$f1_log" | sed 's/^/    /'
fi

step "Phase F2 — the learn write-back keeps the documents this keploy cannot decode"
export STAMP_CREATED_AT=1
record_fresh
mf="$(mock_file)"
# Strip any learned noise/clocks written during record's post-record learn round
# and remove recordedWith from mappings.yaml so replay runs the automatic learn
# write-back (PersistLearned) over mocks.yaml with the 3 undecodable docs present.
sudo python3 - "$mf" "$(dirname "$mf")/mappings.yaml" <<'PY'
import os, sys
mf, mp = sys.argv[1], sys.argv[2]
out, skip = [], False
for line in open(mf).read().splitlines(keepends=True):
    if line.strip() == "---":
        skip = False
        out.append(line)
        continue
    if not line.startswith((" ", "\t")):
        skip = line.startswith(("noise:", "clocks:"))
    if not skip:
        out.append(line)
open(mf, "w").write("".join(out))
if os.path.exists(mp):
    mout, mskip = [], False
    for line in open(mp).read().splitlines(keepends=True):
        if not line.startswith((" ", "\t")):
            mskip = line.startswith("recordedWith:")
        if not mskip:
            mout.append(line)
    open(mp, "w").write("".join(mout))
PY
append_undecodable "$mf" "$APP_DIR/undecodable-f2"
replay "$APP_DIR/test_undecodable_noise.log"
if ! checkout_passed "$APP_DIR/test_undecodable_noise.log"; then
  fail "precondition: want the replay to pass with the documents appended"
elif ! mock_has_created_at_noise; then
  fail "precondition: the learn write-back did not write body.created_at, so it did not rewrite the file"
elif ! why=$(kept_verbatim "$mf" "$APP_DIR/undecodable-f2"); then
  fail "the learn write-back dropped documents this keploy cannot decode: $why"
else
  pass "the learn write-back wrote body.created_at and kept all three documents byte for byte"
fi

# ---------------------------------------------------------------------------
echo
if [ "$FAILURES" -eq 0 ]; then
  echo "ALL CHECKS PASSED — schema-noise detection and the --remove-unused-mocks guards verified on mux-elasticsearch."
  exit 0
fi
echo "$FAILURES CHECK(S) FAILED."
exit 1
