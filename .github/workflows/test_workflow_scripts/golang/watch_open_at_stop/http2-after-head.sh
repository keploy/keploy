#!/usr/bin/env bash
# HTTP/2 after-head open-at-stop E2E legs (E9a-E9e) for watch_open_at_stop.
#
# Can be sourced by watch_open_at_stop/golang-linux.sh (reusing its WORK,
# RECORD_BIN, REPLAY_BIN, SUDO_ENV, hang_guard, fail, version-gate, and helper
# functions) OR executed standalone for targeted local/box runs.
#
# Scenarios (E9a-E9e):
#   E9a:        Live h2c (cleartext HTTP/2) watch held after its 200 head.
#               Records 2x GET /hello while the HTTP/2 watch stays open past
#               the quiet threshold, asserts mocks.yaml holds kind: Http2Fault
#               {kind: timeout, open_at_stop: true, after_head: true} with the
#               200 head and empty body. Replays with dep down: head + recorded
#               headers arrive within 2s, body Read() blocks 1.5s with zero
#               early EOF, unblocks on client cancel, re-arms watch #2 without
#               exhausting the mock, 2/2 PASS, prompt teardown, no data race.
#   E9b:        Replay E9a's h2c set under KEPLOY_PROVEN=1 (same assertions).
#   E9c:        Live TLS HTTP/2 (ALPN h2) watch with an ephemeral CA verified
#               via SystemCertPool + -ca-cert (no InsecureSkipVerify), plain
#               and KEPLOY_PROVEN=1 (E9c-proven).
#   E9d:        HTTP/2 after-head recording & replay negatives:
#               - 204 No Content (recorded as plain Http2 204, replays 204)
#               - 200 Content-Length: 0 (recorded as plain Http2 200, replays 200)
#               - client-cancelled watch stream before stop (not recorded, 502 miss)
#               - <2s quiet after-head stream opened via SIGUSR1 (not recorded, 502 miss)
#               - positive control watch=true recorded and held on E9d-replay.
#   E9d-502:    Negative replay control (plain and KEPLOY_PROVEN=1): watch=true
#               Http2Fault removed from E9a's mocks.yaml -> replay fails 502.
#   E9e:        Lossless partial-body HTTP/2 after-head coverage:
#               - E9e:       h2c, 1 DATA frame (17 B), exact body + body_bytes,
#                            plain and KEPLOY_PROVEN=1 (serve once, head-only re-arm).
#               - E9e-mf:    h2c, 3 DATA frames (30 B, 150ms apart), plain + PROVEN.
#               - E9e-2set:  E9e-mf's set staged as test-set-0 and test-set-1
#                            proving once-per-pass delivery (30 B once per set).
#               - E9e-tls:   TLS ALPN h2, 17 B partial body, plain + PROVEN.
#               - E9e-split: raw h2c DATA frame split across stop (35 B declared,
#                            10 B sent) -> recorded head-only (no body_bytes,
#                            empty body), replayed head-only with no synthetic Date.
#
# Version gating (E9_FIXED_IN, defaulting to E8_FIXED_IN=3.7.42; overridable independently):
#   - Both sides >= E9_FIXED_IN (or dev/CI build): full E9a-E9e assertions.
#   - Either side is a release < E9_FIXED_IN: asserts the exact pre-E9_FIXED_IN
#     behaviour across E9a, E9b, E9c, E9c-proven, and E9e (exact recorded mock
#     counts, pinned per-pairing replay failure, and skipping-fault notice on
#     old replayer), with explicit ::notice:: lines on every skipped sub-leg.
#   - Unrecognized version strings fail closed.
#
# Capability gating (private Http2 parser in BOTH RECORD_BIN and REPLAY_BIN):
#   - Inspects both binaries before E9a. When either lacks the private Http2
#     parser and E9_REQUIRE_HTTP2=0 (non-push), prints a ::notice:: naming which
#     binary lacks it and skips only E9. When E9_REQUIRE_HTTP2=1 (or GitHub
#     Actions push), fails closed.

_H2_SOURCED=0
if [ "${BASH_SOURCE[0]}" != "$0" ]; then
    _H2_SOURCED=1
fi

SRC="${SRC:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"

# Single shared source of truth for bin_version / version_at_least / E8+E9 gates.
# shellcheck source=./version-gate.sh
source "$SRC/version-gate.sh" || { [ "$_H2_SOURCED" -eq 1 ] && return 1 || exit 1; }

if [ "$_H2_SOURCED" -eq 0 ]; then
    # shellcheck source=../../sudo_env.sh
    source "$SRC/../../sudo_env.sh" || exit 1
    # shellcheck source=../../hang_guard.sh
    source "$SRC/../../hang_guard.sh" || exit 1
    set -uo pipefail

    RECORD_BIN="${RECORD_BIN:-keploy}"
    REPLAY_BIN="${REPLAY_BIN:-$RECORD_BIN}"
    FAIL=0
    fail() {
        echo "::error::$*"
        FAIL=$((FAIL + 1))
    }

    WORK_OWNED=0
    if [ -z "${WORK:-}" ]; then
        WORK="$(mktemp -d "${TMPDIR:-/tmp}/watch-open-at-stop-h2.XXXXXX")" || exit 1
        WORK_OWNED=1
    else
        mkdir -p "$WORK" || exit 1
    fi
    echo "work dir: $WORK"

    listening() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
    pid_running() {
        local st
        case $1 in "" | *[!0-9]*) return 1 ;; esac
        { read -r st <"/proc/$1/stat"; } 2>/dev/null || return 1
        st=${st##*) }
        [ "${st%% *}" != Z ]
    }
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
        local sudo_pid="$1" child n=0
        child="$(pgrep -P "$sudo_pid" 2>/dev/null | head -n1)"
        [ -n "$child" ] && sudo kill -INT "$child" 2>/dev/null || true
        while pid_running "$sudo_pid" && [ "$n" -lt 150 ]; do
            sleep 0.2
            n=$((n + 1))
        done
        if pid_running "$sudo_pid"; then
            [ -n "$child" ] && sudo kill -TERM "$child" 2>/dev/null || true
            sudo kill -TERM "$sudo_pid" 2>/dev/null || true
            n=0
            while pid_running "$sudo_pid" && [ "$n" -lt 25 ]; do
                sleep 0.2
                n=$((n + 1))
            done
        fi
        if pid_running "$sudo_pid"; then
            [ -n "$child" ] && sudo kill -KILL "$child" 2>/dev/null || true
            sudo kill -KILL "$sudo_pid" 2>/dev/null || true
        fi
        wait "$sudo_pid" 2>/dev/null || true
    }
    newest_run() { find keploy/reports -maxdepth 1 -type d -name 'test-run-*' 2>/dev/null | sort -t- -k3 -n | tail -n1; }
    REPORT() { echo "$(newest_run)/test-set-0-report.yaml"; }
    set_status() { yq -r '.status' "$(REPORT)" 2>/dev/null; }
    set_success() { yq -r '.success' "$(REPORT)" 2>/dev/null; }
    set_failure() { yq -r '.failure' "$(REPORT)" 2>/dev/null; }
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

    H2_DEP_PID=""
    H2_REC_PID=""
    _h2_standalone_cleanup() {
        [ -n "${H2_REC_PID:-}" ] && stop_pid "$H2_REC_PID"
        [ -n "${H2_DEP_PID:-}" ] && { kill "$H2_DEP_PID" 2>/dev/null || true; wait "$H2_DEP_PID" 2>/dev/null || true; }
        if [ "$WORK_OWNED" -eq 1 ] && [ -n "${WORK:-}" ] && [ -d "$WORK" ]; then
            rm -rf "$WORK" 2>/dev/null || sudo rm -rf "$WORK" 2>/dev/null || true
        fi
    }
    trap _h2_standalone_cleanup EXIT
fi

H2_APP="${H2_APP_PORT:-8199}"
H2C_DEP="${H2C_DEP_PORT:-9199}"
H2_TLS_DEP="${H2_TLS_DEP_PORT:-9299}"
E9_REQUIRE_HTTP2="${E9_REQUIRE_HTTP2:-0}"

