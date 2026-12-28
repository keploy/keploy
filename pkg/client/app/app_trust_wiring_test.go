package app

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
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/docker"
	"go.uber.org/zap"
)

func makeWiringTestCertPEM(t *testing.T, cn string) []byte {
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
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func makeStagedComposeDoc(t *testing.T) (*docker.Compose, string) {
	t.Helper()
	t.Setenv(token.InsecureNoAuthEnv, "true")
	projDir := t.TempDir()
	certsDir := filepath.Join(projDir, "certs")
	if err := os.MkdirAll(certsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certsDir, "corp.crt"), makeWiringTestCertPEM(t, "Wiring-Corp-CA"), 0o644); err != nil {
		t.Fatal(err)
	}
	composePath := filepath.Join(projDir, "docker-compose.yml")
	composeYAML := `services:
  app:
    image: example/app:1
    volumes:
      - ./certs:/app/certs:ro
    environment:
      SSL_CERT_FILE: /app/certs/corp.crt
`
	if err := os.WriteFile(composePath, []byte(composeYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	impl, err := docker.New(zap.NewNop(), config.New())
	if err != nil {
		t.Fatalf("docker.New: %v", err)
	}
	doc, err := impl.ReadComposeFile(composePath)
	if err != nil {
		t.Fatalf("ReadComposeFile: %v", err)
	}
	opts := models.SetupOptions{
		Container: "app",
		AgentPort: 16789,
		ProxyPort: 16789,
		DnsPort:   26789,
		Mode:      models.MODE_RECORD,
	}
	if err := impl.ModifyComposeForAgent(doc, opts, "app"); err != nil {
		t.Fatalf("ModifyComposeForAgent: %v", err)
	}
	stageDir := doc.AppTLSDir()
	if stageDir == "" {
		t.Fatal("expected staged AppTLSDir")
	}
	t.Cleanup(doc.CleanupAppTLSDir)
	return doc, stageDir
}

func TestModifyDockerRun_SkipTLSTrustEnv_NoMITM(t *testing.T) {
	for _, tc := range []struct {
		name     string
		opts     models.SetupOptions
		wantSkip bool
	}{
		{
			name:     "default_mitm_injects_tls_env",
			opts:     models.SetupOptions{},
			wantSkip: false,
		},
		{
			name:     "skip_tls_trust_env_omits_tls_env",
			opts:     models.SetupOptions{SkipTLSTrustEnv: true},
			wantSkip: true,
		},
		{
			name:     "global_passthrough_omits_tls_env",
			opts:     models.SetupOptions{GlobalPassthrough: true},
			wantSkip: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := NewApp(zap.NewNop(), "docker run --rm my-app:latest", nil, tc.opts)
			a.keployContainer = "keploy-v3-test"
			if err := a.modifyDockerRun(t.Context()); err != nil {
				t.Fatalf("modifyDockerRun: %v", err)
			}
			cmd := a.cmd.WholeUnredacted()
			if !strings.Contains(cmd, ":/tmp/keploy-tls:ro") {
				t.Fatalf("expected keploy-tls volume mount preserved in %q", cmd)
			}
			for _, envKey := range []string{"NODE_EXTRA_CA_CERTS=", "REQUESTS_CA_BUNDLE=", "SSL_CERT_FILE=", "CARGO_HTTP_CAINFO=", "JAVA_TOOL_OPTIONS="} {
				has := strings.Contains(cmd, envKey)
				if tc.wantSkip && has {
					t.Fatalf("unexpectedly injected %s in no-MITM mode: %q", envKey, cmd)
				}
				if !tc.wantSkip && !has {
					t.Fatalf("expected %s in MITM mode: %q", envKey, cmd)
				}
			}
		})
	}
}

func TestReplicaConfigWithOptions_SkipTLSTrustEnv_NoMITM(t *testing.T) {
	src := container.InspectResponse{
		Config: &container.Config{
			Image: "myorg/api:1",
			Env:   []string{"APP_ENV=prod"},
		},
		ContainerJSONBase: &container.ContainerJSONBase{
			HostConfig: &container.HostConfig{},
		},
	}

	// Default MITM mode injects TLS env (with NODE_EXTRA_CA_CERTS pointing at keploy-ca.crt).
	mitmCfg, _ := replicaConfigWithOptions(src, "keploy-v3-abcd", false)
	envMap := make(map[string]string, len(mitmCfg.Env))
	for _, kv := range mitmCfg.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	if envMap["NODE_EXTRA_CA_CERTS"] != docker.KeployTLSMountPath+"/keploy-ca.crt" {
		t.Fatalf("MITM NODE_EXTRA_CA_CERTS = %q, want %s/keploy-ca.crt", envMap["NODE_EXTRA_CA_CERTS"], docker.KeployTLSMountPath)
	}
	if envMap["SSL_CERT_FILE"] != docker.KeployTLSMountPath+"/ca.crt" {
		t.Fatalf("MITM SSL_CERT_FILE = %q, want ca.crt", envMap["SSL_CERT_FILE"])
	}

	// No-MITM mode skips TLS trust env injection while keeping app env and TLS volume mount.
	skipCfg, skipHostCfg := replicaConfigWithOptions(src, "keploy-v3-abcd", true)
	for _, kv := range skipCfg.Env {
		for _, forbidden := range []string{"NODE_EXTRA_CA_CERTS=", "REQUESTS_CA_BUNDLE=", "SSL_CERT_FILE=", "CARGO_HTTP_CAINFO=", "JAVA_TOOL_OPTIONS="} {
			if strings.HasPrefix(kv, forbidden) {
				t.Fatalf("no-MITM replicaConfigWithOptions unexpectedly injected %q", kv)
			}
		}
	}
	foundMount := false
	for _, m := range skipHostCfg.Mounts {
		if m.Target == docker.KeployTLSMountPath {
			foundMount = true
			break
		}
	}
	if !foundMount {
		t.Fatalf("expected %s volume mount preserved in no-MITM replicaConfigWithOptions", docker.KeployTLSMountPath)
	}
}

func TestSetupFromContainer_SkipTLSTrustEnv_NoMITM(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		skipTLSTrustEnv           bool
		globalPassthrough         bool
		opportunisticTLSIntercept bool
		wantSkip                  bool
	}{
		{
			name:     "default_mitm_injects_tls_env",
			wantSkip: false,
		},
		{
			name:            "skip_tls_trust_env_omits_tls_env",
			skipTLSTrustEnv: true,
			wantSkip:        true,
		},
		{
			name:              "global_passthrough_omits_tls_env",
			globalPassthrough: true,
			wantSkip:          true,
		},
		{
			name:                      "global_passthrough_with_opportunistic_tls_intercept_injects_tls_env",
			globalPassthrough:         true,
			opportunisticTLSIntercept: true,
			wantSkip:                  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &setupDocker{source: sourceInspect(false)}
			a := setupApp(d)
			a.opts.SkipTLSTrustEnv = tc.skipTLSTrustEnv
			a.opts.GlobalPassthrough = tc.globalPassthrough
			a.opts.OpportunisticTLSIntercept = tc.opportunisticTLSIntercept
			if err := a.SetupFromContainer(context.Background()); err != nil {
				t.Fatalf("SetupFromContainer: %v", err)
			}
			if d.createdCfg == nil || d.createdHost == nil {
				t.Fatal("expected SetupFromContainer to call ContainerCreate with config and hostConfig")
			}
			envMap := make(map[string]string, len(d.createdCfg.Env))
			for _, kv := range d.createdCfg.Env {
				if k, v, ok := strings.Cut(kv, "="); ok {
					envMap[k] = v
				}
			}
			for _, key := range []string{"NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE", "SSL_CERT_FILE", "CARGO_HTTP_CAINFO", "JAVA_TOOL_OPTIONS"} {
				_, present := envMap[key]
				if tc.wantSkip && present {
					t.Fatalf("SetupFromContainer unexpectedly injected %s=%q in no-MITM mode", key, envMap[key])
				}
				if !tc.wantSkip && !present {
					t.Fatalf("SetupFromContainer missing %s in MITM mode (env=%v)", key, d.createdCfg.Env)
				}
			}
			foundMount := false
			for _, m := range d.createdHost.Mounts {
				if m.Target == docker.KeployTLSMountPath {
					foundMount = true
					break
				}
			}
			if !foundMount {
				t.Fatalf("SetupFromContainer missing %s mount", docker.KeployTLSMountPath)
			}
		})
	}
}

