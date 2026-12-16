#!/usr/bin/env bash
# Tests for free-port.sh. The docker-dns and ephemeral-pressure cases need
# Docker. Run by linux-ci-scripts.yml, or locally (it leaves nothing behind):
#
#   bash .github/workflows/test_workflow_scripts/free-port.tests.sh
#
# window: every pick is a port of 28000-32767, at most this host's cut (the
#   port below its own ephemeral range), that the host lets bind.
# order: the window's ports are tried in a random order, so that lanes side
#   by side on one host rarely pick the same one: over a two-port window,
#   picks land on both ports.
# busy: a port another process listens on is never picked, whether it holds
#   it on 0.0.0.0, on one address alone (127.0.0.2) or on [::] alone (each
#   of which blocks Docker's publish, on 0.0.0.0 and [::]); with every
#   port of the window held, free_port fails and says so.
# skip: a port given as an argument is never picked.
# ephemeral: a window that reaches into the ephemeral range is cut below it,
#   and one that lies wholly in it has no port, which free_port says.
# host-range: on a host whose own ephemeral range is not the default
#   (FREE_PORT_RANGE_FILE stands for it), the window is cut below both that
#   range and a new network namespace's, which starts at 32768 whatever the
#   host's: '40000 60999' gives picks of at most 32767, '30000 60999' of at
#   most 29999. At the cut itself, over the cut's port and the next one, the
#   cut's port is picked every time: a cut one too high (32768, or the host
#   range's first port) picks the next one about half the time, and one too
#   low finds no port at all.
# docker-dns: the collision free_port exists for, on the real thing. A
#   container on a user-defined network has Docker's DNS server listening on
#   127.0.0.11 at a TCP port the kernel picked in the container's own network
#   namespace. That port lies in the ephemeral range, and a bind of 0.0.0.0
#   on it fails with EADDRINUSE there (the control: an app given that port
#   cannot start, as in job 124142018005); a port free_port picked binds.
# lock: per-runner flock reserves a picked port for the calling shell's
#   lifetime so 2 parallel jobs on the same runner never draw the same port
#   (20 parallel rounds on a 2-port window -> 0 collisions); a second job
#   cannot steal a held port even before any socket is bound; SIGKILLing the
#   owning job releases the flock automatically via pidfd_open; and same-job
#   calls without skip args return distinct ports until free_port_release.
# ephemeral-pressure: reproduces the bind(0) -> close -> rebind EADDRINUSE
#   TOCTOU under ephemeral port churn (ip_local_port_range="32768 32775")
#   inside a container netns and proves free_port binds 20/20 cleanly below
#   the ephemeral range.
# ci-scripts: static guard ensuring CI scripts under test_workflow_scripts/
#   source free-port.sh (no local free_port() shadow or inline bind(..., 0)
#   TOCTOU, no bare ephemeral server restarts, and Windows Find-FreePort
#   bounds strictly <= 32767).
# A pin at a cut (ephemeral's and host-range's) runs in full only when
# free_port could take both the cut's port and the next one on this host, by
# its own check (pickable); when it cannot, it says what it skips or leaves
# unchecked, never skipping silently.
set -uo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=free-port.sh
source "$DIR/free-port.sh"
FAILS=0
TMP=$(mktemp -d)
export FREE_PORT_LOCK_DIR="$TMP/locks"
NET=""
cleanup() {
  free_port_release >/dev/null 2>&1 || true
  [ -z "$NET" ] || docker network rm "$NET" >/dev/null 2>&1
  rm -rf "$TMP"
}
trap cleanup EXIT
fail() {
  echo "FAIL: $*"
  FAILS=$((FAILS + 1))
}

# bindable PORT [ADDR]: whether this host lets a listener bind ADDR:PORT
# now (0.0.0.0:PORT when no ADDR is given).
bindable() {
  python3 -c 'import socket, sys
s = socket.socket()
try:
    s.bind((sys.argv[2], int(sys.argv[1])))
except OSError:
    sys.exit(1)' "$1" "${2:-0.0.0.0}"
}

