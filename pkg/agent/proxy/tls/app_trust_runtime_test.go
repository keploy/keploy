package tls

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	cryptotls "crypto/tls"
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

	"go.uber.org/zap"
)

func startPrivateCAHTTPSServer(t *testing.T, cn string) (caCert *x509.Certificate, caPEM []byte, url string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(ca): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(ca): %v", err)
	}
	caCert, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ParseCertificate(ca): %v", err)
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(leaf): %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano() + 7),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(leaf): %v", err)
	}
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	tlsCert, err := cryptotls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER}),
	)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "ok:"+cn)
	}))
	srv.TLS = &cryptotls.Config{Certificates: []cryptotls.Certificate{tlsCert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return caCert, caPEM, srv.URL
}

// TestTrustStoreMerge_RealJavaAndPythonPrivateCA runs real java and python3
// subprocesses against two real HTTPS servers (one signed by an app-private CA,
// one signed by Keploy's MITM CA) to verify that:
//   - Without KEPLOY_APP_TLS_DIR (replacing the app's store with agent roots +
//     Keploy CA), both Java and Python reject the private-CA server.
//   - With KEPLOY_APP_TLS_DIR carrying the app's JKS cacerts and PEM bundle,
//     setupSharedVolume's truststore.jks and ca.crt let both Java and Python
//     verify BOTH the private-CA server AND the Keploy-MITM-CA server.
func TestTrustStoreMerge_RealJavaAndPythonPrivateCA(t *testing.T) {
	required := os.Getenv("KEPLOY_TRUST_RUNTIME_TEST_REQUIRED") == "1"
	var javaBin string
	if required {
		var javaErr error
		javaBin, javaErr = exec.LookPath("java")
		if javaErr != nil {
			t.Fatalf("required runtime missing (java=%v)", javaErr)
		}
		if runtime.GOOS == "darwin" && javaBin == filepath.Join("/usr/bin", "java") {
			if out, err := exec.Command("/usr/libexec/java_home").CombinedOutput(); err != nil {
				t.Fatalf("required Java runtime missing on macOS stub (%v: %s)", err, strings.TrimSpace(string(out)))
			}
		}
	} else {
		javaBin = javaTool(t, "java")
	}
	pyBin, pyErr := exec.LookPath("python3")
	if pyErr != nil {
		if required {
			t.Fatalf("required runtime missing (python3=%v)", pyErr)
		}
		t.Skipf("skipping real runtime TLS check (python3=%v)", pyErr)
	}

	ResetCAReadyForTest()
	t.Cleanup(ResetCAReadyForTest)

	_, agentSysPEM, _ := makeTestCAAndLeaf(t, "Agent-Unrelated-Root")
	_, pyPrivPEM, pyPrivURL := startPrivateCAHTTPSServer(t, "App-Python-Private-CA")
	javaPrivCA, _, javaPrivURL := startPrivateCAHTTPSServer(t, "App-Java-Private-CA")
	keployCA, keployPEM, keployURL := startPrivateCAHTTPSServer(t, "Keploy-MITM-CA")

	origLoader := loadSystemCABundleFn
	loadSystemCABundleFn = func(*zap.Logger) caBundle {
		return caBundle{pem: agentSysPEM, source: "stub-agent-system"}
	}
	t.Cleanup(func() { loadSystemCABundleFn = origLoader })

	// 1. Baseline (without KEPLOY_APP_TLS_DIR): reproduces the replacement bug.
	t.Setenv(EnvAppTLSDir, "")
	unmergedDir := t.TempDir()
	st := &caState{certPEM: keployPEM, der: keployCA.Raw}
	if err := setupSharedVolume(context.Background(), zap.NewNop(), unmergedDir, st); err != nil {
		t.Fatalf("setupSharedVolume(unmerged): %v", err)
	}

	// 2. Fixed (with KEPLOY_APP_TLS_DIR holding distinct Java JKS + PEM roots).
	jksRaw := makeTestJKS(t, "changeit", javaPrivCA)
	extractedJavaPEM, ok := ExtractCertsFromKeystore(jksRaw, "changeit")
	if !ok {
		t.Fatal("ExtractCertsFromKeystore failed on test JKS")
	}
	appDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(appDir, AppCAPEMFile), pyPrivPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, AppJavaCAPEMFile), extractedJavaPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAppTLSDir, appDir)
	ResetCAReadyForTest()
	mergedDir := t.TempDir()
	if err := setupSharedVolume(context.Background(), zap.NewNop(), mergedDir, st); err != nil {
		t.Fatalf("setupSharedVolume(merged): %v", err)
	}

	// Real Java client probe (single-file source launch, JDK 11+).
	javaSrc := filepath.Join(t.TempDir(), "TlsProbe.java")
	const probeCode = `import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.time.Duration;

public class TlsProbe {
    public static void main(String[] args) throws Exception {
        HttpClient client = HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(10)).build();
        HttpRequest req = HttpRequest.newBuilder(URI.create(args[0])).timeout(Duration.ofSeconds(10)).GET().build();
        HttpResponse<String> resp = client.send(req, HttpResponse.BodyHandlers.ofString());
        System.out.println(resp.statusCode() + " " + resp.body().trim());
        if (resp.statusCode() != 200) System.exit(2);
    }
}
`
	if err := os.WriteFile(javaSrc, []byte(probeCode), 0o644); err != nil {
		t.Fatal(err)
	}
	runJava := func(jksPath, targetURL string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, javaBin, javaSrc, targetURL)
		cmd.Env = append(os.Environ(),
			fmt.Sprintf("JAVA_TOOL_OPTIONS=-Djavax.net.ssl.trustStore=%s -Djavax.net.ssl.trustStorePassword=changeit", jksPath),
		)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// Negative control: unmerged truststore.jks rejects App-Java-Private-CA.
	if out, err := runJava(filepath.Join(unmergedDir, "truststore.jks"), javaPrivURL); err == nil {
		t.Fatalf("Java unmerged control unexpectedly trusted private CA: %s", out)
	} else if !strings.Contains(out, "PKIX") && !strings.Contains(out, "ValidatorException") && !strings.Contains(out, "CertPath") {
		t.Fatalf("Java unmerged control failed for unexpected reason (%v): %s", err, out)
	}

	// Fixed: merged truststore.jks trusts BOTH App-Java-Private-CA and Keploy-MITM-CA.
	for name, u := range map[string]string{"java-private-ca": javaPrivURL, "keploy-ca": keployURL} {
		out, err := runJava(filepath.Join(mergedDir, "truststore.jks"), u)
		if err != nil {
			t.Fatalf("Java merged truststore failed against %s (%v): %s", name, err, out)
		}
	}

	// Real Python client probe: exercises requests when installed, plus stdlib urllib+ssl.
	const pyProbe = `import os, ssl, sys, urllib.request
url = sys.argv[1]
try:
    import requests
    r = requests.get(url, timeout=10)
    r.raise_for_status()
    print("requests:", r.status_code, r.text.strip())
except ImportError:
    pass
ctx = ssl.create_default_context()
with urllib.request.urlopen(url, context=ctx, timeout=10) as resp:
    body = resp.read().decode().strip()
    print("urllib:", resp.status, body)
`
	runPython := func(caPath, targetURL string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, pyBin, "-c", pyProbe, targetURL)
		cmd.Env = append(os.Environ(),
			"SSL_CERT_FILE="+caPath,
			"REQUESTS_CA_BUNDLE="+caPath,
		)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// Negative control: unmerged ca.crt rejects App-Python-Private-CA.
	if out, err := runPython(filepath.Join(unmergedDir, "ca.crt"), pyPrivURL); err == nil {
		t.Fatalf("Python unmerged control unexpectedly trusted private CA: %s", out)
	} else if !strings.Contains(out, "CERTIFICATE_VERIFY_FAILED") && !strings.Contains(out, "SSLCertVerificationError") {
		t.Fatalf("Python unmerged control failed for unexpected reason (%v): %s", err, out)
	}

	// Fixed: merged ca.crt trusts BOTH App-Python-Private-CA and Keploy-MITM-CA.
	for name, u := range map[string]string{"python-private-ca": pyPrivURL, "keploy-ca": keployURL} {
		out, err := runPython(filepath.Join(mergedDir, "ca.crt"), u)
		if err != nil {
			t.Fatalf("Python merged ca.crt failed against %s (%v): %s", name, err, out)
		}
	}
}
