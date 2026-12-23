package doctor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeProbes builds Probes with a scripted exec table keyed by
// "name arg1 arg2" and a scripted filesystem (only listed paths exist).
// The default CapEff is a typical root mask, so privileges passes
// unless a test says otherwise.
func fakeProbes(goos string, euid int, existing []string, execOut map[string]string) Probes {
	return fakeProbesWithCaps(goos, euid, existing, execOut, "000001ffffffffff")
}

func fakeProbesWithCaps(goos string, euid int, existing []string, execOut map[string]string, capEffHex string) Probes {
	paths := map[string]bool{}
	for _, p := range existing {
		paths[p] = true
	}
	return Probes{
		GOOS:       goos,
		GOARCH:     "amd64",
		EUID:       func() int { return euid },
		PathExists: func(p string) bool { return paths[p] },
		ReadFile: func(path string) ([]byte, error) {
			if capEffHex == "ERR" {
				return nil, errors.New("no status file")
			}
			return []byte("CapEff:\t" + capEffHex + "\n"), nil
		},
		Run: func(_ context.Context, name string, args ...string) (string, error) {
			key := name + " " + strings.Join(args, " ")
			if out, ok := execOut[key]; ok {
				return out, nil
			}
			return "", errors.New("unexpected exec: " + key)
		},
	}
}

func allPassExec() map[string]string {
	return map[string]string{
		"uname -r": "6.8.0-generic",
		"docker info --format {{.ServerVersion}}": "27.1.0",
		"sh -c ulimit -n":                         "65535",
		"git --version":                           "git version 2.40.1",
		"go version":                              "go version go1.27.0 linux/amd64",
	}
}

func byName(r Result) map[string]Check {
	m := map[string]Check{}
	for _, c := range r.Checks {
		m[c.Name] = c
	}
	return m
}

func TestRunLinuxAllPass(t *testing.T) {
	p := fakeProbes("linux", 0,
		[]string{"/sys/kernel/btf/vmlinux", "/sys/fs/cgroup/cgroup.controllers"},
		allPassExec())
	r := Run(context.Background(), p, "v3.0.0+oss")
	assert.False(t, r.Failed(context.Background()))
	assert.Equal(t, Summary{Pass: len(r.Checks)}, r.Summary)
	assert.Equal(t, "linux/amd64", byName(r)["os"].Detail)
	assert.Equal(t, "kernel 6.8.0-generic", byName(r)["kernel"].Detail)
	assert.Equal(t, StatusPass, byName(r)["privileges"].Status)
}

func TestRunLinuxNonRootFailsRequired(t *testing.T) {
	p := fakeProbesWithCaps("linux", 1000,
		[]string{"/sys/kernel/btf/vmlinux", "/sys/fs/cgroup/cgroup.controllers"},
		allPassExec(), "0000000000000000")
	r := Run(context.Background(), p, "v3.0.0+oss")
	priv := byName(r)["privileges"]
	assert.Equal(t, StatusFail, priv.Status)
	assert.True(t, priv.Required)
	assert.Contains(t, priv.Remediation, "sudo")
	assert.True(t, r.Failed(context.Background()))
	assert.Equal(t, 1, r.FailedRequired(context.Background()))
}

func TestRunWindowsSkipsLinuxChecks(t *testing.T) {
	p := fakeProbes("windows", -1, nil, map[string]string{
		"docker info --format {{.ServerVersion}}": "27.1.0",
		"git --version": "git version 2.40.1",
		"go version":    "go version go1.27.0 windows/amd64",
	})
	r := Run(context.Background(), p, "v3.0.0+oss")
	checks := byName(r)
	for _, name := range []string{"kernel", "kernel-btf", "cgroup", "privileges", "file-descriptors"} {
		assert.Equal(t, StatusSkip, checks[name].Status, "%s must skip off Linux", name)
	}
	assert.Equal(t, StatusWarn, checks["capture-platform"].Status)
	assert.False(t, r.Failed(context.Background()), "warn/skip never fail the run")
}

func TestRunDockerUnreachableWarnsOnly(t *testing.T) {
	execOut := allPassExec()
	delete(execOut, "docker info --format {{.ServerVersion}}")
	p := fakeProbes("linux", 0,
		[]string{"/sys/kernel/btf/vmlinux", "/sys/fs/cgroup/cgroup.controllers"}, execOut)
	r := Run(context.Background(), p, "v3.0.0+oss")
	assert.Equal(t, StatusWarn, byName(r)["docker"].Status)
	assert.False(t, r.Failed(context.Background()))
}

func TestRunMissingBTFAndLowUlimitWarn(t *testing.T) {
	execOut := allPassExec()
	execOut["sh -c ulimit -n"] = "256"
	p := fakeProbes("linux", 0, []string{"/sys/fs/cgroup/cgroup.controllers"}, execOut)
	r := Run(context.Background(), p, "v3.0.0+oss")
	checks := byName(r)
	assert.Equal(t, StatusWarn, checks["kernel-btf"].Status)
	assert.Equal(t, StatusWarn, checks["file-descriptors"].Status)
	assert.False(t, r.Failed(context.Background()))
}

