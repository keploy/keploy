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
#   compose-pull-docker-hub-rate-limit.log  job 149999759456's `docker compose`
#       pull failure (go-memory-load record_latest_replay_build), verbatim,
#       timestamps cut: Docker Hub 429 Too Many Requests on postgres:16-alpine.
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

# --- docker_compose_pull_retry ---
#
# run_compose_pull <mode> <backoff_mode> <profiles> <log:code>...
#   backoff_mode: "zero" sets DOCKER_PULL_RETRY_BACKOFF=0; "default" leaves it
#   unset and records every sleep argument in $work/sleeps via a fake sleep.
#   profiles: value for COMPOSE_PROFILES (empty leaves it unset).
# Records every invocation of fake docker in $work/docker-args.
run_compose_pull() {
  local mode="$1" backoff_mode="$2" profiles="$3" spec
  shift 3
  : >"$work/outputs"
  : >"$work/codes"
  : >"$work/docker-args"
  : >"$work/sleeps"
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
    docker() {
      printf '%s | profiles=%s\n' "$*" "${COMPOSE_PROFILES:-}" >>"$work/docker-args"
      fake_build
    }
    sleep() {
      echo "$1" >>"$work/sleeps"
    }
    # shellcheck source=docker-build-retry.sh
    source "$helper"
    unset DOCKER_PULL_RETRY_BACKOFF
    if [ "$backoff_mode" = zero ]; then
      DOCKER_PULL_RETRY_BACKOFF=0
      export DOCKER_PULL_RETRY_BACKOFF
    fi
    if [ -n "$profiles" ]; then
      COMPOSE_PROFILES="$profiles" DOCKER_PULL_RETRY_ATTEMPTS=$# docker_compose_pull_retry
    else
      unset COMPOSE_PROFILES
      DOCKER_PULL_RETRY_ATTEMPTS=$# docker_compose_pull_retry
    fi
  ) >"$work/out" 2>&1
  rc=$?
  out="$(LC_ALL=C tr -d '\000' <"$work/out")"
  tries="$(cat "$work/attempts")"
}

# 1. Verbatim Docker Hub 429 during compose pull is retried and passes
#    --policy missing --ignore-buildable with COMPOSE_PROFILES preserved.
for mode in strict plain; do
  run_compose_pull "$mode" zero loadtest "compose-pull-docker-hub-rate-limit.log:1" "-:0"
  if [ "$tries" -ne 2 ] || [ "$rc" -ne 0 ] ||
    ! grep -qx 'compose pull --policy missing --ignore-buildable | profiles=loadtest' "$work/docker-args"; then
    fail "docker_compose_pull_retry 429 recovery ($mode): want 2 attempts, rc=0, --policy missing --ignore-buildable and profiles=loadtest; got tries=$tries rc=$rc args=$(cat "$work/docker-args")"
  else
    echo "ok   - docker_compose_pull_retry 429 recovery ($mode): retried with --policy missing --ignore-buildable and COMPOSE_PROFILES"
  fi

  run_compose_pull "$mode" zero "" "compose-pull-docker-hub-rate-limit.log:1" "compose-pull-docker-hub-rate-limit.log:1"
  if [ "$tries" -ne 2 ] || [ "$rc" -ne 1 ] ||
    ! grep -q 'did not succeed in 2 attempts' <<<"$out"; then
    fail "docker_compose_pull_retry 429 exhausted ($mode): want 2 attempts, rc=1; got tries=$tries rc=$rc"
  else
    echo "ok   - docker_compose_pull_retry 429 exhausted ($mode): failed after 2 attempts"
  fi
done

# 2. Permanent pull errors fail on attempt 1 without retrying.
perm_log="$work/compose-pull-manifest-unknown.log"
cat >"$perm_log" <<'EOF'
 Image postgres:does-not-exist Pulling
Error response from daemon: manifest for postgres:does-not-exist not found: manifest unknown: manifest unknown
EOF
for mode in strict plain; do
  run_compose_pull "$mode" zero "" "$perm_log:1" "-:0"
  if [ "$tries" -ne 1 ] || [ "$rc" -ne 1 ] ||
    ! grep -q 'retrying will not clear' <<<"$out"; then
    fail "docker_compose_pull_retry permanent error ($mode): want 1 attempt, rc=1; got tries=$tries rc=$rc"
  else
    echo "ok   - docker_compose_pull_retry permanent error ($mode): aborted on attempt 1"
  fi
done

# 3. Default backoff pacing: rate limits start at 15s (15, 30) to span Docker
#    Hub's rolling window, while plain transport faults start at 5s (5, 10).
run_compose_pull strict default "" \
  "compose-pull-docker-hub-rate-limit.log:1" \
  "compose-pull-docker-hub-rate-limit.log:1" \
  "-:0"
got_sleeps="$(tr '\n' ',' <"$work/sleeps")"
if [ "$tries" -ne 3 ] || [ "$rc" -ne 0 ] || [ "$got_sleeps" != "15,30," ]; then
  fail "docker_compose_pull_retry rate-limit default backoff: want sleeps 15,30,; got tries=$tries rc=$rc sleeps=$got_sleeps"
