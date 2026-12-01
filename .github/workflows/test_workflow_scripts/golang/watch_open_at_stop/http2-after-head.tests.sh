#!/usr/bin/env bash
# Hermetic unit tests for the HTTP/2 after-head E8/E9 version gate and mock
# contract checks in watch_open_at_stop/http2-after-head.sh.
#
# Runs with zero root, zero Docker, and zero network access.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PASS=0
FAIL=0

pass() { echo "PASS: $1"; PASS=$((PASS + 1)); }
fail() { echo "FAIL: $1" >&2; FAIL=$((FAIL + 1)); }

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

make_fake_keploy() {
    local path="$1" ver_line="$2"
    cat >"$path" <<EOF
#!/usr/bin/env bash
if [ "\${1:-}" = "--version" ]; then
    printf '%s\n' "$ver_line"
    exit 0
fi
exit 1
EOF
    chmod +x "$path"
}

# Source helper functions from http2-after-head.sh cleanly by providing stubs
# for the golang-linux.sh functions it relies on when sourced.
load_h2_helpers() {
    FAIL=0
    fail() { FAIL=$((FAIL + 1)); _LAST_FAIL="$*"; }
    count_mocks() {
        local file="$1" expr="$2"
        yq ea "[.] | map(select($expr)) | length" "$file" 2>/dev/null || echo 0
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
    unset E8_REC_FIXED E8_REP_FIXED RECORD_VER REPLAY_VER
    # shellcheck source=./http2-after-head.sh
    source "$HERE/http2-after-head.sh"
}

# 1. Version gate matrix
make_fake_keploy "$TMP/k-3741" "Keploy 3.7.41"
make_fake_keploy "$TMP/k-3742" "Keploy 3.7.42"
make_fake_keploy "$TMP/k-3742-rc1" "Keploy 3.7.42-rc1"
make_fake_keploy "$TMP/k-dev" "Keploy 3-dev"
make_fake_keploy "$TMP/k-sha" "Keploy bcaca158ad"
make_fake_keploy "$TMP/k-bogus" "Keploy mystery-build"

check_gate() {
    local name="$1" rbin="$2" pbin="$3" want_rc="$4" want_rec="${5:-}" want_rep="${6:-}"
    local rc
    (
        load_h2_helpers
        # shellcheck disable=SC2034 # read by e9_resolve_version_gate in sourced http2-after-head.sh
        RECORD_BIN="$rbin"
        # shellcheck disable=SC2034 # read by e9_resolve_version_gate in sourced http2-after-head.sh
        REPLAY_BIN="$pbin"
        e9_resolve_version_gate >/dev/null 2>&1
        rc=$?
        [ "$rc" -eq "$want_rc" ] || exit 11
        if [ "$want_rc" -eq 0 ]; then
            [ "$E8_REC_FIXED" = "$want_rec" ] || exit 12
            [ "$E8_REP_FIXED" = "$want_rep" ] || exit 13
        fi
        exit 0
    )
    rc=$?
    if [ "$rc" -eq 0 ]; then
        pass "version gate: $name"
    else
        fail "version gate: $name (subshell rc=$rc)"
    fi
}

check_gate "dev + dev -> 1/1" "$TMP/k-dev" "$TMP/k-dev" 0 1 1
check_gate "sha + 3.7.42 -> 1/1" "$TMP/k-sha" "$TMP/k-3742" 0 1 1
check_gate "3.7.41 + dev -> 0/1" "$TMP/k-3741" "$TMP/k-dev" 0 0 1
check_gate "dev + 3.7.41 -> 1/0" "$TMP/k-dev" "$TMP/k-3741" 0 1 0
check_gate "3.7.42-rc1 sorts below 3.7.42 -> 0/1" "$TMP/k-3742-rc1" "$TMP/k-3742" 0 0 1
check_gate "unrecognized version fails closed" "$TMP/k-bogus" "$TMP/k-dev" 1

# 2. Mock contract checks (fixed vs old recorder, and fake-3.7.42 negative)
if command -v yq >/dev/null 2>&1; then
    cat >"$TMP/mocks-fixed.yaml" <<'YAML'
version: api.keploy.io/v1beta1
kind: Http2
name: mock-0
spec:
    req:
        method: GET
        url: /v1/buckets/app-config
        scheme: http
    resp:
        status_code: 200
        body: '{"version":1}'
---
version: api.keploy.io/v1beta1
kind: Http2Fault
name: mock-1
spec:
    req:
        method: GET
        url: /v1/buckets/app-config?watch=true
        scheme: http
    resp:
        status_code: 200
        headers:
            x-watch-mode: h2-after-head
        body: ""
    fault:
        kind: timeout
        open_at_stop: true
        after_head: true
YAML

    cat >"$TMP/mocks-old.yaml" <<'YAML'
version: api.keploy.io/v1beta1
kind: Http2
name: mock-0
spec:
    req:
        method: GET
        url: /v1/buckets/app-config
        scheme: http
    resp:
        status_code: 200
        body: '{"version":1}'
YAML
    printf 'WARN a captured exchange was not recorded as a mock\n' >"$TMP/record.log"

    (
        cd "$TMP" || exit 1
        load_h2_helpers
        E8_REC_FIXED=1
        h2_check_recorded_watch_mock "fixed-ok" "$TMP/mocks-fixed.yaml" "http" >/dev/null 2>&1
        [ "$FAIL" -eq 0 ]
    ) && pass "mock contract: fixed recorder accepts valid Http2 + Http2Fault" || fail "mock contract: fixed recorder rejected valid mocks"

    (
        cd "$TMP" || exit 1
        load_h2_helpers
        E8_REC_FIXED=1
        h2_check_recorded_watch_mock "fake-3742-neg" "$TMP/mocks-old.yaml" "http" >/dev/null 2>&1
        [ "$FAIL" -ge 1 ]
    ) && pass "mock contract: fake-3.7.42 (claims fixed, emits 0 after-head mocks) fails RED" || fail "mock contract: fake-3.7.42 did not fail"

    (
        cd "$TMP" || exit 1
        load_h2_helpers
        E8_REC_FIXED=0
        # shellcheck disable=SC2034 # read by h2_check_recorded_watch_mock in sourced http2-after-head.sh
        RECORD_VER="3.7.41"
        h2_check_recorded_watch_mock "old-ok" "$TMP/mocks-old.yaml" "http" >/dev/null 2>&1
        [ "$FAIL" -eq 0 ]
    ) && pass "mock contract: pre-3.7.42 recorder asserts plain Http2 present and 0 after-head mocks" || fail "mock contract: pre-3.7.42 recorder failed unexpectedly"

    (
        cd "$TMP" || exit 1
        load_h2_helpers
        E8_REC_FIXED=0
        # shellcheck disable=SC2034 # read by h2_check_recorded_watch_mock in sourced http2-after-head.sh
        RECORD_VER="3.7.41"
        h2_check_recorded_watch_mock "old-wrong-fixed-in" "$TMP/mocks-fixed.yaml" "http" >/dev/null 2>&1
        [ "$FAIL" -ge 1 ]
    ) && pass "mock contract: pre-3.7.42 recorder emitting after-head fails RED (bad E8_FIXED_IN)" || fail "mock contract: bad E8_FIXED_IN did not fail"
else
    echo "NOTE: yq not installed locally; skipping yq mock-contract subtests"
fi

echo "SUMMARY: PASS=$PASS FAIL=$FAIL"
[ "$FAIL" -eq 0 ]
