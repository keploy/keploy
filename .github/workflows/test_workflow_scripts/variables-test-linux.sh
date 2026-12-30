#!/usr/bin/env bash
# E2E: a test variable followed through dependency calls (the agent side of
# baked variables), under keploy record / keploy test, with KEPLOY_PROVEN=1.
#
# The app mints an order id on every create (a random hex word, no UUID: what
# is followed never depends on what a value looks like), sends it to an HTTP
# dependency (POST /orders), then reads the order back from the dependency
# twice by that id (GET /orders/<id>: "new", then "ready"), and answers the
# two states and whether the dependency named the same id each time. The
# answer holds no id, so the test case compares as recorded; the id lives only
# in the dependency calls. Replayed with the dependency down, the app mints
# another id, so the recorded calls do not match as recorded.
#
# A user is also created (the app mints its id, stores it at the dependency
# and answers it) and read back by the id the client sends: the test-case
# side, which keploy templatize (A1) follows with {{capture string .id}} and
# {{string .id}}.
#
# The learn step (row L) writes, on each mock, where the variable is:
#   POST /orders     orderId:  bound at body.id,    answered at body.id
#   GET  /orders/x   orderId:  used at url.path[1], answered at body.id
#   POST /users      id:       bound at body.id,    answered at body.id
#   GET  /users/x    id:       used at url.path[1], answered at body.id (bound by
#                              the test case's request, which sends the template)
#   POST /form-store formCode: bound at body.code,  answered at body.code
# This script writes that block itself, as L would (L is built in parallel).
#
#   1. record two creates, a user created and read back, and a form-urlencoded
#      POST (five test cases).
#   2. KEPLOY_PROVEN=1 keploy test without the block: the set fails (the calls
#      carry a new id; a miss fails its test).
#   3. keploy templatize, then the variables block on the nine mocks; the
#      recorded values stay as recorded (mocks are byte-literal).
#   4. KEPLOY_PROVEN=1 keploy test: the set passes. Each test case binds
#      orderId where its create sends it, its two read-backs are asserted to
#      ask for that id and are answered in record order (new, then ready), and
#      every answer names it. keploy test leaves the mocks as they were.
#   5. the app reads back ANOTHER id than the one it made: the set fails, and
#      the report names the variable, the place, the value bound this run and
#      the one the call sent (match_phase variable_mismatch, kind variable).
#   6. the app reads back the RECORDED id (a stale constant): the set fails.
#   7. the app reads back without creating first: the set fails; the report
#      says the variable was used before the call that binds it.
#   8. the app sends the id as a number: the set fails; the report says the
#      value is of another JSON type.
#  8b. the user create answers another id than it stored: the create fails,
#      the report saying the app sent another id to its dependency.
#  8c. the user read-back asks its dependency for another id than the client
#      sent: the read-back fails, the id taken at the test case's request.
#   9. default mode (KEPLOY_PROVEN unset): exact matching is on by default, so
#      the variables block is followed and the set passes without KEPLOY_PROVEN.
#  9b. opt-out (KEPLOY_STRICT_MOCK_WINDOW=0, KEPLOY_PROVEN unset): the block is
#      not read; the set gets the verdicts it gets without the block, the form
#      body diff is limited to code_matched (raw form bytes preserved), and no
#      report mentions a variable.
#  10. no ERROR in the passing run's log, no data race in any log.
#
# Uses ports 18931 (app) and 18932 (dependency) on 127.0.0.1. Env: RECORD_BIN
# and REPLAY_BIN. stop_pid stops this script's keploy processes by PID; the
# final check fails if app.py outlives keploy, and cleanup reaps any stray
# app.py for this port pair on exit.
set -uo pipefail

source "${GITHUB_WORKSPACE:-.}/.github/workflows/test_workflow_scripts/test-iid.sh" 2>/dev/null || true
# shellcheck source=sudo_env.sh
source "$(dirname "${BASH_SOURCE[0]}")/sudo_env.sh" || exit 1
sudo mkdir -p /root/.keploy && echo "ObjectID('123456789')" | sudo tee /root/.keploy/installation-id.yaml >/dev/null || true

