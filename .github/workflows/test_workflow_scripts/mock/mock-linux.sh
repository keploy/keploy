#!/usr/bin/env bash
# Self-contained e2e for `keploy mock record|replay` — Keploy as a mocking
# framework for a user's own test runner. Needs no external sample repo: it
# embeds a tiny HTTP dependency and a pytest suite, records the dependency
# calls, then replays them with the dependency STOPPED and asserts the runner
# still passes and the exit code is propagated.
#
# Both ways. Steps 1-5 run without the proven switch: the record and replay
# today's users run, on their default (the flip deletes them with the switch,
# as this build refuses every replay under it). Steps 6-9 run under
# KEPLOY_PROVEN=1, which the flip makes the default: the record keeps each
# test's mocks and begin under the test's ID, and this build, which does not
# judge each test (keploy enterprise does), refuses the replay before it runs
# the test command; a TLS client's hang-ups are charged only for a process
# that sends no call through keploy's certificate in the same test; a client
# that hangs up on a quiet answer from an app the test command
# started ends its call, and its test's end does not wait on it. The
# suite's harness speaks scope protocol v1 both ways (keploy_v1.py,
# conftest_v1.py); without the switch it sends no pid, as a suite that
# marks no suite and no app start must (a replay refuses a test begun with a
# pid without the marks: mock-parallel-linux.sh), so each test narrows the
# one pid-less scope in turn.
# MOCK_LANE_SWITCH (lane_switch.sh) picks the half a run runs; CI runs each in
# a job of its own.
#
# Env: RECORD_BIN / REPLAY_BIN (the keploy binaries under test), set by the
# .github/actions/download-binary composite action, as in the other lang scripts.
set -uo pipefail

source "${GITHUB_WORKSPACE:-.}/.github/workflows/test_workflow_scripts/test-iid.sh" 2>/dev/null || true
# shellcheck source=../sudo_env.sh
source "$(dirname "${BASH_SOURCE[0]}")/../sudo_env.sh" || exit 1
# http_mocks_only: the mocks a record kept are the suite's own calls by kind.
source "${GITHUB_WORKSPACE:-.}/.github/workflows/test_workflow_scripts/mock-kinds.sh" || exit 1
# root also needs an installation-id so the sudo'd agent doesn't prompt
sudo mkdir -p /root/.keploy && echo "ObjectID('123456789')" | sudo tee /root/.keploy/installation-id.yaml >/dev/null || true

# Ensure pytest is importable by the same interpreter `python3 -m pytest` uses.
# setup-python provides python3 but not pytest; install it once (idempotent).
if ! python3 -c "import pytest" 2>/dev/null; then
  # Keep everything on the SAME python3 the test command uses: ensurepip
  # guarantees that interpreter has pip, then install pytest into it. (No
  # cross-interpreter `pip3` fallback, which could land pytest where
  # `python3 -m pytest` can't import it.)
  python3 -m ensurepip --default-pip >/dev/null 2>&1 || true
  python3 -m pip install --quiet --disable-pip-version-check pytest
fi
# pytest-cov writes the coverage report step 4 reads back through keploy.
if ! python3 -c "import pytest_cov" 2>/dev/null; then
  python3 -m pip install --quiet --disable-pip-version-check pytest-cov
fi

# This lane's directory: the shared harness (keploy_v1.py, conftest_v1.py).
# shellcheck source-path=SCRIPTDIR
MOCK_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RECORD_BIN="${RECORD_BIN:-keploy}"
REPLAY_BIN="${REPLAY_BIN:-keploy}"
WORK="$(mktemp -d)"
cd "$WORK"
PORT=18999
FAIL=0

cat > depserver.py <<'PY'
import http.server, json, socketserver, sys
PORT=int(sys.argv[1]); c={'n':0}
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        c['n']+=1
        body=json.dumps({"path":self.path,"counter":c['n']}).encode()
        self.send_response(200); self.send_header("Content-Type","application/json")
        self.send_header("Content-Length",str(len(body))); self.end_headers(); self.wfile.write(body)
    def log_message(self,*a): pass
socketserver.TCPServer.allow_reuse_address=True
with socketserver.TCPServer(("127.0.0.1",PORT),H) as s:
    print("ready", flush=True)
    s.serve_forever()
PY

# The test harness: keploy's scope protocol v1 (claim the run, then begin each
# test with its file and canSkip, and end it with its outcome), failing a test
# on any answer it cannot trust. An agent without the proven switch has no
# claim route; the harness then speaks the scope API as it was (keploy_v1.py).
# A lane that could not load it would skip both halves and pass: fail instead.
# shellcheck source=lane_switch.sh
if ! source "$MOCK_DIR/lane_switch.sh" || ! declare -F half >/dev/null; then
  echo "FAIL: could not load lane_switch.sh from $MOCK_DIR"
  exit 1
fi
cp "$MOCK_DIR/keploy_v1.py" keploy_v1.py || { echo "FAIL: no keploy_v1.py beside this lane, in $MOCK_DIR"; exit 1; }
cp "$MOCK_DIR/conftest_v1.py" conftest.py || { echo "FAIL: no conftest_v1.py beside this lane, in $MOCK_DIR"; exit 1; }

# outcome_of NAME [SET]: the verdict the last replay of SET (e2e unless
# given) gives a test (per-test file).
outcome_of() {
  python3 - "$1" "${2:-e2e}" <<'PY'
import re, sys
try:
    t = open("keploy/%s/last-replay-tests.yaml" % sys.argv[2]).read()
except FileNotFoundError:
    t = ""
m = re.search(r"- name: " + re.escape(sys.argv[1]) + r"\n((?:\s+\w+: .*\n)*)", t)
o = re.search(r"outcome: (\w+)", m.group(1)) if m else None
print(o.group(1) if o else "none")
PY
}

# The code under test, as its own module so step 4 can measure its coverage.
# never_called() is the part no test reaches.
cat > client.py <<PY
import json, urllib.request
BASE = "http://127.0.0.1:$PORT"
def get(p):
    with urllib.request.urlopen(BASE + p, timeout=5) as r:
        return json.load(r)
def never_called(x):
    if x:
        return "a"
    return "b"
PY