# pickable PORT: whether free_port would take PORT now, by the check it
# makes: a listener binds 0.0.0.0:PORT, and [::]:PORT alone (IPV6_V6ONLY),
# where a host with no IPv6 counts as free. The guards use it, so that a
# port held on [::] alone, which bindable lets through, does not turn a pin
# into a false FAIL or a silent pass.
pickable() {
  python3 -c 'import socket, sys
def bindable(family, addr, port):
    try:
        s = socket.socket(family, socket.SOCK_STREAM)
    except OSError:
        return family == socket.AF_INET6
    try:
        if family == socket.AF_INET6:
            s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
        s.bind((addr, port))
        return True
    except OSError:
        return False
    finally:
        s.close()
port = int(sys.argv[1])
sys.exit(0 if bindable(socket.AF_INET, "0.0.0.0", port) and bindable(socket.AF_INET6, "::", port) else 1)' "$1"
}

# cut_guard CASE CUT: whether CASE's pin at the cut CUT (20 picks over CUT
# and CUT+1, each of which must be CUT) can run on this host now. It needs
# free_port able to take both ports. With CUT in use the right cut finds no
# port, so the pin would fail: it skips (returns 1). With only CUT+1 in use a
# cut one too high picks CUT every time too, while one too low still finds
# no port: the pin runs, and says that the direction one too high goes
# unchecked. Either way it says so, never skipping silently.
cut_guard() {
  local case=$1 cut=$2 next=$(($2 + 1))
  if ! pickable "$cut"; then
    local busy="$cut is"
    pickable "$next" || busy="both are"
    echo "$case: skipped the pin at the cut $cut, which needs both $cut and $next free (on 0.0.0.0 and [::]): $busy in use on this host"
    return 1
  fi
  pickable "$next" ||
    echo "$case: the pin at the cut $cut runs, but a cut one too high goes unchecked: $next, which such a cut would also pick, is in use on this host"
  return 0
}

# hold ADDR PORT...: a process listens on each PORT at ADDR (an IPv4
# address, or :: for [::] alone, IPV6_V6ONLY) until release; hold returns
# once it does.
hold() {
  local addr=$1
  shift
  coproc HOLDER {
    python3 -c 'import socket, sys
addr, held = sys.argv[1], []
for p in sys.argv[2:]:
    if ":" in addr:
        s = socket.socket(socket.AF_INET6)
        s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
    else:
        s = socket.socket()
    s.bind((addr, int(p)))
    s.listen()
    held.append(s)
print("held", flush=True)
sys.stdin.read()' "$addr" "$@"
  }
  local line=""
  read -r line <&"${HOLDER[0]}"
  [ "$line" = held ] || { echo "hold: could not listen on $addr at $*"; exit 2; }
}
release() {
  local pid=$HOLDER_PID fd=${HOLDER[1]}
  eval "exec $fd>&-"
  wait "$pid" 2>/dev/null
}

# The cut on this host: the top of the window, the last port below both
# this host's ephemeral range and a new network namespace's (32768-).
host_lo=$(awk '{print $1}' /proc/sys/net/ipv4/ip_local_port_range)
top=$((host_lo - 1))
[ "$top" -le 32767 ] || top=32767

echo "== window =="
for _ in $(seq 1 100); do
  p=$(free_port) || { fail "window: free_port failed"; break; }
  if [ "$p" -lt 28000 ] || [ "$p" -gt "$top" ]; then
    fail "window: picked $p, outside 28000-$top"
  elif ! bindable "$p"; then
    fail "window: picked $p, which the host does not let bind"
  fi
done
free_port_release

# Two adjacent ports of the window that are free now, both at most the cut.
lo=$(free_port) || { echo "no free port to test with"; exit 2; }
free_port_release "$lo"
[ "$lo" -lt "$top" ] || lo=$((lo - 1))
hi=$((lo + 1))
if ! pickable "$lo" || ! pickable "$hi"; then
  echo "ports $lo-$hi are not both free (on 0.0.0.0 and [::])"
  exit 2
fi

echo "== order =="
seen=""
for _ in $(seq 1 40); do
  p=$(FREE_PORT_LO=$lo FREE_PORT_HI=$hi free_port) || { fail "order: free_port failed in $lo-$hi"; break; }
  seen="$seen $p"
  free_port_release "$p"
