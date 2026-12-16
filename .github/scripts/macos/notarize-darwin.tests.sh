#!/usr/bin/env bash
# Tests for notarize-darwin.sh. Run by linux-ci-scripts.yml, or locally (it
# needs bash, tar, sed, awk and sha256sum or shasum, and leaves nothing
# behind):
#
#   bash .github/scripts/macos/notarize-darwin.tests.sh
#
# Stand-ins replace codesign, ditto and xcrun: codesign and xcrun's
# notarytool answer each call with the next line of a queue the case writes
# (the last line again once the queue is used up; past 20 calls a failure
# that is not tried again, so a loop without its bound ends), and record
# their arguments; ditto zips with tar (on macOS the real ditto runs). A
# stand-in sleep records each pause and returns at once, so the cases can
# check the backoff; only the bound cases sleep for real, 1 s pauses against a
# bound of 2 s. A run past 30 s is stopped and fails. About ten seconds in all.
#
# The answers are the ones Apple's tools give: the 500 is the poll that ended
# v3.7.9's release, word for word.
#
# The workflow cases read release.yml: build-darwin downloads the state,
# resumes or builds, signs, submits, keeps the state as an artifact BEFORE it
# waits, waits, then packages; every step a resumed attempt must skip says
# so, and none that it needs does.
set -u
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
script="$here/notarize-darwin.sh"
release_yml="$here/../../workflows/release.yml"
tmp=$(mktemp -d)
main=$$
# Only this shell removes $tmp. A child it forks (a run, a watchdog) that a
# signal ends before bash has dropped the inherited EXIT trap runs the trap
# too, and $$ is this shell's pid in the child as well; the pid sh reports
# as its parent is the shell running the trap.
cleanup() {
  # shellcheck disable=SC2016 # sh expands $PPID
  if [ "$(exec sh -c 'echo "$PPID"')" = "$main" ]; then
    rm -rf "$tmp"
  fi
}
trap cleanup EXIT
fails=0
pass() { printf 'ok   %s\n' "$1"; }
fail() {
  printf 'FAIL %s: %s\n' "$1" "$2"
  fails=$((fails + 1))
}

ID=6362ffd4-c23f-42c5-9a83-50b83f46f408
OTHER=0b5c1e6a-1111-4c2d-8e3f-123456789abc
PW='s3cret-app-password'
ERR500='Error: HTTP status code: 500. Internal server error. Error communicating with authentication service. Please try again at a later time.'
ERRNET='Error: The network connection was lost.'
ERR401='Error: HTTP status code: 401. Invalid credentials. Username or password is incorrect. Use the app-specific password generated at appleid.apple.com. Ensure that all authentication arguments are correct.'
TSERR='dist/keploy: The timestamp service is not available.'

mkdir -p "$tmp/bin"
cat >"$tmp/bin/xcrun" <<'EOF'
#!/usr/bin/env bash
# xcrun notarytool SUB ...: answers from $FAKE/q.SUB, one line per call,
# "RC<TAB>TEXT" (TEXT's \n are newlines); stdout on 0, stderr otherwise.
[ "$1" = notarytool ] || exit 64
sub=$2
printf '%s\n' "$*" >>"$FAKE/calls"
n=$(cat "$FAKE/n.$sub" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" >"$FAKE/n.$sub"
if [ "$n" -gt 20 ]; then
  echo "stand-in: notarytool $sub called $n times" >&2
  exit 1
fi
line=$(sed -n "${n}p" "$FAKE/q.$sub")
[ -n "$line" ] || line=$(tail -n 1 "$FAKE/q.$sub")
rc=${line%%	*}
text=$(printf '%b' "${line#*	}")
if [ "$rc" = 0 ]; then printf '%s\n' "$text"; else printf '%s\n' "$text" >&2; fi
exit "$rc"
EOF
cat >"$tmp/bin/codesign" <<'EOF'
#!/usr/bin/env bash
printf 'codesign %s\n' "$*" >>"$FAKE/calls"
n=$(cat "$FAKE/n.codesign" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" >"$FAKE/n.codesign"
if [ "$n" -gt 20 ]; then
  echo "stand-in: codesign called $n times" >&2
  exit 1
fi
line=$(sed -n "${n}p" "$FAKE/q.codesign")
[ -n "$line" ] || line=$(tail -n 1 "$FAKE/q.codesign")
rc=${line%%	*}
printf '%b\n' "${line#*	}" >&2
exit "$rc"
EOF
cat >"$tmp/bin/ditto" <<'EOF'
#!/usr/bin/env bash
# As macOS's ditto: a file zipped alone is stored under its own name.
[ $# -eq 4 ] || exit 64
case "$1 $2" in
"-c -k") tar -C "$(dirname "$3")" -cf "$4" "$(basename "$3")" ;;
"-x -k") tar -xf "$3" -C "$4" ;;
*) exit 64 ;;
esac
EOF
# Dittos that fail one way each: zipping, unzipping, or unzipping into two
# files or into a directory.
mkdir -p "$tmp/ditto"
printf '#!/usr/bin/env bash\nexit 1\n' >"$tmp/ditto/zip-fails"
# fake_unzip: a ditto that only unzips, by the script on stdin.
fake_unzip() {
  # shellcheck disable=SC2016 # the stand-in's own text
  printf '#!/usr/bin/env bash\n[ "$1" = -x ] || exit 64\n'
  cat
}
fake_unzip >"$tmp/ditto/unzip-fails" <<'EOF'
exit 1
EOF
fake_unzip >"$tmp/ditto/unzip-two" <<'EOF'
echo a >"$4/keploy"
echo b >"$4/extra"
EOF
fake_unzip >"$tmp/ditto/unzip-dir" <<'EOF'
mkdir "$4/keploy"
EOF
# sleep, first on the script's PATH: records each pause in $FAKE/sleeps and
# returns at once. The bound cases set REALSLEEP=1.
mkdir -p "$tmp/fakesleep" "$tmp/sha-not-hex" "$tmp/sha-short" "$tmp/no-mktemp"
printf '#!/usr/bin/env bash\nexit 1\n' >"$tmp/no-mktemp/mktemp"
cat >"$tmp/fakesleep/sleep" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$1" >>"$FAKE/sleeps"
EOF
# SHA-256 tools that print 64 characters that are not hex, or a short hex.
for t in shasum sha256sum; do
  printf '#!/usr/bin/env bash\necho "%s  x"\n' "$(printf 'g%.0s' $(seq 64))" >"$tmp/sha-not-hex/$t"
  printf '#!/usr/bin/env bash\necho "abc123  x"\n' >"$tmp/sha-short/$t"
done
chmod +x "$tmp/bin/"* "$tmp/ditto/"* "$tmp/fakesleep/"* "$tmp/sha-not-hex/"* "$tmp/sha-short/"* "$tmp/no-mktemp/"*
# On macOS the real ditto zips and unzips.
ditto_bin="$tmp/bin/ditto"
if [ "$(uname)" = Darwin ] && [ -x /usr/bin/ditto ]; then
  ditto_bin=/usr/bin/ditto
fi

sha_of() {
  if command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1"; else sha256sum "$1"; fi | awk '{print $1}'
}

# fresh NAME: a new case directory $c with a binary $c/dist/keploy and empty
# queues; FAKE points at it.
fresh() {
  c="$tmp/$1"
  mkdir -p "$c/dist"
  printf 'keploy darwin binary %s\n' "$1" >"$c/dist/keploy"
  export FAKE="$c"
  : >"$c/calls"
  : >"$c/sleeps"
}
# q SUB LINE...: the answers of notarytool SUB (or codesign).
q() {
  local sub=$1
  shift
  printf '%s\n' "$@" >"$FAKE/q.$sub"
}
ok() { printf '0\t%s' "$1"; }
er() { printf '1\t%s' "$1"; }
info() { ok "{\"createdDate\":\"2026-11-17T20:04:18.092Z\",\"id\":\"$ID\",\"name\":\"keploy.zip\",\"status\":\"$1\"}"; }
# applog STATUS SHA [JOB]: notarytool log's JSON, pretty-printed as Apple's is.
applog() {
  ok "{\\n  \"logFormatVersion\": 1,\\n  \"jobId\": \"${3:-$ID}\",\\n  \"status\": \"$1\",\\n  \"statusSummary\": \"Ready for distribution\",\\n  \"archiveFilename\": \"keploy.zip\",\\n  \"sha256\": \"$2\",\\n  \"ticketContents\": [{\"path\": \"keploy.zip/keploy\", \"digestAlgorithm\": \"SHA-256\", \"cdhash\": \"abc\", \"arch\": \"arm64\"}],\\n  \"issues\": null\\n}"
}