E8_FIXED_IN="${E8_FIXED_IN:-3.7.42}"
E9_FIXED_IN="${E9_FIXED_IN:-$E8_FIXED_IN}"
E8_SUMMARY="${E8_SUMMARY:-open when the recording stopped: upstream sent the head and 0 body bytes, held until the application closed, as recorded}"
E8_SKIPPED="${E8_SKIPPED:-skipping a mock whose fault this keploy cannot enact}"
E9_WATCH_502="FATAL: h2 config watch failed: 502"
E9_WATCH_MISSING_HDRS="FATAL: h2 watch #1 missing recorded headers"

# Resolve E9 version gate independently against E9_FIXED_IN.
e9_resolve_version_gate() {
    if [ -n "${E9_REC_FIXED:-}" ] && [ -n "${E9_REP_FIXED:-}" ]; then
        return 0
    fi
    RECORD_VER="${RECORD_VER:-$(bin_version "$RECORD_BIN" || true)}"
    REPLAY_VER="${REPLAY_VER:-$(bin_version "$REPLAY_BIN" || true)}"
    E9_REC_FIXED=0
    E9_REP_FIXED=0
    if [ -z "$RECORD_VER" ] || [ -z "$REPLAY_VER" ]; then
        echo "::error::E9: could not determine binary version (RECORD_BIN='$RECORD_BIN' -> '$RECORD_VER', REPLAY_BIN='$REPLAY_BIN' -> '$REPLAY_VER')"
        return 1
    fi
    local rec_ah rep_ah
    version_supports_h2_after_head "$RECORD_VER"
    rec_ah=$?
    version_supports_h2_after_head "$REPLAY_VER"
    rep_ah=$?
    if [ "$rec_ah" -eq 2 ] || [ "$rep_ah" -eq 2 ]; then
        echo "::error::E9: unrecognized binary version string (RECORD_BIN='$RECORD_VER', REPLAY_BIN='$REPLAY_VER', E9_FIXED_IN='$E9_FIXED_IN')"
        return 1
    fi
    [ "$rec_ah" -eq 0 ] && E9_REC_FIXED=1
    [ "$rep_ah" -eq 0 ] && E9_REP_FIXED=1
    echo "E9: record=$RECORD_VER (h2_after_head=$E9_REC_FIXED) replay=$REPLAY_VER (h2_after_head=$E9_REP_FIXED) fixed_in=$E9_FIXED_IN"
    return 0
}

# bin_has_http2_parser <binary_path>
# Returns 0 if the binary has the private keploy/integrations Http2 parser
# compiled in, 1 otherwise (e.g. an OSS-only build without private parsers).
bin_has_http2_parser() {
    local bin="$1"
    [ -r "$bin" ] || return 1
    if command -v go >/dev/null 2>&1; then
        local modinfo=""
        if modinfo="$(go version -m "$bin" 2>/dev/null)"; then
            printf '%s\n' "$modinfo" | grep -Eq '^[[:space:]]*(dep|=>)[[:space:]]+github\.com/keploy/integrations([[:space:]]|$)' || return 1
            grep -aFq 'github.com/keploy/integrations/pkg/http2' "$bin"
            return $?
        fi
    fi
    grep -aFq 'github.com/keploy/integrations/pkg/http2' "$bin"
}

# e9_check_http2_capability
# Checks BOTH RECORD_BIN and REPLAY_BIN for the private Http2 parser before
# running any E9 HTTP/2 leg.
#   returns 0 -> both binaries have the Http2 parser; run E9a-E9e
#   returns 2 -> at least one binary lacks it and E9_REQUIRE_HTTP2=0 (non-push);
#                emits ::notice:: naming which binary lacks it, skip E9a-E9e
#   returns 1 -> at least one binary lacks it and E9_REQUIRE_HTTP2=1 (or push);
#                calls fail() so the lane fails closed
e9_check_http2_capability() {
    local rec_has=0 rep_has=0
    bin_has_http2_parser "$RECORD_BIN" && rec_has=1
    bin_has_http2_parser "$REPLAY_BIN" && rep_has=1

    if [ "$rec_has" -eq 1 ] && [ "$rep_has" -eq 1 ]; then
        return 0
    fi

    local missing_desc=""
    if [ "$rec_has" -eq 0 ] && [ "$rep_has" -eq 0 ]; then
        missing_desc="both RECORD_BIN ($RECORD_BIN, version=${RECORD_VER:-unknown}) and REPLAY_BIN ($REPLAY_BIN, version=${REPLAY_VER:-unknown})"
    elif [ "$rec_has" -eq 0 ]; then
        missing_desc="RECORD_BIN ($RECORD_BIN, version=${RECORD_VER:-unknown})"
    else
        missing_desc="REPLAY_BIN ($REPLAY_BIN, version=${REPLAY_VER:-unknown})"
    fi

    if [ "$E9_REQUIRE_HTTP2" = "1" ] || { [ "${GITHUB_ACTIONS:-}" = "true" ] && [ "${GITHUB_EVENT_NAME:-}" = "push" ]; }; then
        fail "E9: private Http2 parser required (E9_REQUIRE_HTTP2=$E9_REQUIRE_HTTP2) but missing in $missing_desc"
        return 1
    fi

    echo "::notice::E9: private Http2 parser missing in $missing_desc (OSS-only build without private parsers); skipping E9a-E9e"
    return 2
}

h2_check_hello_record() {
    local label="$1" i got
    for i in 1 2; do
        got="$(curl -fsS "http://127.0.0.1:$H2_APP/hello")"
        [ "$got" = "docs at http://docs.internal/v1 (h2-watch=head-open)" ] ||
            fail "$label: GET /hello #$i returned '$got', want 'docs at http://docs.internal/v1 (h2-watch=head-open)'"
    done
}

