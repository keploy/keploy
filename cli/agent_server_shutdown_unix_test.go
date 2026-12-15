//go:build unix

package cli

import (
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	agentServerDrainHelperPortEnv    = "KEPLOY_TEST_AGENT_SERVER_DRAIN_PORT"
	agentServerWedgeHelperDirEnv     = "KEPLOY_TEST_AGENT_SERVER_WEDGE_DIR"
	agentServerStateNewHelperPortEnv = "KEPLOY_TEST_AGENT_SERVER_STATENEW_PORT"
	agentServerSlowHelperPortEnv     = "KEPLOY_TEST_AGENT_SERVER_SLOW_PORT"
)

type drainTestAgentSvc struct {
	agent.Service
	port  int
	mocks chan *models.Mock
}

func (s *drainTestAgentSvc) Setup(ctx context.Context, startCh chan int) error {
	select {
	case startCh <- s.port:
	case <-ctx.Done():
		return nil
	}
	<-ctx.Done()
	// Deliver a trailing capture shortly after SIGTERM while Setup itself
	// returns immediately, reproducing a sidecar whose hooks tear down before
	// StartAgentServer completes its Phase 2 frame-stream drain.
	go func() {
		time.Sleep(150 * time.Millisecond)
		s.mocks <- &models.Mock{Name: "during-drain", Kind: models.HTTP}
	}()
	return context.Canceled
}

func (s *drainTestAgentSvc) GetOutgoing(_ context.Context, _ models.OutgoingOptions) (<-chan *models.Mock, error) {
	return s.mocks, nil
}

