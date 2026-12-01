#!/usr/bin/env bash
# Shared version-gating helpers for watch_open_at_stop (E8 HTTP/1 and E9 HTTP/2
# after-head open-at-stop legs). Sourced by golang-linux.sh, http2-after-head.sh,
# and http2-after-head.tests.sh so the gate logic lives in one place.

# bin_version <bin>: prints the version token from `<bin> --version` (the token
# after `Keploy `). Fails if the binary cannot execute or prints no version.
bin_version() {
    local out ver
    out="$("$1" --version 2>/dev/null)" || return 1
    ver="$(printf '%s\n' "$out" | sed -nE 's/^Keploy[[:space:]]+v?([^[:space:]]+).*/\1/p' | tail -n1)"
    [ -n "$ver" ] || return 1
    printf '%s\n' "$ver"
}

# version_at_least <ver> <min_semver>:
#   0 -> dev build ("3-dev"), CI SHA build (7..64 hex chars), or release >= min_semver
#   1 -> released semver < min_semver (pre-release of min_semver sorts below)
#   2 -> unrecognized version string or invalid min_semver (caller must fail closed)
version_at_least() {
    local ver="$1" min_ver="$2"
    local maj min pat rest min_maj min_min min_pat
    if [[ ! "$min_ver" =~ ^([0-9]+)\.([0-9]+)\.([0-9]+)$ ]]; then
        return 2
    fi
    min_maj="${BASH_REMATCH[1]}"
    min_min="${BASH_REMATCH[2]}"
    min_pat="${BASH_REMATCH[3]}"

    if [[ "$ver" =~ ^([0-9]+)\.([0-9]+)\.([0-9]+)(.*)$ ]]; then
        maj="${BASH_REMATCH[1]}"
        min="${BASH_REMATCH[2]}"
        pat="${BASH_REMATCH[3]}"
        rest="${BASH_REMATCH[4]}"
        if (( 10#$maj != 10#$min_maj )); then
            (( 10#$maj > 10#$min_maj )) && return 0 || return 1
        fi
        if (( 10#$min != 10#$min_min )); then
            (( 10#$min > 10#$min_min )) && return 0 || return 1
        fi
        if (( 10#$pat != 10#$min_pat )); then
            (( 10#$pat > 10#$min_pat )) && return 0 || return 1
        fi
        # Exact match: pre-release suffix (e.g. 3.7.42-rc1) sorts below release.
        [[ "$rest" != -* ]] && return 0 || return 1
    fi
    if [[ "$ver" =~ ^[0-9]+-dev$ ]] || [[ "$ver" =~ ^[0-9a-fA-F]{7,64}(-dirty)?$ ]]; then
        return 0
    fi
    return 2
}

# version_supports_after_head <ver>: checks against E8_FIXED_IN (default 3.7.42).
version_supports_after_head() {
    version_at_least "$1" "${E8_FIXED_IN:-3.7.42}"
}

# version_supports_h2_after_head <ver>: checks against E9_FIXED_IN (default 3.7.42).
# Kept separate from E8_FIXED_IN because HTTP/2 after-head support depends on the
# private integrations release bundled into the binary.
version_supports_h2_after_head() {
    version_at_least "$1" "${E9_FIXED_IN:-${E8_FIXED_IN:-3.7.42}}"
}
