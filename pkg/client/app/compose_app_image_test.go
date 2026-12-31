package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/docker"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestSetupOptions_ShouldSkipTLSTrustEnv(t *testing.T) {
	cases := []struct {
		name string
		opts models.SetupOptions
		want bool
	}{
		{"default MITM injects", models.SetupOptions{}, false},
		{"SkipTLSTrustEnv skips", models.SetupOptions{SkipTLSTrustEnv: true}, true},
		{"GlobalPassthrough skips", models.SetupOptions{GlobalPassthrough: true}, true},
		{"OpportunisticTLSIntercept alone injects", models.SetupOptions{OpportunisticTLSIntercept: true}, false},
		{"GlobalPassthrough + OpportunisticTLSIntercept injects", models.SetupOptions{GlobalPassthrough: true, OpportunisticTLSIntercept: true}, false},
		{"SkipTLSTrustEnv overrides OpportunisticTLSIntercept", models.SetupOptions{SkipTLSTrustEnv: true, OpportunisticTLSIntercept: true}, true},
		{"SkipTLSTrustEnv + GlobalPassthrough + OpportunisticTLSIntercept skips", models.SetupOptions{SkipTLSTrustEnv: true, GlobalPassthrough: true, OpportunisticTLSIntercept: true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.opts.ShouldSkipTLSTrustEnv(); got != tc.want {
				t.Fatalf("ShouldSkipTLSTrustEnv() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestModifyDockerRun_GlobalPassthroughWithOpportunisticTLSIntercept(t *testing.T) {
	cases := []struct {
		name      string
		opts      models.SetupOptions
		wantTrust bool
	}{
		{
			name:      "GlobalPassthrough alone omits MITM trust env",
			opts:      models.SetupOptions{KeployContainer: "keploy-v2", GlobalPassthrough: true},
			wantTrust: false,
		},
		{
			name:      "GlobalPassthrough + OpportunisticTLSIntercept injects MITM trust env",
			opts:      models.SetupOptions{KeployContainer: "keploy-v2", GlobalPassthrough: true, OpportunisticTLSIntercept: true},
			wantTrust: true,
		},
		{
			name:      "SkipTLSTrustEnv omits MITM trust env",
			opts:      models.SetupOptions{KeployContainer: "keploy-v2", SkipTLSTrustEnv: true},
			wantTrust: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := NewApp(zap.NewNop(), "docker run --name my-app example/app:1", nil, tc.opts)
			if err := a.modifyDockerRun(context.Background()); err != nil {
				t.Fatalf("modifyDockerRun: %v", err)
			}
			got := a.GetAppCommand()
			hasSSL := strings.Contains(got, "SSL_CERT_FILE=/tmp/keploy-tls/ca.crt")
			hasJava := strings.Contains(got, "JAVA_TOOL_OPTIONS=")
			if hasSSL != tc.wantTrust || hasJava != tc.wantTrust {
				t.Fatalf("wantTrust=%v, got SSL=%v JAVA=%v in cmd: %s", tc.wantTrust, hasSSL, hasJava, got)
			}
		})
	}
}

func TestReplicaConfig_GlobalPassthroughWithOpportunisticTLSIntercept(t *testing.T) {
	src := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			Name:       "/src-app",
			HostConfig: &container.HostConfig{},
		},
		Config: &container.Config{
			Image: "example/app:1",
			Env:   []string{"FOO=bar"},
		},
	}
	optsKeep := models.SetupOptions{GlobalPassthrough: true, OpportunisticTLSIntercept: true}
	cfgKeep, _ := replicaConfigWithOptions(src, "keploy-v2", optsKeep.ShouldSkipTLSTrustEnv())
	if !strings.Contains(strings.Join(cfgKeep.Env, "\n"), "SSL_CERT_FILE=/tmp/keploy-tls/ca.crt") {
		t.Fatalf("expected MITM trust env injected for GlobalPassthrough+OpportunisticTLSIntercept, got %v", cfgKeep.Env)
	}

	optsSkip := models.SetupOptions{GlobalPassthrough: true}
	cfgSkip, _ := replicaConfigWithOptions(src, "keploy-v2", optsSkip.ShouldSkipTLSTrustEnv())
	if strings.Contains(strings.Join(cfgSkip.Env, "\n"), "SSL_CERT_FILE=/tmp/keploy-tls/ca.crt") {
		t.Fatalf("expected MITM trust env omitted for GlobalPassthrough without OpportunisticTLSIntercept, got %v", cfgSkip.Env)
	}
}

type fakePrepareDockerClient struct {
	docker.Client
	localImages map[string]bool
	events      []string
}

func (f *fakePrepareDockerClient) HasDockerDaemon() bool { return true }

func (f *fakePrepareDockerClient) ImageInspect(_ context.Context, img string, _ ...client.ImageInspectOption) (image.InspectResponse, error) {
	if f.localImages[img] {
		return image.InspectResponse{}, nil
	}
	return image.InspectResponse{}, cerrdefs.ErrNotFound
}

func (f *fakePrepareDockerClient) ModifyComposeForAgent(c *docker.Compose, opts models.SetupOptions, svc string) error {
	f.events = append(f.events, "modify:"+svc)
	return f.Client.ModifyComposeForAgent(c, opts, svc)
}

func TestSetupCompose_BuildsOrPullsAppImageBeforeModifyComposeForAgent(t *testing.T) {
	t.Setenv(token.InsecureNoAuthEnv, "true")

	cases := []struct {
		name        string
		composeYAML string
		cmd         string
		localImages map[string]bool
		opts        models.SetupOptions
		prepErr     error
		wantAction  string
		wantWarn    bool
	}{
		{
			name: "build service with --build runs build before ModifyComposeForAgent even if image exists",
			composeYAML: `name: demo
services:
  app:
    build: .
`,
			cmd:         "docker compose up --build",
			localImages: map[string]bool{"demo-app": true},
			opts:        models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD},
			wantAction:  "build",
		},
		{
			name: "build service with missing local image runs build before ModifyComposeForAgent",
			composeYAML: `name: demo
services:
  app:
    build: .
`,
			cmd:         "docker compose up",
			localImages: map[string]bool{},
			opts:        models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD},
			wantAction:  "build",
		},
		{
			name: "build service with local image and no --build does not rebuild",
			composeYAML: `name: demo
services:
  app:
    build: .
`,
			cmd:         "docker compose up",
			localImages: map[string]bool{"demo-app": true},
			opts:        models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD},
			wantAction:  "",
		},
		{
			name: "image-only service missing locally runs pull before ModifyComposeForAgent",
			composeYAML: `services:
  app:
    image: registry.example/app:2
`,
			cmd:         "docker compose up",
			localImages: map[string]bool{},
			opts:        models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD},
			wantAction:  "pull",
		},
		{
			name: "no-MITM SkipTLSTrustEnv skips pre-build/pull",
			composeYAML: `services:
  app:
    image: registry.example/app:2
`,
			cmd:         "docker compose up",
			localImages: map[string]bool{},
			opts:        models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD, SkipTLSTrustEnv: true},
			wantAction:  "",
		},
		{
			name: "in-memory compose missing local image runs pull before ModifyComposeForAgent",
			composeYAML: `services:
  app:
    image: registry.example/inmem-app:3
`,
			cmd:         "docker compose -f - up",
			localImages: map[string]bool{},
			opts: models.SetupOptions{
				Container:       "app",
				AgentPort:       16789,
				ProxyPort:       16789,
				DnsPort:         26789,
				Mode:            models.MODE_RECORD,
				InMemoryCompose: []byte("services:\n  app:\n    image: registry.example/inmem-app:3\n"),
			},
			wantAction: "pull",
		},
		{
			name: "pull failure logs Warn naming service",
			composeYAML: `services:
  app:
    image: registry.example/app:2
`,
			cmd:         "docker compose up",
			localImages: map[string]bool{},
			opts:        models.SetupOptions{Container: "app", AgentPort: 16789, ProxyPort: 16789, DnsPort: 26789, Mode: models.MODE_RECORD},
			prepErr:     errors.New("registry unreachable"),
			wantAction:  "pull",
			wantWarn:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			composePath := filepath.Join(dir, "docker-compose.yml")
			if err := os.WriteFile(composePath, []byte(tc.composeYAML), 0o644); err != nil {
				t.Fatal(err)
			}
			origWd, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(dir); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chdir(origWd) })

			core, logs := observer.New(zapcore.WarnLevel)
			logger := zap.New(core)
			baseClient := newOfflineDockerClientForTest(zap.NewNop())
			fakeDC := &fakePrepareDockerClient{
				Client:      baseClient,
				localImages: tc.localImages,
			}

			a := NewApp(logger, tc.cmd, fakeDC, tc.opts)
			var gotArgs []string
			a.composePrepareImageFn = func(prepCtx context.Context, args []string, _ []string, _ []byte) error {
				if dl, hasDeadline := prepCtx.Deadline(); hasDeadline {
					t.Errorf("composePrepareImageFn received imposed deadline %v; build/pull must be bounded by caller ctx only", dl)
				}
				gotArgs = append([]string(nil), args...)
				if len(args) >= 2 {
					fakeDC.events = append(fakeDC.events, "prepare:"+args[len(args)-2]+":"+args[len(args)-1])
				}
				return tc.prepErr
			}

			if err := a.SetupCompose(context.Background(), nil); err != nil {
				t.Fatalf("SetupCompose: %v", err)
			}
			if a.composeDoc != nil {
				t.Cleanup(a.composeDoc.CleanupAppTLSDir)
			}

			if tc.wantAction == "" {
				if len(gotArgs) != 0 {
					t.Fatalf("expected no pre-build/pull, got args=%v", gotArgs)
				}
			} else {
				wantTail := []string{tc.wantAction, "app"}
				if len(gotArgs) < 2 || gotArgs[len(gotArgs)-2] != wantTail[0] || gotArgs[len(gotArgs)-1] != wantTail[1] {
					t.Fatalf("got compose prepare args %v, want tail %v", gotArgs, wantTail)
				}
				wantOrder := []string{"prepare:" + tc.wantAction + ":app", "modify:app"}
				if strings.Join(fakeDC.events, ",") != strings.Join(wantOrder, ",") {
					t.Fatalf("event order = %v, want %v", fakeDC.events, wantOrder)
				}
			}

			if tc.wantWarn {
				warns := logs.FilterMessage("could not prepare app container image before trust-store extraction; app trust roots may not be merged with Keploy CA").All()
				if len(warns) != 1 || warns[0].ContextMap()["service"] != "app" {
					t.Fatalf("expected 1 Warn naming service=app, got %v", logs.All())
				}
			}
		})
	}
}

