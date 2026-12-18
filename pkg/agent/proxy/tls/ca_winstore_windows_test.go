//go:build windows

package tls

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"golang.org/x/sys/windows"
)

// rootStoreHoldsForTest checks whether location's ROOT system store holds der.
func rootStoreHoldsForTest(t *testing.T, location uint32, der []byte) bool {
	t.Helper()
	name, err := windows.UTF16PtrFromString("ROOT")
	if err != nil {
		t.Fatal(err)
	}
	store, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM, 0, 0,
		location|windows.CERT_STORE_READONLY_FLAG|windows.CERT_STORE_OPEN_EXISTING_FLAG, uintptr(unsafe.Pointer(name)))
	runtime.KeepAlive(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CertCloseStore(store, 0) }()
	for c, _ := windows.CertEnumCertificatesInStore(store, nil); c != nil; c, _ = windows.CertEnumCertificatesInStore(store, c) {
		if bytes.Equal(unsafe.Slice(c.EncodedCert, c.Length), der) {
			_ = windows.CertFreeCertificateContext(c)
			return true
		}
	}
	return false
}

// rootEnds is the first and the last certificate of location's ROOT store.
func rootEnds(t *testing.T, location uint32) (first, last []byte) {
	t.Helper()
	name, _ := windows.UTF16PtrFromString("ROOT")
	store, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM, 0, 0,
		location|windows.CERT_STORE_READONLY_FLAG, uintptr(unsafe.Pointer(name)))
	runtime.KeepAlive(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CertCloseStore(store, 0) }()
	for c, _ := windows.CertEnumCertificatesInStore(store, nil); c != nil; c, _ = windows.CertEnumCertificatesInStore(store, c) {
		last = append([]byte(nil), unsafe.Slice(c.EncodedCert, c.Length)...)
		if first == nil {
			first = last
		}
	}
	if first == nil {
		t.Fatalf("the ROOT store of location %#x holds no certificate", location)
	}
	return first, last
}

// On the Windows lane, run once as the agent's elevated administrator
// (KEPLOY_ROW_TOKEN_ELEVATED=1) and once as a standard user (=0):
// tokenElevated, which alone lets a cleanup remove from LocalMachine\Root,
// reads the token the run has.
func TestOnWindowsTokenElevatedReadsTheRunsToken(t *testing.T) {
	want, ok := map[string]bool{"1": true, "0": false}[os.Getenv("KEPLOY_ROW_TOKEN_ELEVATED")]
	if !ok {
		t.Skip("runs on the Windows lane with KEPLOY_ROW_TOKEN_ELEVATED=1 as an elevated administrator or =0 as a standard user")
	}
	if got := tokenElevated(); got != want {
		t.Fatalf("tokenElevated() = %v in a run whose token is elevated: %v", got, want)
	}
}