# run ARGS...: notarize-darwin.sh with the stand-ins and pauses that are
# recorded, not slept; its exit in $code, its stdout in $c/out, stderr in
# $c/err. A run past 30 s is stopped and fails its case, so a wait that never
# ends is a failure, not a hang. Variables change one input: POLL, BACKOFF,
# WAITS and ATTEMPTS; IDENTITY, APPLEID, TEAMID and PASSWORD (empty for
# unset); DITTO; RUNID (empty for no GITHUB_RUN_ID); XPATH (put first on the
# PATH); REALSLEEP=1 (sleep for real).
run() {
  local path=$PATH pid dog
  [ -n "${REALSLEEP:-}" ] || path="$tmp/fakesleep:$path"
  [ -z "${XPATH:-}" ] || path="$XPATH:$path"
  rm -f "$c/hung"
  env PATH="$path" NOTARIZE_XCRUN="$tmp/bin/xcrun" \
    NOTARIZE_CODESIGN="$tmp/bin/codesign" NOTARIZE_DITTO="${DITTO:-$ditto_bin}" \
    NOTARIZE_IDENTITY="${IDENTITY-Developer ID Application: Test}" \
    NOTARIZE_APPLE_ID="${APPLEID-dev@example.com}" NOTARIZE_TEAM_ID="${TEAMID-TEAM123}" \
    NOTARIZE_PASSWORD="${PASSWORD-$PW}" NOTARIZE_POLL_S="${POLL:-0}" \
    NOTARIZE_BACKOFF_S="${BACKOFF:-0}" NOTARIZE_WAIT_S="${WAITS:-60}" \
    NOTARIZE_ATTEMPTS="${ATTEMPTS:-3}" GITHUB_RUN_ID="${RUNID-44164655348}" \
    bash "$script" "$@" >"$c/out" 2>"$c/err" &
  pid=$!
  # The watchdog gets a process group of its own (set -m), and stopping it
  # stops that whole group: killing only its shell would leave the sleep it
  # is in running on its own after the tests end.
  set -m
  watchdog "$pid" </dev/null >/dev/null 2>&1 &
  dog=$!
  set +m
  wait "$pid"
  code=$?
  kill -- -"$dog" 2>/dev/null
  wait "$dog" 2>/dev/null
  if [ -e "$c/hung" ]; then
    fail "${c##*/}" "notarize-darwin.sh $1 ran past 30 s and was stopped"
  fi
}
# watchdog PID: stops PID if it runs past 30 s, and says so in $c/hung.
watchdog() {
  local i=0
  while [ "$i" -lt 30 ] && kill -0 "$1" 2>/dev/null; do
    sleep 1
    i=$((i + 1))
  done
  if kill -0 "$1" 2>/dev/null; then
    : >"$c/hung"
    kill "$1"
  fi
}
sleeps() { tr '\n' ' ' <"$c/sleeps" | sed 's/ $//'; }
expect_sleeps() {
  if [ "$(sleeps)" = "$2" ]; then pass "$1: paused $2"; else fail "$1" "paused '$(sleeps)', want '$2'"; fi
}
calls() { grep -c -- "$1" "$c/calls"; }
expect_code() {
  if [ "$code" -eq "$2" ]; then pass "$1: exit $2"; else fail "$1" "exit $code, want $2; stderr: $(cat "$c/err")"; fi
}
expect_err() {
  if grep -qF -- "$2" "$c/err"; then pass "$1: says '$2'"; else fail "$1" "stderr lacks '$2': $(cat "$c/err")"; fi
}
expect_calls() {
  local n
  n=$(calls "$2")
  if [ "$n" -eq "$3" ]; then pass "$1: $3 call(s) of '$2'"; else fail "$1" "$n call(s) of '$2', want $3"; fi
}
no_secret() {
  if grep -qF -- "$PW" "$c/out" "$c/err"; then fail "$1" "the password was printed"; else pass "$1: the password is not printed"; fi
}
# submitted NAME: a case whose state holds a submission of its binary.
submitted() {
  fresh "$1"
  q submit "$(ok "{\"id\":\"$ID\",\"message\":\"Successfully uploaded file\",\"path\":\"$c/state/keploy.zip\"}")"
  run submit "$c/dist/keploy" "$c/state"
  [ "$code" -eq 0 ] || fail "$1" "setup submit exited $code: $(cat "$c/err")"
  cp "$c/dist/keploy" "$c/signed"
  rm -f "$c/dist/keploy"
  sum=$(sha_of "$c/state/keploy.zip")
  : >"$c/calls"
  : >"$c/sleeps"
}

# --- sign ---
fresh sign-ok
q codesign "$(printf '0\tdist/keploy: signed Mach-O thin (arm64)')"
run sign "$c/dist/keploy"
expect_code sign-ok 0
expect_calls sign-ok "codesign -s Developer ID Application: Test -f -v --timestamp --options runtime $c/dist/keploy" 1

fresh sign-timestamp-retried
q codesign "$(printf '1\t%s' "$TSERR")" "$(printf '1\t%s' "$TSERR")" "$(printf '0\tsigned')"
run sign "$c/dist/keploy"
expect_code sign-timestamp-retried 0
expect_calls sign-timestamp-retried "codesign -s" 3
expect_err sign-timestamp-retried "try 1 of 3"

fresh sign-timestamp-every-try
q codesign "$(printf '1\t%s' "$TSERR")"
run sign "$c/dist/keploy"
expect_code sign-timestamp-every-try 5
expect_calls sign-timestamp-every-try "codesign -s" 3
expect_sleeps sign-timestamp-every-try "0 0"
expect_err sign-timestamp-every-try "timestamp.apple.com"
expect_err sign-timestamp-every-try "Rerun only the failed build-darwin job"

fresh sign-no-identity
q codesign "$(printf '1\tDeveloper ID Application: Test: no identity found')"
run sign "$c/dist/keploy"
expect_code sign-no-identity 1
expect_calls sign-no-identity "codesign -s" 1
expect_err sign-no-identity "failed; nothing was submitted to Apple."

fresh sign-identity-unset
IDENTITY='' run sign "$c/dist/keploy"
expect_code sign-identity-unset 2
expect_err sign-identity-unset "NOTARIZE_IDENTITY is not set"
expect_calls sign-identity-unset "codesign" 0

fresh sign-args
q codesign "$(printf '0\tsigned')"
run sign "$c/dist/keploy" "$c/dist/keploy"
expect_code sign-args 2
expect_calls sign-args "codesign" 0

# The pauses between tries double from NOTARIZE_BACKOFF_S up to 300 s.
fresh sign-backoff
q codesign "$(printf '1\t%s' "$TSERR")"
ATTEMPTS=7 BACKOFF=15 run sign "$c/dist/keploy"
expect_code sign-backoff 5
expect_calls sign-backoff "codesign -s" 7
expect_sleeps sign-backoff "15 30 60 120 240 300"

fresh sign-no-binary
q codesign "$(printf '0\tsigned')"
run sign "$c/dist/missing"
expect_code sign-no-binary 2
expect_calls sign-no-binary "codesign" 0

# --- submit ---
fresh submit-ok
q submit "$(ok "{\"id\":\"$ID\",\"message\":\"Successfully uploaded file\",\"path\":\"x\"}")"
run submit "$c/dist/keploy" "$c/state"
expect_code submit-ok 0
if [ "$(cat "$c/state/submission-id" 2>/dev/null)" = "$ID" ]; then pass "submit-ok: the id is kept"; else fail submit-ok "submission-id is '$(cat "$c/state/submission-id" 2>/dev/null)'"; fi
if [ "$(sha_of "$c/state/keploy.zip")" = "$(cat "$c/state/keploy.zip.sha256")" ]; then pass "submit-ok: the zip's SHA-256 is kept"; else fail submit-ok "keploy.zip.sha256 does not match the zip"; fi
expect_calls submit-ok "notarytool submit $c/state/keploy.zip --no-wait --apple-id dev@example.com --password $PW --team-id TEAM123 --output-format json" 1
expect_err submit-ok "submission $ID"
no_secret submit-ok

fresh submit-500-retried
q submit "$(er "$ERR500")" "$(ok "{\"id\":\"$ID\",\"message\":\"Successfully uploaded file\"}")"
run submit "$c/dist/keploy" "$c/state"
expect_code submit-500-retried 0
expect_calls submit-500-retried "notarytool submit" 2
if [ "$(cat "$c/state/submission-id" 2>/dev/null)" = "$ID" ]; then pass "submit-500-retried: the id is kept"; else fail submit-500-retried "no id kept"; fi

fresh submit-500-every-try
q submit "$(er "$ERR500")"
run submit "$c/dist/keploy" "$c/state"
expect_code submit-500-every-try 5
expect_calls submit-500-every-try "notarytool submit" 3
expect_err submit-500-every-try "failed on every try; nothing is waiting on Apple."
if [ -e "$c/state/submission-id" ]; then fail submit-500-every-try "an id was kept"; else pass "submit-500-every-try: no id kept"; fi

fresh submit-401
q submit "$(er "$ERR401")"
run submit "$c/dist/keploy" "$c/state"
expect_code submit-401 1
expect_calls submit-401 "notarytool submit" 1
expect_err submit-401 "refused $c/state/keploy.zip; nothing is waiting on Apple."

fresh submit-429-retried
q submit "$(er 'Error: HTTP status code: 429. Too many requests.')" "$(ok "{\"id\":\"$ID\"}")"
run submit "$c/dist/keploy" "$c/state"
expect_code submit-429-retried 0
expect_calls submit-429-retried "notarytool submit" 2

fresh submit-no-id
q submit "$(ok '{"message":"Successfully uploaded file"}')"
run submit "$c/dist/keploy" "$c/state"
expect_code submit-no-id 1
if [ -e "$c/state/submission-id" ]; then fail submit-no-id "an id was kept"; else pass "submit-no-id: no id kept"; fi

fresh submit-bad-id
q submit "$(ok '{"id":"6362ffd4-c23f-42c5-9a83-50b83f46f40g"}')"
run submit "$c/dist/keploy" "$c/state"
expect_code submit-bad-id 1
expect_err submit-bad-id "gave no submission id"

fresh submit-short-id
q submit "$(ok '{"id":"6362ffd4-c23f"}')"
run submit "$c/dist/keploy" "$c/state"
expect_code submit-short-id 1
expect_err submit-short-id "gave no submission id"

fresh submit-id-unkept
mkdir -p "$c/state/submission-id.tmp"
q submit "$(ok "{\"id\":\"$ID\"}")"
run submit "$c/dist/keploy" "$c/state"
expect_code submit-id-unkept 1
expect_err submit-id-unkept "cannot keep submission $ID in $c/state"
if [ -e "$c/state/submission-id" ]; then fail submit-id-unkept "an id was kept"; else pass "submit-id-unkept: no id kept"; fi

fresh submit-args
run submit "$c/dist/keploy"
expect_code submit-args 2

fresh submit-no-binary
q submit "$(ok "{\"id\":\"$ID\"}")"
run submit "$c/dist/missing" "$c/state"
expect_code submit-no-binary 2
expect_err submit-no-binary "submit: no binary at $c/dist/missing"
expect_calls submit-no-binary "notarytool" 0

fresh submit-state-unmakeable
: >"$c/file"
q submit "$(ok "{\"id\":\"$ID\"}")"
run submit "$c/dist/keploy" "$c/file/state"
expect_code submit-state-unmakeable 1
expect_err submit-state-unmakeable "submit: cannot make $c/file/state"
expect_calls submit-state-unmakeable "notarytool" 0

fresh submit-zip-fails
q submit "$(ok "{\"id\":\"$ID\"}")"
DITTO="$tmp/ditto/zip-fails" run submit "$c/dist/keploy" "$c/state"
expect_code submit-zip-fails 1
expect_err submit-zip-fails "zipping $c/dist/keploy with ditto failed"
expect_calls submit-zip-fails "notarytool" 0

for s in not-hex short; do
  fresh "submit-sha-$s"
  q submit "$(ok "{\"id\":\"$ID\"}")"
  XPATH="$tmp/sha-$s" run submit "$c/dist/keploy" "$c/state"
  expect_code "submit-sha-$s" 1
  expect_err "submit-sha-$s" "no SHA-256 for $c/state/keploy.zip"
  expect_calls "submit-sha-$s" "notarytool" 0
done

fresh submit-twice
mkdir -p "$c/state" && echo "$OTHER" >"$c/state/submission-id"
q submit "$(ok "{\"id\":\"$ID\"}")"
run submit "$c/dist/keploy" "$c/state"
expect_code submit-twice 1
expect_calls submit-twice "notarytool submit" 0

