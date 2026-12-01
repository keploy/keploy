#!/usr/bin/env bash
# Hermetic unit tests for the shared E8/E9 version gate (version-gate.sh),
# private HTTP/2 parser capability gate, mock contract checks, and CI workflow
# wiring in watch_open_at_stop/http2-after-head.sh.
#
# Runs with zero root, zero Docker, and zero network access.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$HERE/../../../../.." && pwd)"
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

# Source the real version-gate.sh and http2-after-head.sh cleanly by providing
# only the minimal golang-linux.sh harness stubs (fail, count_mocks).
load_h2_helpers() {
    FAIL=0
    fail() { FAIL=$((FAIL + 1)); _LAST_FAIL="$*"; }
    count_mocks() {
        local file="$1" expr="$2"
        yq ea "[.] | map(select($expr)) | length" "$file" 2>/dev/null || echo 0
    }
    unset E8_REC_FIXED E8_REP_FIXED E9_REC_FIXED E9_REP_FIXED RECORD_VER REPLAY_VER E8_FIXED_IN E9_FIXED_IN
    # shellcheck source=./http2-after-head.sh
    source "$HERE/http2-after-head.sh"
}

# 1. Shared version gate matrix (testing the real shipped version-gate.sh)
make_fake_keploy "$TMP/k-3741" "Keploy 3.7.41"
make_fake_keploy "$TMP/k-3742" "Keploy 3.7.42"
make_fake_keploy "$TMP/k-3742-rc1" "Keploy 3.7.42-rc1"
make_fake_keploy "$TMP/k-3743" "Keploy 3.7.43"
make_fake_keploy "$TMP/k-dev" "Keploy 3-dev"
make_fake_keploy "$TMP/k-sha" "Keploy bcaca158ad"
make_fake_keploy "$TMP/k-bogus" "Keploy mystery-build"