// On the Windows lane, as the agent's elevated administrator
// (KEPLOY_ROW_TOKEN_ELEVATED=1): a token restricted from that one with
// Administrators deny-only, and without the UAC limited (LUA) flag, still
// reports TokenElevation, yet cannot use the group. tokenElevated, read on a
// thread impersonating it, must say it may not change the machine's trust.
func TestOnWindowsATokenWithAdministratorsDenyOnlyIsNotElevated(t *testing.T) {
	if os.Getenv("KEPLOY_ROW_TOKEN_ELEVATED") != "1" {
		t.Skip("runs on the Windows lane as an elevated administrator (KEPLOY_ROW_TOKEN_ELEVATED=1): it restricts that token")
	}
	if !tokenElevated() {
		t.Fatal("this row must run as an elevated administrator: it restricts that token")
	}
	var self windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY, &self); err != nil {
		t.Fatalf("OpenProcessToken: %v", err)
	}
	defer func() { _ = self.Close() }()
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatalf("CreateWellKnownSid(Administrators): %v", err)
	}
	const disableMaxPrivilege = 0x1
	deny := windows.SIDAndAttributes{Sid: admins}
	var restricted windows.Token
	r, _, e := windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken").Call(
		uintptr(self), disableMaxPrivilege, 1, uintptr(unsafe.Pointer(&deny)), 0, 0, 0, 0, uintptr(unsafe.Pointer(&restricted)))
	if r == 0 {
		t.Fatalf("CreateRestrictedToken(Administrators deny-only): %v", e)
	}
	defer func() { _ = restricted.Close() }()
	var imp windows.Token
	if err := windows.DuplicateTokenEx(restricted, windows.TOKEN_IMPERSONATE|windows.TOKEN_QUERY, nil, windows.SecurityImpersonation, windows.TokenImpersonation, &imp); err != nil {
		t.Fatalf("DuplicateTokenEx: %v", err)
	}
	defer func() { _ = imp.Close() }()
	if !imp.IsElevated() {
		t.Fatal("the restricted token reports TokenElevation false here: this row needs one that reports it with Administrators deny-only")
	}
	if member, err := imp.IsMember(admins); err != nil || member {
		t.Fatalf("the restricted token's Administrators membership = %v, %v; want false, nil (deny-only)", member, err)
	}

	type answer struct {
		elevated bool
		err      error
	}
	done := make(chan answer, 1)
	go func() {
		runtime.LockOSThread()
		if err := windows.SetThreadToken(nil, imp); err != nil {
			done <- answer{err: fmt.Errorf("SetThreadToken: %w", err)}
			return
		}
		elevated := tokenElevated()
		if err := windows.RevertToSelf(); err != nil {
			done <- answer{elevated, fmt.Errorf("RevertToSelf: %w", err)}
			return
		}
		done <- answer{elevated: elevated}
	}()
	got := <-done
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.elevated {
		t.Fatal("tokenElevated() = true on a thread whose token has Administrators deny-only (TokenElevation true); want false")
	}
}

// A removal Windows' prompt refused is named by its Win32 code or its
// HRESULT; any other failure is passed on as it is.
func TestOnWindowsRemovalErrorsNameWhatThePromptRefused(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want error
	}{
		{windows.ERROR_CANCELLED, errRemovalDeclined},
		{windows.Errno(hrCancelled), errRemovalDeclined},
		{windows.ERROR_NOT_SUPPORTED, errRemovalNoPrompt},
		{windows.Errno(hrNotSupported), errRemovalNoPrompt},
	} {
		if got := removalError(tc.err); !errors.Is(got, tc.want) {
			t.Errorf("removalError(%#x) = %v, want %v", uint32(tc.err.(windows.Errno)), got, tc.want)
		}
	}
	if got := removalError(windows.ERROR_ACCESS_DENIED); got != windows.ERROR_ACCESS_DENIED {
		t.Errorf("removalError(ERROR_ACCESS_DENIED) = %v, want it as it is", got)
	}
	if removalError(nil) != nil {
		t.Error("removalError(nil) != nil")
	}
}

// systemRootCount is how many certificates location's ROOT system store shows.
func systemRootCount(t *testing.T, location uint32) int {
	t.Helper()
	name, _ := windows.UTF16PtrFromString("ROOT")
	store, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM, 0, 0,
		location|windows.CERT_STORE_READONLY_FLAG, uintptr(unsafe.Pointer(name)))
	runtime.KeepAlive(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CertCloseStore(store, 0) }()
	n := 0
	for c, _ := windows.CertEnumCertificatesInStore(store, nil); c != nil; c, _ = windows.CertEnumCertificatesInStore(store, c) {
		n++
	}
	return n
}