for v in NOTARIZE_APPLE_ID NOTARIZE_TEAM_ID NOTARIZE_PASSWORD; do
  fresh "submit-no-$v"
  q submit "$(ok "{\"id\":\"$ID\"}")"
  case $v in
  NOTARIZE_APPLE_ID) APPLEID='' run submit "$c/dist/keploy" "$c/state" ;;
  NOTARIZE_TEAM_ID) TEAMID='' run submit "$c/dist/keploy" "$c/state" ;;
  NOTARIZE_PASSWORD) PASSWORD='' run submit "$c/dist/keploy" "$c/state" ;;
  esac
  expect_code "submit-no-$v" 2
  expect_err "submit-no-$v" "submit: $v is not set"
  expect_calls "submit-no-$v" "notarytool" 0
done

# Which failures are tried again. Each text that is tried again matches one
# of the script's transient patterns and no other, so a pattern dropped fails
# its own row; a 4xx other than 429 is final even when it says "try again".
n=0
while IFS='|' read -r want text; do
  n=$((n + 1))
  fresh "class-$n"
  q submit "$(er "$text")" "$(ok "{\"id\":\"$ID\"}")"
  run submit "$c/dist/keploy" "$c/state"
  if [ "$want" = again ]; then
    if [ "$code" -eq 0 ] && [ "$(calls "notarytool submit")" -eq 2 ]; then pass "class: tried again: $text"; else fail "class-$n" "'$text' was not tried again (exit $code)"; fi
  elif [ "$code" -eq 1 ] && [ "$(calls "notarytool submit")" -eq 1 ]; then
    pass "class: final: $text"
  else
    fail "class-$n" "'$text' was not final (exit $code)"
  fi
done <<'ROWS'
again|Error: HTTP status code: 503.
again|Error: HTTP status code: 429.
again|Error: Internal Server Error
again|Error: Service Unavailable
again|Error: Bad Gateway
again|Error: Gateway Timeout
again|Error: Gateway Time-out
again|Error: Please Try Again later.
again|Error: Error communicating with the notary service.
again|Error: The request timed out.
again|Error: The network connection was lost.
again|Error: The Internet connection appears to be offline.
again|Error: A server with the specified hostname could not be found.
again|Error: Could not connect to the server.
again|Error: Connection reset by peer
again|Error: The connection was reset.
again|Error: Error Domain=NSURLErrorDomain Code=-1001
again|dist/keploy: The timestamp service is not available.
final|Error: HTTP status code: 400. Bad request. Please try again.
final|Error: HTTP status code: 410. Gone. Please try again.
final|Error: HTTP status code: 420. Please try again.
final|Error: HTTP status code: 428. Please try again.
final|Error: HTTP status code: 430. Please try again.
final|Error: HTTP status code: 499. Please try again.
final|error: http status code: 403. please try again.
final|Error: The file is not a valid archive.
ROWS

# --- resume ---
submitted resume-yes
run resume "$c/state"
expect_code resume-yes 0
if [ "$(cat "$c/out")" = "resume=true" ]; then pass "resume-yes: resume=true"; else fail resume-yes "printed '$(cat "$c/out")'"; fi
expect_err resume-yes "resuming submission $ID"

fresh resume-args
run resume
expect_code resume-args 2

fresh resume-none
run resume "$c/state"
expect_code resume-none 0
if [ "$(cat "$c/out")" = "resume=false" ]; then pass "resume-none: resume=false"; else fail resume-none "printed '$(cat "$c/out")'"; fi
expect_err resume-none "no earlier attempt of this run submitted the binary"

submitted resume-bad-id
echo "not-an-id" >"$c/state/submission-id"
run resume "$c/state"
if [ "$(cat "$c/out")" = "resume=false" ] && [ ! -e "$c/state/submission-id" ]; then pass "resume-bad-id: resume=false, state cleared"; else fail resume-bad-id "printed '$(cat "$c/out")'"; fi
expect_err resume-bad-id "submission id is not one"

submitted resume-no-zip
rm "$c/state/keploy.zip"
run resume "$c/state"
if [ "$(cat "$c/out")" = "resume=false" ] && [ ! -e "$c/state/submission-id" ]; then pass "resume-no-zip: resume=false, state cleared"; else fail resume-no-zip "printed '$(cat "$c/out")'"; fi
expect_err resume-no-zip "the earlier attempt's zip is missing"

submitted resume-no-sum
rm "$c/state/keploy.zip.sha256"
run resume "$c/state"
if [ "$(cat "$c/out")" = "resume=false" ]; then pass "resume-no-sum: resume=false"; else fail resume-no-sum "printed '$(cat "$c/out")'"; fi
expect_err resume-no-sum "the earlier attempt's zip is missing"

submitted resume-no-zip-no-sum
rm "$c/state/keploy.zip" "$c/state/keploy.zip.sha256"
run resume "$c/state"
if [ "$(cat "$c/out")" = "resume=false" ] && [ ! -e "$c/state/submission-id" ]; then pass "resume-no-zip-no-sum: resume=false, state cleared"; else fail resume-no-zip-no-sum "printed '$(cat "$c/out")'"; fi
expect_err resume-no-zip-no-sum "the earlier attempt's zip is missing"

submitted resume-zip-changed
echo extra >>"$c/state/keploy.zip"
run resume "$c/state"
if [ "$(cat "$c/out")" = "resume=false" ] && [ ! -e "$c/state/keploy.zip" ]; then pass "resume-zip-changed: resume=false, state cleared"; else fail resume-zip-changed "printed '$(cat "$c/out")'"; fi
expect_err resume-zip-changed "does not match the SHA-256 kept with it"

# --- wait ---
submitted wait-accepted
q info "$(info 'In Progress')" "$(info 'In Progress')" "$(info Accepted)"
q log "$(applog Accepted "$sum")"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-accepted 0
if cmp -s "$c/dist/keploy" "$c/signed"; then pass "wait-accepted: BIN is the accepted binary"; else fail wait-accepted "BIN is not the submitted binary"; fi
if [ -x "$c/dist/keploy" ]; then pass "wait-accepted: BIN is executable"; else fail wait-accepted "BIN is not executable"; fi
expect_calls wait-accepted "notarytool info $ID " 3
expect_err wait-accepted "submission $ID: Apple's status: In Progress (poll 1"
no_secret wait-accepted

# v3.7.9's poll: one 500 between two In Progress, then Accepted.
submitted wait-500-resumed
q info "$(info 'In Progress')" "$(er "$ERR500")" "$(er "$ERRNET")" "$(info 'In Progress')" "$(info Accepted)"
q log "$(applog Accepted "$sum")"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-500-resumed 0
expect_calls wait-500-resumed "notarytool info $ID " 5
expect_calls wait-500-resumed "notarytool info" 5
expect_calls wait-500-resumed "notarytool submit" 0
expect_err wait-500-resumed "asking Apple's notary service failed (poll 2, exit 1)"
expect_err wait-500-resumed "Error communicating with authentication service"

# After a failed poll the pauses double from NOTARIZE_BACKOFF_S; an answer
# from Apple starts them over, and In Progress waits NOTARIZE_POLL_S.
submitted wait-backoff
q info "$(er "$ERR500")" "$(er "$ERR500")" "$(info 'In Progress')" "$(er "$ERRNET")" "$(info Accepted)"
q log "$(applog Accepted "$sum")"
BACKOFF=15 POLL=30 WAITS=5400 run wait "$c/state" "$c/dist/keploy"
expect_code wait-backoff 0
expect_sleeps wait-backoff "15 30 30 15"

# No pause runs past the bound.
submitted wait-pause-capped
q info "$(info 'In Progress')" "$(info Accepted)"
q log "$(applog Accepted "$sum")"
POLL=1000 WAITS=100 run wait "$c/state" "$c/dist/keploy"
expect_code wait-pause-capped 0
p=$(sleeps)
if [ "$p" = 100 ] || [ "$p" = 99 ]; then pass "wait-pause-capped: paused ${p}s of the 100 s bound"; else fail wait-pause-capped "paused '$p', want 99 or 100"; fi

submitted wait-args
run wait "$c/state"
expect_code wait-args 2
expect_calls wait-args "notarytool" 0

submitted wait-no-password
q info "$(info Accepted)"
PASSWORD='' run wait "$c/state" "$c/dist/keploy"
expect_code wait-no-password 2
expect_err wait-no-password "wait: NOTARIZE_PASSWORD is not set"
expect_calls wait-no-password "notarytool" 0

submitted wait-bad-id
echo 6362ffd4-c23f >"$c/state/submission-id"
q info "$(info Accepted)"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-bad-id 1
expect_err wait-bad-id "'6362ffd4-c23f' in $c/state is not a submission id"
expect_calls wait-bad-id "notarytool" 0

for r in sum zip-and-sum; do
  submitted "wait-no-$r"
  rm "$c/state/keploy.zip.sha256"
  [ "$r" = sum ] || rm "$c/state/keploy.zip"
  q info "$(info Accepted)"
  q log "$(applog Accepted "$sum")"
  run wait "$c/state" "$c/dist/keploy"
  expect_code "wait-no-$r" 1
  expect_err "wait-no-$r" "is missing or is not the zip sent as submission $ID"
  expect_calls "wait-no-$r" "notarytool" 0
done

submitted wait-invalid
q info "$(info 'In Progress')" "$(info Invalid)"
q log "$(ok '{"status": "Invalid", "issues": [{"message": "The signature does not include a secure timestamp."}]}')"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-invalid 1
expect_err wait-invalid "answered Invalid for submission $ID"
expect_err wait-invalid "The signature does not include a secure timestamp."
if [ -e "$c/dist/keploy" ]; then fail wait-invalid "BIN was written"; else pass "wait-invalid: BIN not written"; fi

submitted wait-rejected
q info "$(info Rejected)"
q log "$(ok '{"status": "Rejected"}')"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-rejected 1
expect_err wait-rejected "answered Rejected for submission $ID"
if [ -e "$c/dist/keploy" ]; then fail wait-rejected "BIN was written"; else pass "wait-rejected: BIN not written"; fi

submitted wait-unknown-status
q info "$(info 'Accepted-ish')"
q log "$(applog Accepted "$sum")"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-unknown-status 1
expect_calls wait-unknown-status "notarytool info" 1
expect_err wait-unknown-status "answered 'Accepted-ish' for submission $ID, which is not one of its statuses"
if [ -e "$c/dist/keploy" ]; then fail wait-unknown-status "BIN was written"; else pass "wait-unknown-status: BIN not written"; fi

