# shellcheck shell=bash
# free_port: a TCP port free on this host, for a lane to publish an app on,
# outside every range a network namespace hands out ports from by itself, and
# reserved with a per-runner flock for the calling shell's lifetime so two
# parallel jobs on the same runner cannot draw the same port before binding it.
#
# Sourced via:
#
#   source "${GITHUB_WORKSPACE:-.}/.github/workflows/test_workflow_scripts/free-port.sh"
#   PORT=$(free_port)
#
# WHY THIS EXISTS
#
# A port the kernel picks (a bind to port 0, as the compose lanes took theirs)
# comes from the ephemeral range, 32768-60999, and, as a TCP bind(0) prefers
# odd ports there, it is an odd one. Docker's embedded DNS server listens in
# every container on a user-defined network (every compose stack's) on
# 127.0.0.11, on a TCP port and a UDP port the kernel picks in that
# container's own network namespace. The TCP one is picked the same way, so
# it is an odd port of the same range too; the UDP one has no such parity,
# and only the TCP one matters to an app that listens on TCP. An app in that
# namespace that listens on 0.0.0.0 at the port of that TCP listener cannot
# bind it: "OSError: [Errno 98] Address already in use" (job 124142018005,
# the app of a `keploy test` on a compose stack, which then ended the run).
# The lane had found the port free, but on the host: the namespace the app
# collides in is the container's, new with each container, its DNS port
# picked as the container starts, so no check made beforehand can see it. A
# lane that publishes the app on the port it listens on (PORT:PORT) meets
# this about once in 14,000 container starts.
#
# So free_port picks a port below the ephemeral range: the range of a new
# network namespace is the kernel's default, 32768-60999, whatever the
# host's, and the port is below the host's own range too, so that no outgoing
# connection on the host takes it before the app's container publishes it. It
# picks none of keploy's own ports either: under docker compose the app runs
# in the network namespace of keploy's agent, which listens on 16789 (its
# proxy), 26789 (its DNS server), 36789 (its incoming proxy) and its API's
# port, drawn above the ephemeral range (61000-65535; utils.GetAvailablePort
# says why). The window, 28000-32767, is clear of all of them, and of 27017
# (MongoDB's).
#
# It tries the window's ports in a random order, acquires a non-blocking
# flock on "$FREE_PORT_LOCK_DIR/port-<port>.lock" (default
# /tmp/keploy-free-port-locks-<uid>, mode 0700) before probing bindability on
# both 0.0.0.0 and [::], and hands the already-locked file descriptor to a
# tiny detached holder process that closes all inherited FDs except its
# lock/pidfd, watches the calling step shell's PID ($$ via pidfd_open on
# Linux), and exits the moment that shell exits or is killed, releasing the
# flock automatically. Lock files are never unlinked so flock identity stays
# atomic across concurrent processes. Call `free_port_release [PORT...]` to
# release ports owned by the current shell early.
#
# Ports given as arguments are skipped: a lane that publishes two ports passes
# the first when it picks the second (free_port "$PORT"), as neither is bound
# until its container starts (and each pick is also locked immediately).
#
# FREE_PORT_LO and FREE_PORT_HI set another window, FREE_PORT_LOCK_DIR sets
# another lock directory, FREE_PORT_OWNER_PID overrides the watched owner PID
# (default $$), and FREE_PORT_RANGE_FILE another file to read the host's
# ephemeral range from, in place of /proc/sys/net/ipv4/ip_local_port_range
# (free-port.tests.sh uses them). The window's top is still cut to below both
# ephemeral ranges.
free_port() {
  python3 - "${FREE_PORT_LO:-28000}" "${FREE_PORT_HI:-32767}" \
    "${FREE_PORT_RANGE_FILE:-/proc/sys/net/ipv4/ip_local_port_range}" \
    "${FREE_PORT_LOCK_DIR:-/tmp/keploy-free-port-locks-$(id -u)}" \
    "${FREE_PORT_OWNER_PID:-$$}" "$@" <<'PY'
import errno, fcntl, os, random, select, signal, socket, sys, time

lo, hi = int(sys.argv[1]), int(sys.argv[2])
range_file, lock_dir, owner_pid = sys.argv[3], sys.argv[4], int(sys.argv[5])
taken = {int(p) for p in sys.argv[6:]}

with open(range_file) as f:
    host_lo = int(f.read().split()[0])
# 32768: the start of the ephemeral range of every new network namespace.
top = min(hi, host_lo - 1, 32767)
if lo > top:
    print("free_port: the window %d-%d has no port below the ephemeral ranges "
          "(a new network namespace's starts at 32768, this host's at %d)" % (lo, hi, host_lo),
          file=sys.stderr)
    sys.exit(1)

os.makedirs(lock_dir, mode=0o700, exist_ok=True)
try:
    os.chmod(lock_dir, 0o700)
except OSError:
    pass


def bindable(family, addr, port):
    try:
        s = socket.socket(family, socket.SOCK_STREAM)
    except OSError:
        # No IPv6 on this host: Docker publishes on IPv4 alone.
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


def try_lock_port(port):
    lock_path = os.path.join(lock_dir, "port-%d.lock" % port)
    try:
        fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o600)
    except OSError:
        return None
    try:
        os.fchmod(fd, 0o600)
    except OSError:
        pass
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError:
        os.close(fd)
        return None
    try:
        os.ftruncate(fd, 0)
    except OSError:
        pass
    return fd


def close_extra_fds(keep):
    try:
        open_fds = [int(name) for name in os.listdir("/proc/self/fd")]
    except OSError:
        open_fds = list(range(3, 1024))
    for fd in open_fds:
        if fd > 2 and fd not in keep:
            try:
                os.close(fd)
            except OSError:
                pass