// The sweep lists the machine's ROOT store whole, and the user's own: every
// certificate it lists for the user is one the user's view holds, and the
// list leaves out the machine's roots that view takes in.
func TestOnWindowsTheRootStoresAreListedForTheSweep(t *testing.T) {
	machine, err := rootStoreCerts(machineRootStore)
	if err != nil {
		t.Fatalf("rootStoreCerts(the machine's) = %v", err)
	}
	first, last := rootEnds(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE)
	for name, want := range map[string][]byte{"first": first, "last": last} {
		found := false
		for _, der := range machine {
			found = found || string(der) == string(want)
		}
		if !found {
			t.Errorf("rootStoreCerts(the machine's) lacks that store's %s certificate", name)
		}
	}
	user, err := rootStoreCerts(userRootStore)
	if err != nil {
		t.Fatalf("rootStoreCerts(the user's) = %v", err)
	}
	if view := systemRootCount(t, windows.CERT_SYSTEM_STORE_CURRENT_USER); len(user) >= view {
		t.Errorf("rootStoreCerts(the user's) lists %d certificates, the user's view of ROOT shows %d: want fewer, the user's own store without the machine's roots", len(user), view)
	}
	for i, der := range user {
		if !rootStoreHoldsForTest(t, windows.CERT_SYSTEM_STORE_CURRENT_USER, der) {
			t.Errorf("the user's certificate %d is not in the user's view of ROOT", i)
		}
	}
}

// addToMachineRoot puts der in the machine's ROOT store (an administrator's
// run), and removes it when the row ends with certutil.
func addToMachineRoot(t *testing.T, der []byte) {
	t.Helper()
	name, _ := windows.UTF16PtrFromString("ROOT")
	store, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM, 0, 0, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, uintptr(unsafe.Pointer(name)))
	runtime.KeepAlive(name)
	if err != nil {
		t.Fatalf("opening the machine's ROOT store to write: %v", err)
	}
	defer func() { _ = windows.CertCloseStore(store, 0) }()
	c, err := windows.CertCreateCertificateContext(windows.X509_ASN_ENCODING|windows.PKCS_7_ASN_ENCODING, &der[0], uint32(len(der)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CertFreeCertificateContext(c) }()
	if err := windows.CertAddCertificateContextToStore(store, c, windows.CERT_STORE_ADD_REPLACE_EXISTING, nil); err != nil {
		t.Fatalf("adding to the machine's ROOT store: %v", err)
	}
	t.Cleanup(func() {
		thumb := sha1.Sum(der)
		out, err := exec.Command("certutil", "-delstore", "ROOT", hex.EncodeToString(thumb[:])).CombinedOutput()
		if rootStoreHoldsForTest(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, der) {
			t.Errorf("the row's certificate %x is still in the machine's ROOT store; certutil -delstore said %v: %s", thumb, err, out)
		}
	})
}

// On the Windows lane, as an elevated administrator (KEPLOY_ROW_TOKEN_ELEVATED=1):
// with the retired CA, a legacy persisted Keploy MITM CA, and an unrelated
// certificate of the retired CA's subject in the machine's ROOT store, the
// sweep removes both Keploy CAs and leaves the unrelated certificate.
func TestOnWindowsAnElevatedSweepRemovesOnlyTheRetiredCAFromTheMachineStore(t *testing.T) {
	if os.Getenv("KEPLOY_ROW_TOKEN_ELEVATED") != "1" ||
		os.Getenv("GITHUB_ACTIONS") != "true" ||
		os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" {
		t.Skip("runs only on ephemeral GitHub-hosted Windows runners (GITHUB_ACTIONS=true, RUNNER_ENVIRONMENT=github-hosted, KEPLOY_ROW_TOKEN_ELEVATED=1): modifies LocalMachine\\Root")
	}
	if !tokenElevated() {
		t.Fatal("this row must run as an elevated administrator: it writes the machine's ROOT store")
	}
	legacy := legacyCADER(t)
	persisted := legacyPersistedWindowsCA(t)
	sameSubject := selfSignedDER(t, "My Custom CA")
	addToMachineRoot(t, legacy)
	addToMachineRoot(t, persisted.der)
	addToMachineRoot(t, sameSubject)
	for name, der := range map[string][]byte{"the retired CA": legacy, "the persisted CA": persisted.der, "the other": sameSubject} {
		if !rootStoreHoldsForTest(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, der) {
			t.Fatalf("before the sweep the machine's store does not hold %s", name)
		}
	}
	sweepLegacyWindowsRoots(zaptest.NewLogger(t), mustLegacyFP(t))
	if rootStoreHoldsForTest(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, legacy) {
		t.Fatal("after the sweep the machine's store still holds the retired CA")
	}
	if rootStoreHoldsForTest(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, persisted.der) {
		t.Fatal("after the sweep the machine's store still holds the persisted Keploy MITM CA")
	}
	if !rootStoreHoldsForTest(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, sameSubject) {
		t.Fatal("after the sweep the machine's store lost the unrelated certificate")
	}
}

