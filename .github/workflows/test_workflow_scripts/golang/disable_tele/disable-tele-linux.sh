#!/usr/bin/env bash
# E2E: keploy record --disable-tele resolves no telemetry host, natively, in
# Docker and under Docker Compose.
#
# Usage: disable-tele-linux.sh native|docker|compose   (env: RECORD_BIN;
# docker and compose modes need the build's agent image loaded,
# ghcr.io/keploy/keploy:v3-dev; native mode builds the crash build from
# KEPLOY_SRC, default this checkout)
#
# Each mode drives one of the agent's three launchers: native, the agent's
# argv; docker, the `docker run` keploy starts it with; compose, the agent
# service keploy adds to the app's compose file (the app then joins its
# network namespace).
#
# Until the fix, `keploy record --disable-tele` still looked up
# telemetry.keploy.io (A and AAAA) and posted to it: the agent is a keploy
# process of its own that pings telemetry at its start from its own config,
# and none of its launchers handed it the CLI's --disable-tele.
#
# A watcher (app/, dnswatch) logs every DNS query of this network namespace,
# the ones dockerd forwards for its containers included, without touching
# resolv.conf. Three legs, each one keploy record session of one GET /hello,
# judged on the same window: from keploy's start to its exit (the agent pings
# at its start, before it serves), closed by a marker query the watcher must
# log after every query captured before it. Both --disable-tele legs run before
# the control leg so a late DNS retry from the control leg cannot bleed into a
# --disable-tele leg's window.
#   1. --disable-tele: no query names telemetry.keploy.io.
#   2. --disable-tele --debug: the agent takes the CLI's other root settings
#      from the same launcher words (pkg/platform/agentargs), so it logs DEBUG
#      lines of its own, which leg 1 (no --debug) has none of; and still no
#      query names telemetry.keploy.io.
#   3. Control, no flag: some query does, so the watcher sees the lookups the
#      flag legs are judged on. In Docker the CLI's own telemetry goes to
#      KEPLOY_TELEMETRY_URL (a local port; the agent container, or compose
#      service, is not given it), so only the agent container's lookup,
#      forwarded by dockerd, can count. This leg sends keploy's usual
#      telemetry.
# Natively, two more pairs crash keploy on purpose, once in the CLI (record)
# and once in the agent: a build of this tree with the keploy_e2e_crash tag
# (cli/forced_crash_e2e.go) panics in the command KEPLOY_E2E_CRASH names, after
# that command has read its flags and keploy.yml, and its DSN names a host
# under sentry.io on port 9: the name resolves (Sentry's DNS answers every
# name), but nothing answers on that port, so no report is delivered; at most
# a connection attempt reaches Sentry's address. A crash report carries
# the run's whole log; until the fix the client started before the flags were
# read and sent it under --disable-tele too. Both --disable-tele crash legs run
# before both control crash legs for the same reason.
#   4. --disable-tele (record, then agent): no query names a sentry.io host.
#   5. Control, no flag (record, then agent): some query does.
# Docker's agent image is not a crash build, so its crash legs are not run in
# docker or compose mode.
# Readiness is the app's answer, keploy's test file and the watcher's marker.
# The script stops only the processes it started. Port: 8098 (app).

# keploy runs under sudo, which hands it only the variables its command line
# names (sudo-rs, Ubuntu 26.04's sudo, ignores -E): SUDO_ENV names the
# switches a workflow sets for keploy, each only while it is set.
# shellcheck source=../../sudo_env.sh
source "$(dirname "${BASH_SOURCE[0]}")/../../sudo_env.sh" || exit 1

set -uo pipefail
MODE="${1:-native}"
RECORD_BIN="${RECORD_BIN:-keploy}"
SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP=8098
TELE_HOST="telemetry.keploy.io"
FAIL=0
fail() {
    echo "::error::disable-tele ($MODE): $*"
    FAIL=$((FAIL + 1))
}
case "$MODE" in native | docker | compose) ;; *) echo "usage: $0 native|docker|compose" >&2; exit 2 ;; esac

WORK="$(mktemp -d)"
echo "work dir: $WORK"
(cd "$SRC" && CGO_ENABLED=0 go build -o "$WORK/tele-app" ./app) || { echo "::error::build failed"; exit 1; }
cd "$WORK" || exit 1

