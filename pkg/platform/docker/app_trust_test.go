package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pavlo-v-chernykh/keystore-go/v4"
	"go.keploy.io/server/v3/config"
	pTls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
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
		name     string
		opts     models.SetupOptions
		wantSkip bool
	}{
		{
			name:     "SkipTLSTrustEnv option skips injection",
			opts:     models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD, SkipTLSTrustEnv: true},
			wantSkip: true,
		},
		{
			name:     "GlobalPassthrough without OpportunisticTLSIntercept skips injection",
			opts:     models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD, GlobalPassthrough: true},
			wantSkip: true,
		},
		{
			name:     "GlobalPassthrough with OpportunisticTLSIntercept keeps MITM trust injection",
			opts:     models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD, GlobalPassthrough: true, OpportunisticTLSIntercept: true},
			wantSkip: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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
			env := extractServiceEnvMap(appNode, "", nil)
			if tc.wantSkip {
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
				if compose.AppTLSDir() != "" {
					t.Fatalf("unexpected staged appTLSDir %q in no-MITM mode", compose.AppTLSDir())
				}
			} else {
				if env["SSL_CERT_FILE"] != KeployTLSMountPath+"/ca.crt" {
					t.Fatalf("SSL_CERT_FILE = %q, want %s/ca.crt when OpportunisticTLSIntercept is enabled", env["SSL_CERT_FILE"], KeployTLSMountPath)
				}
				if env["REQUESTS_CA_BUNDLE"] != KeployTLSMountPath+"/ca.crt" {
					t.Fatalf("REQUESTS_CA_BUNDLE = %q, want %s/ca.crt", env["REQUESTS_CA_BUNDLE"], KeployTLSMountPath)
				}
				if !strings.Contains(env["JAVA_TOOL_OPTIONS"], "-Djavax.net.ssl.trustStore="+KeployTLSMountPath+"/truststore.jks") {
					t.Fatalf("JAVA_TOOL_OPTIONS missing trustStore when OpportunisticTLSIntercept is enabled: %q", env["JAVA_TOOL_OPTIONS"])
				}
				if env["NODE_EXTRA_CA_CERTS"] == "" || env["CARGO_HTTP_CAINFO"] == "" {
					t.Fatalf("expected NODE_EXTRA_CA_CERTS and CARGO_HTTP_CAINFO injected, got %+v", env)
				}
			}
			// Shared keploy-tls volume must always be mounted.
			volNode := idc.getServiceProperty(appNode, "volumes")
			if volNode == nil || !strings.Contains(mustMarshalYAML(t, volNode), KeployTLSVolumeName+":"+KeployTLSMountPath+":ro") {
				t.Fatalf("expected keploy-tls-certs volume mount preserved on app service")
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
	if strings.HasPrefix(stageDir, projDir) {
		t.Fatalf("stageDir %q must not be created inside project dir %q (pollutes Docker build context)", stageDir, projDir)
	}
	if !strings.HasPrefix(stageDir, filepath.Clean(os.TempDir())) {
		t.Fatalf("stageDir %q must be staged under os.TempDir() %q", stageDir, os.TempDir())
	}
	projEntries, err := os.ReadDir(projDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range projEntries {
		if strings.Contains(e.Name(), "keploy-app-tls") {
			t.Fatalf("project dir must not contain staged TLS dir %q", e.Name())
		}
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
	agentEnv := extractServiceEnvMap(agentNode, "", nil)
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
	appEnv := extractServiceEnvMap(appNode, "", nil)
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

type fakeTrustDockerAPI struct {
	client.APIClient
	images      map[string][]string // image -> ENV
	files       map[string][]byte
	symlinks    map[string]string
	dirs        map[string][]tarDirEntry
	createdCfgs []*container.Config
	createErr   error
	removedIDs  []string
}

type tarDirEntry struct {
	name     string
	data     []byte
	linkname string
}

func (f *fakeTrustDockerAPI) ImageInspect(_ context.Context, img string, _ ...client.ImageInspectOption) (image.InspectResponse, error) {
	env, ok := f.images[img]
	if !ok {
		return image.InspectResponse{}, errors.New("image not found")
	}
	return image.InspectResponse{
		Config: &dockerspec.DockerOCIImageConfig{
			ImageConfig: ocispec.ImageConfig{Env: env},
		},
	}, nil
}

func (f *fakeTrustDockerAPI) ContainerCreate(_ context.Context, cfg *container.Config, _ *container.HostConfig, _ *network.NetworkingConfig, _ *ocispec.Platform, _ string) (container.CreateResponse, error) {
	f.createdCfgs = append(f.createdCfgs, cfg)
	if f.createErr != nil {
		return container.CreateResponse{}, f.createErr
	}
	return container.CreateResponse{ID: "ephemeral-trust-cid"}, nil
}

func (f *fakeTrustDockerAPI) ContainerRemove(_ context.Context, id string, opts container.RemoveOptions) error {
	if !opts.Force {
		return errors.New("expected Force=true on ephemeral container removal")
	}
	f.removedIDs = append(f.removedIDs, id)
	return nil
}

func (f *fakeTrustDockerAPI) CopyFromContainer(_ context.Context, _ string, srcPath string) (io.ReadCloser, container.PathStat, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if entries, ok := f.dirs[srcPath]; ok {
		for _, e := range entries {
			if e.linkname != "" {
				_ = tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: tar.TypeSymlink, Linkname: e.linkname})
				continue
			}
			_ = tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: tar.TypeReg, Size: int64(len(e.data))})
			_, _ = tw.Write(e.data)
		}
		_ = tw.Close()
		return io.NopCloser(&buf), container.PathStat{}, nil
	}
	if target, ok := f.symlinks[srcPath]; ok {
		_ = tw.WriteHeader(&tar.Header{Name: filepath.Base(srcPath), Typeflag: tar.TypeSymlink, Linkname: target})
		_ = tw.Close()
		return io.NopCloser(&buf), container.PathStat{}, nil
	}
	if data, ok := f.files[srcPath]; ok {
		_ = tw.WriteHeader(&tar.Header{Name: filepath.Base(srcPath), Typeflag: tar.TypeReg, Size: int64(len(data))})
		_, _ = tw.Write(data)
		_ = tw.Close()
		return io.NopCloser(&buf), container.PathStat{}, nil
	}
	return nil, container.PathStat{}, errors.New("not found: " + srcPath)
}

