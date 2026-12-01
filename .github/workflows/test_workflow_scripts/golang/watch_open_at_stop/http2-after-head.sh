#!/usr/bin/env bash
# HTTP/2 after-head open-at-stop E2E legs (E9a-E9d) for watch_open_at_stop.
#
# Can be sourced by watch_open_at_stop/golang-linux.sh (reusing its WORK,
# RECORD_BIN, REPLAY_BIN, E8_FIXED_IN, E8_REC_FIXED, E8_REP_FIXED, FAIL, and
# helpers) OR executed standalone for targeted runs and unit tests.
#
# Scenarios:
#   E9a: Live h2c (cleartext HTTP/2) watch whose upstream sends its 200 head
#        (with recorded headers) at once and holds the body past the 2s quiet
#        threshold. On replay (dep down), asserts HTTP/2.0 (never downgraded),
#        head received immediately, body Read() blocks for 1.5s with zero early
#        EOF, client cancel() unblocks Read() promptly with a cancel error,
#        re-armed watch #2 receives head again without exhausting the mock,
#        both /hello tests pass 2/2, E8_SUMMARY is logged, and teardown is clean.
#   E9b: Replay E9a's set under KEPLOY_PROVEN=1 with the same cancel + re-arm
#        checks and verify_ran 1.
#   E9c: Live TLS HTTP/2 (ALPN h2, real ephemeral CA verification via
#        SystemCertPool + -ca-cert, zero InsecureSkipVerify) record + plain
#        replay + KEPLOY_PROVEN=1 replay with the same cancel + re-arm checks.
#   E9d: Live negatives:
#          - neg-client-cancel: client cancels stream before record stop -> 0
#            open_at_stop mocks;
#          - neg-short-quiet: head sent < 2s before record stop -> 0
#            open_at_stop mocks;
#          - neg-204: bodyless 204 No Content -> 0 open_at_stop mocks;
#          - neg-cl0: bodyless 200 Content-Length: 0 -> 0 open_at_stop mocks;
#          - E9d-502: E9a recording with the watch=true Http2Fault mock removed
#            fails replay with 502 (proving replay depended on the mock).
#   E9e: Live h2c lossless partial-body watch (200 head + 17 initial body bytes
#        sent, rest held past 2s quiet). Asserts Http2Fault with body_bytes=17;
#        on replay (dep down), watch #1 receives head + exact 17 bytes then
#        blocks 1.5s until client cancel, and re-armed watch #2 receives
#        head-only (0 re-delivered body bytes) and holds cleanly.
#
# Version gate (E8_FIXED_IN=3.7.42):
#   - Both sides dev/SHA or >= 3.7.42: full E9a-E9d assertions.
#   - Recorder < 3.7.42: asserts plain Http2 fetch recorded, 0 after-head
#     Http2Fault mocks recorded, left-out log line present, and replay fails
#     on watch 502 (never silently skipped).
#   - Replayer < 3.7.42: asserts full recording + negatives, and replay fails
#     on watch 502 with the "skipping a mock whose fault this keploy cannot
#     enact" log line.
#   - Unrecognized version string: fails closed (exit 1).

_H2_SOURCED=0
if [ "${BASH_SOURCE[0]}" != "$0" ]; then
    _H2_SOURCED=1
fi

