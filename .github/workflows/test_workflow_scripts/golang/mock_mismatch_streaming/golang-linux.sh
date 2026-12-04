#!/bin/bash
source "$(dirname "${BASH_SOURCE[0]}")/../../go-retry.sh"
# keploy runs under sudo here, which hands it only the variables its command
# line names (sudo-rs, Ubuntu 26.04's sudo, ignores -E): SUDO_ENV names the
# switches a workflow sets for keploy, each only while it is set.
# shellcheck source=../../sudo_env.sh
source "$(dirname "${BASH_SOURCE[0]}")/../../sudo_env.sh" || exit 1

source "${GITHUB_WORKSPACE:-${PWD%/samples-*}}/.github/workflows/test_workflow_scripts/docker-build-retry.sh"

# E2E for STREAMING mock-mismatch reporting. Uses the sse-redis sample, whose
# streaming endpoints (SSE / NDJSON / multipart / plain-text) are served from
# Redis. SSE, NDJSON and multipart are streams by their Content-Type; the
# text/plain one is a stream only when its recording kept its body as frames
# (a keploy recorder older than that rule), and is otherwise replayed whole in
# the main loop. We record it, then MUTATE the recorded LRANGE read mock — the
# outgoing Redis call the streaming GETs depend on — to a non-matching key of
# the SAME byte length (so RESP framing stays valid). On replay the streaming
# (Phase-2) path must SURFACE the unmatched outgoing Redis (Generic) call on a
# streaming test case. This is the behavior added by finalizing the per-test
# capture window AFTER stream consumption; before it, the streaming path opened
# no window and carried no unmatched_calls. Success here is INVERTED: we assert the
# streaming mismatch is reported, not that every test passes.
#
# keploy records no streaming answer as a test case from 3.7.2 on
# (models.IsHTTPStreamResponse, #5236): with such a recorder the set holds the
# text/plain test and no stream, the record log says so for each stream, and
# the forced miss is asserted on the text/plain test alone. A recorder before
# 3.7.2 records the streams, and the streaming path must report it on them.
# Which one recorded is read from its version (streams_recorded, below), not
# from where its binary is: the released keploy ("latest") is one or the
# other depending on the release.

echo "$RECORD_BIN"
echo "$REPLAY_BIN"

source ./../../.github/workflows/test_workflow_scripts/test-iid.sh
echo "iid.sh executed"

git fetch origin

# Streaming mock-mismatch reporting only exists in the new (locally built)
# replay binary. On an older 'latest' artifact the streaming path opens no
# capture window, so skip cleanly rather than fail a cross-version cell
# (mirrors the capability gate in risk_profile / connect_tunnel).
case "${REPLAY_BIN:-}" in
    */build/keploy|*/build-no-race/keploy) ;;
    *)
        echo "REPLAY_BIN ($REPLAY_BIN) predates streaming mock-mismatch reporting; skipping suite"
        exit 0
        ;;
esac