cat > test_api.py <<PY
from client import get
def test_users():  assert get("/users?id=1")["path"]=="/users?id=1"
def test_items():  assert get("/items/42")["path"]=="/items/42"
def test_health(): assert get("/health")["path"]=="/health"
PY

# start_dep: starts the dependency and waits for its ready line (depserver.py
# prints it after binding). stop_dep stops it by its pid and waits for it to
# go, so the replays after it reach no dependency.
DEP_PID=""
trap '[ -z "$DEP_PID" ] || { kill "$DEP_PID" 2>/dev/null; wait "$DEP_PID" 2>/dev/null; }' EXIT
start_dep() {
  : > dep.log
  python3 depserver.py "$PORT" >dep.log 2>&1 &
  DEP_PID=$!
  until grep -qx ready dep.log 2>/dev/null; do
    kill -0 "$DEP_PID" 2>/dev/null || { echo "FAIL: the dependency exited before it listened"; cat dep.log; exit 1; }
    sleep 0.1
  done
}
stop_dep() { kill "$DEP_PID" 2>/dev/null; wait "$DEP_PID" 2>/dev/null; DEP_PID=""; }

if half off; then
echo "== 1. record dependency calls =="
start_dep
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" mock record -c "python3 -m pytest -q -p no:cacheprovider test_api.py" --name e2e --disable-tele 2>&1 | tee rec.log
stop_dep
# One Http mock a test, its call to the dependency, and no other: client.py
# calls it at an IP address, so the suite makes no DNS query on any runner.
MOCKS=$(http_mocks_only keploy/e2e/mocks.yaml 3) || { echo "FAIL: expected 3 Http mocks and no other, got $MOCKS"; FAIL=1; }
echo "recorded mocks: $MOCKS"
[ -f keploy/e2e/mappings.yaml ] || { echo "FAIL: per-test mappings.yaml not written"; FAIL=1; }
# Begins are kept only under the switch (step 6).
grep -qE '^\s+at: ' keploy/e2e/mappings.yaml && { echo "FAIL: a record without the proven switch wrote test begins"; FAIL=1; }

echo "== 2. replay with the dependency STOPPED (must serve from mocks) =="
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider test_api.py" --name e2e --disable-tele 2>&1 | tee rep.log
RC=${PIPESTATUS[0]}
echo "replay exit=$RC"
[ "$RC" -eq 0 ] || { echo "FAIL: replay should pass entirely from mocks (exit 0), got $RC"; FAIL=1; }
grep -q "3 passed" rep.log || { echo "FAIL: pytest did not report 3 passed under replay"; FAIL=1; }

echo "== 2b. the replay left a receipt: local, git-ignored, and it says what was proven =="
# keploy mock status, the editor and an agent all read the verdict from here.
R=keploy/e2e/last-replay.yaml
if [ ! -f "$R" ]; then
  echo "FAIL: replay wrote no receipt at $R"; FAIL=1
else
  cat "$R"
  grep -qx 'exitCode: 0' "$R" || { echo "FAIL: receipt exitCode is not 0 for a passing replay"; FAIL=1; }
  grep -qx 'onMiss: fail' "$R" || { echo "FAIL: receipt does not record --on-miss fail"; FAIL=1; }
  grep -qx 'missed: 0' "$R"   || { echo "FAIL: receipt does not record zero misses"; FAIL=1; }
  grep -qE '^mocksDigest: [0-9a-f]{64}$' "$R" || { echo "FAIL: receipt has no digest of the recording it replayed"; FAIL=1; }
  grep -qx 'isolated: true' "$R" || { echo "FAIL: receipt does not record the proven isolation"; FAIL=1; }
  grep -qx 'runnerExitCode: 0' "$R" || { echo "FAIL: receipt does not record the test command's own exit"; FAIL=1; }
  # Ownership is deliberately NOT asserted here: main.go chowns keploy/ back to
  # $SUDO_USER after every mock command, so this would pass even if the
  # receipt's own fchown were deleted. The unit tests cover that write.
fi
grep -qxF '/*/last-replay.yaml' keploy/.gitignore || { echo "FAIL: keploy/.gitignore does not ignore the receipt"; FAIL=1; }

# The receipt must agree with the exit the shell saw, on EVERY run -- the green
# path is the one place where a flat exitCode happens to be right.
check_receipt_exit() {
  want="$1"
  got=$(sed -n 's/^exitCode: //p' keploy/e2e/last-replay.yaml)
  [ "$got" = "$want" ] || { echo "FAIL: receipt says exitCode $got, the shell saw $want"; FAIL=1; }
}
check_receipt_exit 0

echo "== 2a. the replay records each test's own verdict =="
for t in test_users test_items test_health; do
  got=$(outcome_of "$t")
  [ "$got" = "passed" ] || { echo "FAIL: the replay gives $t the verdict '$got', want passed"; FAIL=1; }
done
grep -qx '    passed: 3' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt does not count 3 passed tests"; FAIL=1; }
grep -qxF '/*/last-replay-tests.yaml' keploy/.gitignore || { echo "FAIL: keploy/.gitignore does not ignore the per-test results"; FAIL=1; }

echo "== 2b'. a replay that runs only some tests skips the rest and says so =="
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider -rs test_api.py" --name e2e --run-only test_users --disable-tele 2>&1 | tee gated.log
RC=${PIPESTATUS[0]}
[ "$RC" -eq 0 ] || { echo "FAIL: a gated replay whose run tests pass should exit 0, got $RC"; FAIL=1; }
grep -q "1 passed, 2 skipped" gated.log || { echo "FAIL: pytest did not skip the two gated tests"; FAIL=1; }
# pytest's own skip line (the CLI also logs the reason, so match pytest's).
grep -qE 'SKIPPED \[[0-9]+\] [^ ]+: not in --run-only' gated.log || { echo "FAIL: pytest did not skip with the gate's reason"; FAIL=1; }
grep -q '^    gateNote:' keploy/e2e/last-replay.yaml && { echo "FAIL: the receipt says the gate did not hold, though the harness skipped"; FAIL=1; }
for t in test_items test_health; do
  got=$(outcome_of "$t")
  [ "$got" = "gated" ] || { echo "FAIL: the replay gives gated $t the verdict '$got', want gated"; FAIL=1; }