else
  echo "ok   - docker_compose_pull_retry rate-limit default backoff: 15s, 30s"
fi

timeout_log="$work/compose-pull-client-timeout.log"
cat >"$timeout_log" <<'EOF'
Error response from daemon: Get "https://registry-1.docker.io/v2/": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers)
EOF
run_compose_pull strict default "" "$timeout_log:1" "$timeout_log:1" "-:0"
got_sleeps="$(tr '\n' ',' <"$work/sleeps")"
if [ "$tries" -ne 3 ] || [ "$rc" -ne 0 ] || [ "$got_sleeps" != "5,10," ]; then
  fail "docker_compose_pull_retry transport default backoff: want sleeps 5,10,; got tries=$tries rc=$rc sleeps=$got_sleeps"
else
  echo "ok   - docker_compose_pull_retry transport default backoff: 5s, 10s"
fi

# 4. Non-UTF-8 bytes in a compose pull failure log still match under UTF-8 locale.
if [ -n "$utf8" ]; then
  bin_pull="$work/compose-pull-binary-429.log"
  {
    printf ' Image postgres:16-alpine Pulling \377\376\n'
    cat "$logs/compose-pull-docker-hub-rate-limit.log"
  } >"$bin_pull"
  LC_ALL="$utf8" run_compose_pull strict zero "" "$bin_pull:1" "-:0"
  if [ "$tries" -ne 2 ] || [ "$rc" -ne 0 ]; then
    fail "docker_compose_pull_retry non-UTF-8 log in $utf8: want 2 attempts, rc=0; got tries=$tries rc=$rc"
  else
    echo "ok   - docker_compose_pull_retry non-UTF-8 log in $utf8: retried"
  fi
fi

# 5. Static invariant: every script under test_workflow_scripts/ that builds
#    with `docker_build_retry docker compose build` must also pre-pull compose
#    service images via `docker_compose_pull_retry` (and include any compose
#    `--profile <name>` it runs via COMPOSE_PROFILES=<name>).
check_compose_pull_guard() {
  local script="$1" prof
  if ! grep -Eq '^[[:space:]]*docker_build_retry[[:space:]]+docker[[:space:]]+compose[[:space:]]+build([[:space:]]|$)' "$script"; then
    return 0
  fi
  if ! grep -Eq '(^|[[:space:]])docker_compose_pull_retry([[:space:]]|$)' "$script"; then
    echo "missing docker_compose_pull_retry in $script"
    return 1
  fi
  prof="$(sed -n 's/.*docker[[:space:]]\{1,\}compose[[:space:]]\{1,\}--profile[[:space:]]\{1,\}\([A-Za-z0-9_-]\{1,\}\).*/\1/p' "$script" | sort -u)"
  for p in $prof; do
    if ! grep -Eq "COMPOSE_PROFILES=.*${p}.*docker_compose_pull_retry" "$script"; then
      echo "missing COMPOSE_PROFILES=$p on docker_compose_pull_retry in $script"
      return 1
    fi
  done
  return 0
}

checked_compose_scripts=0
while IFS= read -r script; do
  case "$script" in
    *.tests.sh) continue ;;
  esac
  if grep -Eq '^[[:space:]]*docker_build_retry[[:space:]]+docker[[:space:]]+compose[[:space:]]+build([[:space:]]|$)' "$script"; then
    checked_compose_scripts=$((checked_compose_scripts + 1))
    if ! guard_err="$(check_compose_pull_guard "$script")"; then
      fail "compose pull guard: $guard_err"
    fi
  fi
done < <(find "$here" -name '*.sh' -type f | LC_ALL=C sort)

if [ "$checked_compose_scripts" -lt 7 ]; then
  fail "compose pull guard: expected at least 7 compose-build scripts, found $checked_compose_scripts"
else
  echo "ok   - compose pull guard: all $checked_compose_scripts compose-build scripts pre-pull with docker_compose_pull_retry"
fi

# Negative checks proving the guard catches regressions.
bad_no_pull="$work/bad-no-pull.sh"
cat >"$bad_no_pull" <<'EOF'
#!/usr/bin/env bash
docker_build_retry docker compose build
EOF
if check_compose_pull_guard "$bad_no_pull" >/dev/null 2>&1; then
  fail "compose pull guard negative check: failed to catch missing docker_compose_pull_retry"
else
  echo "ok   - compose pull guard negative check: caught missing docker_compose_pull_retry"
fi

bad_no_profile="$work/bad-no-profile.sh"
cat >"$bad_no_profile" <<'EOF'
#!/usr/bin/env bash
docker_build_retry docker compose build
docker_compose_pull_retry
docker compose --profile loadtest run --rm k6
EOF
if check_compose_pull_guard "$bad_no_profile" >/dev/null 2>&1; then
  fail "compose pull guard negative check: failed to catch missing COMPOSE_PROFILES=loadtest"
else
  echo "ok   - compose pull guard negative check: caught missing COMPOSE_PROFILES=loadtest"
fi

if [ "$failures" -gt 0 ]; then
  echo "$failures case(s) failed"
  exit 1
fi
echo "all docker_build_retry cases passed"
