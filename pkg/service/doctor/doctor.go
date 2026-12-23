// Package doctor provides keploy's read-only environment preflight:
// `keploy doctor` probes that this host can run `keploy record`
// (platform, kernel/eBPF prerequisites, privileges, Docker daemon,
// file-descriptor limit) and reports each check with a remediation
// for anything that is not a pass. Probes never mutate the host: no
// installs, no config writes, no daemon changes. Every external
// interaction (exec, filesystem, euid) is injectable so the checks
// are unit-testable without a privileged or Linux host.
package doctor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Status is one check's outcome.
type Status string

const (
	// StatusPass means the check ran and found what it needed.
	StatusPass Status = "pass"
	// StatusWarn means the check ran and found a limitation worth
	// knowing about; it never fails the run by itself.
	StatusWarn Status = "warn"
	// StatusFail means a required check found a blocking problem.
	StatusFail Status = "fail"
	// StatusSkip means the check does not apply on this host.
	StatusSkip Status = "skip"
)

// Check is one probe's verdict. Required checks gate the exit status:
// a required fail makes Result.Failed true. Everything else is
// advisory (warn/skip never fail the run).
type Check struct {
	Name        string `json:"name"`
	Status      Status `json:"status"`
	Detail      string `json:"detail"`
	Remediation string `json:"remediation,omitempty"`
	Required    bool   `json:"required"`
}

// Summary counts checks by status.
type Summary struct {
	Pass int `json:"pass"`
	Warn int `json:"warn"`
	Fail int `json:"fail"`
	Skip int `json:"skip"`
}

// Result is the whole preflight outcome, rendered as text or JSON.
type Result struct {
	Checks  []Check `json:"checks"`
	Summary Summary `json:"summary"`
}

// Failed reports whether any required check failed.
func (r Result) Failed(_ context.Context) bool {
	for _, c := range r.Checks {
		if c.Required && c.Status == StatusFail {
			return true
		}
	}
	return false
}

// FailedRequired counts the required checks that failed.
func (r Result) FailedRequired(_ context.Context) int {
	n := 0
	for _, c := range r.Checks {
		if c.Required && c.Status == StatusFail {
			n++
		}
	}
	return n
}

// Probes abstracts every host interaction Run needs.
type Probes struct {
	GOOS       string
	GOARCH     string
	EUID       func() int
	PathExists func(string) bool
	ReadFile   func(string) ([]byte, error)
	Run        func(ctx context.Context, name string, args ...string) (string, error)
}

// DefaultProbes returns Probes backed by the real OS.
func DefaultProbes() Probes {
	return Probes{
		GOOS:   runtime.GOOS,
		GOARCH: runtime.GOARCH,
		EUID:   os.Geteuid,
		PathExists: func(path string) bool {
			_, err := os.Stat(path)
			return err == nil
		},
		ReadFile: os.ReadFile,
		Run: func(ctx context.Context, name string, args ...string) (string, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			if name == "go" {
				// Doctor installs nothing: GOTOOLCHAIN=local keeps
				// `go version` from downloading (and caching) a
				// newer toolchain just to answer the probe. The
				// override is child-only; the parent environment
				// is untouched.
				cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
			}
			out, err := cmd.Output()
			return strings.TrimSpace(string(out)), err
		},
	}
}

const probeTimeout = 5 * time.Second

func (p Probes) run(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	return p.Run(ctx, name, args...)
}

func linuxOnly(p Probes, name, detail string) Check {
	if p.GOOS != "linux" {
		return Check{Name: name, Status: StatusSkip, Detail: detail}
	}
	return Check{Name: name, Status: StatusPass, Detail: detail}
}

// Run executes every probe and returns the combined result. It reads
// no environment variables itself: callers inject what varies, which
// keeps the checks deterministic under test.
func Run(ctx context.Context, p Probes, version string) Result {
	checks := []Check{
		{Name: "os", Status: StatusPass, Detail: fmt.Sprintf("%s/%s", p.GOOS, p.GOARCH)},
		capturePlatformCheck(p),
		kernelCheck(ctx, p),
		btfCheck(p),
		cgroupCheck(p),
		privilegesCheck(p),
		dockerCheck(ctx, p),
		fdLimitCheck(ctx, p),
		versionCheck(version),
		toolCheck(ctx, p, "git", "git", "--version"),
		toolCheck(ctx, p, "go", "go", "version"),
	}

	result := Result{Checks: checks}
	for _, c := range checks {
		switch c.Status {
		case StatusPass:
			result.Summary.Pass++
		case StatusWarn:
			result.Summary.Warn++
		case StatusFail:
			result.Summary.Fail++
		case StatusSkip:
			result.Summary.Skip++
		}
	}
	return result
}

