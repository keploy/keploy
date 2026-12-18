package log

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	"go.uber.org/zap/zapcore"
)

type statefulStreamRedactor struct {
	cutsConsole   bool
	cutsPersisted bool
	marker        string
}

func (r *statefulStreamRedactor) RedactEntry(*zapcore.Entry) {}
func (r *statefulStreamRedactor) RedactField(*zapcore.Field) {}
func (r *statefulStreamRedactor) RedactEncoded(text string) string {
	return text
}
func (r *statefulStreamRedactor) CutsChildOutput() bool {
	return r.cutsConsole
}
func (r *statefulStreamRedactor) CutsPersistedChildOutput() bool {
	return r.cutsPersisted
}
func (r *statefulStreamRedactor) RedactChildOutput(s string) string {
	return strings.ReplaceAll(s, r.marker, "[CUT]")
}
func (r *statefulStreamRedactor) HoldChildOutput(string) int { return 0 }

func (r *statefulStreamRedactor) NewChildOutputStream() (func(string, bool) string, func(string) int) {
	inBlock := false
	redact := func(line string, _ bool) string {
		if inBlock {
			if strings.Contains(line, "END-SECRET") {
				inBlock = false
			}
			return "[CUT-BLOCK]"
		}
		if strings.Contains(line, "BEGIN-SECRET") {
			inBlock = true
			return "[CUT-BLOCK]"
		}
		return strings.ReplaceAll(line, r.marker, "[CUT]")
	}
	hold := func(text string) int {
		if inBlock {
			return len(text)
		}
		return 0
	}
	return redact, hold
}

func TestChildOutputWriter_PerWriterStreamIsolationAndRedactorSwap(t *testing.T) {
	r1 := &statefulStreamRedactor{cutsConsole: true, cutsPersisted: true, marker: "SECRET1"}
	SetRedactor(r1)
	t.Cleanup(func() { SetRedactor(nil) })

	var dstA, dstB bytes.Buffer
	wA := NewChildOutputWriter(&dstA)
	wB := NewChildOutputWriter(&dstB)

	// Enter multi-line secret block on stream A while stream B prints normal lines.
	if _, err := wA.Write([]byte("BEGIN-SECRET\nbody-line-A\n")); err != nil {
		t.Fatalf("wA.Write: %v", err)
	}
	if _, err := wB.Write([]byte("plain-line-B\n")); err != nil {
		t.Fatalf("wB.Write: %v", err)
	}
	if got := dstB.String(); got != "plain-line-B\n" {
		t.Fatalf("stream B was affected by stream A's multi-line state: %q", got)
	}

	if _, err := wA.Write([]byte("END-SECRET\nafter-A\n")); err != nil {
		t.Fatalf("wA.Write end: %v", err)
	}
	if err := wA.Flush(); err != nil {
		t.Fatalf("wA.Flush: %v", err)
	}
	if strings.Contains(dstA.String(), "body-line-A") {
		t.Fatalf("stream A leaked multi-line body: %q", dstA.String())
	}
	if !strings.Contains(dstA.String(), "after-A\n") {
		t.Fatalf("stream A did not resume after END-SECRET: %q", dstA.String())
	}

	// Swapping the active redactor must re-bind the writer's stream cleanly.
	r2 := &statefulStreamRedactor{cutsConsole: true, cutsPersisted: true, marker: "SECRET2"}
	SetRedactor(r2)
	if _, err := wB.Write([]byte("has SECRET2 here\n")); err != nil {
		t.Fatalf("wB.Write after swap: %v", err)
	}
	if strings.Contains(dstB.String(), "SECRET2") {
		t.Fatalf("stream B did not re-bind after SetRedactor: %q", dstB.String())
	}

	// Concurrent writers must never race on per-writer stream state.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var buf bytes.Buffer
			w := NewChildOutputWriter(&buf)
			for i := 0; i < 20; i++ {
				_, _ = w.Write([]byte("BEGIN-SECRET\nsecret-payload\nEND-SECRET\nok\n"))
			}
			_ = w.Flush()
			if strings.Contains(buf.String(), "secret-payload") {
				t.Errorf("concurrent writer leaked secret-payload")
			}
		}()
	}
	wg.Wait()
}

