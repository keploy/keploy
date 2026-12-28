package util

import (
	"errors"
	"io"
	"net"
	"testing"

	"go.uber.org/zap"
)

// TestConnReadFallsBackToEmbeddedConnWhenReaderNil verifies that (*Conn).Read
// never panics on a nil Reader or nil Logger: when Reader is omitted it reads
// from the embedded Conn, and when both Reader and Conn are nil it returns
// net.ErrClosed. A nil-Reader dereference inside Read triggers a hardware
// access violation that, even when caught by recover(), can corrupt the Go
// heap on Windows/amd64 AMX hosts under Go 1.27 (golang/go#81238).
func TestConnReadFallsBackToEmbeddedConnWhenReaderNil(t *testing.T) {
	t.Run("nil Reader falls back to Conn", func(t *testing.T) {
		client, server := net.Pipe()
		done := make(chan struct{})
		defer func() {
			_ = client.Close()
			_ = server.Close()
			<-done
		}()
		go func() {
			defer close(done)
			_, _ = server.Write([]byte("ping"))
			_ = server.Close()
		}()

		wrapped := &Conn{Conn: client, Logger: zap.NewNop()}
		buf := make([]byte, 8)
		n, err := wrapped.Read(buf)
		if err != nil {
			t.Fatalf("Read = (%d, %v), want nil error", n, err)
		}
		if got := string(buf[:n]); got != "ping" {
			t.Fatalf("Read got %q, want %q", got, "ping")
		}
	})

	t.Run("zero-length read with nil Logger does not panic", func(t *testing.T) {
		client, server := net.Pipe()
		defer func() { _ = client.Close(); _ = server.Close() }()
		_ = server.Close()

		wrapped := &Conn{Conn: client, Reader: client}
		if n, err := wrapped.Read(nil); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("Read(nil) = (%d, %v), want (0, io.EOF)", n, err)
		}
	})

	t.Run("nil Reader and nil Conn returns ErrClosed", func(t *testing.T) {
		wrapped := &Conn{}
		buf := make([]byte, 8)
		n, err := wrapped.Read(buf)
		if n != 0 || !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Read = (%d, %v), want (0, net.ErrClosed)", n, err)
		}
	})
}
