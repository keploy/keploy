package tls

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pavlo-v-chernykh/keystore-go/v4"
	"go.uber.org/zap"
)

func makeTestCAAndLeaf(t *testing.T, cn string) (caCert *x509.Certificate, caPEM []byte, leafCert *x509.Certificate) {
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
		SerialNumber: big.NewInt(time.Now().UnixNano() + 1),
		Subject:      pkix.Name{CommonName: "svc.internal"},
		DNSNames:     []string{"svc.internal"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(leaf): %v", err)
	}
	leafCert, err = x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatalf("ParseCertificate(leaf): %v", err)
	}
	return caCert, caPEM, leafCert
}

func makeTestJKS(t *testing.T, password string, certs ...*x509.Certificate) []byte {
	t.Helper()
	ks := keystore.New()
	for i, c := range certs {
		err := ks.SetTrustedCertificateEntry(
			"alias-"+c.Subject.CommonName+"-"+string(rune('0'+i)),
			keystore.TrustedCertificateEntry{
				CreationTime: time.Now(),
				Certificate:  keystore.Certificate{Type: "X509", Content: c.Raw},
			},
		)
		if err != nil {
			t.Fatalf("SetTrustedCertificateEntry: %v", err)
		}
	}
	var buf bytes.Buffer
	if err := ks.Store(&buf, []byte(password)); err != nil {
		t.Fatalf("ks.Store: %v", err)
	}
	return buf.Bytes()
}

func makePasswordlessPKCS12(t *testing.T, certs ...*x509.Certificate) []byte {
	t.Helper()
	var bags []pkcs12SafeBag
	for _, c := range certs {
		oct, err := asn1.Marshal(c.Raw)
		if err != nil {
			t.Fatalf("marshal cert DER: %v", err)
		}
		cbBytes, err := asn1.Marshal(pkcs12CertBag{
			CertID:    oidPKCS12X509CertBag,
			CertValue: asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: oct},
		})
		if err != nil {
			t.Fatalf("marshal certBag: %v", err)
		}
		// Include realistic PKCS12 BagAttrs SET (as JDK 18+ cacerts ship) and optional MacData.
		attrBytes, err := asn1.Marshal(struct {
			OID asn1.ObjectIdentifier
			Val asn1.RawValue `asn1:"set"`
		}{
			OID: asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 20},
			Val: asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSet, IsCompound: true, Bytes: []byte{0x1e, 0x02, 0x00, 'a'}},
		})
		if err != nil {
			t.Fatalf("marshal bagAttr: %v", err)
		}
		bags = append(bags, pkcs12SafeBag{
			BagID:    oidPKCS12CertBag,
			BagValue: asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: cbBytes},
			BagAttrs: asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSet, IsCompound: true, Bytes: attrBytes},
		})
	}
	safeBytes, err := asn1.Marshal(bags)
	if err != nil {
		t.Fatalf("marshal safeBags: %v", err)
	}
	safeOct, err := asn1.Marshal(safeBytes)
	if err != nil {
		t.Fatalf("marshal safeOct: %v", err)
	}
	cisBytes, err := asn1.Marshal([]pkcs7ContentInfo{{
		ContentType: oidPKCS7Data,
		Content:     asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: safeOct},
	}})
	if err != nil {
		t.Fatalf("marshal contentInfos: %v", err)
	}
	authSafeOct, err := asn1.Marshal(cisBytes)
	if err != nil {
		t.Fatalf("marshal authSafeOct: %v", err)
	}
	macBytes, err := asn1.Marshal(struct{ Digest []byte }{Digest: []byte{1, 2, 3, 4}})
	if err != nil {
		t.Fatalf("marshal macData: %v", err)
	}
	pfxBytes, err := asn1.Marshal(pkcs12PFX{
		Version: 3,
		AuthSafe: pkcs7ContentInfo{
			ContentType: oidPKCS7Data,
			Content:     asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: authSafeOct},
		},
		MacData: asn1.RawValue{FullBytes: macBytes},
	})
	if err != nil {
		t.Fatalf("marshal PFX: %v", err)
	}
	return pfxBytes
}

