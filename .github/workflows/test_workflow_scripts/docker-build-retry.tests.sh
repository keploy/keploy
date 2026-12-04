#!/usr/bin/env bash
# Tests for docker-build-retry.sh's docker_build_retry: which failed builds it
# builds again, and which it fails on the first attempt. Plain bash with no
# Docker, so it runs unchanged on the self-hosted macOS runners' bash 3.2 and
# BSD tools and on Linux (macos-ci-scripts.yml runs it on both), and locally:
#
#   bash .github/workflows/test_workflow_scripts/docker-build-retry.tests.sh
#
# Each case is a "build" that prints a build log from docker-build-retry.tests.d
# and fails, run through docker_build_retry with no backoff, under the shell
# options the lanes use (set -euo pipefail) and under none.
#
# The logs in docker-build-retry.tests.d:
#   buildkit-pip-read-timeout-macos.log  job 119763088290's `docker build`
#       (run 39760264652, the macOS flask-mongo lane), verbatim, timestamps
#       cut: pip's read timeout part-way through a wheel, which the helper
#       refused to build again ("not a transient fetch").
#   pip-*.log, go-compile-error.log, py-compile-error.log,
#   py-attribute-error.log, py-syntax-error-names-timeout-class.log  real
#       output of pip (24.2, 25.0.1, 25.1.1 and 26.0.1, against
#       pip-stubs.py's servers and 192.0.2.1), `go build`, `python -m
#       py_compile` and python, written by capture.sh, which says which pip
#       wrote which; and
#       buildkit-pip-missing-package.log and
#       buildkit-recovered-pip-retry-then-syntax-error.log, which capture.sh
#       makes of them in the framing of the first log.
#   buildkit-docker-hub-rate-limit.log, buildkit-go-proxy-stream-error.log,
#   buildkit-recovered-go-io-timeout-then-compile-error.log  written by hand
#       in the framing of echo-sql's compose build (job 119763088304): a
#       Docker Hub 429 at "load metadata", the module proxy's stream error
#       that docker-build-retry.sh quotes, and a `go mod download` loop that
#       met an i/o timeout and went on before the compile failed.
#   buildkit-two-failed-steps-pip-timeout-and-compile-error.log  written by
#       hand: a compose build of two services in which both steps that
#       failed say ERROR, the first log's pip step (its lines as they are,
#       but for the step's label) and go-compile-error.log's compile error.
#   buildkit-failed-step-number-prefix.log  written by hand, cut to the two
#       steps that matter: the failed step is #2, and #21 met an i/o
#       timeout and went on.
set -u

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
helper="$here/docker-build-retry.sh"
logs="$here/docker-build-retry.tests.d"
work="$(mktemp -d "${TMPDIR:-/tmp}/docker-build-retry-tests.XXXXXX")"
trap 'rm -rf "$work"' EXIT
echo "bash $BASH_VERSION on $(uname -s)"

failures=0
fail() {
  echo "FAIL - $*"
  failures=$((failures + 1))
}

# fake_build: one attempt of a build. Attempt N prints the file named by the
# Nth line of $work/outputs and exits with the Nth line of $work/codes. The
# build runs in a pipeline, so it counts its attempts in $work/attempts.
fake_build() {
  local n out code
  n=$(($(cat "$work/attempts") + 1))
  echo "$n" >"$work/attempts"
  out="$(sed -n "${n}p" "$work/outputs")"
  code="$(sed -n "${n}p" "$work/codes")"
  if [ -z "$code" ]; then
    echo "fake_build: no attempt $n was expected" >&2
    return 99
  fi
  [ -n "$out" ] && cat "$out"
  return "$code"
}