RECORD_BIN="${RECORD_BIN:-keploy}"
REPLAY_BIN="${REPLAY_BIN:-$RECORD_BIN}"
WORK="$(mktemp -d)"
echo "work dir: $WORK"
cd "$WORK" || exit 1
APP=18931
DEP=18932
FAIL=0
fail() {
  echo "FAIL: $*"
  FAIL=$((FAIL + 1))
}

cat > dep.py <<'PY'
import http.server, json, socketserver, sys, urllib.parse
PORT = int(sys.argv[1]); orders = {}; users = {}; forms = {}
class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def _send(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code); self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
    def do_POST(self):
        raw = self.rfile.read(int(self.headers["Content-Length"]))
        if self.path == "/form-store":
            qs = urllib.parse.parse_qs(raw.decode("utf-8"), keep_blank_values=True, strict_parsing=True)
            code = qs["code"][0]; note = qs["note"][0]; tag = qs["tag"][0]
            forms[code] = {"note": note, "tag": tag}
            return self._send(201, {"code": code, "note": note, "tag": tag})
        o = json.loads(raw)
        if self.path == "/users":
            users[str(o["id"])] = o
            return self._send(201, {"id": o["id"], "name": o["name"]})
        orders[str(o["id"])] = o
        self._send(201, {"id": o["id"], "item": o["item"]})
    def do_GET(self):
        oid = self.path.rsplit("/", 1)[-1]
        if self.path.startswith("/users/"):
            if oid not in users: return self._send(404, {"error": "no such user"})
            return self._send(200, {"id": oid, "name": users[oid]["name"]})
        if oid not in orders: return self._send(404, {"error": "no such order"})
        o = orders[oid]; o["reads"] = o.get("reads", 0) + 1
        self._send(200, {"id": oid, "item": o["item"], "status": "new" if o["reads"] == 1 else "ready"})
    def log_message(self, *a): pass
socketserver.ThreadingTCPServer.allow_reuse_address = True
with socketserver.ThreadingTCPServer(("127.0.0.1", PORT), H) as s: s.serve_forever()
PY

cat > app.py <<'PY'
import http.server, json, secrets, socketserver, sys, urllib.error, urllib.parse, urllib.request
PORT = int(sys.argv[1]); DEP = "http://127.0.0.1:%s" % sys.argv[2]
# A regression to replay with. "wrong-read": the read-backs ask the dependency
# for another id than the one the create sent. "stale-read:<id>": they ask for
# <id> (the recorded one). "no-create": the create is never sent.
# "number-id": the create sends the id as a JSON number. "user-answer-other":
# the user create answers another id than the one it stored.
# "user-wrong-read": the user read-back asks the dependency for another id.
MODE = sys.argv[3] if len(sys.argv) > 3 else ""
def dep(method, path, obj=None):
    data = json.dumps(obj).encode() if obj is not None else None
    hdrs = {"Content-Type": "application/json"}
    r = urllib.request.Request(DEP + path, data=data, method=method, headers=hdrs)
    with urllib.request.urlopen(r, timeout=10) as resp: return json.loads(resp.read())
def dep_form(path, fields):
    data = urllib.parse.urlencode(fields).encode("utf-8")
    hdrs = {"Content-Type": "application/x-www-form-urlencoded"}
    r = urllib.request.Request(DEP + path, data=data, method="POST", headers=hdrs)
    with urllib.request.urlopen(r, timeout=10) as resp: return json.loads(resp.read())
