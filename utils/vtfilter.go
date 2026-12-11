package utils

import (
	"io"
	"sync"

	keployLog "go.keploy.io/server/v3/utils/log"
)

// maxVTSGRParams matches utils/log/ansi.go's maxSGRParameters so SGR sequences
// passed through from a Windows ConPTY obey the same cross-terminal safety
// ceiling as Keploy's own ANSI logger.
const maxVTSGRParams = 16

// maxVTCSIBuf bounds buffered CSI parameter/intermediate bytes so a malformed
// or hostile escape sequence cannot grow memory unboundedly.
const maxVTCSIBuf = 256

// maxVTStringDiscard bounds bytes discarded inside an unterminated DCS/SOS/PM/APC
// string so a malformed sequence cannot silence subsequent output forever.
const maxVTStringDiscard = 8192

type vtState uint8

const (
	vtStateGround vtState = iota
	vtStateEsc
	vtStateEscIntermediate
	vtStateCSI
	vtStateOSC
	vtStateOSCEsc
	vtStateString
	vtStateStringEsc
)

// vtFilterWriter is a streaming, byte-by-byte VT100/ANSI escape filter for
// output read from a Windows ConPTY.
//
// When keepSGR is true (an interactive TTY console with ANSI enabled), safe
// SGR colour/style sequences (CSI ... m validated by readSafeSGR) are
// preserved and an open SGR attribute is automatically closed with "\x1b[0m"
// before '\n' and on Flush so child colours cannot bleed into Keploy's own
// terminal lines. All destructive sequences (screen clear, cursor movement,
// hide/show cursor, OSC title/hyperlinks, DCS/SOS/PM/APC, DSR, SGR 11/12/58,
// oversized parameter lists) are stripped.
//
// When keepSGR is false (pipe, CI log, redirected stdout, --disable-ansi, or
// persisted tee sink), every VT escape sequence including SGR is stripped so
// downstream readers and persisted logs see plain text.
type vtFilterWriter struct {
	mu          sync.Mutex
	dst         io.Writer
	keepSGR     bool
	state       vtState
	sgrActive   bool
	csiBuf      []byte
	csiOverflow bool
	strDiscard  int
	out         []byte
}

func newVTFilterWriter(dst io.Writer, keepSGR bool) *vtFilterWriter {
	return &vtFilterWriter{
		dst:     dst,
		keepSGR: keepSGR,
		csiBuf:  make([]byte, 0, 32),
		out:     make([]byte, 0, 256),
	}
}

func (f *vtFilterWriter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.out = f.out[:0]
	for _, b := range p {
		f.feed(b)
	}
	if len(f.out) > 0 {
		if _, err := f.dst.Write(f.out); err != nil {
			return len(p), err
		}
	}
	return len(p), nil
}

// Flush closes any open SGR attribute (when keepSGR is enabled), resets any
// truncated incomplete escape sequence at stream end without leaking raw
// escape bytes, and flushes the downstream writer if it implements Flush.
func (f *vtFilterWriter) Flush() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.state = vtStateGround
	f.csiBuf = f.csiBuf[:0]
	f.csiOverflow = false
	f.strDiscard = 0

	var writeErr error
	if f.keepSGR && f.sgrActive {
		f.sgrActive = false
		_, writeErr = f.dst.Write([]byte("\x1b[0m"))
	}
	if fl, ok := f.dst.(interface{ Flush() error }); ok {
		if ferr := fl.Flush(); ferr != nil && writeErr == nil {
			writeErr = ferr
		}
	}
	return writeErr
}

func (f *vtFilterWriter) emitGroundByte(b byte) {
	if b == '\n' && f.keepSGR && f.sgrActive {
		f.out = append(f.out, "\x1b[0m"...)
		f.sgrActive = false
	}
	f.out = append(f.out, b)
}

