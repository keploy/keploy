//go:build windows

package utils

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sys/windows"
)

const (
	conptyStdinChildEnv     = "KEPLOY_CONPTY_STDIN_CHILD"
	conptyStdinChildDumpEnv = "KEPLOY_CONPTY_STDIN_DUMP"
)

var procGetHandleInformation = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetHandleInformation")

func getHandleInformation(h windows.Handle) (uint32, error) {
	var flags uint32
	r1, _, err := procGetHandleInformation.Call(uintptr(h), uintptr(unsafe.Pointer(&flags)))
	if r1 == 0 {
		return 0, err
	}
	return flags, nil
}

// dupChildReadHandle simulates Windows CreateProcess inheriting the stdin pipe
// read handle into a child process so the parent's copy can be closed while
// the simulated child reads from its own handle.
func dupChildReadHandle(t *testing.T, readH windows.Handle) *os.File {
	t.Helper()
	cur := windows.CurrentProcess()
	var childH windows.Handle
	if err := windows.DuplicateHandle(cur, readH, cur, &childH, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		t.Fatalf("DuplicateHandle(readH): %v", err)
	}
	return os.NewFile(uintptr(childH), "conpty-stdin-child-read")
}

// TestConPTYStdinChildHelper is the real subprocess invoked by
// TestConPTYStdinRealChildEndToEnd via ExecuteCommand. It exits immediately
// during normal test runs unless KEPLOY_CONPTY_STDIN_CHILD=1 is set.
func TestConPTYStdinChildHelper(t *testing.T) {
	if os.Getenv(conptyStdinChildEnv) != "1" {
		return
	}
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read stdin failed: %v\n", err)
		os.Exit(11)
	}
	if dumpPath := os.Getenv(conptyStdinChildDumpEnv); dumpPath != "" {
		if werr := os.WriteFile(dumpPath, data, 0o600); werr != nil {
			fmt.Fprintf(os.Stderr, "write dump failed: %v\n", werr)
			os.Exit(12)
		}
	}
	sum := sha256.Sum256(data)
	hasCRLF := bytes.Contains(data, []byte("\r\n"))
	fmt.Printf("STDIN_PROOF len=%d sha256=%x crlf=%v\n", len(data), sum, hasCRLF)
	os.Exit(0)
}

func TestConPTYStdinPipeEmptyReturnsNil(t *testing.T) {
	for _, input := range [][]byte{nil, {}} {
		p, err := prepareConPTYStdinPipe(input)
		if err != nil {
			t.Fatalf("prepareConPTYStdinPipe(%v): unexpected error: %v", input, err)
		}
		if p != nil {
			t.Fatalf("prepareConPTYStdinPipe(%v): got %+v, want nil", input, p)
		}
		// Nil-receiver helpers must be safe no-ops.
		if got := p.ReadHandle(); got != 0 {
			t.Fatalf("nil ReadHandle() = %v, want 0", got)
		}
		p.CloseParentRead()
		p.StartCopy()
		select {
		case <-p.Done():
		default:
			t.Fatal("nil Done() was not closed")
		}
		p.Wait()
		if err := p.Err(); err != nil {
			t.Fatalf("nil Err() = %v, want nil", err)
		}
		p.Abort()
		p.Cleanup()
	}
}

func TestConPTYStdinPipeInheritFlags(t *testing.T) {
	p, err := prepareConPTYStdinPipe([]byte("services:\n  app:\n    image: alpine\n"))
	if err != nil {
		t.Fatalf("prepareConPTYStdinPipe: %v", err)
	}
	defer p.Cleanup()

	if p.ReadHandle() == 0 || p.ReadHandle() == windows.InvalidHandle {
		t.Fatalf("ReadHandle() = %v, want valid handle", p.ReadHandle())
	}

	readFlags, err := getHandleInformation(p.readH)
	if err != nil {
		t.Fatalf("GetHandleInformation(readH): %v", err)
	}
	if readFlags&windows.HANDLE_FLAG_INHERIT == 0 {
		t.Fatalf("readH flags = 0x%x, want HANDLE_FLAG_INHERIT (0x%x) set", readFlags, windows.HANDLE_FLAG_INHERIT)
	}

	writeFlags, err := getHandleInformation(p.writeH)
	if err != nil {
		t.Fatalf("GetHandleInformation(writeH): %v", err)
	}
	if writeFlags&windows.HANDLE_FLAG_INHERIT != 0 {
		t.Fatalf("writeH flags = 0x%x, want HANDLE_FLAG_INHERIT cleared", writeFlags)
	}

	// CloseParentRead must be idempotent and leave writeH intact until Cleanup.
	p.CloseParentRead()
	p.CloseParentRead()
	if _, err := getHandleInformation(p.writeH); err != nil {
		t.Fatalf("writeH unexpectedly closed after CloseParentRead: %v", err)
	}
}

