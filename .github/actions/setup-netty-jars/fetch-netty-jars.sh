#!/usr/bin/env bash
# fetch-netty-jars.sh: pin, restore-verify, and fetch the pinned Netty JARs
# declared in SHA256SUMS beside this script.
#
# Usage:
#   bash fetch-netty-jars.sh pin    # writes version, dir, key, restore_prefix to GITHUB_OUTPUT
#   bash fetch-netty-jars.sh fetch  # verifies cache or downloads, verifies sha256,
#                                   # writes save/save_key to GITHUB_OUTPUT, and
#                                   # exports KEPLOY_NETTY_CP / flags to GITHUB_ENV
#
# Environment overrides (used by fetch-netty-jars.tests.sh):
#   NETTY_SHA256SUMS           path to SHA256SUMS manifest (default: script dir/SHA256SUMS)
#   NETTY_DIR                  destination dir (default: ${RUNNER_TEMP}/netty-${NETTY_VER})
#   NETTY_MAVEN_MIRRORS        space-separated base URLs tried in round-robin order
#   NETTY_MAX_ATTEMPTS         max download attempts per JAR (default: 6)
#   NETTY_BASE_BACKOFF_SECS    initial backoff in seconds (default: 2)
#   NETTY_RETRY_AFTER_CAP_SECS cap on Retry-After sleep in seconds (default: 60)
#   NETTY_SLEEP_CMD            override sleep command (e.g. a recorder stub in tests)
#   NETTY_CACHE_MATCHED_KEY    matched key from actions/cache/restore (empty on miss)
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NETTY_VER="${NETTY_VER:-4.1.118.Final}"
SHA_FILE="${NETTY_SHA256SUMS:-${SCRIPT_DIR}/SHA256SUMS}"
NETTY_DIR="${NETTY_DIR:-${RUNNER_TEMP:?RUNNER_TEMP is not set}/netty-${NETTY_VER}}"

# Google's Maven Central GCS mirror avoids Maven Central's aggressive HTTP 429
# rate limits on GitHub Actions shared runner IP pools; repo1 and Apache remain
# as automatic fallbacks, and every downloaded byte is verified against SHA256SUMS.
DEFAULT_MIRRORS="https://maven-central.storage-download.googleapis.com/maven2 https://repo1.maven.org/maven2 https://repo.maven.apache.org/maven2"
MAVEN_MIRRORS="${NETTY_MAVEN_MIRRORS:-$DEFAULT_MIRRORS}"
MAX_ATTEMPTS="${NETTY_MAX_ATTEMPTS:-6}"
BASE_BACKOFF="${NETTY_BASE_BACKOFF_SECS:-2}"
RETRY_AFTER_CAP="${NETTY_RETRY_AFTER_CAP_SECS:-60}"
SLEEP_CMD="${NETTY_SLEEP_CMD:-sleep}"

die() {
  echo "::error title=Netty JARs::fetch-netty-jars.sh: $*" >&2
  exit 1
}

manifest_sha() {
  [ -f "$SHA_FILE" ] || die "SHA256SUMS manifest not found at $SHA_FILE"
  sha256sum <"$SHA_FILE" | cut -c1-64
}

cache_key() {
  local sum
  sum="$(manifest_sha)"
  printf 'netty-jars-%s-%s\n' "$NETTY_VER" "$sum"
}

save_suffix() {
  local rand
  rand="$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
  printf '%s-%s-%s\n' "${GITHUB_RUN_ID:-local}" "${GITHUB_RUN_ATTEMPT:-1}" "$rand"
}

cmd_pin() {
  local key
  key="$(cache_key)"
  echo "Netty ${NETTY_VER} JARs: dir=${NETTY_DIR}, key=${key}"
  {
    echo "version=${NETTY_VER}"
    echo "dir=${NETTY_DIR}"
    echo "key=${key}"
    echo "restore_prefix=${key}-"
  } >>"${GITHUB_OUTPUT:?GITHUB_OUTPUT is not set}"
}

