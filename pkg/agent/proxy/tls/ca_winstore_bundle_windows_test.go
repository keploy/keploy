//go:build windows

package tls

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"iter"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	nssbundle "golang.org/x/crypto/x509roots/fallback/bundle"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func requireEphemeralGitHubWindowsElevated(t *testing.T) {
	t.Helper()
	if os.Getenv("KEPLOY_ROW_TOKEN_ELEVATED") != "1" ||
		os.Getenv("GITHUB_ACTIONS") != "true" ||
		os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" {
		t.Skip("runs only on ephemeral GitHub-hosted Windows runners (GITHUB_ACTIONS=true, RUNNER_ENVIRONMENT=github-hosted, KEPLOY_ROW_TOKEN_ELEVATED=1): modifies Windows certificate stores")
	}
	if !tokenElevated() {
		t.Fatal("this row must run as an elevated administrator: it writes Windows certificate stores")
	}
}

func winStoreHoldsCert(t *testing.T, location uint32, storeName string, der []byte) bool {
	t.Helper()
	name, err := windows.UTF16PtrFromString(storeName)
	if err != nil {
		t.Fatal(err)
	}
	store, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM, 0, 0,
		location|windows.CERT_STORE_READONLY_FLAG|windows.CERT_STORE_OPEN_EXISTING_FLAG, uintptr(unsafe.Pointer(name)))
	runtime.KeepAlive(name)
	if err != nil {
		return false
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

func addCertToWindowsStore(t *testing.T, location uint32, storeName string, der []byte) {
	t.Helper()
	name, err := windows.UTF16PtrFromString(storeName)
	if err != nil {
		t.Fatal(err)
	}
	store, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM, 0, 0, location, uintptr(unsafe.Pointer(name)))
	runtime.KeepAlive(name)
	if err != nil {
		t.Fatalf("CertOpenStore(%#x, %q): %v", location, storeName, err)
	}
	defer func() { _ = windows.CertCloseStore(store, 0) }()
	ctx, err := windows.CertCreateCertificateContext(windows.X509_ASN_ENCODING|windows.PKCS_7_ASN_ENCODING, &der[0], uint32(len(der)))
	if err != nil {
		t.Fatalf("CertCreateCertificateContext: %v", err)
	}
	defer func() { _ = windows.CertFreeCertificateContext(ctx) }()
	if err := windows.CertAddCertificateContextToStore(store, ctx, windows.CERT_STORE_ADD_REPLACE_EXISTING, nil); err != nil {
		t.Fatalf("CertAddCertificateContextToStore(%#x, %q): %v", location, storeName, err)
	}
	t.Cleanup(func() {
		nm, err := windows.UTF16PtrFromString(storeName)
		if err != nil {
			t.Errorf("cleanup UTF16PtrFromString: %v", err)
			return
		}
		st, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM, 0, 0, location, uintptr(unsafe.Pointer(nm)))
		runtime.KeepAlive(nm)
		if err != nil {
			t.Errorf("cleanup CertOpenStore(%#x, %q): %v", location, storeName, err)
			return
		}
		defer func() { _ = windows.CertCloseStore(st, 0) }()
		for c, _ := windows.CertEnumCertificatesInStore(st, nil); c != nil; c, _ = windows.CertEnumCertificatesInStore(st, c) {
			if bytes.Equal(unsafe.Slice(c.EncodedCert, c.Length), der) {
				dup := windows.CertDuplicateCertificateContext(c)
				_ = windows.CertFreeCertificateContext(c)
				if err := windows.CertDeleteCertificateFromStore(dup); err != nil {
					t.Errorf("cleanup CertDeleteCertificateFromStore(%#x, %q): %v", location, storeName, err)
				}
				break
			}
		}
		if winStoreHoldsCert(t, location, storeName, der) {
			t.Errorf("cleanup failed: cert still present in store (%#x, %q)", location, storeName)
		}
	})
}

func makeTestRootAndServerCert(t *testing.T, rootCN string) (rootDER, rootPEM []byte, serverCert tls.Certificate) {
	t.Helper()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rootTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1001),
		Subject:               pkix.Name{CommonName: rootCN},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	rootDER, err = x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	rootCert, err := x509.ParseCertificate(rootDER)
	if err != nil {
		t.Fatal(err)
	}
	rootPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER})

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1002),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, rootCert, &leafKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	serverCert = tls.Certificate{
		Certificate: [][]byte{leafDER},
		PrivateKey:  leafKey,
	}
	return rootDER, rootPEM, serverCert
}

func bundleContainsDER(pemBytes, wantDER []byte) bool {
	wantSum := sha256.Sum256(wantDER)
	found := false
	forEachPEMCertificate(pemBytes, func(der []byte) {
		if sha256.Sum256(der) == wantSum {
			found = true
		}
	})
	return found
}