func TestConPTYStdinPipeRawYAMLBinaryAndLargePayloadEOF(t *testing.T) {
	yamlAndBinary := []byte(
		"services:\n" +
			"  api:\n" +
			"    image: keploy/sample:latest\n" +
			"    environment:\n" +
			"      GREETING: \"hello-\xc3\xa9-\xe6\x97\xa5\xe6\x9c\xac\"\n" +
			"      RAW: \"\x00\x01\x02\x03\x1b[31m\xff\xfe\"\n",
	)
	if bytes.Contains(yamlAndBinary, []byte("\r\n")) {
		t.Fatal("test fixture must use LF line endings, not CRLF")
	}

	// Build a >128 KiB payload (192 KiB) far exceeding Windows' 4 KiB default
	// anonymous pipe buffer to prove StartCopy never deadlocks.
	large := make([]byte, 0, 192<<10)
	for len(large) < 192<<10 {
		large = append(large, yamlAndBinary...)
	}

	cases := []struct {
		name    string
		payload []byte
	}{
		{name: "yaml_utf8_binary_lf", payload: yamlAndBinary},
		{name: "large_192kib", payload: large},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inputCopy := append([]byte(nil), tc.payload...)
			p, err := prepareConPTYStdinPipe(inputCopy)
			if err != nil {
				t.Fatalf("prepareConPTYStdinPipe: %v", err)
			}
			defer p.Cleanup()

			// Mutating caller's slice after prepare must not corrupt delivered stdin.
			for i := range inputCopy {
				inputCopy[i] ^= 0xff
			}

			childRead := dupChildReadHandle(t, p.ReadHandle())
			defer func() { _ = childRead.Close() }()

			p.CloseParentRead()
			p.StartCopy()

			type readAllRes struct {
				data []byte
				err  error
			}
			readCh := make(chan readAllRes, 1)
			go func() {
				data, rerr := io.ReadAll(childRead)
				readCh <- readAllRes{data: data, err: rerr}
			}()

			var got []byte
			select {
			case r := <-readCh:
				if r.err != nil {
					t.Fatalf("io.ReadAll(childRead): %v", r.err)
				}
				got = r.data
			case <-time.After(10 * time.Second):
				_ = childRead.Close()
				t.Fatalf("io.ReadAll(childRead) timed out after 10s (EOF not delivered)")
			}
			if !bytes.Equal(got, tc.payload) {
				t.Fatalf("received %d bytes (want %d); bytes differ", len(got), len(tc.payload))
			}

			select {
			case <-p.Done():
			case <-time.After(10 * time.Second):
				t.Fatalf("p.Wait() timed out after 10s")
			}
			if err := p.Err(); err != nil {
				t.Fatalf("p.Err() = %v, want nil", err)
			}
		})
	}
}

func TestConPTYStdinPipeSlowReaderWaitNoTruncation(t *testing.T) {
	// Payload exceeds both Windows' default 4 KiB pipe buffer and the 64 KiB
	// write chunk so multiple blocking WriteFile calls are required.
	line := []byte("services:\n  slow:\n    image: alpine:latest\n    command: [\"cat\"]\n")
	payload := make([]byte, 0, 80<<10)
	for len(payload) < 80<<10 {
		payload = append(payload, line...)
	}

	p, err := prepareConPTYStdinPipe(payload)
	if err != nil {
		t.Fatalf("prepareConPTYStdinPipe: %v", err)
	}
	defer p.Cleanup()

	childRead := dupChildReadHandle(t, p.ReadHandle())
	defer func() { _ = childRead.Close() }()

	p.CloseParentRead()
	p.StartCopy()

	// Read slowly in 8 KiB chunks with sleeps totaling >600ms (exceeding
	// conptyStdinAbortWait = 500ms) while Wait() awaits full delivery.
	type readResult struct {
		data    []byte
		elapsed time.Duration
		err     error
	}
	readCh := make(chan readResult, 1)
	go func() {
		start := time.Now()
		var out bytes.Buffer
		buf := make([]byte, 8<<10)
		for {
			n, rerr := childRead.Read(buf)
			if n > 0 {
				out.Write(buf[:n])
			}
			if rerr == io.EOF {
				readCh <- readResult{data: out.Bytes(), elapsed: time.Since(start)}
				return
			}
			if rerr != nil {
				readCh <- readResult{err: rerr, elapsed: time.Since(start)}
				return
			}
			time.Sleep(70 * time.Millisecond)
		}
	}()

	select {
	case <-p.Done():
	case <-time.After(10 * time.Second):
		_ = childRead.Close()
		t.Fatal("p.Wait() timed out after 10s for slow reader")
	}

	var res readResult
	select {
	case res = <-readCh:
	case <-time.After(10 * time.Second):
		_ = childRead.Close()
		t.Fatal("slow reader did not reach EOF within 10s")
	}
	if res.err != nil {
		t.Fatalf("slow reader error: %v", res.err)
	}
	if res.elapsed < 600*time.Millisecond {
		t.Fatalf("slow reader finished too fast (%s); want >= 600ms to exceed abort wait", res.elapsed)
	}
	if !bytes.Equal(res.data, payload) {
		t.Fatalf("slow reader truncated or altered payload: got %d bytes, want %d bytes", len(res.data), len(payload))
	}
	if err := p.Err(); err != nil {
		t.Fatalf("p.Err() = %v, want nil", err)
	}
}