if [ "$_H2_SOURCED" -eq 0 ]; then
    # shellcheck source=../../sudo_env.sh
    source "$(dirname "${BASH_SOURCE[0]}")/../../sudo_env.sh" || exit 1
    # shellcheck source=../../hang_guard.sh
    source "$(dirname "${BASH_SOURCE[0]}")/../../hang_guard.sh" || exit 1
    set -uo pipefail

    RECORD_BIN="${RECORD_BIN:-keploy}"
    REPLAY_BIN="${REPLAY_BIN:-$RECORD_BIN}"
    SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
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
        local sudo_pid="$1" child
        child="$(pgrep -P "$sudo_pid" 2>/dev/null | head -n1)"
        [ -n "$child" ] && sudo kill -INT "$child" 2>/dev/null
        wait "$sudo_pid" 2>/dev/null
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
    bin_version() {
        local out ver
        out="$("$1" --version 2>/dev/null)" || return 1
        ver="$(printf '%s\n' "$out" | sed -nE 's/^Keploy[[:space:]]+v?([^[:space:]]+).*/\1/p' | tail -n1)"
        [ -n "$ver" ] || return 1
        printf '%s\n' "$ver"
    }
    version_supports_after_head() {
        local ver="$1" maj min pat rest
        if [[ "$ver" =~ ^([0-9]+)\.([0-9]+)\.([0-9]+)(.*)$ ]]; then
            maj="${BASH_REMATCH[1]}"
            min="${BASH_REMATCH[2]}"
            pat="${BASH_REMATCH[3]}"
            rest="${BASH_REMATCH[4]}"
            if (( 10#$maj != 3 )); then
                (( 10#$maj > 3 )) && return 0 || return 1
            fi
            if (( 10#$min != 7 )); then
                (( 10#$min > 7 )) && return 0 || return 1
            fi
            if (( 10#$pat != 42 )); then
                (( 10#$pat > 42 )) && return 0 || return 1
            fi
            [[ "$rest" != -* ]] && return 0 || return 1
        fi
        if [[ "$ver" =~ ^[0-9]+-dev$ ]] || [[ "$ver" =~ ^[0-9a-fA-F]{7,64}(-dirty)?$ ]]; then
            return 0
        fi
        return 2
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
E8_SUMMARY="${E8_SUMMARY:-open when the recording stopped: upstream sent the head and 0 body bytes, held until the application closed, as recorded}"
E8_SKIPPED="${E8_SKIPPED:-skipping a mock whose fault this keploy cannot enact}"
E9_WATCH_502="FATAL: h2 config watch failed: 502"

# Resolve E8/E9 version gate when invoked standalone (when sourced from
# golang-linux.sh, E8_REC_FIXED and E8_REP_FIXED are already resolved).
e9_resolve_version_gate() {
    if [ -n "${E8_REC_FIXED:-}" ] && [ -n "${E8_REP_FIXED:-}" ]; then
        return 0
    fi
    RECORD_VER="$(bin_version "$RECORD_BIN" || true)"
    REPLAY_VER="$(bin_version "$REPLAY_BIN" || true)"
    E8_REC_FIXED=0
    E8_REP_FIXED=0
    if [ -z "$RECORD_VER" ] || [ -z "$REPLAY_VER" ]; then
        echo "::error::E9: could not determine binary version (RECORD_BIN='$RECORD_BIN' -> '$RECORD_VER', REPLAY_BIN='$REPLAY_BIN' -> '$REPLAY_VER')"
        return 1
    fi
    local rec_ah rep_ah
    version_supports_after_head "$RECORD_VER"
    rec_ah=$?
    version_supports_after_head "$REPLAY_VER"
    rep_ah=$?
    if [ "$rec_ah" -eq 2 ] || [ "$rep_ah" -eq 2 ]; then
        echo "::error::E9: unrecognized binary version string (RECORD_BIN='$RECORD_VER', REPLAY_BIN='$REPLAY_VER')"
        return 1
    fi
    [ "$rec_ah" -eq 0 ] && E8_REC_FIXED=1
    [ "$rep_ah" -eq 0 ] && E8_REP_FIXED=1
    echo "E9: record=$RECORD_VER (after_head=$E8_REC_FIXED) replay=$REPLAY_VER (after_head=$E8_REP_FIXED) fixed_in=$E8_FIXED_IN"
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

    echo "::notice::E9: private Http2 parser missing in $missing_desc (OSS-only build without private parsers); skipping E9a-E9d (and E9e)"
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

# h2_record_scenario <label> <dep_port> <dep_cmd> <app_cmd> <hold_secs> [trigger_sigusr1]
h2_record_scenario() {
    local label="$1" dep_port="$2" dep_cmd="$3" app_cmd="$4" hold_secs="${5:-4}" trigger_usr1="${6:-0}"
    rm -rf keploy dep.log record.log
    # shellcheck disable=SC2086
    $dep_cmd >dep.log 2>&1 &
    H2_DEP_PID=$!
    # shellcheck disable=SC2034 # used by golang-linux.sh's EXIT cleanup trap when sourced
    DEP_PID="$H2_DEP_PID"
    wait_listen "$dep_port" "$H2_DEP_PID" || {
        fail "$label: h2dep did not start on port $dep_port"
        tail -30 dep.log 2>/dev/null || true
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
        kill "$H2_DEP_PID" 2>/dev/null || true
        wait "$H2_DEP_PID" 2>/dev/null || true
        H2_DEP_PID=""
        # shellcheck disable=SC2034 # shared with golang-linux.sh's EXIT cleanup trap
        DEP_PID=""
        H2_REC_PID=""
        # shellcheck disable=SC2034 # shared with golang-linux.sh's EXIT cleanup trap
        REC_PID=""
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
        # neg-short-quiet via SIGUSR1 and stop < 1s later.
        sleep "$hold_secs"
        local app_pids
        app_pids="$(pgrep -f -- "$WORK/h2app" 2>/dev/null || true)"
        if [ -z "$app_pids" ]; then
            fail "$label: could not locate running h2app PID for SIGUSR1"
        else
            # shellcheck disable=SC2086
            sudo kill -USR1 $app_pids 2>/dev/null || true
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
    local before rc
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
    local leftover_app leftover_agent
    leftover_app="$(pgrep -af -- "$WORK/h2app" 2>/dev/null || true)"
    [ -z "$leftover_app" ] || fail "$label: leftover h2app process after keploy test: $leftover_app"
    if listening "$H2_APP"; then
        fail "$label: port $H2_APP is still listening after keploy test"
    fi
    leftover_agent="$(pgrep -af -- ' agent --port [0-9]+ --proxy-port [0-9]+ ' 2>/dev/null || true)"
    [ -z "$leftover_agent" ] || fail "$label: leftover agent process after keploy test: $leftover_agent"
    return 0
}

# h2_assert_known_old_replay <label> <log_prefix> <app_cmd> <proven_0_or_1>
h2_assert_known_old_replay() {
    local label="$1" log_prefix="$2" app_cmd="$3" proven="$4" rc
    echo "::notice::$label: pairing (record=${RECORD_VER:-unknown}, replay=${REPLAY_VER:-unknown}) includes a release before $E8_FIXED_IN: asserting HTTP/2 watch replay fails on 502"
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
    [ "$rc" -ne 0 ] || fail "$label: replay passed (rc=0); want watch failure with a release before $E8_FIXED_IN"
    if [ "$proven" = "1" ]; then
        grep -qF "$E9_WATCH_502" "${log_prefix}.log" || {
            fail "$label: want '$E9_WATCH_502' under KEPLOY_PROVEN=1 with a release before $E8_FIXED_IN"
            tail -40 "${log_prefix}.log"
        }
    else
        # Pre-3.7.42 releases fail the watch either with 502 (strict query-key
        # matcher) or, in v3.7.41 non-proven mode, by serving plain mock-0
        # without the watch's recorded headers. Both are hard watch failures.
        grep -qE 'FATAL: h2 config watch failed: 502|FATAL: h2 watch #1 missing recorded headers' "${log_prefix}.log" || {
            fail "$label: want watch failure ('502' or 'missing recorded headers') with a release before $E8_FIXED_IN"
            tail -40 "${log_prefix}.log"
        }
    fi
    if [ "$E8_REC_FIXED" -eq 1 ]; then
        grep -qF "$E8_SKIPPED" "${log_prefix}.log" || {
            fail "$label: release replayer before $E8_FIXED_IN missing '$E8_SKIPPED' for the HTTP/2 after-head mock"
            grep -nE 'skip|fault|502' "${log_prefix}.log" | tail -20
        }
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
    watch_h2="$(count_mocks "$mocks" ".kind == \"Http2Fault\" and ((.spec.req.url // \"\") | test(\"watch=true\")) and (.spec.req.scheme // \"\") == \"$scheme\" and .spec.fault.kind == \"timeout\" and .spec.fault.open_at_stop == true and .spec.fault.after_head == true and (.spec.resp.status_code // 0) == 200 and ((.spec.resp.headers[\"x-watch-mode\"] // .spec.resp.headers[\"X-Watch-Mode\"] // \"\") == \"h2-after-head\") and ((.spec.resp.body // \"\") == \"\")")"
    echo "$label: recorded Http2 plain=$plain_h2 (scheme=$scheme), Http2Fault after-head watch=$watch_h2"
    [ "$plain_h2" -ge 1 ] || {
        fail "$label: mocks.yaml missing answered kind=Http2 (scheme=$scheme) mock for /v1/buckets/app-config"
        cat "$mocks"
        return 1
    }
    if [ "$E8_REC_FIXED" -eq 1 ]; then
        [ "$watch_h2" -ge 1 ] || {
            fail "$label: mocks.yaml missing kind=Http2Fault watch=true mock with fault {kind: timeout, open_at_stop: true, after_head: true}, scheme=$scheme, status=200, x-watch-mode=h2-after-head"
            grep -nE 'left out|not recorded as a mock|http2' record.log | tail -15
            cat "$mocks"
            return 1
        }
    else
        echo "::notice::$label: recorder (${RECORD_VER:-unknown}) is before $E8_FIXED_IN: asserting it leaves the HTTP/2 after-head watch out"
        [ "$watch_h2" -eq 0 ] || fail "$label: recorder (${RECORD_VER:-unknown} < $E8_FIXED_IN) recorded an HTTP/2 after-head watch; check E8_FIXED_IN"
    fi
    return 0
}

run_http2_after_head_legs() {
    e9_resolve_version_gate || {
        if [ "$_H2_SOURCED" -eq 1 ]; then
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

    (cd "$SRC" && go build -o "$WORK/h2dep" ./h2dep && go build -o "$WORK/h2app" ./h2app) || {
        fail "E9: failed to build h2dep / h2app"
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
    if [ "$E8_REC_FIXED" -eq 1 ] && [ "$E8_REP_FIXED" -eq 1 ]; then
        if h2_assert_after_head_replay_pass "E9a" "e9a-replay" "$h2c_app_rep" 0; then
            echo "E9a: PASS (h2c watch head replayed at once, body blocked 1.5s, unblocked on cancel, re-arm held)"
        fi
    else
        h2_assert_known_old_replay "E9a" "e9a-replay" "$h2c_app_rep" 0
        echo "E9a: known behaviour of release before $E8_FIXED_IN asserted"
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
    if [ "$E8_REC_FIXED" -eq 1 ] && [ "$E8_REP_FIXED" -eq 1 ]; then
        if h2_assert_after_head_replay_pass "E9b" "e9b-replay" "$h2c_app_rep" 1; then
            echo "E9b: PASS (h2c KEPLOY_PROVEN=1 replay passed 2/2 with cancel + re-arm)"
        fi
    else
        h2_assert_known_old_replay "E9b" "e9b-replay" "$h2c_app_rep" 1
        echo "E9b: known behaviour of release before $E8_FIXED_IN asserted"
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

    if [ "$E8_REC_FIXED" -eq 1 ] && [ "$E8_REP_FIXED" -eq 1 ]; then
        if h2_assert_after_head_replay_pass "E9c" "e9c-replay" "$h2t_app_rep" 0; then
            echo "E9c: PASS (TLS h2 watch head replayed at once, body blocked 1.5s, unblocked on cancel, re-arm held)"
        fi
    else
        h2_assert_known_old_replay "E9c" "e9c-replay" "$h2t_app_rep" 0
        echo "E9c: known behaviour of release before $E8_FIXED_IN asserted"
    fi
    check_no_race "E9c"

    echo "== E9c-proven: replay E9c (TLS h2) with KEPLOY_PROVEN=1 =="
    mkdir -p "$WORK/e9c-proven" && cd "$WORK/e9c-proven" || exit 1
    rm -rf keploy keploy.yml
    cp -a "$WORK/e9c/keploy" ./keploy
    rm -rf keploy/reports
    if [ "$E8_REC_FIXED" -eq 1 ] && [ "$E8_REP_FIXED" -eq 1 ]; then
        if h2_assert_after_head_replay_pass "E9c-proven" "e9c-proven-replay" "$h2t_app_rep" 1; then
            echo "E9c-proven: PASS (TLS h2 KEPLOY_PROVEN=1 replay passed 2/2 with cancel + re-arm)"
        fi
    else
        h2_assert_known_old_replay "E9c-proven" "e9c-proven-replay" "$h2t_app_rep" 1
        echo "E9c-proven: known behaviour of release before $E8_FIXED_IN asserted"
    fi
    check_no_race "E9c-proven"

    # -----------------------------------------------------------------------
    # E9d: Negatives (client pre-stop cancel, <2s quiet head, 204, CL:0,
    #      and stripped-mock 502 replay control)
    # -----------------------------------------------------------------------
    if [ "$E8_REC_FIXED" -eq 1 ]; then
        echo "== E9d: HTTP/2 after-head recording negatives (client cancel, <2s quiet, 204, CL:0) =="
        mkdir -p "$WORK/e9d" && cd "$WORK/e9d" || exit 1
        rm -f keploy.yml
        local neg_app_cmd="$h2c_app_rec -run-negatives"
        h2_record_scenario "E9d" "$H2C_DEP" "$h2c_dep_cmd" "$neg_app_cmd" 3.5 1
        local e9d_mocks="keploy/test-set-0/mocks.yaml"
        if [ ! -f "$e9d_mocks" ]; then
            fail "E9d: mocks.yaml not found after recording"
        else
            local pos_watch neg_cancel neg_short neg_204 neg_cl0
            pos_watch="$(count_mocks "$e9d_mocks" '.kind == "Http2Fault" and ((.spec.req.url // "") | test("/v1/buckets/app-config\\?watch=true")) and .spec.fault.open_at_stop == true and .spec.fault.after_head == true')"
            neg_cancel="$(count_mocks "$e9d_mocks" '((.spec.req.url // "") | test("neg-client-cancel")) and .spec.fault.open_at_stop == true')"
            neg_short="$(count_mocks "$e9d_mocks" '((.spec.req.url // "") | test("neg-short-quiet")) and .spec.fault.open_at_stop == true')"
            neg_204="$(count_mocks "$e9d_mocks" '((.spec.req.url // "") | test("neg-204")) and .spec.fault.open_at_stop == true')"
            neg_cl0="$(count_mocks "$e9d_mocks" '((.spec.req.url // "") | test("neg-cl0")) and .spec.fault.open_at_stop == true')"
            echo "E9d: pos_watch=$pos_watch neg_client_cancel=$neg_cancel neg_short_quiet=$neg_short neg_204=$neg_204 neg_cl0=$neg_cl0"
            [ "$pos_watch" -ge 1 ] || fail "E9d: positive control watch=true Http2Fault mock missing"
            [ "$neg_cancel" -eq 0 ] || { fail "E9d: client-cancelled stream was wrongly recorded as open_at_stop ($neg_cancel)"; cat "$e9d_mocks"; }
            [ "$neg_short" -eq 0 ] || { fail "E9d: <2s quiet after-head stream was wrongly recorded as open_at_stop ($neg_short)"; cat "$e9d_mocks"; }
            [ "$neg_204" -eq 0 ] || { fail "E9d: 204 No Content stream was wrongly recorded as open_at_stop ($neg_204)"; cat "$e9d_mocks"; }
            [ "$neg_cl0" -eq 0 ] || { fail "E9d: Content-Length: 0 stream was wrongly recorded as open_at_stop ($neg_cl0)"; cat "$e9d_mocks"; }
        fi
        check_no_race "E9d"
    fi

    if [ "$E8_REC_FIXED" -eq 1 ] && [ "$E8_REP_FIXED" -eq 1 ]; then
        echo "== E9d-502: negative replay control (watch=true Http2Fault removed -> must 502) =="
        mkdir -p "$WORK/e9d-502" && cd "$WORK/e9d-502" || exit 1
        rm -rf keploy keploy.yml
        cp -a "$WORK/e9a/keploy" ./keploy
        rm -rf keploy/reports
        yq -i 'select((.spec.req.url // "") | test("watch=true") | not)' keploy/test-set-0/mocks.yaml
        local rem
        rem="$(count_mocks keploy/test-set-0/mocks.yaml '(.spec.req.url // "") | test("watch=true")')"
        [ "$rem" -eq 0 ] || fail "E9d-502: failed to strip watch=true mock from mocks.yaml"

        bounded 180 sudo env PATH="$PATH" "${SUDO_ENV[@]}" "$REPLAY_BIN" test \
            -c "$h2c_app_rep" --delay 3 --api-timeout 10 \
            --generateGithubActions=false --disable-tele >e9d-502-replay.log 2>&1 </dev/null
        local e9d_rc=$?
        own
        if [ "$e9d_rc" -eq 0 ]; then
            fail "E9d-502: negative control unexpectedly passed (rc=0) with watch=true Http2Fault removed"
        elif ! grep -qF "$E9_WATCH_502" e9d-502-replay.log; then
            fail "E9d-502: negative control failed (rc=$e9d_rc) without expected '$E9_WATCH_502'"
            tail -40 e9d-502-replay.log
        else
            echo "E9d-502: PASS (negative control failed rc=$e9d_rc with 502 as expected)"
        fi
        check_no_race "E9d-502"

        # -------------------------------------------------------------------
        # E9e: HTTP/2 lossless partial-body watch (200 head + 17 initial body
        #      bytes sent, rest held; watch #1 gets exact 17 bytes + hold until
        #      client cancel, watch #2 reconnect gets head-only 0 body bytes)
        # -------------------------------------------------------------------
        echo "== E9e: HTTP/2 (h2c) lossless partial-body watch (serve-once + head-only reconnect) =="
        mkdir -p "$WORK/e9e" && cd "$WORK/e9e" || exit 1
        rm -f keploy.yml
        local h2p_dep_cmd="$WORK/h2dep -mode=h2c -listen 127.0.0.1:$H2C_DEP -watch-sends-head -watch-sends-partial"
        local h2p_app_rec="$WORK/h2app -dep-mode=h2c -listen 127.0.0.1:$H2_APP -dep http://127.0.0.1:$H2C_DEP -watch-expect-partial"
        local h2p_app_rep="$h2p_app_rec -verify-cancel-after 1500ms"

        h2_record_scenario "E9e" "$H2C_DEP" "$h2p_dep_cmd" "$h2p_app_rec" 4 0
        local e9e_mocks="keploy/test-set-0/mocks.yaml"
        if [ ! -f "$e9e_mocks" ]; then
            fail "E9e: mocks.yaml not found after recording"
        else
            local e9e_watch e9e_bytes
            e9e_watch="$(count_mocks "$e9e_mocks" '.kind == "Http2Fault" and ((.spec.req.url // "") | test("watch=true")) and .spec.fault.kind == "timeout" and .spec.fault.open_at_stop == true and .spec.fault.after_head == true and (.spec.fault.body_bytes // 0) == 17 and (.spec.resp.status_code // 0) == 200')"
            e9e_bytes="$(yq -N 'select(.kind == "Http2Fault" and ((.spec.req.url // "") | test("watch=true")) and .spec.fault.open_at_stop == true and .spec.fault.after_head == true) | .spec.fault.body_bytes' "$e9e_mocks" | head -n1)"
            echo "E9e: recorded partial-body Http2Fault mocks=$e9e_watch body_bytes=${e9e_bytes:-0}"
            [ "$e9e_watch" -ge 1 ] || {
                fail "E9e: mocks.yaml missing partial-body Http2Fault watch=true mock with body_bytes=17"
                cat "$e9e_mocks"
            }
            local e9e_summary="open when the recording stopped: upstream sent the head and ${e9e_bytes:-17} body bytes, held until the application closed"
            if h2_assert_after_head_replay_pass "E9e" "e9e-replay" "$h2p_app_rep" 0 "h2-after-head-partial" "$e9e_summary" 17; then
                echo "E9e: PASS (h2c partial-body: watch #1 got exact 17 bytes + held until cancel; watch #2 got head-only + held)"
            fi
        fi
        check_no_race "E9e"
    fi
}

if [ "$_H2_SOURCED" -eq 0 ]; then
    run_http2_after_head_legs
    cd "$WORK" || true
    if [ "$FAIL" -ne 0 ]; then
        echo "$FAIL check(s) failed"
        exit 1
    fi
    if [ "$E8_REC_FIXED" -eq 1 ] && [ "$E8_REP_FIXED" -eq 1 ]; then
        echo "all E9 HTTP/2 after-head checks passed"
    else
        echo "all E9 HTTP/2 after-head checks passed (asserted known behaviour for release before $E8_FIXED_IN)"
    fi
fi