done
[ "$(outcome_of test_users)" = "passed" ] || { echo "FAIL: the test the gate ran is not recorded as passed"; FAIL=1; }
grep -qx '    gated: 2' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt does not count 2 gated tests"; FAIL=1; }
grep -qx '    gateReason: not in --run-only' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt does not say why tests were gated"; FAIL=1; }

echo "== 2b''. a harness that cannot skip runs every test, and the replay says so =="
sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_E2E_NO_SKIP=1 "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider test_api.py" --name e2e --run-only test_users --disable-tele 2>&1 | tee ungated.log
grep -q "3 passed" ungated.log || { echo "FAIL: a harness that cannot skip should have run all 3 tests"; FAIL=1; }
grep -q "asked to run only some tests, and did not" ungated.log || { echo "FAIL: keploy did not say the run was not the subset asked for"; FAIL=1; }
grep -qx '    ungated: 2' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt does not count the 2 tests that ran outside the run list"; FAIL=1; }
grep -q '^    gateNote: ' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt does not say the gate did not hold"; FAIL=1; }

echo "== 2c. a replay that lets calls reach real services proves nothing =="
# --on-miss passthrough: any call the recording lacks goes to the real
# dependency, so whatever the tests say, the run did not prove isolation.
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider test_api.py" --name e2e --on-miss passthrough --disable-tele 2>&1 | tee passthrough.log
grep -qx 'isolated: false' keploy/e2e/last-replay.yaml || { echo "FAIL: a passthrough replay claims isolation"; FAIL=1; }
grep -q "did not prove the tests run with the dependencies off" passthrough.log || { echo "FAIL: the passthrough run did not say what it failed to prove"; FAIL=1; }
# ...and the next proven replay puts the verdict back.
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider test_api.py" --name e2e --on-miss fail --disable-tele >/dev/null 2>&1
grep -qx 'isolated: true' keploy/e2e/last-replay.yaml || { echo "FAIL: a proven replay did not restore the verdict"; FAIL=1; }

echo "== 2d. a replay that serves NONE of the recorded calls verified nothing =="
# A passing runner that exercises none of the recording is the H2 false pass:
# nothing was served from the mocks, so a green exit would vouch for a run that
# proved nothing. test_noop makes no dependency call, so loaded=3 / consumed=0.
cat > test_noop.py <<PY
def test_noop(): assert True
PY
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider test_noop.py" --name e2e --disable-tele 2>&1 | tee nothing.log
RC=${PIPESTATUS[0]}
echo "nothing-served replay exit=$RC"
[ "$RC" -ne 0 ] || { echo "FAIL: a replay that served no recorded call must exit non-zero (nothing verified)"; FAIL=1; }
check_receipt_exit "$RC"
grep -qx 'failedBy: nothing-verified' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt does not say the run verified nothing"; FAIL=1; }
grep -qx 'consumed: 0' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt does not record zero consumed"; FAIL=1; }
grep -q "verified nothing" nothing.log || { echo "FAIL: keploy did not say the run verified nothing"; FAIL=1; }
# A genuine proof (passed, no miss) must still exit 0: 'nothing verified' must
# not fire when a recorded call WAS served, or it would fail every real pass.
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider test_api.py" --name e2e --on-miss fail --disable-tele >/dev/null 2>&1
RC=$?
[ "$RC" -eq 0 ] || { echo "FAIL: a replay that served the recorded calls must still pass, got $RC"; FAIL=1; }

echo "== 2e. --on-miss record over a gob set keeps the recorded calls and adds the captured one =="
# The gob writer used to truncate the set it added to: the replay said it had
# appended the call, exited 0, and left an empty mocks.gob that no longer loads.
cat > test_new.py <<PY
from client import get
def test_new(): assert get("/new/7")["path"]=="/new/7"
PY
start_dep
sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_MOCK_FORMAT=gob "$RECORD_BIN" mock record -c "python3 -m pytest -q -p no:cacheprovider test_api.py" --name e2e-gob --disable-tele 2>&1 | tee rec-gob.log
RC=${PIPESTATUS[0]}
[ "$RC" -eq 0 ] || { echo "FAIL: the gob record should pass (exit 0), got $RC"; FAIL=1; }
sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_MOCK_FORMAT=gob "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider test_api.py test_new.py" --name e2e-gob --on-miss record --disable-tele 2>&1 | tee onmiss-gob.log
RC=${PIPESTATUS[0]}
stop_dep
[ "$RC" -eq 0 ] || { echo "FAIL: --on-miss record that added the captured call should pass (exit 0), got $RC"; FAIL=1; }
grep -q "appended new dependency calls" onmiss-gob.log || { echo "FAIL: --on-miss record did not add the captured call to the gob set"; FAIL=1; }
sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_MOCK_FORMAT=gob "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider test_api.py test_new.py" --name e2e-gob --on-miss fail --disable-tele 2>&1 | tee rep-gob.log
RC=${PIPESTATUS[0]}
[ "$RC" -eq 0 ] && grep -q "4 passed" rep-gob.log ||
  { echo "FAIL: the gob set should serve the 3 recorded calls and the captured one (exit 0, 4 passed), got $RC"; FAIL=1; }
grep -qx 'loaded: 4' keploy/e2e-gob/last-replay.yaml ||
  { echo "FAIL: want the gob set to hold 4 mocks, the receipt says: $(grep '^loaded:' keploy/e2e-gob/last-replay.yaml)"; FAIL=1; }
[ -s keploy/e2e-gob/mocks.gob ] && [ ! -e keploy/e2e-gob/mocks.yaml ] ||
  { echo "FAIL: want the set in one mocks.gob, got: $(ls keploy/e2e-gob)"; FAIL=1; }

