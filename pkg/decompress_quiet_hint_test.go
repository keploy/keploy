package pkg

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"go.uber.org/zap"
)

func makeMediumEntropyJSON(size int) []byte {
	var buf bytes.Buffer
	buf.Grow(size + 128)
	buf.WriteString(`{"records":[`)
	var x uint64 = 0x9e3779b97f4a7c15
	for i := 0; buf.Len() < size-32; i++ {
		if i > 0 {
			buf.WriteByte(',')
		}
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		fmt.Fprintf(&buf, `{"id":%d,"tok":"%016x","val":"item-%d-%08x"}`, i, x, i, uint32(x))
	}
	buf.WriteString(`]}`)
	return buf.Bytes()
}

func TestDecompressQuietReservingUsesDeclaredSizeHintWithoutDoubling(t *testing.T) {
	plain := makeMediumEntropyJSON(1 << 20) // ~1 MiB medium-entropy JSON

	var gzBuf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gw.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	gzWire := gzBuf.Bytes()

	zw, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	zsWire := zw.EncodeAll(plain, nil)
	_ = zw.Close()

	for _, tc := range []struct {
		name string
		enc  string
		wire []byte
	}{
		{"gzip", "gzip", gzWire},
		{"zstd_with_fcs", "zstd", zsWire},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hint := DeclaredDecompressedSize(tc.enc, tc.wire, MaxDecompressedSize)
			if hint != int64(len(plain)) {
				t.Fatalf("DeclaredDecompressedSize = %d, want %d", hint, len(plain))
			}
			est := EstimatedDecompressReserveBytes(tc.enc, tc.wire, MaxDecompressedSize)
			if est <= hint {
				t.Fatalf("EstimatedDecompressReserveBytes = %d, want > %d", est, hint)
			}

			var cur, peak, posCalls atomic.Int64
			reserve := func(n int64) bool {
				if n > 0 {
					posCalls.Add(1)
				}
				v := cur.Add(n)
				for {
					p := peak.Load()
					if v <= p || peak.CompareAndSwap(p, v) {
						break
					}
				}
				return v <= est
			}

			out, err := DecompressQuietReserving(zap.NewNop(), tc.enc, tc.wire, MaxDecompressedSize, reserve)
			if err != nil {
				t.Fatalf("DecompressQuietReserving failed under exact estimate %d: %v", est, err)
			}
			if !bytes.Equal(out, plain) {
				t.Fatalf("decoded mismatch: len=%d want %d", len(out), len(plain))
			}
			if got := posCalls.Load(); got != 2 {
				t.Fatalf("positive reserve calls = %d, want 2 (decoder state + single hinted buffer, no doubling)", got)
			}
			if got := peak.Load(); got != est {
				t.Fatalf("peak reserved = %d, want exact estimate %d", got, est)
			}
			wantCap := wholePages(int64(len(plain)) + 1)
			if int64(cap(out)) != wantCap {
				t.Fatalf("output cap = %d, want %d (single allocation)", cap(out), wantCap)
			}
			if cur.Load() != int64(cap(out)) {
				t.Fatalf("residual reserved = %d, want cap(out)=%d", cur.Load(), cap(out))
			}
		})
	}

	t.Run("streaming zstd without FCS and brotli report 0 hint and decode cleanly", func(t *testing.T) {
		// Streaming zstd frame: flushing mid-stream omits FrameContentSize (HasFCS == false).
		var streamZs bytes.Buffer
		szw, err := zstd.NewWriter(&streamZs)
		if err != nil {
			t.Fatal(err)
		}
		half := len(plain) / 2
		if _, err := szw.Write(plain[:half]); err != nil {
			t.Fatal(err)
		}
		if err := szw.Flush(); err != nil {
			t.Fatal(err)
		}
		if _, err := szw.Write(plain[half:]); err != nil {
			t.Fatal(err)
		}
		if err := szw.Close(); err != nil {
			t.Fatal(err)
		}
		streamWire := streamZs.Bytes()
		if got := DeclaredDecompressedSize("zstd", streamWire, MaxDecompressedSize); got != 0 {
			t.Fatalf("streaming zstd DeclaredDecompressedSize = %d, want 0", got)
		}
		if got := EstimatedDecompressReserveBytes("zstd", streamWire, MaxDecompressedSize); got != 0 {
			t.Fatalf("streaming zstd EstimatedDecompressReserveBytes = %d, want 0", got)
		}

		var brBuf bytes.Buffer
		bw := brotli.NewWriterLevel(&brBuf, brotli.BestSpeed)
		if _, err := bw.Write(plain); err != nil {
			t.Fatal(err)
		}
		if err := bw.Close(); err != nil {
			t.Fatal(err)
		}
		brWire := brBuf.Bytes()
		if got := DeclaredDecompressedSize("br", brWire, MaxDecompressedSize); got != 0 {
			t.Fatalf("brotli DeclaredDecompressedSize = %d, want 0", got)
		}

		for _, tc := range []struct {
			enc  string
			wire []byte
		}{
			{"zstd", streamWire},
			{"br", brWire},
		} {
			var cur atomic.Int64
			out, err := DecompressQuietReserving(zap.NewNop(), tc.enc, tc.wire, MaxDecompressedSize, func(n int64) bool {
				cur.Add(n)
				return true
			})
			if err != nil {
				t.Fatalf("%s decode failed: %v", tc.enc, err)
			}
			if !bytes.Equal(out, plain) {
				t.Fatalf("%s decoded bytes mismatch", tc.enc)
			}
			if cur.Load() != int64(cap(out)) {
				t.Fatalf("%s residual reserved = %d, want %d", tc.enc, cur.Load(), cap(out))
			}
		}
	})

	t.Run("small hint below 64 KiB matches readAllReservedHint floor", func(t *testing.T) {
		smallPlain := makeMediumEntropyJSON(10 << 10) // ~10 KiB (< 64 KiB floor)
		var smallGz bytes.Buffer
		sgw, err := gzip.NewWriterLevel(&smallGz, gzip.BestSpeed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sgw.Write(smallPlain); err != nil {
			t.Fatal(err)
		}
		if err := sgw.Close(); err != nil {
			t.Fatal(err)
		}
		smallWire := smallGz.Bytes()

		for _, limit := range []int64{MaxDecompressedSize, 16 << 10} {
			est := EstimatedDecompressReserveBytes("gzip", smallWire, limit)
			var cur, peak atomic.Int64
			out, err := DecompressQuietReserving(zap.NewNop(), "gzip", smallWire, limit, func(n int64) bool {
				v := cur.Add(n)
				for {
					p := peak.Load()
					if v <= p || peak.CompareAndSwap(p, v) {
						break
					}
				}
				return v <= est
			})
			if err != nil {
				t.Fatalf("limit=%d DecompressQuietReserving failed under exact estimate %d: %v", limit, est, err)
			}
			if !bytes.Equal(out, smallPlain) {
				t.Fatalf("limit=%d decoded bytes mismatch", limit)
			}
			if got := peak.Load(); got != est {
				t.Fatalf("limit=%d peak reserved = %d, want exact estimate %d", limit, got, est)
			}
		}
	})

	t.Run("forged inflated gzip ISIZE caps initial buffer allocation", func(t *testing.T) {
		var tiny bytes.Buffer
		tw := gzip.NewWriter(&tiny)
		if _, err := tw.Write([]byte("hello world")); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name     string
			src      []byte
			forgedSz uint32
		}{
			{"tiny_4gib_isize", tiny.Bytes(), 0xffffffff},
			{"tiny_64mib_isize", tiny.Bytes(), 64 << 20},
			{"medium_32kib_wire_100mib_isize", func() []byte {
				p := makeMediumEntropyJSON(64 << 10)
				var b bytes.Buffer
				gw, err := gzip.NewWriterLevel(&b, gzip.BestSpeed)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := gw.Write(p); err != nil {
					t.Fatal(err)
				}
				if err := gw.Close(); err != nil {
					t.Fatal(err)
				}
				return b.Bytes()
			}(), 100 << 20},
		} {
			t.Run(tc.name, func(t *testing.T) {
				wire := append([]byte(nil), tc.src...)
				n := len(wire)
				wire[n-4] = byte(tc.forgedSz)
				wire[n-3] = byte(tc.forgedSz >> 8)
				wire[n-2] = byte(tc.forgedSz >> 16)
				wire[n-1] = byte(tc.forgedSz >> 24)

				decl := DeclaredDecompressedSize("gzip", wire, MaxDecompressedSize)
				if decl <= 1<<20 {
					t.Fatalf("DeclaredDecompressedSize = %d, want > 1 MiB for forged ISIZE", decl)
				}
				est := EstimatedDecompressReserveBytes("gzip", wire, MaxDecompressedSize)
				maxExpectedBuf := max(int64(64<<10), wholePages(int64(len(wire))*maxDecompressHintWireRatio+1))
				if est > maxExpectedBuf+gzipDecoderStateBytes {
					t.Fatalf("EstimatedDecompressReserveBytes = %d, want <= %d (must not pre-allocate forged ISIZE)",
						est, maxExpectedBuf+gzipDecoderStateBytes)
				}
				if est >= 1<<20 {
					t.Fatalf("EstimatedDecompressReserveBytes = %d, want < 1 MiB for %d-byte wire", est, len(wire))
				}

				var cur, peak atomic.Int64
				_, err := DecompressQuietReserving(zap.NewNop(), "gzip", wire, MaxDecompressedSize, func(delta int64) bool {
					v := cur.Add(delta)
					for {
						p := peak.Load()
						if v <= p || peak.CompareAndSwap(p, v) {
							break
						}
					}
					return v <= est
				})
				if err == nil {
					t.Fatal("expected gzip checksum/ISIZE mismatch error for forged trailer")
				}
				if got := peak.Load(); got > est {
					t.Fatalf("peak reserved = %d, want <= capped estimate %d", got, est)
				}
				if got := cur.Load(); got != 0 {
					t.Fatalf("residual reserved after error = %d, want 0", got)
				}
			})
		}
	})
}

