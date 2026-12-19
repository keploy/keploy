#!/usr/bin/env bash
# E2E: a gRPC server with no .proto, whose answer holds a nested field that
# changes every call (app/main.go: field 5.9, a new UUID) and a time slot set
# per run (field 7.8, a string alone in its message). keploy has no schema
# for it and reads the body by field number alone. Then:
#   1. keploy test: the test fails as a changed value (MEDIUM,
#      SCHEMA_UNCHANGED), not as a broken schema: before, every change to a
#      body with no schema was graded HIGH SCHEMA_BROKEN, which no learner
#      may learn.
#   2. The learner (verdict learn: keploy's grpc.NoiseFieldPaths, what
#      auto-replay calls) learns exactly body.5.9 and body.7.8, by field
#      number, and writes them into the test case.
#   3. keploy test: the test passes, the slot now "54:55", which protoscope
#      reads as a message holding a fixed32 and writes with its bits as a
#      remark after field 7's closing braces, field 12's remark (a double,
#      unchanged) padded to line up with it: the noise excuses the value,
#      its remark and the padding. Then with the noise a pattern of the
#      slot's text (^\d\d:\d\d$): "54:55" passes, the pattern matched to
#      the field's bytes whatever protoscope read them as; "5:-:5" fails.
#      The noise is then put back to [] (any value).
#   4. keploy test of an app whose answer changed shape still fails, the
#      learned noise kept, each graded as the change it is: a field added
#      (LOW SCHEMA_ADDED), a field removed and a field of another wire type
#      (HIGH SCHEMA_BROKEN).
#   5. keploy test with order kept (--ignore-ordering=false, the mode under
#      test) of an app answering its repeated message (field 11, two
#      rooms) in another order, a room drifted too (room 3, room 1 for
#      room 1, room 2), fails, and the learner refuses it as the list's
#      order changing (UNSTABLE_ORDER at 11), learning nothing: not each
#      room's fields paired with the other room's, which, no position
#      holding the recorded values, would read as drifts and go green.
#   6. keploy test with the answer's .proto (--proto-dir proto/, so keploy
#      knows field 13 is a repeated int32, its elements packed in one
#      field) of an app answering field 13's elements in another order:
#      passes with order ignored, as a JSON array would (before, the
#      elements were compared as the packed bytes they came in, in order,
#      and it failed), and fails with order kept, as a value changed.
# Port: 50072 (app). Env: RECORD_BIN, REPLAY_BIN.
set -uo pipefail

# shellcheck source=../../test-iid.sh
source "${GITHUB_WORKSPACE:-.}/.github/workflows/test_workflow_scripts/test-iid.sh" 2>/dev/null || true
# shellcheck source=../../go-retry.sh
source "$(dirname "${BASH_SOURCE[0]}")/../../go-retry.sh" || exit 1
# shellcheck source=../../sudo_env.sh
source "$(dirname "${BASH_SOURCE[0]}")/../../sudo_env.sh" || exit 1

RECORD_BIN="${RECORD_BIN:-keploy}"
REPLAY_BIN="${REPLAY_BIN:-$RECORD_BIN}"
SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP=50072
FAIL=0
fail() {
    echo "::error::$*"
    FAIL=$((FAIL + 1))
}

WORK="$(mktemp -d)"
echo "work dir: $WORK"
# The app, and verdict built against this keploy checkout, from a copy: its
# go.sum is written there, not into the checkout. verdict rewrites test
# cases, so it takes keploy's yaml fork as keploy's go.mod replaces it.
ROOT="$(cd "$SRC/../../../../.." && pwd)"
YAML="$(awk '$1 == "replace" && $2 == "gopkg.in/yaml.v3" && $3 == "=>" { print $4 "@" $5 }' "$ROOT/go.mod")"
[ -n "$YAML" ] || { echo "::error::keploy's go.mod replaces no gopkg.in/yaml.v3"; exit 1; }
if ! cp -r "$SRC" "$WORK/src" ||
    ! (cd "$WORK/src" && go mod edit -replace "go.keploy.io/server/v3=$ROOT" -replace "gopkg.in/yaml.v3=$YAML" &&
        go_retry mod tidy && go_retry build -o "$WORK/grpc-app" ./app && go_retry build -o "$WORK/verdict" ./verdict); then
    echo "::error::build failed"
    exit 1