class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def _send(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code); self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
    def do_GET(self):
        uid = self.path.rsplit("/", 1)[-1]
        asked = "u" + secrets.token_hex(6) if MODE == "user-wrong-read" else uid
        try:
            got = dep("GET", "/users/" + asked)
        except urllib.error.HTTPError as e:
            return self._send(502, {"error": "the dependency answered %d" % e.code})
        except Exception as e:
            return self._send(502, {"error": str(e)})
        self._send(200, {"id": got.get("id"), "name": got.get("name")})
    def do_POST(self):
        if self.path == "/form-submit":
            raw = self.rfile.read(int(self.headers.get("Content-Length") or 0)).decode("utf-8")
            qs = urllib.parse.parse_qs(raw, keep_blank_values=True, strict_parsing=True)
            note = qs["note"][0]; tag = qs["tag"][0]
            code = "f" + secrets.token_hex(6)
            try:
                saved = dep_form("/form-store", {"code": code, "note": note, "tag": tag})
            except Exception as e:
                return self._send(502, {"error": str(e)})
            return self._send(201, {"note": saved.get("note"), "tag": saved.get("tag"),
                                    "code_matched": saved.get("code") == code})
        if self.path == "/users":
            name = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}").get("name", "ann")
            uid = "u" + secrets.token_hex(6)  # a new id on every run
            try:
                dep("POST", "/users", {"id": uid, "name": name})
            except Exception as e:
                return self._send(502, {"error": str(e)})
            answered = "u" + secrets.token_hex(6) if MODE == "user-answer-other" else uid
            return self._send(201, {"id": answered, "name": name})
        item = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}").get("item", "pen")
        oid = "o" + secrets.token_hex(6)  # a new id on every run
        sent = int(oid[1:], 16) if MODE == "number-id" else oid
        asked = oid
        if MODE == "wrong-read": asked = "o" + secrets.token_hex(6)
        if MODE.startswith("stale-read:"): asked = MODE.split(":", 1)[1]
        try:
            made = {"id": oid} if MODE == "no-create" else dep("POST", "/orders", {"id": sent, "item": item})
            reads = [dep("GET", "/orders/" + asked) for _ in range(2)]
        except urllib.error.HTTPError as e:
            return self._send(502, {"error": "the dependency answered %d" % e.code})
        except Exception as e:
            return self._send(502, {"error": str(e)})
        self._send(201, {"item": item, "statuses": [r.get("status") for r in reads],
                         "created_same_id": made.get("id") == sent,
                         "read_same_id": all(r.get("id") == oid for r in reads)})
    def log_message(self, *a): pass
socketserver.ThreadingTCPServer.allow_reuse_address = True
with socketserver.ThreadingTCPServer(("127.0.0.1", PORT), H) as s: s.serve_forever()
PY

# declare.py MOCKS: writes the variables block on the recorded calls, as the
# learn step would: the create binds orderId where it sends it, each read-back
# uses it in its URL, and every answer names it. The recorded bytes are kept.
cat > declare.py <<'PY'
import re, sys
path = sys.argv[1]
docs = open(path).read().split("\n---\n")
out, binds, uses, users, forms, recorded = [], 0, 0, 0, 0, []
for d in docs:
    if not re.search(r"^kind: Http$", d, re.M):
        out.append(d); continue
    m = re.search(r"\n\s+method: (\w+)\n(?:.*\n)*?\s+url: (\S+)", d)
    if not m:
        out.append(d); continue
    method, url = m.group(1), m.group(2)
    if method == "POST" and url.endswith("/form-store"):
        rid = re.search(r'code=(f[0-9a-f]+)', d)
        rid = rid.group(1)
        d = d.rstrip("\n") + "\nvariables:\n    formCode:\n        recorded: %s\n        bind: body.code\n        answer:\n            - body.code\n" % rid
        forms += 1
    elif method == "POST" and url.endswith("/orders"):
        rid = re.search(r'\\"id\\": ?\\"(o[0-9a-f]+)\\"|"id": ?"(o[0-9a-f]+)"', d)
        rid = rid.group(1) or rid.group(2)
        d = d.rstrip("\n") + "\nvariables:\n    orderId:\n        recorded: %s\n        bind: body.id\n        answer:\n            - body.id\n" % rid
        binds += 1; recorded.append(rid)
    elif method == "POST" and url.endswith("/users"):
        rid = re.search(r'\\"id\\": ?\\"(u[0-9a-f]+)\\"|"id": ?"(u[0-9a-f]+)"', d)
        rid = rid.group(1) or rid.group(2)
        d = d.rstrip("\n") + "\nvariables:\n    id:\n        recorded: %s\n        bind: body.id\n        answer:\n            - body.id\n" % rid
        users += 1
    elif method == "GET" and "/users/" in url:
        rid = url.rsplit("/", 1)[-1]
        d = d.rstrip("\n") + "\nvariables:\n    id:\n        recorded: %s\n        use:\n            - url.path[1]\n        answer:\n            - body.id\n" % rid
        users += 1
    elif method == "GET" and "/orders/" in url:
        rid = url.rsplit("/", 1)[-1]
        d = d.rstrip("\n") + "\nvariables:\n    orderId:\n        recorded: %s\n        use:\n            - url.path[1]\n        answer:\n            - body.id\n" % rid
        uses += 1
    out.append(d)
