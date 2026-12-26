package util

import (
	"bufio"
	"bytes"
	"io"
	"testing"
)

func TestPrefixReaderDropsPrefixAfterConsumption(t *testing.T) {
	r := NewPrefixReader([]byte("prefix"), bytes.NewBufferString("suffix"))

	buf, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("failed to read from PrefixReader: %v", err)
	}

	if got, want := string(buf), "prefixsuffix"; got != want {
		t.Fatalf("unexpected data read. got %q want %q", got, want)
	}

	if r.prefix != nil {
		t.Fatal("expected prefix backing slice to be released after read")
	}
}

func TestPrefixReaderBuffered(t *testing.T) {
	var nilReader *PrefixReader
	if got := nilReader.Buffered(); got != 0 {
		t.Fatalf("nil PrefixReader.Buffered() = %d, want 0", got)
	}

	br := bufio.NewReader(bytes.NewBufferString("suffix"))
	if _, err := br.Peek(3); err != nil {
		t.Fatalf("Peek: %v", err)
	}
	r := NewPrefixReader([]byte("prefix"), br)
	if got, want := r.Buffered(), len("prefix")+br.Buffered(); got != want {
		t.Fatalf("initial Buffered() = %d, want %d", got, want)
	}

	part := make([]byte, 4)
	if _, err := io.ReadFull(r, part); err != nil {
		t.Fatalf("ReadFull(4): %v", err)
	}
	if got, want := r.Buffered(), 2+br.Buffered(); got != want {
		t.Fatalf("after 4-byte read Buffered() = %d, want %d", got, want)
	}

	rest, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(part)+string(rest) != "prefixsuffix" {
		t.Fatalf("combined read = %q, want %q", string(part)+string(rest), "prefixsuffix")
	}
	if got := r.Buffered(); got != 0 {
		t.Fatalf("post-drain Buffered() = %d, want 0", got)
	}
}