echo "== 2f. --on-miss record that cannot add the captured call fails the run =="
# A set with a mocks.gob and a mocks.yaml (an older keploy's --on-miss record
# left such sets) is refused, naming both files: the run used to exit 0, and a
# CI job that ran it to grow the set went green while the set did not grow.
sudo cp -r keploy/e2e-gob keploy/e2e-mixed && sudo cp keploy/e2e/mocks.yaml keploy/e2e-mixed/mocks.yaml
sudo cp keploy/e2e-mixed/mocks.gob mixed-before.gob && sudo cp keploy/e2e-mixed/mocks.yaml mixed-before.yaml
cat > test_new2.py <<PY
from client import get
def test_new2(): assert get("/fresh/8")["path"]=="/fresh/8"
PY
start_dep
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider test_api.py test_new2.py" --name e2e-mixed --on-miss record --disable-tele 2>&1 | tee onmiss-mixed.log
RC=${PIPESTATUS[0]}
stop_dep
grep -q "4 passed" onmiss-mixed.log || { echo "FAIL: the tests should pass (4 passed), so that the run fails on the refused call alone"; FAIL=1; }
[ "$RC" -ne 0 ] && grep -qx 'failedBy: keploy' keploy/e2e-mixed/last-replay.yaml ||
  { echo "FAIL: --on-miss record whose captured call the set refused should fail the run as keploy's, got exit $RC, receipt $(grep '^failedBy:' keploy/e2e-mixed/last-replay.yaml)"; FAIL=1; }
grep -q "e2e-mixed/mocks.gob and .*e2e-mixed/mocks.yaml" onmiss-mixed.log || { echo "FAIL: the refusal should name both of the set's mock files"; FAIL=1; }
! grep -q "appended new dependency calls" onmiss-mixed.log || { echo "FAIL: a refused call was said to be appended"; FAIL=1; }
sudo cmp -s mixed-before.gob keploy/e2e-mixed/mocks.gob && sudo cmp -s mixed-before.yaml keploy/e2e-mixed/mocks.yaml ||
  { echo "FAIL: a refused set's mock files changed"; FAIL=1; }

echo "== 3. exit-code propagation: a failing runner must fail keploy =="
cat > test_fail.py <<PY
def test_boom(): assert False
PY
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider test_fail.py" --name e2e --disable-tele >/dev/null 2>&1
RC=$?
echo "failing-runner replay exit=$RC"
[ "$RC" -ne 0 ] || { echo "FAIL: a failing runner must make keploy exit non-zero"; FAIL=1; }
check_receipt_exit "$RC"
grep -qx 'failedBy: runner' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt does not say the tests were what failed"; FAIL=1; }
got=$(outcome_of test_boom)
[ "$got" = "failed" ] || { echo "FAIL: the receipt gives the failing test_boom the verdict '$got', want failed"; FAIL=1; }

echo "== 4. offline coverage and the --min-coverage gate =="
# The same suite, with pytest-cov writing coverage.xml. The dependency is still
# stopped, so this is the coverage of a run with every call replayed.
COV_CMD="python3 -m pytest -q -p no:cacheprovider --cov=client --cov-report=xml test_api.py"
rm -f coverage.xml
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "$COV_CMD" --name e2e --min-coverage 50 --disable-tele 2>&1 | tee cov-pass.log
RC=${PIPESTATUS[0]}
[ "$RC" -eq 0 ] || { echo "FAIL: replay above the coverage floor should pass, got $RC"; FAIL=1; }
grep -q "offline coverage" cov-pass.log || { echo "FAIL: keploy did not report offline coverage"; FAIL=1; }
# The receipt must carry the runner's own numbers, not keploy's guess.
WANT_COV=$(python3 -c "import xml.etree.ElementTree as E; r=E.parse('coverage.xml').getroot(); print(r.get('lines-covered'), r.get('lines-valid'))")
GOT_COV=$(python3 - <<'PY'
import re
t = open("keploy/e2e/last-replay.yaml").read()
c = re.search(r"^    covered: (\d+)$", t, re.M); n = re.search(r"^    total: (\d+)$", t, re.M)
print(c.group(1) if c else "?", n.group(1) if n else "?")
PY
)
echo "coverage.xml: $WANT_COV, receipt: $GOT_COV"
[ "$WANT_COV" = "$GOT_COV" ] || { echo "FAIL: receipt coverage ($GOT_COV) is not the runner's ($WANT_COV)"; FAIL=1; }

sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "$COV_CMD" --name e2e --min-coverage 95 --disable-tele 2>&1 | tee cov-fail.log
RC=${PIPESTATUS[0]}
[ "$RC" -ne 0 ] || { echo "FAIL: replay below the coverage floor must fail"; FAIL=1; }
grep -q "less of the code than the floor" cov-fail.log || { echo "FAIL: the floor failure was not explained"; FAIL=1; }
check_receipt_exit "$RC"
# Below the floor is not a failing test, and not a lost proof.
grep -qx 'failedBy: min-coverage' keploy/e2e/last-replay.yaml || { echo "FAIL: the receipt does not say the FLOOR failed the run"; FAIL=1; }
grep -qx 'isolated: true' keploy/e2e/last-replay.yaml || { echo "FAIL: a coverage failure threw away the proven isolation"; FAIL=1; }
grep -qx 'runnerExitCode: 0' keploy/e2e/last-replay.yaml || { echo "FAIL: a coverage failure was recorded as the tests failing"; FAIL=1; }

# A report the command does not name and keploy does not guess: only
# --coverage-report finds it. coverage.py writes it where .coveragerc says.
mkdir -p reports
cat > .coveragerc <<'CFG'
[xml]
output = reports/offline.xml
CFG
OUT_CMD="python3 -m pytest -q -p no:cacheprovider --cov=client --cov-report=xml test_api.py"
rm -f coverage.xml reports/offline.xml
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "$OUT_CMD" --name e2e --min-coverage 50 --disable-tele 2>&1 | tee cov-elsewhere.log
RC=${PIPESTATUS[0]}
[ "$RC" -ne 0 ] || { echo "FAIL: a report keploy cannot find must fail --min-coverage, not pass unmeasured"; FAIL=1; }
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "$OUT_CMD" --name e2e --coverage-report reports/offline.xml --min-coverage 50 --disable-tele 2>&1 | tee cov-named.log
RC=${PIPESTATUS[0]}
[ "$RC" -eq 0 ] || { echo "FAIL: --coverage-report did not find the report it was given, got $RC"; FAIL=1; }
grep -q "offline coverage" cov-named.log || { echo "FAIL: the named report was not reported as offline coverage"; FAIL=1; }
rm -f .coveragerc

