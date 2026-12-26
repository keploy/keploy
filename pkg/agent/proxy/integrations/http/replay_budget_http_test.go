package http

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/async"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestAdmitRespectsReplayBudgetWithoutReentrantDeadlock(t *testing.T) {
	b := integrations.NewReplayBudget(2<<20, 4<<20)

	// Fill the entire 2 MiB budget.
	holder, err := b.Acquire(context.Background(), 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()

	// Without an active request lease in ctx, admit() for > heavyCallBytes must
	// wait on ReplayBudget and time out cleanly on ctx deadline.
	ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 80*time.Millisecond)
	defer cancel()
	if _, _, err := admit(ctx, nil, heavyCallBytes+1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("admit without active lease: err=%v, want context.DeadlineExceeded", err)
	}

	// With an active non-zero request lease already held (as decodeHTTP sets
	// after pre-buffer admission), admit() MUST NOT re-acquire ReplayBudget
	// (no nested AB-BA deadlock).
	ctxWithLease := integrations.WithActiveReplayLease(integrations.WithReplayBudget(context.Background(), b), holder)
	_, end, err := admit(ctxWithLease, nil, heavyCallBytes+1)
	if err != nil {
		t.Fatalf("admit with active lease failed unexpectedly: %v", err)
	}
	end()
}