check_gate() {
    local name="$1" rbin="$2" pbin="$3" want_rc="$4" want_rec="${5:-}" want_rep="${6:-}" e9_fixed="${7:-}"
    local rc
    (
        load_h2_helpers
        [ -n "$e9_fixed" ] && E9_FIXED_IN="$e9_fixed"
        # shellcheck disable=SC2034 # read by e9_resolve_version_gate in sourced http2-after-head.sh
        RECORD_BIN="$rbin"
        # shellcheck disable=SC2034 # read by e9_resolve_version_gate in sourced http2-after-head.sh
        REPLAY_BIN="$pbin"
        e9_resolve_version_gate >/dev/null 2>&1
        rc=$?
        [ "$rc" -eq "$want_rc" ] || exit 11
        if [ "$want_rc" -eq 0 ]; then
            [ "$E9_REC_FIXED" = "$want_rec" ] || exit 12
            [ "$E9_REP_FIXED" = "$want_rep" ] || exit 13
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
check_gate "separate E9_FIXED_IN=3.7.43 treats 3.7.42 as old -> 0/1" "$TMP/k-3742" "$TMP/k-3743" 0 0 1 "3.7.43"

# 1b. HTTP/2 parser capability gate matrix (both RECORD_BIN and REPLAY_BIN)
make_fake_keploy_h2() {
    local path="$1" ver_line="$2" has_h2="$3"
    {
        echo "#!/usr/bin/env bash"
        if [ "$has_h2" = "1" ]; then
            echo "# github.com/keploy/integrations/pkg/http2"
        fi
        cat <<EOF
if [ "\${1:-}" = "--version" ]; then
    printf '%s\n' "$ver_line"
    exit 0
fi
exit 1
EOF
    } >"$path"
    chmod +x "$path"
}

make_fake_keploy_h2 "$TMP/k-h2-rec" "Keploy 3.7.41" 1
make_fake_keploy_h2 "$TMP/k-h2-rep" "Keploy 3-dev" 1
make_fake_keploy_h2 "$TMP/k-oss-rec" "Keploy 3-dev" 0
make_fake_keploy_h2 "$TMP/k-oss-rep" "Keploy 3-dev" 0

check_cap() {
    local name="$1" rbin="$2" pbin="$3" req="$4" gh_act="$5" gh_ev="$6" want_rc="$7" want_substr="$8"
    local out rc
    out="$(
        load_h2_helpers
        # shellcheck disable=SC2034 # read by e9_check_http2_capability
        RECORD_BIN="$rbin"
        # shellcheck disable=SC2034 # read by e9_check_http2_capability
        REPLAY_BIN="$pbin"
        # shellcheck disable=SC2034 # read by e9_check_http2_capability
        RECORD_VER="3.7.41"
        # shellcheck disable=SC2034 # read by e9_check_http2_capability
        REPLAY_VER="3-dev"
        # shellcheck disable=SC2034 # read by e9_check_http2_capability
        E9_REQUIRE_HTTP2="$req"
        GITHUB_ACTIONS="$gh_act"
        GITHUB_EVENT_NAME="$gh_ev"
        e9_check_http2_capability
        c_rc=$?
        printf '\n__CAP_RC=%d __FAIL=%d __LAST_FAIL=%s\n' "$c_rc" "$FAIL" "${_LAST_FAIL:-}"
    )"
    rc="$(printf '%s\n' "$out" | sed -n 's/^__CAP_RC=\([0-9]*\).*/\1/p' | tail -n1)"
    if [ "$rc" != "$want_rc" ]; then
        fail "capability gate: $name (got rc=$rc, want $want_rc; out=$out)"
        return
    fi
    if [ -n "$want_substr" ] && ! printf '%s\n' "$out" | grep -qF "$want_substr"; then
        fail "capability gate: $name (output missing '$want_substr'; out=$out)"
        return
    fi
    if [ "$want_rc" = "1" ] && ! printf '%s\n' "$out" | grep -q '__FAIL=1'; then
        fail "capability gate: $name (expected fail() to increment FAIL; out=$out)"
        return
    fi
    if [ "$want_rc" = "2" ] && ! printf '%s\n' "$out" | grep -q '__FAIL=0'; then
        fail "capability gate: $name (skip unexpectedly incremented FAIL; out=$out)"
        return
    fi
    pass "capability gate: $name"
}

check_cap "both have Http2 (req=0) -> run (rc=0)" "$TMP/k-h2-rec" "$TMP/k-h2-rep" 0 "" "" 0 ""
check_cap "both have Http2 (req=1) -> run (rc=0)" "$TMP/k-h2-rec" "$TMP/k-h2-rep" 1 "" "" 0 ""
check_cap "latest/build: REPLAY_BIN lacks Http2 (req=0) -> notice naming REPLAY_BIN + skip" "$TMP/k-h2-rec" "$TMP/k-oss-rep" 0 "" "" 2 "::notice::E9: private Http2 parser missing in REPLAY_BIN"
check_cap "build/latest: RECORD_BIN lacks Http2 (req=0) -> notice naming RECORD_BIN + skip" "$TMP/k-oss-rec" "$TMP/k-h2-rep" 0 "" "" 2 "::notice::E9: private Http2 parser missing in RECORD_BIN"
check_cap "build/build: both lack Http2 (req=0) -> notice naming both + skip" "$TMP/k-oss-rec" "$TMP/k-oss-rep" 0 "" "" 2 "::notice::E9: private Http2 parser missing in both RECORD_BIN"
check_cap "REPLAY_BIN lacks Http2 (req=1) -> fail closed naming REPLAY_BIN" "$TMP/k-h2-rec" "$TMP/k-oss-rep" 1 "" "" 1 "missing in REPLAY_BIN"
check_cap "RECORD_BIN lacks Http2 (req=1) -> fail closed naming RECORD_BIN" "$TMP/k-oss-rec" "$TMP/k-h2-rep" 1 "" "" 1 "missing in RECORD_BIN"
check_cap "both lack Http2 (req=1) -> fail closed naming both" "$TMP/k-oss-rec" "$TMP/k-oss-rep" 1 "" "" 1 "missing in both RECORD_BIN"
check_cap "REPLAY_BIN lacks Http2 on push (req=0) -> fail closed" "$TMP/k-h2-rec" "$TMP/k-oss-rep" 0 "true" "push" 1 "missing in REPLAY_BIN"

# 2. Mock contract checks (fixed vs old recorder, fake-3.7.42 negative, and exact partial-body bytes)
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

    cat >"$TMP/mocks-partial.yaml" <<'YAML'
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
            x-watch-mode: h2-after-head-partial
        body: |
            {"event":"init"}
    fault:
        kind: timeout
        open_at_stop: true
        after_head: true
        body_bytes: 17
YAML
    printf 'WARN a captured exchange was not recorded as a mock\n' >"$TMP/record.log"

    if (
        cd "$TMP" || exit 1
        load_h2_helpers
        E9_REC_FIXED=1
        h2_check_recorded_watch_mock "fixed-ok" "$TMP/mocks-fixed.yaml" "http" >/dev/null 2>&1
        [ "$FAIL" -eq 0 ]
    ); then
        pass "mock contract: fixed recorder accepts valid Http2 + Http2Fault"
    else
        fail "mock contract: fixed recorder rejected valid mocks"
    fi

    if (
        cd "$TMP" || exit 1
        load_h2_helpers
        E9_REC_FIXED=1
        h2_check_recorded_watch_mock "fake-3742-neg" "$TMP/mocks-old.yaml" "http" >/dev/null 2>&1
        [ "$FAIL" -ge 1 ]
    ); then
        pass "mock contract: fake-3.7.42 (claims fixed, emits 0 after-head mocks) fails RED"
    else
        fail "mock contract: fake-3.7.42 did not fail"
    fi

    if (
        cd "$TMP" || exit 1
        load_h2_helpers
        E9_REC_FIXED=0
        # shellcheck disable=SC2034 # read by h2_check_recorded_watch_mock in sourced http2-after-head.sh
        RECORD_VER="3.7.41"
        h2_check_recorded_watch_mock "old-ok" "$TMP/mocks-old.yaml" "http" >/dev/null 2>&1
        [ "$FAIL" -eq 0 ]
    ); then
        pass "mock contract: pre-3.7.42 recorder asserts plain Http2 present and 0 after-head mocks"
    else
        fail "mock contract: pre-3.7.42 recorder failed unexpectedly"
    fi

    if (
        cd "$TMP" || exit 1
        load_h2_helpers
        E9_REC_FIXED=0
        # shellcheck disable=SC2034 # read by h2_check_recorded_watch_mock in sourced http2-after-head.sh
        RECORD_VER="3.7.41"
        h2_check_recorded_watch_mock "old-wrong-fixed-in" "$TMP/mocks-fixed.yaml" "http" >/dev/null 2>&1
        [ "$FAIL" -ge 1 ]
    ); then
        pass "mock contract: pre-3.7.42 recorder emitting after-head fails RED (bad E9_FIXED_IN)"
    else
        fail "mock contract: bad E9_FIXED_IN did not fail"
    fi

    if (
        cd "$TMP" || exit 1
        load_h2_helpers
        E9_REC_FIXED=1
        h2_check_recorded_partial_mock "partial-ok" "$TMP/mocks-partial.yaml" "http" "7b226576656e74223a22696e6974227d0a" 17 >/dev/null 2>&1
        [ "$FAIL" -eq 0 ]
    ); then
        pass "mock contract: exact partial body + body_bytes == len(body) accepted"
    else
        fail "mock contract: exact partial body rejected"
    fi

    if (
        cd "$TMP" || exit 1
        load_h2_helpers
        E9_REC_FIXED=1
        h2_check_recorded_partial_mock "partial-bad-body" "$TMP/mocks-partial.yaml" "http" "7b226576656e74223a2278787878227d0a" 17 >/dev/null 2>&1
        [ "$FAIL" -ge 1 ]
    ); then
        pass "mock contract: wrong partial body bytes rejected"
    else
        fail "mock contract: wrong partial body bytes not rejected"
    fi

    sed 's/body_bytes: 17/body_bytes: 16/' "$TMP/mocks-partial.yaml" >"$TMP/mocks-partial-bad-len.yaml"
    if (
        cd "$TMP" || exit 1
        load_h2_helpers
        E9_REC_FIXED=1
        h2_check_recorded_partial_mock "partial-bad-len" "$TMP/mocks-partial-bad-len.yaml" "http" "7b226576656e74223a22696e6974227d0a" 17 >/dev/null 2>&1
        [ "$FAIL" -ge 1 ]
    ); then
        pass "mock contract: body_bytes != len(body) with matching body rejected"
    else
        fail "mock contract: mismatched body_bytes not rejected"
    fi
else
    echo "NOTE: yq not installed locally; skipping yq mock-contract subtests"
fi

rc=0
bash -c 'source "$1/version-gate.sh"; version_at_least "3.7.42" "not-a-version"' _ "$HERE" >/dev/null 2>&1 || rc=$?
if [ "$rc" -eq 2 ]; then
    pass "version gate: invalid min_ver returns rc=2"
else
    fail "version gate: invalid min_ver did not return rc=2 (got $rc)"
fi

# 3. Workflow wiring checks (fail-closed E9_REQUIRE_HTTP2 + CI test wiring)
if grep -qF "E9_REQUIRE_HTTP2: \${{ !(github.event_name == 'pull_request' && github.event.pull_request.head.repo.fork) && '1' || '0' }}" "$REPO_ROOT/.github/workflows/golang_linux.yml"; then
    pass "workflow wiring: golang_linux.yml sets E9_REQUIRE_HTTP2=1 on all non-fork runs"
else
    fail "workflow wiring: golang_linux.yml missing fail-closed E9_REQUIRE_HTTP2 expression"
fi

if grep -qF "watch_open_at_stop/http2-after-head.tests.sh" "$REPO_ROOT/.github/workflows/linux-ci-scripts.yml"; then
    pass "workflow wiring: linux-ci-scripts.yml runs http2-after-head.tests.sh"
else
    fail "workflow wiring: linux-ci-scripts.yml missing http2-after-head.tests.sh"
fi

echo "SUMMARY: PASS=$PASS FAIL=$FAIL"
[ "$FAIL" -eq 0 ]