# parse_retry_after HEADER_FILE: prints integer delay in seconds (capped at
# RETRY_AFTER_CAP) if the FINAL HTTP response in HEADER_FILE carries a valid
# Retry-After header, else nothing.
parse_retry_after() {
  local hdr_file="$1"
  local raw val now target diff
  raw="$(awk '
    BEGIN { v = "" }
    tolower($0) ~ /^http\/[0-9]/ { v = ""; next }
    tolower($0) ~ /^retry-after:/ {
      line = $0
      sub(/^[^:]*:[ \t]*/, "", line)
      sub(/\r$/, "", line)
      sub(/[ \t]+$/, "", line)
      v = line
    }
    END { print v }
  ' "$hdr_file")"
  [ -n "$raw" ] || return 0
  if [[ "$raw" =~ ^[0-9]+$ ]]; then
    raw="${raw#"${raw%%[!0]*}"}"
    raw="${raw:-0}"
    if [ "${#raw}" -gt 9 ]; then
      val="$RETRY_AFTER_CAP"
    else
      val="$raw"
    fi
  else
    [[ "$raw" =~ ^[A-Za-z]{3},?[[:space:]].*[0-9]{2}:[0-9]{2}:[0-9]{2} ]] || return 0
    target="$(date -u -d "$raw" +%s 2>/dev/null || true)"
    [ -n "$target" ] || return 0
    now="$(date -u +%s)"
    diff=$((target - now))
    if [ "$diff" -lt 0 ]; then
      diff=0
    fi
    val="$diff"
  fi
  if [ "$val" -gt "$RETRY_AFTER_CAP" ]; then
    val="$RETRY_AFTER_CAP"
  fi
  printf '%s' "$val"
}

verify_jar() {
  local file="$1"
  local want="$2"
  [ -f "$file" ] || return 1
  local got
  got="$(sha256sum <"$file" | cut -c1-64)"
  [ "$got" = "$want" ]
}