submitted wait-no-status
q info "$(ok "{\"id\":\"$ID\"}")"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-no-status 1
expect_calls wait-no-status "notarytool info" 1
expect_err wait-no-status "answered '' for submission $ID, which is not one of its statuses"

submitted wait-401
q info "$(info 'In Progress')" "$(er "$ERR401")"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-401 1
expect_calls wait-401 "notarytool info" 2
expect_err wait-401 "a failure another try cannot fix; the binary is not released."

submitted wait-bound-in-progress
q info "$(info 'In Progress')"
REALSLEEP=1 POLL=1 WAITS=2 run wait "$c/state" "$c/dist/keploy"
expect_code wait-bound-in-progress 5
expect_err wait-bound-in-progress "Apple's notary service has not accepted submission $ID"
expect_err wait-bound-in-progress "its last status: In Progress"
expect_err wait-bound-in-progress "gh run rerun 44164655348 --failed): it resumes submission $ID"
if [ -e "$c/dist/keploy" ]; then fail wait-bound-in-progress "BIN was written"; else pass "wait-bound-in-progress: BIN not written"; fi
n=$(calls "notarytool info")
if [ "$n" -ge 2 ] && [ "$n" -le 4 ]; then pass "wait-bound-in-progress: polled $n times in 2 s"; else fail wait-bound-in-progress "polled $n times in 2 s"; fi
# A rerun resumes the same submission: no submit, Accepted.
q info "$(info Accepted)"
q log "$(applog Accepted "$sum")"
: >"$c/calls"
run resume "$c/state"
if [ "$(cat "$c/out")" = "resume=true" ]; then pass "wait-bound-in-progress: the rerun resumes"; else fail wait-bound-in-progress "rerun printed '$(cat "$c/out")'"; fi
run wait "$c/state" "$c/dist/keploy"
expect_code wait-bound-in-progress-rerun 0
expect_calls wait-bound-in-progress-rerun "notarytool info $ID " 1
expect_calls wait-bound-in-progress-rerun "notarytool submit" 0
if cmp -s "$c/dist/keploy" "$c/signed"; then pass "wait-bound-in-progress-rerun: BIN is the accepted binary"; else fail wait-bound-in-progress-rerun "BIN differs"; fi

submitted wait-bound-errors
q info "$(er "$ERR500")"
REALSLEEP=1 BACKOFF=1 WAITS=2 run wait "$c/state" "$c/dist/keploy"
expect_code wait-bound-errors 5
expect_err wait-bound-errors "its last status: none yet; its last error: $ERR500"

submitted wait-zip-changed
echo extra >>"$c/state/keploy.zip"
q info "$(info Accepted)"
q log "$(applog Accepted "$sum")"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-zip-changed 1
expect_calls wait-zip-changed "notarytool" 0
expect_err wait-zip-changed "is missing or is not the zip sent as submission $ID"

submitted wait-log-other-sha
q info "$(info Accepted)"
q log "$(applog Accepted 0000000000000000000000000000000000000000000000000000000000000000)"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-log-other-sha 1
expect_err wait-log-other-sha "names an archive with SHA-256"
if [ -e "$c/dist/keploy" ]; then fail wait-log-other-sha "BIN was written"; else pass "wait-log-other-sha: BIN not written"; fi

submitted wait-log-other-job
q info "$(info Accepted)"
q log "$(applog Accepted "$sum" "$OTHER")"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-log-other-job 1
expect_err wait-log-other-job "the log it gave is of '$OTHER'"
if [ -e "$c/dist/keploy" ]; then fail wait-log-other-job "BIN was written"; else pass "wait-log-other-job: BIN not written"; fi

submitted wait-log-not-accepted
q info "$(info Accepted)"
q log "$(applog Invalid "$sum")"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-log-not-accepted 1
expect_err wait-log-not-accepted "its log says 'Invalid'"
if [ -e "$c/dist/keploy" ]; then fail wait-log-not-accepted "BIN was written"; else pass "wait-log-not-accepted: BIN not written"; fi

submitted wait-log-401
q info "$(info Accepted)"
q log "$(er "$ERR401")"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-log-401 1
expect_calls wait-log-401 "notarytool log" 1
expect_err wait-log-401 "but its log could not be read; the binary is not released."

submitted wait-unzip-fails
q info "$(info Accepted)"
q log "$(applog Accepted "$sum")"
DITTO="$tmp/ditto/unzip-fails" run wait "$c/state" "$c/dist/keploy"
expect_code wait-unzip-fails 1
expect_err wait-unzip-fails "unzipping $c/state/keploy.zip with ditto failed"

for r in two dir; do
  submitted "wait-unzip-$r"
  q info "$(info Accepted)"
  q log "$(applog Accepted "$sum")"
  DITTO="$tmp/ditto/unzip-$r" run wait "$c/state" "$c/dist/keploy"
  expect_code "wait-unzip-$r" 1
  expect_err "wait-unzip-$r" "$c/state/keploy.zip does not hold exactly one file"
  if [ -e "$c/dist/keploy" ]; then fail "wait-unzip-$r" "BIN was written"; else pass "wait-unzip-$r: BIN not written"; fi
done

submitted wait-bin-unwritable
: >"$c/file"
q info "$(info Accepted)"
q log "$(applog Accepted "$sum")"
run wait "$c/state" "$c/file/keploy"
expect_code wait-bin-unwritable 1
expect_err wait-bin-unwritable "cannot write $c/file/keploy"

submitted wait-no-tmp
q info "$(info Accepted)"
q log "$(applog Accepted "$sum")"
XPATH="$tmp/no-mktemp" run wait "$c/state" "$c/dist/keploy"
expect_code wait-no-tmp 1
expect_err wait-no-tmp "no temporary directory"

submitted wait-log-500-retried
q info "$(info Accepted)"
q log "$(er "$ERR500")" "$(applog Accepted "$sum")"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-log-500-retried 0
expect_calls wait-log-500-retried "notarytool log $ID " 2

submitted wait-log-500-every-try
q info "$(info Accepted)"
q log "$(er "$ERR500")"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-log-500-every-try 5
expect_err wait-log-500-every-try "gh run rerun 44164655348 --failed): it resumes submission $ID"

# Outside a GitHub run the hint names no run.
submitted wait-hint-no-run
q info "$(info Accepted)"
q log "$(er "$ERR500")"
RUNID='' run wait "$c/state" "$c/dist/keploy"
expect_code wait-hint-no-run 5
expect_err wait-hint-no-run "Rerun only the failed build-darwin job: it resumes submission $ID"
if grep -q 'gh run rerun' "$c/err"; then fail wait-hint-no-run "named a run: $(cat "$c/err")"; else pass "wait-hint-no-run: names no run"; fi

submitted wait-no-state
rm "$c/state/submission-id"
q info "$(info Accepted)"
run wait "$c/state" "$c/dist/keploy"
expect_code wait-no-state 2

# --- usage ---
fresh usage
run
expect_code usage-none 2
run frobnicate
expect_code usage-unknown 2
for v in POLL:NOTARIZE_POLL_S WAITS:NOTARIZE_WAIT_S ATTEMPTS:NOTARIZE_ATTEMPTS BACKOFF:NOTARIZE_BACKOFF_S; do
  case ${v%%:*} in
  POLL) POLL=x run resume "$c/state" ;;
  WAITS) WAITS=x run resume "$c/state" ;;
  ATTEMPTS) ATTEMPTS=x run resume "$c/state" ;;
  BACKOFF) BACKOFF=x run resume "$c/state" ;;
  esac
  expect_code "usage-${v#*:}" 2
  expect_err "usage-${v#*:}" "${v#*:} must be a whole number, got 'x'"
done
ATTEMPTS=0 run resume "$c/state"
expect_code usage-zero-attempts 2
expect_err usage-zero-attempts "NOTARIZE_ATTEMPTS must be 1 or more"
ATTEMPTS=1 run resume "$c/state"
expect_code usage-one-attempt 0

# --- verify-signer ---
fresh verify-signer-ok
q codesign "0	$c/dist/keploy: valid on disk" \
  "0	Executable=$c/dist/keploy\nAuthority=Developer ID Application: Example Dev (ABCDE12345)\nTeamIdentifier=ABCDE12345\nCodeDirectory v=20500 flags=0x10000(runtime)\nTimestamp=Dec 16, 2026 at 12:00:00 PM"
IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
  NOTARIZE_EXPECTED_TEAM_ID=ABCDE12345 \
  run verify-signer "$c/dist/keploy"
expect_code verify-signer-ok 0
expect_calls verify-signer-ok "codesign --verify --strict --verbose=2 " 1
expect_calls verify-signer-ok "codesign -dv --verbose=4 " 1
expect_err verify-signer-ok "verified signature on $c/dist/keploy"

fresh verify-signer-strict-fail
q codesign "1	$c/dist/keploy: invalid signature (code or signature have been modified)"
IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
  NOTARIZE_EXPECTED_TEAM_ID=ABCDE12345 \
  run verify-signer "$c/dist/keploy"
expect_code verify-signer-strict-fail 1
expect_err verify-signer-strict-fail "codesign --verify --strict failed"

fresh verify-signer-wrong-team
q codesign "0	valid on disk" \
  "0	Authority=Developer ID Application: Example Dev (ABCDE12345)\nTeamIdentifier=WRONG12345\nCodeDirectory v=20500 flags=0x10000(runtime)\nTimestamp=Dec 16, 2026"
IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
  NOTARIZE_EXPECTED_TEAM_ID=ABCDE12345 \
  run verify-signer "$c/dist/keploy"
expect_code verify-signer-wrong-team 1
expect_err verify-signer-wrong-team "TeamIdentifier does not match expected 'ABCDE12345'"

fresh verify-signer-no-runtime
q codesign "0	valid on disk" \
  "0	Executable=/tmp/runtime/keploy\nAuthority=Developer ID Application: Example Dev (ABCDE12345)\nTeamIdentifier=ABCDE12345\nCodeDirectory v=20500 flags=0x0(none)\nTimestamp=Dec 16, 2026"
IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
  NOTARIZE_EXPECTED_TEAM_ID=ABCDE12345 \
  run verify-signer "$c/dist/keploy"
expect_code verify-signer-no-runtime 1
expect_err verify-signer-no-runtime "hardened runtime flag"

fresh verify-signer-wrong-authority
q codesign "0	valid on disk" \
  "0	Authority=Developer ID Application: Other Corp (ABCDE12345)\nTeamIdentifier=ABCDE12345\nCodeDirectory v=20500 flags=0x10000(runtime)\nTimestamp=Dec 16, 2026"
IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
  NOTARIZE_EXPECTED_TEAM_ID=ABCDE12345 \
  run verify-signer "$c/dist/keploy"