# No report is not a pass: a floor that cannot measure must not let the run through.
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider test_api.py" --name e2e --min-coverage 10 --disable-tele 2>&1 | tee cov-none.log
RC=${PIPESTATUS[0]}
[ "$RC" -ne 0 ] || { echo "FAIL: --min-coverage with no coverage report must fail"; FAIL=1; }
grep -q "no coverage report to check" cov-none.log || { echo "FAIL: the missing report was not explained"; FAIL=1; }

echo "== 5. a suite that calls its own in-process server: said once, then counted =="
# test_self.py's test makes 5 requests, each to a server it starts in-process
# on a new port, as supertest's request(app) does: self-calls, which keploy
# passes through to that real handler. The run's first is logged at INFO, the
# rest at Debug, and their count when the run ends; one INFO line per
# connection would flood the log.
cat > test_self.py <<'PY'
import http.server, json, socketserver, threading, urllib.request
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = json.dumps({"path": self.path}).encode()
        self.send_response(200); self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
    def log_message(self, *a): pass
def own_server(path):
    # TCPServer, not HTTPServer: no name lookup while keploy answers DNS.
    # The timeout and the daemon thread let a self-call keploy does not pass
    # through fail the test instead of hanging the run.
    s = socketserver.TCPServer(("127.0.0.1", 0), H)
    s.timeout = 5
    t = threading.Thread(target=s.handle_request, daemon=True); t.start()
    try:
        with urllib.request.urlopen(f"http://127.0.0.1:{s.server_address[1]}{path}", timeout=5) as r:
            return json.load(r)
    finally:
        t.join(6); s.server_close()
def test_self_calls():
    for i in range(5):
        assert own_server(f"/self/{i}")["path"] == f"/self/{i}"
PY
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider test_api.py test_self.py" --name e2e --disable-tele 2>&1 | tee self.log
RC=${PIPESTATUS[0]}
[ "$RC" -eq 0 ] && grep -q "4 passed" self.log || { echo "FAIL: the suite with self-calls should pass (exit 0, 4 passed), got $RC"; FAIL=1; }
SAID=$(grep -c "INFO.*self-call passed through to the run's own listener" self.log)
[ "$SAID" -eq 1 ] || { echo "FAIL: 5 self-calls were said at INFO $SAID times, want once"; FAIL=1; }
grep -qE "self-calls passed through to the run's own listeners.*\"calls\": 5" self.log ||
  { echo "FAIL: the run's 5 self-calls were not counted when it ended"; FAIL=1; }

fi

if half on; then
echo "== 6. under the proven switch, a record keeps when each test began =="
# The agent moves the run's clock to each test's recorded begin while the test
# is open (design v14 §3.4); a build that freezes the clock does the moving.
# Under the switch a replay needs a build that judges each test (keploy
# enterprise), so here the begins are checked on disk; the enterprise UM lane
# (mock-local-loop-e2e) replays them on a frozen clock.
start_dep
sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_PROVEN=1 "$RECORD_BIN" mock record -c "python3 -m pytest -q -p no:cacheprovider test_api.py" --name e2e-proven --disable-tele 2>&1 | tee rec-proven.log
RC=${PIPESTATUS[0]}
verify_ran 1 rec-proven.log || FAIL=1
stop_dep
[ "$RC" -eq 0 ] && grep -q "3 passed" rec-proven.log || { echo "FAIL: under the switch the record should pass (exit 0, 3 passed), got $RC"; FAIL=1; }
MOCKS=$(http_mocks_only keploy/e2e-proven/mocks.yaml 3) || { echo "FAIL: under the switch, expected 3 Http mocks and no other, got $MOCKS"; FAIL=1; }
# Each test's ID names its file, and its mapping its own call's mock.
python3 - <<'PY' || FAIL=1
import datetime, re, sys
t = open("keploy/e2e-proven/mappings.yaml").read()
begins, mocks = {}, {}
for block in re.split(r"\n(?=\s*- id: )", t):
    m = re.search(r"- id: (\S+)", block)
    a = re.search(r"\n\s+at: (\S+)", block)
    if m:
        mocks[m.group(1)] = re.findall(r"- name: (\S+)", block)
    if m and a:
        begins[m.group(1)] = datetime.datetime.fromisoformat(a.group(1).replace("Z", "+00:00"))
print("recorded begins:", begins)
print("recorded mappings:", mocks)
want = ["test_api.py::test_users", "test_api.py::test_items", "test_api.py::test_health"]
if set(begins) != set(want):
    sys.exit(f"FAIL: want a recorded begin for each of {sorted(want)}, got {sorted(begins)}")
order = [n for n, _ in sorted(begins.items(), key=lambda kv: kv[1])]
if order != want:
    sys.exit(f"FAIL: the begins are not in the order the tests ran: {order}")
if sorted(len(mocks.get(n, [])) for n in want) != [1, 1, 1] or len({m for n in want for m in mocks[n]}) != 3:
    sys.exit(f"FAIL: want each test mapped to its own one mock, got {mocks}")
PY
# The begins change nothing without the switch: the recording replays as
# before, and nothing is sent.
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" mock replay -c "python3 -m pytest -q -p no:cacheprovider test_api.py" --name e2e-proven --disable-tele 2>&1 | tee rep-proven-off.log
RC=${PIPESTATUS[0]}
[ "$RC" -eq 0 ] && grep -q "3 passed" rep-proven-off.log || { echo "FAIL: without the switch the recording with begins should replay as before (exit 0, 3 passed), got $RC"; FAIL=1; }
grep -q 'sent the agent when each test began' rep-proven-off.log && { echo "FAIL: a replay without the proven switch sent the agent the tests' begins"; FAIL=1; }

echo "== 7. under the proven switch, this build refuses a replay before it runs the test command =="
# Its exit code would be only the test command's, so a test keploy failed after
# it ended, or a call made outside every test with no recorded answer, would
# pass: the replay needs a build that judges each test (keploy enterprise,
# whose UM lane replays under the switch). Refused at once, the test command
# never started, and the receipt says so instead of standing green.
rm -f ran.txt
sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_PROVEN=1 "$REPLAY_BIN" mock replay -c "sh -c 'echo ran > ran.txt; python3 -m pytest -q -p no:cacheprovider test_api.py'" --name e2e-proven --disable-tele 2>&1 | tee rep-proven.log
RC=${PIPESTATUS[0]}
[ "$RC" -eq 1 ] || { echo "FAIL: under the switch this build should refuse the replay with exit 1, got $RC"; FAIL=1; }
grep -q "keploy mock replay under KEPLOY_PROVEN needs a keploy build that judges each test (keploy enterprise)" rep-proven.log ||
  { echo "FAIL: the refused replay does not say it needs a build that judges each test"; FAIL=1; }