// TestWindowsStoreCorporateRootTrustedByBundleJKSAndUpstream verifies that a
// corporate root installed in LocalMachine\Root reaches loadSystemCABundle,
// SetupCaCertEnvWithOptions (SSL_CERT_FILE, REQUESTS_CA_BUNDLE,
// CARGO_HTTP_CAINFO), the Java truststore JKS, and LoadUpstreamRootCAs while
// retaining Mozilla public roots that are not cached in the runner's ROOT store.
func TestWindowsStoreCorporateRootTrustedByBundleJKSAndUpstream(t *testing.T) {
	requireEphemeralGitHubWindowsElevated(t)
	isolateCertEnv(t)
	t.Setenv(envSSLCertFile, "")
	t.Setenv(envSSLCertDir, "")
	resetWinStoreCacheForTest()
	t.Cleanup(resetWinStoreCacheForTest)

	rootDER, _, serverCert := makeTestRootAndServerCert(t, "Keploy-Test-Corp-Root-LM")
	addCertToWindowsStore(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "ROOT", rootDER)
	resetWinStoreCacheForTest()

	logger := zaptest.NewLogger(t)
	resetWinStoreCacheForTest()
	t.Cleanup(resetWinStoreCacheForTest)
	bundle, source := loadSystemCABundle(logger)
	if !bundleContainsDER(bundle, rootDER) {
		t.Fatalf("loadSystemCABundle (source=%q) missing LocalMachine\\Root corporate CA", source)
	}

	// Dynamically confirm Mozilla roots absent from the runner's own ROOT store
	// are still present in the bundle (no AuthRoot lazy-cache regression).
	runnerRoots := map[[32]byte]bool{}
	for _, loc := range []uint32{windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, windows.CERT_SYSTEM_STORE_CURRENT_USER} {
		nm, _ := windows.UTF16PtrFromString("ROOT")
		st, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM, 0, 0,
			loc|windows.CERT_STORE_READONLY_FLAG|windows.CERT_STORE_OPEN_EXISTING_FLAG, uintptr(unsafe.Pointer(nm)))
		runtime.KeepAlive(nm)
		if err != nil {
			continue
		}
		for c, _ := windows.CertEnumCertificatesInStore(st, nil); c != nil; c, _ = windows.CertEnumCertificatesInStore(st, c) {
			runnerRoots[sha256.Sum256(unsafe.Slice(c.EncodedCert, c.Length))] = true
		}
		_ = windows.CertCloseStore(st, 0)
	}
	mozillaOnlyPresent := 0
	for root := range nssRoots() {
		sum := sha256.Sum256(root.Certificate)
		if !runnerRoots[sum] && bundleContainsDER(bundle, root.Certificate) {
			mozillaOnlyPresent++
		}
	}
	if mozillaOnlyPresent == 0 {
		t.Fatal("expected Mozilla public roots absent from the Windows runner ROOT store to be present in the bundle")
	}

	// SetupCaCertEnvWithOptions exports the corporate root via SSL_CERT_FILE,
	// REQUESTS_CA_BUNDLE, and CARGO_HTTP_CAINFO.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := SetupCaCertEnvWithOptions(ctx, logger, testCACertPEM(), CAEnvOptions{SkipJavaTrustStore: true}); err != nil {
		t.Fatalf("SetupCaCertEnvWithOptions: %v", err)
	}
	for _, envName := range []string{envSSLCertFile, "REQUESTS_CA_BUNDLE", "CARGO_HTTP_CAINFO"} {
		p := os.Getenv(envName)
		if p == "" {
			t.Fatalf("%s was not set", envName)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s (%s): %v", envName, p, err)
		}
		if !bundleContainsDER(data, rootDER) {
			t.Fatalf("exported %s bundle missing corporate CA from LocalMachine\\Root", envName)
		}
	}

	// Java truststore JKS contains the corporate root DER.
	jksPath := filepath.Join(t.TempDir(), "keploy-truststore.jks")
	if err := setupJavaTrustStoreEnvAt(logger, testCACertPEM(), jksPath); err != nil {
		t.Fatalf("setupJavaTrustStoreEnvAt: %v", err)
	}
	jksBytes, err := os.ReadFile(jksPath)
	if err != nil {
		t.Fatalf("read JKS: %v", err)
	}
	if !bytes.Contains(jksBytes, rootDER) {
		t.Fatal("generated Java truststore JKS missing corporate root DER")
	}

	// LoadUpstreamRootCAs verifies a live TLS server signed by the corporate root.
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}}
	srv.StartTLS()
	defer srv.Close()

	pool, err := LoadUpstreamRootCAs(logger, "")
	if err != nil {
		t.Fatalf("LoadUpstreamRootCAs: %v", err)
	}
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool},
		},
		Timeout: 10 * time.Second,
	}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("HTTPS request using LoadUpstreamRootCAs pool failed: %v", err)
	}
	_ = resp.Body.Close()
}

const (
	envWinStoreGPOChildDERHex  = "KEPLOY_WINSTORE_GPO_CHILD_DER_HEX"
	envWinStoreGPOChildWantInW = "KEPLOY_WINSTORE_GPO_CHILD_WANT_IN_W"
)

// TestWinStoreGPOChildHelper is re-exec'd by TestWindowsStoreGPOAndEnterpriseRoots
// in a fresh child process started AFTER installing a root into a Group Policy
// or Enterprise physical store. Windows' default per-process chain engine
// caches the Group Policy ROOT store at first use and does not re-sync
// mid-process when a GP root is added after earlier chain calls; evaluating in
// a fresh child process mirrors real production (Keploy starts after GPO push).
func TestWinStoreGPOChildHelper(t *testing.T) {
	derHex := os.Getenv(envWinStoreGPOChildDERHex)
	if derHex == "" {
		t.Skip("helper subprocess invoked by TestWindowsStoreGPOAndEnterpriseRoots")
	}
	der, err := hex.DecodeString(derHex)
	if err != nil {
		t.Fatalf("decode %s: %v", envWinStoreGPOChildDERHex, err)
	}
	wantInW := os.Getenv(envWinStoreGPOChildWantInW) == "1"

	isolateCertEnv(t)
	t.Setenv(envSSLCertFile, "")
	t.Setenv(envSSLCertDir, "")
	resetWinStoreCacheForTest()
	t.Cleanup(resetWinStoreCacheForTest)

	bundle, source := loadSystemCABundle(zaptest.NewLogger(t))
	got := bundleContainsDER(bundle, der)
	if got != wantInW {
		t.Fatalf("fresh child loadSystemCABundle (source=%q) contains root = %v, want %v", source, got, wantInW)
	}
	status, anchor, callErr := evalWindowsServerAuthRootAnchor(der)
	if wantInW {
		if callErr != nil || status != 0 || !anchor {
			t.Fatalf("fresh child evalWindowsServerAuthRootAnchor = (status=0x%x, anchor=%v, err=%v), want (0x0, true, nil)", status, anchor, callErr)
		}
	} else {
		const certTrustIsUntrustedRoot = 0x20
		if callErr != nil || status&certTrustIsUntrustedRoot == 0 {
			t.Fatalf("fresh child evalWindowsServerAuthRootAnchor for CU_GROUP_POLICY = (status=0x%x, anchor=%v, err=%v), want CERT_TRUST_IS_UNTRUSTED_ROOT (0x20)", status, anchor, callErr)
		}
	}
	t.Logf("WINSTORE_GPO_CHILD_EVALUATED in=%v status=0x%x", got, status)
}