expect_code verify-signer-wrong-authority 1
expect_err verify-signer-wrong-authority "Authority does not match expected"

fresh verify-signer-no-timestamp
q codesign "0	valid on disk" \
  "0	Authority=Developer ID Application: Example Dev (ABCDE12345)\nTeamIdentifier=ABCDE12345\nCodeDirectory v=20500 flags=0x10000(runtime)\nTimestamp="
IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
  NOTARIZE_EXPECTED_TEAM_ID=ABCDE12345 \
  run verify-signer "$c/dist/keploy"
expect_code verify-signer-no-timestamp 1
expect_err verify-signer-no-timestamp "missing a secure timestamp"

fresh verify-signer-inspect-fail
q codesign "0	valid on disk" \
  "1	Authority=Developer ID Application: Example Dev (ABCDE12345)\nTeamIdentifier=ABCDE12345\nCodeDirectory v=20500 flags=0x10000(runtime)\nTimestamp=Dec 16, 2026"
IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
  NOTARIZE_EXPECTED_TEAM_ID=ABCDE12345 \
  run verify-signer "$c/dist/keploy"
expect_code verify-signer-inspect-fail 1
expect_err verify-signer-inspect-fail "codesign inspect failed"

fresh verify-signer-team-substring
q codesign "0	valid on disk" \
  "0	Executable=/tmp/TeamIdentifier=ABCDE12345/keploy\nAuthority=Developer ID Application: Example Dev (ABCDE12345)\nTeamIdentifier=OTHER99999\nCodeDirectory v=20500 flags=0x10000(runtime)\nTimestamp=Dec 16, 2026"
IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
  NOTARIZE_EXPECTED_TEAM_ID=ABCDE12345 \
  run verify-signer "$c/dist/keploy"
expect_code verify-signer-team-substring 1
expect_err verify-signer-team-substring "TeamIdentifier does not match expected"

fresh verify-signer-authority-substring
q codesign "0	valid on disk" \
  "0	Authority=Developer ID Application: Example Dev (ABCDE12345) Extra\nTeamIdentifier=ABCDE12345\nCodeDirectory v=20500 flags=0x10000(runtime)\nTimestamp=Dec 16, 2026"
IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
  NOTARIZE_EXPECTED_TEAM_ID=ABCDE12345 \
  run verify-signer "$c/dist/keploy"
expect_code verify-signer-authority-substring 1
expect_err verify-signer-authority-substring "Authority does not match expected"

fresh verify-signer-runtime-substring
q codesign "0	valid on disk" \
  "0	Authority=Developer ID Application: Example Dev (ABCDE12345)\nTeamIdentifier=ABCDE12345\nCodeDirectory v=20500 flags=0x0(not_runtime)\nTimestamp=Dec 16, 2026"
IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
  NOTARIZE_EXPECTED_TEAM_ID=ABCDE12345 \
  run verify-signer "$c/dist/keploy"
expect_code verify-signer-runtime-substring 1
expect_err verify-signer-runtime-substring "hardened runtime flag"

fresh verify-signer-runtime-suffix
q codesign "0	valid on disk" \
  "0	Authority=Developer ID Application: Example Dev (ABCDE12345)\nTeamIdentifier=ABCDE12345\nCodeDirectory v=20500 flags=0x0(runtime_disabled)\nTimestamp=Dec 16, 2026"
IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
  NOTARIZE_EXPECTED_TEAM_ID=ABCDE12345 \
  run verify-signer "$c/dist/keploy"
expect_code verify-signer-runtime-suffix 1
expect_err verify-signer-runtime-suffix "hardened runtime flag"

fresh verify-signer-usage
IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
  NOTARIZE_EXPECTED_TEAM_ID='' \
  run verify-signer "$c/dist/keploy"
expect_code verify-signer-usage 2
expect_err verify-signer-usage "NOTARIZE_EXPECTED_TEAM_ID is not set"

# --- check-cert (two-tier leaf cert expiry guard: warn < 60d, fail < 7d) ---
if ! command -v openssl >/dev/null 2>&1; then
  fail check-cert-prereq "openssl is required to run check-cert tests"
else
  gen_cert() {
    local days=$1 out=$2 key_out=${3:-/dev/null}
    openssl req -x509 -newkey rsa:2048 -nodes -keyout "$key_out" -out "$out" \
      -days "$days" -subj "/CN=Developer ID Application: Example Dev (ABCDE12345)" 2>/dev/null
  }
  mk_security_stub() {
    local cert_path=$1 stub=$2 log_path=$3
    cat >"$stub" <<SECEOF
#!/usr/bin/env bash
printf 'security %s\n' "\$*" >>"$log_path"
if [ -n "$cert_path" ] && [ -f "$cert_path" ]; then
  cat "$cert_path"
  exit 0
fi
echo "SecKeychainSearchCopyNext: The specified item could not be found in the keychain." >&2
exit 44
SECEOF
    chmod +x "$stub"
  }

  fresh check-cert-valid
  gen_cert 90 "$c/cert.pem"
  mk_security_stub "$c/cert.pem" "$c/fake-security" "$c/calls"
  NOTARIZE_SECURITY="$c/fake-security" \
    IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
    NOTARIZE_CERT_WARN_DAYS=60 NOTARIZE_CERT_FAIL_DAYS=7 \
    run check-cert
  expect_code check-cert-valid 0
  expect_calls check-cert-valid "security find-certificate -a -c Developer ID Application: Example Dev (ABCDE12345) -p" 1
  expect_err check-cert-valid "check-cert: signing certificate"
  expect_err check-cert-valid "is valid for at least 60 days"
  if grep -q '::warning::' "$c/out"; then fail check-cert-valid "unexpected warning on valid cert"; else pass "check-cert-valid: no warning emitted"; fi

  fresh check-cert-warn-tier
  gen_cert 30 "$c/cert.pem"
  mk_security_stub "$c/cert.pem" "$c/fake-security" "$c/calls"
  GITHUB_STEP_SUMMARY="$c/summary.md" \
    NOTARIZE_SECURITY="$c/fake-security" \
    IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
    NOTARIZE_CERT_WARN_DAYS=60 NOTARIZE_CERT_FAIL_DAYS=7 \
    run check-cert
  expect_code check-cert-warn-tier 0
  expect_err check-cert-warn-tier "check-cert: WARNING: signing certificate"
  if grep -qF '::warning::notarize-darwin: check-cert: signing certificate' "$c/out"; then pass "check-cert-warn-tier: emits ::warning annotation"; else fail check-cert-warn-tier "stdout lacked ::warning: $(cat "$c/out")"; fi
  if grep -qF 'macOS Signing Certificate Expiry Warning' "$c/summary.md"; then pass "check-cert-warn-tier: writes GITHUB_STEP_SUMMARY"; else fail check-cert-warn-tier "summary missing warning"; fi

  fresh check-cert-fail-tier
  gen_cert 5 "$c/cert.pem"
  mk_security_stub "$c/cert.pem" "$c/fake-security" "$c/calls"
  NOTARIZE_SECURITY="$c/fake-security" \
    IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
    NOTARIZE_CERT_WARN_DAYS=60 NOTARIZE_CERT_FAIL_DAYS=7 \
    run check-cert
  expect_code check-cert-fail-tier 1
  expect_err check-cert-fail-tier "check-cert: signing certificate"
  expect_err check-cert-fail-tier "expires within 7 days"
  if grep -qF '::error::notarize-darwin: check-cert: signing certificate' "$c/out"; then pass "check-cert-fail-tier: emits ::error annotation"; else fail check-cert-fail-tier "stdout lacked ::error: $(cat "$c/out")"; fi

  fresh check-cert-ambiguous
  gen_cert 90 "$c/cert1.pem"
  gen_cert 90 "$c/cert2.pem"
  cat "$c/cert1.pem" "$c/cert2.pem" >"$c/two-certs.pem"
  mk_security_stub "$c/two-certs.pem" "$c/fake-security" "$c/calls"
  NOTARIZE_SECURITY="$c/fake-security" \
    IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
    run check-cert
  expect_code check-cert-ambiguous 1
  expect_err check-cert-ambiguous "ambiguous signing certificate"

  fresh check-cert-missing
  mk_security_stub "" "$c/fake-security" "$c/calls"
  NOTARIZE_SECURITY="$c/fake-security" \
    IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
    run check-cert
  expect_code check-cert-missing 1
  expect_err check-cert-missing "could not find signing certificate"

  fresh check-cert-missing-rc0
  cat >"$c/fake-security-empty" <<'SECEOF'
#!/usr/bin/env bash
exit 0
SECEOF
  chmod +x "$c/fake-security-empty"
  NOTARIZE_SECURITY="$c/fake-security-empty" \
    IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
    run check-cert
  expect_code check-cert-missing-rc0 1
  expect_err check-cert-missing-rc0 "could not find signing certificate"

  fresh check-cert-security-nonzero-with-pem
  gen_cert 90 "$c/cert.pem"
  cat >"$c/fake-security-nonzero" <<SECEOF