// A non-root process holding CAP_BPF+CAP_PERFMON+CAP_NET_ADMIN
// (CapEff bits 39+38+12) passes the privileges check instead of
// failing it.
func TestRunLinuxNonRootWithCapabilitiesPasses(t *testing.T) {
	p := fakeProbesWithCaps("linux", 1000,
		[]string{"/sys/kernel/btf/vmlinux", "/sys/fs/cgroup/cgroup.controllers"},
		allPassExec(), "000000c000001000")
	r := Run(context.Background(), p, "v3.0.0+oss")
	assert.Equal(t, StatusPass, byName(r)["privileges"].Status)
	assert.False(t, r.Failed(context.Background()))
}

// When capabilities cannot be read at all, the check warns instead
// of asserting they are missing.
func TestRunLinuxCapabilitiesUnreadableWarns(t *testing.T) {
	p := fakeProbesWithCaps("linux", 1000,
		[]string{"/sys/kernel/btf/vmlinux", "/sys/fs/cgroup/cgroup.controllers"},
		allPassExec(), "ERR")
	r := Run(context.Background(), p, "v3.0.0+oss")
	priv := byName(r)["privileges"]
	assert.Equal(t, StatusWarn, priv.Status)
	assert.NotEmpty(t, priv.Remediation)
	assert.False(t, r.Failed(context.Background()))
}

// Root is not enough when capabilities were dropped: UID 0 with an
// empty effective set fails the required privileges check.
func TestRunLinuxRootWithoutCapabilitiesFails(t *testing.T) {
	p := fakeProbesWithCaps("linux", 0,
		[]string{"/sys/kernel/btf/vmlinux", "/sys/fs/cgroup/cgroup.controllers"},
		allPassExec(), "0000000000000000")
	r := Run(context.Background(), p, "v3.0.0+oss")
	priv := byName(r)["privileges"]
	assert.Equal(t, StatusFail, priv.Status)
	assert.True(t, priv.Required)
	assert.True(t, r.Failed(context.Background()))
}

// CAP_BPF+CAP_PERFMON without CAP_NET_ADMIN cannot load the
// cgroup-sock-addr/sock_ops programs: the split branch must fail.
func TestRunLinuxSplitCapsWithoutNetAdminFails(t *testing.T) {
	p := fakeProbesWithCaps("linux", 1000,
		[]string{"/sys/kernel/btf/vmlinux", "/sys/fs/cgroup/cgroup.controllers"},
		allPassExec(), "000000c000000000")
	r := Run(context.Background(), p, "v3.0.0+oss")
	assert.Equal(t, StatusFail, byName(r)["privileges"].Status)
}

// Unreadable capabilities warn even for root: inspection failure
// never asserts presence or absence.
func TestRunLinuxRootCapabilitiesUnreadableWarns(t *testing.T) {
	p := fakeProbesWithCaps("linux", 0,
		[]string{"/sys/kernel/btf/vmlinux", "/sys/fs/cgroup/cgroup.controllers"},
		allPassExec(), "ERR")
	r := Run(context.Background(), p, "v3.0.0+oss")
	priv := byName(r)["privileges"]
	assert.Equal(t, StatusWarn, priv.Status)
	assert.NotEmpty(t, priv.Remediation)
	assert.False(t, r.Failed(context.Background()))
}

// A kernel below 5.10 is reported as a (non-required) kernel fail —
// the same floor record enforces — and 5.10 itself passes.
func TestRunLinuxOldKernelReportedNotRequired(t *testing.T) {
	execOut := allPassExec()
	execOut["uname -r"] = "5.4.0-generic"
	p := fakeProbes("linux", 0,
		[]string{"/sys/kernel/btf/vmlinux", "/sys/fs/cgroup/cgroup.controllers"}, execOut)
	r := Run(context.Background(), p, "v3.0.0+oss")
	kern := byName(r)["kernel"]
	assert.Equal(t, StatusFail, kern.Status)
	assert.False(t, kern.Required)
	assert.NotEmpty(t, kern.Remediation)
	assert.False(t, r.Failed(context.Background()), "kernel alone never gates the exit status")

	execOut["uname -r"] = "5.10.0-91-generic"
	r = Run(context.Background(), p, "v3.0.0+oss")
	assert.Equal(t, StatusPass, byName(r)["kernel"].Status)
}

func TestRenderText(t *testing.T) {
	p := fakeProbesWithCaps("linux", 1000, nil, allPassExec(), "0000000000000000")
	text := RenderText(Run(context.Background(), p, "v3.0.0+oss"))
	require.Contains(t, text, "PASS os: linux/amd64")
	require.Contains(t, text, "FAIL privileges:")
	require.Contains(t, text, "summary:")
}