// TestWindowsStoreGPOAndEnterpriseRoots verifies that roots deployed through
// LocalMachine Group Policy and Active Directory Enterprise physical stores
// are admitted through the logical LocalMachine\ROOT system store in a fresh
// process, whereas a certificate placed solely in CurrentUser Group Policy
// ROOT is NOT admitted (Windows has no .GroupPolicy physical store under
// CU\ROOT — only .Default, .LocalMachine, and .SmartCard — so Windows' chain
// engine never trusts it).
func TestWindowsStoreGPOAndEnterpriseRoots(t *testing.T) {
	requireEphemeralGitHubWindowsElevated(t)
	for _, tc := range []struct {
		name     string
		location uint32
		wantInW  bool
	}{
		{name: "LM_GROUP_POLICY", location: windows.CERT_SYSTEM_STORE_LOCAL_MACHINE_GROUP_POLICY, wantInW: true},
		{name: "LM_ENTERPRISE", location: windows.CERT_SYSTEM_STORE_LOCAL_MACHINE_ENTERPRISE, wantInW: true},
		{name: "CU_GROUP_POLICY_EXCLUDED", location: windows.CERT_SYSTEM_STORE_CURRENT_USER_GROUP_POLICY, wantInW: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCertEnv(t)
			t.Setenv(envSSLCertFile, "")
			t.Setenv(envSSLCertDir, "")

			rootDER, _, _ := makeTestRootAndServerCert(t, "Keploy-Test-"+tc.name)
			addCertToWindowsStore(t, tc.location, "ROOT", rootDER)

			wantFlag := "0"
			if tc.wantInW {
				wantFlag = "1"
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.v", "-test.run=^TestWinStoreGPOChildHelper$")
			cmd.Env = append(os.Environ(),
				envWinStoreGPOChildDERHex+"="+hex.EncodeToString(rootDER),
				envWinStoreGPOChildWantInW+"="+wantFlag,
			)
			out, err := cmd.CombinedOutput()
			outStr := string(out)
			if err != nil {
				t.Fatalf("fresh child evaluation for %s\\ROOT failed (err=%v):\n%s", tc.name, err, outStr)
			}
			wantMarker := fmt.Sprintf("WINSTORE_GPO_CHILD_EVALUATED in=%v", tc.wantInW)
			if !strings.Contains(outStr, wantMarker) || !strings.Contains(outStr, "--- PASS: TestWinStoreGPOChildHelper") {
				t.Fatalf("fresh child for %s\\ROOT did not emit required marker %q and PASS line:\n%s", tc.name, wantMarker, outStr)
			}
		})
	}
}