func assertPEMTrusts(t *testing.T, label string, pemData []byte, leaf *x509.Certificate) {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemData) {
		t.Fatalf("%s: AppendCertsFromPEM returned false", label)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "svc.internal", Roots: pool}); err != nil {
		t.Fatalf("%s: leaf verification failed: %v", label, err)
	}
}

func assertPEMRejects(t *testing.T, label string, pemData []byte, leaf *x509.Certificate) {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pemData)
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "svc.internal", Roots: pool}); err == nil {
		t.Fatalf("%s: unexpectedly verified leaf cert", label)
	}
}

func TestExtractCertsFromKeystore_JKS_PKCS12_PEM(t *testing.T) {
	ca1, ca1PEM, leaf1 := makeTestCAAndLeaf(t, "Private-CA-JKS")
	ca2, _, leaf2 := makeTestCAAndLeaf(t, "Private-CA-P12")

	t.Run("jks_custom_password", func(t *testing.T) {
		raw := makeTestJKS(t, "secret123", ca1, ca1) // duplicate entry must deduplicate
		got, ok := ExtractCertsFromKeystore(raw, "secret123")
		if !ok {
			t.Fatal("ExtractCertsFromKeystore(JKS) returned ok=false")
		}
		assertPEMTrusts(t, "jks", got, leaf1)
		if bytes.Count(got, []byte("BEGIN CERTIFICATE")) != 1 {
			t.Fatalf("expected 1 deduplicated cert, got %d", bytes.Count(got, []byte("BEGIN CERTIFICATE")))
		}
	})

	t.Run("passwordless_pkcs12", func(t *testing.T) {
		raw := makePasswordlessPKCS12(t, ca2, ca1)
		got, ok := ExtractCertsFromKeystore(raw, "changeit")
		if !ok {
			t.Fatal("ExtractCertsFromKeystore(PKCS12) returned ok=false")
		}
		assertPEMTrusts(t, "p12-ca2", got, leaf2)
		assertPEMTrusts(t, "p12-ca1", got, leaf1)
	})

	t.Run("pem_fallback", func(t *testing.T) {
		got, ok := ExtractCertsFromKeystore(ca1PEM, "changeit")
		if !ok {
			t.Fatal("ExtractCertsFromKeystore(PEM) returned ok=false")
		}
		assertPEMTrusts(t, "pem", got, leaf1)
	})

	t.Run("malformed_and_truncated_inputs", func(t *testing.T) {
		for name, raw := range map[string][]byte{
			"empty":           nil,
			"garbage":         []byte("not a keystore or pem"),
			"truncated_jks":   makeTestJKS(t, "changeit", ca1)[:16],
			"truncated_p12":   makePasswordlessPKCS12(t, ca1)[:16],
			"invalid_pem_der": []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"),
		} {
			if got, ok := ExtractCertsFromKeystore(raw, "changeit"); ok || len(got) != 0 {
				t.Fatalf("%s: ExtractCertsFromKeystore returned ok=%v len=%d, want false/0", name, ok, len(got))
			}
		}
	})
}