# run_build <mode> <log:code>...: docker_build_retry over fake_build, one
# log:code per attempt it may make: a log in docker-build-retry.tests.d, an
# absolute path, or - for none. mode strict
# runs it under set -euo pipefail, as the lanes do; plain under no options.
# Leaves its output in $out, its exit code in $rc and the attempts in $tries.
run_build() {
  local mode="$1" spec
  shift
  : >"$work/outputs"
  : >"$work/codes"
  echo 0 >"$work/attempts"
  for spec in "$@"; do
    case "${spec%%:*}" in
      -) echo >>"$work/outputs" ;;
      /*) echo "${spec%%:*}" >>"$work/outputs" ;;
      *) echo "$logs/${spec%%:*}" >>"$work/outputs" ;;
    esac
    echo "${spec##*:}" >>"$work/codes"
  done
  (
    if [ "$mode" = strict ]; then set -euo pipefail; fi
    # shellcheck source=docker-build-retry.sh
    source "$helper"
    DOCKER_BUILD_RETRY_ATTEMPTS=$# DOCKER_BUILD_RETRY_BACKOFF=0 docker_build_retry fake_build
  ) >"$work/out" 2>&1
  rc=$?
  out="$(LC_ALL=C tr -d '\000' <"$work/out")"
  tries="$(cat "$work/attempts")"
}

# retried <log>: a build that fails so is built again, and fails at the end
# with the "after N attempts" error once every attempt failed so.
retried() {
  local mode
  [ -f "$logs/$1" ] || { fail "$1: no such log"; return; }
  for mode in strict plain; do
    run_build "$mode" "$1:1" "$1:1"
    if [ "$tries" -ne 2 ] || [ "$rc" -ne 1 ] ||
      ! grep -q 'Transient fetch failure' <<<"$out" ||
      ! grep -q "failed after 2 attempts" <<<"$out"; then
      fail "$1 ($mode): want two attempts and exit 1 after both; got $tries attempt(s), exit $rc"
      grep -E '^docker_build_retry:|::error::|Transient' <<<"$out" | sed 's/^/    | /' | cut -c1-200
      continue
    fi
    # ...and a build that then succeeds is a success.
    run_build "$mode" "$1:1" "-:0"
    if [ "$tries" -ne 2 ] || [ "$rc" -ne 0 ]; then
      fail "$1 ($mode): want the second attempt's success; got $tries attempt(s), exit $rc"
      continue
    fi
    echo "ok   - $1 ($mode): built again"
  done
}

# refused <log>: a build that fails so is not built again: one attempt, exit
# 1, the "Not retrying" error.
refused() {
  local mode
  [ -f "$logs/$1" ] || { fail "$1: no such log"; return; }
  for mode in strict plain; do
    run_build "$mode" "$1:1" "-:0"
    if [ "$tries" -ne 1 ] || [ "$rc" -ne 1 ] || ! grep -q 'Not retrying' <<<"$out"; then
      fail "$1 ($mode): want one attempt and exit 1 with 'Not retrying'; got $tries attempt(s), exit $rc"
      grep -E '^docker_build_retry:|::error::|Transient' <<<"$out" | sed 's/^/    | /' | cut -c1-200
      continue
    fi
    echo "ok   - $1 ($mode): not built again"
  done
}

# whole_log_matches <log>: the control for a case refused because only the
# failed step is read: the whole log does hold a word the match takes.
whole_log_matches() {
  if ! (source "$helper" && grep -qiE "$DOCKER_BUILD_RETRY_RE" "$logs/$1"); then
    fail "$1 holds no word DOCKER_BUILD_RETRY_RE takes, so its case proves nothing"
  else
    echo "ok   - $1: the whole log holds a word the match takes (the control)"
  fi
}

# The failure the helper refused on the macOS lane, pip's other fetches that
# fail in transport for good, and the failures the helper was first made for.
retried buildkit-pip-read-timeout-macos.log
retried pip-index-read-timeout.log
retried pip-index-connect-timeout.log
retried pip-wheel-connect-timeout.log
retried pip-wheel-connect-timeout-no-retries.log
retried pip-wheel-hang-retries-spent.log
retried pip-wheel-hang-no-retries.log
retried pip-wheel-read-timeout-traceback.log
retried pip-wheel-read-timeout-incomplete-download.log
retried pip-wheel-read-timeout-resumed-incomplete-download.log
retried pip-wheel-cut-short-incomplete-download.log
retried pip-wheel-cut-short-resumed-incomplete-download.log
retried buildkit-docker-hub-rate-limit.log
retried buildkit-go-proxy-stream-error.log

# Failures that are not transport. The Go one is the syntax error a match on
# "unexpected EOF" once built again four times.
refused pip-missing-package.log
refused buildkit-pip-missing-package.log
refused pip-wheel-cut-short-invalid-wheel.log
refused pip-wheel-cut-short-invalid-wheel-pip24.log
refused go-compile-error.log
refused py-compile-error.log
# Failures that name a timeout class without being a timeout.
refused py-attribute-error.log
refused py-syntax-error-names-timeout-class.log

# A timeout or a reset that pip got past, with tries left, is not why the
# step failed: a package that does not exist, in the same `pip install`, is
# not built again.
refused pip-recovered-retry-then-missing-package.log
refused pip-recovered-reset-then-missing-package.log

# A step that met a transient fault and got past it is not the step that
# failed: the error of a later step is not built again. In the pip one, pip got
# through on its last try, a line the match does take.
refused buildkit-recovered-pip-retry-then-syntax-error.log
whole_log_matches buildkit-recovered-pip-retry-then-syntax-error.log
refused buildkit-recovered-go-io-timeout-then-compile-error.log
whole_log_matches buildkit-recovered-go-io-timeout-then-compile-error.log
# ...and a step whose number begins with the failed step's (#21, #2) is
# another step.
refused buildkit-failed-step-number-prefix.log
whole_log_matches buildkit-failed-step-number-prefix.log

# Every step that failed is read, not only the first: when two services'
# builds fail together, one on a compile error and one on a pip timeout, the
# build is built again (docker-build-retry.sh's scope caveat).
retried buildkit-two-failed-steps-pip-timeout-and-compile-error.log

# Bytes that are not text (a NUL, invalid UTF-8), in an earlier step and in
# the failed step itself, do not hide the failed step's lines from the match.
binary="$work/binary.log"
macos="$logs/buildkit-pip-read-timeout-macos.log"
at="$(grep -n '^#8 \[4/4\]' "$macos" | cut -d: -f1)"
{
  printf '#6 [2/4] WORKDIR /app\n#6 0.101 \000\377\376 not text\n#6 DONE 0.1s\n\n'
  sed -n "1,${at}p" "$macos"
  printf '#8 1.100 \000\377\376 not text\n'
  sed -n "$((at + 1)),\$p" "$macos"
} >"$binary"
for mode in strict plain; do
  run_build "$mode" "$binary:1" "-:0"
  if [ "$tries" -ne 2 ] || [ "$rc" -ne 0 ]; then
    fail "a log with bytes that are not text, the failed step's too ($mode): want it built again; got $tries attempt(s), exit $rc"
  else
    echo "ok   - a log with bytes that are not text, the failed step's too ($mode): built again"
  fi
done

# ...nor on the failed step's own "#N ERROR:" line (a RUN line that is not
# UTF-8), in a UTF-8 locale, as the runners have, unless the helper reads the
# line as bytes. GNU sed then takes the step number to be "8", the bytes and
# the rest of the line, so the failed step's lines are not read and a timeout
# is refused; BSD sed stops on "illegal byte sequence", so the whole log is
# read and a compile break after a timeout the build got past is built again.
# One case for each.
utf8="$(locale -a 2>/dev/null | grep -iE '^(c|en_us)\.utf-?8$' | head -n 1)"
if [ -z "$utf8" ]; then
  fail "no C or en_US UTF-8 locale here (locale -a), so the case of an ERROR line that is not UTF-8 cannot run"
else
  error_line="$work/binary-error-line.log"
  LC_ALL=C sed "s/^\\(#8 ERROR: .*requirements\\.txt\\)/\\1 $(printf '\377\376')/" "$macos" >"$error_line"
  if ! LC_ALL=C grep -q "$(printf '^#8 ERROR: .*\377\376')" "$error_line"; then
    fail "could not put bytes that are not text on the #8 ERROR: line, so its case proves nothing"
  fi
  for mode in strict plain; do
    LC_ALL="$utf8" run_build "$mode" "$error_line:1" "-:0"
    if [ "$tries" -ne 2 ] || [ "$rc" -ne 0 ]; then
      fail "a failed step whose ERROR line is not text, in $utf8 ($mode): want it built again; got $tries attempt(s), exit $rc"
    else
      echo "ok   - a failed step whose ERROR line is not text, in $utf8 ($mode): built again"
    fi
  done
  recovered="$work/binary-error-line-recovered.log"
  LC_ALL=C sed "s/^\\(#10 ERROR: .*go build -o main \\.\\)/\\1 $(printf '\377\376')/" \
    "$logs/buildkit-recovered-go-io-timeout-then-compile-error.log" >"$recovered"
  if ! LC_ALL=C grep -q "$(printf '^#10 ERROR: .*\377\376')" "$recovered"; then
    fail "could not put bytes that are not text on the #10 ERROR: line, so its case proves nothing"
  fi
  for mode in strict plain; do
    LC_ALL="$utf8" run_build "$mode" "$recovered:1" "-:0"
    if [ "$tries" -ne 1 ] || [ "$rc" -ne 1 ] || ! grep -q 'Not retrying' <<<"$out"; then
      fail "a compile break after a recovered timeout, its ERROR line not text, in $utf8 ($mode): want one attempt and exit 1 with 'Not retrying'; got $tries attempt(s), exit $rc"
    else
      echo "ok   - a compile break after a recovered timeout, its ERROR line not text, in $utf8 ($mode): not built again"
    fi
  done
fi

# ---------------------------------------------------------------------------
# Configured registry mirror outage fallback tests (macOS/Linux bash helper).
# Uses RFC 5737 TEST-NET-1 address 192.0.2.50:5000 returned dynamically by a
# fake `docker info` — no real runner address is ever embedded in the repo.
# ---------------------------------------------------------------------------
mirror_case_dir="$work/mirror-cases"
mkdir -p "$mirror_case_dir/bin"

cat >"$mirror_case_dir/bin/docker" <<'STUB'
#!/usr/bin/env bash
set -eu
state="${FAKE_DOCKER_STATE:?}"
if [ "${1:-}" = "info" ]; then
  if [ "${2:-}" = "--format" ]; then
    if [ -n "${FAKE_DOCKER_INFO_FMT:-}" ]; then
      printf '%s\n' "$FAKE_DOCKER_INFO_FMT"
    fi
    exit 0
  fi
  if [ -n "${FAKE_DOCKER_INFO_PLAIN:-}" ]; then
    printf '%s\n' "$FAKE_DOCKER_INFO_PLAIN"
  fi
  exit 0
fi
if [ "${1:-}" = "image" ] && [ "${2:-}" = "inspect" ]; then
  exit 1
fi
if [ "${1:-}" = "pull" ]; then
  printf 'pull %s\n' "$2" >>"$state/ops"
  if [ -n "${FAKE_DOCKER_PULL_FAIL_ONCE_PATTERN:-}" ] && [[ "$2" == *"$FAKE_DOCKER_PULL_FAIL_ONCE_PATTERN"* ]] && [ ! -f "$state/pull_failed_once" ]; then
    : >"$state/pull_failed_once"
    echo "${FAKE_DOCKER_PULL_FAIL_MSG:-Error response from daemon: Get \"https://mirror.gcr.io/v2/\": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers)}" >&2
    exit 1
  fi
  if [ "${FAKE_DOCKER_PULL_FAIL_PATTERN:-}" != "" ] && [[ "$2" == *"$FAKE_DOCKER_PULL_FAIL_PATTERN"* ]]; then
    echo "${FAKE_DOCKER_PULL_FAIL_MSG:-Error response from daemon: manifest for $2 not found: manifest unknown}" >&2
    exit 1
  fi
  if [ -f "$state/pull_log" ] && [ "$2" = "${FAKE_DOCKER_DIRECT_PULL_FAIL_IMG:-}" ]; then
    cat "$state/pull_log" >&2
    exit 1
  fi
  exit 0
fi
if [ "${1:-}" = "tag" ]; then
  printf 'tag %s -> %s\n' "$2" "$3" >>"$state/ops"
  exit 0
fi
# Build or compose pull command: count attempts and replay scripted log/code.
n=$(($(cat "$state/attempts") + 1))
echo "$n" >"$state/attempts"
printf 'cmd %s\n' "$*" >>"$state/ops"
out="$(sed -n "${n}p" "$state/outputs")"
code="$(sed -n "${n}p" "$state/codes")"
if [ -z "$code" ]; then
  echo "fake docker: unexpected attempt $n ($*)" >&2
  exit 99
fi
[ -n "$out" ] && cat "$out" >&2
exit "$code"
STUB
chmod +x "$mirror_case_dir/bin/docker"

run_mirror_case() {
  local mode="$1" workdir="$2" info_fmt="$3" info_plain="$4" pull_fail="$5" cmd_str="$6"
  shift 6
  local state="$mirror_case_dir/state"
  rm -rf "$state"
  mkdir -p "$state"
  : >"$state/ops"
  : >"$state/outputs"
  : >"$state/codes"
  echo 0 >"$state/attempts"
  local spec
  for spec in "$@"; do
    case "${spec%%:*}" in
      -) echo >>"$state/outputs" ;;
      *) echo "${spec%%:*}" >>"$state/outputs" ;;
    esac
    echo "${spec##*:}" >>"$state/codes"
  done
  (
    cd "$workdir"
    export PATH="$mirror_case_dir/bin:$PATH"
    export FAKE_DOCKER_STATE="$state"
    export FAKE_DOCKER_INFO_FMT="$info_fmt"
    export FAKE_DOCKER_INFO_PLAIN="$info_plain"
    export FAKE_DOCKER_PULL_FAIL_PATTERN="$pull_fail"
    if [ "$mode" = strict ]; then set -euo pipefail; fi
    # shellcheck source=docker-build-retry.sh
    source "$helper"
    # shellcheck disable=SC2086
    DOCKER_BUILD_RETRY_ATTEMPTS=2 DOCKER_BUILD_RETRY_BACKOFF=0 docker_build_retry $cmd_str
  ) >"$state/out" 2>&1
  rc=$?
  out="$(LC_ALL=C tr -d '\000' <"$state/out")"
  tries="$(cat "$state/attempts")"
  ops="$(cat "$state/ops")"
}

# Case M1: macOS `docker build` fails with Docker Desktop's 403 proxy connect error
# on the configured mirror (shape of python_docker_macos job 145118474948).
m1_dir="$mirror_case_dir/m1"
mkdir -p "$m1_dir"
cat >"$m1_dir/Dockerfile" <<'EOF'
ARG PY_VER=3.9
FROM python:${PY_VER}
WORKDIR /app
EOF
cat >"$m1_dir/mirror-down.log" <<'EOF'
#2 [internal] load metadata for docker.io/library/python:3.9
#2 ERROR: unexpected status from HEAD request to http://192.0.2.50:5000/v2/library/python/manifests/3.9?ns=docker.io: 403 connecting to 192.0.2.50:5000: connecting to 192.0.2.50:5000: dial tcp 192.0.2.50:5000: connect: host is down
ERROR: failed to build: failed to solve: python:3.9: failed to resolve source metadata for docker.io/library/python:3.9: unexpected status from HEAD request to http://192.0.2.50:5000/v2/library/python/manifests/3.9?ns=docker.io: 403 connecting to 192.0.2.50:5000: connect: host is down
EOF
for mode in strict plain; do
  run_mirror_case "$mode" "$m1_dir" "http://192.0.2.50:5000/" "" "" "docker build -t flask-app:1.0 ." "$m1_dir/mirror-down.log:1" "-:0"
  if [ "$rc" -ne 0 ] || [ "$tries" -ne 2 ] ||
     ! grep -qF "pull mirror.gcr.io/library/python:3.9" <<<"$ops" ||
     ! grep -qF "tag mirror.gcr.io/library/python:3.9 -> python:3.9" <<<"$ops"; then
    fail "mirror outage on docker build ($mode): want rc=0, 2 attempts, pull+tag via mirror.gcr.io; got rc=$rc tries=$tries ops=[$ops]"
  else
    echo "ok   - mirror outage on docker build ($mode): pulled via mirror.gcr.io, tagged plain name, rebuilt green"
  fi
done

# Case M2: multi-stage `docker compose build` fails with mirror timeout + Docker Hub 429
# (shape of golang_docker_macos jobs 145118475189 & 145118474960). Stage aliases,
# scratch, and non-Docker-Hub registries (ghcr.io) must NOT be pulled via mirror.gcr.io.
m2_dir="$mirror_case_dir/m2"
mkdir -p "$m2_dir/svc"
cat >"$m2_dir/docker-compose.yml" <<'EOF'
services:
  app:
    build:
      context: ./svc
      dockerfile: Dockerfile.app
EOF
cat >"$m2_dir/svc/Dockerfile.app" <<'EOF'
FROM --platform=$BUILDPLATFORM golang:1.22-bookworm AS builder
FROM builder AS intermediate
FROM alpine:3.19
FROM ghcr.io/example/tool:1.0 AS tool
FROM scratch
EOF
cat >"$m2_dir/mirror-timeout-and-429.log" <<'EOF'
#3 [internal] load metadata for docker.io/library/alpine:3.19
#3 ERROR: unexpected status from HEAD request to https://registry-1.docker.io/v2/library/alpine/manifests/3.19: 429 Too Many Requests
#2 [internal] load metadata for docker.io/library/golang:1.22-bookworm
#2 ERROR: failed to do request: Head "http://192.0.2.50:5000/v2/library/golang/manifests/1.22-bookworm?ns=docker.io": net/http: timeout awaiting response headers
EOF
# Also test plain `docker info` fallback (when --format returns empty).
plain_info="$(printf 'Client:\nServer:\n Registry Mirrors:\n  http://192.0.2.50:5000/\n Live Restore Enabled: false\n')"
for mode in strict plain; do
  run_mirror_case "$mode" "$m2_dir" "" "$plain_info" "" "docker compose build" "$m2_dir/mirror-timeout-and-429.log:1" "-:0"
  if [ "$rc" -ne 0 ] || [ "$tries" -ne 2 ] ||
     ! grep -qF "pull mirror.gcr.io/library/golang:1.22-bookworm" <<<"$ops" ||
     ! grep -qF "tag mirror.gcr.io/library/golang:1.22-bookworm -> golang:1.22-bookworm" <<<"$ops" ||
     ! grep -qF "pull mirror.gcr.io/library/alpine:3.19" <<<"$ops" ||
     ! grep -qF "tag mirror.gcr.io/library/alpine:3.19 -> alpine:3.19" <<<"$ops" ||
     grep -qE "pull .*(builder|scratch|ghcr\.io)" <<<"$ops"; then
    fail "mirror outage on multi-stage compose build ($mode): unexpected result rc=$rc tries=$tries ops=[$ops]"
  else
    echo "ok   - mirror outage on multi-stage compose build ($mode): pulled only Docker Hub bases via mirror.gcr.io and rebuilt green"
  fi
done

# Case M3: wrong image name (mirror answers 404 Not Found / manifest unknown)
# MUST fail immediately on attempt 1 without touching mirror.gcr.io.
m3_dir="$mirror_case_dir/m3"
mkdir -p "$m3_dir"
cat >"$m3_dir/Dockerfile" <<'EOF'
FROM no-such-base-image:999.999
EOF
cat >"$m3_dir/wrong-image.log" <<'EOF'
#2 [internal] load metadata for docker.io/library/no-such-base-image:999.999
#2 ERROR: unexpected status from HEAD request to http://192.0.2.50:5000/v2/library/no-such-base-image/manifests/999.999?ns=docker.io: 404 Not Found
ERROR: failed to build: failed to solve: no-such-base-image:999.999: not found
EOF
for mode in strict plain; do
  run_mirror_case "$mode" "$m3_dir" "http://192.0.2.50:5000/" "" "" "docker build -t app:1 ." "$m3_dir/wrong-image.log:1" "-:0"
  if [ "$rc" -ne 1 ] || [ "$tries" -ne 1 ] ||
     ! grep -q 'Not retrying' <<<"$out" ||
     grep -q '^pull ' <<<"$ops"; then
    fail "wrong image name 404 from mirror ($mode): want attempt=1 rc=1 Not retrying and no mirror.gcr.io pull; got rc=$rc tries=$tries ops=[$ops]"
  else
    echo "ok   - wrong image name 404 from mirror ($mode): failed on attempt 1 without fallback"
  fi
done

# Case M3b: real registry 403 Forbidden (auth denied, NOT proxy "403 connecting to")
# MUST fail immediately on attempt 1 without touching mirror.gcr.io.
cat >"$m3_dir/registry-403.log" <<'EOF'
#2 [internal] load metadata for docker.io/library/private-image:1.0
#2 ERROR: unexpected status from HEAD request to http://192.0.2.50:5000/v2/library/private-image/manifests/1.0?ns=docker.io: 403 Forbidden
EOF
for mode in strict plain; do
  run_mirror_case "$mode" "$m3_dir" "http://192.0.2.50:5000/" "" "" "docker build -t app:1 ." "$m3_dir/registry-403.log:1" "-:0"
  if [ "$rc" -ne 1 ] || [ "$tries" -ne 1 ] ||
     ! grep -q 'Not retrying' <<<"$out" ||
     grep -q '^pull ' <<<"$ops"; then
    fail "real registry 403 Forbidden ($mode): want attempt=1 rc=1 Not retrying and no fallback; got rc=$rc tries=$tries ops=[$ops]"
  else
    echo "ok   - real registry 403 Forbidden ($mode): failed on attempt 1 without fallback"
  fi
done

# Case M4: wrong image name WHILE mirror is also unreachable — mirror.gcr.io
# returns manifest unknown; helper must fail immediately without rebuilding.
cat >"$m3_dir/mirror-down-bad-img.log" <<'EOF'
#2 [internal] load metadata for docker.io/library/no-such-base-image:999.999
#2 ERROR: unexpected status from HEAD request to http://192.0.2.50:5000/v2/library/no-such-base-image/manifests/999.999?ns=docker.io: 403 connecting to 192.0.2.50:5000: dial tcp 192.0.2.50:5000: connect: host is down
EOF
for mode in strict plain; do
  run_mirror_case "$mode" "$m3_dir" "http://192.0.2.50:5000/" "" "no-such-base-image" "docker build -t app:1 ." "$m3_dir/mirror-down-bad-img.log:1" "-:0"
  pull_count="$(grep -c '^pull mirror\.gcr\.io/library/no-such-base-image:999\.999$' <<<"$ops" || true)"
  if [ "$rc" -ne 1 ] || [ "$tries" -ne 1 ] || [ "$pull_count" -ne 1 ] ||
     ! grep -qF "::warning::Configured registry mirror is unreachable and fallback pre-pull via mirror.gcr.io failed" <<<"$out"; then
    fail "wrong image name during mirror outage ($mode): want rc=1 tries=1 pulls=1 and ::warning::; got rc=$rc tries=$tries pulls=$pull_count"
  else
    echo "ok   - wrong image name during mirror outage ($mode): 1 fallback pull (no retry on manifest unknown), ::warning:: emitted, no second build"
  fi
done

# Case M5: real build/compile error while a mirror IS configured — fails at once
# on attempt 1 with no mirror.gcr.io pull.
for mode in strict plain; do
  run_mirror_case "$mode" "$m1_dir" "http://192.0.2.50:5000/" "" "" "docker build -t app:1 ." "$logs/go-compile-error.log:1" "-:0"
  if [ "$rc" -ne 1 ] || [ "$tries" -ne 1 ] ||
     ! grep -q 'Not retrying' <<<"$out" ||
     grep -q '^pull ' <<<"$ops"; then
    fail "real compile error with configured mirror ($mode): want rc=1 tries=1 Not retrying and no fallback; got rc=$rc tries=$tries ops=[$ops]"
  else
    echo "ok   - real compile error with configured mirror ($mode): failed on attempt 1 without fallback"
  fi
done

# Case M6: mirror outage on attempt 1 -> fallback pulls base image -> real compile
# error on attempt 2 -> must stop on attempt 2 without looping.
for mode in strict plain; do
  run_mirror_case "$mode" "$m1_dir" "http://192.0.2.50:5000/" "" "" "docker build -t app:1 ." "$m1_dir/mirror-down.log:1" "$logs/go-compile-error.log:1" "-:0"
  if [ "$rc" -ne 1 ] || [ "$tries" -ne 2 ] || ! grep -q 'Not retrying' <<<"$out"; then
    fail "mirror outage then real compile error ($mode): want rc=1 tries=2 Not retrying; got rc=$rc tries=$tries"
  else
    echo "ok   - mirror outage then real compile error ($mode): stopped on attempt 2 with Not retrying"
  fi
done

# Case M7: docker_pull_retry and docker_compose_pull_retry mirror outage vs 404.
m7_dir="$mirror_case_dir/m7"
mkdir -p "$m7_dir"
cat >"$m7_dir/docker-compose.yml" <<'EOF'
services:
  postgres:
    image: postgres:15-alpine
EOF
cat >"$m7_dir/pull-mirror-down.log" <<'EOF'
Error response from daemon: Head "http://192.0.2.50:5000/v2/library/mongo/manifests/7?ns=docker.io": 403 connecting to 192.0.2.50:5000: dial tcp 192.0.2.50:5000: connect: host is down
EOF
cat >"$m7_dir/pull-404.log" <<'EOF'
Error response from daemon: manifest for no-such-image:nope not found: manifest unknown
EOF
for mode in strict plain; do
  state="$mirror_case_dir/state"
  rm -rf "$state"; mkdir -p "$state"; : >"$state/ops"; cp "$m7_dir/pull-mirror-down.log" "$state/pull_log"
  (
    cd "$m7_dir"
    export PATH="$mirror_case_dir/bin:$PATH" FAKE_DOCKER_STATE="$state" FAKE_DOCKER_INFO_FMT="http://192.0.2.50:5000/" FAKE_DOCKER_DIRECT_PULL_FAIL_IMG="mongo:7"
    if [ "$mode" = strict ]; then set -euo pipefail; fi
    # shellcheck source=docker-build-retry.sh
    source "$helper"
    DOCKER_PULL_RETRY_ATTEMPTS=2 DOCKER_PULL_RETRY_BACKOFF=0 docker_pull_retry mongo:7
  ) >"$state/out" 2>&1
  rc=$?
  ops="$(cat "$state/ops")"
  if [ "$rc" -ne 0 ] ||
     ! grep -qF "pull mirror.gcr.io/library/mongo:7" <<<"$ops" ||
     ! grep -qF "tag mirror.gcr.io/library/mongo:7 -> mongo:7" <<<"$ops"; then
    fail "docker_pull_retry mirror outage ($mode): want rc=0 and fallback pull+tag; got rc=$rc ops=[$ops]"
  else
    echo "ok   - docker_pull_retry mirror outage ($mode): pulled via mirror.gcr.io and tagged plain name"
  fi

  rm -rf "$state"; mkdir -p "$state"; : >"$state/ops"; cp "$m7_dir/pull-404.log" "$state/pull_log"
  (
    cd "$m7_dir"
    export PATH="$mirror_case_dir/bin:$PATH" FAKE_DOCKER_STATE="$state" FAKE_DOCKER_INFO_FMT="http://192.0.2.50:5000/" FAKE_DOCKER_DIRECT_PULL_FAIL_IMG="no-such-image:nope"
    if [ "$mode" = strict ]; then set -euo pipefail; fi
    # shellcheck source=docker-build-retry.sh
    source "$helper"
    DOCKER_PULL_RETRY_ATTEMPTS=2 DOCKER_PULL_RETRY_BACKOFF=0 docker_pull_retry no-such-image:nope
  ) >"$state/out" 2>&1
  rc=$?
  ops="$(cat "$state/ops")"
  if [ "$rc" -ne 1 ] || grep -q "mirror.gcr.io" <<<"$ops"; then
    fail "docker_pull_retry 404 ($mode): want rc=1 and no mirror.gcr.io pull; got rc=$rc ops=[$ops]"
  else
    echo "ok   - docker_pull_retry 404 ($mode): failed immediately without fallback"
  fi

  # Case M7b: docker_compose_pull_retry (with NO service filter) on a compose file
  # that mixes a build+image local app service, nested labels.image, and a pulled
  # postgres service -> pulls ONLY postgres:15-alpine via mirror.gcr.io.
  cat >"$m7_dir/docker-compose.yml" <<'EOF'
services:
  app:
    build: .
    image: local-only-app:dev
    labels:
      image: decoy-label:1
  postgres:
    image: postgres:15-alpine
    labels:
      image: another-decoy:2
EOF
  rm -rf "$state"; mkdir -p "$state"; : >"$state/ops"; echo 0 >"$state/attempts"
  printf '%s\n\n' "$m7_dir/pull-mirror-down.log" >"$state/outputs"
  printf '1\n0\n' >"$state/codes"
  (
    cd "$m7_dir"
    export PATH="$mirror_case_dir/bin:$PATH" FAKE_DOCKER_STATE="$state" FAKE_DOCKER_INFO_FMT="http://192.0.2.50:5000/" FAKE_DOCKER_PULL_FAIL_PATTERN="local-only-app"
    if [ "$mode" = strict ]; then set -euo pipefail; fi
    # shellcheck source=docker-build-retry.sh
    source "$helper"
    DOCKER_PULL_RETRY_ATTEMPTS=2 DOCKER_PULL_RETRY_BACKOFF=0 docker_compose_pull_retry
  ) >"$state/out" 2>&1
  rc=$?
  ops="$(cat "$state/ops")"
  if [ "$rc" -ne 0 ] ||
     ! grep -qF "pull mirror.gcr.io/library/postgres:15-alpine" <<<"$ops" ||
     ! grep -qF "tag mirror.gcr.io/library/postgres:15-alpine -> postgres:15-alpine" <<<"$ops" ||
     grep -qE "pull .*(local-only-app|decoy)" <<<"$ops"; then
    fail "docker_compose_pull_retry mixed build+pull compose ($mode): unexpected rc=$rc ops=[$ops]"
  else
    echo "ok   - docker_compose_pull_retry mixed build+pull compose ($mode): skipped buildable image & nested labels, pulled postgres via mirror.gcr.io"
  fi
done

# Case M8: inline YAML flow mapping `build: { context: ..., dockerfile: ... }`,
# nested decoy keys under labels/args, and chained global ARGs.
m8_dir="$mirror_case_dir/m8"
mkdir -p "$m8_dir/svc"
cat >"$m8_dir/docker-compose.yml" <<'EOF'
services:
  app:
    labels:
      build: ./wrong
    build: { context: './svc', dockerfile: "Dockerfile.flow" }
  worker:
    build:
      context: ./svc
      args:
        context: ./wrong-arg
        dockerfile: Dockerfile.wrong
      dockerfile: Dockerfile.worker
EOF
cat >"$m8_dir/svc/Dockerfile.flow" <<'EOF'
ARG PY_VER=3.11
ARG BASE_IMG=python:${PY_VER}-slim
FROM ${BASE_IMG}
EOF
cat >"$m8_dir/svc/Dockerfile.worker" <<'EOF'
FROM alpine:3.20
EOF
for mode in strict plain; do
  run_mirror_case "$mode" "$m8_dir" "http://192.0.2.50:5000/" "" "" "docker compose build" "$m1_dir/mirror-down.log:1" "-:0"
  if [ "$rc" -ne 0 ] || [ "$tries" -ne 2 ] ||
     ! grep -qF "pull mirror.gcr.io/library/python:3.11-slim" <<<"$ops" ||
     ! grep -qF "tag mirror.gcr.io/library/python:3.11-slim -> python:3.11-slim" <<<"$ops" ||
     ! grep -qF "pull mirror.gcr.io/library/alpine:3.20" <<<"$ops" ||
     ! grep -qF "tag mirror.gcr.io/library/alpine:3.20 -> alpine:3.20" <<<"$ops"; then
    fail "flow build mapping, nested decoy keys & chained ARGs ($mode): unexpected rc=$rc tries=$tries ops=[$ops]"
  else
    echo "ok   - flow build mapping, nested decoy keys & chained ARGs ($mode): parsed accurately and rebuilt green"
  fi
done

# Case M9a-e: mirror answers HTTP 5xx (503, 502, blob 500) or TLS/x509 errors
# -> MUST fall back via mirror.gcr.io and succeed on attempt 2.
m9_dir="$mirror_case_dir/m9"
mkdir -p "$m9_dir"
cat >"$m9_dir/Dockerfile" <<'EOF'
FROM python:3.9
WORKDIR /app
EOF
cat >"$m9_dir/503.log" <<'EOF'
#2 [internal] load metadata for docker.io/library/python:3.9
#2 ERROR: unexpected status from HEAD request to http://192.0.2.50:5000/v2/library/python/manifests/3.9?ns=docker.io: 503 Service Unavailable
EOF
cat >"$m9_dir/502.log" <<'EOF'
#2 [internal] load metadata for docker.io/library/python:3.9
#2 ERROR: unexpected status from HEAD request to http://192.0.2.50:5000/v2/library/python/manifests/3.9?ns=docker.io: 502 Bad Gateway
EOF
cat >"$m9_dir/tls.log" <<'EOF'
#2 [internal] load metadata for docker.io/library/python:3.9
#2 ERROR: failed to do request: Head "https://192.0.2.50:5000/v2/library/python/manifests/3.9?ns=docker.io": tls: failed to verify certificate: x509: certificate has expired or is not yet valid
EOF
cat >"$m9_dir/http-on-https.log" <<'EOF'
#2 [internal] load metadata for docker.io/library/python:3.9
#2 ERROR: failed to do request: Head "https://192.0.2.50:5000/v2/library/python/manifests/3.9?ns=docker.io": http: server gave HTTP response to HTTPS client
EOF
cat >"$m9_dir/blob-500.log" <<'EOF'
#2 [internal] load metadata for docker.io/library/python:3.9
#2 DONE 0.1s
#5 [1/2] FROM docker.io/library/python:3.9@sha256:1111111111111111111111111111111111111111111111111111111111111111
#5 ERROR: failed to copy: httpReadSeeker: failed open: unexpected status code http://192.0.2.50:5000/v2/library/python/blobs/sha256:2222222222222222222222222222222222222222222222222222222222222222?ns=docker.io: 500 Internal Server Error
EOF
for err_case in 503 502 tls http-on-https blob-500; do
  for mode in strict plain; do
    run_mirror_case "$mode" "$m9_dir" "http://192.0.2.50:5000/" "" "" "docker build -t app:1 ." "$m9_dir/$err_case.log:1" "-:0"
    if [ "$rc" -ne 0 ] || [ "$tries" -ne 2 ] ||
       ! grep -qF "pull mirror.gcr.io/library/python:3.9" <<<"$ops" ||
       ! grep -qF "tag mirror.gcr.io/library/python:3.9 -> python:3.9" <<<"$ops" ||
       ! grep -qF "pre-pulled via mirror.gcr.io" <<<"$out"; then
      fail "mirror $err_case ($mode): want rc=0 tries=2 fallback pull+tag+source; got rc=$rc tries=$tries ops=[$ops]"
    else
      echo "ok   - mirror $err_case ($mode): fell back via mirror.gcr.io and rebuilt green"
    fi
  done
done

# Case M10: persistent mirror outage after fallback -> single-shot bound stops
# at attempt 2 with exactly one fallback pull (never loops).
for mode in strict plain; do
  run_mirror_case "$mode" "$m9_dir" "http://192.0.2.50:5000/" "" "" "docker build -t app:1 ." \
    "$m1_dir/mirror-down.log:1" "$m1_dir/mirror-down.log:1" "$m1_dir/mirror-down.log:1" "-:0"
  pull_count="$(grep -c '^pull ' <<<"$ops" || true)"
  if [ "$rc" -ne 1 ] || [ "$tries" -ne 2 ] || [ "$pull_count" -ne 1 ]; then
    fail "persistent mirror outage ($mode): want rc=1 tries=2 pulls=1; got rc=$rc tries=$tries pulls=$pull_count ops=[$ops]"
  else
    echo "ok   - persistent mirror outage ($mode): bounded to 1 fallback pull and stopped at attempt 2"
  fi
done

# Case M11a: host-boundary guard — configured mirror 192.0.2.5 must NOT match
# log lines naming 192.0.2.50:5000.
for mode in strict plain; do
  run_mirror_case "$mode" "$m9_dir" "http://192.0.2.5/" "" "" "docker build -t app:1 ." "$m1_dir/mirror-down.log:1" "-:0"
  if [ "$rc" -ne 1 ] || [ "$tries" -ne 1 ] || grep -q '^pull ' <<<"$ops"; then
    fail "host-boundary guard ($mode): want rc=1 tries=1 no fallback; got rc=$rc tries=$tries ops=[$ops]"
  else
    echo "ok   - host-boundary guard ($mode): prefix host did not falsely trigger fallback"
  fi
done

# Case M11b: request-line guard — RUN step output naming the configured mirror
# and `dial tcp` without a registry request token must NOT trigger fallback.
cat >"$m9_dir/run-step-decoy.log" <<'EOF'
#7 [2/3] RUN curl -fsS http://192.0.2.50:5000/healthz
#7 0.512 dial tcp 192.0.2.50:5000: connect: connection refused
#7 ERROR: process "/bin/sh -c curl -fsS http://192.0.2.50:5000/healthz" did not complete successfully: exit code: 7
EOF
for mode in strict plain; do
  run_mirror_case "$mode" "$m9_dir" "http://192.0.2.50:5000/" "" "" "docker build -t app:1 ." "$m9_dir/run-step-decoy.log:1" "-:0"
  if [ "$rc" -ne 1 ] || [ "$tries" -ne 1 ] || grep -q '^pull ' <<<"$ops"; then
    fail "request-line guard ($mode): want rc=1 tries=1 no fallback; got rc=$rc tries=$tries ops=[$ops]"
  else
    echo "ok   - request-line guard ($mode): RUN-step error naming mirror did not falsely trigger fallback"
  fi
done

# Case M12a: failed fallback pull (mirror.gcr.io lacks one image) on a build
# that also hit a transient Docker Hub 429 falls through to standard retry.
for mode in strict plain; do
  run_mirror_case "$mode" "$m2_dir" "http://192.0.2.50:5000/" "" "alpine" "docker compose build" "$m2_dir/mirror-timeout-and-429.log:1" "-:0"
  if [ "$rc" -ne 0 ] || [ "$tries" -ne 2 ] ||
     ! grep -qF "falling through to standard retry handling" <<<"$out"; then
    fail "failed fallback falls through to transient retry ($mode): want rc=0 tries=2; got rc=$rc tries=$tries"
  else
    echo "ok   - failed fallback falls through to transient retry ($mode): retried 429 and succeeded on attempt 2"
  fi
done

# Case M12b: transient timeout on fallback pull from mirror.gcr.io retries pull
# once and rebuilds green.
for mode in strict plain; do
  FAKE_DOCKER_PULL_FAIL_ONCE_PATTERN="python" \
    run_mirror_case "$mode" "$m9_dir" "http://192.0.2.50:5000/" "" "" "docker build -t app:1 ." "$m1_dir/mirror-down.log:1" "-:0"
  pull_count="$(grep -c '^pull mirror\.gcr\.io/library/python:3\.9$' <<<"$ops" || true)"
  if [ "$rc" -ne 0 ] || [ "$tries" -ne 2 ] || [ "$pull_count" -ne 2 ]; then
    fail "transient fallback pull retry ($mode): want rc=0 tries=2 pulls=2; got rc=$rc tries=$tries pulls=$pull_count ops=[$ops]"
  else
    echo "ok   - transient fallback pull retry ($mode): retried mirror.gcr.io pull once and rebuilt green"
  fi
done

# Case M12c: persistent transient timeout on fallback pull from mirror.gcr.io
# stops after exactly 2 pulls (bounded single retry) and emits ::warning::.
for mode in strict plain; do
  FAKE_DOCKER_PULL_FAIL_MSG='Error response from daemon: Get "https://mirror.gcr.io/v2/": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers)' \
    run_mirror_case "$mode" "$m9_dir" "http://192.0.2.50:5000/" "" "python" "docker build -t app:1 ." "$m1_dir/mirror-down.log:1" "-:0"
  pull_count="$(grep -c '^pull mirror\.gcr\.io/library/python:3\.9$' <<<"$ops" || true)"
  if [ "$rc" -ne 1 ] || [ "$tries" -ne 1 ] || [ "$pull_count" -ne 2 ] ||
     ! grep -qF "::warning::Configured registry mirror is unreachable and fallback pre-pull via mirror.gcr.io failed" <<<"$out"; then
    fail "persistent transient fallback pull ($mode): want rc=1 tries=1 pulls=2 and ::warning::; got rc=$rc tries=$tries pulls=$pull_count ops=[$ops]"
  else
    echo "ok   - persistent transient fallback pull ($mode): bounded at 2 pulls and emitted ::warning::"
  fi
done

# Case M13: green builds report which image source they used (configured mirror,
# default registry, and fallback with local-tag reuse note).
for mode in strict plain; do
  run_mirror_case "$mode" "$m9_dir" "http://192.0.2.50:5000/" "" "" "docker build -t app:1 ." "-:0"
  if [ "$rc" -ne 0 ] || ! grep -qF "source: configured registry mirror or local daemon cache" <<<"$out"; then
    fail "green source report with mirror ($mode): missing source line; rc=$rc out=[$out]"
  else
    echo "ok   - green source report with mirror ($mode): reported configured mirror / local cache"
  fi
  run_mirror_case "$mode" "$m9_dir" "" "" "" "docker build -t app:1 ." "-:0"
  if [ "$rc" -ne 0 ] || ! grep -qF "source: default registry or local daemon cache" <<<"$out"; then
    fail "green source report without mirror ($mode): missing source line; rc=$rc out=[$out]"
  else
    echo "ok   - green source report without mirror ($mode): reported default registry / local cache"
  fi
done

# Case M14: docker_pull_retry host-less blob-phase failures (500 / download
# failed after attempts=N) trigger fallback when a mirror is configured, and do
# NOT trigger fallback when no mirror is configured.
cat >"$m7_dir/pull-blob-500.log" <<'EOF'
Error response from daemon: received unexpected HTTP status: 500 Internal Server Error
EOF
cat >"$m7_dir/pull-blob-eof.log" <<'EOF'
download failed after attempts=6: unexpected EOF
EOF
for pull_case in pull-blob-500 pull-blob-eof; do
  for mode in strict plain; do
    state="$mirror_case_dir/state"
    rm -rf "$state"; mkdir -p "$state"; : >"$state/ops"; cp "$m7_dir/$pull_case.log" "$state/pull_log"
    (
      cd "$m7_dir"
      export PATH="$mirror_case_dir/bin:$PATH" FAKE_DOCKER_STATE="$state" FAKE_DOCKER_INFO_FMT="http://192.0.2.50:5000/" FAKE_DOCKER_DIRECT_PULL_FAIL_IMG="mongo:7"
      if [ "$mode" = strict ]; then set -euo pipefail; fi
      # shellcheck source=docker-build-retry.sh
      source "$helper"
      DOCKER_PULL_RETRY_ATTEMPTS=2 DOCKER_PULL_RETRY_BACKOFF=0 docker_pull_retry mongo:7
    ) >"$state/out" 2>&1
    rc=$?
    ops="$(cat "$state/ops")"
    if [ "$rc" -ne 0 ] ||
       ! grep -qF "pull mirror.gcr.io/library/mongo:7" <<<"$ops" ||
       ! grep -qF "tag mirror.gcr.io/library/mongo:7 -> mongo:7" <<<"$ops"; then
      fail "docker_pull_retry $pull_case with mirror ($mode): want rc=0 and fallback pull+tag; got rc=$rc ops=[$ops]"
    else
      echo "ok   - docker_pull_retry $pull_case with mirror ($mode): fell back via mirror.gcr.io"
    fi
  done
done
for mode in strict plain; do
  state="$mirror_case_dir/state"
  rm -rf "$state"; mkdir -p "$state"; : >"$state/ops"; cp "$m7_dir/pull-blob-500.log" "$state/pull_log"
  (
    cd "$m7_dir"
    export PATH="$mirror_case_dir/bin:$PATH" FAKE_DOCKER_STATE="$state" FAKE_DOCKER_INFO_FMT="" FAKE_DOCKER_DIRECT_PULL_FAIL_IMG="mongo:7"
    if [ "$mode" = strict ]; then set -euo pipefail; fi
    # shellcheck source=docker-build-retry.sh
    source "$helper"
    DOCKER_PULL_RETRY_ATTEMPTS=2 DOCKER_PULL_RETRY_BACKOFF=0 docker_pull_retry mongo:7
  ) >"$state/out" 2>&1
  rc=$?
  ops="$(cat "$state/ops")"
  if [ "$rc" -ne 1 ] || grep -q "mirror.gcr.io" <<<"$ops"; then
    fail "docker_pull_retry pull-blob-500 without mirror ($mode): want rc=1 and no mirror.gcr.io pull; got rc=$rc ops=[$ops]"
  else
    echo "ok   - docker_pull_retry pull-blob-500 without mirror ($mode): did not falsely fall back"
  fi
done

# Case M14c: docker_pull_retry blob failure explicitly naming another upstream
# registry (registry-1.docker.io) must NOT trigger mirror.gcr.io fallback even
# when a mirror is configured.
cat >"$m7_dir/pull-other-reg-500.log" <<'EOF'
Error response from daemon: Get "https://registry-1.docker.io/v2/library/mongo/blobs/sha256:2222": received unexpected HTTP status: 500 Internal Server Error
EOF
for mode in strict plain; do
  state="$mirror_case_dir/state"
  rm -rf "$state"; mkdir -p "$state"; : >"$state/ops"; cp "$m7_dir/pull-other-reg-500.log" "$state/pull_log"
  (
    cd "$m7_dir"
    export PATH="$mirror_case_dir/bin:$PATH" FAKE_DOCKER_STATE="$state" FAKE_DOCKER_INFO_FMT="http://192.0.2.50:5000/" FAKE_DOCKER_DIRECT_PULL_FAIL_IMG="mongo:7"
    if [ "$mode" = strict ]; then set -euo pipefail; fi
    # shellcheck source=docker-build-retry.sh
    source "$helper"
    DOCKER_PULL_RETRY_ATTEMPTS=2 DOCKER_PULL_RETRY_BACKOFF=0 docker_pull_retry mongo:7
  ) >"$state/out" 2>&1
  rc=$?
  ops="$(cat "$state/ops")"
  if [ "$rc" -ne 1 ] || grep -q "mirror.gcr.io" <<<"$ops"; then
    fail "docker_pull_retry other-registry blob 500 ($mode): want rc=1 and no mirror.gcr.io pull; got rc=$rc ops=[$ops]"
  else
    echo "ok   - docker_pull_retry other-registry blob 500 ($mode): skipped mirror fallback for non-mirror registry"
  fi
done

if [ "$failures" -gt 0 ]; then
  echo "$failures case(s) failed"
  exit 1
fi
echo "all docker_build_retry cases passed"