func TestConPTYStdinPipeCleanupBeforeStartCopy(t *testing.T) {
	p, err := prepareConPTYStdinPipe([]byte("services:\n  db:\n    image: postgres:16\n"))
	if err != nil {
		t.Fatalf("prepareConPTYStdinPipe: %v", err)
	}
	if p.done != nil {
		t.Fatal("p.done should be nil before StartCopy")
	}

	// Idempotent Cleanup / Abort before StartCopy must close both handles
	// cleanly without panicking or double-closing.
	p.Cleanup()
	p.Abort()
	p.Cleanup()

	// Starting copy after Cleanup must be a safe no-op and never panic.
	p.StartCopy()
	select {
	case <-p.Done():
	default:
		t.Fatal("Done() should be immediately ready when StartCopy runs after Cleanup")
	}
	if err := p.Err(); err != nil {
		t.Fatalf("p.Err() = %v, want nil", err)
	}
}

func TestConPTYStdinPipeEarlyReaderCloseExitsPromptly(t *testing.T) {
	payload := bytes.Repeat([]byte("line: early-close-test-payload\n"), 5000) // ~155 KiB
	p, err := prepareConPTYStdinPipe(payload)
	if err != nil {
		t.Fatalf("prepareConPTYStdinPipe: %v", err)
	}
	defer p.Cleanup()

	childRead := dupChildReadHandle(t, p.ReadHandle())
	p.StartCopy()

	buf := make([]byte, 16)
	if _, err := io.ReadFull(childRead, buf); err != nil {
		_ = childRead.Close()
		t.Fatalf("io.ReadFull(16): %v", err)
	}
	if !bytes.Equal(buf, payload[:16]) {
		_ = childRead.Close()
		t.Fatalf("first 16 bytes = %q, want %q", buf, payload[:16])
	}
	if err := childRead.Close(); err != nil {
		t.Fatalf("childRead.Close: %v", err)
	}

	select {
	case <-p.Done():
	case <-time.After(1 * time.Second):
		t.Fatal("StartCopy writer goroutine hung after reader closed early")
	}
	if err := p.Err(); err != nil {
		t.Fatalf("p.Err() after early reader close = %v, want nil", err)
	}
}

func TestConPTYStdinPipeAbortUnblocksHungReader(t *testing.T) {
	payload := bytes.Repeat([]byte("line: hung-reader-abort-test\n"), 5000) // ~145 KiB
	p, err := prepareConPTYStdinPipe(payload)
	if err != nil {
		t.Fatalf("prepareConPTYStdinPipe: %v", err)
	}

	childRead := dupChildReadHandle(t, p.ReadHandle())
	defer func() { _ = childRead.Close() }()

	p.StartCopy()

	// Give the writer goroutine a moment to fill the pipe buffer and block in
	// WriteFile while childRead reads nothing.
	time.Sleep(30 * time.Millisecond)

	abortDone := make(chan struct{})
	go func() {
		p.Abort()
		close(abortDone)
	}()

	select {
	case <-abortDone:
	case <-time.After(1 * time.Second):
		t.Fatal("Abort() did not unblock hung WriteFile within 1s")
	}
	select {
	case <-p.Done():
	case <-time.After(1 * time.Second):
		t.Fatal("Done() was not closed promptly after Abort()")
	}
	if err := p.Err(); err != nil {
		t.Fatalf("p.Err() after Abort() = %v, want nil", err)
	}
}