func TestDecodeHTTPWaitsForBudgetBeforeSending100Continue(t *testing.T) {
	const (
		bodyBytes   = 256 << 10
		budgetBytes = 256 << 10
	)
	b := integrations.NewReplayBudget(budgetBytes, 4<<20)
	holder, err := b.Acquire(context.Background(), budgetBytes)
	if err != nil {
		t.Fatal(err)
	}

	body := `{"msg":"` + strings.Repeat("x", bodyBytes-10) + `"}`
	rec := &models.Mock{
		Version: models.GetVersion(),
		Name:    "continue-mock",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": models.HTTPClient},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://upstream/upload",
				Header: map[string]string{
					"Host":           "upstream",
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(body)),
				},
				Body: body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Length": "2"},
				Body:       "ok",
			},
		},
	}
	db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rec}}

	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- newHTTP().MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: "upstream:80"}, db, models.OutgoingOptions{})
	}()

	// Send ONLY the headers with Expect: 100-continue while the budget is full.
	hdr := fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n", len(body))
	if _, err := client.Write([]byte(hdr)); err != nil {
		t.Fatalf("write headers: %v", err)
	}

	// While budget is held, 100 Continue MUST NOT be sent.
	readCh := make(chan string, 1)
	go func() {
		br := bufio.NewReader(client)
		line, rerr := br.ReadString('\n')
		if rerr != nil {
			readCh <- "ERR:" + rerr.Error()
			return
		}
		// Consume blank line after 100 Continue status line.
		_, _ = br.ReadString('\n')
		readCh <- line
	}()

	select {
	case got := <-readCh:
		t.Fatalf("received %q before replay byte budget was released", got)
	case <-time.After(80 * time.Millisecond):
	}

	// Release budget: 100 Continue must arrive immediately, then body is accepted.
	holder.Release()
	select {
	case got := <-readCh:
		if !strings.Contains(got, "100 Continue") {
			t.Fatalf("expected 100 Continue, got %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not receive 100 Continue after budget release")
	}

	if _, err := client.Write([]byte(body)); err != nil {
		t.Fatalf("write body: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatalf("read final response: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	_ = client.Close()
	<-done
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestDecodeHTTPClientDisconnectWhileWaitingForBudget(t *testing.T) {
	const budgetBytes = 256 << 10
	b := integrations.NewReplayBudget(budgetBytes, 4<<20)
	holder, err := b.Acquire(context.Background(), budgetBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()

	// Use real loopback TCP sockets so PeerGone detects FIN cleanly.
	client, server := tcpPair(t)
	ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- newHTTP().MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: "upstream:80"}, &mockMemDb{}, models.OutgoingOptions{})
	}()

	// Send headers declaring a 256 KiB body, then close client before sending body.
	hdr := fmt.Sprintf("POST /drop HTTP/1.1\r\nHost: upstream\r\nContent-Length: %d\r\n\r\n", budgetBytes)
	if _, err := client.Write([]byte(hdr)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	_ = client.Close()

	select {
	case err := <-done:
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("expected nil/EOF on client disconnect while waiting for budget, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("decodeHTTP did not unblock when client disconnected while waiting for budget")
	}
	if got := b.InUseBytes(); got != budgetBytes {
		t.Fatalf("InUseBytes = %d, want %d (only holder)", got, budgetBytes)
	}
}

func TestDecompressLiveRequestBodyCorruptAndOversizedReleaseBudget(t *testing.T) {
	b := integrations.NewReplayBudget(512<<10, 4<<20)
	h := &HTTP{Logger: zap.NewNop()}

	t.Run("corrupt gzip returns decode error and leaks zero budget", func(t *testing.T) {
		var lease *integrations.ReplayBudgetLease
		_, err := h.decompressLiveRequestBody(context.Background(), nil, b, &lease, "gzip", []byte("not-a-gzip-stream"))
		if err == nil || errors.Is(err, pkg.ErrDecompressedTooLarge) || errors.Is(err, pkg.ErrDecodeRefused) {
			t.Fatalf("corrupt gzip err = %v, want standard decode error", err)
		}
		lease.Release()
		if got := b.InUseBytes(); got != 0 {
			t.Fatalf("InUseBytes after corrupt gzip = %d, want 0", got)
		}
	})

	t.Run("valid gzip round-trips via reserving path and releases budget", func(t *testing.T) {
		plain := bytes.Repeat([]byte("keploy-replay-"), 40000) // ~560 KiB (> 512 KiB budget)
		var gz bytes.Buffer
		gw := gzip.NewWriter(&gz)
		if _, err := gw.Write(plain); err != nil {
			t.Fatal(err)
		}
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
		var lease *integrations.ReplayBudgetLease
		out, err := h.decompressLiveRequestBody(context.Background(), nil, b, &lease, "gzip", gz.Bytes())
		if err != nil {
			t.Fatalf("valid gzip > budget failed: %v", err)
		}
		if !bytes.Equal(out, plain) {
			t.Fatalf("decoded bytes mismatch: got %d, want %d", len(out), len(plain))
		}
		if lease.Held() == 0 {
			t.Fatal("expected non-zero lease held before Release")
		}
		lease.Release()
		if got := b.InUseBytes(); got != 0 {
			t.Fatalf("InUseBytes after Release = %d, want 0", got)
		}
	})

	t.Run("medium-entropy wire above smallBypass still honors DeclaredDecompressedSize", func(t *testing.T) {
		// Build ~512 KiB of medium-entropy JSON so the gzip wire body exceeds
		// DefaultReplaySmallBypassBytes (64 KiB) while inflating > budget.
		var rawJSON bytes.Buffer
		rawJSON.WriteString(`{"items":[`)
		var x uint64 = 0x123456789abcdef1
		for i := 0; rawJSON.Len() < 512<<10; i++ {
			if i > 0 {
				rawJSON.WriteByte(',')
			}
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			fmt.Fprintf(&rawJSON, `{"i":%d,"k":"%016x"}`, i, x)
		}
		rawJSON.WriteString(`]}`)
		plain := rawJSON.Bytes()

		var gz bytes.Buffer
		gw, err := gzip.NewWriterLevel(&gz, gzip.BestSpeed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gw.Write(plain); err != nil {
			t.Fatal(err)
		}
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
		wire := gz.Bytes()
		if int64(len(wire)) <= integrations.DefaultReplaySmallBypassBytes {
			t.Fatalf("test fixture wire size = %d, want > %d", len(wire), integrations.DefaultReplaySmallBypassBytes)
		}

		// Simulate decodeHTTP having already acquired wire bytes (l.Held() > 0).
		lease, err := b.Acquire(context.Background(), int64(len(wire)))
		if err != nil {
			t.Fatal(err)
		}
		if lease.Held() != int64(len(wire)) {
			t.Fatalf("wire Held = %d, want %d", lease.Held(), len(wire))
		}

		out, err := h.decompressLiveRequestBody(context.Background(), nil, b, &lease, "gzip", wire)
		if err != nil {
			t.Fatalf("decompressLiveRequestBody with wire > smallBypass failed: %v", err)
		}
		if !bytes.Equal(out, plain) {
			t.Fatalf("decoded mismatch: got %d, want %d", len(out), len(plain))
		}
		// Lease must hold wire bytes plus the decoded buffer capacity (decoder state shrunk back).
		wantHeld := int64(len(wire)) + int64(cap(out))
		if got := lease.Held(); got != wantHeld {
			t.Fatalf("Held after decode = %d, want %d (wire + cap(out))", got, wantHeld)
		}
		lease.Release()
		if got := b.InUseBytes(); got != 0 {
			t.Fatalf("InUseBytes after Release = %d, want 0", got)
		}
	})
}

type memAnswerSpill struct {
	buf bytes.Buffer
}

func (s *memAnswerSpill) Write(p []byte) (int, error) { return s.buf.Write(p) }
func (s *memAnswerSpill) ReadAt(p []byte, off int64) (int, error) {
	b := s.buf.Bytes()
	if off >= int64(len(b)) {
		return 0, io.EOF
	}
	n := copy(p, b[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
func (s *memAnswerSpill) Size() int64  { return int64(s.buf.Len()) }
func (s *memAnswerSpill) Close() error { return nil }

func TestAnswerBytesRespectsReplayBudgetSpillThreshold(t *testing.T) {
	body := strings.Repeat(`{"field":"value","n":123456},`, 4000) // ~116 KiB
	stub := &models.Mock{
		Version: models.GetVersion(),
		Name:    "spill-threshold-mock",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://upstream/large",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type":     "application/json",
					"Content-Encoding": "gzip",
				},
				Body: body,
			},
		},
	}

	h := &HTTP{Logger: zap.NewNop()}

	run := func(spillThreshold int64) (opened int64, wire []byte) {
		var opens atomic.Int64
		ctx := supervisor.WithBodySpillOpener(context.Background(), func() (supervisor.BodySpill, error) {
			opens.Add(1)
			return &memAnswerSpill{}, nil
		})
		ctx = integrations.WithReplayBudget(ctx, integrations.NewReplayBudget(8<<20, spillThreshold))
		var out bytes.Buffer
		if _, err := h.writeMockResponse(ctx, &out, stub); err != nil {
			t.Fatalf("writeMockResponse(spill=%d): %v", spillThreshold, err)
		}
		return opens.Load(), out.Bytes()
	}

	opensLow, wireLow := run(64 << 10)
	if opensLow != 1 {
		t.Fatalf("with SpillThresholdBytes=64KiB on %d-byte body: spill opens=%d, want 1", len(body), opensLow)
	}
	opensHigh, wireHigh := run(256 << 10)
	if opensHigh != 0 {
		t.Fatalf("with SpillThresholdBytes=256KiB on %d-byte body: spill opens=%d, want 0", len(body), opensHigh)
	}
	if !bytes.Equal(wireLow, wireHigh) {
		t.Fatalf("spilled wire bytes (%d) differ from in-memory wire bytes (%d)", len(wireLow), len(wireHigh))
	}
}

func TestChunkedSingleReadBodyChargesReplayBudget(t *testing.T) {
	const (
		bodyBytes   = 128 << 10
		budgetBytes = 256 << 10
	)
	b := integrations.NewReplayBudget(budgetBytes, 4<<20)
	holder, err := b.Acquire(context.Background(), budgetBytes)
	if err != nil {
		t.Fatal(err)
	}

	payload := strings.Repeat("c", bodyBytes)
	fullChunked := fmt.Sprintf("POST /chunked HTTP/1.1\r\nHost: upstream\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(payload), payload)
	reqBuf := []byte(fullChunked)

	// Pass the already-complete chunked request so complete() returns done==true
	// on the very first iteration; it must still wait on and charge the budget.
	lease := b.NewDeferredLease()
	defer lease.Release()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- newHTTP().handleChunkedRequestsWithLease(ctx, &reqBuf, server, nil, lease)
	}()

	select {
	case err := <-doneCh:
		t.Fatalf("completed chunked request bypassed full budget (err=%v)", err)
	case <-time.After(60 * time.Millisecond):
	}

	holder.Release()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("handleChunkedRequestsWithLease failed after release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handleChunkedRequestsWithLease did not complete after holder release")
	}
	if lease.Held() == 0 {
		t.Fatal("completed chunked request left lease.Held() == 0")
	}
	lease.Release()
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("InUseBytes after release = %d, want 0", got)
	}
}

func TestDecodeHTTPCloseWriteHalfCloseUnderBudgetContention(t *testing.T) {
	// Speed up peer polling so CloseWrite tests exercise multiple poll ticks
	// deterministically without slowing down the suite.
	origPoll := clientPollEvery
	clientPollEvery = 15 * time.Millisecond
	t.Cleanup(func() { clientPollEvery = origPoll })

	const (
		bodyBytes   = 128 << 10
		budgetBytes = 128 << 10
	)

	makeRec := func(path, body, enc string, chunked bool) *models.Mock {
		hdr := map[string]string{
			"Host":         "upstream",
			"Content-Type": "application/json",
		}
		if enc != "" {
			hdr["Content-Encoding"] = enc
		}
		if !chunked {
			hdr["Content-Length"] = fmt.Sprintf("%d", len(body))
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    "halfclose-" + path,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": models.HTTPClient},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("POST"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://upstream" + path,
					Header:     hdr,
					Body:       body,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Length": "11"},
					Body:       `{"ok":true}`,
				},
			},
		}
	}

	t.Run("content_length_half_close_succeeds", func(t *testing.T) {
		b := integrations.NewReplayBudget(budgetBytes, 4<<20)
		holder, err := b.Acquire(context.Background(), budgetBytes)
		if err != nil {
			t.Fatal(err)
		}

		body := `{"msg":"` + strings.Repeat("h", bodyBytes-10) + `"}`
		db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{makeRec("/half-cl", body, "", false)}}

		client, server := tcpPair(t)
		ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 10*time.Second)
		defer cancel()

		done := make(chan error, 1)
		go func() {
			done <- newHTTP().MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: "upstream:80"}, db, models.OutgoingOptions{})
		}()

		raw := fmt.Sprintf("POST /half-cl HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		if _, err := client.Write([]byte(raw)); err != nil {
			t.Fatal(err)
		}
		if err := client.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}

		// Hold the budget across several clientPollEvery ticks while the
		// server socket is in CLOSE_WAIT.
		time.Sleep(100 * time.Millisecond)
		holder.Release()

		resp, err := http.ReadResponse(bufio.NewReader(client), nil)
		if err != nil {
			t.Fatalf("half-closed Content-Length client failed to read response: %v", err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || string(respBody) != `{"ok":true}` {
			t.Fatalf("got status=%d body=%q, want 200 {\"ok\":true}", resp.StatusCode, string(respBody))
		}
		_ = client.Close()
		<-done
		if got := b.InUseBytes(); got != 0 {
			t.Fatalf("final InUseBytes = %d, want 0", got)
		}
	})

	t.Run("chunked_half_close_succeeds", func(t *testing.T) {
		b := integrations.NewReplayBudget(budgetBytes, 4<<20)
		holder, err := b.Acquire(context.Background(), budgetBytes)
		if err != nil {
			t.Fatal(err)
		}

		body := `{"msg":"` + strings.Repeat("k", bodyBytes-10) + `"}`
		db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{makeRec("/half-ch", body, "", true)}}

		client, server := tcpPair(t)
		ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 10*time.Second)
		defer cancel()

		done := make(chan error, 1)
		go func() {
			done <- newHTTP().MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: "upstream:80"}, db, models.OutgoingOptions{})
		}()

		var raw bytes.Buffer
		raw.WriteString("POST /half-ch HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n")
		for off := 0; off < len(body); off += 32 << 10 {
			end := off + (32 << 10)
			if end > len(body) {
				end = len(body)
			}
			fmt.Fprintf(&raw, "%x\r\n%s\r\n", end-off, body[off:end])
		}
		raw.WriteString("0\r\n\r\n")
		if _, err := client.Write(raw.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := client.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}

		time.Sleep(100 * time.Millisecond)
		holder.Release()

		resp, err := http.ReadResponse(bufio.NewReader(client), nil)
		if err != nil {
			t.Fatalf("half-closed chunked client failed to read response: %v", err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || string(respBody) != `{"ok":true}` {
			t.Fatalf("got status=%d body=%q, want 200 {\"ok\":true}", resp.StatusCode, string(respBody))
		}
		_ = client.Close()
		<-done
		if got := b.InUseBytes(); got != 0 {
			t.Fatalf("final InUseBytes = %d, want 0", got)
		}
	})

	t.Run("gzip_half_close_succeeds", func(t *testing.T) {
		b := integrations.NewReplayBudget(budgetBytes, 4<<20)
		holder, err := b.Acquire(context.Background(), budgetBytes)
		if err != nil {
			t.Fatal(err)
		}

		body := `{"msg":"` + strings.Repeat("z", bodyBytes-10) + `"}`
		var gz bytes.Buffer
		gw := gzip.NewWriter(&gz)
		if _, err := gw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
		rec := makeRec("/half-gz", body, "gzip", false)
		rec.Spec.HTTPReq.Header["Content-Length"] = fmt.Sprintf("%d", gz.Len())
		db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rec}}

		client, server := tcpPair(t)
		ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 10*time.Second)
		defer cancel()

		done := make(chan error, 1)
		go func() {
			done <- newHTTP().MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: "upstream:80"}, db, models.OutgoingOptions{})
		}()

		var raw bytes.Buffer
		fmt.Fprintf(&raw, "POST /half-gz HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Encoding: gzip\r\nConnection: close\r\nContent-Length: %d\r\n\r\n", gz.Len())
		raw.Write(gz.Bytes())
		if _, err := client.Write(raw.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := client.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}

		time.Sleep(100 * time.Millisecond)
		holder.Release()

		resp, err := http.ReadResponse(bufio.NewReader(client), nil)
		if err != nil {
			t.Fatalf("half-closed gzip client failed to read response: %v", err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || string(respBody) != `{"ok":true}` {
			t.Fatalf("got status=%d body=%q, want 200 {\"ok\":true}", resp.StatusCode, string(respBody))
		}
		_ = client.Close()
		<-done
		if got := b.InUseBytes(); got != 0 {
			t.Fatalf("final InUseBytes = %d, want 0", got)
		}
	})

	t.Run("peer_reset_after_full_body_unblocks_waiter", func(t *testing.T) {
		b := integrations.NewReplayBudget(budgetBytes, 4<<20)
		holder, err := b.Acquire(context.Background(), budgetBytes)
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Release()

		body := `{"msg":"` + strings.Repeat("r", bodyBytes-10) + `"}`
		client, server := tcpPair(t)
		ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 10*time.Second)
		defer cancel()

		done := make(chan error, 1)
		go func() {
			done <- newHTTP().MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: "upstream:80"}, &mockMemDb{}, models.OutgoingOptions{})
		}()

		raw := fmt.Sprintf("POST /rst HTTP/1.1\r\nHost: upstream\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		if _, err := client.Write([]byte(raw)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Millisecond)
		// Send TCP RST (SO_LINGER=0 + Close): waiter must abort immediately.
		_ = client.(*net.TCPConn).SetLinger(0)
		_ = client.Close()

		select {
		case err := <-done:
			if err != nil && !errors.Is(err, io.EOF) {
				t.Fatalf("expected nil/EOF on peer reset, got %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("decodeHTTP did not unblock on peer reset while waiting for budget")
		}
		if got := b.InUseBytes(); got != budgetBytes {
			t.Fatalf("InUseBytes = %d, want %d", got, budgetBytes)
		}
	})
}