# h2_record_scenario <label> <dep_port> <dep_cmd> <app_cmd> <hold_secs> [trigger_sigusr1] [pid_file]
h2_record_scenario() {
    local label="$1" dep_port="$2" dep_cmd="$3" app_cmd="$4" hold_secs="${5:-4}" trigger_usr1="${6:-0}" pid_file="${7:-}"
    rm -rf keploy dep.log record.log
    [ -n "$pid_file" ] && rm -f "$pid_file"
    # shellcheck disable=SC2086
    $dep_cmd >dep.log 2>&1 &
    H2_DEP_PID=$!
    # shellcheck disable=SC2034 # used by golang-linux.sh's EXIT cleanup trap when sourced
    DEP_PID="$H2_DEP_PID"
    wait_listen "$dep_port" "$H2_DEP_PID" || {
        fail "$label: h2dep did not start on port $dep_port"
        tail -30 dep.log 2>/dev/null || true
        kill "$H2_DEP_PID" 2>/dev/null || true
        wait "$H2_DEP_PID" 2>/dev/null || true
        H2_DEP_PID=""
        # shellcheck disable=SC2034 # shared with golang-linux.sh's EXIT cleanup trap
        DEP_PID=""
        return 1
    }

    # shellcheck disable=SC2024
    sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$RECORD_BIN" record -c "$app_cmd" \
        --generateGithubActions=false --disable-tele --debug >record.log 2>&1 </dev/null &
    H2_REC_PID=$!
    # shellcheck disable=SC2034 # used by golang-linux.sh's EXIT cleanup trap when sourced
    REC_PID="$H2_REC_PID"
    if ! wait_listen "$H2_APP" "$H2_REC_PID"; then
        fail "$label: h2app did not start under keploy record"
        tail -40 record.log
        stop_pid "$H2_REC_PID"
        H2_REC_PID=""
        # shellcheck disable=SC2034 # shared with golang-linux.sh's EXIT cleanup trap
        REC_PID=""
        kill "$H2_DEP_PID" 2>/dev/null || true
        wait "$H2_DEP_PID" 2>/dev/null || true
        H2_DEP_PID=""
        # shellcheck disable=SC2034 # shared with golang-linux.sh's EXIT cleanup trap
        DEP_PID=""
        return 1
    fi

    h2_check_hello_record "$label"
    wait_tests 2 "$H2_REC_PID" || fail "$label: expected 2 recorded tests, got $(test_files)"
    wait_grep 'h2dep: watch head sent proto=HTTP/2\.0' dep.log "$H2_DEP_PID" ||
        fail "$label: h2dep never sent an HTTP/2.0 watch head"
    wait_grep 'h2dep: watch open proto=HTTP/2\.0' dep.log "$H2_DEP_PID" ||
        fail "$label: h2dep never observed an open HTTP/2.0 watch"

    if [ "$trigger_usr1" = "1" ]; then
        wait_grep 'h2dep: neg-204 sent' dep.log "$H2_DEP_PID" ||
            fail "$label: h2dep never observed neg-204"
        wait_grep 'h2dep: neg-cl0 sent' dep.log "$H2_DEP_PID" ||
            fail "$label: h2dep never observed neg-cl0"
        wait_grep 'h2dep: neg-client-cancel ended by client' dep.log "$H2_DEP_PID" ||
            fail "$label: h2dep never observed client-cancelled negative stream"
        # Hold the primary watch past the 2s quiet threshold first, then open
        # neg-short-quiet via SIGUSR1 to h2app's exact PID and stop < 1s later.
        sleep "$hold_secs"
        local app_pid=""
        if [ -n "$pid_file" ] && [ -s "$pid_file" ]; then
            app_pid="$(tr -dc '0-9' <"$pid_file")"
        else
            app_pid="$(pgrep -x h2app 2>/dev/null | head -n1 || true)"
        fi
        if [ -z "$app_pid" ]; then
            fail "$label: could not locate running h2app PID for SIGUSR1"
        else
            sudo kill -USR1 "$app_pid" 2>/dev/null || true
            wait_grep 'h2dep: neg-short-quiet head sent' dep.log "$H2_DEP_PID" ||
                fail "$label: h2dep never observed neg-short-quiet head"
            sleep 0.3
        fi
    else
        sleep "$hold_secs"
    fi

    stop_pid "$H2_REC_PID"
    H2_REC_PID=""
    # shellcheck disable=SC2034 # shared with golang-linux.sh's EXIT cleanup trap
    REC_PID=""
    kill "$H2_DEP_PID" 2>/dev/null || true
    wait "$H2_DEP_PID" 2>/dev/null || true
    H2_DEP_PID=""
    # shellcheck disable=SC2034 # shared with golang-linux.sh's EXIT cleanup trap
    DEP_PID=""
    own
}

# h2_assert_after_head_replay_pass <label> <log_prefix> <app_cmd> <proven_0_or_1> [want_mode] [want_summary] [want_partial_bytes]
h2_assert_after_head_replay_pass() {
    local label="$1" log_prefix="$2" app_cmd="$3" proven="$4"
    local want_mode="${5:-h2-after-head}" want_summary="${6:-$E8_SUMMARY}" want_partial="${7:-0}"
    local before rc end_epoch fail_before="$FAIL"
    before="$(newest_run)"
    if [ "$proven" = "1" ]; then
        bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_PROVEN=1 "$REPLAY_BIN" test \
            -c "$app_cmd" --delay 3 --api-timeout 10 \
            --generateGithubActions=false --disable-tele >"${log_prefix}.log" 2>&1 </dev/null
    else
        bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test \
            -c "$app_cmd" --delay 3 --api-timeout 10 \
            --generateGithubActions=false --disable-tele >"${log_prefix}.log" 2>&1 </dev/null
    fi
    rc=$?
    end_epoch="$(date +%s)"
    own
    if [ "$proven" = "1" ]; then
        verify_ran 1 "${log_prefix}.log" || fail "$label: verify_ran failed on ${log_prefix}.log"
    fi
    if [ "$(newest_run)" = "$before" ] || [ ! -f "$(REPORT)" ]; then
        fail "$label: keploy test wrote no report (rc=$rc)"
        tail -40 "${log_prefix}.log"
        return 1
    fi
    if [ "$rc" -ne 0 ] || [ "$(set_status)" != PASSED ] || [ "$(set_success)" != 2 ] || [ "$(set_failure)" != 0 ]; then
        fail "$label: expected PASS with 2/2 tests (rc=$rc, status=$(set_status), success=$(set_success), failure=$(set_failure))"
        tail -40 "${log_prefix}.log"
        return 1
    fi
    if grep -q 'FATAL:' "${log_prefix}.log"; then
        fail "$label: h2app logged FATAL during replay"
        grep -n 'FATAL:' "${log_prefix}.log" | head -10
        return 1
    fi
    if ! grep -qE "APP: h2 watch #1 head received in .*: proto=HTTP/2\.0 status=200 version=1 mode=${want_mode}" "${log_prefix}.log"; then
        fail "$label: replay log missing immediate HTTP/2.0 watch #1 head receipt with recorded headers (mode=${want_mode})"
        grep -nE 'APP:|fault|open when|502' "${log_prefix}.log" | tail -25
        return 1
    fi
    if [ "$want_partial" -gt 0 ]; then
        if ! grep -qE "APP: h2 watch #1 partial body received \(${want_partial} bytes\):" "${log_prefix}.log"; then
            fail "$label: replay log missing exact ${want_partial}-byte partial body receipt on watch #1"
            grep -nE 'APP:|fault|open when' "${log_prefix}.log" | tail -25
            return 1
        fi
    fi
    if ! grep -qE 'APP: h2 watch #1 body blocked 1\.5s then unblocked on client cancel:' "${log_prefix}.log"; then
        fail "$label: replay log missing proof that HTTP/2 watch body blocked 1.5s then unblocked on client cancel"
        grep -nE 'APP:|fault|open when' "${log_prefix}.log" | tail -25
        return 1
    fi
    if ! grep -qE "APP: h2 watch #2 head received in .*: proto=HTTP/2\.0 status=200 version=1 mode=${want_mode}" "${log_prefix}.log"; then
        fail "$label: replay log missing re-armed watch #2 head receipt (open-at-stop mock must not be exhausted)"
        grep -nE 'APP:|fault|open when' "${log_prefix}.log" | tail -25
        return 1
    fi
    if ! grep -qF "$want_summary" "${log_prefix}.log"; then
        fail "$label: replay log missing after-head open-at-stop summary line: '$want_summary'"
        grep -nE 'fault|open when|served a mock' "${log_prefix}.log" | tail -20
        return 1
    fi
    # Server-side hold teardown bound (mirrors E6): keploy test must exit
    # promptly after the last test completes (a leaked openHold hangs teardown).
    local last_completed exit_after_last
    last_completed="$(yq -r '[.tests[].completed] | max' "$(REPORT)" 2>/dev/null)"
    case "$last_completed" in
        [0-9]*)
            exit_after_last=$((end_epoch - last_completed))
            [ "$exit_after_last" -lt 15 ] || fail "$label: keploy test exited ${exit_after_last}s after last test (want < 15s; possible leaked open hold)"
            ;;
        *)
            fail "$label: could not read test completed timestamp from $(REPORT) (got '$last_completed')"
            ;;
    esac
    local leftover_app leftover_agent
    leftover_app="$(pgrep -x h2app 2>/dev/null || true)"
    [ -z "$leftover_app" ] || fail "$label: leftover h2app process after keploy test: $leftover_app"
    if listening "$H2_APP"; then
        fail "$label: port $H2_APP is still listening after keploy test"
    fi
    leftover_agent="$(pgrep -af -- ' agent --port [0-9]+ --proxy-port [0-9]+ ' 2>/dev/null || true)"
    [ -z "$leftover_agent" ] || fail "$label: leftover agent process after keploy test: $leftover_agent"
    [ "$FAIL" -eq "$fail_before" ]
}