if binds != 2 or uses != 4 or users != 2 or forms != 1:
    sys.exit("found %d creates, %d read-backs, %d user calls and %d form calls, want 2, 4, 2 and 1" % (binds, uses, users, forms))
open(path, "w").write("\n---\n".join(out))
print(recorded[0])
PY

listening() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
# wait_for_port PORT SECONDS: until something listens there; the bound is a
# safety net for a run that hangs.
wait_for_port() {
  local i
  for ((i = 0; i < $2 * 5; i++)); do
    listening "$1" && return 0
    sleep 0.2
  done
  echo "nothing listened on 127.0.0.1:$1 within $2s"
  return 1
}
test_files() { find keploy/test-set-0/tests -maxdepth 1 -name '*.yaml' -size +0c 2>/dev/null | wc -l; }
wait_for_tests() {
  local i
  for ((i = 0; i < 360 * 5; i++)); do
    [ "$(test_files)" -ge "$1" ] && return 0
    sleep 0.2
  done
  return 1
}
own() { sudo chown -R "$(id -u):$(id -g)" . 2>/dev/null || true; }
# stop_pid PID: stop a keploy this script started under sudo (PID is sudo's)
# by interrupting keploy itself, sudo's child, then wait up to 30s for it to
# exit (failing the lane if SIGKILL is needed). Other keploy processes on the
# host are left alone.
stop_pid() {
  local sudo_pid="$1" child i
  child="$(pgrep -P "$sudo_pid" 2>/dev/null | head -n1)"
  [ -n "$child" ] && sudo kill -INT "$child" 2>/dev/null
  for i in $(seq 1 30); do
    kill -0 "$sudo_pid" 2>/dev/null || break
    sleep 1
  done
  if kill -0 "$sudo_pid" 2>/dev/null; then
    fail "keploy did not exit within 30s of its interrupt: killed"
    [ -n "$child" ] && sudo kill -KILL "$child" 2>/dev/null
    sudo kill -KILL "$sudo_pid" 2>/dev/null
  fi
  wait "$sudo_pid" 2>/dev/null
}
newest_run() { ls -1d keploy/reports/test-run-* 2>/dev/null | sort -t- -k3 -n | tail -n1; }
REPORT() { echo "$(newest_run)/test-set-0-report.yaml"; }
set_status() { grep -m1 '^status:' "$(REPORT)" 2>/dev/null | awk '{print $2}'; }
# case_statuses: each test case of the newest report and its status, by test
# case (a test case's own status is the first status line of its block).
case_statuses() {
  awk '/^ *- kind:/{st=""} /^ *status:/{ if (st=="") st=$2 } /test_case_id:/{ print $2, st }' "$(REPORT)" 2>/dev/null | sort
}
# replay LOG MODE [VAR=VALUE...]: keploy test with the dependency down; RC is
# its exit code. A run that wrote no report of its own fails the script: every
# check after it would otherwise read the previous run's report.
replay() {
  local log="$1" mode="$2" before; shift 2
  before="$(newest_run)"
  sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$@" "$REPLAY_BIN" test -c "python3 app.py $APP $DEP${mode:+ $mode}" --delay 5 \
    --generateGithubActions=false --disable-tele >"$log.log" 2>&1 </dev/null
  RC=$?
  verify_ran "$(proven_of "$@")" "$log.log" || FAIL=$((FAIL + 1))
  own
  if [ "$(newest_run)" = "$before" ] || [ ! -f "$(REPORT)" ]; then
    fail "$log: keploy test wrote no report (exit $RC)"; tail -30 "$log.log"
  fi
}
test_status() {
  awk -v id="$1" '/^ *- kind:/{st=""} /^ *status:/{ if (st=="") st=$2 } /test_case_id:/{ if ($2==id) {print st; exit} }' "$(REPORT)"
}
expect_rc() { [ "$RC" = "$1" ] || fail "$2: keploy exited $RC, want $1"; }
expect_failed_with() { # STEP WHAT: the newest set failed, its report holding WHAT
  [ "$(set_status)" = FAILED ] || fail "$1: the set must fail (status: $(set_status))"
  grep -q -- "$2" "$(REPORT)" || { fail "$1: the report does not say: $2"; grep -nE 'match_phase|diff:|kind:' "$(REPORT)" | head -20; }
}