func TestPersistedChildOutputWriter_CutsEvenWhenConsoleCuttingIsOff(t *testing.T) {
	r := &statefulStreamRedactor{cutsConsole: false, cutsPersisted: true, marker: "TTY_SECRET"}
	SetRedactor(r)
	t.Cleanup(func() { SetRedactor(nil) })

	if CutsChildOutput() {
		t.Fatal("CutsChildOutput() = true, want false")
	}
	if !CutsPersistedChildOutput() {
		t.Fatal("CutsPersistedChildOutput() = false, want true")
	}

	// Plain writer respects CutsChildOutput == false.
	var plain bytes.Buffer
	wp := NewChildOutputWriter(&plain)
	_, _ = wp.Write([]byte("line TTY_SECRET\n"))
	if plain.String() != "line TTY_SECRET\n" {
		t.Fatalf("plain writer cut when CutsChildOutput=false: %q", plain.String())
	}

	// Persisted writer cuts both single-line and multi-line secrets.
	var persisted bytes.Buffer
	ws := NewPersistedChildOutputWriter(&persisted)
	_, _ = ws.Write([]byte("line TTY_SECRET\nBEGIN-SECRET\nhidden-body\nEND-SECRET\nafter\n"))
	_ = ws.Flush()
	got := persisted.String()
	if strings.Contains(got, "TTY_SECRET") || strings.Contains(got, "hidden-body") {
		t.Fatalf("persisted writer leaked secret while CutsChildOutput=false: %q", got)
	}
	if !strings.Contains(got, "after\n") {
		t.Fatalf("persisted writer lost trailing line: %q", got)
	}
}

// pieceRecorder is a stream redactor that records each piece it is given and
// whether a line end followed it.
type pieceRecorder struct {
	statefulStreamRedactor
	pieces []string
}

func (r *pieceRecorder) NewChildOutputStream() (func(string, bool) string, func(string) int) {
	redact := func(piece string, ended bool) string {
		mark := "|"
		if ended {
			mark = "$"
		}
		r.pieces = append(r.pieces, piece+mark)
		return piece
	}
	// Let go of all but the last 2 bytes of an unended line.
	hold := func(text string) int { return min(2, len(text)) }
	return redact, hold
}

// TestChildOutputWriter_StreamPiecesSayWhetherTheLineEnded checks that a
// stream redactor is told which pieces end their line: a piece let go of an
// unended line, a line written whole at maxHeldLine and Flush say false, a
// line end says true, so a redactor can read a line that comes in pieces as
// one line.
func TestChildOutputWriter_StreamPiecesSayWhetherTheLineEnded(t *testing.T) {
	r := &pieceRecorder{statefulStreamRedactor: statefulStreamRedactor{cutsConsole: true, cutsPersisted: true}}
	SetRedactor(r)
	t.Cleanup(func() { SetRedactor(nil) })

	var dst bytes.Buffer
	w := NewChildOutputWriter(&dst)
	for _, p := range []string{"abcdef", "ghij\nkl", "mn\r\n", "tail"} {
		if _, err := w.Write([]byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	want := []string{"abcd|", "efghij$", "klmn$", "$", "ta|", "il|"}
	if strings.Join(r.pieces, " ") != strings.Join(want, " ") {
		t.Fatalf("pieces = %q, want %q", r.pieces, want)
	}
	if got := dst.String(); got != "abcdefghij\nklmn\r\ntail" {
		t.Fatalf("output = %q", got)
	}

	// A line longer than maxHeldLine is written at the cap as a piece that
	// does not end its line.
	r.pieces = nil
	w2 := NewChildOutputWriter(&bytes.Buffer{})
	if _, err := w2.Write(bytes.Repeat([]byte("x"), maxHeldLine+10)); err != nil {
		t.Fatal(err)
	}
	for _, p := range r.pieces {
		if strings.HasSuffix(p, "$") {
			t.Fatalf("a piece of an unended over-long line said it ended the line: %q", p[len(p)-8:])
		}
	}
}