COMPOSE_FILE="$WORK/tele-compose/docker-compose.yml"
if [ "$MODE" != native ]; then
    mkdir -p img && cp tele-app img/ &&
        printf 'FROM scratch\nCOPY tele-app /tele-app\nENTRYPOINT ["/tele-app", "serve", ":%s"]\n' "$APP" >img/Dockerfile &&
        docker build -q -t keploy-disable-tele-app:local img >/dev/null || { echo "::error::app image build failed"; exit 1; }
    if [ "$MODE" = docker ]; then
        APP_CMD="docker run -p $APP:$APP --rm --name disable-tele-app keploy-disable-tele-app:local"
    else
        mkdir -p "$(dirname "$COMPOSE_FILE")" &&
            printf 'services:\n  app:\n    image: keploy-disable-tele-app:local\n    container_name: disable-tele-app\n    ports:\n      - "%s:%s"\n' "$APP" "$APP" >"$COMPOSE_FILE"
        APP_CMD="docker compose -f $COMPOSE_FILE up"
    fi
    MODE_FLAGS=(--container-name disable-tele-app)
    CONTROL_ENV=(KEPLOY_TELEMETRY_URL=http://127.0.0.1:9/analytics)
else
    APP_CMD="$WORK/tele-app serve 127.0.0.1:$APP"
    MODE_FLAGS=()
    CONTROL_ENV=()
fi

# pid_running PID: whether PID still runs, by its state in /proc, which shows
# root's processes to this user too (kill -0 fails on a sudo that is alive).
pid_running() {
    local st
    case $1 in "" | *[!0-9]*) return 1 ;; esac
    { read -r st <"/proc/$1/stat"; } 2>/dev/null || return 1
    st=${st##*) }
    [ "${st%% *}" != Z ]
}
test_files() { find keploy/test-set-0/tests -maxdepth 1 -name '*.yaml' -size +0c 2>/dev/null | wc -l; }
own() { sudo chown -R "$(id -u):$(id -g)" . 2>/dev/null || true; }
# app_down: removes what the app's command left in Docker, so the next leg
# can start a container of the same name (docker run's --rm does it for
# docker mode, unless keploy was stopped before the app's exit).
app_down() {
    case "$MODE" in
    docker) docker rm -f disable-tele-app >/dev/null 2>&1 ;;
    compose) docker compose -f "$COMPOSE_FILE" down --remove-orphans >/dev/null 2>&1 ;;
    esac
}
stop_pid() {
    local sudo_pid="$1" child
    child="$(pgrep -P "$sudo_pid" 2>/dev/null | head -n1)"
    [ -n "$child" ] && sudo kill -INT "$child" 2>/dev/null
    wait "$sudo_pid" 2>/dev/null
}

# The watcher, as root (AF_PACKET), for both legs.
sudo "$WORK/tele-app" dnswatch "$WORK/dns.log" 2>"$WORK/dnswatch.err" &
WATCH_SUDO=$!
REC_PID=""
cleanup() {
    local child
    [ -n "$REC_PID" ] && stop_pid "$REC_PID"
    child="$(pgrep -P "$WATCH_SUDO" 2>/dev/null | head -n1)"
    [ -n "$child" ] && sudo kill "$child" 2>/dev/null
    wait "$WATCH_SUDO" 2>/dev/null
    app_down
    true
}
trap cleanup EXIT
until grep -q '^ready$' "$WORK/dnswatch.err" 2>/dev/null; do
    pid_running "$WATCH_SUDO" || { echo "::error::the DNS watcher did not start: $(cat "$WORK/dnswatch.err")"; exit 1; }
    sleep 0.2
done

# mark NAME: sends a marker query and prints the number of the watcher's line
# that logs it; every query captured before it is logged above that line.
mark() {
    local name="$1.disable-tele.invalid" n
    "$WORK/tele-app" mark "$name" || { echo "::error::the marker query failed" >&2; exit 1; }
    until n="$(grep -n -m1 -F " $name " "$WORK/dns.log" 2>/dev/null | cut -d: -f1)" && [ -n "$n" ]; do
        pid_running "$WATCH_SUDO" || { echo "::error::the DNS watcher stopped: $(cat "$WORK/dnswatch.err")" >&2; exit 1; }
        sleep 0.2
    done
    echo "$n"
}
# window FROM TO: the watcher's lines after line FROM up to line TO.
window() { sed -n "$(($1 + 1)),$(($2))p" "$WORK/dns.log"; }
# tele_lookups FROM TO: the distinct queries (id, name, type) in the window
# that name the telemetry host.
tele_lookups() { window "$1" "$2" | awk -v h="$TELE_HOST" '$2 == h' | sort -u | wc -l; }