[ -e ran.txt ] && { echo "FAIL: under the switch the refused replay ran the test command"; FAIL=1; }
R=keploy/e2e-proven/last-replay.yaml
grep -qx 'exitCode: 1' "$R" || { echo "FAIL: the refused replay's receipt does not say exitCode 1"; FAIL=1; }
grep -qx 'failedBy: setup' "$R" || { echo "FAIL: the refused replay's receipt does not blame its setup"; FAIL=1; }
grep -qx 'isolationNote: the test command never ran' "$R" || { echo "FAIL: the refused replay's receipt does not say the test command never ran"; FAIL=1; }
grep -qx 'isolated: false' "$R" || { echo "FAIL: the refused replay's receipt claims isolation"; FAIL=1; }

echo "== 8. under the proven switch, a TLS hang-up of a process that calls through keploy's certificate in the same test is a cancel =="
# A client that hangs up on keploy's TLS server once keploy's certificate is
# in, without a word, may have rejected it (Node.js, curl and libcurl reject
# so), and its test is not judged (tls_handshake_abandoned). A browser hangs
# up so all the time while it trusts keploy's CA: it opens connections ahead
# of a page's calls and drops the ones it does not use, the first of the run
# among them. Under the switch a process that sends a call through keploy's
# certificate trusts keploy's CA, so its hang-ups in the same test, before
# that call or after it, are cancels; a process that sends none is charged.
# tls_client.py is the test command's TLS client, on a TLS dependency on
# loopback (tlsdep.py, its own self-signed certificate; keploy does not
# verify upstreams by default):
#   call    a GET through keploy's certificate, which keploy decrypts
#   spare   a handshake the client finishes, trusting keploy's certificate
#           (the default store, which keploy puts its CA in for the run),
#           then drops without a word, its Finished never sent: a browser's
#           unused connection
#   reject  a handshake against a store with only the dependency's own
#           certificate: the client rejects keploy's and hangs up without a
#           word, its alert never sent, as Node.js does
# test_tls.py: test_spare_first (the process's first TLS event of the run is
# a spare, then its call: held, then a cancel), test_spare_after (its call,
# then a spare: a cancel), test_reject (another process rejects, then this
# process, trusted, calls: charged). Only test_reject's hang-up is charged;
# a build without the trust charges each spare too ("on 3").
TLS_PORT=18998
openssl req -x509 -newkey rsa:2048 -nodes -keyout tlsdep.key -out tlsdep.pem -days 2 \
  -subj /CN=localhost -addext subjectAltName=DNS:localhost >/dev/null 2>&1 ||
  { echo "FAIL: could not make the TLS dependency's certificate"; FAIL=1; }
cat > tlsdep.py <<'PY'
import http.server, json, socketserver, ssl, sys
PORT = int(sys.argv[1])
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain("tlsdep.pem", "tlsdep.key")
class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def do_GET(self):
        body = json.dumps({"path": self.path}).encode()
        self.send_response(200); self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body))); self.send_header("Connection", "close")
        self.end_headers(); self.wfile.write(body)
    def log_message(self, *a): pass