func TestDecodeHTTPCloseWritePrefixReaderLargeHeadersUnderBudgetContention(t *testing.T) {
	origPoll := clientPollEvery
	clientPollEvery = 10 * time.Millisecond
	t.Cleanup(func() { clientPollEvery = origPoll })

	const (
		budgetBytes = int64(2 << 20)
		bodyBytes   = 96 << 10 // > 64 KiB small bypass
	)

	largeHeaderVal := strings.Repeat("x", 5<<10) // > 4 KiB bufio peek buffer

	makeRec := func(path, body string, chunked bool) *models.Mock {
		hdr := map[string]string{
			"Host":           "upstream",
			"Content-Type":   "application/json",
			"X-Large-Header": largeHeaderVal,
		}
		if !chunked {
			hdr["Content-Length"] = fmt.Sprintf("%d", len(body))
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    "prefix-halfclose-" + path,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": models.HTTPClient},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("POST"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://upstream" + path,
					Header:     hdr,
					Body:       body,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Length": "11"},
					Body:       `{"ok":true}`,
				},
			},
		}
	}

	t.Run("large_headers_prefix_reader_half_close_succeeds", func(t *testing.T) {
		b := integrations.NewReplayBudget(budgetBytes, 4<<20)
		holder, err := b.Acquire(context.Background(), budgetBytes)
		if err != nil {
			t.Fatal(err)
		}

		body := `{"msg":"` + strings.Repeat("p", bodyBytes-10) + `"}`
		db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{makeRec("/prefix-cl", body, false)}}

		client, server := tcpPair(t)
		ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 10*time.Second)
		defer cancel()

		raw := fmt.Sprintf("POST /prefix-cl HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nX-Large-Header: %s\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", largeHeaderVal, len(body), body)
		writeDone := make(chan error, 1)
		go func() {
			if _, wErr := client.Write([]byte(raw)); wErr != nil {
				writeDone <- wErr
				return
			}
			writeDone <- client.(*net.TCPConn).CloseWrite()
		}()

		// Replicate Proxy.serveConnection's header-read path for > 4 KiB headers:
		// bufio.Reader.Peek(5) -> ReadInitialBuf -> ReadHTTPHeadersUntilEndWithPrefix
		// -> PrefixReader holding > ReadChunkSize (32 KiB) so MockOutgoing's
		// ReadInitialBuf leaves trailing body bytes buffered in userspace.
		br := bufio.NewReader(server)
		if _, err := br.Peek(5); err != nil {
			t.Fatalf("Peek(5): %v", err)
		}
		inner := &pUtil.Conn{Conn: server, Reader: br, Logger: zap.NewNop()}
		initBuf, err := pUtil.ReadInitialBuf(ctx, zap.NewNop(), inner)
		if err != nil {
			t.Fatalf("ReadInitialBuf: %v", err)
		}
		if !pUtil.HasCompleteHTTPHeaders(initBuf) {
			initBuf, err = pUtil.ReadHTTPHeadersUntilEndWithPrefix(ctx, zap.NewNop(), inner, initBuf)
			if err != nil {
				t.Fatalf("ReadHTTPHeadersUntilEndWithPrefix: %v", err)
			}
		}
		// Ensure initBuf exceeds ReadChunkSize (32 KiB) so trailing body bytes
		// deterministically remain in PrefixReader when watchClientForBudget runs.
		const wantPrefixMin = pUtil.ReadChunkSize + (4 << 10)
		for len(initBuf) < wantPrefixMin {
			more := make([]byte, wantPrefixMin-len(initBuf))
			n, rErr := inner.Read(more)
			if n > 0 {
				initBuf = append(initBuf, more[:n]...)
			}
			if rErr != nil {
				t.Fatalf("reading prefix fill: %v", rErr)
			}
		}
		pr := pUtil.NewPrefixReader(initBuf, inner)
		wrapped := &pUtil.Conn{Conn: inner, Reader: pr, Logger: zap.NewNop()}

		done := make(chan error, 1)
		go func() {
			done <- newHTTP().MockOutgoing(ctx, wrapped, &models.ConditionalDstCfg{Addr: "upstream:80"}, db, models.OutgoingOptions{})
		}()

		if err := <-writeDone; err != nil {
			t.Fatalf("client write/CloseWrite: %v", err)
		}

		// Hold the budget across several clientPollEvery ticks while the socket
		// is in CLOSE_WAIT and trailing body bytes sit in PrefixReader.
		time.Sleep(100 * time.Millisecond)
		holder.Release()

		resp, err := http.ReadResponse(bufio.NewReader(client), nil)
		if err != nil {
			t.Fatalf("half-closed PrefixReader client failed to read response: %v", err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || string(respBody) != `{"ok":true}` {
			t.Fatalf("got status=%d body=%q, want 200 {\"ok\":true}", resp.StatusCode, string(respBody))
		}
		_ = client.Close()
		<-done
		if got := b.InUseBytes(); got != 0 {
			t.Fatalf("final InUseBytes = %d, want 0", got)
		}
	})

	t.Run("large_headers_prefix_reader_truncated_half_close_cancels", func(t *testing.T) {
		b := integrations.NewReplayBudget(budgetBytes, 4<<20)
		holder, err := b.Acquire(context.Background(), budgetBytes)
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Release()

		client, server := tcpPair(t)
		ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 10*time.Second)
		defer cancel()

		// Declare 96 KiB body, write only 50 KiB, then CloseWrite().
		truncBody := strings.Repeat("t", 50<<10)
		raw := fmt.Sprintf("POST /prefix-trunc HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nX-Large-Header: %s\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", largeHeaderVal, bodyBytes, truncBody)
		writeDone := make(chan error, 1)
		go func() {
			if _, wErr := client.Write([]byte(raw)); wErr != nil {
				writeDone <- wErr
				return
			}
			writeDone <- client.(*net.TCPConn).CloseWrite()
		}()

		br := bufio.NewReader(server)
		if _, err := br.Peek(5); err != nil {
			t.Fatalf("Peek(5): %v", err)
		}
		inner := &pUtil.Conn{Conn: server, Reader: br, Logger: zap.NewNop()}
		initBuf, err := pUtil.ReadInitialBuf(ctx, zap.NewNop(), inner)
		if err != nil {
			t.Fatalf("ReadInitialBuf: %v", err)
		}
		if !pUtil.HasCompleteHTTPHeaders(initBuf) {
			initBuf, err = pUtil.ReadHTTPHeadersUntilEndWithPrefix(ctx, zap.NewNop(), inner, initBuf)
			if err != nil {
				t.Fatalf("ReadHTTPHeadersUntilEndWithPrefix: %v", err)
			}
		}
		const wantPrefixMin = pUtil.ReadChunkSize + (4 << 10)
		for len(initBuf) < wantPrefixMin {
			more := make([]byte, wantPrefixMin-len(initBuf))
			n, rErr := inner.Read(more)
			if n > 0 {
				initBuf = append(initBuf, more[:n]...)
			}
			if rErr != nil {
				t.Fatalf("reading prefix fill: %v", rErr)
			}
		}
		wrapped := &pUtil.Conn{Conn: inner, Reader: pUtil.NewPrefixReader(initBuf, inner), Logger: zap.NewNop()}

		done := make(chan error, 1)
		go func() {
			done <- newHTTP().MockOutgoing(ctx, wrapped, &models.ConditionalDstCfg{Addr: "upstream:80"}, &mockMemDb{}, models.OutgoingOptions{})
		}()

		if err := <-writeDone; err != nil {
			t.Fatalf("client write/CloseWrite: %v", err)
		}
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, io.EOF) {
				t.Fatalf("expected nil/EOF on truncated CloseWrite, got %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("decodeHTTP did not unblock on truncated CloseWrite through PrefixReader")
		}
		_ = client.Close()
		if got := b.InUseBytes(); got != budgetBytes {
			t.Fatalf("InUseBytes = %d, want %d", got, budgetBytes)
		}
	})

	t.Run("chunked_prefix_reader_buffered_terminator_half_close_succeeds", func(t *testing.T) {
		b := integrations.NewReplayBudget(budgetBytes, 4<<20)
		holder, err := b.Acquire(context.Background(), budgetBytes)
		if err != nil {
			t.Fatal(err)
		}

		body := `{"msg":"` + strings.Repeat("c", bodyBytes-10) + `"}`
		db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{makeRec("/prefix-ch", body, true)}}

		client, server := tcpPair(t)
		ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 10*time.Second)
		defer cancel()

		var raw bytes.Buffer
		fmt.Fprintf(&raw, "POST /prefix-ch HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nX-Large-Header: %s\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n", largeHeaderVal)
		for off := 0; off < len(body); off += 24 << 10 {
			end := off + (24 << 10)
			if end > len(body) {
				end = len(body)
			}
			fmt.Fprintf(&raw, "%x\r\n%s\r\n", end-off, body[off:end])
		}
		raw.WriteString("0\r\n\r\n")
		wireBytes := raw.Bytes()

		writeDone := make(chan error, 1)
		go func() {
			if _, wErr := client.Write(wireBytes); wErr != nil {
				writeDone <- wErr
				return
			}
			writeDone <- client.(*net.TCPConn).CloseWrite()
		}()

		// Drain the entire chunked request from the kernel into PrefixReader so
		// SIOCINQ == 0 while the remaining chunks + terminator sit in userspace.
		fullPrefix, err := io.ReadAll(server)
		if err != nil {
			t.Fatalf("draining server into PrefixReader: %v", err)
		}
		if err := <-writeDone; err != nil {
			t.Fatalf("client write/CloseWrite: %v", err)
		}
		wrapped := &pUtil.Conn{Conn: server, Reader: pUtil.NewPrefixReader(fullPrefix, server), Logger: zap.NewNop()}

		done := make(chan error, 1)
		go func() {
			done <- newHTTP().MockOutgoing(ctx, wrapped, &models.ConditionalDstCfg{Addr: "upstream:80"}, db, models.OutgoingOptions{})
		}()

		time.Sleep(100 * time.Millisecond)
		holder.Release()

		resp, err := http.ReadResponse(bufio.NewReader(client), nil)
		if err != nil {
			t.Fatalf("half-closed chunked PrefixReader client failed to read response: %v", err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || string(respBody) != `{"ok":true}` {
			t.Fatalf("got status=%d body=%q, want 200 {\"ok\":true}", resp.StatusCode, string(respBody))
		}
		_ = client.Close()
		<-done
		if got := b.InUseBytes(); got != 0 {
			t.Fatalf("final InUseBytes = %d, want 0", got)
		}
	})

	t.Run("opaque_reader_half_close_succeeds", func(t *testing.T) {
		b := integrations.NewReplayBudget(budgetBytes, 4<<20)
		holder, err := b.Acquire(context.Background(), budgetBytes)
		if err != nil {
			t.Fatal(err)
		}

		body := `{"msg":"` + strings.Repeat("o", bodyBytes-10) + `"}`
		db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{makeRec("/opaque-cl", body, false)}}

		client, server := tcpPair(t)
		ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 10*time.Second)
		defer cancel()

		raw := fmt.Sprintf("POST /opaque-cl HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nX-Large-Header: %s\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", largeHeaderVal, len(body), body)
		writeDone := make(chan error, 1)
		go func() {
			if _, wErr := client.Write([]byte(raw)); wErr != nil {
				writeDone <- wErr
				return
			}
			writeDone <- client.(*net.TCPConn).CloseWrite()
		}()

		// Drain everything into an opaque io.MultiReader (does not implement
		// Buffered() int) so SIOCINQ == 0; watchClientForBudget must treat it
		// conservatively like TLS and not falsely abort.
		allReq, err := io.ReadAll(server)
		if err != nil {
			t.Fatalf("draining server into MultiReader: %v", err)
		}
		if err := <-writeDone; err != nil {
			t.Fatalf("client write/CloseWrite: %v", err)
		}
		wrapped := &pUtil.Conn{Conn: server, Reader: io.MultiReader(bytes.NewReader(allReq), server), Logger: zap.NewNop()}

		done := make(chan error, 1)
		go func() {
			done <- newHTTP().MockOutgoing(ctx, wrapped, &models.ConditionalDstCfg{Addr: "upstream:80"}, db, models.OutgoingOptions{})
		}()

		time.Sleep(100 * time.Millisecond)
		holder.Release()

		resp, err := http.ReadResponse(bufio.NewReader(client), nil)
		if err != nil {
			t.Fatalf("half-closed opaque-reader client failed to read response: %v", err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || string(respBody) != `{"ok":true}` {
			t.Fatalf("got status=%d body=%q, want 200 {\"ok\":true}", resp.StatusCode, string(respBody))
		}
		_ = client.Close()
		<-done
		if got := b.InUseBytes(); got != 0 {
			t.Fatalf("final InUseBytes = %d, want 0", got)
		}
	})
}