func (f *vtFilterWriter) feed(b byte) {
	switch f.state {
	case vtStateGround:
		if b == 0x1b {
			f.state = vtStateEsc
			return
		}
		f.emitGroundByte(b)

	case vtStateEsc:
		switch {
		case b == '[':
			f.csiBuf = f.csiBuf[:0]
			f.csiOverflow = false
			f.state = vtStateCSI
		case b == ']':
			f.strDiscard = 0
			f.state = vtStateOSC
		case b == 'P' || b == 'X' || b == '^' || b == '_':
			f.strDiscard = 0
			f.state = vtStateString
		case b >= 0x20 && b <= 0x2f:
			f.state = vtStateEscIntermediate
		case b >= 0x30 && b <= 0x7e:
			// Single-byte ESC sequence (e.g. ESC 7, ESC 8, ESC =, ESC >): strip.
			f.state = vtStateGround
		case b == 0x1b:
			// Back-to-back ESC: stay in vtStateEsc.
		default:
			f.state = vtStateGround
			if b == '\n' || b == '\r' {
				f.emitGroundByte(b)
			}
		}

	case vtStateEscIntermediate:
		switch {
		case b >= 0x20 && b <= 0x2f:
			// Consume additional intermediate bytes.
		case b >= 0x30 && b <= 0x7e:
			// Final byte of nF sequence (e.g. ESC ( B): strip.
			f.state = vtStateGround
		case b == 0x1b:
			f.state = vtStateEsc
		default:
			f.state = vtStateGround
			if b == '\n' || b == '\r' {
				f.emitGroundByte(b)
			}
		}

	case vtStateCSI:
		switch {
		case b >= 0x20 && b <= 0x3f:
			if len(f.csiBuf) < maxVTCSIBuf {
				f.csiBuf = append(f.csiBuf, b)
			} else {
				f.csiOverflow = true
			}
		case b >= 0x40 && b <= 0x7e:
			if b == 'm' && f.keepSGR && !f.csiOverflow {
				if leaves, alike := readSafeSGR(f.csiBuf, f.sgrActive); alike {
					f.out = append(f.out, 0x1b, '[')
					f.out = append(f.out, f.csiBuf...)
					f.out = append(f.out, 'm')
					f.sgrActive = leaves
				}
			}
			f.csiBuf = f.csiBuf[:0]
			f.csiOverflow = false
			f.state = vtStateGround
		case b == 0x1b:
			f.csiBuf = f.csiBuf[:0]
			f.csiOverflow = false
			f.state = vtStateEsc
		case b == 0x18 || b == 0x1a:
			// CAN / SUB aborts CSI.
			f.csiBuf = f.csiBuf[:0]
			f.csiOverflow = false
			f.state = vtStateGround
		case b == '\n' || b == '\r':
			// Malformed CSI terminated by line break: recover so lines are never lost.
			f.csiBuf = f.csiBuf[:0]
			f.csiOverflow = false
			f.state = vtStateGround
			f.emitGroundByte(b)
		default:
			// Ignore stray control bytes inside CSI.
		}

	case vtStateOSC:
		switch b {
		case 0x07: // BEL terminates OSC.
			f.state = vtStateGround
		case 0x1b:
			f.state = vtStateOSCEsc
		case 0x18, 0x1a:
			f.state = vtStateGround
		case '\n':
			// ConPTY OSC strings never span lines; recover on newline.
			f.state = vtStateGround
			f.emitGroundByte(b)
		default:
			f.strDiscard++
			if f.strDiscard >= maxVTStringDiscard {
				f.state = vtStateGround
			}
		}

	case vtStateOSCEsc:
		if b == '\\' {
			// ST (ESC \) terminates OSC.
			f.state = vtStateGround
			return
		}
		if b == 0x1b {
			return
		}
		// Malformed OSC followed by a new ESC sequence.
		f.state = vtStateEsc
		f.feed(b)

	case vtStateString:
		switch b {
		case 0x1b:
			f.state = vtStateStringEsc
		case 0x18, 0x1a:
			f.state = vtStateGround
		default:
			f.strDiscard++
			if f.strDiscard >= maxVTStringDiscard {
				f.state = vtStateGround
			}
		}

	case vtStateStringEsc:
		if b == '\\' {
			// ST (ESC \) terminates DCS/SOS/PM/APC.
			f.state = vtStateGround
			return
		}
		if b == 0x1b {
			return
		}
		if b == 0x18 || b == 0x1a {
			f.state = vtStateGround
			return
		}
		f.strDiscard++
		if f.strDiscard >= maxVTStringDiscard {
			f.state = vtStateGround
			return
		}
		f.state = vtStateString
	}
}