#!/usr/bin/env bash
cat "$c/cert.pem"
exit 1
SECEOF
  chmod +x "$c/fake-security-nonzero"
  NOTARIZE_SECURITY="$c/fake-security-nonzero" \
    IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
    run check-cert
  expect_code check-cert-security-nonzero-with-pem 1
  expect_err check-cert-security-nonzero-with-pem "could not find signing certificate"

  fresh check-cert-corrupt-pem
  printf '%s\n' '-----BEGIN CERTIFICATE-----' 'not-valid-base64' '-----END CERTIFICATE-----' >"$c/corrupt.pem"
  mk_security_stub "$c/corrupt.pem" "$c/fake-security" "$c/calls"
  NOTARIZE_SECURITY="$c/fake-security" \
    IDENTITY='Developer ID Application: Example Dev (ABCDE12345)' \
    run check-cert
  expect_code check-cert-corrupt-pem 1
  expect_err check-cert-corrupt-pem "could not read expiry"

  fresh check-cert-bad-days
  NOTARIZE_CERT_WARN_DAYS=x run check-cert
  expect_code check-cert-bad-days 2
  expect_err check-cert-bad-days "NOTARIZE_CERT_WARN_DAYS must be a whole number, got 'x'"

  fresh check-cert-bad-fail-days
  NOTARIZE_CERT_FAIL_DAYS=-5 run check-cert
  expect_code check-cert-bad-fail-days 2
  expect_err check-cert-bad-fail-days "NOTARIZE_CERT_FAIL_DAYS must be a whole number, got '-5'"

  fresh check-cert-warn-lt-fail
  NOTARIZE_CERT_WARN_DAYS=5 NOTARIZE_CERT_FAIL_DAYS=10 run check-cert
  expect_code check-cert-warn-lt-fail 2
  expect_err check-cert-warn-lt-fail "must be >= NOTARIZE_CERT_FAIL_DAYS"

  # --- check-macho-cert (secret-free weekly release binary check) ---
  mk_macho_with_cert() {
    local days=$1 out_bin=$2 tmp_dir=$3
    gen_cert "$days" "$tmp_dir/leaf.pem" "$tmp_dir/leaf.key"
    printf 'payload' >"$tmp_dir/payload"
    openssl cms -sign -signer "$tmp_dir/leaf.pem" -inkey "$tmp_dir/leaf.key" \
      -in "$tmp_dir/payload" -out "$tmp_dir/cms.der" -outform DER -nodetach -nosmimecap 2>/dev/null
    python3 - "$tmp_dir/cms.der" "$out_bin" <<'PYMACHO'
import struct, sys
cms = open(sys.argv[1], "rb").read()
cms_blob = struct.pack(">II", 0xFADE0B01, 8 + len(cms)) + cms
hdr = struct.pack(">IIIII", 0xFADE0CC0, 20 + len(cms_blob), 1, 0x10000, 20)
superblob = hdr + cms_blob
sig_off = 64
macho = bytearray(sig_off)
struct.pack_into("<IIIIIII", macho, 0, 0xFEEDFACF, 0x0100000C, 0, 2, 1, 16, 0)
struct.pack_into("<IIII", macho, 32, 0x1D, 16, sig_off, len(superblob))
open(sys.argv[2], "wb").write(bytes(macho) + superblob)
PYMACHO
  }

  fresh check-macho-valid
  mk_macho_with_cert 90 "$c/bin" "$c"
  NOTARIZE_CERT_WARN_DAYS=60 NOTARIZE_CERT_FAIL_DAYS=7 run check-macho-cert "$c/bin"
  expect_code check-macho-valid 0
  expect_err check-macho-valid "check-macho-cert: signing certificate"
  expect_err check-macho-valid "is valid for at least 60 days"

  fresh check-macho-warn
  mk_macho_with_cert 30 "$c/bin" "$c"
  GITHUB_STEP_SUMMARY="$c/summary.md" NOTARIZE_CERT_WARN_DAYS=60 NOTARIZE_CERT_FAIL_DAYS=7 run check-macho-cert "$c/bin"
  expect_code check-macho-warn 0
  if grep -qF '::warning::notarize-darwin: check-macho-cert: signing certificate' "$c/out"; then pass "check-macho-warn: emits ::warning"; else fail check-macho-warn "missing ::warning: $(cat "$c/out")"; fi
  if grep -qF 'macOS Signing Certificate Expiry Warning' "$c/summary.md"; then pass "check-macho-warn: writes summary"; else fail check-macho-warn "summary missing warning"; fi

  fresh check-macho-fail
  mk_macho_with_cert 5 "$c/bin" "$c"
  NOTARIZE_CERT_WARN_DAYS=60 NOTARIZE_CERT_FAIL_DAYS=7 run check-macho-cert "$c/bin"
  expect_code check-macho-fail 1
  expect_err check-macho-fail "check-macho-cert: signing certificate"
  expect_err check-macho-fail "expires within 7 days"
  if grep -qF '::error::notarize-darwin: check-macho-cert: signing certificate' "$c/out"; then pass "check-macho-fail: emits ::error"; else fail check-macho-fail "missing ::error: $(cat "$c/out")"; fi

  # Multi-cert CMS chain: a long-lived CA cert precedes the expiring leaf (as
  # Apple's real Developer ID signature outputs CA/Root before the leaf).
  # check-macho-cert must select the Developer ID Application leaf, not the CA.
  mk_macho_from_cms_der() {
    local cms_der=$1 out_bin=$2
    python3 - "$cms_der" "$out_bin" <<'PYMACHO'
import struct, sys
cms = open(sys.argv[1], "rb").read()
cms_blob = struct.pack(">II", 0xFADE0B01, 8 + len(cms)) + cms
hdr = struct.pack(">IIIII", 0xFADE0CC0, 20 + len(cms_blob), 1, 0x10000, 20)
superblob = hdr + cms_blob
sig_off = 64
macho = bytearray(sig_off)
struct.pack_into("<IIIIIII", macho, 0, 0xFEEDFACF, 0x0100000C, 0, 2, 1, 16, 0)
struct.pack_into("<IIII", macho, 32, 0x1D, 16, sig_off, len(superblob))
open(sys.argv[2], "wb").write(bytes(macho) + superblob)
PYMACHO
  }

  fresh check-macho-chain-picks-leaf
  openssl req -x509 -newkey rsa:2048 -nodes -keyout "$c/ca.key" -out "$c/ca.pem" \
    -days 3650 -subj "/CN=Developer ID Certification Authority" 2>/dev/null
  gen_cert 5 "$c/leaf.pem" "$c/leaf.key"
  openssl crl2pkcs7 -nocrl -certfile "$c/ca.pem" -certfile "$c/leaf.pem" \
    -outform DER -out "$c/chain.der" 2>/dev/null
  mk_macho_from_cms_der "$c/chain.der" "$c/bin"
  NOTARIZE_CERT_WARN_DAYS=60 NOTARIZE_CERT_FAIL_DAYS=7 run check-macho-cert "$c/bin"
  expect_code check-macho-chain-picks-leaf 1
  expect_err check-macho-chain-picks-leaf "Developer ID Application"
  expect_err check-macho-chain-picks-leaf "expires within 7 days"

  fresh check-macho-no-leaf
  openssl req -x509 -newkey rsa:2048 -nodes -keyout "$c/ca.key" -out "$c/ca.pem" \
    -days 3650 -subj "/CN=Developer ID Certification Authority" 2>/dev/null
  openssl crl2pkcs7 -nocrl -certfile "$c/ca.pem" -outform DER -out "$c/caonly.der" 2>/dev/null
  mk_macho_from_cms_der "$c/caonly.der" "$c/bin"
  run check-macho-cert "$c/bin"
  expect_code check-macho-no-leaf 1
  expect_err check-macho-no-leaf "no Developer ID Application leaf certificate found"

  # Truncated LC_CODE_SIGNATURE load command (cmdsize=12 < 16 with trailing
  # bytes that could otherwise be misread as sig_size) must fail closed.
  fresh check-macho-truncated-lc
  python3 - "$c/trunc" <<'PYTRUNC'
import struct, sys
buf = bytearray(80)
struct.pack_into("<IIIIIII", buf, 0, 0xFEEDFACF, 0x0100000C, 0, 2, 1, 12, 0)
struct.pack_into("<III", buf, 32, 0x1D, 12, 48)
open(sys.argv[1], "wb").write(bytes(buf))
PYTRUNC
  run check-macho-cert "$c/trunc"
  expect_code check-macho-truncated-lc 1
  expect_err check-macho-truncated-lc "truncated LC_CODE_SIGNATURE command"

  # Non-thin-64 Mach-O >= 32 bytes (e.g. fat 0xCAFEBABE) exercises the magic check, not the <32 length guard.
  fresh check-macho-not-macho
  python3 - "$c/fat" <<'PYFAT'
import struct, sys
buf = bytearray(64)
struct.pack_into(">I", buf, 0, 0xCAFEBABE)
open(sys.argv[1], "wb").write(bytes(buf))
PYFAT
  run check-macho-cert "$c/fat"
  expect_code check-macho-not-macho 1
  expect_err check-macho-not-macho "not a thin 64-bit Mach-O binary"

  # Slot 0x10000 with wrong blob magic (!= 0xFADE0B01) must fail closed even when wrapping DER bytes.
  fresh check-macho-bad-cms-magic
  gen_cert 90 "$c/leaf.pem" "$c/leaf.key"
  openssl crl2pkcs7 -nocrl -certfile "$c/leaf.pem" -outform DER -out "$c/cms.der" 2>/dev/null
  python3 - "$c/cms.der" "$c/badmagic" <<'PYBADCMS'
import struct, sys
cms = open(sys.argv[1], "rb").read()
cms_blob = struct.pack(">II", 0xFADE0C02, 8 + len(cms)) + cms
hdr = struct.pack(">IIIII", 0xFADE0CC0, 20 + len(cms_blob), 1, 0x10000, 20)
superblob = hdr + cms_blob
sig_off = 64
macho = bytearray(sig_off)
struct.pack_into("<IIIIIII", macho, 0, 0xFEEDFACF, 0x0100000C, 0, 2, 1, 16, 0)
struct.pack_into("<IIII", macho, 32, 0x1D, 16, sig_off, len(superblob))
open(sys.argv[2], "wb").write(bytes(macho) + superblob)
PYBADCMS
  run check-macho-cert "$c/badmagic"
  expect_code check-macho-bad-cms-magic 1
  expect_err check-macho-bad-cms-magic "binary carries no CMS certificate signature"

  # Wrong SuperBlob magic (!= 0xFADE0CC0) wrapping a valid CMS blob must fail closed.
  fresh check-macho-bad-superblob-magic
  gen_cert 90 "$c/leaf.pem" "$c/leaf.key"
  openssl crl2pkcs7 -nocrl -certfile "$c/leaf.pem" -outform DER -out "$c/cms.der" 2>/dev/null
  python3 - "$c/cms.der" "$c/badsb" <<'PYBADSB'
import struct, sys
cms = open(sys.argv[1], "rb").read()
cms_blob = struct.pack(">II", 0xFADE0B01, 8 + len(cms)) + cms
hdr = struct.pack(">IIIII", 0xFADE0CC1, 20 + len(cms_blob), 1, 0x10000, 20)
superblob = hdr + cms_blob
sig_off = 64
macho = bytearray(sig_off)
struct.pack_into("<IIIIIII", macho, 0, 0xFEEDFACF, 0x0100000C, 0, 2, 1, 16, 0)
struct.pack_into("<IIII", macho, 32, 0x1D, 16, sig_off, len(superblob))
open(sys.argv[2], "wb").write(bytes(macho) + superblob)
PYBADSB
  run check-macho-cert "$c/badsb"
  expect_code check-macho-bad-superblob-magic 1
  expect_err check-macho-bad-superblob-magic "LC_CODE_SIGNATURE is not a SuperBlob"

  # Load command with cmdsize=4 (< 8) followed by overlapped valid cmdsize=8
  # and a valid LC_CODE_SIGNATURE at offset 44 must fail closed as malformed
  # rather than advancing 32 -> 36 -> 44 and accepting the 90-day cert.
  fresh check-macho-bad-cmdsize
  gen_cert 90 "$c/leaf.pem" "$c/leaf.key"
  openssl crl2pkcs7 -nocrl -certfile "$c/leaf.pem" -outform DER -out "$c/cms.der" 2>/dev/null
  python3 - "$c/cms.der" "$c/badcmd" <<'PYBADCMD'