func TestAdmitSmallBulkNeverBlockedByLargeRecordedPool(t *testing.T) {
	// Proven switch off: laxPasses calls admitMatch with
	// weight = len(liveBody) + recordedBytes(pool). ReplayBudget must charge
	// ONLY the live request body bytes, never recordings already in memory.
	t.Setenv("KEPLOY_PROVEN", "")

	const (
		nConns       = 8
		budgetBytes  = int64(2 << 20) // 2 MiB budget, held 100% full
		recordedEach = 1 << 20        // 12 x 1 MiB = 12 MiB of recorded POST bodies
		nRecorded    = 12
	)
	b := integrations.NewReplayBudget(budgetBytes, 4<<20)
	holder, err := b.Acquire(context.Background(), budgetBytes)
	if err != nil {
		t.Fatalf("holder Acquire: %v", err)
	}
	defer holder.Release()

	mocks := make([]*models.Mock, 0, nRecorded+nConns)
	// Large recorded POST bodies already sitting in memory.
	pad := strings.Repeat("p", recordedEach-64)
	for i := 0; i < nRecorded; i++ {
		body := fmt.Sprintf(`{"recorded_bulk":%d,"pad":"%s"}`, i, pad)
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("large-rec-%d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": models.HTTPClient},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("POST"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        fmt.Sprintf("http://es/_bulk/batch-%d", i),
					Header: map[string]string{
						"Host":           "es",
						"Content-Type":   "application/x-ndjson",
						"Content-Length": fmt.Sprintf("%d", len(body)),
					},
					Body: body,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Length": "11"},
					Body:       `{"ok":true}`,
				},
			},
		})
	}
	// Small (< 64 KiB) _bulk mocks whose timestamps will drift in live calls.
	smallPad := strings.Repeat("b", 16<<10)
	for i := 0; i < nConns; i++ {
		recBody := fmt.Sprintf(`{"index":{"_id":"doc-%d"},"ts":"2025-01-01T00:00:00Z","data":"%s"}`, i, smallPad)
		mocks = append(mocks, &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("small-bulk-%d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": models.HTTPClient},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("POST"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        fmt.Sprintf("http://es/_bulk/conn-%d", i),
					Header: map[string]string{
						"Host":           "es",
						"Content-Type":   "application/json",
						"Content-Length": fmt.Sprintf("%d", len(recBody)),
					},
					Body: recBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Length": "11"},
					Body:       `{"ok":true}`,
				},
			},
		})
	}

	db := &mockMemDb{updateUnFilteredReturn: true, mocks: mocks}
	ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 5*time.Second)
	defer cancel()

	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < nConns; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			client, server := net.Pipe()
			done := make(chan error, 1)
			go func() {
				defer func() { _ = server.Close() }()
				done <- newHTTP().MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: "es:9200"}, db, models.OutgoingOptions{})
			}()

			// Drifted timestamp -> enters laxPasses + admitMatch against 12+ MiB pool.
			liveBody := fmt.Sprintf(`{"index":{"_id":"doc-%d"},"ts":"2026-12-25T01:02:03Z","data":"%s"}`, idx, smallPad)
			raw := fmt.Sprintf("POST /_bulk/conn-%d HTTP/1.1\r\nHost: es\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
				idx, len(liveBody), liveBody)
			if _, werr := client.Write([]byte(raw)); werr != nil {
				t.Errorf("conn %d write: %v", idx, werr)
				_ = client.Close()
				<-done
				return
			}
			resp, rerr := http.ReadResponse(bufio.NewReader(client), nil)
			if rerr != nil {
				t.Errorf("conn %d read resp: %v", idx, rerr)
				_ = client.Close()
				<-done
				return
			}
			respBody, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != 200 || string(respBody) != `{"ok":true}` {
				t.Errorf("conn %d: status=%d body=%q, want 200 {\"ok\":true}", idx, resp.StatusCode, string(respBody))
			}
			_ = client.Close()
			<-done
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)

	// Every request must complete with ZERO ReplayBudget admission waits or
	// solo grants despite 12+ MiB of recorded POST bodies in memory.
	if waits := b.AdmissionWaits(); waits != 0 {
		t.Fatalf("AdmissionWaits = %d (elapsed=%v), want 0 (small _bulk requests must not block on recorded bytes)", waits, elapsed)
	}
	if grants := b.SoloGrants(); grants != 0 {
		t.Fatalf("SoloGrants = %d (elapsed=%v), want 0", grants, elapsed)
	}
	if got := b.InUseBytes(); got != budgetBytes {
		t.Fatalf("InUseBytes = %d, want %d (only holder; recordings must never be charged)", got, budgetBytes)
	}
}

