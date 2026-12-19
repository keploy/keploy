package docker

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pavlo-v-chernykh/keystore-go/v4"
	"go.keploy.io/server/v3/config"
	pTls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

func makeTestCertPEMAndDER(t *testing.T, cn string) ([]byte, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), cert
}

func makeTestJKSBytes(t *testing.T, pass string, certs ...*x509.Certificate) []byte {
	t.Helper()
	ks := keystore.New()
	for _, c := range certs {
		if err := ks.SetTrustedCertificateEntry(c.Subject.CommonName, keystore.TrustedCertificateEntry{
			CreationTime: time.Now(),
			Certificate:  keystore.Certificate{Type: "X509", Content: c.Raw},
		}); err != nil {
			t.Fatalf("SetTrustedCertificateEntry: %v", err)
		}
	}
	var buf bytes.Buffer
	if err := ks.Store(&buf, []byte(pass)); err != nil {
		t.Fatalf("ks.Store: %v", err)
	}
	return buf.Bytes()
}

type mapFileReader struct {
	files map[string][]byte
	dirs  map[string][][]byte
}

func (m *mapFileReader) ReadFile(p string) ([]byte, bool) {
	b, ok := m.files[p]
	return b, ok
}

func (m *mapFileReader) ReadDirFiles(d string) ([][]byte, bool) {
	b, ok := m.dirs[d]
	return b, ok && len(b) > 0
}

func TestModifyComposeForAgent_SkipTLSTrustEnv_NoMITM(t *testing.T) {
	t.Setenv(token.InsecureNoAuthEnv, "true")

	composeYAML := `services:
  app:
    image: example/java-app:1
    environment:
      SSL_CERT_FILE: /app/corp-ca.pem
      REQUESTS_CA_BUNDLE: /app/corp-ca.pem
      JAVA_TOOL_OPTIONS: -Xmx512m
`
	cases := []struct {
		name string
		opts models.SetupOptions
		hook func(string) bool
	}{
		{
			name: "SkipTLSTrustEnv option",
			opts: models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD, SkipTLSTrustEnv: true},
		},
		{
			name: "GlobalPassthrough option",
			opts: models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD, GlobalPassthrough: true},
		},
		{
			name: "ComposeSkipTLSTrustEnv hook",
			opts: models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD},
			hook: func(name string) bool { return name == "app" },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := ComposeSkipTLSTrustEnv
			ComposeSkipTLSTrustEnv = tc.hook
			t.Cleanup(func() { ComposeSkipTLSTrustEnv = orig })

			var compose Compose
			if err := yaml.Unmarshal([]byte(composeYAML), &compose); err != nil {
				t.Fatalf("yaml.Unmarshal: %v", err)
			}
			idc := &Impl{logger: zap.NewNop(), conf: config.New()}
			if err := idc.ModifyComposeForAgent(&compose, tc.opts, "app"); err != nil {
				t.Fatalf("ModifyComposeForAgent: %v", err)
			}
			t.Cleanup(compose.CleanupAppTLSDir)

			appNode, _, err := idc.findServiceNodeAndName(&compose, "app")
			if err != nil {
				t.Fatalf("find app: %v", err)
			}
			env := extractServiceEnvMap(appNode)
			if env["SSL_CERT_FILE"] != "/app/corp-ca.pem" {
				t.Fatalf("SSL_CERT_FILE = %q, want app original untouched", env["SSL_CERT_FILE"])
			}
			if env["REQUESTS_CA_BUNDLE"] != "/app/corp-ca.pem" {
				t.Fatalf("REQUESTS_CA_BUNDLE = %q, want app original untouched", env["REQUESTS_CA_BUNDLE"])
			}
			if strings.Contains(env["JAVA_TOOL_OPTIONS"], "-Djavax.net.ssl.trustStore=") {
				t.Fatalf("JAVA_TOOL_OPTIONS unexpectedly injected trustStore: %q", env["JAVA_TOOL_OPTIONS"])
			}
			if env["JAVA_TOOL_OPTIONS"] != "-Xmx512m" {
				t.Fatalf("JAVA_TOOL_OPTIONS = %q, want -Xmx512m", env["JAVA_TOOL_OPTIONS"])
			}
			for _, forbidden := range []string{"NODE_EXTRA_CA_CERTS", "CARGO_HTTP_CAINFO"} {
				if v, ok := env[forbidden]; ok {
					t.Fatalf("unexpectedly injected %s=%q in no-MITM mode", forbidden, v)
				}
			}
			// Shared keploy-tls volume must still be mounted (e.g. for JSSE jar).
			volNode := idc.getServiceProperty(appNode, "volumes")
			if volNode == nil || !strings.Contains(mustMarshalYAML(t, volNode), KeployTLSVolumeName+":"+KeployTLSMountPath+":ro") {
				t.Fatalf("expected keploy-tls-certs volume mount preserved on app service")
			}
			if compose.AppTLSDir() != "" {
				t.Fatalf("unexpected staged appTLSDir %q in no-MITM mode", compose.AppTLSDir())
			}
		})
	}
}