done
n=$(tr ' ' '\n' <<<"$seen" | grep -c . )
distinct=$(tr ' ' '\n' <<<"$seen" | grep . | sort -u | wc -l)
# Both ports free, tried in a random order: 40 picks all on one port happen
# with a chance of 2 in 2^40.
[ "$n" -eq 40 ] && [ "$distinct" -eq 2 ] ||
  fail "order: 40 picks in $lo-$hi gave $distinct distinct port(s), want both:$seen"

echo "== busy =="
hold 0.0.0.0 "$lo"
for _ in $(seq 1 20); do
  p=$(FREE_PORT_LO=$lo FREE_PORT_HI=$hi free_port)
  [ "$p" = "$hi" ] || fail "busy: picked '$p' in $lo-$hi with $lo held, want $hi"
  free_port_release "$p"
done
release
# A port held on one address alone, as another publish on one host address
# holds its port, still binds on any other: only free_port's check on
# 0.0.0.0, which a holder on any address blocks, turns it down, as Docker's
# publish on 0.0.0.0 would fail on it.
hold 127.0.0.2 "$lo"
bindable "$lo" 127.0.0.1 || { echo "busy: $lo, held on 127.0.0.2 alone, does not bind on 127.0.0.1"; exit 2; }
for _ in $(seq 1 20); do
  p=$(FREE_PORT_LO=$lo FREE_PORT_HI=$hi free_port)
  [ "$p" = "$hi" ] || fail "busy: picked '$p' in $lo-$hi with $lo held on 127.0.0.2 alone, want $hi"
  free_port_release "$p"
done
release
# A port held on [::] alone still binds on 0.0.0.0: only free_port's [::]
# check can turn it down. A host with no IPv6 cannot hold one, nor can
# Docker publish on it there.
if python3 -c 'import socket; socket.socket(socket.AF_INET6).bind(("::", 0))' 2>/dev/null; then
  hold :: "$lo"
  bindable "$lo" || { echo "busy: $lo, held on [::] alone, does not bind on 0.0.0.0"; exit 2; }
  for _ in $(seq 1 20); do
    p=$(FREE_PORT_LO=$lo FREE_PORT_HI=$hi free_port)
    [ "$p" = "$hi" ] || fail "busy: picked '$p' in $lo-$hi with $lo held on [::] alone, want $hi"
    free_port_release "$p"
  done
  release
else
  echo "busy: this host has no IPv6; the [::] case does not apply"
fi
hold 0.0.0.0 "$lo" "$hi"
if p=$(FREE_PORT_LO=$lo FREE_PORT_HI=$hi free_port 2>"$TMP/err"); then
  fail "busy: picked $p with every port of $lo-$hi held"
fi
grep -q "in use on this host" "$TMP/err" || fail "busy: did not say why it found no port: $(cat "$TMP/err")"
release

echo "== skip =="
for _ in $(seq 1 20); do
  p=$(FREE_PORT_LO=$lo FREE_PORT_HI=$hi free_port "$lo")
  [ "$p" = "$hi" ] || fail "skip: picked '$p' in $lo-$hi skipping $lo, want $hi"
  free_port_release "$p"
done