# h2_assert_known_old_replay <label> <log_prefix> <app_cmd> <proven_0_or_1>
# Asserts the pinned per-pairing behaviour when either side is a release before
# E9_FIXED_IN:
#   - Old replayer (E9_REP_FIXED=0) on a fixed recording (E9_REC_FIXED=1):
#       logs skipping-fault line; plain mode serves plain mock-0 (missing
#       recorded headers), KEPLOY_PROVEN=1 returns 502.
#   - Old recorder (E9_REC_FIXED=0) with fixed replayer (E9_REP_FIXED=1):
#       watch mock was left out; both plain and proven return 502.
#   - Both old (E9_REC_FIXED=0, E9_REP_FIXED=0):
#       watch mock was left out; proven returns 502, plain returns missing
#       recorded headers or 502 depending on the release matcher.
h2_assert_known_old_replay() {
    local label="$1" log_prefix="$2" app_cmd="$3" proven="$4" rc
    echo "::notice::$label: pairing (record=${RECORD_VER:-unknown}, replay=${REPLAY_VER:-unknown}) includes a release before $E9_FIXED_IN: asserting known pre-$E9_FIXED_IN HTTP/2 watch failure"
    if [ "$proven" = "1" ]; then
        bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_PROVEN=1 "$REPLAY_BIN" test \
            -c "$app_cmd" --delay 3 --api-timeout 10 \
            --generateGithubActions=false --disable-tele >"${log_prefix}.log" 2>&1 </dev/null
    else
        bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test \
            -c "$app_cmd" --delay 3 --api-timeout 10 \
            --generateGithubActions=false --disable-tele >"${log_prefix}.log" 2>&1 </dev/null
    fi
    rc=$?
    own
    if [ "$proven" = "1" ]; then
        verify_ran 1 "${log_prefix}.log" || fail "$label: verify_ran failed on ${log_prefix}.log"
    fi
    [ "$rc" -ne 0 ] || fail "$label: replay passed (rc=0); want watch failure with a release before $E9_FIXED_IN"

    if [ "$E9_REC_FIXED" -eq 1 ] && [ "$E9_REP_FIXED" -eq 0 ]; then
        grep -qF "$E8_SKIPPED" "${log_prefix}.log" || {
            fail "$label: release replayer before $E9_FIXED_IN missing '$E8_SKIPPED' for the HTTP/2 after-head mock"
            grep -nE 'skip|fault|502' "${log_prefix}.log" | tail -20
        }
        if [ "$proven" = "1" ]; then
            grep -qF "$E9_WATCH_502" "${log_prefix}.log" || {
                fail "$label: want '$E9_WATCH_502' under KEPLOY_PROVEN=1 on pre-$E9_FIXED_IN replayer"
                tail -40 "${log_prefix}.log"
            }
        else
            grep -qF "$E9_WATCH_MISSING_HDRS" "${log_prefix}.log" || {
                fail "$label: want '$E9_WATCH_MISSING_HDRS' on pre-$E9_FIXED_IN plain replayer (skips fault, serves plain mock-0)"
                tail -40 "${log_prefix}.log"
            }
        fi
    elif [ "$E9_REC_FIXED" -eq 0 ] && [ "$E9_REP_FIXED" -eq 1 ]; then
        grep -qF "$E9_WATCH_502" "${log_prefix}.log" || {
            fail "$label: want '$E9_WATCH_502' when pre-$E9_FIXED_IN recorder left out the watch mock (proven=$proven)"
            tail -40 "${log_prefix}.log"
        }
    else
        if [ "$proven" = "1" ]; then
            grep -qF "$E9_WATCH_502" "${log_prefix}.log" || {
                fail "$label: want '$E9_WATCH_502' under KEPLOY_PROVEN=1 with pre-$E9_FIXED_IN pairing"
                tail -40 "${log_prefix}.log"
            }
        else
            grep -qE 'FATAL: h2 config watch failed: 502|FATAL: h2 watch #1 missing recorded headers' "${log_prefix}.log" || {
                fail "$label: want watch failure ('502' or 'missing recorded headers') with pre-$E9_FIXED_IN pairing"
                tail -40 "${log_prefix}.log"
            }
        fi
    fi
}

# h2_check_recorded_watch_mock <label> <mocks_file> <scheme>
h2_check_recorded_watch_mock() {
    local label="$1" mocks="$2" scheme="$3"
    if [ ! -f "$mocks" ]; then
        fail "$label: mocks.yaml not found after recording"
        return 1
    fi
    local plain_h2 watch_h2
    plain_h2="$(count_mocks "$mocks" ".kind == \"Http2\" and ((.spec.req.url // \"\") | test(\"/v1/buckets/app-config\$\")) and (.spec.req.scheme // \"\") == \"$scheme\" and (.spec.resp.status_code // 0) == 200")"
    watch_h2="$(count_mocks "$mocks" ".kind == \"Http2Fault\" and ((.spec.req.url // \"\") | test(\"watch=true\")) and (.spec.req.scheme // \"\") == \"$scheme\" and .spec.fault.kind == \"timeout\" and .spec.fault.open_at_stop == true and .spec.fault.after_head == true and (.spec.resp.status_code // 0) == 200 and ((.spec.resp.headers[\"x-watch-mode\"] // .spec.resp.headers[\"X-Watch-Mode\"] // \"\") == \"h2-after-head\") and ((.spec.resp.body // \"\") == \"\") and ((.spec.fault.body_bytes // 0) == 0)")"
    echo "$label: recorded Http2 plain=$plain_h2 (scheme=$scheme), Http2Fault after-head watch=$watch_h2"
    [ "$plain_h2" -ge 1 ] || {
        fail "$label: mocks.yaml missing answered kind=Http2 (scheme=$scheme) mock for /v1/buckets/app-config"
        cat "$mocks"
        return 1
    }
    if [ "$E9_REC_FIXED" -eq 1 ]; then
        [ "$watch_h2" -ge 1 ] || {
            fail "$label: mocks.yaml missing kind=Http2Fault watch=true mock with fault {kind: timeout, open_at_stop: true, after_head: true}, scheme=$scheme, status=200, x-watch-mode=h2-after-head, empty body"
            grep -nE 'left out|not recorded as a mock|http2' record.log 2>/dev/null | tail -15
            cat "$mocks"
            return 1
        }
    else
        echo "::notice::$label: recorder (${RECORD_VER:-unknown}) is before $E9_FIXED_IN: asserting it leaves the HTTP/2 after-head watch out"
        [ "$watch_h2" -eq 0 ] || {
            fail "$label: recorder (${RECORD_VER:-unknown}) emitted $watch_h2 HTTP/2 after-head mock(s) despite being before E9_FIXED_IN=$E9_FIXED_IN; update E9_FIXED_IN"
            cat "$mocks"
            return 1
        }
    fi
    return 0
}

# h2_check_recorded_partial_mock <label> <mocks_file> <scheme> <want_hex> <want_len>
# Verifies that mocks.yaml holds an Http2Fault watch=true mock whose recorded
# .spec.resp.body matches want_hex byte-for-byte AND whose .spec.fault.body_bytes
# equals len(body) == want_len (when E9_REC_FIXED=1), or asserts 0 partial watch
# mocks when E9_REC_FIXED=0.
h2_check_recorded_partial_mock() {
    local label="$1" mocks="$2" scheme="$3" want_hex="$4" want_len="$5"
    if [ ! -f "$mocks" ]; then
        fail "$label: mocks.yaml not found after recording"
        return 1
    fi
    local plain_h2
    plain_h2="$(count_mocks "$mocks" ".kind == \"Http2\" and ((.spec.req.url // \"\") | test(\"/v1/buckets/app-config\$\")) and (.spec.req.scheme // \"\") == \"$scheme\" and (.spec.resp.status_code // 0) == 200")"
    [ "$plain_h2" -ge 1 ] || {
        fail "$label: mocks.yaml missing answered kind=Http2 (scheme=$scheme) mock"
        cat "$mocks"
        return 1
    }
    local exact_count
    exact_count="$(yq -o=json -I=0 'select(((.spec.req.url // "") | test("watch=true")))' "$mocks" 2>/dev/null | python3 -c '