# streams_recorded: the recorder records streaming answers as test cases,
# read from what its --version says on stdout ("Keploy <version>"; its banner
# goes to stderr), not from where its binary is. A release before 3.7.2
# records them; 3.7.2 and later (#5236) do not, and neither does a build of
# this tree, which says 3-dev (utils.DevVersion) or a commit hash. Anything
# else cannot be placed, and fails the lane before anything is set up.
recorder_version=$("$RECORD_BIN" --version 2>/dev/null | awk '$1 == "Keploy" && v == "" {v = $NF} END {print v}')
recorder_base=${recorder_version%%+*}
release=${recorder_base#v}
if [[ "$release" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    if [ "$(printf '%s\n%s\n' "$release" 3.7.2 | sort -V | sed -n 1p)" != 3.7.2 ]; then
        streams_recorded=true
    else
        streams_recorded=false
    fi
elif [ "$recorder_base" = 3-dev ] || [[ "$recorder_base" =~ ^[0-9a-f]{7,40}$ ]]; then
    streams_recorded=false
else
    echo "::error::the recorder ($RECORD_BIN) says its version is '$recorder_version': neither a release (x.y.z) nor a build of this tree (3-dev, a commit), so whether it records streams cannot be known"
    exit 1
fi
echo "recorder: keploy $recorder_version; records streams as test cases: $streams_recorded"

if [ -f "./keploy.yml" ]; then
    rm ./keploy.yml
fi
rm -rf keploy/
rm -f record_logs.txt test_logs.txt

# Redis backing store for the sample's streaming endpoints.
docker_compose_pull_retry
docker compose up -d
echo "waiting for redis..."
for i in $(seq 1 30); do
    if docker compose exec -T redis redis-cli ping 2>/dev/null | grep -q PONG; then
        echo "redis ready"
        break
    fi
    sleep 2
done

go_retry build -o sse-redis-app
echo "go binary built"

# The step above removed any config, so this always generates; the guard is
# here so the line stays correct if that removal is ever dropped.
[ -f keploy.yml ] || sudo env "${SUDO_ENV[@]}" "$RECORD_BIN" config --generate

send_request() {
    sleep 6
    app_started=false
    while [ "$app_started" = false ]; do
        if curl -sf http://localhost:8080/health >/dev/null 2>&1; then
            app_started=true
        fi
        sleep 2
    done
    echo "App started"
    # request.sh fires POST /messages (writes) then GETs every streaming
    # endpoint (SSE/NDJSON/multipart/plain), producing the events test cases
    # (plain is a stream only when an older keploy recorded it; see the top).
    BASE_URL=http://localhost:8080 bash ./request.sh || true
    sleep 7
    pid=$(pgrep keploy)
    echo "$pid Keploy PID"
    echo "Killing Keploy"
    # Unquoted on purpose: pgrep can return BOTH the keploy CLI and the agent
    # process, so $pid may be multiple newline-separated PIDs. Quoting it passes
    # one mangled arg to kill ("failed to parse argument"), keploy survives, and
    # `wait` on the record command hangs to the job timeout. Word-split instead.
    sudo kill $pid
}

# Record one iteration of test cases + Redis mocks.
send_request &
"$RECORD_BIN" record -c "./sse-redis-app" --generateGithubActions=false 2>&1 | tee record_logs.txt
if grep "WARNING: DATA RACE" record_logs.txt; then
    echo "::error::Race condition detected in recording"
    cat record_logs.txt
    exit 1
fi
wait
echo "Recorded test cases and Redis mocks"

# stream_tests lists the recorded test cases whose answer is a stream by its
# Content-Type.
stream_tests() {
    local f
    for f in ./keploy/test-set-*/tests/*.yaml; do
        [ -e "$f" ] || continue
        case "$(yq '.spec.resp.header["Content-Type"] // ""' "$f")" in
            text/event-stream*|application/x-ndjson*|application/ndjson*|multipart/x-mixed-replace*|multipart/mixed*)
                echo "$f" ;;
        esac
    done
}
if [ "$streams_recorded" = false ]; then
    stream_count=$(stream_tests | grep -c . || true)
    if [ "$stream_count" -ne 0 ]; then
        echo "::error::the recorder (keploy $recorder_version) recorded $stream_count streaming answers as test cases; want none"
        stream_tests
        docker compose down 2>/dev/null || true
        exit 1
    fi
    told=$(grep -c "Not recording a streaming response as a test case" record_logs.txt || true)
    if [ "$told" -lt 3 ]; then
        echo "::error::the record log tells $told streams as not recorded; want one for each of the SSE, NDJSON and multipart GETs"
        tail -40 record_logs.txt
        docker compose down 2>/dev/null || true
        exit 1
    fi
    echo "✓ no streaming answer was recorded as a test case ($told told as not recorded)"
fi

# Force a streaming mock mismatch: rewrite the recorded LRANGE read key only.
# The streaming GETs read the message list with `lrange sse-demo:messages 0 -1`;
# rewriting that key (same length, so the RESP $17 prefix stays valid) means the
# live read no longer matches any recorded mock. The rpush/del writes are left
# intact, so the mismatch is isolated to the streaming reads.
shopt -s nullglob
mock_files=( ./keploy/test-set-*/mocks.yaml )
shopt -u nullglob
if [ ${#mock_files[@]} -eq 0 ]; then
    echo "::error::No recorded mocks found to mutate under ./keploy/test-set-*/"
    cat record_logs.txt
    exit 1
fi
mutated_any=false
for mf in "${mock_files[@]}"; do
    python3 - "$mf" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
old = "lrange\\r\\n$17\\r\\nsse-demo:messages\\r\\n"
new = "lrange\\r\\n$17\\r\\nsse-demo:MISMATCH\\r\\n"
n = s.count(old)
open(p, "w").write(s.replace(old, new))
print("mutated %d lrange read mock(s) in %s" % (n, p))
PY
    if grep -q 'sse-demo:MISMATCH' "$mf"; then
        echo "mutated LRANGE read key in: $mf"
        mutated_any=true
    fi
done
if [ "$mutated_any" != true ]; then
    echo "::error::mutation changed no LRANGE read mock — sample/mock layout changed; e2e can't force a streaming mismatch"
    head -60 "${mock_files[0]}"
    exit 1
fi

# Replay. The mutated reads no longer match → the streaming path must report the
# unmatched outgoing Redis call on a streaming test. Replay is EXPECTED to not
# all-pass here.
"$REPLAY_BIN" test -c "./sse-redis-app" --delay 7 --generateGithubActions=false 2>&1 | tee test_logs.txt
if grep "WARNING: DATA RACE" test_logs.txt; then
    echo "::error::Race condition detected in test"
    cat test_logs.txt
    exit 1
fi

# Assert the mismatch surfaced on a STREAMING test case (events-sse / -ndjson /
# -multipart) — i.e. a test routed through the Phase-2 streaming path carries
# an unmatched_calls entry. This is the streaming-specific behavior: before the
# fix the streaming path opened no capture window, so these tests carried no
# unmatched_calls regardless of the forced mismatch. events-plain is checked on
# its own: whether it is a stream depends on which keploy recorded it (frames
# from an older one, whole from this one, which runs it in the main loop), and
# its miss must be reported whichever path ran it.
shopt -s nullglob
reports=( ./keploy/reports/test-run-*/test-set-*-report.yaml )
shopt -u nullglob
if [ ${#reports[@]} -eq 0 ]; then
    echo "::error::no test-set report produced"
    tail -40 test_logs.txt
    exit 1
fi
# report_has_streaming_miss says whether a report holds a streaming test with
# an unmatched_calls entry; with a second argument, a test whose id matches
# that pattern instead.
report_has_streaming_miss() {
    python3 - "$1" "${2:-events-(sse|ndjson|multipart)}" <<'PY'
import sys, re
txt = open(sys.argv[1]).read()
pattern = sys.argv[2]
# Each per-test block starts with "    - " at the test-results list level.
blocks = re.split(r'\n    - ', txt)
ok = False
for b in blocks:
    m = re.search(r'test_case_id:\s*(\S+)', b)
    if not m:
        continue
    tid = m.group(1)
    # by default the test cases that are streams by their Content-Type,
    # whichever keploy recorded them: get-events-sse / -ndjson / -multipart
    if re.search(pattern, tid) and 'unmatched_calls:' in b:
        ok = True
        print("test reported a mismatch:", tid)
sys.exit(0 if ok else 1)
PY
}
streaming_reported=false
for rf in "${reports[@]}"; do
    if report_has_streaming_miss "$rf"
    then
        echo "✓ $(basename "$rf") has a streaming test with an unmatched_calls entry"
        streaming_reported=true
    fi
done

if [ "$streams_recorded" = true ] && [ "$streaming_reported" != true ]; then
    echo "::error::replay did NOT report the forced streaming mock mismatch on any streaming test"
    echo "--- mismatch/unmatched lines in test_logs.txt ---"
    grep -iE "mismatch|unmatched|no matching" test_logs.txt | head -20
    echo "--- tail of test_logs.txt ---"
    tail -40 test_logs.txt
    docker compose down 2>/dev/null || true
    exit 1
fi
# require_plain_miss <log> <report>...: the text/plain events test reported
# its forced miss, whichever path ran it.
require_plain_miss() {
    local log=$1 rf
    shift
    for rf in "$@"; do
        if report_has_streaming_miss "$rf" 'events-plain'; then
            return 0
        fi
    done
    echo "::error::replay did NOT report the forced mock mismatch on the text/plain events test ($log)"
    echo "--- events-plain in the reports ---"
    grep -n -A30 'test_case_id: .*events-plain' "$@" | head -60
    echo "--- events-plain, mismatch and unmatched lines in $log ---"
    grep -iE "events-plain|events/plain|deferring streaming|mismatch|unmatched|no matching" "$log" | head -30
    echo "--- tail of $log ---"
    tail -40 "$log"
    docker compose down 2>/dev/null || true
    exit 1
}
require_plain_miss test_logs.txt "${reports[@]}"

# The same replay under the proven switch (KEPLOY_PROVEN=1, the proven model's
# staging gate). The agent then waits for its error drain on events instead of
# a 2 s deadline, never drops a miss for want of room in its error channel, and
# says when a read of a test's misses is incomplete (models.
# ErrUnmatchedCallsUnread), which leaves the test's set unjudged. Here nothing
# is lost: the forced misses must still reach their streaming tests, no test may
# be marked unmatched_calls_unread, and no set INTERNAL_ERR. The agent is
# started through sudo, which drops KEPLOY_PROVEN, so its own debug line is the
# proof the switch reached it as --proven.
rm -rf ./keploy/reports
KEPLOY_PROVEN=1 "$REPLAY_BIN" test -c "./sse-redis-app" --delay 7 --debug --generateGithubActions=false 2>&1 | tee test_logs_proven.txt
if grep "WARNING: DATA RACE" test_logs_proven.txt; then
    echo "::error::Race condition detected in the proven-switch replay"
    docker compose down 2>/dev/null || true
    exit 1
fi
if ! grep -q "staging switch is on in this agent" test_logs_proven.txt; then
    echo "::error::the agent never said the proven switch is on: KEPLOY_PROVEN=1 did not reach it as --proven"
    grep -n "agent" test_logs_proven.txt | head -20
    docker compose down 2>/dev/null || true
    exit 1
fi
shopt -s nullglob
proven_reports=( ./keploy/reports/test-run-*/test-set-*-report.yaml )
shopt -u nullglob
proven_streaming_reported=false
for rf in "${proven_reports[@]}"; do
    if grep -q 'unmatched_calls_unread: true' "$rf" || grep -q '^status: INTERNAL_ERR' "$rf"; then
        echo "::error::$(basename "$rf"): a read of a test's misses was incomplete under the proven switch, though nothing was lost"
        grep -n 'unmatched_calls_unread\|^status\|failure_reason' "$rf" | head -20
        docker compose down 2>/dev/null || true
        exit 1
    fi
    if report_has_streaming_miss "$rf"; then
        proven_streaming_reported=true
    fi
done
if [ "$streams_recorded" = true ] && [ "$proven_streaming_reported" != true ]; then
    echo "::error::under the proven switch the forced misses never reached a streaming test"
    tail -40 test_logs_proven.txt
    docker compose down 2>/dev/null || true
    exit 1
fi
require_plain_miss test_logs_proven.txt "${proven_reports[@]}"
echo "✓ under KEPLOY_PROVEN=1 the agent got the switch, every forced miss reached its test, and no read was incomplete"

echo "streaming mock-mismatch e2e passed: the forced unmatched Redis read was reported"
docker compose down 2>/dev/null || true
exit 0