echo "== lock =="
# 1. Two parallel jobs picking simultaneously from a 2-port window ($lo..$hi)
# without binding any socket must NEVER pick the same port across 20 rounds.
for round in $(seq 1 20); do
  rm -f "$TMP/p1" "$TMP/p2" "$TMP/go"
  bash -c '
    source "$1/free-port.sh"
    while [ ! -f "$2/go" ]; do sleep 0.005; done
    p=$(FREE_PORT_LO=$3 FREE_PORT_HI=$4 free_port) || exit 1
    printf "%s\n" "$p" > "$2/p1.tmp"
    mv "$2/p1.tmp" "$2/p1"
    exec sleep 30
  ' _ "$DIR" "$TMP" "$lo" "$hi" &
  pid1=$!
  bash -c '
    source "$1/free-port.sh"
    while [ ! -f "$2/go" ]; do sleep 0.005; done
    p=$(FREE_PORT_LO=$3 FREE_PORT_HI=$4 free_port) || exit 1
    printf "%s\n" "$p" > "$2/p2.tmp"
    mv "$2/p2.tmp" "$2/p2"
    exec sleep 30
  ' _ "$DIR" "$TMP" "$lo" "$hi" &
  pid2=$!
  : > "$TMP/go"
  for _ in $(seq 1 200); do
    [ -f "$TMP/p1" ] && [ -f "$TMP/p2" ] && break
    sleep 0.02
  done
  p1=$(cat "$TMP/p1" 2>/dev/null || true)
  p2=$(cat "$TMP/p2" 2>/dev/null || true)
  if [ -z "$p1" ] || [ -z "$p2" ]; then
    fail "lock: parallel round $round did not produce both ports (p1='$p1', p2='$p2')"
  elif [ "$p1" = "$p2" ]; then
    fail "lock: parallel round $round collided on port $p1"
  elif { [ "$p1" != "$lo" ] && [ "$p1" != "$hi" ]; } || { [ "$p2" != "$lo" ] && [ "$p2" != "$hi" ]; }; then
    fail "lock: parallel round $round picked out-of-window ports ($p1, $p2) for $lo-$hi"
  fi
  if [ $((round % 2)) -eq 0 ]; then
    kill -9 "$pid1" "$pid2" 2>/dev/null || true
  else
    kill "$pid1" "$pid2" 2>/dev/null || true
  fi
  wait "$pid1" "$pid2" 2>/dev/null || true
  # Wait briefly for pidfd-based holder exit on both ports before next round.
  for want in "$lo" "$hi"; do
    for _ in $(seq 1 100); do
      p_chk=$(FREE_PORT_LO=$want FREE_PORT_HI=$want free_port 2>/dev/null || true)
      if [ "$p_chk" = "$want" ]; then
        free_port_release "$want"
        break
      fi
      sleep 0.02
    done
  done
done

# 2. 1-port contention + cross-job release refusal + SIGKILL crash release:
# job A reserves $lo (no socket); job B cannot steal $lo or release job A's
# lock; kill -9 A releases $lo automatically.
rm -f "$TMP/hold_a"
bash -c '
  source "$1/free-port.sh"
  p=$(FREE_PORT_LO=$3 FREE_PORT_HI=$3 free_port) || exit 1
  printf "%s\n" "$p" > "$2/hold_a.tmp"
  mv "$2/hold_a.tmp" "$2/hold_a"
  exec sleep 30
' _ "$DIR" "$TMP" "$lo" &
pid_a=$!
for _ in $(seq 1 200); do
  [ -f "$TMP/hold_a" ] && break
  sleep 0.02
done
[ "$(cat "$TMP/hold_a" 2>/dev/null || true)" = "$lo" ] || fail "lock: job A failed to reserve $lo"
if p_b=$(bash -c 'source "$1/free-port.sh"; FREE_PORT_LO=$2 FREE_PORT_HI=$2 free_port' _ "$DIR" "$lo" 2>/dev/null); then
  fail "lock: job B stole locked port $p_b while job A was still alive"
fi
# Job B must NOT be able to release job A's lock.
bash -c 'source "$1/free-port.sh"; free_port_release "$2"' _ "$DIR" "$lo"
if p_b2=$(bash -c 'source "$1/free-port.sh"; FREE_PORT_LO=$2 FREE_PORT_HI=$2 free_port' _ "$DIR" "$lo" 2>/dev/null); then
  fail "lock: cross-job free_port_release let job B steal $p_b2 from live job A"
fi
kill -9 "$pid_a" 2>/dev/null || true
wait "$pid_a" 2>/dev/null || true
reclaimed=""
for _ in $(seq 1 100); do
  reclaimed=$(bash -c 'source "$1/free-port.sh"; FREE_PORT_LO=$2 FREE_PORT_HI=$2 free_port' _ "$DIR" "$lo" 2>/dev/null || true)
  [ "$reclaimed" = "$lo" ] && break
  sleep 0.02
done
[ "$reclaimed" = "$lo" ] || fail "lock: port $lo was not released after SIGKILL of owning job A"
# Wait for the short-lived reclaim bash -c holder to release $lo before Test 3.
for _ in $(seq 1 100); do
  p_wait=$(FREE_PORT_LO=$lo FREE_PORT_HI=$lo free_port 2>/dev/null || true)
  if [ "$p_wait" = "$lo" ]; then
    free_port_release "$lo"
    break
  fi
  sleep 0.02
done