import struct, sys
cms = open(sys.argv[1], "rb").read()
cms_blob = struct.pack(">II", 0xFADE0B01, 8 + len(cms)) + cms
hdr = struct.pack(">IIIII", 0xFADE0CC0, 20 + len(cms_blob), 1, 0x10000, 20)
superblob = hdr + cms_blob
sig_off = 64
macho = bytearray(sig_off)
struct.pack_into("<IIIIIII", macho, 0, 0xFEEDFACF, 0x0100000C, 0, 2, 3, 28, 0)
struct.pack_into("<III", macho, 32, 0x1, 4, 8)
struct.pack_into("<IIII", macho, 44, 0x1D, 16, sig_off, len(superblob))
open(sys.argv[2], "wb").write(bytes(macho) + superblob)
PYBADCMD
  run check-macho-cert "$c/badcmd"
  expect_code check-macho-bad-cmdsize 1
  expect_err check-macho-bad-cmdsize "malformed Mach-O load command"

  # Load command with cmdsize past EOF (pos + cmdsize > len(data)) must fail closed.
  fresh check-macho-cmdsize-oob
  python3 - "$c/cmdoob" <<'PYCMDOOB'
import struct, sys
buf = bytearray(80)
struct.pack_into("<IIIIIII", buf, 0, 0xFEEDFACF, 0x0100000C, 0, 2, 1, 4096, 0)
struct.pack_into("<II", buf, 32, 0x1, 4096)
open(sys.argv[1], "wb").write(bytes(buf))
PYCMDOOB
  run check-macho-cert "$c/cmdoob"
  expect_code check-macho-cmdsize-oob 1
  expect_err check-macho-cmdsize-oob "malformed Mach-O load command"

  # LC_CODE_SIGNATURE with sig_size < 12 (too small for SuperBlob header) must fail closed.
  fresh check-macho-sig-too-small
  python3 - "$c/sigsmall" <<'PYSMALL'
import struct, sys
buf = bytearray(80)
struct.pack_into("<IIIIIII", buf, 0, 0xFEEDFACF, 0x0100000C, 0, 2, 1, 16, 0)
struct.pack_into("<IIII", buf, 32, 0x1D, 16, 64, 8)
open(sys.argv[1], "wb").write(bytes(buf))
PYSMALL
  run check-macho-cert "$c/sigsmall"
  expect_code check-macho-sig-too-small 1
  expect_err check-macho-sig-too-small "missing or truncated LC_CODE_SIGNATURE"

  # CMS blob whose b + blen exceeds sig_off + sig_size (even though bytes exist in
  # file past sig_size) must fail closed rather than slicing outside LC_CODE_SIGNATURE.
  fresh check-macho-cms-oob
  gen_cert 90 "$c/leaf.pem" "$c/leaf.key"
  openssl crl2pkcs7 -nocrl -certfile "$c/leaf.pem" -outform DER -out "$c/cms.der" 2>/dev/null
  python3 - "$c/cms.der" "$c/cmsoob" <<'PYCMSOOB'
import struct, sys
cms = open(sys.argv[1], "rb").read()
cms_blob = struct.pack(">II", 0xFADE0B01, 8 + len(cms)) + cms
hdr = struct.pack(">IIIII", 0xFADE0CC0, 20 + len(cms_blob), 1, 0x10000, 20)
superblob = hdr + cms_blob
sig_off = 64
macho = bytearray(sig_off)
struct.pack_into("<IIIIIII", macho, 0, 0xFEEDFACF, 0x0100000C, 0, 2, 1, 16, 0)
struct.pack_into("<IIII", macho, 32, 0x1D, 16, sig_off, len(superblob) - 10)
open(sys.argv[2], "wb").write(bytes(macho) + superblob)
PYCMSOOB
  run check-macho-cert "$c/cmsoob"
  expect_code check-macho-cms-oob 1
  expect_err check-macho-cms-oob "binary carries no CMS certificate signature"

  # Equal WARN/FAIL thresholds (60 == 60, matching darwin-cert-expiry-check.yml):
  # valid 90d cert passes; 30d cert hard-fails with ::error::.
  fresh check-macho-equal-thresholds
  mk_macho_with_cert 90 "$c/bin90" "$c"
  NOTARIZE_CERT_WARN_DAYS=60 NOTARIZE_CERT_FAIL_DAYS=60 run check-macho-cert "$c/bin90"
  expect_code check-macho-equal-thresholds 0
  mk_macho_with_cert 30 "$c/bin30" "$c"
  NOTARIZE_CERT_WARN_DAYS=60 NOTARIZE_CERT_FAIL_DAYS=60 run check-macho-cert "$c/bin30"
  expect_code check-macho-equal-thresholds 1
  if grep -qF '::error::notarize-darwin: check-macho-cert: signing certificate' "$c/out"; then pass "check-macho-equal-thresholds: 30d cert emits ::error under 60/60"; else fail check-macho-equal-thresholds "missing ::error: $(cat "$c/out")"; fi

  # Non-zero exit from openssl pkcs7 even when emitting a valid PEM must fail closed.
  fresh check-macho-pkcs7-nonzero
  mk_macho_with_cert 90 "$c/bin" "$c"
  real_openssl=$(command -v openssl)
  cat >"$c/fake-openssl" <<OSLEOF
#!/usr/bin/env bash
if [ "\${1:-}" = "pkcs7" ]; then
  "$real_openssl" "\$@"
  exit 1
fi
exec "$real_openssl" "\$@"
OSLEOF
  chmod +x "$c/fake-openssl"
  NOTARIZE_OPENSSL="$c/fake-openssl" run check-macho-cert "$c/bin"
  expect_code check-macho-pkcs7-nonzero 1
  expect_err check-macho-pkcs7-nonzero "could not parse CMS certificates"

  # LC_CODE_SIGNATURE whose sig_off + sig_size exceeds file length must fail closed.
  fresh check-macho-sig-oob
  python3 - "$c/sigoob" <<'PYOOB'
import struct, sys
buf = bytearray(80)
struct.pack_into("<IIIIIII", buf, 0, 0xFEEDFACF, 0x0100000C, 0, 2, 1, 16, 0)
struct.pack_into("<IIII", buf, 32, 0x1D, 16, 64, 4096)
open(sys.argv[1], "wb").write(bytes(buf))
PYOOB
  run check-macho-cert "$c/sigoob"
  expect_code check-macho-sig-oob 1
  expect_err check-macho-sig-oob "missing or truncated LC_CODE_SIGNATURE"

  # SuperBlob with wrong slot (0x00000 instead of 0x10000) wrapping CMS blob must fail closed.
  fresh check-macho-wrong-slot
  gen_cert 90 "$c/leaf.pem" "$c/leaf.key"
  openssl crl2pkcs7 -nocrl -certfile "$c/leaf.pem" -outform DER -out "$c/cms.der" 2>/dev/null
  python3 - "$c/cms.der" "$c/badslot" <<'PYBADSLOT'
import struct, sys
cms = open(sys.argv[1], "rb").read()
cms_blob = struct.pack(">II", 0xFADE0B01, 8 + len(cms)) + cms
hdr = struct.pack(">IIIII", 0xFADE0CC0, 20 + len(cms_blob), 1, 0x00000, 20)
superblob = hdr + cms_blob
sig_off = 64
macho = bytearray(sig_off)
struct.pack_into("<IIIIIII", macho, 0, 0xFEEDFACF, 0x0100000C, 0, 2, 1, 16, 0)
struct.pack_into("<IIII", macho, 32, 0x1D, 16, sig_off, len(superblob))
open(sys.argv[2], "wb").write(bytes(macho) + superblob)
PYBADSLOT
  run check-macho-cert "$c/badslot"
  expect_code check-macho-wrong-slot 1
  expect_err check-macho-wrong-slot "binary carries no CMS certificate signature"

  # SuperBlob index whose final 8-byte entry straddles sig_off + sig_size
  # (idx_off < sig_off + sig_size < idx_off + 8) must fail closed even when
  # slot 0 carries a valid 90d cert and trailing file bytes exist.
  fresh check-macho-truncated-superblob-index
  gen_cert 90 "$c/leaf.pem" "$c/leaf.key"
  openssl crl2pkcs7 -nocrl -certfile "$c/leaf.pem" -outform DER -out "$c/cms.der" 2>/dev/null
  python3 - "$c/cms.der" "$c/truncidx" <<'PYTIDX'
import struct, sys
cms = open(sys.argv[1], "rb").read()
cms_blob = struct.pack(">II", 0xFADE0B01, 8 + len(cms)) + cms
pad = ((4 - len(cms_blob) % 8) % 8) + 8
sb_len = 20 + len(cms_blob) + pad
count = (sb_len - 12) // 8 + 1
hdr = struct.pack(">IIIII", 0xFADE0CC0, sb_len, count, 0x10000, 20)
sig_off = 64
macho = bytearray(sig_off)
struct.pack_into("<IIIIIII", macho, 0, 0xFEEDFACF, 0x0100000C, 0, 2, 1, 16, 0)
struct.pack_into("<IIII", macho, 32, 0x1D, 16, sig_off, sb_len)
open(sys.argv[2], "wb").write(bytes(macho) + hdr + cms_blob + b"\x00" * (pad + 32))
PYTIDX
  run check-macho-cert "$c/truncidx"
  expect_code check-macho-truncated-superblob-index 1
  expect_err check-macho-truncated-superblob-index "truncated SuperBlob index"

  # Second slot 0x10000 whose 8-byte CMS blob header straddles sig_off + sig_size
  # (b < sig_off + sig_size < b + 8) must fail closed rather than silently
  # keeping slot 0's valid CMS cert.
  fresh check-macho-truncated-cms-header
  gen_cert 90 "$c/leaf.pem" "$c/leaf.key"
  openssl crl2pkcs7 -nocrl -certfile "$c/leaf.pem" -outform DER -out "$c/cms.der" 2>/dev/null
  python3 - "$c/cms.der" "$c/trunccms" <<'PYTCMS'