func TestDecodeHTTPReleasesLeaseBeforeWriteHeld(t *testing.T) {
	registerStandIn(t)

	const (
		bodyBytes   = 256 << 10
		budgetBytes = 256 << 10 // exact fit for 1 call at a time
	)
	b := integrations.NewReplayBudget(budgetBytes, 4<<20)

	body1 := `{"call":"held","pad":"` + strings.Repeat("a", bodyBytes-32) + `"}`
	body2 := `{"call":"free","pad":"` + strings.Repeat("b", bodyBytes-32) + `"}`

	m1 := &models.Mock{
		Version: models.GetVersion(),
		Name:    "held-call-1",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": models.HTTPClient},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://upstream/held",
				Header: map[string]string{
					"Host":           "upstream",
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(body1)),
				},
				Body: body1,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Length": "11"},
				Body:       `{"held": 1}`,
				Marks: &models.HTTPAnswerMarks{
					Head:   releaseAt(25),
					Writes: []models.HTTPAnswerWrite{{Offset: 11, TS: releaseAt(25)}},
				},
			},
			ReqTimestampMock: releaseAt(5),
			ResTimestampMock: releaseAt(25),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimePerTest,
		},
	}
	m2 := &models.Mock{
		Version: models.GetVersion(),
		Name:    "unheld-call-2",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": models.HTTPClient},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://upstream/unheld",
				Header: map[string]string{
					"Host":           "upstream",
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(body2)),
				},
				Body: body2,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Length": "11"},
				Body:       `{"free": 2}`,
			},
		},
	}

	db := newPlacedDb(m1, m2)
	ctx, cancel := context.WithTimeout(
		integrations.WithRequestHolder(integrations.WithReplayBudget(context.Background(), b), &idleCount{}),
		10*time.Second,
	)
	defer cancel()

	// Call 1 enters writeHeld waiting for the run's place to reach releaseAt(5).
	c1, s1 := net.Pipe()
	done1 := make(chan error, 1)
	go func() {
		done1 <- newHTTP().MockOutgoing(ctx, s1, &models.ConditionalDstCfg{Addr: "upstream:80"}, db, models.OutgoingOptions{})
	}()

	raw1 := fmt.Sprintf("POST /held HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body1), body1)
	if _, err := c1.Write([]byte(raw1)); err != nil {
		t.Fatalf("call 1 write: %v", err)
	}
	db.waitHeld(t)

	// While Call 1 is actively held in writeHeld, its lease MUST ALREADY be released.
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("InUseBytes while Call 1 is in writeHeld = %d, want 0", got)
	}

	// Call 2 needs the full 256 KiB budget and must complete immediately
	// (well under the 1s stall timeout) with zero hang.
	call2Start := time.Now()
	c2, s2 := net.Pipe()
	done2 := make(chan error, 1)
	go func() {
		done2 <- newHTTP().MockOutgoing(ctx, s2, &models.ConditionalDstCfg{Addr: "upstream:80"}, db, models.OutgoingOptions{})
	}()
	raw2 := fmt.Sprintf("POST /unheld HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body2), body2)
	if _, err := c2.Write([]byte(raw2)); err != nil {
		t.Fatalf("call 2 write: %v", err)
	}
	resp2, err := http.ReadResponse(bufio.NewReader(c2), nil)
	if err != nil {
		t.Fatalf("call 2 read response: %v", err)
	}
	resp2Body, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != 200 || string(resp2Body) != `{"free": 2}` {
		t.Fatalf("call 2: status=%d body=%q, want 200 {\"free\": 2}", resp2.StatusCode, string(resp2Body))
	}
	if elapsed := time.Since(call2Start); elapsed >= 700*time.Millisecond {
		t.Fatalf("call 2 took %v while call 1 was held (lease was not released before writeHeld)", elapsed)
	}
	_ = c2.Close()
	<-done2

	// Now advance the run's place so Call 1's held answer is released cleanly.
	db.move(func(p *models.RunPlace) { p.SetEnd = true })
	resp1, err := http.ReadResponse(bufio.NewReader(c1), nil)
	if err != nil {
		t.Fatalf("call 1 read response: %v", err)
	}
	resp1Body, _ := io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	if resp1.StatusCode != 200 || string(resp1Body) != `{"held": 1}` {
		t.Fatalf("call 1: status=%d body=%q, want 200 {\"held\": 1}", resp1.StatusCode, string(resp1Body))
	}
	_ = c1.Close()
	<-done1

	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestDecompressLiveRequestBodyBrotliInPlaceUnderContention(t *testing.T) {
	// 12 MiB budget forces contention on concurrent brotli decoder state (~10 MiB each),
	// exercising in-place solo serialization without abort/restart double-decode.
	b := integrations.NewReplayBudget(12<<20, 4<<20)
	var attempts atomic.Int64
	h := &HTTP{Logger: zap.NewNop(), decompressAttempts: &attempts}

	const n = 4
	plains := make([][]byte, n)
	wires := make([][]byte, n)
	for i := 0; i < n; i++ {
		var buf bytes.Buffer
		for j := 0; buf.Len() < 512<<10; j++ {
			fmt.Fprintf(&buf, `{"stream":%d,"row":%d,"val":"%08x"}`+"\n", i, j, (i+1)*2654435761^j)
		}
		plains[i] = buf.Bytes()
		var comp bytes.Buffer
		bw := brotli.NewWriterLevel(&comp, brotli.BestSpeed)
		if _, err := bw.Write(plains[i]); err != nil {
			t.Fatal(err)
		}
		if err := bw.Close(); err != nil {
			t.Fatal(err)
		}
		wires[i] = comp.Bytes()
	}

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			lease, err := b.Acquire(context.Background(), int64(len(wires[idx])))
			if err != nil {
				t.Errorf("stream %d Acquire: %v", idx, err)
				return
			}
			defer lease.Release()
			out, err := h.decompressLiveRequestBody(context.Background(), nil, b, &lease, "br", wires[idx])
			if err != nil {
				t.Errorf("stream %d decompress: %v", idx, err)
				return
			}
			if !bytes.Equal(out, plains[idx]) {
				t.Errorf("stream %d decoded mismatch: got %d bytes, want %d", idx, len(out), len(plains[idx]))
			}
		}(i)
	}
	wg.Wait()

	// Exact 1 decoder start per request proves zero ErrDecodeRefused restarts / double-decodes.
	if got := attempts.Load(); got != n {
		t.Fatalf("brotli decoder starts = %d, want exact %d (double-decode restart occurred)", got, n)
	}
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestDecompressLiveRequestBodyZstdNoDeclaredSizeUnderContentionAndPressure(t *testing.T) {
	// Streaming zstd frames omit FrameContentSize so DeclaredDecompressedSize
	// is 0 and decompression takes the same doubling path as brotli.
	makeStreams := func(enc string, count int, minPlainBytes int) (plains, wires [][]byte) {
		plains = make([][]byte, count)
		wires = make([][]byte, count)
		for i := 0; i < count; i++ {
			var buf bytes.Buffer
			for j := 0; buf.Len() < minPlainBytes; j++ {
				fmt.Fprintf(&buf, `{"enc":%q,"stream":%d,"row":%d,"val":"%08x"}`+"\n", enc, i, j, (i+1)*2654435761^j)
			}
			plains[i] = buf.Bytes()
			var comp bytes.Buffer
			switch enc {
			case "br":
				bw := brotli.NewWriterLevel(&comp, brotli.BestSpeed)
				if _, err := bw.Write(plains[i]); err != nil {
					t.Fatal(err)
				}
				if err := bw.Close(); err != nil {
					t.Fatal(err)
				}
			case "zstd":
				zw, err := zstd.NewWriter(&comp, zstd.WithEncoderLevel(zstd.SpeedFastest))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := zw.Write(plains[i]); err != nil {
					t.Fatal(err)
				}
				if err := zw.Close(); err != nil {
					t.Fatal(err)
				}
				if decl := pkg.DeclaredDecompressedSize("zstd", comp.Bytes(), pkg.MaxDecompressedSize); decl != 0 {
					t.Fatalf("streaming zstd unexpectedly declared size %d, want 0", decl)
				}
			}
			wires[i] = comp.Bytes()
		}
		return plains, wires
	}

	t.Run("strict_contention_zstd_zero_double_decode", func(t *testing.T) {
		const n = 4
		plains, wires := makeStreams("zstd", n, 512<<10)
		b := integrations.NewReplayBudget(10<<20, 4<<20)
		var attempts atomic.Int64
		h := &HTTP{Logger: zap.NewNop(), decompressAttempts: &attempts}

		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				lease, err := b.Acquire(context.Background(), int64(len(wires[idx])))
				if err != nil {
					t.Errorf("stream %d Acquire: %v", idx, err)
					return
				}
				defer lease.Release()
				out, err := h.decompressLiveRequestBody(context.Background(), nil, b, &lease, "zstd", wires[idx])
				if err != nil {
					t.Errorf("stream %d decompress: %v", idx, err)
					return
				}
				if !bytes.Equal(out, plains[idx]) {
					t.Errorf("stream %d decoded mismatch: got %d bytes, want %d", idx, len(out), len(plains[idx]))
				}
			}(i)
		}
		wg.Wait()
		if got := attempts.Load(); got != n {
			t.Fatalf("zstd decoder starts = %d, want exact %d", got, n)
		}
		if got := b.InUseBytes(); got != 0 {
			t.Fatalf("final InUseBytes = %d, want 0", got)
		}
	})

	t.Run("under_75pct_container_limit_decodes_br_and_zstd_in_parallel_without_solo", func(t *testing.T) {
		for _, enc := range []string{"br", "zstd"} {
			t.Run(enc, func(t *testing.T) {
				const n = 8
				plains, wires := makeStreams(enc, n, 2<<20)
				// Tight 12 MiB in-flight limit would force solo serialization in
				// strict mode, but with a 768 MiB (75% of 1 GiB pod) pressure
				// limit and low resident memory (100 MiB), all 8 streams must
				// decode in parallel without ever taking the solo token.
				b := integrations.NewReplayBudgetWithPressure(12<<20, 4<<20, 768<<20, func() int64 {
					return 100 << 20
				})
				var attempts atomic.Int64
				h := &HTTP{Logger: zap.NewNop(), decompressAttempts: &attempts}

				var wg sync.WaitGroup
				for i := 0; i < n; i++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						lease, err := b.Acquire(context.Background(), int64(len(wires[idx])))
						if err != nil {
							t.Errorf("stream %d Acquire: %v", idx, err)
							return
						}
						defer lease.Release()
						out, err := h.decompressLiveRequestBody(context.Background(), nil, b, &lease, enc, wires[idx])
						if err != nil {
							t.Errorf("stream %d decompress: %v", idx, err)
							return
						}
						if !bytes.Equal(out, plains[idx]) {
							t.Errorf("stream %d decoded mismatch: got %d bytes, want %d", idx, len(out), len(plains[idx]))
						}
					}(i)
				}
				wg.Wait()
				if got := attempts.Load(); got != n {
					t.Fatalf("%s decoder starts = %d, want exact %d", enc, got, n)
				}
				if got := b.SoloGrants(); got != 0 {
					t.Fatalf("%s granted solo token %d times below 75%% container limit, want 0", enc, got)
				}
				if got := b.InUseBytes(); got != 0 {
					t.Fatalf("final InUseBytes = %d, want 0", got)
				}
			})
		}
	})
}