# 3. Same-job distinctness without skip args + post-contention free_port_release
# (proves a contending job's failed probe never O_TRUNCates the owner's PID).
p_s1=$(FREE_PORT_LO=$lo FREE_PORT_HI=$hi free_port) || fail "lock: same-job pick 1 failed"
p_s2=$(FREE_PORT_LO=$lo FREE_PORT_HI=$hi free_port) || fail "lock: same-job pick 2 failed"
[ "$p_s1" != "$p_s2" ] || fail "lock: same-job picks collided on $p_s1"
if p_s3=$(FREE_PORT_LO=$lo FREE_PORT_HI=$hi free_port 2>/dev/null); then
  fail "lock: same-job 3rd pick unexpectedly succeeded with $p_s3 on 2-port window"
fi
# Contending probe from another shell on $p_s1 must fail AND leave $p_s1's lock
# metadata intact so our own free_port_release still releases $p_s1 cleanly.
if p_cont=$(bash -c 'source "$1/free-port.sh"; FREE_PORT_LO=$2 FREE_PORT_HI=$2 free_port' _ "$DIR" "$p_s1" 2>/dev/null); then
  fail "lock: contending job stole $p_cont during same-job hold"
fi
free_port_release "$p_s1"
p_s4=$(FREE_PORT_LO=$lo FREE_PORT_HI=$hi free_port) || fail "lock: pick after post-contention free_port_release $p_s1 failed"
[ "$p_s4" = "$p_s1" ] || fail "lock: pick after releasing $p_s1 gave $p_s4, want $p_s1"
free_port_release "$p_s2" "$p_s4"

# 4. Unlocked stale lock file must NEVER trigger os.kill (PID-reuse safety).
mkdir -p "$TMP/stale-locks"
sleep 30 &
innocent_pid=$!
printf '%s %s\n' "$innocent_pid" "$$" > "$TMP/stale-locks/port-28000.lock"
FREE_PORT_LOCK_DIR="$TMP/stale-locks" free_port_release 28000
if ! kill -0 "$innocent_pid" 2>/dev/null; then
  fail "lock: free_port_release killed innocent PID $innocent_pid from an unlocked stale lock file"
fi
kill "$innocent_pid" 2>/dev/null || true
wait "$innocent_pid" 2>/dev/null || true

# 5. Lock dir must be owner-only (0700), never world-writable (0777).
dir_mode=$(stat -c '%a' "$FREE_PORT_LOCK_DIR" 2>/dev/null || true)
[ "$dir_mode" = "700" ] || fail "lock: lock dir mode is '$dir_mode', want 700 (owner-only per-user dir)"

echo "== ephemeral =="
if cut_guard ephemeral "$top"; then
  for _ in $(seq 1 20); do
    p=$(FREE_PORT_LO=$top FREE_PORT_HI=40000 free_port)
    [ "$p" = "$top" ] || fail "ephemeral: picked '$p' in $top-40000, want $top, the window's only port below the ephemeral ranges"
    free_port_release "$p"
  done
fi
if p=$(FREE_PORT_LO=32768 FREE_PORT_HI=40000 free_port 2>"$TMP/err"); then
  fail "ephemeral: picked $p from a window wholly in the ephemeral range"
fi
grep -q "has no port below the ephemeral ranges" "$TMP/err" ||
  fail "ephemeral: did not say the window 32768-40000 has no port below the ephemeral ranges: $(cat "$TMP/err")"

echo "== host-range =="
# FREE_PORT_RANGE_FILE RANGE LO HI MAX: 20 picks from LO-HI, on a host whose
# ephemeral range is RANGE, are each a port of LO-MAX.
host_range() {
  local range=$1 wlo=$2 whi=$3 max=$4 p
  echo "$range" >"$TMP/range"
  for _ in $(seq 1 20); do
    p=$(FREE_PORT_RANGE_FILE="$TMP/range" FREE_PORT_LO=$wlo FREE_PORT_HI=$whi free_port) ||
      { fail "host-range: free_port failed in $wlo-$whi on a host whose range is $range"; return; }
    if [ "$p" -lt "$wlo" ] || [ "$p" -gt "$max" ]; then
      fail "host-range: picked $p in $wlo-$whi on a host whose range is $range, want $wlo-$max"
    fi
    free_port_release "$p"
  done
}
# A host range above 32768 leaves the namespace's start, 32768, as the cut.
host_range "40000 60999" 28000 39999 32767
# A host range below 32768 is the cut.
host_range "30000 60999" 28000 32767 29999
# host_range_cut RANGE CUT: at the cut itself, 20 picks from CUT-(CUT+1) are
# each CUT, on a host whose ephemeral range is RANGE. It runs in full only
# when CUT and CUT+1 are both pickable (cut_guard): with CUT in use the right
# cut has no port and the pin would fail, so it skips; with CUT+1 in use a cut
# one too high would pass, so it says that direction goes unchecked.
host_range_cut() {
  if cut_guard "host-range (range '$1')" "$2"; then
    host_range "$1" "$2" $(($2 + 1)) "$2"
  fi
}
host_range_cut "40000 60999" 32767
host_range_cut "30000 60999" 29999