func TestModifyComposeForAgent_ExtractsAndMountsAppTrustBundles(t *testing.T) {
	t.Setenv(token.InsecureNoAuthEnv, "true")

	projDir := t.TempDir()
	certsDir := filepath.Join(projDir, "certs")
	if err := os.MkdirAll(certsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pyPEM, _ := makeTestCertPEMAndDER(t, "Corp-Python-CA")
	javaPEM, javaCert := makeTestCertPEMAndDER(t, "Corp-Java-CA")
	nodePEM, _ := makeTestCertPEMAndDER(t, "Corp-Node-CA")
	_ = javaPEM

	if err := os.WriteFile(filepath.Join(certsDir, "py-ca.crt"), pyPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certsDir, "custom.jks"), makeTestJKSBytes(t, "myjks", javaCert), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certsDir, "node-ca.crt"), nodePEM, 0o644); err != nil {
		t.Fatal(err)
	}

	composePath := filepath.Join(projDir, "docker-compose.yml")
	composeYAML := `services:
  app:
    image: example/polyglot-app:1
    volumes:
      - ./certs:/app/certs:ro
    environment:
      REQUESTS_CA_BUNDLE: /app/certs/py-ca.crt
      NODE_EXTRA_CA_CERTS: /app/certs/node-ca.crt
      JAVA_TOOL_OPTIONS: "-Xmx256m -Djavax.net.ssl.trustStore=/app/certs/custom.jks -Djavax.net.ssl.trustStorePassword=myjks"
`
	if err := os.WriteFile(composePath, []byte(composeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	idc := &Impl{logger: zap.NewNop(), conf: config.New()}
	compose, err := idc.ReadComposeFile(composePath)
	if err != nil {
		t.Fatalf("ReadComposeFile: %v", err)
	}
	t.Cleanup(compose.CleanupAppTLSDir)

	opts := models.SetupOptions{
		Container: "app",
		AgentPort: 16789,
		ProxyPort: 16789,
		DnsPort:   26789,
		Mode:      models.MODE_RECORD,
	}
	if err := idc.ModifyComposeForAgent(compose, opts, "app"); err != nil {
		t.Fatalf("ModifyComposeForAgent: %v", err)
	}

	stageDir := compose.AppTLSDir()
	if stageDir == "" {
		t.Fatal("expected AppTLSDir to be staged")
	}
	if !strings.HasPrefix(stageDir, projDir) {
		t.Fatalf("stageDir %q not inside project dir %q", stageDir, projDir)
	}

	// Verify all 3 extracted PEM files exist and carry the expected private CAs.
	gotPy, err := os.ReadFile(filepath.Join(stageDir, pTls.AppCAPEMFile))
	if err != nil || !bytes.Contains(gotPy, bytes.TrimSpace(pyPEM)) {
		t.Fatalf("app-ca.crt missing Corp-Python-CA (err=%v)", err)
	}
	gotJava, err := os.ReadFile(filepath.Join(stageDir, pTls.AppJavaCAPEMFile))
	if err != nil || !bytes.Contains(gotJava, bytes.TrimSpace(javaPEM)) {
		t.Fatalf("app-java-ca.crt missing Corp-Java-CA (err=%v)", err)
	}
	gotNode, err := os.ReadFile(filepath.Join(stageDir, pTls.AppNodeCAPEMFile))
	if err != nil || !bytes.Contains(gotNode, bytes.TrimSpace(nodePEM)) {
		t.Fatalf("app-node-ca.crt missing Corp-Node-CA (err=%v)", err)
	}

	// Verify keploy-agent mounts the staged dir and receives KEPLOY_APP_TLS_DIR.
	agentNode, _, err := idc.findServiceNodeAndName(compose, "keploy-agent")
	if err != nil {
		t.Fatalf("find keploy-agent: %v", err)
	}
	agentEnv := extractServiceEnvMap(agentNode)
	if agentEnv[pTls.EnvAppTLSDir] != keployAppTLSMountPath {
		t.Fatalf("keploy-agent %s = %q, want %q", pTls.EnvAppTLSDir, agentEnv[pTls.EnvAppTLSDir], keployAppTLSMountPath)
	}
	agentVols := mustMarshalYAML(t, idc.getServiceProperty(agentNode, "volumes"))
	if !strings.Contains(agentVols, stageDir+":"+keployAppTLSMountPath+":ro") {
		t.Fatalf("keploy-agent volumes missing staged trust mount: %s", agentVols)
	}

	// Verify app env points NODE_EXTRA_CA_CERTS at node-extra-ca.crt, PEM vars at ca.crt, and appends trustStore.
	appNode, _, err := idc.findServiceNodeAndName(compose, "app")
	if err != nil {
		t.Fatalf("find app: %v", err)
	}
	appEnv := extractServiceEnvMap(appNode)
	if appEnv["NODE_EXTRA_CA_CERTS"] != KeployTLSMountPath+"/"+pTls.NodeExtraCAFile {
		t.Fatalf("NODE_EXTRA_CA_CERTS = %q, want node-extra-ca.crt", appEnv["NODE_EXTRA_CA_CERTS"])
	}
	if appEnv["REQUESTS_CA_BUNDLE"] != KeployTLSMountPath+"/ca.crt" || appEnv["SSL_CERT_FILE"] != KeployTLSMountPath+"/ca.crt" {
		t.Fatalf("unexpected PEM env: %+v", appEnv)
	}
	if !strings.HasSuffix(appEnv["JAVA_TOOL_OPTIONS"], "-Djavax.net.ssl.trustStore=/tmp/keploy-tls/truststore.jks -Djavax.net.ssl.trustStorePassword=changeit") {
		t.Fatalf("JAVA_TOOL_OPTIONS = %q, expected keploy truststore appended last", appEnv["JAVA_TOOL_OPTIONS"])
	}

	// Cleanup must remove the staged directory completely.
	compose.CleanupAppTLSDir()
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("CleanupAppTLSDir left %q behind (err=%v)", stageDir, err)
	}
}