func TestDecodeHTTPReleasesLeaseBeforeServeOnMiss(t *testing.T) {
	const (
		bodyBytes   = 256 << 10
		budgetBytes = 256 << 10
	)
	b := integrations.NewReplayBudget(budgetBytes, 4<<20)

	// Fake real upstream that signals once serveOnMiss has dialed and sent the
	// request, then waits for releaseUpstream before returning its 200 answer.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake upstream: %v", err)
	}
	defer func() { _ = ln.Close() }()

	upstreamHit := make(chan struct{})
	releaseUpstream := make(chan struct{})
	upstreamDone := make(chan error, 1)
	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			upstreamDone <- aErr
			return
		}
		defer func() { _ = conn.Close() }()
		req, rErr := http.ReadRequest(bufio.NewReader(conn))
		if rErr != nil {
			upstreamDone <- rErr
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
		close(upstreamHit)
		<-releaseUpstream
		respBody := `{"passthrough":true}`
		_, wErr := fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(respBody), respBody)
		upstreamDone <- wErr
	}()

	db := &mockMemDb{updateUnFilteredReturn: true} // empty store -> guaranteed miss
	ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 10*time.Second)
	defer cancel()

	client, server := net.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- newHTTP().MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: ln.Addr().String()}, db, models.OutgoingOptions{
			OnMiss: models.MissPassthrough,
		})
	}()

	body := `{"miss":"passthrough","pad":"` + strings.Repeat("m", bodyBytes-36) + `"}`
	raw := fmt.Sprintf("POST /unrecorded HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", ln.Addr().String(), len(body), body)
	writeDone := make(chan error, 1)
	go func() {
		_, wErr := client.Write([]byte(raw))
		writeDone <- wErr
	}()
	if err := <-writeDone; err != nil {
		t.Fatalf("client write: %v", err)
	}

	select {
	case <-upstreamHit:
	case <-time.After(5 * time.Second):
		t.Fatal("serveOnMiss did not reach fake upstream")
	}

	// While serveOnMiss is actively mid-flight waiting on upstream, the replay
	// byte lease MUST ALREADY be released so sibling calls can proceed.
	if got := b.InUseBytes(); got != 0 {
		close(releaseUpstream)
		t.Fatalf("InUseBytes during serveOnMiss = %d, want 0 (lease not released before serveOnMiss)", got)
	}
	sibCtx, sibCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	sibLease, sibErr := b.Acquire(sibCtx, budgetBytes)
	sibCancel()
	if sibErr != nil {
		close(releaseUpstream)
		t.Fatalf("sibling Acquire during serveOnMiss blocked: %v", sibErr)
	}
	sibLease.Release()

	close(releaseUpstream)
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatalf("read passthrough response: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(respBody) != `{"passthrough":true}` {
		t.Fatalf("passthrough response: status=%d body=%q, want 200 {\"passthrough\":true}", resp.StatusCode, string(respBody))
	}
	_ = client.Close()
	<-done
	if uErr := <-upstreamDone; uErr != nil {
		t.Fatalf("fake upstream err: %v", uErr)
	}
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestSmallCompressedBodyTakesNoReplayBudgetLeaseAt75PercentPressure(t *testing.T) {
	const (
		podLimitBytes = int64(512 << 20)
		pressureLimit = (podLimitBytes * 75) / 100 // 384 MiB
		budgetBytes   = int64(64 << 20)
	)
	// Pin resident memory right at the 75% container pressure watermark so any
	// request that attempts to acquire a lease while a large upload is active
	// must wait.
	b := integrations.NewReplayBudgetWithPressure(budgetBytes, 4<<20, pressureLimit, func() int64 {
		return pressureLimit
	})

	// Simulate an active large upload holding the budget at 75% pressure.
	largeUpload, err := b.Acquire(context.Background(), 32<<20)
	if err != nil {
		t.Fatalf("acquire large upload: %v", err)
	}
	defer largeUpload.Release()
	heldByLarge := b.InUseBytes()
	if heldByLarge != 32<<20 {
		t.Fatalf("InUseBytes after large upload = %d, want %d", heldByLarge, int64(32<<20))
	}

	// Confirm another large (> 64 KiB) request would block right now.
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	_, probeErr := b.Acquire(probeCtx, 128<<10)
	probeCancel()
	if !errors.Is(probeErr, context.DeadlineExceeded) {
		t.Fatalf("expected large Acquire at 75%% pressure to block, got %v", probeErr)
	}

	compressGzip := func(plain []byte) []byte {
		var buf bytes.Buffer
		gw, gErr := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if gErr != nil {
			t.Fatal(gErr)
		}
		if _, wErr := gw.Write(plain); wErr != nil {
			t.Fatal(wErr)
		}
		if cErr := gw.Close(); cErr != nil {
			t.Fatal(cErr)
		}
		return buf.Bytes()
	}

	compressZstdWithFCS := func(plain []byte) []byte {
		zw, zErr := zstd.NewWriter(nil)
		if zErr != nil {
			t.Fatal(zErr)
		}
		defer func() { _ = zw.Close() }()
		return zw.EncodeAll(plain, nil)
	}

	// Direct decompressLiveRequestBody check: both 2 KiB and exact 64 KiB
	// compressed bodies (wire <= 64 KiB AND declared <= 64 KiB) must take NO
	// replay-budget lease and complete immediately while largeUpload holds the
	// budget at 75% pressure.
	h := newHTTP()
	type smallCase struct {
		name  string
		enc   string
		plain []byte
		wire  []byte
	}
	p2k := []byte(`{"size":"2k","pad":"` + strings.Repeat("a", (2<<10)-24) + `"}`)
	p64k := []byte(`{"size":"64k","pad":"` + strings.Repeat("b", (64<<10)-25) + `"}`)
	p2kz := []byte(`{"size":"2k-zstd","pad":"` + strings.Repeat("z", (2<<10)-29) + `"}`)
	smallCases := []smallCase{
		{"gzip_2kib", "gzip", p2k, compressGzip(p2k)},
		{"gzip_64kib_exact", "gzip", p64k, compressGzip(p64k)},
		{"zstd_fcs_2kib", "zstd", p2kz, compressZstdWithFCS(p2kz)},
	}

	for _, tc := range smallCases {
		t.Run("direct_"+tc.name, func(t *testing.T) {
			if int64(len(tc.wire)) > b.SmallBypassBytes() {
				t.Fatalf("wire=%d > smallBypass=%d", len(tc.wire), b.SmallBypassBytes())
			}
			if decl := pkg.DeclaredDecompressedSize(tc.enc, tc.wire, pkg.MaxDecompressedSize); decl <= 0 || decl > b.SmallBypassBytes() {
				t.Fatalf("declared=%d want in (0, %d]", decl, b.SmallBypassBytes())
			}
			var lease *integrations.ReplayBudgetLease
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			out, dErr := h.decompressLiveRequestBody(ctx, nil, b, &lease, tc.enc, tc.wire)
			if dErr != nil {
				t.Fatalf("decompressLiveRequestBody(%s) failed at 75%% pressure: %v", tc.name, dErr)
			}
			if !bytes.Equal(out, tc.plain) {
				t.Fatalf("decoded mismatch for %s", tc.name)
			}
			if lease != nil {
				t.Fatalf("small %s unexpectedly created lease (Held=%d), want nil", tc.name, lease.Held())
			}
			if got := b.InUseBytes(); got != heldByLarge {
				t.Fatalf("InUseBytes changed from %d to %d during small %s", heldByLarge, got, tc.name)
			}
			if got := b.SoloGrants(); got != 0 {
				t.Fatalf("SoloGrants = %d, want 0", got)
			}
		})
	}

	// End-to-end HTTP decode check: small 2 KiB gzip calls proceed immediately
	// beside the large upload holding the budget at 75% pressure.
	t.Run("http_small_gzip_calls_proceed_immediately_at_75pct", func(t *testing.T) {
		smallPlain := `{"small":"gzip","pad":"` + strings.Repeat("g", (2<<10)-26) + `"}`
		smallWire := compressGzip([]byte(smallPlain))
		rec := &models.Mock{
			Version: models.GetVersion(),
			Name:    "small-gzip-at-75pct",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": models.HTTPClient},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("POST"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://upstream/small-gzip",
					Header: map[string]string{
						"Host":             "upstream",
						"Content-Type":     "application/json",
						"Content-Encoding": "gzip",
						"Content-Length":   fmt.Sprintf("%d", len(smallWire)),
					},
					Body: smallPlain,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Length": "11"},
					Body:       `{"ok":true}`,
				},
			},
		}
		db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rec}}

		client, server := tcpPair(t)
		ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 2*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- newHTTP().MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: "upstream:80"}, db, models.OutgoingOptions{})
		}()

		start := time.Now()
		var req bytes.Buffer
		fmt.Fprintf(&req, "POST /small-gzip HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n", len(smallWire))
		req.Write(smallWire)
		if _, wErr := client.Write(req.Bytes()); wErr != nil {
			t.Fatalf("write small gzip request: %v", wErr)
		}
		resp, rErr := http.ReadResponse(bufio.NewReader(client), nil)
		if rErr != nil {
			t.Fatalf("read small gzip response: %v", rErr)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		elapsed := time.Since(start)
		if resp.StatusCode != 200 || string(body) != `{"ok":true}` {
			t.Fatalf("small gzip response: status=%d body=%q", resp.StatusCode, string(body))
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("small gzip call took %v beside 75%% pressure upload, want immediate (< 500ms)", elapsed)
		}
		if got := b.InUseBytes(); got != heldByLarge {
			t.Fatalf("InUseBytes = %d, want %d (unchanged)", got, heldByLarge)
		}
		if got := b.SoloGrants(); got != 0 {
			t.Fatalf("SoloGrants = %d, want 0", got)
		}
		_ = client.Close()
		<-done
	})

	// Contrast: a gzip with tiny wire (<= 64 KiB) whose declared size > 64 KiB
	// MUST still take a lease and wait at 75% pressure until largeUpload releases.
	t.Run("small_wire_large_declared_still_takes_lease", func(t *testing.T) {
		inflatedPlain := bytes.Repeat([]byte("inflate-above-64k-"), 8000) // ~144 KiB
		inflatedWire := compressGzip(inflatedPlain)
		if int64(len(inflatedWire)) > b.SmallBypassBytes() {
			t.Fatalf("expected compressed wire <= 64 KiB, got %d", len(inflatedWire))
		}
		var lease *integrations.ReplayBudgetLease
		wCtx, wCancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer wCancel()
		_, dErr := h.decompressLiveRequestBody(wCtx, nil, b, &lease, "gzip", inflatedWire)
		if !errors.Is(dErr, context.DeadlineExceeded) {
			lease.Release()
			t.Fatalf("wire<=64KiB with declared>64KiB err=%v, want context.DeadlineExceeded at 75%% pressure", dErr)
		}
		lease.Release()
	})

	// Contrast: a two-member gzip stream whose final ISIZE trailer is tiny
	// (<= 64 KiB) while actual decompressed bytes exceed 64 KiB MUST fall
	// through the fast path and take a budget lease instead of bypassing it.
	t.Run("multi_member_gzip_small_trailer_large_actual_still_takes_lease", func(t *testing.T) {
		member1 := compressGzip(bytes.Repeat([]byte("multi-member-large-"), 8000)) // ~152 KiB
		member2 := compressGzip([]byte("tiny-tail"))
		combined := append(append([]byte(nil), member1...), member2...)
		if int64(len(combined)) > b.SmallBypassBytes() {
			t.Fatalf("expected combined wire <= 64 KiB, got %d", len(combined))
		}
		if decl := pkg.DeclaredDecompressedSize("gzip", combined, pkg.MaxDecompressedSize); decl <= 0 || decl > b.SmallBypassBytes() {
			t.Fatalf("expected trailing ISIZE <= 64 KiB, got %d", decl)
		}
		var lease *integrations.ReplayBudgetLease
		wCtx, wCancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer wCancel()
		_, dErr := h.decompressLiveRequestBody(wCtx, nil, b, &lease, "gzip", combined)
		if !errors.Is(dErr, context.DeadlineExceeded) {
			lease.Release()
			t.Fatalf("multi-member gzip small trailer err=%v, want context.DeadlineExceeded at 75%% pressure", dErr)
		}
		lease.Release()
	})
}

