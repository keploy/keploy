//go:build unix

package app

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/models"
	keployLog "go.keploy.io/server/v3/utils/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type streamLineEvent struct {
	text string
	at   time.Time
}

type consolePipeCapture struct {
	mu      sync.Mutex
	lines   []streamLineEvent
	notify  chan struct{}
	done    chan struct{}
	writeFd *os.File
	readFd  *os.File
	oldOut  *os.File
	oldErr  *os.File
	closed  bool
}

func captureConsolePipes(t *testing.T) *consolePipeCapture {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	c := &consolePipeCapture{
		notify:  make(chan struct{}, 64),
		done:    make(chan struct{}),
		writeFd: w,
		readFd:  r,
		oldOut:  os.Stdout,
		oldErr:  os.Stderr,
	}
	os.Stdout = w
	os.Stderr = w
	go func() {
		defer close(c.done)
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			ev := streamLineEvent{text: sc.Text(), at: time.Now()}
			c.mu.Lock()
			c.lines = append(c.lines, ev)
			c.mu.Unlock()
			select {
			case c.notify <- struct{}{}:
			default:
			}
		}
	}()
	t.Cleanup(func() {
		c.restoreAndDrain()
	})
	return c
}

func (c *consolePipeCapture) restoreAndDrain() {
	c.mu.Lock()
	already := c.closed
	c.closed = true
	c.mu.Unlock()
	if already {
		return
	}
	os.Stdout = c.oldOut
	os.Stderr = c.oldErr
	_ = c.writeFd.Close()
	<-c.done
	_ = c.readFd.Close()
}

func (c *consolePipeCapture) waitForLine(substr string, timeout time.Duration) (streamLineEvent, bool) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		for _, ev := range c.lines {
			if strings.Contains(ev.text, substr) {
				c.mu.Unlock()
				return ev, true
			}
		}
		c.mu.Unlock()
		select {
		case <-c.notify:
		case <-deadline.C:
			return streamLineEvent{}, false
		}
	}
}

func (c *consolePipeCapture) snapshotLines() []streamLineEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]streamLineEvent, len(c.lines))
	copy(out, c.lines)
	return out
}

func installFakeDockerScript(t *testing.T, script string) {
	t.Helper()
	binDir := t.TempDir()
	dockerPath := filepath.Join(binDir, "docker")
	if err := os.WriteFile(dockerPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func setupComposeWorkdir(t *testing.T, composeYAML string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(composeYAML), 0o644); err != nil {
		t.Fatalf("write compose file: %v", err)
	}
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })
}

// TestEnsureComposeAppImage_StreamsOutputBeforeBuildEnds proves that a slow
// (5s) `docker compose build` streams lines to the console as they are
// produced, strictly before the build exits, and announces the build at Info.
func TestEnsureComposeAppImage_StreamsOutputBeforeBuildEnds(t *testing.T) {
	t.Setenv(token.InsecureNoAuthEnv, "true")
	setupComposeWorkdir(t, "name: streamdemo\nservices:\n  app:\n    build: .\n")

	installFakeDockerScript(t, `#!/bin/sh
for i in 1 2 3 4 5; do
  printf 'build-step-%d: installing layer\n' "$i" >&2
  sleep 1
done
exit 0
`)

	cap := captureConsolePipes(t)
	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)
	fakeDC := &fakePrepareDockerClient{
		Client:      newOfflineDockerClientForTest(zap.NewNop()),
		localImages: map[string]bool{},
	}
	opts := models.SetupOptions{
		Container: "app",
		AgentPort: 16789,
		ProxyPort: 16789,
		DnsPort:   26789,
		Mode:      models.MODE_RECORD,
	}
	a := NewApp(logger, "docker compose up --build", fakeDC, opts)

	done := make(chan error, 1)
	var finishedAt time.Time
	go func() {
		err := a.SetupCompose(context.Background(), nil)
		finishedAt = time.Now()
		done <- err
	}()

	firstEv, gotBeforeEnd := cap.waitForLine("build-step-1:", 3*time.Second)
	select {
	case err := <-done:
		t.Fatalf("SetupCompose exited before streaming check completed (err=%v, gotBeforeEnd=%v)", err, gotBeforeEnd)
	default:
	}

	err := <-done
	if err != nil {
		t.Fatalf("SetupCompose: %v", err)
	}
	if a.composeDoc != nil {
		t.Cleanup(a.composeDoc.CleanupAppTLSDir)
	}
	cap.restoreAndDrain()

	if !gotBeforeEnd {
		t.Fatalf("expected build-step-1 to stream within 3s while 5s build was still running; got lines=%v", cap.snapshotLines())
	}
	if !firstEv.at.Before(finishedAt.Add(-1500 * time.Millisecond)) {
		t.Fatalf("build-step-1 arrived at %v, too close to build exit %v (not streamed live)", firstEv.at, finishedAt)
	}

	startInfos := logs.FilterMessage("Building your app's image...").All()
	if len(startInfos) != 1 || startInfos[0].ContextMap()["service"] != "app" {
		t.Fatalf("expected 1 Info banner 'Building your app's image...' for service=app, got %v", logs.All())
	}

	var allText strings.Builder
	for _, ev := range cap.snapshotLines() {
		allText.WriteString(ev.text)
		allText.WriteByte('\n')
	}
	for _, want := range []string{"build-step-1:", "build-step-2:", "build-step-3:", "build-step-4:", "build-step-5:"} {
		if !strings.Contains(allText.String(), want) {
			t.Fatalf("console output missing %q; got:\n%s", want, allText.String())
		}
	}
}