for p in "$APP" "$DEP"; do
  if listening "$p"; then echo "port $p is in use"; exit 1; fi
done
python3 dep.py "$DEP" >dep.log 2>&1 &
DEP_PID=$!
REC_PID=""
cleanup() {
  [ -n "$REC_PID" ] && stop_pid "$REC_PID"
  if [ -n "$DEP_PID" ]; then
    kill "$DEP_PID" 2>/dev/null || true
    wait "$DEP_PID" 2>/dev/null || true
    DEP_PID=""
  fi
  # Reap any stray app.py for this port pair after the explicit leak check
  # below (or on early abort) so a leftover server cannot block the next step.
  sudo pkill -TERM -f "app\.py $APP $DEP" 2>/dev/null || true
  for _ in $(seq 1 10); do
    pgrep -f "app\.py $APP $DEP" >/dev/null 2>&1 || break
    sleep 0.2
  done
  sudo pkill -KILL -f "app\.py $APP $DEP" 2>/dev/null || true
  if [ "$FAIL" -eq 0 ] && [ -n "${WORK:-}" ]; then
    cd / && sudo rm -rf "$WORK" 2>/dev/null || true
  fi
}
trap cleanup EXIT
wait_for_port "$DEP" 30 || { echo "FAIL: the dependency did not start"; exit 1; }

echo "== 1. record two creates =="
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" record -c "python3 app.py $APP $DEP" --generateGithubActions=false --disable-tele >record.log 2>&1 </dev/null &
REC_PID=$!
wait_for_port "$APP" 360 || { echo "FAIL: the app did not start under keploy record"; tail -30 record.log; exit 1; }
for item in pen book; do
  out="$(curl -s -XPOST "http://127.0.0.1:$APP/orders" -H 'Content-Type: application/json' -d "{\"item\":\"$item\"}")"
  echo "$out" | grep '"statuses": \["new", "ready"\]' >/dev/null && echo "$out" | grep '"read_same_id": true' >/dev/null ||
    fail "the create of $item answered '$out'"
done
user="$(curl -s -XPOST "http://127.0.0.1:$APP/users" -H 'Content-Type: application/json' -d '{"name":"ann"}')"
UID_REC="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["id"])' "$user" 2>/dev/null)"
[ -n "$UID_REC" ] || fail "the user create answered '$user'"
curl -s "http://127.0.0.1:$APP/users/$UID_REC" | grep "\"$UID_REC\"" >/dev/null || fail "the user read-back did not answer the id"
if [ "$RECORD_BIN" = "$REPLAY_BIN" ]; then
  form_out="$(curl -s -XPOST "http://127.0.0.1:$APP/form-submit" -H 'Content-Type: application/x-www-form-urlencoded' --data 'note=x%26y%3Dz+50%25+off&tag=a%2Bb')"
  echo "$form_out" | grep '"note": "x&y=z 50% off"' >/dev/null && echo "$form_out" | grep '"tag": "a+b"' >/dev/null && echo "$form_out" | grep '"code_matched": true' >/dev/null ||
    fail "the form submit answered '$form_out'"