import json, sys
scheme = sys.argv[1]
want_bytes = bytes.fromhex(sys.argv[2])
want_len = int(sys.argv[3])
want_str = want_bytes.decode("utf-8")
n = 0
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    d = json.loads(line)
    sp = d.get("spec") or {}
    req = sp.get("req") or {}
    f = sp.get("fault") or {}
    r = sp.get("resp") or {}
    body = r.get("body") or ""
    if (
        d.get("kind") == "Http2Fault"
        and (req.get("scheme") or "") == scheme
        and f.get("kind") == "timeout"
        and f.get("open_at_stop") is True
        and f.get("after_head") is True
        and r.get("status_code") == 200
        and body == want_str
        and len(body.encode("utf-8")) == want_len
        and f.get("body_bytes", 0) == want_len
    ):
        n += 1
print(n)
' "$scheme" "$want_hex" "$want_len")"
    echo "$label: recorded exact partial Http2Fault mocks=$exact_count (scheme=$scheme, want_len=$want_len)"
    if [ "$E9_REC_FIXED" -eq 1 ]; then
        [ "$exact_count" -ge 1 ] || {
            fail "$label: mocks.yaml missing exact partial Http2Fault watch=true mock (scheme=$scheme, body_bytes==len(body)==$want_len)"
            cat "$mocks"
            return 1
        }
    else
        echo "::notice::$label: recorder (${RECORD_VER:-unknown}) is before $E9_FIXED_IN: asserting it leaves the HTTP/2 partial-body watch out"
        [ "$exact_count" -eq 0 ] || {
            fail "$label: recorder (${RECORD_VER:-unknown}) emitted $exact_count HTTP/2 partial-body mock(s) despite being before E9_FIXED_IN=$E9_FIXED_IN; update E9_FIXED_IN"
            cat "$mocks"
            return 1
        }
    fi
    return 0
}

