package fakeconn

import (
	"bytes"
	"io"
	"testing"
	"time"
	"unsafe"
)

// Every connection has two FakeConns. The tap took the place of a field a
// FakeConn already had (a copy of consumed), and HoldFrom added one atomic
// timestamp: 312 bytes on a 64-bit platform, still in the 320 byte size class.
func TestFakeConnSize(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("sized for a 64-bit platform")
	}
	if got := unsafe.Sizeof(FakeConn{}); got > 312 {
		t.Fatalf("a FakeConn is %d bytes, more than the 312 it was", got)
	}
}

// The tap is told of every byte as it leaves the FakeConn, in the stream's
// order, however it leaves: read, swallowed below the discard watermark,
// dropped by the floor, or discarded by SkipThrough's cut. A peeked chunk has
// not left it, and Consumed counts what the tap was told.
func TestTheTapIsToldOfEveryByteAsItLeaves(t *testing.T) {
	ch := make(chan Chunk, 8)
	at := func(s int64) time.Time { return time.Unix(s, 0) }
	ch <- Chunk{Bytes: []byte("ab"), ConnSeq: 1, ReadAt: at(1)}   // swallowed: below the watermark
	ch <- Chunk{Bytes: []byte("cdef"), ConnSeq: 2, ReadAt: at(2)} // read in part, the rest cut
	ch <- Chunk{Bytes: []byte("gh"), ConnSeq: 3, ReadAt: at(2)}   // cut
	ch <- Chunk{Bytes: []byte("ij"), ConnSeq: 4, ReadAt: at(5)}   // dropped by the floor: numbered before 6
	ch <- Chunk{Bytes: []byte("kl"), ConnSeq: 6, ReadAt: at(6)}   // read
	close(ch)
	f := New(ch, nil, nil)
	var told []byte
	f.Tap(func(b []byte) { told = append(told, b...) })

	f.DiscardBefore(2)
	p := make([]byte, 1)
	if n, err := f.Read(p); n != 1 || err != nil || p[0] != 'c' {
		t.Fatalf("Read = %d %v %q, want the c after the swallowed ab", n, err, p[:n])
	}
	if n, _, err := f.SkipThrough(at(3)); err != nil || n != 5 {
		t.Fatalf("SkipThrough = %d, %v, want the 5 bytes captured before 3s cut", n, err)
	}
	f.DropBefore(6, func(Dropped) {})
	if c, err := f.Peek(); err != nil || string(c.Bytes) != "kl" {
		t.Fatalf("Peek = %q, %v, want kl past the floor", c.Bytes, err)
	}
	if want := "abcdefghij"; string(told) != want {
		t.Fatalf("the tap was told %q before the peeked chunk was read, want %q", told, want)
	}
	if _, err := io.ReadAll(f); err != nil {
		t.Fatal(err)
	}
	if want := "abcdefghijkl"; string(told) != want {
		t.Fatalf("the tap was told %q, want every byte of the stream once, in order: %q", told, want)
	}
	if got := f.Consumed(); got != int64(len(told)) {
		t.Fatalf("Consumed = %d, the tap was told %d bytes", got, len(told))
	}

	f.Tap(nil)
	if _, err := f.Read(p); err != io.EOF {
		t.Fatalf("Read after the end = %v, want io.EOF", err)
	}
	if !bytes.Equal(told, []byte("abcdefghijkl")) {
		t.Fatalf("the tap removed was told %q", told)
	}
}

func TestFakeConnOnChunkObservesEveryChunkInOrder(t *testing.T) {
	var nilFC *FakeConn
	nilFC.OnChunk(func(Chunk) {})

	ch := make(chan Chunk, 4)
	ch <- Chunk{Dir: FromDest, ConnSeq: 100, SeqNo: 1, Bytes: []byte("hello")}
	ch <- Chunk{Dir: FromDest, ConnSeq: 112, SeqNo: 2, Bytes: []byte("world!")}
	ch <- Chunk{Dir: FromDest, ConnSeq: 120, SeqNo: 3, Bytes: []byte("tail")}
	close(ch)

	f := New(ch, nil, nil)
	var seen []Chunk
	f.OnChunk(func(c Chunk) { seen = append(seen, c) })

	// Partial reads of the first chunk must still fire OnChunk only once for it.
	buf := make([]byte, 2)
	for i := 0; i < 3; i++ {
		if _, err := f.Read(buf); err != nil {
			t.Fatalf("Read %d: %v", i, err)
		}
	}
	if len(seen) != 1 || seen[0].ConnSeq != 100 || seen[0].SeqNo != 1 || string(seen[0].Bytes) != "hello" {
		t.Fatalf("after first chunk: seen=%+v, want single chunk seq=100", seen)
	}

	// Read second chunk, then clear callback before third chunk.
	if c, err := f.ReadChunk(); err != nil || string(c.Bytes) != "world!" {
		t.Fatalf("ReadChunk = (%q, %v), want world!", c.Bytes, err)
	}
	if len(seen) != 2 || seen[1].ConnSeq != 112 || seen[1].SeqNo != 2 {
		t.Fatalf("after second chunk: seen=%+v, want 2 chunks", seen)
	}
	f.OnChunk(nil)
	if c, err := f.ReadChunk(); err != nil || string(c.Bytes) != "tail" {
		t.Fatalf("ReadChunk tail = (%q, %v), want tail", c.Bytes, err)
	}
	if len(seen) != 2 {
		t.Fatalf("cleared OnChunk still fired: len(seen)=%d, want 2", len(seen))
	}
}
