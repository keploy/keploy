package log

import (
	"bytes"
	"io"
	"sync"
)

// ChildOutputRedactor is a Redactor that also cuts what the processes keploy
// starts print on their way to keploy's console: an app, docker compose and
// the containers it attaches to, an agent. It is optional. A Redactor without
// it leaves child output as the child wrote it, which is what keploy did
// before it existed: the redactor's pass over log lines (RedactEncoded) is
// keploy's, and may rewrite text an app's own lines are read for.
//
// Child output is cut a line at a time, and in pieces of a line not yet
// ended, so a value is cut only where it sits inside one line: a value that
// holds a line end (a PEM key, a JSON document) is cut only by the forms the
// implementation registers for its lines.
//
//   - CutsChildOutput says whether it has anything to cut now.
//   - RedactChildOutput cuts one line, or a piece of one HoldChildOutput let
//     go, given without its line end.
//   - HoldChildOutput is how many bytes at the end of text, a line not yet
//     ended, are held until more of it comes: those that may start a value
//     the next bytes complete, and any whole value they would leave split. So
//     what comes before them is cut on its own, by RedactChildOutput, as the
//     whole line would be. 0 lets all of text go.
//
// All three are called from any goroutine.
type ChildOutputRedactor interface {
	CutsChildOutput() bool
	RedactChildOutput(line string) string
	HoldChildOutput(text string) int
}

// ChildOutputStreamRedactor is an optional extension of ChildOutputRedactor
// for redactors that keep per-stream state across child-output lines (such as
// multi-line PEM private keys or YAML block scalars).
//
// NewChildOutputStream returns a fresh (redact, hold) pair for one stream
// (one ChildOutputWriter or one container tail). Both functions are called
// sequentially while the stream owner holds its mutex. redact gets each
// piece of the stream as it is written out, in order: ended says whether a
// line end follows the piece. A piece with ended false is the start, or a
// further part, of a line not yet ended (what hold let go of, a line written
// whole at its cap, or Flush), and the next piece goes on with that line.
type ChildOutputStreamRedactor interface {
	NewChildOutputStream() (redact func(piece string, ended bool) string, hold func(text string) int)
}

// PersistedChildOutputRedactor is an optional extension of ChildOutputRedactor
// for redactors that keep interactive terminal children on their TTY
// (CutsChildOutput() == false on a TTY), yet still scrub child output copied
// into a persisted sink (tee, app tail, debug log, or bundle).
type PersistedChildOutputRedactor interface {
	CutsPersistedChildOutput() bool
}

// cuttingChildOutput is the active redactor when it cuts child output now.
func cuttingChildOutput() ChildOutputRedactor {
	c, _ := loadRedactor().(ChildOutputRedactor)
	if c == nil || !c.CutsChildOutput() {
		return nil
	}
	return c
}

// cuttingPersistedChildOutput is the active redactor when it cuts persisted
// child output now (either because CutsChildOutput is true, or because it
// implements PersistedChildOutputRedactor with CutsPersistedChildOutput true).
func cuttingPersistedChildOutput() ChildOutputRedactor {
	r := loadRedactor()
	c, _ := r.(ChildOutputRedactor)
	if c == nil {
		return nil
	}
	if c.CutsChildOutput() {
		return c
	}
	if p, ok := r.(PersistedChildOutputRedactor); ok && p.CutsPersistedChildOutput() {
		return c
	}
	return nil
}

// CutsChildOutput says whether the active redactor cuts anything from what a
// child process prints, now.
func CutsChildOutput() bool {
	return cuttingChildOutput() != nil
}

// CutsPersistedChildOutput says whether the active redactor cuts child output
// copied to a persisted sink (tee, app tail, debug log, or bundle), even when
// CutsChildOutput is false to preserve an interactive terminal's TTY.
func CutsPersistedChildOutput() bool {
	return cuttingPersistedChildOutput() != nil
}

// RedactChildOutput is one line a child process printed (without its line
// end), cut by the active redactor, or as it is when that cuts nothing from
// child output now.
func RedactChildOutput(line string) string {
	if c := cuttingChildOutput(); c != nil {
		return c.RedactChildOutput(line)
	}
	return line
}

// RedactPersistedChildOutput cuts one child-output line bound for a persisted
// sink whenever the active redactor cuts console or persisted child output.
func RedactPersistedChildOutput(line string) string {
	if c := cuttingPersistedChildOutput(); c != nil {
		return c.RedactChildOutput(line)
	}
	return line
}

// NewPersistedChildOutputStream returns a per-stream line redactor for one
// persisted line-oriented sink (such as one container's app tail). It binds a
// per-stream instance when the active redactor implements
// ChildOutputStreamRedactor and re-binds if SetRedactor replaces the redactor.
// The returned function is not safe for concurrent calls; callers serialize
// per stream.
func NewPersistedChildOutputStream() func(line string) string {
	var owner Redactor
	var streamRedact func(string, bool) string
	return func(line string) string {
		c := cuttingPersistedChildOutput()
		if c == nil {
			owner = nil
			streamRedact = nil
			return line
		}
		r := loadRedactor()
		if sr, ok := r.(ChildOutputStreamRedactor); ok {
			if owner != r || streamRedact == nil {
				streamRedact, _ = sr.NewChildOutputStream()
				owner = r
			}
			return streamRedact(line, true)
		}
		owner = nil
		streamRedact = nil
		return c.RedactChildOutput(line)
	}
}