def spawn_lock_holder(lock_fd):
    # Open pidfd before forking so we watch the exact owner process without
    # polling when the kernel supports pidfd_open (Linux 5.3+).
    pidfd = None
    if hasattr(os, "pidfd_open"):
        try:
            pidfd = os.pidfd_open(owner_pid, 0)
            os.set_inheritable(pidfd, True)
        except OSError:
            pidfd = None
    os.set_inheritable(lock_fd, True)
    r_pipe, w_pipe = os.pipe()
    os.set_inheritable(w_pipe, True)

    pid1 = os.fork()
    if pid1 == 0:
        os.close(r_pipe)
        try:
            os.setsid()
        except OSError:
            pass
        pid2 = os.fork()
        if pid2 == 0:
            # Grandchild: inherits lock_fd (continuous flock, zero unlock gap).
            # Detach stdio and close all inherited FDs > 2 except lock_fd,
            # w_pipe, and pidfd BEFORE signalling ready so $(free_port) returns
            # immediately and caller FIFOs/pipes are never held open.
            keep = {lock_fd, w_pipe}
            if pidfd is not None:
                keep.add(pidfd)
            devnull = os.open(os.devnull, os.O_RDWR)
            for stdio_fd in (0, 1, 2):
                if stdio_fd not in keep:
                    os.dup2(devnull, stdio_fd)
            if devnull > 2 and devnull not in keep:
                os.close(devnull)
            close_extra_fds(keep)
            # Record holder and owner PIDs inside the locked file so
            # free_port_release can release locks owned by this shell early.
            try:
                os.ftruncate(lock_fd, 0)
                os.lseek(lock_fd, 0, os.SEEK_SET)
                os.write(lock_fd, ("%d %d\n" % (os.getpid(), owner_pid)).encode())
            except OSError:
                pass
            try:
                os.write(w_pipe, b"ok\n")
            finally:
                os.close(w_pipe)

            def _stop(_signum, _frame):
                os._exit(0)

            signal.signal(signal.SIGTERM, _stop)
            signal.signal(signal.SIGINT, _stop)

            if pidfd is not None:
                try:
                    select.select([pidfd], [], [])
                except OSError:
                    pass
                os._exit(0)
            while True:
                try:
                    os.kill(owner_pid, 0)
                except OSError as e:
                    if e.errno == errno.ESRCH:
                        os._exit(0)
                time.sleep(0.1)
        os._exit(0)

    os.close(w_pipe)
    if pidfd is not None:
        os.close(pidfd)
    os.waitpid(pid1, 0)
    ack = b""
    while True:
        chunk = os.read(r_pipe, 16)
        if not chunk:
            break
        ack += chunk
    os.close(r_pipe)
    os.close(lock_fd)
    if ack != b"ok\n":
        raise RuntimeError("lock holder failed to start")


ports = [p for p in range(lo, top + 1) if p not in taken]
random.shuffle(ports)
for port in ports:
    lock_fd = try_lock_port(port)
    if lock_fd is None:
        continue
    if bindable(socket.AF_INET, "0.0.0.0", port) and bindable(socket.AF_INET6, "::", port):
        spawn_lock_holder(lock_fd)
        print(port)
        sys.exit(0)
    os.close(lock_fd)
print("free_port: every port of %d-%d is in use on this host, or was given to skip" % (lo, top), file=sys.stderr)
sys.exit(1)
PY
}

# free_port_release [PORT...]: release per-runner locks held by the current
# shell (all of them if no PORT is given, or only the named ports). Never
# disturbs locks owned by another shell/job and never signals PIDs from
# unlocked stale lock files.
free_port_release() {
  python3 - "${FREE_PORT_LOCK_DIR:-/tmp/keploy-free-port-locks-$(id -u)}" \
    "${FREE_PORT_OWNER_PID:-$$}" "$@" <<'PY'
import errno, fcntl, os, signal, sys, time

lock_dir, owner_pid = sys.argv[1], int(sys.argv[2])
ports = [int(p) for p in sys.argv[3:]]

if not os.path.isdir(lock_dir):
    sys.exit(0)

if ports:
    paths = [os.path.join(lock_dir, "port-%d.lock" % p) for p in ports]
else:
    paths = [
        os.path.join(lock_dir, fn)
        for fn in os.listdir(lock_dir)
        if fn.startswith("port-") and fn.endswith(".lock")
    ]

signalled = []
for path in paths:
    if not os.path.exists(path):
        continue
    try:
        fd = os.open(path, os.O_RDWR)
    except OSError:
        continue
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            # Unlocked: no live holder owns this file. Clear stale PID bytes
            # and never signal a potentially recycled PID.
            try:
                os.ftruncate(fd, 0)
            except OSError:
                pass
            continue
        except OSError as e:
            if e.errno not in (errno.EAGAIN, errno.EWOULDBLOCK):
                continue
        os.lseek(fd, 0, os.SEEK_SET)
        data = os.read(fd, 64).decode("utf-8", errors="ignore").strip().split()
        if len(data) != 2:
            continue
        try:
            holder_pid, file_owner = int(data[0]), int(data[1])
        except ValueError:
            continue
        if file_owner != owner_pid:
            continue
        try:
            os.kill(holder_pid, signal.SIGTERM)
            signalled.append(path)
        except OSError as e:
            if e.errno != errno.ESRCH:
                pass
    finally:
        os.close(fd)

deadline = time.monotonic() + 2.0
for path in signalled:
    while time.monotonic() < deadline:
        try:
            fd = os.open(path, os.O_RDWR)
        except OSError:
            break
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            try:
                os.ftruncate(fd, 0)
            except OSError:
                pass
            os.close(fd)
            break
        except OSError:
            os.close(fd)
            time.sleep(0.01)
PY
}