func newOfflineDockerClientForTest(logger *zap.Logger) docker.Client {
	idc, err := docker.New(logger, config.New())
	if err == nil && idc != nil {
		return idc
	}
	return &docker.Impl{}
}

func TestComposeImageTail_BoundsLinesBytesCarriageReturnAndConcurrency(t *testing.T) {
	tail := newComposeImageTail(3, 40)
	w1 := tail.newStreamWriter()
	w2 := tail.newStreamWriter()

	_, _ = w1.Write([]byte("line-1\n\n  \r\nline-2\rline-3\n"))
	_, _ = w2.Write([]byte("line-4-unterminated"))

	got := tail.String()
	want := "line-2\nline-3\nline-4-unterminated"
	if got != want {
		t.Fatalf("tail.String() = %q, want %q", got, want)
	}

	// Single oversized line is capped and still retained as the most recent line.
	huge := newComposeImageTail(5, 64)
	wh := huge.newStreamWriter()
	_, _ = wh.Write([]byte(strings.Repeat("x", maxComposeImageLineBytes+200) + "\n"))
	if gotLen := len(huge.String()); gotLen != maxComposeImageLineBytes {
		t.Fatalf("oversized single line len = %d, want %d", gotLen, maxComposeImageLineBytes)
	}

	// Byte cap evicts oldest lines while preserving the newest.
	byCap := newComposeImageTail(10, 20)
	wb := byCap.newStreamWriter()
	_, _ = wb.Write([]byte("aaaaaaaaaa\nbbbbbbbbbb\ncccccccccc\n"))
	if got := byCap.String(); got != "bbbbbbbbbb\ncccccccccc" {
		t.Fatalf("byte-capped tail = %q, want last two lines", got)
	}

	// Concurrent writes across two streams and String() snapshots must be race-free.
	raceTail := newComposeImageTail(maxComposeImageTailLines, maxComposeImageTailBytes)
	ra := raceTail.newStreamWriter()
	rb := raceTail.newStreamWriter()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			_, _ = ra.Write([]byte("stdout-line\n"))
			_ = raceTail.String()
		}
	}()
	for i := 0; i < 50; i++ {
		_, _ = rb.Write([]byte("stderr-line\n"))
		_ = raceTail.String()
	}
	<-done
	if raceTail.String() == "" {
		t.Fatalf("expected non-empty tail after concurrent writes")
	}
}