func TestAttachAppTrustToAgent_DockerImageExtractionSymlinksAndCleanup(t *testing.T) {
	t.Setenv(token.InsecureNoAuthEnv, "true")

	imgOsPEM, _ := makeTestCertPEMAndDER(t, "Image-OS-Private-CA")
	imgDirPEM, _ := makeTestCertPEMAndDER(t, "Image-Hash0-Dir-CA")
	imgJavaPEM, imgJavaCert := makeTestCertPEMAndDER(t, "Image-JDK-Cacerts-CA")
	jksBytes := makeTestJKSBytes(t, "changeit", imgJavaCert)

	api := &fakeTrustDockerAPI{
		images: map[string][]string{
			"example/baked-java-app:1": {
				"JAVA_HOME=/opt/java",
				"SSL_CERT_DIR=/etc/corp-certs",
			},
		},
		symlinks: map[string]string{
			"/opt/java/lib/security/cacerts": "/etc/ssl/certs/java/cacerts",
			"/loop/a":                        "/loop/b",
			"/loop/b":                        "/loop/a",
		},
		files: map[string][]byte{
			"/etc/ssl/certs/ca-certificates.crt": imgOsPEM,
			"/etc/ssl/certs/java/cacerts":        jksBytes,
			"/etc/corp-certs/real-ca.pem":        imgDirPEM,
			"/oversized.pem":                     bytes.Repeat([]byte("A"), int(maxAppTrustFileBytes)+10),
		},
		dirs: map[string][]tarDirEntry{
			"/etc/corp-certs": {
				{name: "corp-certs/deadbeef.0", linkname: "/etc/corp-certs/real-ca.pem"},
			},
		},
	}

	// Verify dockerImageReader rejects symlink loops and oversized files directly.
	dr := &dockerImageReader{ctx: context.Background(), idc: &Impl{APIClient: api}, containerID: "ephemeral-trust-cid"}
	if _, ok := dr.ReadFile("/loop/a"); ok {
		t.Fatal("expected symlink loop to hit depth cap and return ok=false")
	}
	if _, ok := dr.ReadFile("/oversized.pem"); ok {
		t.Fatal("expected oversized tar entry to be rejected rather than silently truncated")
	}
	// Verify ReadDirFiles resolves a symlinked SSL_CERT_DIR (e.g. RHEL /etc/ssl/certs -> ../pki/tls/certs).
	api.symlinks["/etc/ssl/rhel-certs"] = "../corp-certs"
	if files, ok := dr.ReadDirFiles("/etc/ssl/rhel-certs"); !ok || len(files) == 0 {
		t.Fatal("expected ReadDirFiles to follow symlinked directory /etc/ssl/rhel-certs -> ../corp-certs")
	}

	projDir := t.TempDir()
	composePath := filepath.Join(projDir, "docker-compose.yml")
	composeYAML := `services:
  app:
    image: example/baked-java-app:1
`
	if err := os.WriteFile(composePath, []byte(composeYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	idc := &Impl{APIClient: api, logger: zap.NewNop(), conf: config.New()}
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
	if len(api.removedIDs) != 1 || api.removedIDs[0] != "ephemeral-trust-cid" {
		t.Fatalf("expected ephemeral container force-removed once, got %v", api.removedIDs)
	}
	if len(api.createdCfgs) != 1 || len(api.createdCfgs[0].Cmd) == 0 {
		t.Fatalf("expected ephemeral ContainerCreate to supply dummy Cmd for no-CMD images, got %+v", api.createdCfgs)
	}
	stageDir := compose.AppTLSDir()
	if stageDir == "" {
		t.Fatal("expected AppTLSDir staged from Docker image extraction")
	}
	gotPEM, err := os.ReadFile(filepath.Join(stageDir, pTls.AppCAPEMFile))
	if err != nil {
		t.Fatalf("read app-ca.crt: %v", err)
	}
	if !bytes.Contains(gotPEM, bytes.TrimSpace(imgOsPEM)) {
		t.Fatal("app-ca.crt missing Image-OS-Private-CA")
	}
	if !bytes.Contains(gotPEM, bytes.TrimSpace(imgDirPEM)) {
		t.Fatal("app-ca.crt missing Image-Hash0-Dir-CA from symlinked <hash>.0 SSL_CERT_DIR entry")
	}
	gotJava, err := os.ReadFile(filepath.Join(stageDir, pTls.AppJavaCAPEMFile))
	if err != nil || !bytes.Contains(gotJava, bytes.TrimSpace(imgJavaPEM)) {
		t.Fatalf("app-java-ca.crt missing Image-JDK-Cacerts-CA read through symlink (err=%v)", err)
	}
}

func TestParseShortBindMount_WindowsAndVars(t *testing.T) {
	t.Setenv("TEST_CERT_DIR", "/opt/corp/certs")
	h, c, ok := parseShortBindMount("${TEST_CERT_DIR}:/app/certs:ro", "/proj")
	if !ok || h != "/opt/corp/certs" || c != "/app/certs" {
		t.Fatalf("var mount = (%q, %q, %v), want (/opt/corp/certs, /app/certs, true)", h, c, ok)
	}
	wh, wc, wok := parseShortBindMount(`C:\certs:/app/certs:ro`, "/proj")
	if !wok || !strings.HasPrefix(wh, `C:`) || wc != "/app/certs" {
		t.Fatalf("windows mount = (%q, %q, %v), want C:... -> /app/certs", wh, wc, wok)
	}
	if _, _, nok := parseShortBindMount("named-vol:/app/data", "/proj"); nok {
		t.Fatal("expected named volume without path separator to be skipped")
	}
}

func TestExtractServiceBindMounts_LongFormVarsAndWindows(t *testing.T) {
	t.Setenv("TEST_LONG_CERT_DIR", "/opt/corp/long-certs")
	t.Setenv("TEST_LONG_TARGET", "/app/long-certs")
	var doc yaml.Node
	raw := `volumes:
  - type: bind
    source: ${TEST_LONG_CERT_DIR}
    target: ${TEST_LONG_TARGET}
  - type: bind
    source: C:\corp\certs
    target: /app/win-certs
`
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	mounts := extractServiceBindMounts(doc.Content[0], "/proj")
	if len(mounts) != 2 {
		t.Fatalf("got %d mounts (%+v), want 2", len(mounts), mounts)
	}
	if mounts[0].hostPath != "/opt/corp/long-certs" || mounts[0].containerPath != "/app/long-certs" {
		t.Fatalf("long var mount = %+v, want /opt/corp/long-certs -> /app/long-certs", mounts[0])
	}
	if !strings.HasPrefix(mounts[1].hostPath, `C:`) || mounts[1].containerPath != "/app/win-certs" {
		t.Fatalf("long win mount = %+v, want C:... -> /app/win-certs", mounts[1])
	}
}

func TestAttachAppTrustToAgent_CompanionExtraFilesAndErrorCleanup(t *testing.T) {
	t.Setenv(token.InsecureNoAuthEnv, "true")

	projDir := t.TempDir()
	caPEM, _ := makeTestCertPEMAndDER(t, "Companion-Extra-CA")
	caFile := filepath.Join(projDir, "companion-ca.crt")
	if err := os.WriteFile(caFile, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}

	basePath := filepath.Join(projDir, "docker-compose.yml")
	baseYAML := `services:
  app:
    image: app:latest
`
	overridePath := filepath.Join(projDir, "docker-compose.override.yml")
	overrideYAML := `services:
  app:
    environment:
      - SSL_CERT_FILE=/certs/companion-ca.crt
    volumes:
      - ./companion-ca.crt:/certs/companion-ca.crt:ro
`
	if err := os.WriteFile(basePath, []byte(baseYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overridePath, []byte(overrideYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	idc := &Impl{logger: zap.NewNop(), conf: config.New()}
	baseCompose, err := idc.ReadComposeFile(basePath)
	if err != nil {
		t.Fatalf("ReadComposeFile base: %v", err)
	}
	extraCompose, err := idc.ReadComposeFile(overridePath)
	if err != nil {
		t.Fatalf("ReadComposeFile override: %v", err)
	}
	baseCompose.extraFiles = []*Compose{extraCompose}
	t.Cleanup(baseCompose.CleanupAppTLSDir)

	opts := models.SetupOptions{
		Container: "app",
		AgentPort: 16789,
		ProxyPort: 16789,
		DnsPort:   26789,
		Mode:      models.MODE_RECORD,
	}
	if err := idc.ModifyComposeForAgent(baseCompose, opts, "app"); err != nil {
		t.Fatalf("ModifyComposeForAgent: %v", err)
	}
	stageDir := baseCompose.AppTLSDir()
	if stageDir == "" {
		t.Fatal("expected AppTLSDir staged from companion compose file")
	}
	gotPEM, err := os.ReadFile(filepath.Join(stageDir, pTls.AppCAPEMFile))
	if err != nil || !bytes.Contains(gotPEM, bytes.TrimSpace(caPEM)) {
		t.Fatalf("app-ca.crt missing Companion-Extra-CA (err=%v)", err)
	}

	// Error-path cleanup: invalid extra_hosts in companion triggers an error
	// after staging; ModifyComposeForAgent must clean up the staged dir.
	badOverridePath := filepath.Join(projDir, "docker-compose.bad.yml")
	badOverrideYAML := `services:
  app:
    extra_hosts: "not-a-list-or-map"
    environment:
      - SSL_CERT_FILE=/certs/companion-ca.crt
    volumes:
      - ./companion-ca.crt:/certs/companion-ca.crt:ro
`
	if err := os.WriteFile(badOverridePath, []byte(badOverrideYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	base2, err := idc.ReadComposeFile(basePath)
	if err != nil {
		t.Fatalf("ReadComposeFile base2: %v", err)
	}
	badExtra, err := idc.ReadComposeFile(badOverridePath)
	if err != nil {
		t.Fatalf("ReadComposeFile badOverride: %v", err)
	}
	base2.extraFiles = []*Compose{badExtra}
	beforeTmp := map[string]bool{}
	if entries, rerr := os.ReadDir(os.TempDir()); rerr == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "keploy-app-tls-") {
				beforeTmp[e.Name()] = true
			}
		}
	}
	err = idc.ModifyComposeForAgent(base2, opts, "app")
	if err == nil {
		t.Fatal("expected ModifyComposeForAgent to fail on malformed companion extra_hosts")
	}
	if got := base2.AppTLSDir(); got != "" {
		t.Fatalf("expected failed ModifyComposeForAgent to clear AppTLSDir, got %q", got)
	}
	afterEntries, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range afterEntries {
		if strings.HasPrefix(e.Name(), "keploy-app-tls-") && !beforeTmp[e.Name()] {
			t.Fatalf("failed ModifyComposeForAgent left staged dir %q behind in TempDir", e.Name())
		}
	}
}

func TestCandidateComposeImages_HonorsProjectNameAndTopLevelNameAndEnv(t *testing.T) {
	t.Run("explicit image returns only that image without falling back to build image", func(t *testing.T) {
		t.Setenv("COMPOSE_PROJECT_NAME", "envproj")
		t.Setenv("APP_TAG", "v9")

		projDir := t.TempDir()
		composePath := filepath.Join(projDir, "docker-compose.yml")
		composeYAML := `name: topname
services:
  app:
    build: .
    image: registry.example/svc:${APP_TAG}
`
		if err := os.WriteFile(composePath, []byte(composeYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		idc := &Impl{logger: zap.NewNop(), conf: config.New()}
		compose, err := idc.ReadComposeFile(composePath)
		if err != nil {
			t.Fatalf("ReadComposeFile: %v", err)
		}
		compose.resolved = &composeIdentity{
			project: "flagproj",
			serviceSpecs: map[string]composeResolvedService{
				"app": {image: "registry.example/svc:v9", hasBuild: true},
			},
		}

		spec := compose.ResolvedAppImageSpec("app")
		if !spec.HasBuild || spec.Image != "registry.example/svc:v9" {
			t.Fatalf("unexpected spec: %+v", spec)
		}
		if len(spec.CandidateImages) != 1 || spec.CandidateImages[0] != "registry.example/svc:v9" {
			t.Fatalf("explicit image must return ONLY [registry.example/svc:v9], got %v", spec.CandidateImages)
		}
	})

	t.Run("companion override image wins exclusively over primary image", func(t *testing.T) {
		projDir := t.TempDir()
		basePath := filepath.Join(projDir, "docker-compose.yml")
		overPath := filepath.Join(projDir, "docker-compose.override.yml")
		if err := os.WriteFile(basePath, []byte("services:\n  app:\n    image: base/app:1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(overPath, []byte("services:\n  app:\n    image: override/app:2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		idc := &Impl{logger: zap.NewNop(), conf: config.New()}
		baseCompose, err := idc.ReadComposeFile(basePath)
		if err != nil {
			t.Fatal(err)
		}
		overCompose, err := idc.ReadComposeFile(overPath)
		if err != nil {
			t.Fatal(err)
		}
		baseCompose.extraFiles = []*Compose{overCompose}

		spec := baseCompose.ResolvedAppImageSpec("app")
		if len(spec.CandidateImages) != 1 || spec.CandidateImages[0] != "override/app:2" {
			t.Fatalf("override image must win exclusively, got %v", spec.CandidateImages)
		}
	})

	t.Run("build-only picks single highest-precedence project name (-p > env > top-level name > dir)", func(t *testing.T) {
		projDir := t.TempDir()
		composePath := filepath.Join(projDir, "docker-compose.yml")
		if err := os.WriteFile(composePath, []byte("name: topname\nservices:\n  app:\n    build: .\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		idc := &Impl{logger: zap.NewNop(), conf: config.New()}

		// 1. -p / compose.resolved.project wins over COMPOSE_PROJECT_NAME and top-level name:.
		t.Setenv("COMPOSE_PROJECT_NAME", "envproj")
		c1, err := idc.ReadComposeFile(composePath)
		if err != nil {
			t.Fatal(err)
		}
		c1.resolved = &composeIdentity{project: "flagproj", serviceSpecs: map[string]composeResolvedService{"app": {hasBuild: true}}}
		if got := c1.ResolvedAppImageSpec("app").CandidateImages; strings.Join(got, ",") != "flagproj-app,flagproj_app" {
			t.Fatalf("-p precedence got %v, want [flagproj-app flagproj_app]", got)
		}

		// 2. COMPOSE_PROJECT_NAME wins over top-level name: when resolved is nil.
		c2, err := idc.ReadComposeFile(composePath)
		if err != nil {
			t.Fatal(err)
		}
		if got := c2.ResolvedAppImageSpec("app").CandidateImages; strings.Join(got, ",") != "envproj-app,envproj_app" {
			t.Fatalf("COMPOSE_PROJECT_NAME precedence got %v, want [envproj-app envproj_app]", got)
		}

		// 3. Top-level name: wins over projectDir basename when COMPOSE_PROJECT_NAME is unset.
		t.Setenv("COMPOSE_PROJECT_NAME", "")
		c3, err := idc.ReadComposeFile(composePath)
		if err != nil {
			t.Fatal(err)
		}
		if got := c3.ResolvedAppImageSpec("app").CandidateImages; strings.Join(got, ",") != "topname-app,topname_app" {
			t.Fatalf("top-level name: precedence got %v, want [topname-app topname_app]", got)
		}
	})
}

func TestExtractServiceEnvMap_EnvFileAndVarExpansion(t *testing.T) {
	t.Setenv("CA_FILE_NAME", "expanded-ca.crt")
	t.Setenv(token.InsecureNoAuthEnv, "true")

	projDir := t.TempDir()
	certsDir := filepath.Join(projDir, "certs")
	if err := os.MkdirAll(certsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	caPEM, _ := makeTestCertPEMAndDER(t, "EnvFile-Expanded-CA")
	if err := os.WriteFile(filepath.Join(certsDir, "expanded-ca.crt"), caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(projDir, "app.env")
	if err := os.WriteFile(envFile, []byte("# comment\nREQUESTS_CA_BUNDLE=/app/certs/from-env-file.crt\nSSL_CERT_FILE=\"/app/certs/expanded-ca.crt\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	composePath := filepath.Join(projDir, "docker-compose.yml")
	composeYAML := `services:
  app:
    image: example/envfile-app:1
    env_file:
      - path: ./app.env
        required: true
    volumes:
      - ./certs:/app/certs:ro
    environment:
      REQUESTS_CA_BUNDLE: /app/certs/${CA_FILE_NAME}
`
	if err := os.WriteFile(composePath, []byte(composeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	idc := &Impl{logger: zap.NewNop(), conf: config.New()}
	info, err := idc.FindContainerInComposeFiles(context.Background(), []string{composePath}, ComposeScope{}, "app")
	if err != nil {
		t.Fatalf("FindContainerInComposeFiles: %v", err)
	}
	t.Cleanup(info.Compose.CleanupAppTLSDir)

	opts := models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD}
	if err := idc.ModifyComposeForAgent(info.Compose, opts, info.AppServiceName); err != nil {
		t.Fatalf("ModifyComposeForAgent: %v", err)
	}
	stageDir := info.Compose.AppTLSDir()
	if stageDir == "" {
		t.Fatal("expected AppTLSDir staged from env_file + ${VAR} expansion")
	}
	gotPEM, err := os.ReadFile(filepath.Join(stageDir, pTls.AppCAPEMFile))
	if err != nil || !bytes.Contains(gotPEM, bytes.TrimSpace(caPEM)) {
		t.Fatalf("app-ca.crt missing EnvFile-Expanded-CA (err=%v)", err)
	}
}

func TestAttachAppTrustToAgent_WarnsOnMissingImageAndCreateFailure(t *testing.T) {
	t.Setenv(token.InsecureNoAuthEnv, "true")

	composeYAML := `services:
  app:
    image: registry.example/missing-image:99
`
	t.Run("missing image logs Warn naming service", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		api := &fakeTrustDockerAPI{images: map[string][]string{}}
		var compose Compose
		if err := yaml.Unmarshal([]byte(composeYAML), &compose); err != nil {
			t.Fatal(err)
		}
		idc := &Impl{APIClient: api, logger: zap.New(core), conf: config.New()}
		opts := models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD}
		if err := idc.ModifyComposeForAgent(&compose, opts, "app"); err != nil {
			t.Fatalf("ModifyComposeForAgent: %v", err)
		}
		entries := logs.FilterMessage("could not inspect app container image to extract trust store; app image CA roots will not be merged with Keploy CA").All()
		if len(entries) != 1 {
			t.Fatalf("expected 1 Warn log for missing image, got %v", logs.All())
		}
		if entries[0].ContextMap()["service"] != "app" {
			t.Fatalf("Warn log missing service=app field: %+v", entries[0].ContextMap())
		}
	})

	t.Run("ephemeral ContainerCreate failure logs Warn naming service", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		api := &fakeTrustDockerAPI{
			images:    map[string][]string{"registry.example/missing-image:99": nil},
			createErr: errors.New("daemon create refused"),
		}
		var compose Compose
		if err := yaml.Unmarshal([]byte(composeYAML), &compose); err != nil {
			t.Fatal(err)
		}
		idc := &Impl{APIClient: api, logger: zap.New(core), conf: config.New()}
		opts := models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD}
		if err := idc.ModifyComposeForAgent(&compose, opts, "app"); err != nil {
			t.Fatalf("ModifyComposeForAgent: %v", err)
		}
		entries := logs.FilterMessage("could not create ephemeral container to read app trust store; app image CA roots will not be merged with Keploy CA").All()
		if len(entries) != 1 {
			t.Fatalf("expected 1 Warn log for ContainerCreate failure, got %v", logs.All())
		}
		if entries[0].ContextMap()["service"] != "app" {
			t.Fatalf("Warn log missing service=app field: %+v", entries[0].ContextMap())
		}
	})
}