func capturePlatformCheck(p Probes) Check {
	if p.GOOS == "linux" {
		return Check{Name: "capture-platform", Status: StatusPass,
			Detail: "this build captures natively on Linux"}
	}
	return Check{Name: "capture-platform", Status: StatusWarn,
		Detail:      fmt.Sprintf("this build captures natively on Linux only; host is %s", p.GOOS),
		Remediation: "run your app in Docker and attach Keploy to its containers (keploy record -c \"docker compose up\"), or use the build for your platform"}
}

func kernelCheck(ctx context.Context, p Probes) Check {
	if p.GOOS != "linux" {
		return Check{Name: "kernel", Status: StatusSkip, Detail: "only checked on Linux"}
	}
	out, err := p.run(ctx, "uname", "-r")
	if err != nil || out == "" {
		return Check{Name: "kernel", Status: StatusWarn, Required: false,
			Detail:      "could not determine the kernel release (uname -r failed)",
			Remediation: "diagnosis continues without the kernel release; run `uname -r` manually if the kernel version matters"}
	}
	// The kernel floor is the same one record enforces at startup
	// (isCompatible): below 5.10 there is no usable eBPF, so report
	// it here — doctor is the command a user on such a kernel runs.
	// Advisory (not required-fail): privileges alone gates the exit
	// status, as documented on Doctor.
	major, minor, ok := parseKernelRelease(out)
	if !ok {
		return Check{Name: "kernel", Status: StatusWarn,
			Detail:      "could not parse the kernel release " + out,
			Remediation: "check `uname -r` output manually; eBPF capture needs kernel 5.10 or newer"}
	}
	if major < 5 || (major == 5 && minor < 10) {
		return Check{Name: "kernel", Status: StatusFail,
			Detail:      fmt.Sprintf("kernel %s is below the 5.10 minimum for eBPF capture", out),
			Remediation: "upgrade to a 5.10+ kernel, or run the app in Docker on a supported host; `keploy record` refuses to start on this kernel"}
	}
	return Check{Name: "kernel", Status: StatusPass, Detail: "kernel " + out}
}

// parseKernelRelease extracts major.minor from a uname -r string
// such as "6.8.0-generic" or "5.15.0-91-generic".
func parseKernelRelease(release string) (major, minor int, ok bool) {
	fields := strings.FieldsFunc(release, func(r rune) bool {
		return !(r >= '0' && r <= '9') && r != '.'
	})
	if len(fields) == 0 {
		return 0, 0, false
	}
	parts := strings.SplitN(fields[0], ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	return major, minor, err1 == nil && err2 == nil
}

func btfCheck(p Probes) Check {
	if p.GOOS != "linux" {
		return Check{Name: "kernel-btf", Status: StatusSkip, Detail: "only checked on Linux"}
	}
	if p.PathExists("/sys/kernel/btf/vmlinux") {
		return Check{Name: "kernel-btf", Status: StatusPass, Detail: "BTF available (/sys/kernel/btf/vmlinux)"}
	}
	return Check{Name: "kernel-btf", Status: StatusWarn,
		Detail:      "no kernel BTF found at /sys/kernel/btf/vmlinux",
		Remediation: "kernels without CONFIG_DEBUG_INFO_BTF can limit eBPF loading; prefer a kernel with BTF where native capture matters"}
}

func cgroupCheck(p Probes) Check {
	if p.GOOS != "linux" {
		return Check{Name: "cgroup", Status: StatusSkip, Detail: "only checked on Linux"}
	}
	if p.PathExists("/sys/fs/cgroup/cgroup.controllers") {
		return Check{Name: "cgroup", Status: StatusPass, Detail: "cgroup v2"}
	}
	return Check{Name: "cgroup", Status: StatusWarn,
		Detail:      "cgroup v2 not found (v1 layout)",
		Remediation: "memory limits fall back to KEPLOY_MEMORY_LIMIT_BYTES / cgroup v1 reads; cgroup v2 gives the most accurate accounting"}
}

const (
	capNetAdmin = 12
	capSysAdmin = 21
	capPerfmon  = 38
	capBpf      = 39
)

// capEff reads the process effective capability set from
// /proc/self/status. ok is false when it cannot be read or parsed —
// callers must not conclude capabilities are missing from that.
func (p Probes) capEff() (uint64, bool) {
	if p.ReadFile == nil {
		return 0, false
	}
	data, err := p.ReadFile("/proc/self/status")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "CapEff:"); ok {
			v, err := strconv.ParseUint(strings.TrimSpace(rest), 16, 64)
			return v, err == nil
		}
	}
	return 0, false
}