class S(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True
    def finish_request(self, request, client_address):
        # The handshake in the connection's own thread: one that never
        # finishes holds up no other.
        try:
            request = ctx.wrap_socket(request, server_side=True)
        except (ssl.SSLError, OSError):
            return
        self.RequestHandlerClass(request, client_address, self)
with S(("127.0.0.1", PORT), H) as s:
    print("ready", flush=True)
    s.serve_forever()
PY
cat > tls_client.py <<PY
import socket, ssl, sys
PORT, HOST, NAME = $TLS_PORT, "127.0.0.1", "localhost"

def trusting():
    # The default store, which keploy puts its CA in for the run.
    return ssl.create_default_context()

def rejecting():
    # Only the dependency's own certificate: keploy's is not trusted.
    return ssl.create_default_context(cafile="tlsdep.pem")

def call(path):
    with socket.create_connection((HOST, PORT)) as raw:
        with trusting().wrap_socket(raw, server_hostname=NAME) as s:
            s.sendall(("GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n" % (path, NAME)).encode())
            data = b""
            while True:
                b = s.recv(65536)
                if not b:
                    break
                data += b
    head, _, body = data.partition(b"\r\n\r\n")
    assert head.startswith(b"HTTP/1.1 200"), head
    return body

def hang_up(ctx):
    # A handshake with ctx, ended without a word once the client is done
    # with keploy's certificate: "done" (accepted; its Finished never sent)
    # or "rejected" (its alert never sent). Only the ClientHello is sent.
    raw = socket.create_connection((HOST, PORT))
    inc, out = ssl.MemoryBIO(), ssl.MemoryBIO()
    tls = ctx.wrap_bio(inc, out, server_hostname=NAME)
    hello_sent = False
    try:
        while True:
            try:
                tls.do_handshake()
                return "done"
            except ssl.SSLWantReadError:
                if not hello_sent:
                    raw.sendall(out.read())
                    hello_sent = True
                b = raw.recv(65536)
                if not b:
                    return "closed by keploy"
                inc.write(b)
            except ssl.SSLCertVerificationError:
                return "rejected"
    finally:
        raw.close()

if __name__ == "__main__":
    print(hang_up(rejecting() if sys.argv[1] == "reject" else trusting()))
PY
cat > test_tls.py <<'PY'
import subprocess, sys
from tls_client import call, hang_up, trusting
def test_spare_first():
    assert hang_up(trusting()) == "done"
    assert b'"/tls/first"' in call("/tls/first")
def test_spare_after():
    assert b'"/tls/after"' in call("/tls/after")
    assert hang_up(trusting()) == "done"
def test_reject():
    r = subprocess.run([sys.executable, "tls_client.py", "reject"], capture_output=True, text=True)
    assert r.stdout.strip() == "rejected", r.stdout + r.stderr
    assert b'"/tls/reject"' in call("/tls/reject")
PY
: > tlsdep.log
python3 tlsdep.py "$TLS_PORT" >tlsdep.log 2>&1 &
DEP_PID=$!
until grep -qx ready tlsdep.log 2>/dev/null; do
  kill -0 "$DEP_PID" 2>/dev/null || { echo "FAIL: the TLS dependency exited before it listened"; cat tlsdep.log; exit 1; }
  sleep 0.1
done
sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_PROVEN=1 "$RECORD_BIN" mock record -c "python3 -m pytest -q -p no:cacheprovider test_tls.py" --name e2e-tls --disable-tele 2>&1 | tee rec-tls.log
RC=${PIPESTATUS[0]}
verify_ran 1 rec-tls.log || FAIL=1
stop_dep
[ "$RC" -eq 0 ] && grep -q "3 passed" rec-tls.log || { echo "FAIL: the TLS record should pass (exit 0, 3 passed), got $RC"; FAIL=1; }
# keploy decrypted each call: what makes its process trusted. Each is an
# HTTP/1.1 GET, so an Http mock; the hang-ups send no call, so no mock.
MOCKS=$(http_mocks_only keploy/e2e-tls/mocks.yaml 3) || { echo "FAIL: want the 3 TLS calls recorded, decrypted, as 3 Http mocks and no other, got $MOCKS"; FAIL=1; }
HUNG=$(grep -o 'a client hung up on [0-9]* TLS handshake(s)' rec-tls.log | sort -u)
[ "$HUNG" = "a client hung up on 1 TLS handshake(s)" ] ||
  { echo "FAIL: want only the rejecting process's hang-up charged (a client hung up on 1 TLS handshake(s)), got: ${HUNG:-none}"; FAIL=1; }

echo "== 9. under the proven switch, a client that hangs up on a quiet answer ends its call, and its test's end does not wait on it =="
# A test's client follows a job's status, which the app writes as it goes, or a
# long poll, from an app the test command started, and hangs up while the app
# sends nothing (no heartbeat). The answer is JSON written as it goes, not a
# stream (keploy records no stream, so it would not say why it left one out).
# keploy relays the call to the app live. Without keploy the app would see its
# client go; keploy must tell it, and the test's end must not wait on an
# exchange its client left. Before, keploy read only the app while it relayed
# the answer: the app never learned its client went, the call's connection held
# the test's end, and keploy's agent gave up on it ("made no progress settling
# the test's calls"), so the test was not judged.
# In a record a call's connection holds its test's end only while bytes its
# client sent are untaken, so the lane makes the failing run's shape: once
# its client has hung up, the app sends one more event, keploy relays it, and
# the client's kernel resets keploy's side (the client's FIN is then counted
# as a byte its handler never read). streamapp.py, a child of pytest (so its
# calls are live, not mocked):
#   /events  one JSON line, then nothing; it watches its socket for its
#            client's going, as a Go server's request context does
#   /poll    the answer's headers, then nothing; deaf: it never looks at its
#            client again
# Each sends one more event on its own signal (SIGUSR1, SIGUSR2). Stopped
# (SIGTERM), the app says, for each call, whether it was told its client went:
# "told PATH" once its socket held the end (read by /events, or found waiting
# unread at the stop), else "not told PATH".
# test_stream.py: test_events_hang_up and test_poll_hang_up each read what the
# app sent, hang up, and signal the app; test_app_stops stops it, which ends
# the deaf app's call. Each test's end must pass with no give-up, the app must
# have been told of both hang-ups, and each exchange is told as not recorded:
# keploy's log names the request by its shape (GET /{} for both, never a
# path) and its path tag, and keploy's console by its path beside the same
# tag. Each request carries a query parameter of its own (/events?stream=on,
# /poll?wait=on), whose name the log line and the console both give: it ties
# each console line's tag to its own log line, so a tag the log gave the
# other request fails the check.
STREAM_PORT=18996
cat > streamapp.py <<'PY'
import http.server, json, os, select, signal, socket, socketserver, sys, threading
PORT, LOG = int(sys.argv[1]), sys.argv[2]
lock, streams = threading.Lock(), {}
def say(line):
    with lock:
        with open(LOG, "a") as f:
            f.write(line + "\n")
def told(sock):
    with lock:
        path = streams.pop(sock, None)
    if path:
        say("told " + path)
more = {}
for sig in (signal.SIGUSR1, signal.SIGUSR2):
    r, w = os.pipe()
    more[sig] = r
    signal.signal(sig, lambda *_, w=w: os.write(w, b"x"))
def stop(*_):
    with lock:
        held = list(streams.items())
    for sock, path in held:
        try:
            r, _, _ = select.select([sock], [], [], 0)
            if r and sock.recv(1, socket.MSG_PEEK) == b"":
                told(sock)
        except OSError:
            told(sock)
    with lock:
        left = list(streams.values())
    for path in left:
        say("not told " + path)
    os._exit(0)
signal.signal(signal.SIGTERM, stop)
def event(w, n):
    line = json.dumps({"seq": n}).encode() + b"\n"
    try:
        w.write(b"%x\r\n%s\r\n" % (len(line), line))
        w.flush()
    except OSError:
        pass
class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def do_GET(self):
        path = self.path.split("?", 1)[0]
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Transfer-Encoding", "chunked")
        self.end_headers()
        with lock:
            streams[self.connection] = path
        if path == "/events":
            event(self.wfile, 1)
            sig = more[signal.SIGUSR1]
            while True:
                r, _, _ = select.select([self.connection, sig], [], [])
                if sig in r:
                    os.read(sig, 1)
                    event(self.wfile, 2)
                if self.connection in r:
                    try:
                        b = self.connection.recv(1)
                    except OSError:
                        b = b""
                    if not b:
                        break
            told(self.connection)
            self.close_connection = True
            return
        self.wfile.flush()
        sig = more[signal.SIGUSR2]
        select.select([sig], [], [])
        os.read(sig, 1)
        event(self.wfile, 2)
        threading.Event().wait()
    def log_message(self, *a): pass
class S(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True
with S(("127.0.0.1", PORT), H) as s:
    with open("streamapp.pid", "w") as f:
        f.write(str(os.getpid()))
    print("ready", flush=True)
    s.serve_forever()
PY
cat > test_stream.py <<PY
import signal, socket, subprocess, sys
import pytest
PORT = $STREAM_PORT

@pytest.fixture(scope="module")
def app():
    p = subprocess.Popen([sys.executable, "streamapp.py", str(PORT), "streamapp.log"],
                         stdout=subprocess.PIPE, text=True)
    try:
        assert p.stdout.readline().strip() == "ready"
        yield p
    finally:
        p.terminate()
        p.wait()

def hang_up(app, path, until, sig):
    # Reads the answer until it ends with until, hangs up on it, and has the
    # app send one more event.
    s = socket.create_connection(("127.0.0.1", PORT))
    s.sendall(("GET %s HTTP/1.1\r\nHost: localhost\r\n\r\n" % path).encode())
    data = b""
    while not data.endswith(until):
        b = s.recv(65536)
        assert b, data
        data += b
    s.close()
    app.send_signal(sig)
    return data

def test_events_hang_up(app):
    data = hang_up(app, "/events?stream=on", b'{"seq": 1}\n\r\n', signal.SIGUSR1)
    assert data.startswith(b"HTTP/1.1 200"), data

def test_poll_hang_up(app):
    data = hang_up(app, "/poll?wait=on", b"\r\n\r\n", signal.SIGUSR2)
    assert data.startswith(b"HTTP/1.1 200"), data

def test_app_stops(app):
    app.terminate()
    assert app.wait() is not None
PY
: > streamapp.log
rm -f streamapp.pid
# pytest's own output goes to a file of its own, so rec-stream.log is
# keploy's console alone. pytest -q writes a dot for each test as it passes
# and ends that line only when the run ends; keploy's console and pytest's
# output share one stream, so a keploy line written between a dot and that
# end begins after the dot (".🐰 Keploy: not recorded ..."), and the
# console's lines below are read from where each begins.
sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_PROVEN=1 "$RECORD_BIN" mock record -c "python3 -m pytest -q -p no:cacheprovider test_stream.py > pytest-stream.log 2>&1" --name e2e-stream --disable-tele 2>&1 | tee rec-stream.log
RC=${PIPESTATUS[0]}
echo "pytest's output:"; cat pytest-stream.log
verify_ran 1 rec-stream.log || FAIL=1
# The app is pytest's, which stopped it; stop it here too if pytest did not.
APP_PID=$(cat streamapp.pid 2>/dev/null)
[ -n "$APP_PID" ] && grep -qs streamapp.py "/proc/$APP_PID/cmdline" && sudo kill "$APP_PID"
# "3 passed in": a test keploy fails at its end is an error at its teardown
# ("3 passed, 2 errors in").
[ "$RC" -eq 0 ] && grep -q "3 passed in" pytest-stream.log ||
  { echo "FAIL: a client's hang-up on a quiet answer should leave its test judged (exit 0, 3 passed), got $RC"; FAIL=1; }
GAVE=$(grep -c "made no progress settling" rec-stream.log)
[ "$GAVE" -eq 0 ] || { echo "FAIL: keploy's agent gave up settling a test's calls ($GAVE line(s)): the client's hang-up held the test's end"; FAIL=1; }
echo "the app's log:"; cat streamapp.log
for P in /events /poll; do
  grep -qx "told $P" streamapp.log ||
    { echo "FAIL: the app was never told its $P client went: keploy did not pass on the client's hang-up"; FAIL=1; }
done
# Each request's tag is read where keploy's console names its path (and its
# query's parameter name), and the log's client-closed line for it must
# carry that tag and that name, with the path's shape alone: two such lines,
# one for each, and no path in either.
python3 -I - rec-stream.log <<'PY' || FAIL=1
import json, re, sys
text = re.sub(r"\x1b\[[0-9;]*m", "", open(sys.argv[1], encoding="utf-8", errors="replace").read())
lines = text.splitlines()
why = "its client closed its side of the connection before the app's answer ended"
console = re.compile(r"^🐰 Keploy: not recorded as a test case: GET (/\w+)\?\{(\w+)\} \[path tag (#[0-9a-f]{12})\]: (.*)$")
said = {}
for l in lines:
    m = console.match(l)
    if m and m.group(4) == why:
        said.setdefault(m.group(1), []).append((m.group(2), m.group(3)))
logged = []
for l in lines:
    if "Not recording this request as a test case: its client closed" in l:
        try:
            logged.append((l, json.loads(l.rsplit("\t", 1)[1])["metadata"]))
        except (IndexError, ValueError, KeyError) as e:
            print("FAIL: keploy's client-closed line has no metadata to read (%s): %s" % (e, l[:300]))
            sys.exit(1)
bad = []
for path, key in (("/events", "stream"), ("/poll", "wait")):
    got = said.get(path, [])
    if len(got) != 1 or got[0][0] != key:
        bad.append("keploy's console did not say once that it left %s?{%s}'s exchange unrecorded because its client closed, beside its path tag: %s" % (path, key, got))
        continue
    tag = got[0][1]
    # The host by its labels' shape and its tag (a name is traffic), never
    # the name.
    want = {"method": "GET", "path": "/{}", "path_tag": tag, "query keys": key}
    mine = [dict(meta) for _, meta in logged if meta.get("path_tag") == tag]
    hosts = [m.pop("host", "") for m in mine]
    if mine != [want] or not all(re.fullmatch(r"\{\} #[0-9a-f]{12}", h) for h in hosts):
        bad.append("keploy's log did not say it left %s's exchange unrecorded because its client closed, by its shape and its console's tag %s, its host by its shape and tag: the lines with that tag name %s (hosts %s); want %s and a host {} #<tag>" % (path, tag, mine, hosts, want))
if len(logged) != 2:
    bad.append("keploy's log has %d client-closed lines, want 2 (/events's and /poll's): %s" % (len(logged), [meta for _, meta in logged]))
for l, _ in logged:
    if "/events" in l or "/poll" in l or "stream=on" in l or "wait=on" in l or '"localhost' in l:
        bad.append("keploy's client-closed line names the request's path or query: %s" % l[:300])
for b in bad:
    print("FAIL: " + b)
sys.exit(1 if bad else 0)
PY
fi

if [ "$FAIL" -eq 0 ]; then echo "MOCK E2E: PASSED"; else echo "MOCK E2E: FAILED"; fi
exit "$FAIL"