func TestTwentyUnfinishedChunked100KiBUploadsDoNotBlockOtherCallersIn512MiBPod(t *testing.T) {
	const (
		podLimitBytes = int64(512 << 20)
		pressureLimit = (podLimitBytes * 75) / 100 // 384 MiB
		budgetBytes   = int64(64 << 20)            // 512 MiB pod -> 64 MiB in-flight budget
		numUploads    = 20
		chunkBytes    = 100 << 10 // 100 KiB (> 64 KiB SmallBypassBytes)
	)
	// Realistic 512 MiB pod baseline resident memory (~100 MiB for runtime +
	// mocks). Previously, 20 unfinished 100 KiB chunked uploads each reserved a
	// 16 MiB slab (320 MiB total), pushing projected resident memory to 420 MiB
	// >= 384 MiB and blocking every other caller. With arrived + 1 MiB growth
	// step, 20 uploads reserve only ~22 MiB total (~122 MiB projected << 384 MiB).
	b := integrations.NewReplayBudgetWithPressure(budgetBytes, 4<<20, pressureLimit, func() int64 {
		return 100 << 20
	})

	ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 15*time.Second)
	defer cancel()

	chunkBody := `{"chunk":"` + strings.Repeat("c", chunkBytes-12) + `"}`
	type openUpload struct {
		client net.Conn
		done   chan error
	}
	uploads := make([]openUpload, numUploads)
	for i := 0; i < numUploads; i++ {
		path := fmt.Sprintf("/chunked/%d", i)
		rec := &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("chunked-%d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": models.HTTPClient},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("POST"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://upstream" + path,
					Header: map[string]string{
						"Host":         "upstream",
						"Content-Type": "application/json",
					},
					Body: chunkBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Length": "11"},
					Body:       `{"ok":true}`,
				},
			},
		}
		db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rec}}
		client, server := tcpPair(t)
		done := make(chan error, 1)
		go func(s net.Conn, mdb *mockMemDb) {
			done <- newHTTP().MockOutgoing(ctx, s, &models.ConditionalDstCfg{Addr: "upstream:80"}, mdb, models.OutgoingOptions{})
		}(server, db)

		// Send headers + first 100 KiB chunk, intentionally omitting the final
		// 0\r\n\r\n terminator so all 20 uploads remain unfinished in flight.
		partial := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", path, len(chunkBody), chunkBody)
		if _, err := client.Write([]byte(partial)); err != nil {
			t.Fatalf("upload %d write partial chunk: %v", i, err)
		}
		uploads[i] = openUpload{client: client, done: done}
	}

	// Wait until all 20 unfinished chunked uploads have crossed SmallBypassBytes
	// and charged their arrived + 1 MiB growth step reservation (~1.06-1.10 MiB each,
	// depending on TCP segment framing when crossing 64 KiB).
	minExpected := int64(numUploads) * (b.SmallBypassBytes() + (1 << 20))
	deadline := time.Now().Add(5 * time.Second)
	for b.InUseBytes() < minExpected && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	inUse := b.InUseBytes()
	if inUse < minExpected {
		t.Fatalf("InUseBytes for 20 unfinished 100 KiB chunked uploads = %d, want >= %d", inUse, minExpected)
	}
	// Must NOT have reserved a 16 MiB slab per connection (20 * 16 MiB = 320 MiB).
	maxExpected := int64(numUploads) * (int64(len(chunkBody)) + 64 + (1 << 20))
	if inUse > maxExpected {
		t.Fatalf("InUseBytes for 20 unfinished 100 KiB chunked uploads = %d (%.1f MiB), want <= %d (no 16 MiB slabs)", inUse, float64(inUse)/(1<<20), maxExpected)
	}

	// While all 20 chunked uploads remain unfinished, another 1 MiB caller must
	// complete immediately with zero waiting and zero solo grants.
	otherBody := `{"other":"` + strings.Repeat("o", (1<<20)-12) + `"}`
	otherRec := &models.Mock{
		Version: models.GetVersion(),
		Name:    "other-caller-1mib",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": models.HTTPClient},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://upstream/other",
				Header: map[string]string{
					"Host":           "upstream",
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(otherBody)),
				},
				Body: otherBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Length": "14"},
				Body:       `{"other":true}`,
			},
		},
	}
	otherDB := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{otherRec}}
	otherClient, otherServer := tcpPair(t)
	otherDone := make(chan error, 1)
	go func() {
		otherDone <- newHTTP().MockOutgoing(ctx, otherServer, &models.ConditionalDstCfg{Addr: "upstream:80"}, otherDB, models.OutgoingOptions{})
	}()

	otherStart := time.Now()
	otherReq := fmt.Sprintf("POST /other HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(otherBody), otherBody)
	if _, err := otherClient.Write([]byte(otherReq)); err != nil {
		t.Fatalf("other caller write: %v", err)
	}
	otherResp, err := http.ReadResponse(bufio.NewReader(otherClient), nil)
	if err != nil {
		t.Fatalf("other caller read response: %v", err)
	}
	otherRespBody, _ := io.ReadAll(otherResp.Body)
	_ = otherResp.Body.Close()
	if otherResp.StatusCode != 200 || string(otherRespBody) != `{"other":true}` {
		t.Fatalf("other caller response: status=%d body=%q", otherResp.StatusCode, string(otherRespBody))
	}
	if elapsed := time.Since(otherStart); elapsed > 1*time.Second {
		t.Fatalf("other caller took %v while 20 unfinished 100 KiB chunked uploads were open, want immediate", elapsed)
	}
	if got := b.SoloGrants(); got != 0 {
		t.Fatalf("SoloGrants = %d, want 0", got)
	}
	_ = otherClient.Close()
	<-otherDone

	// Finish all 20 chunked uploads and verify every response succeeds and
	// final InUseBytes returns to 0.
	for i, u := range uploads {
		if _, err := u.client.Write([]byte("0\r\n\r\n")); err != nil {
			t.Fatalf("upload %d write terminator: %v", i, err)
		}
		resp, rErr := http.ReadResponse(bufio.NewReader(u.client), nil)
		if rErr != nil {
			t.Fatalf("upload %d read response: %v", i, rErr)
		}
		rb, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || string(rb) != `{"ok":true}` {
			t.Fatalf("upload %d response: status=%d body=%q", i, resp.StatusCode, string(rb))
		}
		_ = u.client.Close()
		<-u.done
	}
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}