else
  # Older released RECORD_BIN URL-decoded form bodies at capture; send a
  # decode-safe form payload in the record-latest/test-build compatibility lane.
  form_out="$(curl -s -XPOST "http://127.0.0.1:$APP/form-submit" -H 'Content-Type: application/x-www-form-urlencoded' --data 'note=alpha_note&tag=beta_tag')"
  echo "$form_out" | grep '"note": "alpha_note"' >/dev/null && echo "$form_out" | grep '"tag": "beta_tag"' >/dev/null && echo "$form_out" | grep '"code_matched": true' >/dev/null ||
    fail "the form submit answered '$form_out'"
fi
wait_for_tests 5 || fail "keploy record wrote $(test_files) test cases, want 5"
stop_pid "$REC_PID"; REC_PID=""; own
kill "$DEP_PID" 2>/dev/null; wait "$DEP_PID" 2>/dev/null; DEP_PID=""
[ "$(test_files)" -eq 5 ] || { fail "recorded $(test_files) test cases, want 5"; tail -30 record.log; exit 1; }
FORM_TC="$(grep -l 'url: .*/form-submit$' keploy/test-set-0/tests/*.yaml | head -n1)"
[ -n "$FORM_TC" ] || fail "no recorded form-submit test case found"
if [ "$RECORD_BIN" = "$REPLAY_BIN" ]; then
  grep -q 'note=x%26y%3Dz+50%25+off&tag=a%2Bb' "$FORM_TC" ||
    fail "recorded form test case did not preserve raw percent-encoded body: $(grep -m1 'body:' "$FORM_TC" 2>/dev/null)"
fi
MOCKS=keploy/test-set-0/mocks.yaml
[ "$(grep -c '^kind: Http$' "$MOCKS" 2>/dev/null)" -ge 9 ] || { fail "the nine dependency calls were not recorded as mocks"; tail -30 record.log; exit 1; }
cp -a keploy keploy.plain

echo "== 2. KEPLOY_PROVEN=1 keploy test without the variables: the set fails =="
replay plain "" KEPLOY_PROVEN=1
expect_rc 1 "step 2"
[ "$(set_status)" = FAILED ] || fail "without the variables the set must fail: the creates send new ids (status: $(set_status))"
grep -q 'variable_mismatch' "$(REPORT)" && fail "step 2: a variable was reported in a set that declares none"

echo "== 3. keploy templatize, then the variables on the mocks, as the learn step would =="
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" templatize --disable-tele >templatize.log 2>&1 </dev/null; own
UC="$(grep -l 'url: .*/users$' keploy/test-set-0/tests/*.yaml | head -n1)"
UR="$(grep -l 'url: .*/users/' keploy/test-set-0/tests/*.yaml | head -n1)"
grep -q '{{capture string .id}}' "$UC" 2>/dev/null || fail "templatize did not capture the user's id: $(grep -m1 'body:' "$UC" 2>/dev/null)"
grep -q 'url: .*/users/{{string .id}}' "$UR" 2>/dev/null || fail "templatize did not use the id in the read-back's URL"
REC_ID="$(python3 declare.py "$MOCKS")" || fail "could not write the variables block: $REC_ID"
cp "$MOCKS" mocks.declared.yaml

echo "== 4. KEPLOY_PROVEN=1 keploy test: the set passes =="
replay follow "" KEPLOY_PROVEN=1
expect_rc 0 "step 4"
[ "$(set_status)" = PASSED ] || { fail "with the variables the set must pass (status: $(set_status))"; grep -nE 'status:|match_phase|diff:|next_steps' "$(REPORT)" | head -40; tail -40 follow.log; }
cmp -s "$MOCKS" mocks.declared.yaml || fail "keploy test rewrote the mocks"
grep -q '^ *variables:$' "$(REPORT)" || fail "the report lists no variable the tests bound"
grep -A6 '^ *variables:$' "$(REPORT)" | grep 'given: true' >/dev/null || fail "the report does not list the id the read-back's request gave"
grep -q ' ERROR ' follow.log && { fail "the passing run logged an ERROR"; grep ' ERROR ' follow.log | head; }