echo "== docker-dns =="
IMAGE=python:3.11-alpine
source "$DIR/docker-build-retry.sh"
docker_pull_retry "$IMAGE" >/dev/null || { echo "could not pull $IMAGE"; exit 2; }
docker network create "free-port-test-$$" >/dev/null || { echo "could not create a network"; exit 2; }
NET="free-port-test-$$"
p=$(free_port) || fail "docker-dns: free_port failed"
out=$(docker run --rm --network "$NET" "$IMAGE" python -c 'import errno, socket, sys
dns = [int(l.split()[1].split(":")[1], 16) for l in open("/proc/net/tcp").read().splitlines()[1:]
       if l.split()[1].startswith("0B00007F:") and l.split()[3] == "0A"]
print("dns", *dns)
def bind(port):
    s = socket.socket()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    try:
        s.bind(("0.0.0.0", port))
        return "ok"
    except OSError as e:
        return errno.errorcode.get(e.errno, str(e.errno))
for port in dns:
    print("bind-dns", port, bind(port))
print("bind-picked", sys.argv[1], bind(int(sys.argv[1])))' "$p" 2>&1)
echo "$out"
dns=$(awk '$1 == "dns" {print $2}' <<<"$out")
if [ -z "$dns" ]; then
  fail "docker-dns: no TCP listener on 127.0.0.11 in a container on a user-defined network: $out"
else
  if [ "$dns" -lt 32768 ] || [ "$dns" -gt 60999 ]; then
    fail "docker-dns: Docker's DNS server listens on $dns, outside the ephemeral range: free_port's window may not be clear of it"
  fi
  grep -qx "bind-dns $dns EADDRINUSE" <<<"$out" ||
    fail "docker-dns: a bind of 0.0.0.0:$dns, Docker's DNS port, did not fail with EADDRINUSE: the collision is not reproduced"
fi
grep -qx "bind-picked $p ok" <<<"$out" || fail "docker-dns: the port free_port picked, $p, does not bind in the container"

echo "== ephemeral-pressure =="
# Reproduces the exact native bind(0) -> close -> rebind TOCTOU under ephemeral
# port pressure (OSError: [Errno 98] Address already in use), then proves
# free-port.sh picks below ip_local_port_range and binds 20/20 with zero
# collisions inside the same pressured network namespace.
out=$(docker run --rm --sysctl net.ipv4.ip_local_port_range="32768 32775" \
  -v "$DIR/free-port.sh:/free-port.sh:ro" "$IMAGE" sh -c '
  set -eu
  # shellcheck disable=SC1091
  . /free-port.sh
  python3 - <<'\''PY'\''
import errno, socket, subprocess, sys, threading, time

stop = threading.Event()
# Hold a small pool of ephemeral sockets and rapidly recycle others so the
# narrow 32768-32775 ephemeral range is under continuous churn, mirroring
# agent/proxy/app ephemeral socket activity between port pick and app bind.
def churner():
    held = []
    try:
        while not stop.is_set():
            s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            try:
                s.bind(("", 0))
                s.listen(1)
                held.append(s)
            except OSError:
                s.close()
            if len(held) > 6:
                old = held.pop(0)
                old.close()
            time.sleep(0.002)
    finally:
        for s in held:
            s.close()

t = threading.Thread(target=churner, daemon=True)
t.start()
time.sleep(0.05)

# Control: bind("", 0) + close + brief gap + rebind hits EADDRINUSE on srv.bind.
ctrl_eaddrinuse = 0
for _ in range(40):
    probe = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        probe.bind(("", 0))
        port = probe.getsockname()[1]
    except OSError:
        continue
    finally:
        probe.close()
    time.sleep(0.025)
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        srv.bind(("0.0.0.0", port))
    except OSError as e:
        if e.errno == errno.EADDRINUSE:
            ctrl_eaddrinuse += 1
    finally:
        srv.close()

# Fix: free_port() from free-port.sh picks strictly below 32768 and binds
# 20/20 times under the exact same ephemeral port pressure.
fix_ok = 0
fix_bad_range = 0
fix_fail = 0
for _ in range(20):
    r = subprocess.run(
        ["sh", "-c", ". /free-port.sh && free_port"],
        capture_output=True,
        text=True,
    )
    if r.returncode != 0:
        fix_fail += 1
        continue
    port = int(r.stdout.strip())
    if not (28000 <= port <= 32767):
        fix_bad_range += 1
    time.sleep(0.025)
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        srv.bind(("0.0.0.0", port))
        fix_ok += 1
    except OSError:
        fix_fail += 1
    finally:
        srv.close()

stop.set()
t.join(timeout=2)
print(f"control-eaddrinuse {ctrl_eaddrinuse}")
print(f"fix-ok {fix_ok} fix-bad-range {fix_bad_range} fix-fail {fix_fail}")
PY
' 2>&1)
echo "$out"
ctrl_hits=$(awk '$1 == "control-eaddrinuse" {print $2}' <<<"$out")
if [ -z "$ctrl_hits" ] || [ "$ctrl_hits" -lt 1 ]; then
  fail "ephemeral-pressure: control bind(0)->close->rebind did not hit EADDRINUSE under pressure: $out"
fi
grep -qx "fix-ok 20 fix-bad-range 0 fix-fail 0" <<<"$out" ||
  fail "ephemeral-pressure: free_port failed under ephemeral port pressure: $out"

echo "== ci-scripts =="
# Every Linux CI script under test_workflow_scripts/ must use free-port.sh
# instead of shadowing free_port() or doing inline bind(..., 0) -> close.
python3 - "$DIR" <<'PY' || fail "ci-scripts: ephemeral port TOCTOU pattern found in CI scripts"
import os, re, sys

root = sys.argv[1]
errors = []

local_free_port_re = re.compile(
    r'^\s*(?:function\s+free_port(?:\s*\(\s*\))?\s*\{|free_port\s*\(\s*\))',
    re.M,
)
inline_ephemeral_re = re.compile(
    r'\$\([^\n]*bind\(\s*\(\s*["\x27][^"\x27]*["\x27]\s*,\s*0\s*\)\s*\)[^\n]*getsockname\(\)\[1\]'
)
source_free_port_re = re.compile(
    r'^\s*(?:source|\.)\s+[^\n#]*free-port\.sh\b',
    re.M,
)

for dirpath, _, filenames in os.walk(root):
    for fn in sorted(filenames):
        if not fn.endswith(".sh"):
            continue
        if fn in ("free-port.sh", "free-port.tests.sh"):
            continue
        path = os.path.join(dirpath, fn)
        rel = os.path.relpath(path, root)
        text = open(path, encoding="utf-8", errors="replace").read()
        if local_free_port_re.search(text):
            errors.append(f"{rel}: defines local free_port() instead of sourcing free-port.sh")
        if inline_ephemeral_re.search(text):
            errors.append(f"{rel}: allocates port via inline bind(..., 0) + close instead of free-port.sh")

for must_source in ("record-first-call-linux.sh", os.path.join("mock", "real-deps-record-test-linux.sh")):
    path = os.path.join(root, must_source)
    text = open(path, encoding="utf-8").read()
    if not source_free_port_re.search(text):
        errors.append(f"{must_source}: does not source free-port.sh")

# real-deps-record-test-linux.sh must pass explicit non-zero ports to every
# start real/dep call (never silently falling back to ephemeral port 0).
real_deps_path = os.path.join(root, "mock", "real-deps-record-test-linux.sh")
real_deps_text = open(real_deps_path, encoding="utf-8").read()
if re.search(r'^\s*start\s+(?:real|dep)\s*(?:;|$)', real_deps_text, re.M):
    errors.append("mock/real-deps-record-test-linux.sh: bare `start real`/`start dep` omits explicit free_port")
if re.search(r'\$\{2:-0\}', real_deps_text):
    errors.append("mock/real-deps-record-test-linux.sh: start() still defaults port to ephemeral 0")

# Windows CI scripts must also stay below both Windows' dynamic range
# (49152-65535) and Linux container netns's ephemeral range (32768-60999).
# Parse Find-FreePort fail-closed so literal or variable-bound regressions
# (e.g. $lo = 49152, $hi = 60000, -Maximum 60000, -le 65535) cannot slip by.
def eval_ps_int(expr, env):
    expr = expr.strip()
    if expr.startswith("(") and expr.endswith(")"):
        expr = expr[1:-1].strip()
    m = re.fullmatch(r'([0-9]+)', expr)
    if m:
        return int(m.group(1))
    m = re.fullmatch(r'\$([A-Za-z_][A-Za-z0-9_]*)', expr)
    if m and m.group(1) in env:
        return env[m.group(1)]
    m = re.fullmatch(r'\$([A-Za-z_][A-Za-z0-9_]*)\s*([+-])\s*([0-9]+)', expr)
    if m and m.group(1) in env:
        v = env[m.group(1)]
        d = int(m.group(3))
        return v + d if m.group(2) == "+" else v - d
    return None

ps_found = 0
for dirpath, _, filenames in os.walk(root):
    for fn in sorted(filenames):
        if not fn.endswith(".ps1"):
            continue
        path = os.path.join(dirpath, fn)
        rel = os.path.relpath(path, root)
        text = open(path, encoding="utf-8", errors="replace").read()
        fn_m = re.search(r'function\s+Find-FreePort\s*\{', text)
        if not fn_m:
            continue
        ps_found += 1
        # Extract balanced braces for Find-FreePort body.
        depth = 0
        start_idx = fn_m.end() - 1
        end_idx = None
        for i in range(start_idx, len(text)):
            if text[i] == "{":
                depth += 1
            elif text[i] == "}":
                depth -= 1
                if depth == 0:
                    end_idx = i + 1
                    break
        if end_idx is None:
            errors.append(f"{rel}: could not parse Find-FreePort function body")
            continue
        body = text[start_idx:end_idx]
        ps_vars = {
            m.group(1): int(m.group(2))
            for m in re.finditer(r'^\s*\$([A-Za-z_][A-Za-z0-9_]*)\s*=\s*([0-9]+)\b', body, re.M)
        }
        rand_m = re.search(
            r'Get-Random\s+-Minimum\s+(\([^)]+\)|[^\s)]+)\s+-Maximum\s+(\([^)]+\)|[^\s;]+)',
            body,
        )
        if not rand_m:
            errors.append(f"{rel}: Find-FreePort missing parseable Get-Random -Minimum/-Maximum")
            continue
        lo_val = eval_ps_int(rand_m.group(1), ps_vars)
        hi_excl = eval_ps_int(rand_m.group(2), ps_vars)
        if lo_val is None or hi_excl is None:
            errors.append(
                f"{rel}: Find-FreePort Get-Random bounds not statically resolvable "
                f"({rand_m.group(1)!r}, {rand_m.group(2)!r})"
            )
            continue
        hi_incl = hi_excl - 1
        if lo_val < 1024 or lo_val >= 32768:
            errors.append(f"{rel}: Find-FreePort lower bound {lo_val} outside safe 1024-32767 window")
        if hi_incl <= lo_val or hi_incl >= 32768:
            errors.append(f"{rel}: Find-FreePort upper bound {hi_incl} (>= 32768, inside container/Windows ephemeral range)")
        for cap_m in re.finditer(r'-(?:le|lt)\s+([0-9]+)', body):
            cap = int(cap_m.group(1))
            if cap >= 32768:
                errors.append(f"{rel}: Find-FreePort loop bound {cap} reaches into ephemeral range (>= 32768)")

if ps_found == 0:
    errors.append("expected at least one Windows Find-FreePort script under test_workflow_scripts/")

if errors:
    for e in errors:
        print("FAIL:", e, file=sys.stderr)
    sys.exit(1)
print("ci-scripts: all scripts clean of ephemeral bind(0) TOCTOU")
PY

if [ "$FAILS" -ne 0 ]; then
  echo "::error::$FAILS free-port.sh test(s) failed"
  exit 1
fi
echo "free-port.sh tests passed"