fi
cd "$WORK" || exit 1

listening() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
# pid_running PID: whether PID still runs, by its state in /proc (keploy runs
# under sudo, and kill -0 from this user fails on a sudo that is alive).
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
newest_run() { find keploy/reports -maxdepth 1 -type d -name 'test-run-*' 2>/dev/null | sort -t- -k3 -n | tail -n1; }
REPORT() { echo "$(newest_run)/test-set-0-report.yaml"; }

if listening "$APP"; then echo "::error::port $APP is in use"; exit 1; fi

REC_PID=""
# cleanup: stop a recording left running; remove the work dir (keploy's
# files in it are root's) unless the lane failed, when it is kept to look at.
# shellcheck disable=SC2317 # run by the EXIT trap
cleanup() {
    local rc=$?
    [ -n "$REC_PID" ] && stop_pid "$REC_PID"
    if [ "$rc" -eq 0 ]; then
        cd / && sudo rm -rf "$WORK"
    else
        echo "work dir kept: $WORK"
    fi
}
trap cleanup EXIT

# shellcheck disable=SC2024 # the log is this user's, in its own work dir
sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" record -c ./grpc-app \
    --generateGithubActions=false --disable-tele >record.log 2>&1 </dev/null &
REC_PID=$!
wait_listen "$APP" "$REC_PID" || { echo "::error::the app did not start under keploy record"; tail -30 record.log; exit 1; }
./grpc-app call || fail "the call failed while recording"
wait_tests 1 "$REC_PID" || { echo "::error::keploy record wrote no test case"; tail -30 record.log; exit 1; }
stop_pid "$REC_PID"
REC_PID=""
own
[ "$(test_files)" -eq 1 ] || { echo "::error::keploy record wrote $(test_files) test cases, want 1"; exit 1; }
CASE="$(find keploy/test-set-0/tests -maxdepth 1 -name '*.yaml' | head -n1)"
ID="$(basename "$CASE" .yaml)"