echo "== 5. the app reads back another id: the set fails with the variable as evidence =="
replay wrong wrong-read KEPLOY_PROVEN=1
expect_rc 1 "step 5"
expect_failed_with "step 5" 'match_phase: variable_mismatch'
expect_failed_with "step 5" 'kind: variable'
expect_failed_with "step 5" 'orderId'
expect_failed_with "step 5" 'url.path\[1\]'

echo "== 6. the app reads back the recorded id: the set fails =="
replay stale "stale-read:$REC_ID" KEPLOY_PROVEN=1
expect_rc 1 "step 6"
expect_failed_with "step 6" "actual: $REC_ID"

echo "== 7. the app reads back without creating: the set fails, used before bound =="
replay nocreate no-create KEPLOY_PROVEN=1
expect_rc 1 "step 7"
expect_failed_with "step 7" 'before the call that binds it'

echo "== 8. the app sends the id as a number: the set fails, another JSON type =="
replay numberid number-id KEPLOY_PROVEN=1
expect_rc 1 "step 8"
expect_failed_with "step 8" 'another JSON type'

UCN="$(basename "$UC" .yaml)"; URN="$(basename "$UR" .yaml)"
echo "== 8b. the user create answers another id than it stored: the create fails =="
replay useranswer user-answer-other KEPLOY_PROVEN=1
expect_rc 1 "step 8b"
[ "$(test_status "$UCN")" = FAILED ] || fail "step 8b: the user create must fail (status: $(test_status "$UCN"))"
grep -q 'as id to its dependency' "$(REPORT)" || { fail "step 8b: the report does not say the app answered another id than it sent its dependency"; grep -n -A3 'template_failures' "$(REPORT)" | head; }
sed 's/\x1b\[[0-9;]*m//g' useranswer.log | grep "\"testcase id\": \"$UCN\".*\"passed\": \"false\"" >/dev/null || fail "step 8b: the log does not say the create failed"

echo "== 8c. the user read-back asks its dependency for another id: the read-back fails =="
replay userread user-wrong-read KEPLOY_PROVEN=1
expect_rc 1 "step 8c"
[ "$(test_status "$URN")" = FAILED ] || fail "step 8c: the read-back must fail (status: $(test_status "$URN"))"
grep -q "taken at test case $URN request" "$(REPORT)" || { fail "step 8c: the report does not say the id was taken at the test case's request"; grep -nE 'diff:' "$(REPORT)" | head; }

echo "== 9. default mode (KEPLOY_PROVEN unset): exact matching follows the variables =="
replay default ""
expect_rc 0 "step 9 (default)"
[ "$(set_status)" = PASSED ] || { fail "step 9 (default): with exact matching on by default the set must pass (status: $(set_status))"; grep -nE 'status:|match_phase|diff:|next_steps' "$(REPORT)" | head -40; tail -40 default.log; }
cmp -s "$MOCKS" mocks.declared.yaml || fail "step 9 (default): keploy test rewrote the mocks"
grep -q '^ *variables:$' "$(REPORT)" || fail "step 9 (default): the report lists no variable the tests bound"

echo "== 9b. opt-out (KEPLOY_STRICT_MOCK_WINDOW=0): the block is not read =="
replay off "" KEPLOY_STRICT_MOCK_WINDOW=0
OFF="$(case_statuses)"
[ "$(echo "$OFF" | grep -c .)" -eq 5 ] || fail "opt-out: the report holds $(echo "$OFF" | grep -c .) test cases, want 5"
grep -q 'variable_mismatch\|kind: variable\|^ *variables:$' "$(REPORT)" && fail "opt-out: a report mentions a variable"
FTN="$(basename "$FORM_TC" .yaml)"
python3 - "$(REPORT)" "$FTN" <<'PY' || fail "opt-out: $FTN body diff was not limited to code_matched (form bytes corrupted?)"
import json, re, sys