// TestWindowsStoreDotnetDevCertsTrusted generates a real ASP.NET Core HTTPS
// developer certificate via `dotnet dev-certs https` (self-signed CA:FALSE,
// KU=digSig|keyEnc, EKU=serverAuth, SAN=localhost), installs it into
// LocalMachine\ROOT (.Default), and verifies that loadSystemCABundle admits it
// and both Go and Python TLS clients trust a live server presenting it.
//
// Note: `dotnet dev-certs https --trust` writes to CurrentUser\ROOT (.Default),
// which triggers Windows' interactive confirmation dialog on windows-latest
// (proven on run 49044040231), so that interactive CU\ROOT placement remains
// unproven on CI while the real CA:FALSE dev-cert shape is proven here via
// LocalMachine\ROOT (and readWindowsStoreSnapshot enumerates CU\ROOT).
func TestWindowsStoreDotnetDevCertsTrusted(t *testing.T) {
	requireEphemeralGitHubWindowsElevated(t)
	dotnetPath, err := exec.LookPath("dotnet")
	if err != nil {
		t.Fatalf("dotnet CLI not found on GitHub-hosted Windows runner: %v", err)
	}
	isolateCertEnv(t)
	t.Setenv(envSSLCertFile, "")
	t.Setenv(envSSLCertDir, "")

	// Cold .NET SDK startup on a fresh GitHub-hosted Windows runner can finish
	// dotnet dev-certs generation just past 30s (observed at ~31.8s with clean
	// completion on run 50419049081); disable first-time experience/logo, give
	// gen/export a 90s budget, and keep --verbose + process/thread dump on
	// timeout so any real hang still fails loudly with evidence.
	dotnetEnv := append(os.Environ(),
		"DOTNET_CLI_TELEMETRY_OPTOUT=1",
		"DOTNET_SKIP_FIRST_TIME_EXPERIENCE=1",
		"DOTNET_NOLOGO=1",
		"DOTNET_GENERATE_ASPNET_CERTIFICATE=false",
		"DOTNET_CLI_DO_NOT_USE_MSBUILD_SERVER=1",
	)

	dumpDotnetProcessTree := func(label string, pid int) string {
		dumpCtx, dumpCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer dumpCancel()
		ps := fmt.Sprintf(`
$procs = Get-CimInstance Win32_Process | Where-Object { $_.ProcessId -eq %d -or $_.ParentProcessId -eq %d -or $_.Name -like '*dotnet*' }
foreach ($p in $procs) {
  Write-Output ("PROC pid={0} ppid={1} name={2} cmd={3}" -f $p.ProcessId, $p.ParentProcessId, $p.Name, $p.CommandLine)
  try {
    $gp = Get-Process -Id $p.ProcessId -ErrorAction Stop
    foreach ($th in $gp.Threads) {
      Write-Output ("  THREAD tid={0} state={1} waitReason={2} cpu={3}" -f $th.Id, $th.ThreadState, $th.WaitReason, $th.TotalProcessorTime)
    }
  } catch {
    Write-Output ("  THREAD_ERR={0}" -f $_)
  }
}
`, pid, pid)
		dumpCmd := exec.CommandContext(dumpCtx, "powershell", "-NoProfile", "-Command", ps)
		dumpCmd.WaitDelay = 3 * time.Second
		out, derr := dumpCmd.CombinedOutput()
		return fmt.Sprintf("=== %s PROCESS DUMP (err=%v) ===\n%s", label, derr, string(out))
	}

	runDotnetCmd := func(label string, timeout time.Duration, args ...string) (string, time.Duration, error) {
		start := time.Now()
		cmd := exec.Command(dotnetPath, args...)
		cmd.Env = dotnetEnv
		cmd.WaitDelay = 5 * time.Second
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		if err := cmd.Start(); err != nil {
			return "", time.Since(start), err
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			return buf.String(), time.Since(start), err
		case <-time.After(timeout):
			dump := dumpDotnetProcessTree(label, cmd.Process.Pid)
			_ = cmd.Process.Kill()
			waitErr := <-done
			return buf.String() + "\n" + dump, time.Since(start), fmt.Errorf("timed out after %v (wait=%v)", timeout, waitErr)
		}
	}

	t.Cleanup(func() {
		_, _, _ = runDotnetCmd("clean", 30*time.Second, "dev-certs", "https", "--clean")
	})

	genOut, genElapsed, err := runDotnetCmd("gen", 90*time.Second, "dev-certs", "https", "--verbose")
	if err != nil {
		t.Fatalf("dotnet dev-certs https --verbose failed after %v (err=%v):\n%s", genElapsed, err, genOut)
	}

	tmpDir := t.TempDir()
	devCertPath := filepath.Join(tmpDir, "devcert.crt")
	devKeyPath := filepath.Join(tmpDir, "devcert.key")
	expOut, expElapsed, err := runDotnetCmd("export", 90*time.Second, "dev-certs", "https", "-ep", devCertPath, "--format", "PEM", "--no-password", "--verbose")
	if err != nil {
		t.Fatalf("dotnet dev-certs https export --verbose failed after %v (err=%v):\n%s", expElapsed, err, expOut)
	}
	devPEM, err := os.ReadFile(devCertPath)
	if err != nil {
		t.Fatalf("read exported dev cert: %v", err)
	}
	block, _ := pem.Decode(devPEM)
	if block == nil {
		t.Fatalf("exported dev cert %s is not valid PEM", devCertPath)
	}
	devDER := block.Bytes
	devParsed, err := x509.ParseCertificate(devDER)
	if err != nil {
		t.Fatalf("parse exported dotnet dev cert: %v", err)
	}
	if devParsed.IsCA {
		t.Fatalf("expected real dotnet dev-cert to have IsCA=false, got true")
	}

	addCertToWindowsStore(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "ROOT", devDER)

	logger := zaptest.NewLogger(t)
	resetWinStoreCacheForTest()
	t.Cleanup(resetWinStoreCacheForTest)
	bundle, source := loadSystemCABundle(logger)
	if !bundleContainsDER(bundle, devDER) {
		t.Fatalf("loadSystemCABundle (source=%q) missing real dotnet dev-certs certificate installed in LocalMachine\\ROOT", source)
	}

	// Verify both Go and Python TLS clients trust a local server presenting the
	// dotnet dev cert when pointed at the Keploy-merged bundle.
	tlsCert, err := tls.LoadX509KeyPair(devCertPath, devKeyPath)
	if err != nil {
		t.Fatalf("load exported dev keypair: %v", err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("dotnet-ok"))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	srv.StartTLS()
	defer srv.Close()

	bundleFile := filepath.Join(tmpDir, "keploy-bundle.pem")
	if err := os.WriteFile(bundleFile, bundle, 0o644); err != nil {
		t.Fatal(err)
	}
	goPool := x509.NewCertPool()
	if !goPool.AppendCertsFromPEM(bundle) {
		t.Fatal("failed to parse bundle into Go CertPool")
	}
	// Connect via https://localhost:<port> since dotnet dev-cert SAN is DNS:localhost.
	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	localhostURL := fmt.Sprintf("https://localhost:%s/", port)
	goClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: goPool}},
		Timeout:   10 * time.Second,
	}
	resp, err := goClient.Get(localhostURL)
	if err != nil {
		t.Fatalf("Go TLS client failed against dotnet dev-cert server: %v", err)
	}
	_ = resp.Body.Close()

	pyPath, err := exec.LookPath("python")
	if err != nil {
		t.Fatalf("python not found on GitHub-hosted Windows runner: %v", err)
	}
	pyStart := time.Now()
	pyCtx, pyCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer pyCancel()
	pyScript := fmt.Sprintf("import ssl, urllib.request; ctx = ssl.create_default_context(cafile=%q); print(urllib.request.urlopen(%q, context=ctx, timeout=10).read().decode())", bundleFile, localhostURL)
	pyOut, err := exec.CommandContext(pyCtx, pyPath, "-c", pyScript).CombinedOutput()
	if err != nil || !strings.Contains(string(pyOut), "dotnet-ok") {
		t.Fatalf("Python TLS client failed against dotnet dev-cert server after %v (err=%v): %s", time.Since(pyStart), err, string(pyOut))
	}
	t.Logf("DOTNET_DEV_CERTS_TIMING gen=%v export=%v py=%v", genElapsed, expElapsed, time.Since(pyStart))
}

// TestWindowsStoreCUCAStoreExcluded verifies that roots-only enumeration reads
// ONLY LM\ROOT and CU\ROOT: a self-signed certificate placed solely in CU\CA
// never enters the trust bundle.
func TestWindowsStoreCUCAStoreExcluded(t *testing.T) {
	requireEphemeralGitHubWindowsElevated(t)
	isolateCertEnv(t)
	t.Setenv(envSSLCertFile, "")
	t.Setenv(envSSLCertDir, "")
	resetWinStoreCacheForTest()
	t.Cleanup(resetWinStoreCacheForTest)

	caOnlyDER, _, _ := makeTestRootAndServerCert(t, "Keploy-Test-CU-CA-Only")
	addCertToWindowsStore(t, windows.CERT_SYSTEM_STORE_CURRENT_USER, "CA", caOnlyDER)
	resetWinStoreCacheForTest()

	bundle, _ := loadSystemCABundle(zaptest.NewLogger(t))
	if bundleContainsDER(bundle, caOnlyDER) {
		t.Fatal("certificate placed only in CurrentUser\\CA must not be admitted into the trust bundle")
	}
}

