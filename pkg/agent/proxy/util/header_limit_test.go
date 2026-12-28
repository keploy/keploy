package util

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

func buildHeaderOfExactSize(total int) []byte {
	const reqLine = "GET /test HTTP/1.1\r\nHost: example.com\r\nX-Pad: "
	const endSeq = "\r\n\r\n"
	padLen := total - len(reqLine) - len(endSeq)
	if padLen < 0 {
		panic("total too small")
	}
	var b bytes.Buffer
	b.Grow(total)
	b.WriteString(reqLine)
	b.Write(bytes.Repeat([]byte("a"), padLen))
	b.WriteString(endSeq)
	return b.Bytes()
}

func TestMaxHTTPHeaderBytes_EnvOverrideAndFallback(t *testing.T) {
	t.Setenv("KEPLOY_HTTP_MAX_HEADER_BYTES", "")
	if got := MaxHTTPHeaderBytes(); got != DefaultMaxHTTPHeaderBytes {
		t.Fatalf("unset: got %d, want %d", got, DefaultMaxHTTPHeaderBytes)
	}
	t.Setenv("KEPLOY_HTTP_MAX_HEADER_BYTES", "65536")
	if got := MaxHTTPHeaderBytes(); got != 65536 {
		t.Fatalf("override: got %d, want 65536", got)
	}
	t.Setenv("KEPLOY_HTTP_MAX_HEADER_BYTES", "  32768 \t")
	if got := MaxHTTPHeaderBytes(); got != 32768 {
		t.Fatalf("trimmed whitespace: got %d, want 32768", got)
	}
	for _, bad := range []string{"0", "-10", "not-a-number", "999999999999999999999999999999"} {
		t.Setenv("KEPLOY_HTTP_MAX_HEADER_BYTES", bad)
		if got := MaxHTTPHeaderBytes(); got != DefaultMaxHTTPHeaderBytes {
			t.Fatalf("bad=%q: got %d, want default %d", bad, got, DefaultMaxHTTPHeaderBytes)
		}
	}
}

