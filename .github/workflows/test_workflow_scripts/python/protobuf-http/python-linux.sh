#!/bin/bash
# Guard: a protobuf response over plain HTTP is compared by field.
#
# app.py's /cart answers a quantity (field 2.2) and /clock also the time
# (field 3). Recorded once, replayed against the same app and against one whose
# quantity changed:
#   - by default a changed field is named and fails nothing, and the test's
#     report holds the bodies as text;
#   - with --compare-all it fails, unless it is noise (body: ["3"]);
#   - noise on one field hides no change in another;
#   - a recording that lost its bytes (keploy/enterprise#4502) says to record
#     again and fails nothing.
# The request body holds bytes that are not UTF-8, and app.py answers 400
# unless it gets them as recorded.

# keploy runs under sudo, which hands it only the variables its command line
# names: SUDO_ENV names the switches a workflow sets for keploy.
# shellcheck source=../../sudo_env.sh
source "$(dirname "${BASH_SOURCE[0]}")/../../sudo_env.sh" || exit 1
set -uo pipefail
source "$GITHUB_WORKSPACE/.github/workflows/test_workflow_scripts/test-iid.sh"

REPLAY_BIN="${REPLAY_BIN:-$RECORD_BIN}"
cd "$(dirname "${BASH_SOURCE[0]}")" || exit 1
export PORT="${PORT:-8000}"
failed=0
fail() { echo "::error::$*"; failed=1; }

sudo rm -rf keploy keploy.yml ./*.txt
sudo env PATH="$PATH" "${SUDO_ENV[@]}" PORT="$PORT" "$RECORD_BIN" record -c "python3 app.py" --record-timer 40s --disable-ansi > record.txt 2>&1 &
record_pid=$!
for _ in $(seq 30); do ss -tln | grep -q ":$PORT " && break; sleep 1; done
sleep 3
for path in cart clock; do
    code=$(printf '\x08\xb4\x06' | curl -s -o /dev/null -w '%{http_code}' --max-time 10 \
        -H 'Content-Type: application/x-protobuf' --data-binary @- "http://127.0.0.1:$PORT/$path")
    [ "$code" = 200 ] || fail "live POST /$path answered $code, want 200"
done
wait "$record_pid" # the timer ends it
sudo chown -R "$(id -u)" keploy
cart=keploy/test-set-0/tests/post-cart-1.yaml
clock=keploy/test-set-0/tests/post-clock-1.yaml
if [ ! -f "$cart" ] || [ ! -f "$clock" ]; then
    cat record.txt
    echo "::error::the recording does not hold POST /cart and POST /clock"
    exit 1
fi

# replay NAME QTY PASSED FAILED [flag...]: replays, and checks how many passed
# and failed. KEPLOY_PROVEN=1 asserts every body, so each run names its switch.
replay() {
    local log=$1.txt qty=$2 passed=$3 fails=$4
    shift 4
    sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_PROVEN=0 PORT="$PORT" QTY="$qty" "$REPLAY_BIN" test -c "python3 app.py" \
        --delay 5 --disable-ansi "$@" > "$log" 2>&1
    if ! grep -qE "Total test passed: +$passed\$" "$log" || ! grep -qE "Total test failed: +$fails\$" "$log"; then
        cat "$log"
        fail "$log: want $passed passed and $fails failed"
    fi
}
# says NAME TEST DIFFERENCE: the run's log says TEST passed with DIFFERENCE.
says() {
    grep 'its protobuf response is not the recorded one' "$1.txt" | grep "$2" | grep -qF "$3" || fail "$1.txt does not say $2: $3"
}

# reports NAME TEXT...: the last run's report holds each TEXT in a protobuf_text.
reports() {
    local log=$1 texts
    shift
    texts=$(sudo sh -c 'grep -h -A24 "protobuf_text:" "$(ls -td keploy/reports/test-run-*/ | head -1)"test-set-0-report.yaml')
    for text in "$@"; do
        grep -qF -- "$text" <<< "$texts" || fail "$log: the report's protobuf_text does not hold $text: $texts"
    done
}

replay same 200 2 0
says same post-clock-1 'field 3 changed'
grep 'its protobuf response' same.txt | grep -q post-cart-1 && fail "same.txt says /cart changed, and it did not"
replay changed 201 2 0
says changed post-cart-1 'field 2.2 changed'
reports changed '1: 820' '2: 200' '2: 201'
replay asserted 200 1 1 --compare-all

python3 - "$clock" <<'P'
import sys
s = open(sys.argv[1]).read()
assert "    noise:\n" in s
open(sys.argv[1], "w").write(s.replace("    noise:\n", '    noise:\n      body: ["3"]\n', 1))
P
replay noise 200 2 0 --compare-all
replay noise-and-change 201 0 2 --compare-all

python3 - "$cart" <<'P'
import base64, re, sys
s = open(sys.argv[1]).read()
at = s.index("  resp:")
m = re.compile(r"body: !!binary (\S+)").search(s, at)
lost = base64.b64decode(m[1]).decode("utf-8", "replace").encode()
open(sys.argv[1], "w").write(s[: m.start(1)] + base64.b64encode(lost).decode() + s[m.end(1) :])
P
replay damaged 200 2 0 --compare-all
says damaged post-cart-1 'record again'

[ "$failed" = 0 ] && echo "protobuf over HTTP is compared by field"
exit "$failed"