// TestWindowsStoreProgramRootsExcludedWithoutCTL is a read-only proof on the
// runner's real stores: even when the AuthRoot CTL is forced empty, ZERO
// certificates listed in the real AuthRoot CTL are admitted into W (property
// checks and serverAuth chain verification still exclude every public root).
func TestWindowsStoreProgramRootsExcludedWithoutCTL(t *testing.T) {
	realCTL, state := readAuthRootCTL()
	if len(realCTL) == 0 {
		t.Logf("AuthRoot CTL not present on runner (state=%s); checking no-CTL snapshot builds cleanly", state)
	}
	snap := readWindowsStoreSnapshotUncached(zaptest.NewLogger(t), true /*forceEmptyCTL*/)
	if snap.ctlState != "absent" {
		t.Fatalf("forced-empty CTL state = %q, want absent", snap.ctlState)
	}
	b := buildWindowsTrustBundle(zap.NewNop(), nil /*W only*/, snap)
	forEachPEMCertificate(b.pem, func(der []byte) {
		sha1Sum := sha1.Sum(der) //nolint:gosec // AuthRoot CTL indexes roots by SHA-1 thumbprint
		if realCTL[sha1Sum] {
			cert, _ := x509.ParseCertificate(der)
			subj := "<unparseable>"
			if cert != nil {
				subj = cert.Subject.String()
			}
			t.Fatalf("public AuthRoot CTL member %q (%x) was admitted into W when CTL was forced empty", subj, sha1Sum)
		}
	})
}

var procCertSetCertificateContextProperty = modCrypt32.NewProc("CertSetCertificateContextProperty")

func addCertWithPropToMachineRoot(t *testing.T, der []byte, propID uint32, propData []byte) {
	t.Helper()
	name, err := windows.UTF16PtrFromString("ROOT")
	if err != nil {
		t.Fatal(err)
	}
	store, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM, 0, 0, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, uintptr(unsafe.Pointer(name)))
	runtime.KeepAlive(name)
	if err != nil {
		t.Fatalf("CertOpenStore(LM\\ROOT): %v", err)
	}
	defer func() { _ = windows.CertCloseStore(store, 0) }()

	ctx, err := windows.CertCreateCertificateContext(windows.X509_ASN_ENCODING|windows.PKCS_7_ASN_ENCODING, &der[0], uint32(len(der)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CertFreeCertificateContext(ctx) }()

	blob := winCryptBlob{Size: uint32(len(propData)), Data: &propData[0]}
	r, _, e := procCertSetCertificateContextProperty.Call(
		uintptr(unsafe.Pointer(ctx)),
		uintptr(propID),
		0,
		uintptr(unsafe.Pointer(&blob)),
	)
	runtime.KeepAlive(propData)
	runtime.KeepAlive(&blob)
	if r == 0 {
		t.Fatalf("CertSetCertificateContextProperty(prop=%d): %v", propID, e)
	}

	if err := windows.CertAddCertificateContextToStore(store, ctx, windows.CERT_STORE_ADD_REPLACE_EXISTING, nil); err != nil {
		t.Fatalf("CertAddCertificateContextToStore: %v", err)
	}
	t.Cleanup(func() {
		nm, _ := windows.UTF16PtrFromString("ROOT")
		st, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM, 0, 0, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, uintptr(unsafe.Pointer(nm)))
		runtime.KeepAlive(nm)
		if err != nil {
			t.Errorf("cleanup CertOpenStore: %v", err)
			return
		}
		defer func() { _ = windows.CertCloseStore(st, 0) }()
		for c, _ := windows.CertEnumCertificatesInStore(st, nil); c != nil; c, _ = windows.CertEnumCertificatesInStore(st, c) {
			if bytes.Equal(unsafe.Slice(c.EncodedCert, c.Length), der) {
				dup := windows.CertDuplicateCertificateContext(c)
				_ = windows.CertFreeCertificateContext(c)
				_ = windows.CertDeleteCertificateFromStore(dup)
				break
			}
		}
	})
}

// TestWindowsStoreRootProgramAndRestrictionPropsExcluded verifies that a root
// in LocalMachine\Root carrying prop 105 (CERT_ROOT_PROGRAM_CHAIN_POLICIES) or
// prop 126 (CERT_NOT_BEFORE_FILETIME) is excluded, while an identical root
// without those properties is admitted.
func TestWindowsStoreRootProgramAndRestrictionPropsExcluded(t *testing.T) {
	requireEphemeralGitHubWindowsElevated(t)
	isolateCertEnv(t)
	t.Setenv(envSSLCertFile, "")
	t.Setenv(envSSLCertDir, "")
	t.Cleanup(resetWinStoreCacheForTest)

	prop105DER, _, _ := makeTestRootAndServerCert(t, "Keploy-Test-Prop105-Excluded")
	prop126DER, _, _ := makeTestRootAndServerCert(t, "Keploy-Test-Prop126-Excluded")
	cleanDER, _, _ := makeTestRootAndServerCert(t, "Keploy-Test-Clean-Admitted")

	// Dummy non-empty ASN.1 / FILETIME blobs for props 105 and 126.
	addCertWithPropToMachineRoot(t, prop105DER, 105, []byte{0x30, 0x00})
	addCertWithPropToMachineRoot(t, prop126DER, 126, []byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01})
	addCertToWindowsStore(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "ROOT", cleanDER)

	resetWinStoreCacheForTest()
	bundle, _ := loadSystemCABundle(zaptest.NewLogger(t))
	if bundleContainsDER(bundle, prop105DER) {
		t.Fatal("root carrying prop 105 (CERT_ROOT_PROGRAM_CHAIN_POLICIES) must be excluded")
	}
	if bundleContainsDER(bundle, prop126DER) {
		t.Fatal("root carrying prop 126 (CERT_NOT_BEFORE_FILETIME) must be excluded")
	}
	if !bundleContainsDER(bundle, cleanDER) {
		t.Fatal("clean LocalMachine\\Root cert without restriction props must be admitted")
	}
}