// readSafeSGR validates SGR parameter bytes (between "ESC[" and "m") using the
// same cross-terminal allowlist as utils/log/ansi.go's readSGR:
//   - only ASCII digits and ';' (rejects private markers ?, >, <, =, :, etc.);
//   - at most maxVTSGRParams parameters, each <= 255;
//   - rejects 11, 12 (Linux console alternate display modes) and 58 (underline colour);
//   - 38 and 48 must be followed by 5;n or 2;r;g;b with no truncated colour.
func readSafeSGR(params []byte, on bool) (leaves, alike bool) {
	for _, c := range params {
		if c != ';' && (c < '0' || c > '9') {
			return on, false
		}
	}
	form := false
	colour, value, count := 0, 0, 0
	for i := 0; i <= len(params); i++ {
		if i < len(params) && params[i] != ';' {
			value = value*10 + int(params[i]-'0')
			if value > 255 {
				return on, false
			}
			continue
		}
		count++
		if count > maxVTSGRParams {
			return on, false
		}
		switch {
		case form:
			form = false
			switch value {
			case 5:
				colour = 1
			case 2:
				colour = 3
			default:
				return on, false
			}
		case colour > 0:
			colour--
		case value == 11 || value == 12 || value == 58:
			return on, false
		case value == 0:
			on = false
		case value != 10:
			on = true
			form = value == 38 || value == 48
		}
		value = 0
	}
	return on, !form && colour == 0
}

// conptyOutputWriter fans out filtered ConPTY bytes through secret redaction
// before any sink receives them, and applies a post-redaction VT filter before
// writing to each sink:
//   - console: vtFilterWriter(keepSGR=consoleKeepSGR) -> NewChildOutputWriter -> vtFilterWriter(keepSGR=consoleKeepSGR) -> consoleDst
//   - tee (when non-nil): vtFilterWriter(keepSGR=false) -> NewPersistedChildOutputWriter -> vtFilterWriter(keepSGR=false) -> teeDst
//
// Pre-redaction filtering ensures ConPTY control escapes cannot split a secret
// token across redaction boundaries; post-redaction filtering ensures a
// format-preserving redactor that maps letters to letters cannot turn a safe
// SGR sequence (e.g. "\x1b[32m") into a destructive CSI sequence (e.g.
// "\x1b[32J" or "\x1b[6n") before it reaches consoleDst.
type conptyOutputWriter struct {
	console     *vtFilterWriter
	consolePost *vtFilterWriter
	tee         *vtFilterWriter
	teePost     *vtFilterWriter
}

func newConPTYOutputWriter(consoleDst io.Writer, teeDst io.Writer, consoleKeepSGR bool) *conptyOutputWriter {
	if consoleDst == nil {
		consoleDst = io.Discard
	}
	consolePost := newVTFilterWriter(dropErrors{consoleDst}, consoleKeepSGR)
	consoleRedacted := keployLog.NewChildOutputWriter(consolePost)
	w := &conptyOutputWriter{
		console:     newVTFilterWriter(consoleRedacted, consoleKeepSGR),
		consolePost: consolePost,
	}
	if teeDst != nil {
		teePost := newVTFilterWriter(dropErrors{teeDst}, false)
		teeRedacted := keployLog.NewPersistedChildOutputWriter(teePost)
		w.tee = newVTFilterWriter(teeRedacted, false)
		w.teePost = teePost
	}
	return w
}

func (w *conptyOutputWriter) Write(p []byte) (int, error) {
	_, _ = w.console.Write(p)
	if w.tee != nil {
		_, _ = w.tee.Write(p)
	}
	return len(p), nil
}

func (w *conptyOutputWriter) Flush() error {
	_ = w.console.Flush()
	_ = w.consolePost.Flush()
	if w.tee != nil {
		_ = w.tee.Flush()
		_ = w.teePost.Flush()
	}
	return nil
}