func TestConPTYStdinRealChildEndToEnd(t *testing.T) {
	exe, err := stopRowExe()
	if err != nil {
		t.Fatalf("resolve test binary path: %v", err)
	}

	// Build a docker-compose -f - style raw LF YAML payload >64 KiB (80 KiB)
	// so it spans multiple Windows pipe buffers and write chunks.
	header := []byte("services:\n  app:\n    image: alpine\n")
	chunk := []byte("    labels:\n      com.example.line: \"raw-lf-value-\xc3\xa9-0123456789\"\n")
	payload := make([]byte, 0, 80<<10)
	payload = append(payload, header...)
	for len(payload) < 80<<10 {
		payload = append(payload, chunk...)
	}
	if bytes.Contains(payload, []byte("\r\n")) {
		t.Fatal("test YAML payload must contain only LF endings")
	}
	wantSum := sha256.Sum256(payload)

	dir := t.TempDir()
	dumpPath := filepath.Join(dir, "received-stdin.yaml")
	var tee syncTeeBuffer

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmdStr := exe + " -test.run=TestConPTYStdinChildHelper$"
	res := ExecuteCommand(
		ctx,
		zap.NewNop(),
		cmdStr,
		Native,
		noOpCancel,
		15*time.Second,
		payload,
		[]string{
			conptyStdinChildEnv + "=1",
			conptyStdinChildDumpEnv + "=" + dumpPath,
		},
		WithOutputTee(func() io.Writer { return &tee }),
	)
	if res.Err != nil {
		t.Fatalf("ExecuteCommand with piped stdin failed: type=%v err=%v tee=%q", res.Type, res.Err, tee.String())
	}

	gotBytes, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatalf("read child stdin dump: %v (tee=%q)", err, tee.String())
	}
	if bytes.Contains(gotBytes, []byte("\r\n")) {
		t.Fatalf("child stdin was CRLF-mangled (len=%d)", len(gotBytes))
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("child received %d bytes (sha256=%x), want %d bytes (sha256=%x)",
			len(gotBytes), sha256.Sum256(gotBytes), len(payload), wantSum)
	}

	gotOut := tee.String()
	wantProof := fmt.Sprintf("STDIN_PROOF len=%d sha256=%x crlf=false", len(payload), wantSum)
	if !strings.Contains(gotOut, wantProof) {
		t.Fatalf("child stdout through WithOutputTee missing %q; got %q", wantProof, gotOut)
	}
	if strings.ContainsRune(gotOut, 0x1b) {
		t.Fatalf("WithOutputTee leaked ESC byte in %q", gotOut)
	}
}

func TestConPTYCloseAfterExitLogsStdinPipeError(t *testing.T) {
	closedDone := make(chan struct{})
	close(closedDone)

	t.Run("logs debug entry when stdin pipe reports unexpected write error", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		wantErr := errors.New("simulated write failure")
		sess := &conptySession{
			pid:    4242,
			logger: zap.New(core),
			stdinPipe: &conptyStdinPipe{
				writeErr: wantErr,
			},
			resizeStop: make(chan struct{}),
			resizeDone: closedDone,
			exited:     make(chan struct{}),
		}
		sess.closeAfterExit()

		entries := logs.All()
		if len(entries) != 1 {
			t.Fatalf("got %d log entries, want 1: %+v", len(entries), entries)
		}
		if entries[0].Level != zapcore.DebugLevel {
			t.Fatalf("level = %v, want Debug", entries[0].Level)
		}
		ctxMap := entries[0].ContextMap()
		if gotPID, ok := ctxMap["pid"].(int64); !ok || gotPID != 4242 {
			t.Fatalf("logged pid = %#v, want 4242", ctxMap["pid"])
		}
		if gotErr, ok := ctxMap["error"].(string); !ok || !strings.Contains(gotErr, wantErr.Error()) {
			t.Fatalf("logged error = %#v, want %q", ctxMap["error"], wantErr.Error())
		}
	})

	t.Run("silent when stdin pipe has no error or logger is nil", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		sessOK := &conptySession{
			pid:        4243,
			logger:     zap.New(core),
			stdinPipe:  &conptyStdinPipe{},
			resizeStop: make(chan struct{}),
			resizeDone: closedDone,
			exited:     make(chan struct{}),
		}
		sessOK.closeAfterExit()
		if got := logs.Len(); got != 0 {
			t.Fatalf("got %d log entries for clean stdin pipe, want 0", got)
		}

		sessNilLogger := &conptySession{
			pid:        4244,
			logger:     nil,
			stdinPipe:  &conptyStdinPipe{writeErr: errors.New("ignored without logger")},
			resizeStop: make(chan struct{}),
			resizeDone: closedDone,
			exited:     make(chan struct{}),
		}
		sessNilLogger.closeAfterExit()
	})
}