func TestSetupSharedVolume_MergesAppTrustBundlesAndKeployCA(t *testing.T) {
	ResetCAReadyForTest()
	t.Cleanup(ResetCAReadyForTest)

	agentSysCA, agentSysPEM, agentSysLeaf := makeTestCAAndLeaf(t, "Agent-System-Root")
	_ = agentSysCA
	keployCA, keployPEM, keployLeaf := makeTestCAAndLeaf(t, "Keploy-MITM-CA")
	appPemCA, appPemBytes, appPemLeaf := makeTestCAAndLeaf(t, "App-Python-Private-CA")
	_ = appPemCA
	appJavaCA, appJavaBytes, appJavaLeaf := makeTestCAAndLeaf(t, "App-Java-Private-CA")
	_ = appJavaCA
	appNodeCA, appNodeBytes, appNodeLeaf := makeTestCAAndLeaf(t, "App-Node-Private-CA")
	_ = appNodeCA

	origLoader := loadSystemCABundleFn
	loadSystemCABundleFn = func(*zap.Logger) caBundle {
		return caBundle{pem: agentSysPEM, source: "stub-agent-system"}
	}
	t.Cleanup(func() { loadSystemCABundleFn = origLoader })

	appDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(appDir, AppCAPEMFile), appPemBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, AppJavaCAPEMFile), appJavaBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, AppNodeCAPEMFile), appNodeBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAppTLSDir, appDir)

	exportDir := t.TempDir()
	st := &caState{certPEM: keployPEM, der: keployCA.Raw}
	if err := setupSharedVolume(context.Background(), zap.NewNop(), exportDir, st); err != nil {
		t.Fatalf("setupSharedVolume: %v", err)
	}

	// 1. ca.crt merges app PEM roots + agent/operator system roots + Keploy CA.
	caCrt, err := os.ReadFile(filepath.Join(exportDir, "ca.crt"))
	if err != nil {
		t.Fatalf("read ca.crt: %v", err)
	}
	assertPEMTrusts(t, "ca.crt app-pem", caCrt, appPemLeaf)
	assertPEMTrusts(t, "ca.crt agent system/operator roots preserved", caCrt, agentSysLeaf)
	assertPEMTrusts(t, "ca.crt keploy", caCrt, keployLeaf)

	// 2. truststore.jks merges app Java roots + agent/operator system roots + Keploy CA (with keploy-root alias).
	jksBytes, err := os.ReadFile(filepath.Join(exportDir, "truststore.jks"))
	if err != nil {
		t.Fatalf("read truststore.jks: %v", err)
	}
	jksPEM, ok := ExtractCertsFromKeystore(jksBytes, "changeit")
	if !ok {
		t.Fatal("failed to read generated truststore.jks")
	}
	assertPEMTrusts(t, "truststore.jks app-java", jksPEM, appJavaLeaf)
	assertPEMTrusts(t, "truststore.jks agent system/operator roots preserved", jksPEM, agentSysLeaf)
	assertPEMTrusts(t, "truststore.jks keploy", jksPEM, keployLeaf)
	if der, read := jdkKeystoreAliasCert(filepath.Join(exportDir, "truststore.jks"), "changeit", "keploy-root"); !read || !bytes.Equal(der, keployCA.Raw) {
		t.Fatalf("truststore.jks keploy-root alias mismatch (read=%v)", read)
	}

	// 3. node-extra-ca.crt merges app NODE_EXTRA_CA_CERTS + Keploy CA.
	nodeCrt, err := os.ReadFile(filepath.Join(exportDir, NodeExtraCAFile))
	if err != nil {
		t.Fatalf("read node-extra-ca.crt: %v", err)
	}
	assertPEMTrusts(t, "node-extra-ca app-node", nodeCrt, appNodeLeaf)
	assertPEMTrusts(t, "node-extra-ca keploy", nodeCrt, keployLeaf)

	// 4. keploy-ca.crt contains only Keploy's CA.
	keployOnly, err := os.ReadFile(filepath.Join(exportDir, "keploy-ca.crt"))
	if err != nil {
		t.Fatalf("read keploy-ca.crt: %v", err)
	}
	assertPEMTrusts(t, "keploy-ca.crt keploy", keployOnly, keployLeaf)
	assertPEMRejects(t, "keploy-ca.crt excludes app-pem", keployOnly, appPemLeaf)
}