func makeRatioOver8GzipJSON(size int) []byte {
	var buf bytes.Buffer
	buf.Grow(size + 8192)
	buf.WriteString(`{"records":[`)
	pad := strings.Repeat("abcdefghij0123456789", 160) // 3200 compressible bytes per record
	var x uint64 = 0x9e3779b97f4a7c15
	for i := 0; buf.Len() < size-4096; i++ {
		if i > 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf, `{"id":%d,"pad":"%s","tok":"`, i, pad)
		for j := 0; j < 48; j++ {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			fmt.Fprintf(&buf, "%016x", x)
		}
		buf.WriteString(`"}`)
	}
	buf.WriteString(`]}`)
	return buf.Bytes()
}

func TestInitialDecompressSizeHintRoundsCappedDownToDoublingStep(t *testing.T) {
	makeFakeGzip := func(wireLen int, declared uint32) []byte {
		wire := make([]byte, wireLen)
		wire[0] = 0x1f
		wire[1] = 0x8b
		wire[wireLen-4] = byte(declared)
		wire[wireLen-3] = byte(declared >> 8)
		wire[wireLen-2] = byte(declared >> 16)
		wire[wireLen-1] = byte(declared >> 24)
		return wire
	}

	t.Run("capped hints round down to 64KiB*2^k - 1 while uncapped stay exact", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			wireLen  int
			declared uint32
			want     int64
		}{
			// 1.75 MiB wire * 8 = 14 MiB < 15 MiB declared -> capped, rounds down to 8 MiB - 1.
			{"1.75MiB_wire_15MiB_declared", (1792 << 10), 15 << 20, (8 << 20) - 1},
			// 2 MiB wire * 8 = 16 MiB < 20 MiB declared -> capped at exact step 16 MiB -> 16 MiB - 1.
			{"2MiB_wire_20MiB_declared", (2 << 20), 20 << 20, (16 << 20) - 1},
			// 5 MiB wire -> absolute 32 MiB cap < 40 MiB declared -> 32 MiB - 1.
			{"5MiB_wire_40MiB_declared", (5 << 20), 40 << 20, (32 << 20) - 1},
			// 2 MiB wire * 8 = 16 MiB >= 15 MiB declared -> uncapped, exact 15 MiB hint preserved.
			{"2MiB_wire_15MiB_uncapped", (2 << 20), 15 << 20, 15 << 20},
		} {
			t.Run(tc.name, func(t *testing.T) {
				wire := makeFakeGzip(tc.wireLen, tc.declared)
				got := initialDecompressSizeHint("gzip", wire, MaxDecompressedSize)
				if got != tc.want {
					t.Fatalf("initialDecompressSizeHint(wire=%d, declared=%d) = %d, want %d",
						tc.wireLen, tc.declared, got, tc.want)
				}
			})
		}
	})

	t.Run("15MiB plain high-ratio gzip aligns to 8MiB->16MiB doubling step with ~24MiB peak", func(t *testing.T) {
		plain := makeRatioOver8GzipJSON(15 << 20)
		var gzBuf bytes.Buffer
		gw, err := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gw.Write(plain); err != nil {
			t.Fatal(err)
		}
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
		wire := gzBuf.Bytes()
		ratio := float64(len(plain)) / float64(len(wire))
		if ratio <= 8.0 {
			t.Fatalf("test fixture ratio=%.2f (plain=%d wire=%d), want > 8.0", ratio, len(plain), len(wire))
		}
		if int64(len(wire))*maxDecompressHintWireRatio <= 8<<20 || int64(len(wire))*maxDecompressHintWireRatio >= int64(len(plain)) {
			t.Fatalf("test fixture wire=%d gives 8x=%d, want strictly in (8 MiB, %d)",
				len(wire), int64(len(wire))*maxDecompressHintWireRatio, len(plain))
		}

		wantHint := int64((8 << 20) - 1)
		if got := initialDecompressSizeHint("gzip", wire, MaxDecompressedSize); got != wantHint {
			t.Fatalf("initialDecompressSizeHint = %d, want %d (8 MiB - 1)", got, wantHint)
		}

		var cur, peak, posCalls atomic.Int64
		out, err := DecompressQuietReserving(zap.NewNop(), "gzip", wire, MaxDecompressedSize, func(delta int64) bool {
			if delta > 0 {
				posCalls.Add(1)
			}
			v := cur.Add(delta)
			for {
				p := peak.Load()
				if v <= p || peak.CompareAndSwap(p, v) {
					break
				}
			}
			return true
		})
		if err != nil {
			t.Fatalf("DecompressQuietReserving failed: %v", err)
		}
		if !bytes.Equal(out, plain) {
			t.Fatalf("decoded mismatch: len=%d want %d", len(out), len(plain))
		}
		wantCap := int64(16 << 20)
		if int64(cap(out)) != wantCap {
			t.Fatalf("output cap = %d (%.2f MiB), want %d (16 MiB doubling step)",
				cap(out), float64(cap(out))/(1<<20), wantCap)
		}
		wantPeak := int64(8<<20) + int64(16<<20) + gzipDecoderStateBytes
		if got := peak.Load(); got != wantPeak {
			t.Fatalf("peak reserved = %d (%.2f MiB), want %d (%.2f MiB; 8 MiB + 16 MiB + decoder state)",
				got, float64(got)/(1<<20), wantPeak, float64(wantPeak)/(1<<20))
		}
		if got := posCalls.Load(); got != 3 {
			t.Fatalf("positive reserve calls = %d, want 3 (decoder state + 8 MiB initial + 16 MiB grow)", got)
		}
		if got := cur.Load(); got != wantCap {
			t.Fatalf("residual reserved = %d, want %d", got, wantCap)
		}
	})
}