// TestWindowsStoreDisallowedExcludesInjectedMozillaRootWithoutDroppingConstraints
// places a test-generated sibling root in LocalMachine\Disallowed (never
// touching any real public root) and verifies that it is subtracted from the
// injected Mozilla set while the surviving constrained Mozilla root retains
// AddCertWithConstraint.
func TestWindowsStoreDisallowedExcludesInjectedMozillaRootWithoutDroppingConstraints(t *testing.T) {
	requireEphemeralGitHubWindowsElevated(t)
	isolateCertEnv(t)
	t.Setenv(envSSLCertFile, "")
	t.Setenv(envSSLCertDir, "")
	t.Cleanup(resetWinStoreCacheForTest)

	constrainedDER, constrainedKey, constrainedCert := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "Keploy-Test-NSS-Constrained"}
	})
	disallowedDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "Keploy-Test-NSS-Disallowed"}
	})
	addCertToWindowsStore(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "Disallowed", disallowedDER)

	origNSS := nssRoots
	nssRoots = func() iter.Seq[nssbundle.Root] {
		return func(yield func(nssbundle.Root) bool) {
			if !yield(nssbundle.Root{
				Certificate: constrainedDER,
				Constraint: func(chain []*x509.Certificate) error {
					if len(chain) > 0 && chain[0].Subject.CommonName == "blocked.test" {
						return errors.New("distrusted after cutoff")
					}
					return nil
				},
			}) {
				return
			}
			yield(nssbundle.Root{Certificate: disallowedDER})
		}
	}
	t.Cleanup(func() { nssRoots = origNSS })

	origFallback := embeddedFallbackRoots
	embeddedFallbackRoots = append(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: constrainedDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: disallowedDER})...,
	)
	t.Cleanup(func() { embeddedFallbackRoots = origFallback })

	resetWinStoreCacheForTest()
	logger := zaptest.NewLogger(t)
	bundle, _ := loadSystemCABundle(logger)
	if bundleContainsDER(bundle, disallowedDER) {
		t.Fatal("cert in LocalMachine\\Disallowed was not subtracted from NSS bundle")
	}
	if !bundleContainsDER(bundle, constrainedDER) {
		t.Fatal("surviving constrained NSS root missing from bundle")
	}

	pool, _ := trustBundlePool(logger, upstreamRootSourceKeployBundle)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	blockedTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(501),
		Subject:      pkix.Name{CommonName: "blocked.test"},
		DNSNames:     []string{"blocked.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	blockedDER, err := x509.CreateCertificate(rand.Reader, blockedTmpl, constrainedCert, &leafKey.PublicKey, constrainedKey)
	if err != nil {
		t.Fatal(err)
	}
	blockedCert, err := x509.ParseCertificate(blockedDER)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := blockedCert.Verify(x509.VerifyOptions{DNSName: "blocked.test", Roots: pool}); err == nil {
		t.Fatal("constrained Mozilla root lost its constraint when sibling was in LocalMachine\\Disallowed")
	}
}

// TestWindowsStoreEKUAndLegacyRoots verifies that a Code-Signing-only root in
// LocalMachine\Root is excluded by Windows' serverAuth chain check, while a
// ServerAuth root and a legacy SHA-1 self-signed corporate root are admitted.
func TestWindowsStoreEKUAndLegacyRoots(t *testing.T) {
	requireEphemeralGitHubWindowsElevated(t)
	isolateCertEnv(t)
	t.Setenv(envSSLCertFile, "")
	t.Setenv(envSSLCertDir, "")
	t.Cleanup(resetWinStoreCacheForTest)

	codeSignDER, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "Keploy-Test-CodeSign-Only"}
		c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}
	})
	serverAuthDER, _, _ := makeTestRootAndServerCert(t, "Keploy-Test-ServerAuth-Root")
	sha1DER := makeSHA1SelfSignedRoot(t, "Keploy-Test-SHA1-Corp-Root")

	addCertToWindowsStore(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "ROOT", codeSignDER)
	addCertToWindowsStore(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "ROOT", serverAuthDER)
	addCertToWindowsStore(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "ROOT", sha1DER)

	resetWinStoreCacheForTest()
	bundle, _ := loadSystemCABundle(zaptest.NewLogger(t))
	if bundleContainsDER(bundle, codeSignDER) {
		t.Fatal("Code-Signing-only root in LocalMachine\\Root must be excluded")
	}
	if !bundleContainsDER(bundle, serverAuthDER) {
		t.Fatal("ServerAuth root in LocalMachine\\Root must be admitted")
	}
	if !bundleContainsDER(bundle, sha1DER) {
		t.Fatal("legacy SHA-1 self-signed corporate root in LocalMachine\\Root must be admitted")
	}
}

// TestWindowsStoreRealRunnerBundleLoadsInJDKAndPython is a read-only check on
// the real Windows runner verifying that the produced bundle loads cleanly in
// both Python's OpenSSL (ssl.create_default_context) and the JDK (keytool
// -list on the generated JKS), and that zero AuthRoot CTL members entered W.
func TestWindowsStoreRealRunnerBundleLoadsInJDKAndPython(t *testing.T) {
	isolateCertEnv(t)
	t.Setenv(envSSLCertFile, "")
	t.Setenv(envSSLCertDir, "")
	resetWinStoreCacheForTest()
	t.Cleanup(resetWinStoreCacheForTest)

	logger := zaptest.NewLogger(t)
	bundle, _ := loadSystemCABundle(logger)
	if len(bundle) == 0 {
		t.Fatal("loadSystemCABundle returned empty bundle on Windows")
	}

	// Verify zero AuthRoot CTL entries were admitted via W.
	ctlSet, _ := readAuthRootCTL()
	snap := readWindowsStoreSnapshotUncached(logger, false)
	wOnly := buildWindowsTrustBundle(zap.NewNop(), nil, snap)
	forEachPEMCertificate(wOnly.pem, func(der []byte) {
		sha1Sum := sha1.Sum(der) //nolint:gosec // AuthRoot CTL indexes roots by SHA-1 thumbprint
		if ctlSet[sha1Sum] {
			t.Fatalf("AuthRoot CTL cert %x entered W", sha1Sum)
		}
	})

	tmpDir := t.TempDir()
	bundlePath := filepath.Join(tmpDir, "bundle.pem")
	if err := os.WriteFile(bundlePath, bundle, 0o644); err != nil {
		t.Fatal(err)
	}
	requireTools := os.Getenv("GITHUB_ACTIONS") == "true"

	if pyPath, err := exec.LookPath("python"); err != nil {
		if requireTools {
			t.Fatalf("GITHUB_ACTIONS=true requires python on PATH: %v", err)
		}
		t.Logf("skipping Python ssl.create_default_context check on host without python: %v", err)
	} else {
		// Detect Windows' Microsoft Store App Execution Alias stub
		// (%LOCALAPPDATA%\Microsoft\WindowsApps\python.exe -> exit 9009).
		probeOut, probeErr := exec.Command(pyPath, "-c", "import ssl").CombinedOutput()
		if probeErr != nil {
			var exitErr *exec.ExitError
			isStub := errors.As(probeErr, &exitErr) && exitErr.ExitCode() == 9009
			if requireTools || !isStub {
				t.Fatalf("python probe failed (%v): %s", probeErr, string(probeOut))
			}
			t.Logf("skipping Python half on stock Windows host with WindowsApps alias stub (exit 9009): %s", strings.TrimSpace(string(probeOut)))
		} else {
			pyOut, err := exec.Command(pyPath, "-c", fmt.Sprintf("import ssl; ctx = ssl.create_default_context(cafile=%q); print(ctx.cert_store_stats())", bundlePath)).CombinedOutput()
			if err != nil {
				t.Fatalf("Python ssl.create_default_context failed on Windows bundle (%v): %s", err, string(pyOut))
			}
		}
	}
	jksPath := filepath.Join(tmpDir, "keploy-truststore.jks")
	if err := setupJavaTrustStoreEnvAt(logger, testCACertPEM(), jksPath); err != nil {
		t.Fatalf("setupJavaTrustStoreEnvAt: %v", err)
	}
	if keytool, err := exec.LookPath("keytool"); err != nil {
		if requireTools {
			t.Fatalf("GITHUB_ACTIONS=true requires keytool on PATH: %v", err)
		}
		t.Logf("skipping JDK keytool check on host without keytool: %v", err)
	} else {
		ktOut, err := exec.Command(keytool, "-list", "-keystore", jksPath, "-storepass", "changeit").CombinedOutput()
		if err != nil {
			t.Fatalf("JDK keytool -list failed on generated JKS (%v): %s", err, string(ktOut))
		}
	}
}