download_jar() {
  local art="$1"
  local jar="$2"
  local want_sha="$3"
  local dest="${NETTY_DIR}/${jar}"
  local part="${dest}.part"

  local -a mirrors=()
  read -r -a mirrors <<<"$MAVEN_MIRRORS"
  [ "${#mirrors[@]}" -gt 0 ] || die "NETTY_MAVEN_MIRRORS is empty"

  local attempt=1
  local last_err=""
  while [ "$attempt" -le "$MAX_ATTEMPTS" ]; do
    local mirror_idx=$(( (attempt - 1) % ${#mirrors[@]} ))
    local base="${mirrors[$mirror_idx]%/}"
    local url="${base}/io/netty/${art}/${NETTY_VER}/${jar}"
    local hdr_file err_file code rc=0
    hdr_file="$(mktemp)"
    err_file="$(mktemp)"
    rm -rf "$part"

    code="$(curl --silent --show-error --location --connect-timeout 20 --max-time 120 \
      --speed-limit 10240 --speed-time 30 \
      --dump-header "$hdr_file" \
      --output "$part" \
      --write-out '%{http_code}' \
      "$url" 2>"$err_file")" || rc=$?

    local err_msg
    err_msg="$(tr -s '\r\n' ' ' <"$err_file")"
    local retry_after=""
    retry_after="$(parse_retry_after "$hdr_file" || true)"
    rm -f "$hdr_file" "$err_file"

    if [ "$rc" -eq 0 ] && [ "$code" = "200" ] && [ -f "$part" ]; then
      local got_sha
      got_sha="$(sha256sum <"$part" | cut -c1-64)"
      if [ "$got_sha" = "$want_sha" ]; then
        mv -f "$part" "$dest"
        echo "Downloaded ${jar} from ${base} (attempt ${attempt}/${MAX_ATTEMPTS}, sha256 verified)"
        return 0
      fi
      rm -rf "$part"
      last_err="sha256 mismatch from ${url}: got ${got_sha}, want ${want_sha}"
      echo "WARN: ${jar}: ${last_err} (attempt ${attempt}/${MAX_ATTEMPTS})" >&2
    else
      rm -rf "$part"
      last_err="HTTP ${code:-000} rc=${rc} from ${url} (${err_msg})"
      echo "WARN: ${jar}: ${last_err} (attempt ${attempt}/${MAX_ATTEMPTS})" >&2
    fi

    if [ "$attempt" -ge "$MAX_ATTEMPTS" ]; then
      break
    fi

    local delay
    if { [ "$code" = "429" ] || [ "$code" = "503" ]; } && [ -n "$retry_after" ]; then
      delay="$retry_after"
      echo "Honouring Retry-After=${delay}s for ${jar} (HTTP ${code})" >&2
    else
      # Exponential backoff: BASE_BACKOFF * 2^(attempt-1), capped at 30s.
      local shift=$((attempt - 1))
      if [ "$shift" -gt 10 ]; then
        shift=10
      fi
      delay=$(( BASE_BACKOFF << shift ))
      if [ "$delay" -gt 30 ]; then
        delay=30
      fi
    fi
    if [ "$delay" -gt 0 ]; then
      "$SLEEP_CMD" "$delay"
    fi
    attempt=$((attempt + 1))
  done

  rm -rf "$part" "$dest"
  die "failed to fetch verified ${jar} after ${MAX_ATTEMPTS} attempts: ${last_err}"
}

cmd_fetch() {
  [ -f "$SHA_FILE" ] || die "SHA256SUMS manifest not found at $SHA_FILE"
  mkdir -p "$NETTY_DIR"
  # Always overwrite SHA256SUMS from the checked-out action so a cached manifest
  # can never weaken or override the pinned digests.
  if [ ! "$SHA_FILE" -ef "${NETTY_DIR}/SHA256SUMS" ]; then
    rm -rf "${NETTY_DIR:?}/SHA256SUMS"
    cp "$SHA_FILE" "${NETTY_DIR}/SHA256SUMS"
  fi

  # Build the closed allowlist of pinned JAR filenames from SHA256SUMS.
  local -A allowed_jars=()
  local -a manifest_jars=()
  while read -r want_sha jar || [ -n "${want_sha:-}" ]; do
    [ -n "${want_sha:-}" ] || continue
    case "$want_sha" in
      \#*) continue ;;
    esac
    local art="${jar%-"${NETTY_VER}".jar}"
    [ "$art" != "$jar" ] || die "unexpected jar filename in SHA256SUMS: $jar (expected *-${NETTY_VER}.jar)"
    allowed_jars["$jar"]="$want_sha"
    manifest_jars+=("$jar")
  done <"${NETTY_DIR}/SHA256SUMS"
  [ "${#manifest_jars[@]}" -gt 0 ] || die "SHA256SUMS contains no JAR entries"

  # Remove any unlisted *.jar or leftover *.part files so restored caches cannot
  # pollute the classpath with unexpected JARs.
  local pruned_stray=0
  local f base
  shopt -s nullglob
  for f in "${NETTY_DIR}"/*.jar "${NETTY_DIR}"/*.part; do
    base="$(basename "$f")"
    if [ -z "${allowed_jars["$base"]:-}" ]; then
      echo "WARN: removing unlisted file from ${NETTY_DIR}: ${base}" >&2
      rm -rf "$f"
      pruned_stray=1
    fi
  done
  shopt -u nullglob

  local cached_ok=0
  local needs_save=0
  if [ -n "${NETTY_CACHE_MATCHED_KEY:-}" ]; then
    if (cd "$NETTY_DIR" && sha256sum -c SHA256SUMS >/dev/null 2>&1); then
      echo "Netty ${NETTY_VER} JARs restored from Actions cache (${NETTY_CACHE_MATCHED_KEY}) and verified against SHA256SUMS (0 downloads)"
      cached_ok=1
      if [ "$pruned_stray" -eq 1 ]; then
        needs_save=1
      fi
    else
      echo "WARN: restored Actions cache (${NETTY_CACHE_MATCHED_KEY}) for Netty ${NETTY_VER} failed SHA-256 verification; cleaning and re-downloading" >&2
      rm -rf "${NETTY_DIR:?}"/*.jar "${NETTY_DIR:?}"/*.part
      needs_save=1
    fi
  else
    needs_save=1
  fi

  if [ "$cached_ok" -eq 0 ]; then
    for jar in "${manifest_jars[@]}"; do
      local want_sha="${allowed_jars["$jar"]}"
      local art="${jar%-"${NETTY_VER}".jar}"
      if verify_jar "${NETTY_DIR}/${jar}" "$want_sha"; then
        echo "Netty ${jar} already present and sha256 verified"
        continue
      fi
      rm -rf "${NETTY_DIR:?}/${jar:?}"
      download_jar "$art" "$jar" "$want_sha"
    done
  fi

  (cd "$NETTY_DIR" && sha256sum -c SHA256SUMS)

  # Build KEPLOY_NETTY_CP strictly from the verified manifest entries (sorted),
  # never from an unbounded directory glob.
  local netty_cp
  netty_cp="$(printf '%s\n' "${manifest_jars[@]}" | LC_ALL=C sort | sed "s|^|${NETTY_DIR}/|" | paste -sd:)"
  [ -n "$netty_cp" ] || die "no JARs found in $NETTY_DIR after verification"

  if [ -n "${GITHUB_OUTPUT:-}" ]; then
    if [ "$needs_save" -eq 1 ]; then
      local key
      key="$(cache_key)"
      {
        echo "save=true"
        echo "save_key=${key}-$(save_suffix)"
      } >>"$GITHUB_OUTPUT"
    else
      {
        echo "save=false"
        echo "save_key="
      } >>"$GITHUB_OUTPUT"
    fi
  fi

  {
    echo "KEPLOY_NETTY_CP=${netty_cp}"
    echo "KEPLOY_NETTY_REQUIRED=1"
    echo "KEPLOY_DNS_CROSSNETNS_REQUIRED=1"
  } >>"${GITHUB_ENV:?GITHUB_ENV is not set}"
}

case "${1:-}" in
  pin)   cmd_pin ;;
  fetch) cmd_fetch ;;
  *)     die "usage: $0 {pin|fetch}" ;;
esac