// TestOnWindowsSetupCANeverInstallsIntoStoresOrKeyDir proves SetupCA on Windows
// (even when elevated!) mints a constrained ephemeral CA in memory and writes
// nothing to CurrentUser\Root, LocalMachine\Root, or %LOCALAPPDATA%\Keploy\ca
// (while still allowing best-effort legacy Keploy CA cleanup to remove any
// pre-existing legacy Keploy roots from LocalMachine\Root).
func TestOnWindowsSetupCANeverInstallsIntoStoresOrKeyDir(t *testing.T) {
	local := t.TempDir()
	t.Setenv("LOCALAPPDATA", local)
	ResetCAReadyForTest()
	t.Cleanup(ResetCAReadyForTest)
	logger := zaptest.NewLogger(t)
	if err := SetupCA(context.Background(), logger, false); err != nil {
		t.Fatalf("SetupCA = %v, want nil", err)
	}
	t.Cleanup(func() { TeardownNativeCA(logger) })

	if _, err := os.Stat(filepath.Join(local, "Keploy", "ca")); !os.IsNotExist(err) {
		t.Fatalf("SetupCA created persisted key dir %s (%v)", filepath.Join(local, "Keploy", "ca"), err)
	}
	block, _ := pem.Decode(ActiveCACertPEM())
	if block == nil {
		t.Fatal("ActiveCACertPEM is empty or not PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if want := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}; !slices.Equal(cert.ExtKeyUsage, want) {
		t.Fatalf("Windows CA ExtKeyUsage = %v, want %v", cert.ExtKeyUsage, want)
	}
	if cert.MaxPathLen != 0 || !cert.MaxPathLenZero {
		t.Fatalf("Windows CA MaxPathLen=%d MaxPathLenZero=%v, want 0/true", cert.MaxPathLen, cert.MaxPathLenZero)
	}
	if cert.NotAfter.After(time.Now().Add(windowsCAValidity + time.Hour)) {
		t.Fatalf("Windows CA NotAfter=%v exceeds 24h cap", cert.NotAfter)
	}
	if rootStoreHoldsForTest(t, windows.CERT_SYSTEM_STORE_CURRENT_USER, block.Bytes) {
		t.Fatal("SetupCA added the ephemeral CA to CurrentUser\\Root")
	}
	if rootStoreHoldsForTest(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, block.Bytes) {
		t.Fatal("SetupCA added the ephemeral CA to LocalMachine\\Root")
	}
}

// TestOnWindowsPlantedUnixBundlePathIsIgnored verifies that a CA bundle file
// planted at "<cwd drive>:\etc\ssl\cert.pem" (where a leading-slash Unix path
// like "/etc/ssl/cert.pem" resolves on Windows) is never loaded into the app
// trust bundles (SSL_CERT_FILE, REQUESTS_CA_BUNDLE, CARGO_HTTP_CAINFO), the
// Java truststore JKS, or Keploy's upstream verifier.
func isEphemeralGitHubWindowsRunner() bool {
	return os.Getenv("GITHUB_ACTIONS") == "true" && os.Getenv("RUNNER_ENVIRONMENT") == "github-hosted"
}

func guardPlantedRootPath(t *testing.T, planted string) {
	t.Helper()
	if isEphemeralGitHubWindowsRunner() {
		return
	}
	sysDrive := os.Getenv("SystemDrive")
	if sysDrive != "" && strings.EqualFold(filepath.VolumeName(planted), sysDrive) {
		t.Skipf("refusing to plant %s on %%SystemDrive%% (%s) outside an ephemeral GitHub-hosted runner; run from a subst drive", planted, sysDrive)
	}
}

func TestOnWindowsPlantedUnixBundlePathIsIgnored(t *testing.T) {
	isolateCertEnv(t)
	t.Setenv(envSSLCertFile, "")
	t.Setenv(envSSLCertDir, "")

	planted, err := filepath.Abs("/etc/ssl/cert.pem")
	if err != nil {
		t.Fatalf("filepath.Abs(/etc/ssl/cert.pem): %v", err)
	}
	guardPlantedRootPath(t, planted)
	sslDir := filepath.Dir(planted)
	etcDir := filepath.Dir(sslDir)

	if _, err := os.Stat(planted); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s already exists (%v); refusing to overwrite host file", planted, err)
	}
	createdEtc := false
	if _, err := os.Stat(etcDir); errors.Is(err, os.ErrNotExist) {
		createdEtc = true
	}
	createdSSL := false
	if _, err := os.Stat(sslDir); errors.Is(err, os.ErrNotExist) {
		createdSSL = true
	}
	if err := os.MkdirAll(sslDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", sslDir, err)
	}
	t.Cleanup(func() {
		_ = os.Remove(planted)
		if createdSSL {
			_ = os.Remove(sslDir)
		}
		if createdEtc {
			_ = os.Remove(etcDir)
		}
		if _, err := os.Stat(planted); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists after cleanup: %v", planted, err)
		}
	})

	attackerDER := selfSignedDER(t, "planted-unprivileged-ca")
	attackerPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: attackerDER})
	if err := os.WriteFile(planted, attackerPEM, 0o644); err != nil {
		t.Fatalf("write %s: %v", planted, err)
	}

	logger := zaptest.NewLogger(t)
	bundle, source := loadSystemCABundle(logger)
	if source == "/etc/ssl/cert.pem" || bytes.Contains(bundle, attackerPEM) {
		t.Fatalf("loadSystemCABundle loaded planted Windows path %s (source=%q, containsAttacker=%v)", planted, source, bytes.Contains(bundle, attackerPEM))
	}

	// SetupCaCertEnv must likewise ignore the planted bundle in SSL_CERT_FILE,
	// REQUESTS_CA_BUNDLE, and CARGO_HTTP_CAINFO.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := SetupCaCertEnvWithOptions(ctx, logger, testCACertPEM(), CAEnvOptions{SkipJavaTrustStore: true}); err != nil {
		t.Fatalf("SetupCaCertEnvWithOptions: %v", err)
	}
	for _, envName := range []string{envSSLCertFile, "REQUESTS_CA_BUNDLE", "CARGO_HTTP_CAINFO"} {
		p := os.Getenv(envName)
		if p == "" {
			t.Fatalf("%s was not set by SetupCaCertEnvWithOptions", envName)
		}
		envBundle, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read exported %s (%s): %v", envName, p, err)
		}
		if bytes.Contains(envBundle, attackerPEM) {
			t.Fatalf("exported %s bundle contains attacker cert from %s", envName, planted)
		}
	}

	// The Java truststore JKS must likewise exclude the planted attacker DER.
	jksPath := filepath.Join(t.TempDir(), "keploy-truststore.jks")
	if err := setupJavaTrustStoreEnvAt(logger, testCACertPEM(), jksPath); err != nil {
		t.Fatalf("setupJavaTrustStoreEnvAt: %v", err)
	}
	jksBytes, err := os.ReadFile(jksPath)
	if err != nil {
		t.Fatalf("read JKS %s: %v", jksPath, err)
	}
	if bytes.Contains(jksBytes, attackerDER) {
		t.Fatalf("generated Java truststore JKS contains attacker DER from %s", planted)
	}

	// LoadUpstreamRootCAs must not trust a server signed by the planted cert.
	attackerCert, err := x509.ParseCertificate(attackerDER)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := LoadUpstreamRootCAs(logger, "")
	if err != nil {
		t.Fatalf("LoadUpstreamRootCAs: %v", err)
	}
	if pool != nil {
		if _, err := attackerCert.Verify(x509.VerifyOptions{Roots: pool}); err == nil {
			t.Fatalf("LoadUpstreamRootCAs trusted attacker cert planted at %s", planted)
		}
	}
}