text = open(sys.argv[1], encoding="utf-8").read()
tc_id = sys.argv[2]
# Split report entries at each test entry ("- kind: ...") using stdlib only.
blocks = re.split(r"(?m)^(?=[ \t]*- kind:)", text)
tc_block = next((b for b in blocks if re.search(rf"(?m)^\s*test_case_id:\s*['\"]?{re.escape(tc_id)}['\"]?\s*$", b)), None)
assert tc_block is not None, f"missing {tc_id} in report"

def yaml_section(block, key):
    lines = block.splitlines()
    for i, line in enumerate(lines):
        m = re.match(rf"^([ \t]*){re.escape(key)}:[ \t]*$", line)
        if not m:
            continue
        base = len(m.group(1))
        out = []
        for sub in lines[i + 1 :]:
            if not sub.strip():
                out.append(sub)
                continue
            if len(sub) - len(sub.lstrip(" \t")) <= base:
                break
            out.append(sub)
        return "\n".join(out)
    return None

sc_sec = yaml_section(tc_block, "status_code")
if sc_sec is not None:
    assert "normal: false" not in sc_sec, f"status_code diff in {tc_id}: {sc_sec}"
body_sec = yaml_section(tc_block, "body_result")
assert body_sec is not None, f"missing body_result in {tc_id}"
assert "normal: false" in body_sec, "expected code_matched body diff with KEPLOY_STRICT_MOCK_WINDOW=0"

def extract_json_field(sec, key):
    # YAML may serialize the JSON string as single-quoted, double-quoted, bare, or block scalar (| / |-).
    lines = sec.splitlines()
    for i, line in enumerate(lines):
        m = re.match(rf"^([ \t]*)(?:-\s+)?{re.escape(key)}:[ \t]*(.*)$", line)
        if not m:
            continue
        base = len(m.group(1))
        raw = m.group(2).strip()
        if raw in ("|", "|-", "|+", ">", ">-", ">+"):
            chunk = []
            for sub in lines[i + 1 :]:
                if not sub.strip():
                    continue
                if len(sub) - len(sub.lstrip(" \t")) <= base:
                    break
                chunk.append(sub.strip())
            raw = "".join(chunk)
        elif raw.startswith("'") and raw.endswith("'"):
            raw = raw[1:-1].replace("''", "'")
        elif raw.startswith('"') and raw.endswith('"'):
            raw = json.loads(raw)
        return json.loads(raw)
    raise AssertionError(f"missing {key} in body_result: {sec}")

exp = extract_json_field(body_sec, "expected")
act = extract_json_field(body_sec, "actual")
assert exp["note"] == act["note"], f"note drifted: {exp} vs {act}"
assert exp["tag"] == act["tag"], f"tag drifted: {exp} vs {act}"
assert exp["code_matched"] is True and act["code_matched"] is False, f"unexpected code_matched: {exp} vs {act}"
PY
cp keploy.plain/test-set-0/mocks.yaml "$MOCKS"
replay offplain "" KEPLOY_STRICT_MOCK_WINDOW=0
OFFPLAIN="$(case_statuses)"
[ "$OFF" = "$OFFPLAIN" ] || fail "opt-out: the verdicts with the block ($OFF) differ from those without it ($OFFPLAIN)"

echo "== 10. no data race =="
for f in record.log plain.log follow.log wrong.log stale.log nocreate.log numberid.log useranswer.log userread.log default.log off.log offplain.log; do
  grep -q 'WARNING: DATA RACE' "$f" 2>/dev/null && fail "data race in $f"
done

# keploy stops the app it started: one that outlives the last replay is its
# fault, and cleanup, which ends it, must not hide it.
LEFT="$(pgrep -af "^python3 app\.py $APP $DEP")" && fail "the app outlived keploy: $LEFT"

if [ "$FAIL" -ne 0 ]; then
  echo "VARIABLES E2E: FAILED ($FAIL)"
  exit 1
fi
echo "VARIABLES E2E: PASSED"