func TestExtractAppTrustFromReader_JavaCacertsAndPythonCertifi(t *testing.T) {
	osPEM, _ := makeTestCertPEMAndDER(t, "App-OS-Root")
	certifiPEM, _ := makeTestCertPEMAndDER(t, "App-Certifi-Root")
	jdkPEM, jdkCert := makeTestCertPEMAndDER(t, "App-JDK-Cacerts-Private-CA")
	dirPEM, _ := makeTestCertPEMAndDER(t, "App-SSL-Cert-Dir-CA")

	reader := &mapFileReader{
		files: map[string][]byte{
			"/etc/ssl/certs/ca-certificates.crt":                         osPEM,
			"/usr/local/lib/python3.12/site-packages/certifi/cacert.pem": certifiPEM,
			"/opt/java/openjdk/lib/security/cacerts":                     makeTestJKSBytes(t, "changeit", jdkCert),
		},
		dirs: map[string][][]byte{
			"/etc/corp-certs": {dirPEM},
		},
	}
	env := map[string]string{
		"JAVA_HOME":    "/opt/java/openjdk",
		"SSL_CERT_DIR": "/etc/corp-certs",
	}
	bundles := extractAppTrustFromReader(env, reader)
	if bundles.empty() {
		t.Fatal("expected non-empty extracted bundles")
	}
	for name, want := range map[string][]byte{
		"os":      osPEM,
		"certifi": certifiPEM,
		"dir":     dirPEM,
	} {
		if !bytes.Contains(bundles.pemBundle, bytes.TrimSpace(want)) {
			t.Fatalf("pemBundle missing %s cert", name)
		}
	}
	if !bytes.Contains(bundles.javaBundle, bytes.TrimSpace(jdkPEM)) {
		t.Fatal("javaBundle missing App-JDK-Cacerts-Private-CA")
	}
	if len(bundles.nodeExtraBundle) != 0 {
		t.Fatalf("expected empty nodeExtraBundle, got %d bytes", len(bundles.nodeExtraBundle))
	}
}

func mustMarshalYAML(t *testing.T, n *yaml.Node) string {
	t.Helper()
	b, err := yaml.Marshal(n)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	return string(b)
}