func TestReadHTTPHeadersUntilEnd_CapBoundaryAndPrefixSplit(t *testing.T) {
	const capBytes = 8192
	t.Setenv("KEPLOY_HTTP_MAX_HEADER_BYTES", strconv.Itoa(capBytes))

	t.Run("exact_cap_with_trailing_body_in_same_write", func(t *testing.T) {
		hdr := buildHeaderOfExactSize(capBytes)
		body := bytes.Repeat([]byte("B"), 4096)
		wire := append(bytes.Clone(hdr), body...)

		c1, c2 := net.Pipe()
		defer func() { _ = c1.Close() }()
		defer func() { _ = c2.Close() }()
		wDone := make(chan struct{})
		go func() {
			defer close(wDone)
			_, _ = c1.Write(wire)
		}()

		got, err := ReadHTTPHeadersUntilEnd(context.Background(), zap.NewNop(), c2)
		_ = c2.Close()
		<-wDone
		if err != nil {
			t.Fatalf("header at exact cap (%d B) + trailing body failed: %v", capBytes, err)
		}
		if !bytes.Equal(got, wire) {
			t.Fatalf("got %d bytes, want %d", len(got), len(wire))
		}
	})

	t.Run("prefix_already_complete_with_trailing_body_exceeding_cap", func(t *testing.T) {
		hdr := buildHeaderOfExactSize(capBytes)
		body := bytes.Repeat([]byte("B"), capBytes)
		wire := append(bytes.Clone(hdr), body...)

		// Never writes to c1: must return immediately without touching conn.
		c1, c2 := net.Pipe()
		defer func() { _ = c1.Close() }()
		defer func() { _ = c2.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		got, err := ReadHTTPHeadersUntilEndWithPrefix(ctx, zap.NewNop(), c2, wire)
		if err != nil {
			t.Fatalf("complete prefix + large body failed: %v", err)
		}
		if !bytes.Equal(got, wire) {
			t.Fatalf("got %d bytes, want %d", len(got), len(wire))
		}
	})

	t.Run("prefix_already_over_cap_rejected_without_reading_conn", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			prefix []byte
		}{
			{"complete_end_gt_cap", buildHeaderOfExactSize(capBytes + 1)},
			{"unterminated_gt_cap", append([]byte("GET / HTTP/1.1\r\nX-Pad: "), bytes.Repeat([]byte("a"), capBytes)...)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c1, c2 := net.Pipe()
				defer func() { _ = c1.Close() }()
				defer func() { _ = c2.Close() }()
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()

				got, err := ReadHTTPHeadersUntilEndWithPrefix(ctx, zap.NewNop(), c2, tc.prefix)
				if !errors.Is(err, ErrHTTPHeaderTooLarge) {
					t.Fatalf("%s: err = %v, want ErrHTTPHeaderTooLarge", tc.name, err)
				}
				if !bytes.Equal(got, tc.prefix) {
					t.Fatalf("%s: buffered prefix altered (%d vs %d)", tc.name, len(got), len(tc.prefix))
				}
			})
		}
	})

	t.Run("cap_plus_one_rejected_and_preserves_buffered_bytes", func(t *testing.T) {
		hdr := buildHeaderOfExactSize(capBytes + 1)
		c1, c2 := net.Pipe()
		defer func() { _ = c1.Close() }()
		defer func() { _ = c2.Close() }()
		done := make(chan struct{})
		go func() {
			defer close(done)
			for off := 0; off < len(hdr); off += 1024 {
				end := off + 1024
				if end > len(hdr) {
					end = len(hdr)
				}
				if _, err := c1.Write(hdr[off:end]); err != nil {
					return
				}
			}
		}()

		got, err := ReadHTTPHeadersUntilEnd(context.Background(), zap.NewNop(), c2)
		if !errors.Is(err, ErrHTTPHeaderTooLarge) {
			t.Fatalf("cap+1: err = %v, want ErrHTTPHeaderTooLarge", err)
		}
		if !strings.Contains(err.Error(), "KEPLOY_HTTP_MAX_HEADER_BYTES") {
			t.Fatalf("error %q should name KEPLOY_HTTP_MAX_HEADER_BYTES", err.Error())
		}
		if len(got) == 0 || !bytes.HasPrefix(hdr, got) {
			t.Fatalf("buffered bytes (%d) are not a valid prefix of sent bytes", len(got))
		}
		_ = c2.Close()
		<-done
	})

	t.Run("prefix_boundary_split_every_crlf_offset", func(t *testing.T) {
		hdr := buildHeaderOfExactSize(256)
		for tail := 1; tail <= 3; tail++ {
			t.Run(fmt.Sprintf("tail_%d", tail), func(t *testing.T) {
				split := len(hdr) - tail
				prefix := bytes.Clone(hdr[:split])
				rest := bytes.Clone(hdr[split:])

				c1, c2 := net.Pipe()
				defer func() { _ = c1.Close() }()
				defer func() { _ = c2.Close() }()
				wDone := make(chan struct{})
				go func() {
					defer close(wDone)
					defer func() { _ = c1.Close() }()
					for i := 0; i < len(rest); i++ {
						if _, err := c1.Write(rest[i : i+1]); err != nil {
							return
						}
					}
				}()

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				got, err := ReadHTTPHeadersUntilEndWithPrefix(ctx, zap.NewNop(), c2, prefix)
				_ = c2.Close()
				<-wDone
				if err != nil {
					t.Fatalf("tail=%d prefix split failed: %v", tail, err)
				}
				if !bytes.Equal(got, hdr) {
					t.Fatalf("tail=%d: got %d bytes, want %d", tail, len(got), len(hdr))
				}
			})
		}
	})

	t.Run("false_partial_terminators_across_chunks", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			chunks []string
		}{
			{
				name:   "crlf_cr_X_then_real_end",
				chunks: []string{"GET / HTTP/1.1\r\nX-A: v\r\n\r", "X: y\r\n\r", "\n"},
			},
			{
				name:   "double_cr_then_lf_crlf",
				chunks: []string{"GET / HTTP/1.1\r\nX-A: v\r", "\r\n\r", "\n"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				want := strings.Join(tc.chunks, "")
				c1, c2 := net.Pipe()
				defer func() { _ = c1.Close() }()
				defer func() { _ = c2.Close() }()
				wDone := make(chan struct{})
				go func() {
					defer close(wDone)
					defer func() { _ = c1.Close() }()
					for _, ch := range tc.chunks[1:] {
						if _, err := c1.Write([]byte(ch)); err != nil {
							return
						}
					}
				}()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				got, err := ReadHTTPHeadersUntilEndWithPrefix(ctx, zap.NewNop(), c2, []byte(tc.chunks[0]))
				_ = c2.Close()
				<-wDone
				if err != nil {
					t.Fatalf("%s: err = %v", tc.name, err)
				}
				if string(got) != want {
					t.Fatalf("%s: got %q, want %q", tc.name, got, want)
				}
			})
		}
	})

	t.Run("unterminated_stream_stops_at_cap", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer func() { _ = c1.Close() }()
		defer func() { _ = c2.Close() }()
		var written int
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = c1.Close() }()
			chunk := bytes.Repeat([]byte("H"), 1024)
			for i := 0; i < 1024; i++ {
				n, err := c1.Write(chunk)
				written += n
				if err != nil {
					return
				}
			}
		}()

		got, err := ReadHTTPHeadersUntilEnd(context.Background(), zap.NewNop(), c2)
		if !errors.Is(err, ErrHTTPHeaderTooLarge) {
			t.Fatalf("unterminated: err = %v, want ErrHTTPHeaderTooLarge", err)
		}
		_ = c2.Close()
		<-done
		if len(got) > capBytes+ReadChunkSize {
			t.Fatalf("buffered %d bytes, want <= %d", len(got), capBytes+ReadChunkSize)
		}
		if written >= 256<<10 {
			t.Fatalf("reader failed to stop near cap: writer pushed %d bytes", written)
		}
	})

	t.Run("eof_handling_empty_vs_non_empty_prefix", func(t *testing.T) {
		c1, c2 := net.Pipe()
		_ = c1.Close()
		defer func() { _ = c2.Close() }()
		_, err := ReadHTTPHeadersUntilEnd(context.Background(), zap.NewNop(), c2)
		if !errors.Is(err, io.EOF) {
			t.Fatalf("empty EOF: err = %v, want io.EOF", err)
		}

		c3, c4 := net.Pipe()
		_ = c3.Close()
		defer func() { _ = c4.Close() }()
		prefix := []byte("GET /partial HTTP/1.1\r\nHost: x\r\n")
		got, err := ReadHTTPHeadersUntilEndWithPrefix(context.Background(), zap.NewNop(), c4, prefix)
		if !errors.Is(err, io.EOF) {
			t.Fatalf("non-empty prefix + EOF: err = %v, want io.EOF", err)
		}
		if !bytes.Equal(got, prefix) {
			t.Fatalf("non-empty prefix + EOF: got %q, want %q", got, prefix)
		}
	})

	t.Run("context_canceled_preserves_buffered_prefix", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer func() { _ = c1.Close() }()
		defer func() { _ = c2.Close() }()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		prefix := []byte("GET /canceled HTTP/1.1\r\nHost: x\r\n")
		got, err := ReadHTTPHeadersUntilEndWithPrefix(ctx, zap.NewNop(), c2, prefix)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled: err = %v, want context.Canceled", err)
		}
		if !bytes.Equal(got, prefix) {
			t.Fatalf("canceled: got %q, want %q", got, prefix)
		}
	})
}