func TestAsyncPollReleasesReplayBudgetLeaseBeforeDecideParks(t *testing.T) {
	const (
		bodyBytes   = 128 << 10
		budgetBytes = 128 << 10
	)
	b := integrations.NewReplayBudget(budgetBytes, 4<<20)

	h := newHTTP()
	eng := async.NewEngine(
		zap.NewNop(),
		[]models.AsyncLane{{
			Name:       "poll-lane",
			Type:       "httpPoll",
			ThrottleMs: 600,
			Match:      map[string]string{"pathRegex": "^/poll$"},
		}},
		map[string]async.AsyncParser{"http": h},
	)
	eng.Load([]*models.Mock{{
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Async: &models.AsyncMeta{Lane: "poll-lane", Seq: 1, AnchorPos: 0},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://upstream/poll",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode:    200,
				StatusMessage: "OK",
				ProtoMajor:    1,
				ProtoMinor:    1,
				Header:        map[string]string{"Content-Length": "12"},
				Body:          `{"polled":1}`,
			},
		},
	}})
	h.SetAsyncEngine(eng)

	db := &mockMemDb{updateUnFilteredReturn: true}
	ctx, cancel := context.WithTimeout(integrations.WithReplayBudget(context.Background(), b), 5*time.Second)
	defer cancel()

	client, server := tcpPair(t)
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, server, &models.ConditionalDstCfg{Addr: "upstream:80"}, db, models.OutgoingOptions{})
	}()

	body := `{"poll":"` + strings.Repeat("p", bodyBytes-11) + `"}`
	req := fmt.Sprintf("POST /poll HTTP/1.1\r\nHost: upstream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	if _, err := client.Write([]byte(req)); err != nil {
		t.Fatalf("write poll request: %v", err)
	}

	// Wait briefly for decodeHTTP to read the 128 KiB body and enter
	// asyncEngine.Decide's 600ms holdThrottle park.
	time.Sleep(100 * time.Millisecond)

	// While Decide is parked in holdThrottle, the replay-budget lease MUST
	// already be released so another full-budget caller can acquire immediately.
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("InUseBytes while async poll is parked = %d, want 0", got)
	}
	sibCtx, sibCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	sibLease, sibErr := b.Acquire(sibCtx, budgetBytes)
	sibCancel()
	if sibErr != nil {
		t.Fatalf("sibling Acquire blocked while async poll was parked: %v", sibErr)
	}
	sibLease.Release()

	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatalf("read poll response: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(respBody) != `{"polled":1}` {
		t.Fatalf("poll response: status=%d body=%q, want 200 {\"polled\":1}", resp.StatusCode, string(respBody))
	}
	_ = client.Close()
	<-done
	if got := b.InUseBytes(); got != 0 {
		t.Fatalf("final InUseBytes = %d, want 0", got)
	}
}