// TestWindowsStoreExplicitSSLCertFileWins verifies that an operator's explicit
// SSL_CERT_FILE overrides the Windows store formula.
func TestWindowsStoreExplicitSSLCertFileWins(t *testing.T) {
	isolateCertEnv(t)
	envRootDER, _, _ := makeTestRootAndServerCert(t, "Keploy-Test-Explicit-Env-Root")
	envFile := filepath.Join(t.TempDir(), "operator.pem")
	if err := os.WriteFile(envFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: envRootDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envSSLCertFile, envFile)
	t.Setenv(envSSLCertDir, "")
	resetWinStoreCacheForTest()
	t.Cleanup(resetWinStoreCacheForTest)

	b := loadSystemCABundleFull(zaptest.NewLogger(t))
	if b.nssKept != nil {
		t.Fatal("expected nil nssKept when explicit SSL_CERT_FILE supplies bundle")
	}
	if !bundleContainsDER(b.pem, envRootDER) {
		t.Fatal("explicit SSL_CERT_FILE cert missing from bundle")
	}
	if pemCertCount(b.pem) != 1 {
		t.Fatalf("expected only explicit SSL_CERT_FILE cert (1), got %d", pemCertCount(b.pem))
	}
}

// TestWindowsStoreNonAdminReadOnlyOpen verifies that a non-admin restricted
// token (Administrators deny-only) can read LM\ROOT, CU\ROOT, and Disallowed
// read-only without error.
func TestWindowsStoreNonAdminReadOnlyOpen(t *testing.T) {
	if os.Getenv("KEPLOY_ROW_TOKEN_ELEVATED") != "1" {
		t.Skip("runs with KEPLOY_ROW_TOKEN_ELEVATED=1 to create a restricted non-admin token")
	}
	var self windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY, &self); err != nil {
		t.Fatalf("OpenProcessToken: %v", err)
	}
	defer func() { _ = self.Close() }()
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	deny := windows.SIDAndAttributes{Sid: admins}
	var restricted windows.Token
	r, _, e := windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken").Call(
		uintptr(self), 0x1, 1, uintptr(unsafe.Pointer(&deny)), 0, 0, 0, 0, uintptr(unsafe.Pointer(&restricted)))
	if r == 0 {
		t.Fatalf("CreateRestrictedToken: %v", e)
	}
	defer func() { _ = restricted.Close() }()
	var imp windows.Token
	if err := windows.DuplicateTokenEx(restricted, windows.TOKEN_IMPERSONATE|windows.TOKEN_QUERY, nil, windows.SecurityImpersonation, windows.TokenImpersonation, &imp); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = imp.Close() }()

	done := make(chan winStoreSnapshot, 1)
	errCh := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := windows.SetThreadToken(nil, imp); err != nil {
			errCh <- err
			return
		}
		snap := readWindowsStoreSnapshotUncached(zap.NewNop(), false)
		if err := windows.RevertToSelf(); err != nil {
			errCh <- err
			return
		}
		done <- snap
	}()
	select {
	case err := <-errCh:
		t.Fatal(err)
	case snap := <-done:
		if !snap.enabled || len(snap.candidates) == 0 {
			t.Fatalf("restricted non-admin token got empty Windows store snapshot (enabled=%v, candidates=%d)", snap.enabled, len(snap.candidates))
		}
	}
}