func TestSetupSharedVolume_FallbackWithoutAppTLSDir(t *testing.T) {
	ResetCAReadyForTest()
	t.Cleanup(ResetCAReadyForTest)

	_, agentSysPEM, agentSysLeaf := makeTestCAAndLeaf(t, "Agent-System-Root")
	keployCA, keployPEM, keployLeaf := makeTestCAAndLeaf(t, "Keploy-MITM-CA")

	origLoader := loadSystemCABundleFn
	loadSystemCABundleFn = func(*zap.Logger) caBundle {
		return caBundle{pem: agentSysPEM, source: "stub-agent-system"}
	}
	t.Cleanup(func() { loadSystemCABundleFn = origLoader })

	t.Setenv(EnvAppTLSDir, "")
	exportDir := t.TempDir()
	st := &caState{certPEM: keployPEM, der: keployCA.Raw}
	if err := setupSharedVolume(context.Background(), zap.NewNop(), exportDir, st); err != nil {
		t.Fatalf("setupSharedVolume: %v", err)
	}

	caCrt, err := os.ReadFile(filepath.Join(exportDir, "ca.crt"))
	if err != nil {
		t.Fatalf("read ca.crt: %v", err)
	}
	assertPEMTrusts(t, "fallback ca.crt system", caCrt, agentSysLeaf)
	assertPEMTrusts(t, "fallback ca.crt keploy", caCrt, keployLeaf)

	jksBytes, err := os.ReadFile(filepath.Join(exportDir, "truststore.jks"))
	if err != nil {
		t.Fatalf("read truststore.jks: %v", err)
	}
	jksPEM, ok := ExtractCertsFromKeystore(jksBytes, "changeit")
	if !ok {
		t.Fatal("failed to read fallback truststore.jks")
	}
	assertPEMTrusts(t, "fallback jks system", jksPEM, agentSysLeaf)
	assertPEMTrusts(t, "fallback jks keploy", jksPEM, keployLeaf)
}

func TestSetupJavaTrustStoreEnvAt_PreservesLocalJDKCacerts(t *testing.T) {
	_, agentSysPEM, agentSysLeaf := makeTestCAAndLeaf(t, "Host-System-Root")
	jdkPrivCA, _, jdkPrivLeaf := makeTestCAAndLeaf(t, "Local-JDK-Private-CA")
	_, keployPEM, keployLeaf := makeTestCAAndLeaf(t, "Keploy-MITM-CA")

	origLoader := loadSystemCABundleFn
	loadSystemCABundleFn = func(*zap.Logger) caBundle {
		return caBundle{pem: agentSysPEM, source: "stub-host-system"}
	}
	t.Cleanup(func() { loadSystemCABundleFn = origLoader })

	fakeJDK := t.TempDir()
	cacertsDir := filepath.Join(fakeJDK, "lib", "security")
	if err := os.MkdirAll(cacertsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacertsDir, "cacerts"), makeTestJKS(t, "changeit", jdkPrivCA), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAVA_HOME", fakeJDK)
	t.Setenv(EnvJavaToolOptions, "")

	jksOut := filepath.Join(t.TempDir(), "merged.jks")
	if err := setupJavaTrustStoreEnvAt(zap.NewNop(), keployPEM, jksOut); err != nil {
		t.Fatalf("setupJavaTrustStoreEnvAt: %v", err)
	}
	raw, err := os.ReadFile(jksOut)
	if err != nil {
		t.Fatalf("read merged.jks: %v", err)
	}
	pemOut, ok := ExtractCertsFromKeystore(raw, "changeit")
	if !ok {
		t.Fatal("failed to extract certs from merged.jks")
	}
	assertPEMTrusts(t, "native jks private-jdk-ca", pemOut, jdkPrivLeaf)
	assertPEMTrusts(t, "native jks system-root", pemOut, agentSysLeaf)
	assertPEMTrusts(t, "native jks keploy-ca", pemOut, keployLeaf)
}

func TestDefaultJDKCacertsPaths_ExcludesUnixPathsOnWindows(t *testing.T) {
	if got := defaultJDKCacertsPaths("windows"); len(got) != 0 {
		t.Fatalf("defaultJDKCacertsPaths(windows) = %v, want empty (leading-slash Unix paths resolve to drive root on Windows)", got)
	}
	if got := defaultJDKCacertsPaths("linux"); len(got) == 0 {
		t.Fatal("defaultJDKCacertsPaths(linux) = empty, want Unix cacerts defaults")
	}
}