func TestComposeDownAndSetComposeSource_CleanupAppTLSDir(t *testing.T) {
	// Test both ComposeDown (including early return when no compose files/content are set)
	// and setComposeSource replacing an earlier compose doc.
	doc1, dir1 := makeStagedComposeDoc(t)
	a := NewApp(zap.NewNop(), "docker compose up", nil, models.SetupOptions{})
	a.composeDoc = doc1

	// Early return in ComposeDown (no composeFiles/composeContent/composeFile) must still clean up.
	a.ComposeDown()
	if _, err := os.Stat(dir1); !os.IsNotExist(err) {
		t.Fatalf("ComposeDown early return left staged dir %q behind (err=%v)", dir1, err)
	}

	// setComposeSource replacing doc2 with doc3 must clean up doc2's staged dir.
	doc2, dir2 := makeStagedComposeDoc(t)
	doc3, dir3 := makeStagedComposeDoc(t)
	a.setComposeSource("docker-compose-tmp.yaml", nil, doc2)
	if _, err := os.Stat(dir2); err != nil {
		t.Fatalf("expected dir2 %q to exist before replacement: %v", dir2, err)
	}
	a.setComposeSource("docker-compose-tmp-2.yaml", nil, doc3)
	if _, err := os.Stat(dir2); !os.IsNotExist(err) {
		t.Fatalf("setComposeSource left replaced staged dir %q behind (err=%v)", dir2, err)
	}
	if _, err := os.Stat(dir3); err != nil {
		t.Fatalf("expected active dir3 %q to remain until teardown: %v", dir3, err)
	}
	a.ComposeDown()
}