# record NAME [ENV=VALUE...] -- [FLAG...]: one keploy record session of one
# GET /hello; sets LEG_FROM and LEG_TO, the marker lines around it.
record() {
    local name="$1" env=()
    shift
    while [ "$#" -gt 0 ] && [ "$1" != -- ]; do env+=("$1"); shift; done
    shift
    mkdir -p "$WORK/$name" && cd "$WORK/$name" || exit 1
    LEG_FROM="$(mark "$name-start")" || exit 1
    sudo env -u KEPLOY_PROVEN "${SUDO_ENV[@]}" "${env[@]}" PATH="$PATH" "$RECORD_BIN" record -c "$APP_CMD" "${MODE_FLAGS[@]}" "$@" \
        --generateGithubActions=false >"record.log" 2>&1 </dev/null &
    REC_PID=$!
    # Ready is the app's answer, not its port: in Docker the published port
    # listens (docker-proxy) before the app does, and a GET then is reset.
    # A GET that does not reach the app records nothing.
    until [ "$(curl -s --max-time 5 "http://127.0.0.1:$APP/hello" 2>/dev/null)" = hello ]; do
        pid_running "$REC_PID" || { fail "$name: the app did not answer under keploy record $*"; break; }
        sleep 0.5
    done
    until [ "$(test_files)" -ge 1 ]; do
        pid_running "$REC_PID" || { fail "$name: keploy record wrote no test case"; break; }
        sleep 0.2
    done
    stop_pid "$REC_PID"
    REC_PID=""
    LEG_TO="$(mark "$name-end")" || exit 1
    app_down
    own
    cd "$WORK" || exit 1
    echo "-- $name: DNS queries seen during the session (name type):"
    window "$LEG_FROM" "$LEG_TO" | grep -v -F '.disable-tele.invalid ' | sort -u | awk '{print $2, $3}' | sort | uniq -c | head -20
}

# wait_dns_quiet HOST: wait until no new query for HOST is logged between two
# markers 1 s apart (bounded at 15 s) so a slow resolver's retry from a control
# leg cannot bleed into a subsequent invocation on the same host (e.g. docker
# followed immediately by compose in golang_docker.yml).
wait_dns_quiet() {
    local host="$1" tag="${1//./-}" from to n i
    from="$(mark "quiet-$tag-0")" || return 0
    for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do
        sleep 1
        to="$(mark "quiet-$tag-$i")" || return 0
        n="$(window "$from" "$to" | awk -v h="$host" '$2 == h' | wc -l)"
        [ "$n" = 0 ] && return 0
        from="$to"
    done
}

# agent_debug_lines LEG: the DEBUG lines the agent logged in that leg.
agent_debug_lines() { grep -a -c -E 'Keploy\(agent\):.*DEBUG' "$WORK/$1/record.log"; }

echo "== $MODE: keploy record --disable-tele"
record flag -- --disable-tele
n="$(tele_lookups "$LEG_FROM" "$LEG_TO")"
echo "$TELE_HOST lookups: $n"
[ "$n" = 0 ] || {
    fail "keploy record --disable-tele looked $TELE_HOST up $n times"
    grep -a -m5 -iE 'error|tele' "$WORK/flag/record.log"
}

echo "== $MODE: keploy record --disable-tele --debug"
record debug -- --disable-tele --debug
n="$(tele_lookups "$LEG_FROM" "$LEG_TO")"
d="$(agent_debug_lines debug)"
d0="$(agent_debug_lines flag)"
echo "$TELE_HOST lookups: $n; agent DEBUG lines: $d (leg 1, no --debug: $d0)"
[ "$n" = 0 ] || {
    fail "keploy record --disable-tele --debug looked $TELE_HOST up $n times"
    grep -a -m5 -iE 'error|tele' "$WORK/debug/record.log"
}
[ "$d" -gt 0 ] || fail "keploy record --debug: the agent logged no DEBUG line, so the CLI's --debug did not reach it"
[ "$d0" = 0 ] || fail "keploy record without --debug: the agent logged $d0 DEBUG lines, so the --debug leg proves nothing"

echo "== $MODE: keploy record (control, no flag) ${CONTROL_ENV[*]}"
record control "${CONTROL_ENV[@]}" --
n="$(tele_lookups "$LEG_FROM" "$LEG_TO")"
echo "$TELE_HOST lookups: $n"
[ "$n" -gt 0 ] || fail "the watcher saw no $TELE_HOST lookup from keploy record without --disable-tele, so the --disable-tele leg proves nothing"
wait_dns_quiet "$TELE_HOST"

# sentry_lookups FROM TO: the distinct queries in the window that name a host
# under sentry.io.
sentry_lookups() { window "$1" "$2" | awk '$2 ~ /(^|\.)sentry\.io\.?$/' | sort -u | wc -l; }

# crash_procs: the processes running the crash build (the CLI, its agent), by
# the first word of their command line, which /proc shows for root's too.
crash_procs() {
    local f arg0 n=0
    for f in /proc/[0-9]*/cmdline; do
        { IFS= read -r -d '' arg0 <"$f"; } 2>/dev/null || continue
        [ "$arg0" = "$WORK/keploy-crash" ] && n=$((n + 1))
    done
    echo "$n"
}

# crash NAME WHERE [FLAG...]: one keploy record session of the crash build
# that panics in WHERE (record: the CLI; agent: the agent), run to its exit;
# sets LEG_FROM and LEG_TO, the marker lines around it.
crash() {
    local name="$1" where="$2"
    shift 2
    mkdir -p "$WORK/$name" && cd "$WORK/$name" || exit 1
    LEG_FROM="$(mark "$name-start")" || exit 1
    sudo env -u KEPLOY_PROVEN "${SUDO_ENV[@]}" KEPLOY_E2E_CRASH="$where" PATH="$PATH" "$WORK/keploy-crash" record -c "$APP_CMD" "$@" \
        --generateGithubActions=false >"record.log" 2>&1 </dev/null
    # The window closes once the agent is gone too: a crashed agent reports
    # (and resolves the host) before it exits, and the CLI may return first.
    until [ "$(crash_procs)" = 0 ]; do sleep 0.2; done
    LEG_TO="$(mark "$name-end")" || exit 1
    own
    cd "$WORK" || exit 1
    # The stack of the recovered panic names the crash hook: keploy crashed
    # where asked, and its recovery (the path that reports) ran.
    grep -q 'forced_crash_e2e\.go' "$WORK/$name/record.log" ||
        fail "$name: keploy did not crash in $where (no recovered panic in its log)"
    echo "-- $name: DNS queries seen during the session (name type):"
    window "$LEG_FROM" "$LEG_TO" | grep -v -F '.disable-tele.invalid ' | sort -u | awk '{print $2, $3}' | sort | uniq -c | head -20
}

if [ "$MODE" = native ]; then
    KEPLOY_SRC="${KEPLOY_SRC:-$(cd "$SRC/../../../../.." && pwd)}"
    DSN="http://e2e@keploy-e2e-crash.ingest.sentry.io:9/1"
    (cd "$KEPLOY_SRC" && CGO_ENABLED=0 go build -tags=viper_bind_struct,keploy_e2e_crash -ldflags "-X main.dsn=$DSN" -o "$WORK/keploy-crash" .) ||
        { echo "::error::the crash build failed"; exit 1; }
    for where in record agent; do
        echo "== $MODE: keploy record --disable-tele, crashing in $where"
        crash "crash-$where-flag" "$where" --disable-tele
        n="$(sentry_lookups "$LEG_FROM" "$LEG_TO")"
        echo "sentry.io lookups: $n"
        [ "$n" = 0 ] || fail "keploy record --disable-tele crashing in $where looked a sentry.io host up $n times"
    done
    for where in record agent; do
        echo "== $MODE: keploy record (control, no flag), crashing in $where"
        crash "crash-$where-control" "$where"
        n="$(sentry_lookups "$LEG_FROM" "$LEG_TO")"
        echo "sentry.io lookups: $n"
        [ "$n" -gt 0 ] || fail "the watcher saw no sentry.io lookup from keploy crashing in $where without --disable-tele, so the --disable-tele leg proves nothing"
    done
fi

if [ "$FAIL" -ne 0 ]; then
    echo "disable-tele ($MODE): $FAIL failure(s); logs in $WORK"
    if [ -f "$WORK/dns.log" ]; then
        echo "--- $WORK/dns.log (tail)"
        nl -ba "$WORK/dns.log" | tail -n 120
    fi
    for f in "$WORK"/*/record.log; do echo "--- $f (last lines)"; tail -n 15 "$f"; done
    exit 1
fi
echo "disable-tele ($MODE): passed"
