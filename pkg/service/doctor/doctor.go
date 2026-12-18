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
	StatusPass Status = "pass"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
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
func (r Result) Failed() bool {
	for _, c := range r.Checks {
		if c.Required && c.Status == StatusFail {
			return true
		}
	}
	return false
}

// FailedRequired counts the required checks that failed.
func (r Result) FailedRequired() int {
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
		Run: func(ctx context.Context, name string, args ...string) (string, error) {
			out, err := exec.CommandContext(ctx, name, args...).Output()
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
			Detail: "could not determine the kernel release (uname -r failed)"}
	}
	return Check{Name: "kernel", Status: StatusPass, Detail: "kernel " + out}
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

func privilegesCheck(p Probes) Check {
	if p.GOOS != "linux" {
		return Check{Name: "privileges", Status: StatusSkip, Detail: "only checked on Linux"}
	}
	if p.EUID() == 0 {
		return Check{Name: "privileges", Status: StatusPass, Detail: "running as root", Required: true}
	}
	return Check{Name: "privileges", Status: StatusFail, Required: true,
		Detail:      fmt.Sprintf("running as uid %d; native capture needs root or CAP_BPF/CAP_PERFMON", p.EUID()),
		Remediation: "re-run with sudo (sudo keploy record ...), or grant the keploy binary those capabilities"}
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
		return Check{Name: "file-descriptors", Status: StatusWarn, Detail: "could not read ulimit -n"}
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return Check{Name: "file-descriptors", Status: StatusWarn, Detail: "could not parse ulimit -n output"}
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
			Detail: fmt.Sprintf("%s not found (only needed to build from source)", bin)}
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