// holdChildOutput is the active redactor's HoldChildOutput, kept within
// text, or 0 when it cuts nothing from child output now.
func holdChildOutput(text string) int {
	c := cuttingChildOutput()
	if c == nil {
		return 0
	}
	h := c.HoldChildOutput(text)
	if h < 0 {
		return 0
	}
	if h > len(text) {
		return len(text)
	}
	return h
}

// maxHeldLine is the most of one unended line a ChildOutputWriter holds. A
// held piece that reaches it is written out cut as it stands, so a child that
// never ends a line cannot grow keploy's memory: only a value longer than it
// can be split there, and is then not cut.
const maxHeldLine = 64 << 10

// ChildOutputWriter writes what a child process prints to dst, cut by
// RedactChildOutput. A line ends at '\n' or at '\r' (a terminal's redrawn
// progress line ends at '\r' alone), and is written with its line end as it
// came. Of a line not yet ended it writes at once all that HoldChildOutput
// lets go, so a prompt or a "Listening..." shows as it comes, and holds the
// rest until the line goes on, ends, or Flush: so a value split across two
// writes is still cut.
//
// It is safe for concurrent use, though each stream wants its own writer: one
// line is held per writer.
type ChildOutputWriter struct {
	mu           sync.Mutex
	dst          io.Writer
	held         []byte
	persisted    bool
	streamOwner  Redactor
	streamRedact func(string, bool) string
	streamHold   func(string) int
}

// NewChildOutputWriter returns a ChildOutputWriter onto dst.
func NewChildOutputWriter(dst io.Writer) *ChildOutputWriter {
	return &ChildOutputWriter{dst: dst}
}

// NewPersistedChildOutputWriter returns a ChildOutputWriter onto dst that also
// cuts when the active redactor implements PersistedChildOutputRedactor with
// CutsPersistedChildOutput true (for example, a tee or app-tail copy made
// while keploy's stdout is an interactive terminal).
func NewPersistedChildOutputWriter(dst io.Writer) *ChildOutputWriter {
	return &ChildOutputWriter{dst: dst, persisted: true}
}

// Write takes p, and writes out every line it ends and what HoldChildOutput
// lets go of the line it leaves unended. Its count is of p's bytes taken,
// written or held: a piece whose write to dst failed is dropped, and counted
// taken, so a caller that writes the rest again repeats none of it.
func (w *ChildOutputWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	taken := 0
	for taken < len(p) {
		rest := p[taken:]
		i := bytes.IndexAny(rest, "\r\n")
		if i < 0 {
			room := maxHeldLine - len(w.held)
			if len(rest) < room {
				w.held = append(w.held, rest...)
				return len(p), w.writeUnended()
			}
			// Full: what may start a value is still held, unless it is all
			// of it.
			w.held = append(w.held, rest[:room]...)
			taken += room
			err := w.writeUnended()
			if err == nil && len(w.held) >= maxHeldLine {
				err = w.writeHeld(len(w.held), nil)
			}
			if err != nil {
				return taken, err
			}
			continue
		}
		w.held = append(w.held, rest[:i]...)
		taken += i + 1
		if err := w.writeHeld(len(w.held), rest[i:i+1]); err != nil {
			return taken, err
		}
	}
	return len(p), nil
}

// Flush writes out the line held unended, cut. Call it once the child's
// output has ended.
func (w *ChildOutputWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.held) == 0 {
		return nil
	}
	return w.writeHeld(len(w.held), nil)
}

// activeStreamLocked resolves the redactor that cuts output for this writer
// now, and its per-writer (redact, hold) pair when it keeps per-stream state,
// while w.mu is held. c is nil when the active redactor does not cut output
// for this writer; redact and hold are nil when it keeps no per-stream state.
func (w *ChildOutputWriter) activeStreamLocked() (c ChildOutputRedactor, redact func(string, bool) string, hold func(string) int) {
	if w.persisted {
		c = cuttingPersistedChildOutput()
	} else {
		c = cuttingChildOutput()
	}
	if c == nil {
		w.streamOwner = nil
		w.streamRedact = nil
		w.streamHold = nil
		return nil, nil, nil
	}
	r := loadRedactor()
	if sr, ok := r.(ChildOutputStreamRedactor); ok {
		if w.streamOwner != r || w.streamRedact == nil {
			w.streamRedact, w.streamHold = sr.NewChildOutputStream()
			w.streamOwner = r
		}
		return c, w.streamRedact, w.streamHold
	}
	w.streamOwner = nil
	w.streamRedact = nil
	w.streamHold = nil
	return c, nil, nil
}

// writeUnended writes out what HoldChildOutput lets go of the held, unended
// line.
func (w *ChildOutputWriter) writeUnended() error {
	c, _, holdFn := w.activeStreamLocked()
	if holdFn == nil && c != nil {
		holdFn = c.HoldChildOutput
	}
	h := 0
	if holdFn != nil {
		h = holdFn(string(w.held))
		if h < 0 {
			h = 0
		}
		if h > len(w.held) {
			h = len(w.held)
		}
	}
	n := len(w.held) - h
	if n == 0 {
		return nil
	}
	return w.writeHeld(n, nil)
}

// writeHeld writes the first n held bytes, cut, then end, and keeps the rest
// held.
func (w *ChildOutputWriter) writeHeld(n int, end []byte) error {
	line := string(w.held[:n])
	if c, redactFn, _ := w.activeStreamLocked(); redactFn != nil {
		line = redactFn(line, end != nil)
	} else if c != nil {
		line = c.RedactChildOutput(line)
	}
	w.held = append(w.held[:0], w.held[n:]...)
	_, err := io.WriteString(w.dst, line+string(end))
	return err
}