// TestOnWindowsPlantedUnixAnchorDirNeverRunsRefreshTool verifies that the
// legacy CA sweep on Windows never scans "<cwd drive>:\etc\ssl\certs\" (via
// caStorePath), never deletes a planted retired legacy CA there, and never
// invokes a PATH-resolved Unix refresh tool such as update-ca-certificates.bat.
func TestOnWindowsPlantedUnixAnchorDirNeverRunsRefreshTool(t *testing.T) {
	planted, err := filepath.Abs("/etc/ssl/certs/planted-legacy.pem")
	if err != nil {
		t.Fatalf("filepath.Abs(/etc/ssl/certs/planted-legacy.pem): %v", err)
	}
	guardPlantedRootPath(t, planted)
	certsDir := filepath.Dir(planted)
	sslDir := filepath.Dir(certsDir)
	etcDir := filepath.Dir(sslDir)

	if _, err := os.Stat(planted); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s already exists (%v); refusing to overwrite host file", planted, err)
	}
	createdEtc := false
	if _, err := os.Stat(etcDir); errors.Is(err, os.ErrNotExist) {
		createdEtc = true
	}
	createdSSL := false
	if _, err := os.Stat(sslDir); errors.Is(err, os.ErrNotExist) {
		createdSSL = true
	}
	createdCerts := false
	if _, err := os.Stat(certsDir); errors.Is(err, os.ErrNotExist) {
		createdCerts = true
	}
	if err := os.MkdirAll(certsDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", certsDir, err)
	}
	t.Cleanup(func() {
		_ = os.Remove(planted)
		if createdCerts {
			_ = os.Remove(certsDir)
		}
		if createdSSL {
			_ = os.Remove(sslDir)
		}
		if createdEtc {
			_ = os.Remove(etcDir)
		}
	})

	legacyPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: legacyCADER(t)})
	if err := os.WriteFile(planted, legacyPEM, 0o644); err != nil {
		t.Fatalf("write %s: %v", planted, err)
	}

	tmpDir := t.TempDir()
	t.Setenv("TMP", tmpDir)
	t.Setenv("TEMP", tmpDir)
	binDir := t.TempDir()
	marker := filepath.Join(tmpDir, "refresh-ran.marker")
	bat := filepath.Join(binDir, "update-ca-certificates.bat")
	if err := os.WriteFile(bat, []byte("@echo RAN > \""+marker+"\"\r\n"), 0o755); err != nil {
		t.Fatalf("write %s: %v", bat, err)
	}
	t.Setenv("PATH", binDir+";"+os.Getenv("PATH"))

	seams := legacySweepSeams{
		keyDir:    func(*zap.Logger) string { return t.TempDir() },
		readRoot:  func(winRootStore) ([][]byte, error) { return nil, nil },
		delRoot:   func(winRootStore, []byte) (bool, error) { return false, nil },
		elevated:  func() bool { return false },
		storeDirs: append([]string(nil), caStorePath...),
	}
	if err := sweepLegacyCAWithSeams(context.Background(), zaptest.NewLogger(t), false, false, false, seams); err != nil {
		t.Fatalf("sweepLegacyCAWithSeams: %v", err)
	}
	if _, err := os.Stat(planted); err != nil {
		t.Fatalf("sweep touched/deleted planted Unix anchor file %s on Windows: %v", planted, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("sweep executed PATH update-ca-certificates.bat on Windows (marker %s created)", marker)
	}
}