// TestEnsureComposeAppImage_FailureIncludesLastLinesAndRedacts proves that a
// failing compose build streams output live, keeps only a bounded tail in the
// Warn error, and redacts registered secrets from both the stream and the error.
func TestEnsureComposeAppImage_FailureIncludesLastLinesAndRedacts(t *testing.T) {
	t.Setenv(token.InsecureNoAuthEnv, "true")
	secret := plantedAppValue
	keployLog.SetRedactor(appCutter{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	setupComposeWorkdir(t, "name: faildemo\nservices:\n  app:\n    build: .\n")
	installFakeDockerScript(t, `#!/bin/sh
i=1
while [ "$i" -le 30 ]; do
  printf 'step-%02d: working\n' "$i" >&2
  i=$((i + 1))
done
printf 'auth token=%s\n' '`+secret+`' >&2
printf 'ERROR: pip install failed with exit code 1\n' >&2
exit 1
`)

	cap := captureConsolePipes(t)
	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)
	fakeDC := &fakePrepareDockerClient{
		Client:      newOfflineDockerClientForTest(zap.NewNop()),
		localImages: map[string]bool{},
	}
	opts := models.SetupOptions{
		Container: "app",
		AgentPort: 16789,
		ProxyPort: 16789,
		DnsPort:   26789,
		Mode:      models.MODE_RECORD,
	}
	a := NewApp(logger, "docker compose up --build", fakeDC, opts)

	if err := a.SetupCompose(context.Background(), nil); err != nil {
		t.Fatalf("SetupCompose: %v", err)
	}
	if a.composeDoc != nil {
		t.Cleanup(a.composeDoc.CleanupAppTLSDir)
	}
	cap.restoreAndDrain()

	var streamed strings.Builder
	for _, ev := range cap.snapshotLines() {
		streamed.WriteString(ev.text)
		streamed.WriteByte('\n')
	}
	if !strings.Contains(streamed.String(), "step-01: working") || !strings.Contains(streamed.String(), "ERROR: pip install failed") {
		t.Fatalf("expected live console output to contain build lines; got:\n%s", streamed.String())
	}
	if strings.Contains(streamed.String(), secret) {
		t.Fatalf("live console output leaked secret")
	}

	warns := logs.FilterMessage("could not prepare app container image before trust-store extraction; app trust roots may not be merged with Keploy CA").All()
	if len(warns) != 1 {
		t.Fatalf("expected 1 Warn on failed build, got %v", logs.All())
	}
	errStr, _ := warns[0].ContextMap()["error"].(string)
	if !strings.Contains(errStr, "step-30: working") || !strings.Contains(errStr, "ERROR: pip install failed with exit code 1") {
		t.Fatalf("Warn error missing trailing lines: %q", errStr)
	}
	if strings.Contains(errStr, "step-01: working") {
		t.Fatalf("Warn error was not bounded to trailing lines (still contained step-01): %q", errStr)
	}
	if strings.Contains(errStr, secret) {
		t.Fatalf("Warn error leaked secret: %q", errStr)
	}
	if !strings.Contains(errStr, "auth token=***") {
		t.Fatalf("Warn error did not apply redactor to tail: %q", errStr)
	}
}

// TestEnsureComposeAppImage_PullAnnouncesAndStreamsAndRespectsCancel verifies
// that image pulls also announce and stream live, and honor ctx cancellation.
func TestEnsureComposeAppImage_PullAnnouncesAndStreamsAndRespectsCancel(t *testing.T) {
	t.Setenv(token.InsecureNoAuthEnv, "true")
	setupComposeWorkdir(t, "services:\n  app:\n    image: registry.example/app:2\n")

	installFakeDockerScript(t, `#!/bin/sh
printf 'pull-layer-1: downloading\n' >&2
exec sleep 30
`)

	cap := captureConsolePipes(t)
	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)
	fakeDC := &fakePrepareDockerClient{
		Client:      newOfflineDockerClientForTest(zap.NewNop()),
		localImages: map[string]bool{},
	}
	opts := models.SetupOptions{
		Container: "app",
		AgentPort: 16789,
		ProxyPort: 16789,
		DnsPort:   26789,
		Mode:      models.MODE_RECORD,
	}
	a := NewApp(logger, "docker compose up", fakeDC, opts)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	start := time.Now()
	done := make(chan error, 1)
	go func() {
		done <- a.SetupCompose(ctx, nil)
	}()

	_, ok := cap.waitForLine("pull-layer-1:", 5*time.Second)
	cancel()
	err := <-done
	elapsed := time.Since(start)
	if a.composeDoc != nil {
		t.Cleanup(a.composeDoc.CleanupAppTLSDir)
	}
	cap.restoreAndDrain()

	if !ok {
		t.Fatalf("expected pull-layer-1 to stream before ctx cancel (err=%v)", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("SetupCompose took %v after ctx cancel; expected prompt exit", elapsed)
	}
	pullInfos := logs.FilterMessage("Pulling your app's image...").All()
	if len(pullInfos) != 1 || pullInfos[0].ContextMap()["service"] != "app" {
		t.Fatalf("expected 1 Info banner 'Pulling your app's image...' for service=app, got %v", logs.All())
	}
}