import struct, sys
cms = open(sys.argv[1], "rb").read()
cms_blob = struct.pack(">II", 0xFADE0B01, 8 + len(cms)) + cms
sb_len = 28 + len(cms_blob)
hdr = struct.pack(">IIIIIII", 0xFADE0CC0, sb_len, 2, 0x10000, 28, 0x10000, sb_len - 4)
sig_off = 64
macho = bytearray(sig_off)
struct.pack_into("<IIIIIII", macho, 0, 0xFEEDFACF, 0x0100000C, 0, 2, 1, 16, 0)
struct.pack_into("<IIII", macho, 32, 0x1D, 16, sig_off, sb_len)
open(sys.argv[2], "wb").write(bytes(macho) + hdr + cms_blob + b"\x00" * 16)
PYTCMS
  run check-macho-cert "$c/trunccms"
  expect_code check-macho-truncated-cms-header 1
  expect_err check-macho-truncated-cms-header "truncated CMS blob header"
fi

# --- darwin-cert-expiry-check.yml (weekly secret-free schedule) ---
cert_wf="$here/../../workflows/darwin-cert-expiry-check.yml"
if [ -f "$cert_wf" ] &&
  grep -qE '^    - cron: ' "$cert_wf" &&
  grep -qFx '  contents: read' "$cert_wf" &&
  grep -qFx '  KEPLOY_INTERNAL: "1"' "$cert_wf" &&
  grep -qFx '          NOTARIZE_CERT_WARN_DAYS: "60"' "$cert_wf" &&
  grep -qFx '          NOTARIZE_CERT_FAIL_DAYS: "60"' "$cert_wf" &&
  grep -qFx "          bash .github/scripts/macos/notarize-darwin.sh check-macho-cert \"\$tmp/keploy\"" "$cert_wf" &&
  ! grep -v '^ *#' "$cert_wf" | grep -qF 'secrets.'; then
  pass "darwin-cert-expiry-check.yml: weekly secret-free workflow verified (fail=warn=60d, KEPLOY_INTERNAL)"
else
  fail darwin-cert-expiry-check.yml "missing schedule/read-only/KEPLOY_INTERNAL/60d fail threshold/check-macho-cert or references secrets"
fi

# --- linux-ci-scripts.yml path wiring ---
ci_scripts_wf="$here/../../workflows/linux-ci-scripts.yml"
ci_push_paths=$(awk '/^  push:/{on=1; next} on && /^  pull_request:/{exit} on' "$ci_scripts_wf")
ci_pr_paths=$(awk '/^  pull_request:/{on=1; next} on && /^permissions:/{exit} on' "$ci_scripts_wf")
if printf '%s\n' "$ci_push_paths" | grep -qFx "      - '.github/workflows/darwin-cert-expiry-check.yml'" &&
  printf '%s\n' "$ci_pr_paths" | grep -qFx "      - '.github/workflows/darwin-cert-expiry-check.yml'"; then
  pass "linux-ci-scripts.yml: darwin-cert-expiry-check.yml wired into push and pull_request paths"
else
  fail linux-ci-scripts.yml "darwin-cert-expiry-check.yml missing from push or pull_request path filters"
fi

# --- release.yml's build-darwin job ---
job=$(awk '/^  build-darwin:/{on=1; print; next} on && /^  [a-z][a-z-]*:/{exit} on' "$release_yml")
steps=$(printf '%s\n' "$job" | grep -E '^      - (name|uses):' | sed -E 's/^      - (name|uses): //')
want_order="Download an earlier attempt's notarization state
Resume an earlier attempt's notarization?
Import Code-Signing Certificates
Check signing certificate expiry (warn < 60d, fail < 7d)
Build darwin/arm64 (native clang)
Code-sign
Verify macOS code signature
Submit to Apple's notary service
Keep the submission for a rerun
Wait for Apple's notary service
Re-check signer identity of the binary from the accepted zip
Package keploy_darwin_arm64.tar.gz
Upload darwin release archive"
got_order=$(printf '%s\n' "$steps" | grep -Fx -f <(printf '%s\n' "$want_order"))
if [ "$got_order" = "$want_order" ]; then pass "release.yml: build-darwin's steps are in order"; else fail release.yml "steps in order: $got_order"; fi
# step NAME: the lines of that step.
step() { printf '%s\n' "$job" | awk -v n="      - name: $1" '$0==n{on=1; print; next} on && /^      - /{exit} on'; }
for s in "Add Private Parsers" "Import Code-Signing Certificates" "Check signing certificate expiry (warn < 60d, fail < 7d)" \
  "Resolve release version" "Build darwin/arm64 (native clang)" "Code-sign" "Verify macOS code signature" \
  "Submit to Apple's notary service" "Keep the submission for a rerun"; do
  if step "$s" | grep -qFx "        if: steps.notary.outputs.resume != 'true'"; then pass "release.yml: '$s' is skipped on resume"; else fail release.yml "'$s' is not skipped on resume"; fi
done
for s in "Wait for Apple's notary service" "Re-check signer identity of the binary from the accepted zip" "Package keploy_darwin_arm64.tar.gz" "Upload darwin release archive" "Resume an earlier attempt's notarization?"; do
  if step "$s" | grep -q 'if:'; then fail release.yml "'$s' has an if:"; else pass "release.yml: '$s' runs on resume"; fi
done
if printf '%s\n' "$job" | grep -qE '^      DARWIN_TEAM_ID: [A-Z0-9]{10}$' &&
  printf '%s\n' "$job" | grep -qE '^      DARWIN_SIGNER_NAME: [^[:space:]]'; then
  pass "release.yml: build-darwin pins DARWIN_TEAM_ID and DARWIN_SIGNER_NAME once"
else
  fail release.yml "build-darwin env missing DARWIN_TEAM_ID/DARWIN_SIGNER_NAME"
fi
# Verify step bodies (run + env) so no step can be silently no-opped or have
# its threshold/identity wiring broken while keeping its display name intact.
# shellcheck disable=SC2016 # workflow YAML expressions
if step "Check signing certificate expiry (warn < 60d, fail < 7d)" | grep -qFx '          NOTARIZE_CERT_WARN_DAYS: "60"' &&
  step "Check signing certificate expiry (warn < 60d, fail < 7d)" | grep -qFx '          NOTARIZE_CERT_FAIL_DAYS: "7"' &&
  step "Check signing certificate expiry (warn < 60d, fail < 7d)" | grep -qFx '          NOTARIZE_IDENTITY: "Developer ID Application: ${{ env.DARWIN_SIGNER_NAME }} (${{ env.DARWIN_TEAM_ID }})"' &&
  step "Check signing certificate expiry (warn < 60d, fail < 7d)" | grep -qFx '        run: bash .github/scripts/macos/notarize-darwin.sh check-cert'; then
  pass "release.yml: check-cert step wires warn=60, fail=7, identity and check-cert command"
else
  fail release.yml "check-cert step missing expected thresholds, identity or run command"
fi
# shellcheck disable=SC2016 # workflow YAML expressions
if step "Code-sign" | grep -qFx '          NOTARIZE_IDENTITY: "Developer ID Application: ${{ env.DARWIN_SIGNER_NAME }} (${{ env.DARWIN_TEAM_ID }})"' &&
  step "Code-sign" | grep -qFx '        run: bash .github/scripts/macos/notarize-darwin.sh sign dist/keploy_darwin_arm64/keploy'; then
  pass "release.yml: Code-sign step wires pinned identity and sign command"
else
  fail release.yml "Code-sign step missing expected identity or run command"
fi
for vs_step in "Verify macOS code signature" "Re-check signer identity of the binary from the accepted zip"; do
  # shellcheck disable=SC2016 # workflow YAML expressions
  if step "$vs_step" | grep -qFx '          NOTARIZE_IDENTITY: "Developer ID Application: ${{ env.DARWIN_SIGNER_NAME }} (${{ env.DARWIN_TEAM_ID }})"' &&
    step "$vs_step" | grep -qFx '          NOTARIZE_EXPECTED_TEAM_ID: ${{ env.DARWIN_TEAM_ID }}' &&
    step "$vs_step" | grep -qFx '        run: bash .github/scripts/macos/notarize-darwin.sh verify-signer dist/keploy_darwin_arm64/keploy'; then
    pass "release.yml: '$vs_step' wires identity, expected team ID, and verify-signer"
  else
    fail release.yml "'$vs_step' missing expected identity, team ID, or verify-signer command"
  fi
done
if step "Download an earlier attempt's notarization state" | grep -qFx '          pattern: darwin-notary-state' &&
  step "Keep the submission for a rerun" | grep -qFx '          name: darwin-notary-state' &&
  step "Keep the submission for a rerun" | grep -qFx '          overwrite: true'; then
  pass "release.yml: the state kept is the state downloaded"
else
  fail release.yml "the state artifact's names or overwrite differ"
fi
# The upload keeps NOTARY_STATE's files at the artifact's top; the download
# puts them back in NOTARY_STATE itself (merge-multiple), not in a folder
# named after the artifact, where resume would find no state.
# shellcheck disable=SC2016 # the step's own text, $ and all
if step "Download an earlier attempt's notarization state" | grep -qFx '          path: ${{ env.NOTARY_STATE }}' &&
  step "Download an earlier attempt's notarization state" | grep -qFx "          merge-multiple: 'true'" &&
  step "Keep the submission for a rerun" | grep -qFx '          path: ${{ env.NOTARY_STATE }}'; then
  pass "release.yml: the state downloaded lands in NOTARY_STATE, where it was kept from"
else
  fail release.yml "the state is not kept from and downloaded into NOTARY_STATE itself (path, merge-multiple)"
fi
# shellcheck disable=SC2016 # the step's own text, $ and all
if step "Resume an earlier attempt's notarization?" | grep -qF 'notarize-darwin.sh resume "$NOTARY_STATE" >> "$GITHUB_OUTPUT"' &&
  step "Resume an earlier attempt's notarization?" | grep -qFx '        id: notary'; then
  pass "release.yml: resume writes steps.notary's output"
else
  fail release.yml "resume does not write steps.notary.outputs"
fi
wait_s=$(step "Wait for Apple's notary service" | sed -n "s/^ *NOTARIZE_WAIT_S: '\([0-9]*\)'$/\1/p")
limit=$(printf '%s\n' "$job" | sed -n 's/^    timeout-minutes: \([0-9]*\)$/\1/p')
if [ -n "$wait_s" ] && [ -n "$limit" ] && [ $((wait_s + 15 * 60)) -le $((limit * 60)) ]; then
  pass "release.yml: the wait (${wait_s}s) ends 15 min or more before the job's ${limit} min"
else
  fail release.yml "the wait '$wait_s' s and the job's '$limit' min leave under 15 min"
fi
if printf '%s\n' "$job" | grep -v '^ *#' | grep -qw gon; then
  fail release.yml "build-darwin still runs gon"
else
  pass "release.yml: build-darwin runs no gon"
fi

if [ "$fails" -ne 0 ]; then
  echo "$fails case(s) failed"
  exit 1
fi
echo "all cases passed"