// TestWindowsStoreDisallowedStoreExcludesListedCert verifies that a root
// present in both LocalMachine\ROOT and LocalMachine\Disallowed is rejected by
// Windows' offline serverAuth chain check with an explicit-distrust / revoked
// status and excluded from W, and verifies parseAuthRootCTLBytes distinguishes
// absent vs unparseable CTL payloads.
func TestWindowsStoreDisallowedStoreExcludesListedCert(t *testing.T) {
	if _, state := parseAuthRootCTLBytes(nil); state != "absent" {
		t.Fatalf("parseAuthRootCTLBytes(nil) state = %q, want absent", state)
	}
	if _, state := parseAuthRootCTLBytes([]byte("not-a-valid-ctl")); state != "unparseable" {
		t.Fatalf("parseAuthRootCTLBytes(garbage) state = %q, want unparseable", state)
	}
	if state := winAuthRootCTLReadErrState(registry.ErrNotExist); state != "absent" {
		t.Fatalf("winAuthRootCTLReadErrState(registry.ErrNotExist) = %q, want absent", state)
	}
	if state := winAuthRootCTLReadErrState(windows.ERROR_ACCESS_DENIED); !strings.HasPrefix(state, "read_error=") {
		t.Fatalf("winAuthRootCTLReadErrState(ERROR_ACCESS_DENIED) = %q, want read_error=...", state)
	}

	requireEphemeralGitHubWindowsElevated(t)
	isolateCertEnv(t)
	t.Setenv(envSSLCertFile, "")
	t.Setenv(envSSLCertDir, "")
	t.Cleanup(resetWinStoreCacheForTest)

	revokedDER, _, _ := makeTestRootAndServerCert(t, "Keploy-Test-Disallowed-Store-Root")
	addCertToWindowsStore(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "ROOT", revokedDER)
	addCertToWindowsStore(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "Disallowed", revokedDER)

	const certTrustIsExplicitDistrust = 0x04000000
	errStatus, _, callErr := evalWindowsServerAuthRootAnchor(revokedDER)
	if callErr != nil {
		t.Fatalf("evalWindowsServerAuthRootAnchor returned unexpected error: %v", callErr)
	}
	if errStatus&certTrustIsExplicitDistrust == 0 {
		t.Fatalf("expected CERT_TRUST_IS_EXPLICIT_DISTRUST (0x%x) for cert in LocalMachine\\Disallowed, got chain errorStatus=0x%x",
			certTrustIsExplicitDistrust, errStatus)
	}

	resetWinStoreCacheForTest()
	bundle, _ := loadSystemCABundle(zaptest.NewLogger(t))
	if bundleContainsDER(bundle, revokedDER) {
		t.Fatal("root present in LocalMachine\\Disallowed must be excluded from bundle even when also in LocalMachine\\ROOT")
	}
}

// TestWindowsStoreSynthetic500CertsTiming measures BOTH real Windows store
// snapshot + chain latency on this host and a 500-certificate memory-store
// benchmark with real CertEnumCertificatesInStore + real CertGetCertificateChain
// calls for non-CTL roots.
func TestWindowsStoreSynthetic500CertsTiming(t *testing.T) {
	resetWinStoreCacheForTest()
	t.Cleanup(resetWinStoreCacheForTest)

	realStart := time.Now()
	realSnap := readWindowsStoreSnapshotUncached(zap.NewNop(), false)
	realBundle := buildWindowsTrustBundle(zap.NewNop(), embeddedFallbackRoots, realSnap)
	realElapsed := time.Since(realStart)
	t.Logf("REAL_HOST_SNAPSHOT_ELAPSED=%v storeReadMs=%d chainCalls=%d candidates=%d pemBytes=%d ctlState=%q",
		realElapsed, realSnap.elapsedMs, realSnap.chainCalls, len(realSnap.candidates), len(realBundle.pem), realSnap.ctlState)
	if realElapsed > 5*time.Second {
		t.Fatalf("real Windows store snapshot + bundle build took %v, expected < 5s", realElapsed)
	}

	// Build a real in-memory Windows cert store holding 500 certs (490 in a
	// synthetic AuthRoot CTL + 10 non-CTL roots evaluated through real
	// evalWindowsServerAuthRootAnchor chain calls).
	memStore, err := windows.CertOpenStore(windows.CERT_STORE_PROV_MEMORY, 0, 0, 0, 0)
	if err != nil {
		t.Fatalf("CertOpenStore(MEMORY): %v", err)
	}
	defer func() { _ = windows.CertCloseStore(memStore, 0) }()

	ctlSet := make(map[[20]byte]bool, 490)
	for i := range 500 {
		der, _, _ := makeCertWithOptions(t, func(c *x509.Certificate) {
			c.SerialNumber = big.NewInt(int64(10000 + i))
			c.Subject = pkix.Name{CommonName: fmt.Sprintf("Keploy-Timing-Cert-%03d", i)}
		})
		certCtx, err := windows.CertCreateCertificateContext(windows.X509_ASN_ENCODING|windows.PKCS_7_ASN_ENCODING, &der[0], uint32(len(der)))
		if err != nil {
			t.Fatal(err)
		}
		err = windows.CertAddCertificateContextToStore(memStore, certCtx, windows.CERT_STORE_ADD_ALWAYS, nil)
		_ = windows.CertFreeCertificateContext(certCtx)
		if err != nil {
			t.Fatal(err)
		}
		if i < 490 {
			ctlSet[sha1.Sum(der)] = true //nolint:gosec // AuthRoot CTL indexes by SHA-1
		}
	}

	start := time.Now()
	cands := make([]winStoreCandidate, 0, 500)
	chainCalls := 0
	for c, _ := windows.CertEnumCertificatesInStore(memStore, nil); c != nil; c, _ = windows.CertEnumCertificatesInStore(memStore, c) {
		der := append([]byte(nil), unsafe.Slice(c.EncodedCert, c.Length)...)
		inCTL := ctlSet[sha1.Sum(der)] //nolint:gosec // AuthRoot CTL indexes by SHA-1
		cand := winStoreCandidate{
			der:             der,
			storeName:       winStoreLocalMachineRoot,
			inAuthRootCTL:   inCTL,
			hasPublicMarker: inCTL,
		}
		if !inCTL {
			chainCalls++
			cand.chainErrorStatus, cand.anchor, cand.chainCallErr = evalWindowsServerAuthRootAnchor(der)
		}
		cands = append(cands, cand)
	}
	b := buildWindowsTrustBundle(zap.NewNop(), embeddedFallbackRoots, winStoreSnapshot{
		enabled:    true,
		candidates: cands,
		ctlState:   "entries=490 this_update=2026-11-07T04:01:09Z",
		chainCalls: chainCalls,
	})
	elapsed := time.Since(start)
	t.Logf("SYNTHETIC_500_CERTS_ELAPSED=%v chainCalls=%d pemBytes=%d", elapsed, chainCalls, len(b.pem))
	if chainCalls != 10 {
		t.Fatalf("expected 10 real CertGetCertificateChain calls for non-CTL roots, got %d", chainCalls)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("500-cert memory-store + chain benchmark took %v, expected < 5s", elapsed)
	}
}