// TestAgentJoinsServerDrainOnSIGTERM verifies that a real `keploy agent`
// subprocess receiving SIGTERM waits for routes.StartAgentServer to finish
// draining open unheld recording frame streams (delivering trailing captures
// and the StreamEndKind marker) before exiting.
func TestAgentJoinsServerDrainOnSIGTERM(t *testing.T) {
	if portStr := os.Getenv(agentServerDrainHelperPortEnv); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bad port %q: %v\n", portStr, err)
			os.Exit(2)
		}
		ctx := utils.NewCtx()
		mocks := make(chan *models.Mock, 16)
		mocks <- &models.Mock{Name: "before-sigterm", Kind: models.HTTP}
		svc := &drainTestAgentSvc{port: port, mocks: mocks}
		cmd := Agent(ctx, zap.NewNop(), &config.Config{}, agentSvcFactory{svc: svc}, agentFlags{})
		if err := cmd.RunE(cmd, nil); err != nil {
			fmt.Fprintf(os.Stderr, "RunE: %v\n", err)
			os.Exit(3)
		}
		os.Exit(utils.ErrCode)
	}

	t.Parallel()

	port := testnet.ReservedPort(t)
	child := exec.Command(os.Args[0], "-test.run=^TestAgentJoinsServerDrainOnSIGTERM$")
	child.Env = append(os.Environ(),
		agentServerDrainHelperPortEnv+"="+strconv.Itoa(port),
		token.Env+"="+testAgentToken,
	)
	out := &agentOutput{}
	child.Stdout, child.Stderr = out, out
	if err := child.Start(); err != nil {
		t.Fatalf("start agent subprocess: %v", err)
	}
	exited := make(chan error, 1)
	reaped := make(chan struct{})
	go func() {
		defer close(reaped)
		exited <- child.Wait()
	}()
	t.Cleanup(func() {
		_ = child.Process.Kill()
		<-reaped
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d/agent", port)
	waitAgentHealth(t, baseURL, exited, out)

	req, err := http.NewRequest(http.MethodPost, baseURL+"/outgoing", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("build /agent/outgoing request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testAgentToken)

	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatalf("POST /agent/outgoing: %v\n%s", err, out.String())
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /agent/outgoing status %d: %s\n%s", resp.StatusCode, body, out.String())
	}

	type streamResult struct {
		names  []string
		sawEnd bool
		err    error
	}
	firstFrame := make(chan struct{})
	streamDone := make(chan streamResult, 1)
	go func() {
		dec := gob.NewDecoder(resp.Body)
		var res streamResult
		signaled := false
		for {
			var m models.Mock
			if derr := dec.Decode(&m); derr != nil {
				if !errors.Is(derr, io.EOF) {
					res.err = derr
				}
				streamDone <- res
				return
			}
			if m.Kind == models.StreamEndKind {
				res.sawEnd = true
				continue
			}
			res.names = append(res.names, m.Name)
			if !signaled && m.Name == "before-sigterm" {
				signaled = true
				close(firstFrame)
			}
		}
	}()

	select {
	case <-firstFrame:
	case err := <-exited:
		exited <- err
		t.Fatalf("agent exited before sending initial frame: %v\n%s", err, out.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for initial outgoing frame\n%s", out.String())
	}

	sigAt := time.Now()
	if err := child.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}

	var res streamResult
	select {
	case res = <-streamDone:
	case <-time.After(20 * time.Second):
		t.Fatalf("outgoing stream did not finish draining after SIGTERM\n%s", out.String())
	}

	st := awaitAgentEnd(t, child, exited, out)
	if elapsed := time.Since(sigAt); elapsed > 2*time.Second {
		t.Fatalf("agent took %v to exit on SIGTERM with idle unheld stream; expected prompt exit after quiet window\n%s", elapsed, out.String())
	}
	if res.err != nil {
		t.Fatalf("outgoing stream decode error after SIGTERM: %v (names=%v sawEnd=%v)\n%s", res.err, res.names, res.sawEnd, out.String())
	}
	want := []string{"before-sigterm", "during-drain"}
	if !reflect.DeepEqual(res.names, want) {
		t.Fatalf("received mocks %v, want %v (sawEnd=%v)\n%s", res.names, want, res.sawEnd, out.String())
	}
	if !res.sawEnd {
		t.Fatalf("missing models.StreamEndKind marker after SIGTERM (received mocks %v)\n%s", res.names, out.String())
	}
	if st.Signaled() || st.ExitStatus() != 0 {
		t.Fatalf("agent exited with %v, want exit status 0\n%s", child.ProcessState, out.String())
	}
}

func waitAgentHealth(t *testing.T, baseURL string, exited chan error, out *agentOutput) {
	t.Helper()
	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.After(15 * time.Second)
	for {
		resp, err := client.Get(baseURL + "/health")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		select {
		case err := <-exited:
			exited <- err
			t.Fatalf("agent subprocess exited before /agent/health became ready: %v\n%s", err, out.String())
		case <-deadline:
			t.Fatalf("timed out waiting for %s/health\n%s", baseURL, out.String())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// TestAgentShutdownJoinBoundedOnWedgedServer proves that even if the agent HTTP
// server goroutine wedges and ignores context cancellation on SIGTERM, the
// agent command still exits cleanly once agentServerJoinTimeout elapses instead
// of hanging past the pod's termination grace period.
func TestAgentShutdownJoinBoundedOnWedgedServer(t *testing.T) {
	if dir := os.Getenv(agentServerWedgeHelperDirEnv); dir != "" {
		const joinBound = 250 * time.Millisecond
		startAgentServer = func(_ context.Context, _ *zap.Logger, _ int, _ bool, _ http.Handler) {
			if err := os.WriteFile(filepath.Join(dir, "server-started"), nil, 0o600); err != nil {
				os.Exit(4)
			}
			// Intentionally ignore ctx.Done() to simulate a wedged server.
			select {}
		}
		agentServerJoinTimeout = func() time.Duration { return joinBound }

		encCfg := zap.NewDevelopmentEncoderConfig()
		logger := zap.New(zapcore.NewCore(
			zapcore.NewConsoleEncoder(encCfg),
			zapcore.Lock(os.Stderr),
			zap.WarnLevel,
		))
		ctx := utils.NewCtx()
		svc := servingAgent{port: 1, setupCalled: make(chan struct{})}
		cmd := Agent(ctx, logger, &config.Config{}, agentSvcFactory{svc: svc}, agentFlags{})
		if err := cmd.RunE(cmd, nil); err != nil {
			fmt.Fprintf(os.Stderr, "RunE: %v\n", err)
			os.Exit(3)
		}
		os.Exit(utils.ErrCode)
	}

	t.Parallel()

	dir := t.TempDir()
	child := exec.Command(os.Args[0], "-test.run=^TestAgentShutdownJoinBoundedOnWedgedServer$")
	child.Env = append(os.Environ(),
		agentServerWedgeHelperDirEnv+"="+dir,
		token.Env+"="+testAgentToken,
	)
	out := &agentOutput{}
	child.Stdout, child.Stderr = out, out
	if err := child.Start(); err != nil {
		t.Fatalf("start wedged-server subprocess: %v", err)
	}
	exited := make(chan error, 1)
	reaped := make(chan struct{})
	go func() {
		defer close(reaped)
		exited <- child.Wait()
	}()
	t.Cleanup(func() {
		_ = child.Process.Kill()
		<-reaped
	})

	waitForMark(t, dir, "server-started", exited, out)

	sigAt := time.Now()
	if err := child.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}

	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatalf("wedged agent did not exit within bounded shutdown timeout\n%s", out.String())
	}
	elapsed := time.Since(sigAt)
	if elapsed < 180*time.Millisecond {
		t.Fatalf("agent exited too early (%v) before the 250ms join bound\n%s", elapsed, out.String())
	}
	st := child.ProcessState.Sys().(syscall.WaitStatus)
	if st.Signaled() || st.ExitStatus() != 0 {
		t.Fatalf("agent exited with %v, want exit status 0\n%s", child.ProcessState, out.String())
	}
	if !strings.Contains(out.String(), "agent HTTP server did not finish shutting down within timeout") {
		t.Fatalf("expected timeout warning in agent stderr, got:\n%s", out.String())
	}
}

// TestAgentShutdownClosesIdleNewConnPromptlyOnSIGTERM verifies that a real
// `keploy agent` subprocess with an open spare TCP connection that never sent
// an HTTP request (http.StateNew) exits promptly on SIGTERM instead of waiting
// 5-6 seconds in net/http.Server.Shutdown.
func TestAgentShutdownClosesIdleNewConnPromptlyOnSIGTERM(t *testing.T) {
	if portStr := os.Getenv(agentServerStateNewHelperPortEnv); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bad port %q: %v\n", portStr, err)
			os.Exit(2)
		}
		ctx := utils.NewCtx()
		svc := servingAgent{port: port, setupCalled: make(chan struct{})}
		cmd := Agent(ctx, zap.NewNop(), &config.Config{}, agentSvcFactory{svc: svc}, agentFlags{})
		if err := cmd.RunE(cmd, nil); err != nil {
			fmt.Fprintf(os.Stderr, "RunE: %v\n", err)
			os.Exit(3)
		}
		os.Exit(utils.ErrCode)
	}

	t.Parallel()

	port := testnet.ReservedPort(t)
	child := exec.Command(os.Args[0], "-test.run=^TestAgentShutdownClosesIdleNewConnPromptlyOnSIGTERM$")
	child.Env = append(os.Environ(),
		agentServerStateNewHelperPortEnv+"="+strconv.Itoa(port),
		token.Env+"="+testAgentToken,
	)
	out := &agentOutput{}
	child.Stdout, child.Stderr = out, out
	if err := child.Start(); err != nil {
		t.Fatalf("start agent subprocess: %v", err)
	}
	exited := make(chan error, 1)
	reaped := make(chan struct{})
	go func() {
		defer close(reaped)
		exited <- child.Wait()
	}()
	t.Cleanup(func() {
		_ = child.Process.Kill()
		<-reaped
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d/agent", port)
	waitAgentHealth(t, baseURL, exited, out)

	spare, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("dial spare connection: %v", err)
	}
	defer func() { _ = spare.Close() }()
	time.Sleep(50 * time.Millisecond)

	sigAt := time.Now()
	if err := child.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}

	st := awaitAgentEnd(t, child, exited, out)
	if elapsed := time.Since(sigAt); elapsed > 1500*time.Millisecond {
		t.Fatalf("agent took %v to exit on SIGTERM with a spare StateNew connection; expected prompt close\n%s", elapsed, out.String())
	}
	if st.Signaled() || st.ExitStatus() != 0 {
		t.Fatalf("agent exited with %v, want exit status 0\n%s", child.ProcessState, out.String())
	}
}

type pacedStreamReader struct {
	r    io.Reader
	rate int64 // bytes/sec
}

func (s *pacedStreamReader) Read(p []byte) (int, error) {
	if len(p) > 32<<10 {
		p = p[:32<<10]
	}
	n, err := s.r.Read(p)
	if s.rate > 0 && n > 0 {
		time.Sleep(time.Duration(int64(n) * int64(time.Second) / s.rate))
	}
	return n, err
}

type slowDrainAgentSvc struct {
	agent.Service
	port  int
	mocks chan *models.Mock
}

func (s *slowDrainAgentSvc) Setup(ctx context.Context, startCh chan int) error {
	select {
	case startCh <- s.port:
	case <-ctx.Done():
		return nil
	}
	<-ctx.Done()
	return context.Canceled
}

func (s *slowDrainAgentSvc) GetOutgoing(_ context.Context, _ models.OutgoingOptions) (<-chan *models.Mock, error) {
	return s.mocks, nil
}

// TestAgentShutdownDrainsSlowClientOnSIGTERM verifies that a real `keploy agent`
// subprocess receiving SIGTERM delivers an entire queued backlog plus the
// StreamEndKind marker to a slow reader whose drain lasts well past the short
// quiet window.
func TestAgentShutdownDrainsSlowClientOnSIGTERM(t *testing.T) {
	const backlogCount = 48
	const expectedFrames = backlogCount + 1

	if portStr := os.Getenv(agentServerSlowHelperPortEnv); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bad port %q: %v\n", portStr, err)
			os.Exit(2)
		}
		ctx := utils.NewCtx()
		mocks := make(chan *models.Mock, expectedFrames+4)
		mocks <- &models.Mock{Name: "before", Kind: models.HTTP}
		body := strings.Repeat("a", 64<<10)
		for i := range backlogCount {
			mocks <- &models.Mock{
				Name: "backlog-" + strconv.Itoa(i),
				Kind: models.HTTP,
				Spec: models.MockSpec{HTTPResp: &models.HTTPResp{Body: body}},
			}
		}
		svc := &slowDrainAgentSvc{port: port, mocks: mocks}
		cmd := Agent(ctx, zap.NewNop(), &config.Config{}, agentSvcFactory{svc: svc}, agentFlags{})
		if err := cmd.RunE(cmd, nil); err != nil {
			fmt.Fprintf(os.Stderr, "RunE: %v\n", err)
			os.Exit(3)
		}
		os.Exit(utils.ErrCode)
	}

	t.Parallel()

	port := testnet.ReservedPort(t)
	child := exec.Command(os.Args[0], "-test.run=^TestAgentShutdownDrainsSlowClientOnSIGTERM$")
	child.Env = append(os.Environ(),
		agentServerSlowHelperPortEnv+"="+strconv.Itoa(port),
		token.Env+"="+testAgentToken,
	)
	out := &agentOutput{}
	child.Stdout, child.Stderr = out, out
	if err := child.Start(); err != nil {
		t.Fatalf("start agent subprocess: %v", err)
	}
	exited := make(chan error, 1)
	reaped := make(chan struct{})
	go func() {
		defer close(reaped)
		exited <- child.Wait()
	}()
	t.Cleanup(func() {
		_ = child.Process.Kill()
		<-reaped
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d/agent", port)
	waitAgentHealth(t, baseURL, exited, out)

	req, err := http.NewRequest(http.MethodPost, baseURL+"/outgoing", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("build /agent/outgoing request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testAgentToken)

	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatalf("POST /agent/outgoing: %v\n%s", err, out.String())
	}
	defer func() { _ = resp.Body.Close() }()

	type slowRes struct {
		frames int
		sawEnd bool
		err    error
	}
	firstFrame := make(chan struct{})
	streamDone := make(chan slowRes, 1)
	go func() {
		// ~3 MiB at 2 MiB/s takes ~1.5s, well past the 250ms quiet window.
		dec := gob.NewDecoder(&pacedStreamReader{r: resp.Body, rate: 2 << 20})
		var res slowRes
		for {
			var m models.Mock
			if derr := dec.Decode(&m); derr != nil {
				if !errors.Is(derr, io.EOF) {
					res.err = derr
				}
				streamDone <- res
				return
			}
			if m.Kind == models.StreamEndKind {
				res.sawEnd = true
				continue
			}
			res.frames++
			if res.frames == 1 {
				close(firstFrame)
			}
		}
	}()

	select {
	case <-firstFrame:
	case err := <-exited:
		exited <- err
		t.Fatalf("agent exited before sending initial frame: %v\n%s", err, out.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for initial outgoing frame\n%s", out.String())
	}

	if err := child.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}

	var res slowRes
	select {
	case res = <-streamDone:
	case <-time.After(20 * time.Second):
		t.Fatalf("slow outgoing stream did not finish draining after SIGTERM\n%s", out.String())
	}

	st := awaitAgentEnd(t, child, exited, out)
	if res.err != nil {
		t.Fatalf("slow outgoing stream decode error: %v (frames=%d/%d sawEnd=%v)\n%s",
			res.err, res.frames, expectedFrames, res.sawEnd, out.String())
	}
	if res.frames != expectedFrames || !res.sawEnd {
		t.Fatalf("slow outgoing stream got frames=%d/%d sawEnd=%v, want %d/%d sawEnd=true\n%s",
			res.frames, expectedFrames, res.sawEnd, expectedFrames, expectedFrames, out.String())
	}
	if st.Signaled() || st.ExitStatus() != 0 {
		t.Fatalf("agent exited with %v, want exit status 0\n%s", child.ProcessState, out.String())
	}
}
