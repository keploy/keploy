//go:build linux

package routes

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const tentativeNetnsChildEnv = "KEPLOY_ROUTES_TENTATIVE_NETNS_CHILD"

// TestAgentServerBootsBesideTentativeIPv6InNetns reproduces a real Linux
// network namespace where an UP carrier-less veth carries both a bindable IPv4
// address (10.250.0.2) and a tentative IPv6 address (2001:db8:5670::2, which
// fails bind(2) with EADDRNOTAVAIL), alongside a DOWN interface carrying
// 10.96.0.1 (like kube-ipvs0). StartAgentServer(isDocker=true) must skip the
// DOWN interface, log a WARN and skip the tentative IPv6 address, and serve on
// both 127.0.0.1 and 10.250.0.2.
func TestAgentServerBootsBesideTentativeIPv6InNetns(t *testing.T) {
	if os.Getenv(tentativeNetnsChildEnv) == "1" {
		t.Setenv("KEPLOY_HOST_NETWORK", "")
		t.Setenv("KEPLOY_POD_IP", "")

		port := reservePortForRoutesTest(t, net.IPv4(127, 0, 0, 1))
		core, logs := observer.New(zapcore.InfoLevel)
		okHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			StartAgentServer(ctx, zap.New(core), port, true, okHandler)
		}()
		t.Cleanup(func() { cancel(); <-done })

		if err := waitHTTP200(t, fmt.Sprintf("http://127.0.0.1:%d/ping", port)); err != nil {
			t.Fatalf("StartAgentServer not reachable on 127.0.0.1:%d beside tentative IPv6: %v (logs: %v)", port, err, logs.All())
		}
		if err := waitHTTP200(t, fmt.Sprintf("http://10.250.0.2:%d/ping", port)); err != nil {
			t.Fatalf("StartAgentServer not reachable on 10.250.0.2:%d beside tentative IPv6: %v (logs: %v)", port, err, logs.All())
		}
		warns := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessageSnippet("skipping unbindable interface address").All()
		if len(warns) == 0 {
			t.Fatalf("expected WARN log for tentative IPv6 2001:db8:5670::2, got logs: %v", logs.All())
		}
		sawTentative := false
		for _, w := range warns {
			if addr, _ := w.ContextMap()["addr"].(string); strings.Contains(addr, "2001:db8:5670::2") {
				sawTentative = true
			}
		}
		if !sawTentative {
			t.Fatalf("WARN logs did not name tentative IPv6 2001:db8:5670::2: %v", warns)
		}
		if errs := logs.FilterLevelExact(zapcore.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected ERROR logs: %v", errs)
		}
		for _, entry := range logs.FilterMessage("Starting Agent's HTTP server").All() {
			if addr, _ := entry.ContextMap()["addr"].(string); strings.Contains(addr, "10.96.0.1") {
				t.Fatalf("StartAgentServer included DOWN interface IP 10.96.0.1 in %q", addr)
			}
		}
		return
	}

	if _, err := exec.LookPath("unshare"); err != nil {
		t.Skipf("unshare binary unavailable: %v", err)
	}
	if _, err := exec.LookPath("ip"); err != nil {
		t.Skipf("ip binary unavailable: %v", err)
	}
	if out, err := exec.Command("unshare", "-rn", "true").CombinedOutput(); err != nil {
		t.Skipf("unshare -rn unavailable in sandbox: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// ktent0 stays DOWN so its peer ktent1 is UP with NO-CARRIER, keeping
	// 2001:db8:5670::2/64 in Linux's tentative state (bind returns EADDRNOTAVAIL).
	// kdown1 stays DOWN with 10.96.0.1/32, matching kube-ipvs0.
	script := `
set -eu
ip link set lo up
ip link add ktent0 type veth peer name ktent1
ip link set ktent1 up
ip addr add 10.250.0.2/24 dev ktent1
ip addr add 2001:db8:5670::2/64 dev ktent1
ip link add kdown0 type veth peer name kdown1
ip addr add 10.96.0.1/32 dev kdown1
exec "$0" -test.run '^TestAgentServerBootsBesideTentativeIPv6InNetns$' -test.v -test.count=1
`
	cmd := exec.CommandContext(ctx, "unshare", "-rn", "sh", "-c", script, os.Args[0])
	cmd.Env = append(os.Environ(), tentativeNetnsChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	t.Logf("netns tentative-IPv6 child output:\n%s", out)
	if err != nil {
		t.Fatalf("tentative-IPv6 netns child failed: %v", err)
	}
	if !strings.Contains(string(out), "--- PASS: TestAgentServerBootsBesideTentativeIPv6InNetns") {
		t.Fatalf("child did not report PASS:\n%s", out)
	}
}
