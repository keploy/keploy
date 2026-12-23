package util

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// scriptedReadConn delivers a fixed sequence of (data, err) Read outcomes and
// counts total Read calls so a regression that spins on io.EOF fails fast.
type scriptedReadConn struct {
	net.Conn
	mu    sync.Mutex
	steps []struct {
		data []byte
		err  error
	}
	idx   int
	reads atomic.Int64
}

func (c *scriptedReadConn) Read(p []byte) (int, error) {
	c.reads.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.idx >= len(c.steps) {
		return 0, io.EOF
	}
	st := c.steps[c.idx]
	c.idx++
	n := copy(p, st.data)
	return n, st.err
}

// TestReadHTTPHeadersUntilEnd_EOFOnPartialHeaderReturnsPromptly proves that
// when a peer closes the connection before completing HTTP headers — either on
// the first read or on a later continuation read — ReadHTTPHeadersUntilEnd
// returns io.EOF promptly without spinning or logging at ERROR.
func TestReadHTTPHeadersUntilEnd_EOFOnPartialHeaderReturnsPromptly(t *testing.T) {
	const deadline = 2 * time.Second

	t.Run("eof_on_empty_first_read", func(t *testing.T) {
		client, server := net.Pipe()
		defer func() { _ = server.Close() }()
		_ = client.Close()

		core, logs := observer.New(zap.ErrorLevel)
		logger := zap.New(core)

		type result struct {
			buf []byte
			err error
		}
		ch := make(chan result, 1)
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		go func() {
			b, err := ReadHTTPHeadersUntilEnd(ctx, logger, server)
			ch <- result{b, err}
		}()

		select {
		case res := <-ch:
			if !errors.Is(res.err, io.EOF) {
				t.Fatalf("err = %v, want io.EOF", res.err)
			}
			if len(res.buf) != 0 {
				t.Fatalf("buf len = %d, want 0", len(res.buf))
			}
		case <-time.After(deadline):
			t.Fatal("ReadHTTPHeadersUntilEnd did not return on empty EOF within deadline")
		}
		if logs.Len() != 0 {
			t.Fatalf("expected 0 ERROR logs on clean EOF, got %d: %v", logs.Len(), logs.All())
		}
	})

	t.Run("partial_header_and_eof_in_first_read", func(t *testing.T) {
		client, server := net.Pipe()
		defer func() { _ = client.Close() }()
		defer func() { _ = server.Close() }()

		partial := []byte("GET /partial HTTP/1.1\r\nHost: api.example\r\n")
		conn := &scriptedReadConn{
			Conn: server,
			steps: []struct {
				data []byte
				err  error
			}{
				{data: partial, err: io.EOF},
			},
		}

		core, logs := observer.New(zap.ErrorLevel)
		logger := zap.New(core)

		type result struct {
			buf []byte
			err error
		}
		ch := make(chan result, 1)
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		go func() {
			b, err := ReadHTTPHeadersUntilEnd(ctx, logger, conn)
			ch <- result{b, err}
		}()

		select {
		case res := <-ch:
			if !errors.Is(res.err, io.EOF) {
				t.Fatalf("err = %v, want io.EOF (reads=%d)", res.err, conn.reads.Load())
			}
			if !bytes.Equal(res.buf, partial) {
				t.Fatalf("buf = %q, want %q", res.buf, partial)
			}
		case <-time.After(deadline):
			t.Fatalf("ReadHTTPHeadersUntilEnd spun on partial-header+EOF in first read (reads=%d)", conn.reads.Load())
		}
		if got := conn.reads.Load(); got != 1 {
			t.Fatalf("reads = %d, want 1 (should return on first-read EOF without extra reads)", got)
		}
		if logs.Len() != 0 {
			t.Fatalf("expected 0 ERROR logs on first-read partial EOF, got %d: %v", logs.Len(), logs.All())
		}
	})

	t.Run("partial_header_then_close_in_later_read", func(t *testing.T) {
		client, server := net.Pipe()
		defer func() { _ = server.Close() }()

		part1 := []byte("POST /upload HTTP/1.1\r\n")
		part2 := []byte("Host: api.example\r\nX-Trace: 123\r\n")
		want := append(bytes.Clone(part1), part2...)

		go func() {
			_, _ = client.Write(part1)
			time.Sleep(10 * time.Millisecond)
			_, _ = client.Write(part2)
			time.Sleep(10 * time.Millisecond)
			_ = client.Close()
		}()

		core, logs := observer.New(zap.ErrorLevel)
		logger := zap.New(core)

		type result struct {
			buf []byte
			err error
		}
		ch := make(chan result, 1)
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		go func() {
			b, err := ReadHTTPHeadersUntilEnd(ctx, logger, server)
			ch <- result{b, err}
		}()

		select {
		case res := <-ch:
			if !errors.Is(res.err, io.EOF) {
				t.Fatalf("err = %v, want io.EOF", res.err)
			}
			if !bytes.Equal(res.buf, want) {
				t.Fatalf("buf = %q, want %q", res.buf, want)
			}
		case <-time.After(deadline):
			t.Fatal("ReadHTTPHeadersUntilEnd spun after peer closed mid-headers")
		}
		if logs.Len() != 0 {
			t.Fatalf("expected 0 ERROR logs on mid-header EOF, got %d: %v", logs.Len(), logs.All())
		}
	})

	t.Run("final_header_chunk_with_eof_succeeds", func(t *testing.T) {
		client, server := net.Pipe()
		defer func() { _ = client.Close() }()
		defer func() { _ = server.Close() }()

		part1 := []byte("GET /done HTTP/1.1\r\n")
		part2 := []byte("Host: api.example\r\n\r\n")
		want := append(bytes.Clone(part1), part2...)
		conn := &scriptedReadConn{
			Conn: server,
			steps: []struct {
				data []byte
				err  error
			}{
				{data: part1, err: nil},
				{data: part2, err: io.EOF},
			},
		}

		core, logs := observer.New(zap.ErrorLevel)
		logger := zap.New(core)

		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		got, err := ReadHTTPHeadersUntilEnd(ctx, logger, conn)
		if err != nil {
			t.Fatalf("err = %v, want nil when final header chunk arrives with EOF", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("buf = %q, want %q", got, want)
		}
		if logs.Len() != 0 {
			t.Fatalf("expected 0 ERROR logs, got %d: %v", logs.Len(), logs.All())
		}
	})
}

// TestReadHTTPHeadersUntilEnd_SlowHeadersInManyPieces proves that legitimate
// slow clients sending HTTP headers in many small pieces — including splitting
// across the terminating CRLFCRLF sequence — still reassemble cleanly.
func TestReadHTTPHeadersUntilEnd_SlowHeadersInManyPieces(t *testing.T) {
	pieces := []string{
		"POST ",
		"/items ",
		"HTTP/1.1\r",
		"\nHost: ",
		"api.example",
		"\r\nContent-Type: ",
		"application/json",
		"\r\nContent-Length: 4",
		"\r",
		"\n",
		"\r",
		"\n",
	}
	var want bytes.Buffer
	for _, p := range pieces {
		want.WriteString(p)
	}

	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	go func() {
		for _, p := range pieces {
			if _, err := client.Write([]byte(p)); err != nil {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	core, logs := observer.New(zap.ErrorLevel)
	logger := zap.New(core)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := ReadHTTPHeadersUntilEnd(ctx, logger, server)
	if err != nil {
		t.Fatalf("ReadHTTPHeadersUntilEnd on slow pieces: err = %v, want nil", err)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("got %q, want %q", got, want.Bytes())
	}
	if logs.Len() != 0 {
		t.Fatalf("expected 0 ERROR logs, got %d: %v", logs.Len(), logs.All())
	}
}
