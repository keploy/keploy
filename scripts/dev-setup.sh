#!/usr/bin/env bash
# dev-setup.sh — contributor environment preflight.
#
# Runs automatically as the devcontainer post-create command and can
# be run by hand anywhere:  bash scripts/dev-setup.sh [--skip-build]
#
# It checks only what a first build needs — Go toolchain at the
# version go.mod requires, git identity for DCO sign-off, Docker
# (for the containerised test paths), and the kernel/eBPF
# prerequisites native record needs on Linux — and prints one
# PASS/WARN/FAIL line per check with the fix for anything that is
# not a pass. It changes nothing on the host (the build smoke writes
# only to a temp file): no installs, no config writes, no setcap.
#
# Exit status: non-zero only when Go is missing/too old or the build
# smoke fails — the two things that mean nothing here will compile.
# Everything else is advisory. The `keploy doctor` command reports
# the same host prerequisites from inside keploy itself.

set -u

cd "$(dirname "$0")/.." || exit 1

skip_build=0
case "${1:-}" in
	--skip-build) skip_build=1 ;;
	"") ;;
	*)
		echo "usage: bash scripts/dev-setup.sh [--skip-build]" >&2
		exit 2
		;;
esac

failures=0
pass() { printf 'PASS %s\n' "$1"; }
warn() { printf 'WARN %s\n' "$1"; }
fail() {
	printf 'FAIL %s\n' "$1"
	failures=$((failures + 1))
}

# --- Go toolchain ---------------------------------------------------
required_go="$(awk '$1 == "go" { print $2; exit }' go.mod)"
if ! command -v go >/dev/null 2>&1; then
	fail "go toolchain not found (need Go $required_go+ from go.mod; install from https://go.dev/dl/)"
else
	have_go="$(go version | awk '{ print $3 }' | sed 's/^go//')"
	# Oldest supported wins: lexical major.minor compare via sort -V.
	if [ "$(printf '%s\n%s\n' "$required_go" "$have_go" | sort -V | head -n 1)" = "$required_go" ]; then
		pass "go $have_go (go.mod requires $required_go+)"
	else
		fail "go $have_go is older than go.mod requires ($required_go+); upgrade from https://go.dev/dl/"
	fi
fi

# --- Git identity (DCO sign-off needs a real name + email) ----------
git_name="$(git config user.name 2>/dev/null || true)"
git_email="$(git config user.email 2>/dev/null || true)"
if [ -n "$git_name" ] && [ -n "$git_email" ]; then
	pass "git identity set ($git_name <$git_email>) for Signed-off-by commits"
else
	warn "git identity incomplete (user.name='${git_name:-unset}' user.email='${git_email:-unset}'); set both or commits cannot be signed off: git config user.name \"Your Name\" && git config user.email you@example.com"
fi

# --- Docker (containerised apps/deps paths only) --------------------
if ! command -v docker >/dev/null 2>&1; then
	warn "docker CLI not found (only needed for Docker-based record/test paths, not unit tests)"
elif timeout 10 docker info --format '{{.ServerVersion}}' >/dev/null 2>&1; then
	pass "docker daemon reachable"
else
	warn "docker daemon not reachable (only needed for Docker-based record/test paths, not unit tests)"
fi

# --- Kernel / eBPF prerequisites (Linux native capture) -------------
case "$(uname -s)" in
Linux)
	pass "kernel $(uname -r) (Linux host)"
	if [ -e /sys/kernel/btf/vmlinux ]; then
		pass "kernel BTF present (/sys/kernel/btf/vmlinux)"
	else
		warn "no kernel BTF at /sys/kernel/btf/vmlinux (CONFIG_DEBUG_INFO_BTF); eBPF loading may be limited"
	fi
	if [ -e /sys/fs/cgroup/cgroup.controllers ]; then
		pass "cgroup v2"
	else
		warn "cgroup v2 not found (v1 layout); memory limits use the env/cgroup-v1 fallbacks (see KEPLOY_MEMORY_LIMIT_BYTES)"
	fi
	if [ "$(id -u)" = "0" ]; then
		pass "running as root (native capture privileges satisfied)"
	else
		warn "not root: native record needs root or CAP_BPF/CAP_PERFMON (sudo keploy record ...); inside a devcontainer expect eBPF tests to be unavailable without extra caps"
	fi
	;;
*)
	printf 'SKIP kernel checks (only on Linux; this host is %s — use Docker/Linux for native capture paths)\n' "$(uname -s)"
	;;
esac

# --- Build smoke ------------------------------------------------------
if [ "$skip_build" = "1" ]; then
	printf 'SKIP build smoke (--skip-build)\n'
elif command -v go >/dev/null 2>&1; then
	tmp_bin="$(mktemp -u)"
	if go build -tags=viper_bind_struct -o "$tmp_bin" . 2>/dev/null; then
		pass "go build -tags=viper_bind_struct succeeds"
		rm -f "$tmp_bin"
	else
		fail "go build -tags=viper_bind_struct failed (run it directly to see the error)"
	fi
else
	printf 'SKIP build smoke (no go toolchain)\n'
fi

if [ "$failures" -gt 0 ]; then
	printf 'dev-setup: %d required check(s) failed\n' "$failures" >&2
	exit 1
fi
printf 'dev-setup: ok (warnings above are advisory)\n'