func privilegesCheck(p Probes) Check {
	if p.GOOS != "linux" {
		return Check{Name: "privileges", Status: StatusSkip, Detail: "only checked on Linux"}
	}
	// Effective capabilities are the source of truth, for root too:
	// a UID-0 process can run with an empty effective (and bounding)
	// set, and cannot load eBPF programs then. CAP_NET_ADMIN is in
	// the split branch because the cgroup-sock-addr/sock_ops programs
	// need CAP_NET_ADMIN or CAP_SYS_ADMIN on 5.10+ kernels.
	if eff, ok := p.capEff(); ok {
		has := func(cap int) bool { return eff&(1<<cap) != 0 }
		who := fmt.Sprintf("uid %d", p.EUID())
		if p.EUID() == 0 {
			who = "root (uid 0)"
		}
		if has(capSysAdmin) || (has(capBpf) && has(capPerfmon) && has(capNetAdmin)) {
			return Check{Name: "privileges", Status: StatusPass, Required: true,
				Detail: fmt.Sprintf("running as %s with the required capabilities held (CapEff %016x)", who, eff)}
		}
		return Check{Name: "privileges", Status: StatusFail, Required: true,
			Detail:      fmt.Sprintf("running as %s without CAP_SYS_ADMIN, or CAP_BPF+CAP_PERFMON+CAP_NET_ADMIN (CapEff %016x); native capture needs those capabilities", who, eff),
			Remediation: "re-run with sudo (sudo keploy record ...), or grant the keploy binary those capabilities (setcap cap_bpf,cap_perfmon,cap_net_admin+ep)"}
	}
	// Capabilities unreadable: warn, never assert — for root too.
	return Check{Name: "privileges", Status: StatusWarn,
		Detail:      "could not verify effective capabilities from /proc/self/status; native capture needs CAP_SYS_ADMIN, or CAP_BPF+CAP_PERFMON+CAP_NET_ADMIN",
		Remediation: "if record then fails with permission denied, re-run with sudo or grant those capabilities (setcap cap_bpf,cap_perfmon,cap_net_admin+ep on the binary)"}
}

func dockerCheck(ctx context.Context, p Probes) Check {
	out, err := p.run(ctx, "docker", "info", "--format", "{{.ServerVersion}}")
	if err != nil {
		return Check{Name: "docker", Status: StatusWarn,
			Detail:      "Docker daemon not reachable",
			Remediation: "only needed to record or replay containerised apps/dependencies; start the daemon or ignore for native runs"}
	}
	return Check{Name: "docker", Status: StatusPass, Detail: "daemon reachable (server " + out + ")"}
}

func fdLimitCheck(ctx context.Context, p Probes) Check {
	if p.GOOS == "windows" {
		return Check{Name: "file-descriptors", Status: StatusSkip, Detail: "only checked on POSIX systems"}
	}
	out, err := p.run(ctx, "sh", "-c", "ulimit -n")
	if err != nil {
		return Check{Name: "file-descriptors", Status: StatusWarn, Detail: "could not read ulimit -n",
			Remediation: "check your shell's limit with `ulimit -n` (recordings with many connections need it raised)"}
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return Check{Name: "file-descriptors", Status: StatusWarn, Detail: "could not parse ulimit -n output",
			Remediation: "check your shell's limit with `ulimit -n` (recordings with many connections need it raised)"}
	}
	if n < 4096 {
		return Check{Name: "file-descriptors", Status: StatusWarn,
			Detail:      fmt.Sprintf("ulimit -n is %d (low for recording many connections)", n),
			Remediation: "raise it (ulimit -n 65535) before recording"}
	}
	return Check{Name: "file-descriptors", Status: StatusPass, Detail: fmt.Sprintf("ulimit -n %d", n)}
}

func versionCheck(version string) Check {
	if strings.TrimSpace(version) == "" {
		version = "unknown (built without version info)"
	}
	return Check{Name: "version", Status: StatusPass, Detail: version}
}

func toolCheck(ctx context.Context, p Probes, name, bin string, args ...string) Check {
	out, err := p.run(ctx, bin, args...)
	if err != nil {
		return Check{Name: name, Status: StatusWarn,
			Detail:      fmt.Sprintf("%s not found (only needed to build from source)", bin),
			Remediation: fmt.Sprintf("install %s only if you build Keploy from source; released binaries do not need it", bin)}
	}
	return Check{Name: name, Status: StatusPass, Detail: out}
}

// RenderText renders the result as stable, greppable lines:
// "STATUS name: detail" plus an indented remediation line.
func RenderText(r Result) string {
	var b strings.Builder
	for _, c := range r.Checks {
		fmt.Fprintf(&b, "%s %s: %s\n", strings.ToUpper(string(c.Status)), c.Name, c.Detail)
		if c.Remediation != "" {
			fmt.Fprintf(&b, "  -> %s\n", c.Remediation)
		}
	}
	fmt.Fprintf(&b, "summary: %d pass, %d warn, %d fail, %d skip\n",
		r.Summary.Pass, r.Summary.Warn, r.Summary.Fail, r.Summary.Skip)
	return b.String()
}