# replay <name> <shape> [slot [flag...]]: keploy test of the recording
# against the app answering in that shape, with that time slot (field 7.8;
# the recorded 09:00 when none) and keploy test's flags; VERDICT is the
# test's "status risk categories". Order is kept (the mode under test), and
# verdict learn reads the comparison so, unless the flags given set
# --ignore-ordering again (step 6): the last one given wins.
replay() {
    local before name="$1" shape="$2" slot="${3:-}"
    shift $(($# < 3 ? $# : 3))
    before="$(newest_run)"
    # shellcheck disable=SC2024 # the log is this user's, in its own work dir
    sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test -c "env SHAPE=$shape SLOT=$slot ./grpc-app" \
        --delay 3 --generateGithubActions=false --disable-tele --ignore-ordering=false "$@" >"$name.log" 2>&1 </dev/null
    own
    VERDICT=""
    if [ "$(newest_run)" = "$before" ] || [ ! -f "$(REPORT)" ]; then
        fail "$name: keploy test wrote no report"
        tail -30 "$name.log"
        return
    fi
    VERDICT="$(./verdict show "$(REPORT)" | awk -v id="$ID" '$1 == id { $1 = ""; sub(/^ /, ""); print }')"
    echo "== $name: $VERDICT"
}
expect() { # expect <step> <want verdict>
    [ "$VERDICT" = "$2" ] || fail "$1: the test's verdict is \"$VERDICT\", want \"$2\""
}

# 1. The nested fields changed: a changed value, not a broken schema.
replay changed "" "10:11"
expect "1 (no noise)" "FAILED MEDIUM SCHEMA_UNCHANGED"

# 2. Learned by field number.
./verdict learn "$(REPORT)" keploy/test-set-0/tests | tee learn.log
learned="$(awk '$2 == "learned" { print $3 }' learn.log | tr '\n' ' ')"
[ "$learned" = "body.5.9 body.7.8 " ] || fail "2: the learner learned \"$learned\", want body.5.9 and body.7.8"
grep -qE '^ +body\.5\.9: \[\]$' "$CASE" || fail "2: the test case holds no body.5.9 noise entry"
grep -qE '^ +body\.7\.8: \[\]$' "$CASE" || fail "2: the test case holds no body.7.8 noise entry"

# 3. With the noise learned, the test passes, the slot one protoscope
#    writes with a remark after its parents' closing braces.
replay learned "" "54:55"
expect "3 (noise learned)" "PASSED - -"
sed -i 's/^\( *body\.7\.8:\) \[\]$/\1 ['"'"'^\\d\\d:\\d\\d$'"'"']/' "$CASE"
grep -qF "body.7.8: ['^\d\d:\d\d\$']" "$CASE" || fail "3: the test case holds no body.7.8 pattern"
replay pattern "" "54:55"
expect "3 (a pattern of the slot's text)" "PASSED - -"
replay narrow "" "5:-:5"
expect "3 (a slot the pattern does not match)" "FAILED MEDIUM SCHEMA_UNCHANGED"
# The shape step 3 is about, in the body keploy read (a slot of that shape,
# failing, so the report holds it): the slot folded onto field 7's line, its
# remark after the braces, and field 12's remark lined up with it. Else the
# step passes without exercising it.
./verdict body "$(REPORT)" | tee narrow-body.log
grep -qE '^7: \{8: \{6: [^}]*\}\}  +# 0x[0-9a-f]+i32$' narrow-body.log ||
    fail "3: keploy did not read the slot folded onto field 7's line with its remark after the braces"
awk '/^7: /{ a = index($0, "#") } /^12: 7\.5 /{ b = index($0, "#") } END { exit !(a > 0 && a == b) }' narrow-body.log ||
    fail "3: keploy did not read field 12's remark lined up with field 7's"
sed -i 's/^\( *body\.7\.8:\) .*$/\1 []/' "$CASE"

# 4. A changed shape still fails.
replay added added
expect "4 (a field added)" "FAILED LOW SCHEMA_ADDED"
replay removed removed
expect "4 (a field removed)" "FAILED HIGH SCHEMA_BROKEN"
replay wire wire
expect "4 (a field of another wire type)" "FAILED HIGH SCHEMA_BROKEN"

# 5. A list reordered, order kept: refused as its order changing.
replay reordered reordered
expect "5 (a list reordered)" "FAILED MEDIUM SCHEMA_UNCHANGED"
./verdict learn "$(REPORT)" keploy/test-set-0/tests | tee learn-reordered.log
[ "$(cat learn-reordered.log)" = "$ID refused: [11=UNSTABLE_ORDER]" ] ||
    fail "5 (a list reordered): the learner did not refuse field 11 alone, as UNSTABLE_ORDER"

# 6. A packed list in another order, read with its .proto.
#    In proven mode response repeated fields are always compared in order
#    (ResponseIgnoreOrdering is always false).
replay permuted-ignored permuted "" --proto-dir "$WORK/src/proto" --ignore-ordering=true
expect "6 (a packed list in another order, order ignored)" "FAILED MEDIUM SCHEMA_UNCHANGED"
replay permuted-kept permuted "" --proto-dir "$WORK/src/proto"
expect "6 (a packed list in another order, order kept)" "FAILED MEDIUM SCHEMA_UNCHANGED"

if [ "$FAIL" -eq 0 ]; then
    echo "grpc-noschema-noise e2e passed"
else
    echo "grpc-noschema-noise e2e FAILED ($FAIL)"
    for f in record changed learned pattern narrow added removed wire reordered permuted-ignored permuted-kept; do
        echo "== $f"
        grep -aE 'ERROR|error|FAILED|PASSED' "$f.log" 2>/dev/null | tail -5
    done
fi
exit "$FAIL"
