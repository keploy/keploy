package tls

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
)

func testSelfSignedCAPEM(t *testing.T) []byte {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "keploy-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestSetupCaCertEnvWithOptionsSkipJavaTrustStore(t *testing.T) {
	t.Setenv("NODE_EXTRA_CA_CERTS", "")
	t.Setenv("SSL_CERT_FILE", "")
	t.Setenv("REQUESTS_CA_BUNDLE", "")
	t.Setenv("CARGO_HTTP_CAINFO", "")
	t.Setenv(EnvJavaToolOptions, "-javaagent:/tmp/keploy-jsse-agent.jar")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pemBytes := testSelfSignedCAPEM(t)
	if err := SetupCaCertEnvWithOptions(ctx, zap.NewNop(), pemBytes, CAEnvOptions{SkipJavaTrustStore: true}); err != nil {
		t.Fatalf("SetupCaCertEnvWithOptions failed: %v", err)
	}

	for _, envVar := range []string{"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CARGO_HTTP_CAINFO"} {
		val := os.Getenv(envVar)
		if val == "" {
			t.Fatalf("%s was not set", envVar)
		}
		if _, err := os.Stat(val); err != nil {
			t.Fatalf("%s=%q does not exist: %v", envVar, val, err)
		}
	}

	// JAVA_TOOL_OPTIONS must stay completely untouched and no JKS file written.
	if got := os.Getenv(EnvJavaToolOptions); got != "-javaagent:/tmp/keploy-jsse-agent.jar" {
		t.Fatalf("%s = %q, want unchanged -javaagent value", EnvJavaToolOptions, got)
	}
	runDir := filepath.Dir(os.Getenv("NODE_EXTRA_CA_CERTS"))
	if _, err := os.Stat(filepath.Join(runDir, runJavaTrustStoreFile)); !os.IsNotExist(err) {
		t.Fatalf("unexpected Java truststore file created in %s when SkipJavaTrustStore=true (err=%v)", runDir, err)
	}
}
