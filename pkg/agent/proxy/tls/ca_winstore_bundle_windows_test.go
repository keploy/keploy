//go:build windows

package tls

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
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

	"go.uber.org/zap/zaptest"
	"golang.org/x/sys/windows"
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

	rootDER, _, serverCert := makeTestRootAndServerCert(t, "Keploy-Test-Corp-Root-LM")
	addCertToWindowsStore(t, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE, "ROOT", rootDER)

	logger := zaptest.NewLogger(t)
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

// TestWindowsStoreGPOEnterpriseAndPerUserGPORootsAdmitted verifies that roots
// deployed through Group Policy (LocalMachine and CurrentUser) and Active
// Directory Enterprise physical stores are admitted through the logical ROOT
// system stores.
func TestWindowsStoreGPOEnterpriseAndPerUserGPORootsAdmitted(t *testing.T) {
	requireEphemeralGitHubWindowsElevated(t)
	for _, tc := range []struct {
		name     string
		location uint32
	}{
		{name: "LM_GROUP_POLICY", location: windows.CERT_SYSTEM_STORE_LOCAL_MACHINE_GROUP_POLICY},
		{name: "LM_ENTERPRISE", location: windows.CERT_SYSTEM_STORE_LOCAL_MACHINE_ENTERPRISE},
		{name: "CU_GROUP_POLICY", location: windows.CERT_SYSTEM_STORE_CURRENT_USER_GROUP_POLICY},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCertEnv(t)
			t.Setenv(envSSLCertFile, "")
			t.Setenv(envSSLCertDir, "")

			rootDER, _, _ := makeTestRootAndServerCert(t, "Keploy-Test-"+tc.name)
			addCertToWindowsStore(t, tc.location, "ROOT", rootDER)

			bundle, source := loadSystemCABundle(zaptest.NewLogger(t))
			if !bundleContainsDER(bundle, rootDER) {
				t.Fatalf("loadSystemCABundle (source=%q) missing root installed in %s\\ROOT", source, tc.name)
			}
		})
	}
}

// TestWindowsStoreDotnetDevCertsTrusted exercises real `dotnet dev-certs https
// --trust` on an ephemeral GitHub-hosted Windows runner and verifies the
// resulting self-signed CA:FALSE developer certificate is admitted into the
// bundle and trusted by both Go and Python TLS clients.
func TestWindowsStoreDotnetDevCertsTrusted(t *testing.T) {
	requireEphemeralGitHubWindowsElevated(t)
	dotnetPath, err := exec.LookPath("dotnet")
	if err != nil {
		t.Fatalf("dotnet CLI not found on GitHub-hosted Windows runner: %v", err)
	}
	isolateCertEnv(t)
	t.Setenv(envSSLCertFile, "")
	t.Setenv(envSSLCertDir, "")

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, dotnetPath, "dev-certs", "https", "--clean").Run()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	trustCmd := exec.CommandContext(ctx, dotnetPath, "dev-certs", "https", "--trust")
	trustCmd.Stdin = nil
	out, err := trustCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("dotnet dev-certs https --trust failed (err=%v): %s", err, string(out))
	}

	tmpDir := t.TempDir()
	devCertPath := filepath.Join(tmpDir, "devcert.crt")
	devKeyPath := filepath.Join(tmpDir, "devcert.key")
	exportCmd := exec.CommandContext(ctx, dotnetPath, "dev-certs", "https", "-ep", devCertPath, "--format", "PEM", "--no-password")
	if expOut, err := exportCmd.CombinedOutput(); err != nil {
		t.Fatalf("dotnet dev-certs https export failed (%v): %s", err, string(expOut))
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

	logger := zaptest.NewLogger(t)
	bundle, source := loadSystemCABundle(logger)
	if !bundleContainsDER(bundle, devDER) {
		t.Fatalf("loadSystemCABundle (source=%q) missing dotnet dev-certs https --trust certificate", source)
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

	if pyPath, err := exec.LookPath("python"); err == nil {
		pyScript := fmt.Sprintf("import ssl, urllib.request; ctx = ssl.create_default_context(cafile=%q); print(urllib.request.urlopen(%q, context=ctx, timeout=10).read().decode())", bundleFile, localhostURL)
		pyOut, err := exec.CommandContext(ctx, pyPath, "-c", pyScript).CombinedOutput()
		if err != nil || !strings.Contains(string(pyOut), "dotnet-ok") {
			t.Fatalf("Python TLS client failed against dotnet dev-cert server (err=%v): %s", err, string(pyOut))
		}
	}
}