func TestFilterExternalTrustBundles_StripsStaleKeployAndKeepsNegativeSerial(t *testing.T) {
	_, appPEM, appLeaf := makeTestCAAndLeaf(t, "App-Corp-Root")
	_, staleKeployPEM, staleKeployLeaf := makeTestCAAndLeaf(t, caCNPrefix+" stale-run-1234")
	negSerialPEM := negativeSerialCertPEM(t)

	// DeduplicatePEMBundles keeps negative-serial legacy roots (e.g. macOS).
	dedup := DeduplicatePEMBundles(appPEM, negSerialPEM, negSerialPEM)
	if bytes.Count(dedup, []byte("BEGIN CERTIFICATE")) != 2 {
		t.Fatalf("DeduplicatePEMBundles expected 2 certs (app + negative serial), got %d", bytes.Count(dedup, []byte("BEGIN CERTIFICATE")))
	}

	// filterExternalTrustBundles strips retired static Keploy CA and stale per-run
	// Keploy MITM CAs while keeping app roots and negative-serial legacy roots.
	filtered := filterExternalTrustBundles(appPEM, staleKeployPEM, []byte(legacyCACertPEM), negSerialPEM)
	assertPEMTrusts(t, "filtered keeps app root", filtered, appLeaf)
	assertPEMRejects(t, "filtered strips stale Keploy MITM CA", filtered, staleKeployLeaf)
	if bytes.Count(filtered, []byte("BEGIN CERTIFICATE")) != 2 {
		t.Fatalf("filterExternalTrustBundles expected 2 certs (app + negative serial), got %d", bytes.Count(filtered, []byte("BEGIN CERTIFICATE")))
	}
}

func TestSetupSharedVolume_PartialBindMountPreservesPublicRootsAndStripsStaleKeploy(t *testing.T) {
	ResetCAReadyForTest()
	t.Cleanup(ResetCAReadyForTest)

	_, publicRootPEM, publicLeaf := makeTestCAAndLeaf(t, "Public-Root-CA")
	_, bindPrivPEM, bindPrivLeaf := makeTestCAAndLeaf(t, "Bind-Mounted-SSL-Cert-Dir-CA")
	_, staleKeployPEM, staleKeployLeaf := makeTestCAAndLeaf(t, caCNPrefix+" old-run")
	keployCA, keployPEM, keployLeaf := makeTestCAAndLeaf(t, "Keploy-Current-CA")

	origLoader := loadSystemCABundleFn
	loadSystemCABundleFn = func(*zap.Logger) caBundle {
		return caBundle{pem: publicRootPEM, source: "stub-agent-public"}
	}
	t.Cleanup(func() { loadSystemCABundleFn = origLoader })

	// Simulate an unbuilt image with only an additive bind-mounted SSL_CERT_DIR
	// (plus a stale Keploy CA that must be stripped).
	appDir := t.TempDir()
	combined := append(append([]byte{}, bindPrivPEM...), staleKeployPEM...)
	if err := os.WriteFile(filepath.Join(appDir, AppCAPEMFile), combined, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAppTLSDir, appDir)

	exportDir := t.TempDir()
	st := &caState{certPEM: keployPEM, der: keployCA.Raw}
	if err := setupSharedVolume(context.Background(), zap.NewNop(), exportDir, st); err != nil {
		t.Fatalf("setupSharedVolume: %v", err)
	}
	caCrt, err := os.ReadFile(filepath.Join(exportDir, "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	assertPEMTrusts(t, "partial bind-mount keeps private CA", caCrt, bindPrivLeaf)
	assertPEMTrusts(t, "partial bind-mount preserves public roots", caCrt, publicLeaf)
	assertPEMTrusts(t, "partial bind-mount includes current Keploy CA", caCrt, keployLeaf)
	assertPEMRejects(t, "partial bind-mount strips stale Keploy CA", caCrt, staleKeployLeaf)
}