run_http2_after_head_legs() {
    e9_resolve_version_gate || {
        fail "E9: version gate failed"
        if [ "$_H2_SOURCED" -eq 0 ]; then
            exit 1
        fi
        return 1
    }

    local h2_cap_rc=0
    e9_check_http2_capability || h2_cap_rc=$?
    if [ "$h2_cap_rc" -eq 2 ]; then
        return 0
    elif [ "$h2_cap_rc" -ne 0 ]; then
        return 1
    fi

    local p
    for p in "$H2_APP" "$H2C_DEP" "$H2_TLS_DEP"; do
        if listening "$p"; then
            fail "E9: port $p is already in use"
            return 1
        fi
    done

    (cd "$SRC" && go build -o "$WORK/h2dep" ./h2dep && go build -o "$WORK/h2app" ./h2app && go build -o "$WORK/rawh2dep" ./rawh2dep) || {
        fail "E9: failed to build h2dep / h2app / rawh2dep"
        return 1
    }

    # -----------------------------------------------------------------------
    # E9a: Live h2c (cleartext HTTP/2) watch held after its head
    # -----------------------------------------------------------------------
    echo "== E9a: HTTP/2 (h2c) watch head sent, body held at stop (open_at_stop + after_head) =="
    mkdir -p "$WORK/e9a" && cd "$WORK/e9a" || exit 1
    rm -f keploy.yml
    local h2c_dep_cmd="$WORK/h2dep -mode=h2c -listen 127.0.0.1:$H2C_DEP -watch-sends-head"
    local h2c_app_rec="$WORK/h2app -dep-mode=h2c -listen 127.0.0.1:$H2_APP -dep http://127.0.0.1:$H2C_DEP"
    local h2c_app_rep="$h2c_app_rec -verify-cancel-after 1500ms"

    h2_record_scenario "E9a" "$H2C_DEP" "$h2c_dep_cmd" "$h2c_app_rec" 4 0
    local e9a_mocks="keploy/test-set-0/mocks.yaml"

    # Both binaries passed e9_check_http2_capability above, so missing
    # kind: Http2 mocks here is always a real recording regression.
    if [ -f "$e9a_mocks" ] && ! grep -qs '^kind: Http2' "$e9a_mocks"; then
        fail "E9a: no kind: Http2 mock recorded despite private HTTP/2 parser compiled into RECORD_BIN"
        cat "$e9a_mocks"
        return 1
    fi

    h2_check_recorded_watch_mock "E9a" "$e9a_mocks" "http"
    if [ "$E9_REC_FIXED" -eq 1 ] && [ "$E9_REP_FIXED" -eq 1 ]; then
        if h2_assert_after_head_replay_pass "E9a" "e9a-replay" "$h2c_app_rep" 0; then
            echo "E9a: PASS (h2c watch head replayed at once, body blocked 1.5s, unblocked on cancel, re-arm held)"
        fi
    else
        h2_assert_known_old_replay "E9a" "e9a-replay" "$h2c_app_rep" 0
        echo "E9a: known behaviour of release before $E9_FIXED_IN asserted"
    fi
    check_no_race "E9a"

    # -----------------------------------------------------------------------
    # E9b: Replay E9a's h2c set under KEPLOY_PROVEN=1
    # -----------------------------------------------------------------------
    echo "== E9b: replay E9a (h2c) with KEPLOY_PROVEN=1 =="
    mkdir -p "$WORK/e9b" && cd "$WORK/e9b" || exit 1
    rm -rf keploy keploy.yml
    cp -a "$WORK/e9a/keploy" ./keploy
    rm -rf keploy/reports
    if [ "$E9_REC_FIXED" -eq 1 ] && [ "$E9_REP_FIXED" -eq 1 ]; then
        if h2_assert_after_head_replay_pass "E9b" "e9b-replay" "$h2c_app_rep" 1; then
            echo "E9b: PASS (h2c KEPLOY_PROVEN=1 replay passed 2/2 with cancel + re-arm)"
        fi
    else
        h2_assert_known_old_replay "E9b" "e9b-replay" "$h2c_app_rep" 1
        echo "E9b: known behaviour of release before $E9_FIXED_IN asserted"
    fi
    check_no_race "E9b"

    # -----------------------------------------------------------------------
    # E9c: Live TLS HTTP/2 (ALPN h2) watch held after its head (plain + PROVEN)
    # -----------------------------------------------------------------------
    echo "== E9c: HTTP/2 over TLS (ALPN h2) watch head sent, body held at stop =="
    mkdir -p "$WORK/e9c" && cd "$WORK/e9c" || exit 1
    rm -f keploy.yml h2-ca.pem
    local tls_ca="$WORK/e9c/h2-ca.pem"
    local h2t_dep_cmd="$WORK/h2dep -mode=tls -listen 127.0.0.1:$H2_TLS_DEP -server-name localhost -ca-out $tls_ca -watch-sends-head"
    local h2t_app_rec="$WORK/h2app -dep-mode=tls -listen 127.0.0.1:$H2_APP -dep https://localhost:$H2_TLS_DEP -ca-cert $tls_ca"
    local h2t_app_rep="$h2t_app_rec -verify-cancel-after 1500ms"

    h2_record_scenario "E9c" "$H2_TLS_DEP" "$h2t_dep_cmd" "$h2t_app_rec" 4 0
    local e9c_mocks="keploy/test-set-0/mocks.yaml"
    h2_check_recorded_watch_mock "E9c" "$e9c_mocks" "https"

    if [ "$E9_REC_FIXED" -eq 1 ] && [ "$E9_REP_FIXED" -eq 1 ]; then
        if h2_assert_after_head_replay_pass "E9c" "e9c-replay" "$h2t_app_rep" 0; then
            echo "E9c: PASS (TLS h2 watch head replayed at once, body blocked 1.5s, unblocked on cancel, re-arm held)"
        fi
    else
        h2_assert_known_old_replay "E9c" "e9c-replay" "$h2t_app_rep" 0
        echo "E9c: known behaviour of release before $E9_FIXED_IN asserted"
    fi
    check_no_race "E9c"

    echo "== E9c-proven: replay E9c (TLS h2) with KEPLOY_PROVEN=1 =="
    mkdir -p "$WORK/e9c-proven" && cd "$WORK/e9c-proven" || exit 1
    rm -rf keploy keploy.yml
    cp -a "$WORK/e9c/keploy" ./keploy
    rm -rf keploy/reports
    if [ "$E9_REC_FIXED" -eq 1 ] && [ "$E9_REP_FIXED" -eq 1 ]; then
        if h2_assert_after_head_replay_pass "E9c-proven" "e9c-proven-replay" "$h2t_app_rep" 1; then
            echo "E9c-proven: PASS (TLS h2 KEPLOY_PROVEN=1 replay passed 2/2 with cancel + re-arm)"
        fi
    else
        h2_assert_known_old_replay "E9c-proven" "e9c-proven-replay" "$h2t_app_rep" 1
        echo "E9c-proven: known behaviour of release before $E9_FIXED_IN asserted"
    fi
    check_no_race "E9c-proven"

    # -----------------------------------------------------------------------
    # E9d: Negatives (recording exactness + replay of 204/CL0/cancel/short-quiet)
    # -----------------------------------------------------------------------
    if [ "$E9_REC_FIXED" -eq 1 ]; then
        echo "== E9d: HTTP/2 after-head negatives (record + replay 204, CL:0, client cancel, <2s quiet) =="
        mkdir -p "$WORK/e9d" && cd "$WORK/e9d" || exit 1
        rm -f keploy.yml
        local e9d_pid_file="$WORK/e9d/h2app.pid"
        local neg_app_cmd="$h2c_app_rec -run-negatives -pid-file $e9d_pid_file"
        h2_record_scenario "E9d" "$H2C_DEP" "$h2c_dep_cmd" "$neg_app_cmd" 3.5 1 "$e9d_pid_file"
        local e9d_mocks="keploy/test-set-0/mocks.yaml"
        if [ ! -f "$e9d_mocks" ]; then
            fail "E9d: mocks.yaml not found after recording"
        else
            local pos_watch neg_cancel_oas neg_short_oas neg_204_oas neg_cl0_oas
            local neg_204_plain neg_cl0_plain neg_cancel_any neg_short_any
            pos_watch="$(count_mocks "$e9d_mocks" '.kind == "Http2Fault" and ((.spec.req.url // "") | test("/v1/buckets/app-config\\?watch=true")) and .spec.fault.open_at_stop == true and .spec.fault.after_head == true')"
            neg_cancel_oas="$(count_mocks "$e9d_mocks" '((.spec.req.url // "") | test("neg-client-cancel")) and .spec.fault.open_at_stop == true')"
            neg_short_oas="$(count_mocks "$e9d_mocks" '((.spec.req.url // "") | test("neg-short-quiet")) and .spec.fault.open_at_stop == true')"
            neg_204_oas="$(count_mocks "$e9d_mocks" '((.spec.req.url // "") | test("neg-204")) and .spec.fault.open_at_stop == true')"
            neg_cl0_oas="$(count_mocks "$e9d_mocks" '((.spec.req.url // "") | test("neg-cl0")) and .spec.fault.open_at_stop == true')"
            neg_204_plain="$(count_mocks "$e9d_mocks" '.kind == "Http2" and ((.spec.req.url // "") | test("neg-204")) and (.spec.resp.status_code // 0) == 204 and ((.spec.resp.body // "") == "")')"
            neg_cl0_plain="$(count_mocks "$e9d_mocks" '.kind == "Http2" and ((.spec.req.url // "") | test("neg-cl0")) and (.spec.resp.status_code // 0) == 200 and ((.spec.resp.body // "") == "")')"
            neg_cancel_any="$(count_mocks "$e9d_mocks" '((.spec.req.url // "") | test("neg-client-cancel"))')"
            neg_short_any="$(count_mocks "$e9d_mocks" '((.spec.req.url // "") | test("neg-short-quiet"))')"
            echo "E9d: pos_watch=$pos_watch neg_204_plain=$neg_204_plain neg_cl0_plain=$neg_cl0_plain neg_cancel_any=$neg_cancel_any neg_short_any=$neg_short_any (open_at_stop: cancel=$neg_cancel_oas short=$neg_short_oas 204=$neg_204_oas cl0=$neg_cl0_oas)"
            [ "$pos_watch" -ge 1 ] || fail "E9d: positive control watch=true Http2Fault mock missing"
            [ "$neg_cancel_oas" -eq 0 ] || { fail "E9d: client-cancelled stream was wrongly recorded as open_at_stop ($neg_cancel_oas)"; cat "$e9d_mocks"; }
            [ "$neg_short_oas" -eq 0 ] || { fail "E9d: <2s quiet after-head stream was wrongly recorded as open_at_stop ($neg_short_oas)"; cat "$e9d_mocks"; }
            [ "$neg_204_oas" -eq 0 ] || { fail "E9d: 204 No Content stream was wrongly recorded as open_at_stop ($neg_204_oas)"; cat "$e9d_mocks"; }
            [ "$neg_cl0_oas" -eq 0 ] || { fail "E9d: Content-Length: 0 stream was wrongly recorded as open_at_stop ($neg_cl0_oas)"; cat "$e9d_mocks"; }
            [ "$neg_204_plain" -ge 1 ] || { fail "E9d: neg-204 must be recorded as plain Http2 204 with empty body"; cat "$e9d_mocks"; }
            [ "$neg_cl0_plain" -ge 1 ] || { fail "E9d: neg-cl0 must be recorded as plain Http2 200 with empty body"; cat "$e9d_mocks"; }
            [ "$neg_cancel_any" -eq 0 ] || { fail "E9d: client-cancelled stream must not be recorded ($neg_cancel_any)"; cat "$e9d_mocks"; }
            [ "$neg_short_any" -eq 0 ] || { fail "E9d: <2s quiet stream must not be recorded ($neg_short_any)"; cat "$e9d_mocks"; }

            if [ "$E9_REP_FIXED" -eq 1 ]; then
                echo "== E9d-replay: replay E9d set (204/CL:0 served as recorded; cancel/short-quiet miss 502; watch held) =="
                local neg_rep_cmd="$h2c_app_rep -replay-negatives"
                if h2_assert_after_head_replay_pass "E9d-replay" "e9d-replay" "$neg_rep_cmd" 0; then
                    local e9d_fail_before="$FAIL"
                    grep -qF "APP: replay neg-204 OK" e9d-replay.log || fail "E9d-replay: missing neg-204 replay confirmation"
                    grep -qF "APP: replay neg-cl0 OK" e9d-replay.log || fail "E9d-replay: missing neg-cl0 replay confirmation"
                    grep -qF "APP: replay neg-client-cancel miss as expected (status=502)" e9d-replay.log || fail "E9d-replay: missing neg-client-cancel 502 miss confirmation"
                    grep -qF "APP: replay neg-short-quiet miss as expected (status=502)" e9d-replay.log || fail "E9d-replay: missing neg-short-quiet 502 miss confirmation"
                    if [ "$FAIL" -eq "$e9d_fail_before" ]; then
                        echo "E9d-replay: PASS (204 and CL:0 served as recorded; client-cancel and <2s quiet returned 502 miss; watch held)"
                    fi
                fi
            else
                echo "::notice::E9d-replay: replayer (${REPLAY_VER:-unknown}) is before $E9_FIXED_IN; skipping E9d negative replay"
            fi
        fi
        check_no_race "E9d"
    else
        echo "::notice::E9d: recorder (${RECORD_VER:-unknown}) is before $E9_FIXED_IN; skipping E9d negative recording and replay assertions"
    fi

    # -----------------------------------------------------------------------
    # E9d-502: Negative replay control (stripped watch mock -> must 502, plain + PROVEN)
    # -----------------------------------------------------------------------
    if [ "$E9_REC_FIXED" -eq 1 ] && [ "$E9_REP_FIXED" -eq 1 ]; then
        local mode_tag proven_flag log_f e9d_rc
        for mode_tag in plain proven; do
            proven_flag=0
            [ "$mode_tag" = "proven" ] && proven_flag=1
            echo "== E9d-502 ($mode_tag): negative replay control (watch=true Http2Fault removed -> must 502) =="
            mkdir -p "$WORK/e9d-502-$mode_tag" && cd "$WORK/e9d-502-$mode_tag" || exit 1
            rm -rf keploy keploy.yml
            cp -a "$WORK/e9a/keploy" ./keploy
            rm -rf keploy/reports
            yq -i 'select((.spec.req.url // "") | test("watch=true") | not)' keploy/test-set-0/mocks.yaml
            local rem
            rem="$(count_mocks keploy/test-set-0/mocks.yaml '(.spec.req.url // "") | test("watch=true")')"
            [ "$rem" -eq 0 ] || fail "E9d-502($mode_tag): failed to strip watch=true mock from mocks.yaml"

            log_f="e9d-502-${mode_tag}-replay.log"
            if [ "$proven_flag" = "1" ]; then
                bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" KEPLOY_PROVEN=1 "$REPLAY_BIN" test \
                    -c "$h2c_app_rep" --delay 3 --api-timeout 10 \
                    --generateGithubActions=false --disable-tele >"$log_f" 2>&1 </dev/null
            else
                bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test \
                    -c "$h2c_app_rep" --delay 3 --api-timeout 10 \
                    --generateGithubActions=false --disable-tele >"$log_f" 2>&1 </dev/null
            fi
            e9d_rc=$?
            own
            if [ "$proven_flag" = "1" ]; then
                verify_ran 1 "$log_f" || fail "E9d-502($mode_tag): verify_ran failed"
            fi
            if [ "$e9d_rc" -eq 0 ]; then
                fail "E9d-502($mode_tag): negative control unexpectedly passed (rc=0) with watch=true Http2Fault removed"
            elif ! grep -qF "$E9_WATCH_502" "$log_f"; then
                fail "E9d-502($mode_tag): negative control failed (rc=$e9d_rc) without expected '$E9_WATCH_502'"
                tail -40 "$log_f"
            else
                echo "E9d-502($mode_tag): PASS (negative control failed rc=$e9d_rc with 502 as expected)"
            fi
            check_no_race "E9d-502($mode_tag)"
        done
    else
        echo "::notice::E9d-502: stripped-watch negative control requires both RECORD_BIN (${RECORD_VER:-unknown}) and REPLAY_BIN (${REPLAY_VER:-unknown}) >= $E9_FIXED_IN; skipping"
    fi

    # -----------------------------------------------------------------------
    # E9e: HTTP/2 lossless partial-body watch (17 B, 1 frame, h2c, plain + PROVEN)
    #      Also runs in pre-E9_FIXED_IN pairings to assert known old behaviour.
    # -----------------------------------------------------------------------
    local e9e_hex="7b226576656e74223a22696e6974227d0a" # '{"event":"init"}\n' (17 bytes)
    echo "== E9e: HTTP/2 (h2c) lossless partial-body watch (17 B, serve-once + head-only reconnect, plain + PROVEN) =="
    mkdir -p "$WORK/e9e" && cd "$WORK/e9e" || exit 1
    rm -f keploy.yml
    local h2p_dep_cmd="$WORK/h2dep -mode=h2c -listen 127.0.0.1:$H2C_DEP -watch-sends-head -watch-sends-partial"
    local h2p_app_rec="$WORK/h2app -dep-mode=h2c -listen 127.0.0.1:$H2_APP -dep http://127.0.0.1:$H2C_DEP -watch-expect-partial"
    local h2p_app_rep="$h2p_app_rec -verify-cancel-after 1500ms"

    h2_record_scenario "E9e" "$H2C_DEP" "$h2p_dep_cmd" "$h2p_app_rec" 4 0
    local e9e_mocks="keploy/test-set-0/mocks.yaml"
    h2_check_recorded_partial_mock "E9e" "$e9e_mocks" "http" "$e9e_hex" 17

    if [ "$E9_REC_FIXED" -eq 1 ] && [ "$E9_REP_FIXED" -eq 1 ]; then
        local e9e_summary="open when the recording stopped: upstream sent the head and 17 body bytes, held until the application closed"
        if h2_assert_after_head_replay_pass "E9e" "e9e-replay" "$h2p_app_rep" 0 "h2-after-head-partial" "$e9e_summary" 17; then
            echo "E9e: PASS (h2c partial-body plain: watch #1 exact 17 B + held until cancel; watch #2 head-only + held)"
        fi
        mkdir -p "$WORK/e9e-proven" && cd "$WORK/e9e-proven" || exit 1
        rm -rf keploy keploy.yml
        cp -a "$WORK/e9e/keploy" ./keploy
        rm -rf keploy/reports
        if h2_assert_after_head_replay_pass "E9e-proven" "e9e-proven-replay" "$h2p_app_rep" 1 "h2-after-head-partial" "$e9e_summary" 17; then
            echo "E9e-proven: PASS (h2c partial-body KEPLOY_PROVEN=1: watch #1 exact 17 B + held; watch #2 head-only + held)"
        fi
        check_no_race "E9e"
    else
        h2_assert_known_old_replay "E9e" "e9e-replay" "$h2p_app_rep" 0
        echo "E9e: known behaviour of release before $E9_FIXED_IN asserted (plain)"
        mkdir -p "$WORK/e9e-proven" && cd "$WORK/e9e-proven" || exit 1
        rm -rf keploy keploy.yml
        cp -a "$WORK/e9e/keploy" ./keploy
        rm -rf keploy/reports
        h2_assert_known_old_replay "E9e-proven" "e9e-proven-replay" "$h2p_app_rep" 1
        echo "E9e-proven: known behaviour of release before $E9_FIXED_IN asserted (KEPLOY_PROVEN=1)"
        check_no_race "E9e"
        echo "::notice::E9e-mf/E9e-2set/E9e-tls/E9e-split: extended partial-body checks require both RECORD_BIN (${RECORD_VER:-unknown}) and REPLAY_BIN (${REPLAY_VER:-unknown}) >= $E9_FIXED_IN; skipping"
        return 0
    fi

    # -----------------------------------------------------------------------
    # E9e-mf: Multi-frame partial body (3 DATA frames, 30 B, 150ms apart, plain + PROVEN)
    # -----------------------------------------------------------------------
    # '{"a":1}\n{"bb":22}\n{"ccc":333}\n' (30 bytes)
    local mf_hex="7b2261223a317d0a7b226262223a32327d0a7b22636363223a3333337d0a"
    echo "== E9e-mf: HTTP/2 (h2c) multi-frame partial body (3 DATA frames, 30 B, plain + PROVEN) =="
    mkdir -p "$WORK/e9e-mf" && cd "$WORK/e9e-mf" || exit 1
    rm -f keploy.yml
    local mf_dep_cmd="$WORK/h2dep -mode=h2c -listen 127.0.0.1:$H2C_DEP -watch-sends-head -watch-sends-partial -partial-payload-hex $mf_hex -partial-frames 3"
    local mf_app_rec="$WORK/h2app -dep-mode=h2c -listen 127.0.0.1:$H2_APP -dep http://127.0.0.1:$H2C_DEP -watch-expect-partial -partial-payload-hex $mf_hex"
    local mf_app_rep="$mf_app_rec -verify-cancel-after 1500ms"

    h2_record_scenario "E9e-mf" "$H2C_DEP" "$mf_dep_cmd" "$mf_app_rec" 4 0
    local mf_frames
    mf_frames="$(grep -c 'h2dep: partial DATA frame ' dep.log 2>/dev/null || echo 0)"
    [ "$mf_frames" -eq 3 ] || fail "E9e-mf: expected 3 flushed DATA frames in dep.log, got $mf_frames"
    h2_check_recorded_partial_mock "E9e-mf" "keploy/test-set-0/mocks.yaml" "http" "$mf_hex" 30
    local mf_summary="open when the recording stopped: upstream sent the head and 30 body bytes, held until the application closed"
    if h2_assert_after_head_replay_pass "E9e-mf" "e9e-mf-replay" "$mf_app_rep" 0 "h2-after-head-partial" "$mf_summary" 30; then
        echo "E9e-mf: PASS (3 DATA frames / 30 B plain: exact once on watch #1, head-only re-arm)"
    fi
    mkdir -p "$WORK/e9e-mf-proven" && cd "$WORK/e9e-mf-proven" || exit 1
    rm -rf keploy keploy.yml
    cp -a "$WORK/e9e-mf/keploy" ./keploy
    rm -rf keploy/reports
    if h2_assert_after_head_replay_pass "E9e-mf-proven" "e9e-mf-proven-replay" "$mf_app_rep" 1 "h2-after-head-partial" "$mf_summary" 30; then
        echo "E9e-mf-proven: PASS (3 DATA frames / 30 B KEPLOY_PROVEN=1: exact once on watch #1, head-only re-arm)"
    fi
    check_no_race "E9e-mf"

    # -----------------------------------------------------------------------
    # E9e-2set: Once-per-pass across two test sets (test-set-0 and test-set-1)
    # -----------------------------------------------------------------------
    echo "== E9e-2set: partial body delivered once per pass across two test sets =="
    mkdir -p "$WORK/e9e-2set" && cd "$WORK/e9e-2set" || exit 1
    rm -rf keploy keploy.yml
    cp -a "$WORK/e9e-mf/keploy" ./keploy
    rm -rf keploy/reports
    cp -a keploy/test-set-0 keploy/test-set-1
    bounded 240 sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test \
        -c "$mf_app_rep" --delay 3 --api-timeout 10 \
        --generateGithubActions=false --disable-tele >e9e-2set-replay.log 2>&1 </dev/null
    local two_rc=$?
    own
    local r0 r1 s0 s1 np nf
    r0="$(newest_run)/test-set-0-report.yaml"
    r1="$(newest_run)/test-set-1-report.yaml"
    s0="$(yq -r '.status + " " + (.success|tostring)' "$r0" 2>/dev/null)"
    s1="$(yq -r '.status + " " + (.success|tostring)' "$r1" 2>/dev/null)"
    np="$(grep -c 'APP: h2 watch #1 partial body received (30 bytes)' e9e-2set-replay.log || true)"
    nf="$(grep -c 'FATAL:' e9e-2set-replay.log || true)"
    echo "E9e-2set: rc=$two_rc set0='$s0' set1='$s1' watch#1-partial-receipts=$np FATAL=$nf"
    if [ "$two_rc" -eq 0 ] && [ "$s0" = "PASSED 2" ] && [ "$s1" = "PASSED 2" ] && [ "$np" -eq 2 ] && [ "$nf" -eq 0 ]; then
        echo "E9e-2set: PASS (each test set received the 30 B once on watch #1, head-only re-arm, both sets PASSED 2/2)"
    else
        fail "E9e-2set: expected rc=0, set0='PASSED 2', set1='PASSED 2', receipts=2, FATAL=0 (got rc=$two_rc set0='$s0' set1='$s1' receipts=$np FATAL=$nf)"
        grep -nE 'APP:|FATAL:' e9e-2set-replay.log | tail -20
    fi
    check_no_race "E9e-2set"

    # -----------------------------------------------------------------------
    # E9e-tls: Partial body over TLS ALPN h2 (17 B, plain + PROVEN)
    # -----------------------------------------------------------------------
    echo "== E9e-tls: HTTP/2 over TLS (ALPN h2) partial body (17 B, plain + PROVEN) =="
    mkdir -p "$WORK/e9e-tls" && cd "$WORK/e9e-tls" || exit 1
    rm -f keploy.yml h2-ca.pem
    local tls_p_ca="$WORK/e9e-tls/h2-ca.pem"
    local h2tp_dep_cmd="$WORK/h2dep -mode=tls -listen 127.0.0.1:$H2_TLS_DEP -server-name localhost -ca-out $tls_p_ca -watch-sends-head -watch-sends-partial"
    local h2tp_app_rec="$WORK/h2app -dep-mode=tls -listen 127.0.0.1:$H2_APP -dep https://localhost:$H2_TLS_DEP -ca-cert $tls_p_ca -watch-expect-partial"
    local h2tp_app_rep="$h2tp_app_rec -verify-cancel-after 1500ms"

    h2_record_scenario "E9e-tls" "$H2_TLS_DEP" "$h2tp_dep_cmd" "$h2tp_app_rec" 4 0
    h2_check_recorded_partial_mock "E9e-tls" "keploy/test-set-0/mocks.yaml" "https" "$e9e_hex" 17
    if h2_assert_after_head_replay_pass "E9e-tls" "e9e-tls-replay" "$h2tp_app_rep" 0 "h2-after-head-partial" "$e9e_summary" 17; then
        echo "E9e-tls: PASS (TLS h2 partial-body plain: exact 17 B once on watch #1, head-only re-arm)"
    fi
    mkdir -p "$WORK/e9e-tls-proven" && cd "$WORK/e9e-tls-proven" || exit 1
    rm -rf keploy keploy.yml
    cp -a "$WORK/e9e-tls/keploy" ./keploy
    rm -rf keploy/reports
    if h2_assert_after_head_replay_pass "E9e-tls-proven" "e9e-tls-proven-replay" "$h2tp_app_rep" 1 "h2-after-head-partial" "$e9e_summary" 17; then
        echo "E9e-tls-proven: PASS (TLS h2 partial-body KEPLOY_PROVEN=1: exact 17 B once on watch #1, head-only re-arm)"
    fi
    check_no_race "E9e-tls"

    # -----------------------------------------------------------------------
    # E9e-split: Raw h2c DATA frame split across stop (35 B declared, 10 B sent)
    #            Pins head-only recording (incomplete frame not counted); plain
    #            replays head-only and KEPLOY_PROVEN=1 verifies no synthetic Date.
    # -----------------------------------------------------------------------
    echo "== E9e-split: raw h2c DATA frame split across stop (head-only pinned; PROVEN verifies no synthetic Date) =="
    mkdir -p "$WORK/e9e-split" && cd "$WORK/e9e-split" || exit 1
    rm -f keploy.yml
    local split_dep_cmd="$WORK/rawh2dep -listen 127.0.0.1:$H2C_DEP"
    local split_app_rec="$WORK/h2app -dep-mode=h2c -listen 127.0.0.1:$H2_APP -dep http://127.0.0.1:$H2C_DEP -forbid-date-header"
    local split_app_rep_plain="$WORK/h2app -dep-mode=h2c -listen 127.0.0.1:$H2_APP -dep http://127.0.0.1:$H2C_DEP -verify-cancel-after 1500ms"
    local split_app_rep_proven="$split_app_rec -verify-cancel-after 1500ms"

    h2_record_scenario "E9e-split" "$H2C_DEP" "$split_dep_cmd" "$split_app_rec" 4 0
    h2_check_recorded_watch_mock "E9e-split" "keploy/test-set-0/mocks.yaml" "http"
    if h2_assert_after_head_replay_pass "E9e-split" "e9e-split-replay" "$split_app_rep_plain" 0; then
        echo "E9e-split: PASS (split DATA frame recorded head-only, replayed head-only plain, held + re-arm)"
    fi
    mkdir -p "$WORK/e9e-split-proven" && cd "$WORK/e9e-split-proven" || exit 1
    rm -rf keploy keploy.yml
    cp -a "$WORK/e9e-split/keploy" ./keploy
    rm -rf keploy/reports
    if h2_assert_after_head_replay_pass "E9e-split-proven" "e9e-split-proven-replay" "$split_app_rep_proven" 1; then
        echo "E9e-split-proven: PASS (split DATA frame KEPLOY_PROVEN=1 replayed head-only with no synthetic Date, held + re-arm)"
    fi
    check_no_race "E9e-split"
}

if [ "$_H2_SOURCED" -eq 0 ]; then
    run_http2_after_head_legs
    cd "$WORK" || true
    if [ "$FAIL" -ne 0 ]; then
        echo "$FAIL check(s) failed"
        exit 1
    fi
    if [ "$E9_REC_FIXED" -eq 1 ] && [ "$E9_REP_FIXED" -eq 1 ]; then
        echo "all E9 HTTP/2 after-head checks passed"
    else
        echo "all E9 HTTP/2 after-head checks passed (asserted known behaviour for release before $E9_FIXED_IN)"
    fi
fi
