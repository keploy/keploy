//go:build windows

package tls

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"
	"golang.org/x/sys/windows"
)

// On the Windows lane, as a standard user in a session with no desktop:
// SetupCA succeeds with no administrator, writes nothing to CurrentUser\Root,
// LocalMachine\Root, or %LOCALAPPDATA%\Keploy\ca, and mints a short-lived
// serverAuth-only ephemeral CA in memory.
func TestOnWindowsAStandardUserWithNoDesktopSetsUpTheCAWithNoAdministrator(t *testing.T) {
	if os.Getenv("KEPLOY_ROW_NO_DESKTOP_STANDARD_USER") != "1" {
		t.Skip("runs on the Windows lane as a standard user with no desktop (KEPLOY_ROW_NO_DESKTOP_STANDARD_USER=1)")
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	if admin, err := windows.Token(0).IsMember(admins); err != nil || admin {
		t.Fatalf("this row must run as a standard user (Administrators usable: %v, %v)", admin, err)
	}
	local := t.TempDir()
	t.Setenv("LOCALAPPDATA", local)
	ResetCAReadyForTest()
	t.Cleanup(ResetCAReadyForTest)
	logger := zaptest.NewLogger(t)
	err = SetupCA(context.Background(), logger, false)
	t.Cleanup(func() { TeardownNativeCA(logger) })
	if err != nil {
		t.Fatalf("SetupCA as a standard user with no desktop = %v, want nil", err)
	}
	if ready, err := CAStatus(); !ready || err != nil {
		t.Fatalf("CAStatus = %v, %v; want ready", ready, err)
	}
	// No ca.key or ca.crt may be written under %LOCALAPPDATA%\Keploy\ca.
	if _, err := os.Stat(filepath.Join(local, "Keploy", "ca")); !os.IsNotExist(err) {
		t.Fatalf("SetupCA created persisted key dir under LOCALAPPDATA (%v)", err)
	}
	pemBytes := ActiveCACertPEM()
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		t.Fatal("ActiveCACertPEM is empty or not PEM")
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if want := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}; !slices.Equal(ca.ExtKeyUsage, want) {
		t.Fatalf("Windows CA ExtKeyUsage = %v, want %v", ca.ExtKeyUsage, want)
	}
	if ca.MaxPathLen != 0 || !ca.MaxPathLenZero {
		t.Fatalf("Windows CA MaxPathLen=%d MaxPathLenZero=%v, want 0/true", ca.MaxPathLen, ca.MaxPathLenZero)
	}
	if ca.NotAfter.After(time.Now().Add(windowsCAValidity + time.Hour)) {
		t.Fatalf("Windows CA NotAfter=%v exceeds 24h cap", ca.NotAfter)
	}
	if out, err := exec.Command("certutil", "-store", "ROOT", ca.SerialNumber.Text(16)).CombinedOutput(); err == nil {
		t.Fatalf("the machine's ROOT store holds keploy's CA:\n%s", out)
	}
	if out, err := exec.Command("certutil", "-user", "-store", "ROOT", ca.SerialNumber.Text(16)).CombinedOutput(); err == nil {
		t.Fatalf("the user's ROOT store holds keploy's CA:\n%s", out)
	}
}
