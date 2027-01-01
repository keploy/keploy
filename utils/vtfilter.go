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

// Bounds on cursor-movement layout expansion (CUF/CUP/CUD) and total synthetic
// expansion per stream so pathological escape sequences cannot flood sinks
// while legal jumps across the 2048-column no-console ConPTY width stay intact.
const (
	maxVTExpandedSpaces   = 2048
	maxVTExpandedNewlines = 32
	maxVTExpandBudget     = 4096
	maxVTPendingBlanks    = 64
	maxVTPendingSpaces    = maxVTExpandedSpaces
	maxVTPendingSGR       = 256
	clearScreenBlankFill  = 16
	clearScreenMaxRow     = 32
)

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
// preserved unless stripSGRWhenCutting is set and an active redactor cuts
// child output (keployLog.CutsChildOutput() == true), in which case SGR is
// stripped before ChildOutputWriter so SGR escapes inside a secret cannot
// bypass redaction. When SGR is preserved, an opening SGR emitted immediately
// before a line break (e.g. ASP.NET Core SimpleConsoleFormatter under ConPTY)
// is deferred until the next content byte so it colours the next line instead
// of being immediately reset, while any open SGR that already coloured text on
// the current line is automatically closed with "\x1b[0m" before '\n' and on
// Flush so child colours cannot bleed into Keploy's own terminal lines.
// Destructive control sequences (screen clear, hide/show cursor, OSC
// title/hyperlinks, DCS/SOS/PM/APC, DSR, SGR 11/12/58, oversized parameter
// lists) are stripped, while ConPTY cursor layout moves (CUP/HVP, CUF, CHA,
// CUD/CNL, CUU/CPL, VPA) are translated into bounded newlines and spaces using
// a virtual cursor so blank lines, wide space runs, and live status redraws
// (docker compose, jest, .NET, Gradle) never glue lines. Same-row left cursor
// moves start a new line with bounded spacing rather than reprinting prior
// line bytes so partial redraws can never synthesize secret fragments or split
// UTF-8 runes.
//
// When keepSGR is false (pipe, CI log, redirected stdout, --disable-ansi, or
// persisted tee sink), every VT escape sequence including SGR is stripped,
// clear-screen trailing space padding and empty-row fills are dropped, and
// normal non-clear prompt spaces stream immediately so downstream readers and
// persisted logs see clean plain text.
type vtFilterWriter struct {
	mu      sync.Mutex
	dst     io.Writer
	keepSGR bool
	// stripSGRWhenCutting suppresses SGR emission while keployLog.CutsChildOutput()
	// is true so SGR sequences inside a secret cannot hide it from redaction.
	stripSGRWhenCutting bool
	state               vtState
	sgrActive           bool
	pendingSGR          []byte
	row                 int
	col                 int
	hasOutput           bool
	lineDirty           bool
	afterClear          bool
	pendingSpaces       int
	pendingBlanks       []byte
	pendingBlankLines   int
	expandBudget        int
	csiBuf              []byte
	csiOverflow         bool
	strDiscard          int
	out                 []byte
}

func newVTFilterWriter(dst io.Writer, keepSGR bool) *vtFilterWriter {
	return &vtFilterWriter{
		dst:          dst,
		keepSGR:      keepSGR,
		row:          1,
		col:          1,
		expandBudget: maxVTExpandBudget,
		csiBuf:       make([]byte, 0, 32),
		out:          make([]byte, 0, 256),
	}
}

func (f *vtFilterWriter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.out = f.out[:0]
	for _, b := range p {
		// Feed the chunk-boundary-invariant synthetic expansion budget.
		if f.expandBudget < maxVTExpandBudget {
			f.expandBudget += 2
			if f.expandBudget > maxVTExpandBudget {
				f.expandBudget = maxVTExpandBudget
			}
		}
		f.feed(b)
	}
	if len(f.out) > 0 {
		if _, err := f.dst.Write(f.out); err != nil {
			return len(p), err
		}
	}
	return len(p), nil
}

// Flush closes any open SGR attribute (when keepSGR is enabled), flushes any
// pending non-clear blank lines or spaces (dropping clear-screen trailing
// blank-row fill on non-console sinks), resets any truncated incomplete escape
// sequence at stream end without leaking raw escape bytes, and flushes the
// downstream writer if it implements Flush.
func (f *vtFilterWriter) Flush() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.state = vtStateGround
	f.csiBuf = f.csiBuf[:0]
	f.csiOverflow = false
	f.strDiscard = 0

	f.out = f.out[:0]
	if !f.afterClear && len(f.pendingBlanks) > 0 {
		f.out = append(f.out, f.pendingBlanks...)
	}
	f.pendingBlanks = f.pendingBlanks[:0]
	f.pendingBlankLines = 0
	if !f.keepSGR && f.pendingSpaces > 0 && !f.afterClear {
		for i := 0; i < f.pendingSpaces; i++ {
			f.out = append(f.out, ' ')
		}
	}
	f.pendingSpaces = 0
	f.pendingSGR = f.pendingSGR[:0]
	if f.keepSGR && f.sgrActive {
		f.sgrActive = false
		f.out = append(f.out, "\x1b[0m"...)
	}

	var writeErr error
	if len(f.out) > 0 {
		_, writeErr = f.dst.Write(f.out)
	}
	if fl, ok := f.dst.(interface{ Flush() error }); ok {
		if ferr := fl.Flush(); ferr != nil && writeErr == nil {
			writeErr = ferr
		}
	}
	return writeErr
}

func (f *vtFilterWriter) flushPendingBlanksForContent() {
	if len(f.pendingBlanks) > 0 {
		if f.afterClear && f.pendingBlankLines >= clearScreenBlankFill {
			// After a full clear-screen repaint, drop ConPTY's screen-fill run
			// of trailing blank rows before the next frame while keeping real
			// blank-line gaps between content.
			f.pendingBlanks = f.pendingBlanks[:0]
			f.pendingBlankLines = 0
			f.afterClear = false
		} else {
			f.out = append(f.out, f.pendingBlanks...)
			f.pendingBlanks = f.pendingBlanks[:0]
			f.pendingBlankLines = 0
		}
	}
	if f.afterClear && f.row > clearScreenMaxRow {
		f.afterClear = false
	}
}

func (f *vtFilterWriter) flushPendingSGR() {
	if len(f.pendingSGR) == 0 {
		return
	}
	if f.stripSGRWhenCutting && keployLog.CutsChildOutput() {
		f.pendingSGR = f.pendingSGR[:0]
		return
	}
	f.out = append(f.out, f.pendingSGR...)
	f.pendingSGR = f.pendingSGR[:0]
	f.sgrActive = true
}

func (f *vtFilterWriter) flushPendingForContent() {
	f.flushPendingBlanksForContent()
	if f.pendingSpaces > 0 {
		for i := 0; i < f.pendingSpaces; i++ {
			f.out = append(f.out, ' ')
		}
		f.pendingSpaces = 0
	}
	f.flushPendingSGR()
}

func (f *vtFilterWriter) bufferNonConsoleSpaces(n int) {
	if n <= 0 {
		return
	}
	total := f.pendingSpaces + n
	if total <= maxVTPendingSpaces {
		f.pendingSpaces = total
		return
	}
	overflow := total - maxVTPendingSpaces
	f.flushPendingBlanksForContent()
	for i := 0; i < overflow; i++ {
		f.out = append(f.out, ' ')
	}
	f.lineDirty = true
	f.pendingSpaces = maxVTPendingSpaces
}

func (f *vtFilterWriter) emitNewline() {
	f.pendingSpaces = 0
	if !f.keepSGR && f.afterClear && !f.lineDirty && f.hasOutput {
		// Buffer blank rows only after a full clear-screen so ConPTY's
		// trailing blank-row fill can be dropped cleanly while every blank
		// line on normal streams is preserved without a cap.
		f.pendingBlankLines++
		if len(f.pendingBlanks) < maxVTPendingBlanks {
			f.pendingBlanks = append(f.pendingBlanks, '\n')
		}
		f.row++
		f.col = 1
		return
	}
	if f.keepSGR && f.sgrActive {
		f.out = append(f.out, "\x1b[0m"...)
		f.sgrActive = false
	}
	f.out = append(f.out, '\n')
	f.row++
	f.col = 1
	f.lineDirty = false
}

func (f *vtFilterWriter) emitSyntheticNewlines(n int) int {
	if n <= 0 {
		return 0
	}
	if n > maxVTExpandedNewlines {
		n = maxVTExpandedNewlines
	}
	if n > f.expandBudget {
		n = f.expandBudget
	}
	f.expandBudget -= n
	for i := 0; i < n; i++ {
		f.emitNewline()
	}
	return n
}

func (f *vtFilterWriter) emitSpaces(n int) {
	if n <= 0 {
		return
	}
	if n > maxVTExpandedSpaces {
		n = maxVTExpandedSpaces
	}
	if n > f.expandBudget {
		n = f.expandBudget
	}
	if n <= 0 {
		return
	}
	f.expandBudget -= n
	if !f.keepSGR {
		f.bufferNonConsoleSpaces(n)
		f.col += n
		f.hasOutput = true
		return
	}
	f.flushPendingSGR()
	for i := 0; i < n; i++ {
		f.out = append(f.out, ' ')
	}
	f.col += n
	f.hasOutput = true
	f.lineDirty = true
}

func (f *vtFilterWriter) emitGroundByte(b byte) {
	switch b {
	case '\n':
		f.emitNewline()
	case '\r':
		f.pendingSpaces = 0
		if !f.keepSGR && f.afterClear && !f.lineDirty && f.hasOutput {
			// Hold CR of a post-clear blank CRLF line together with its LF.
			if len(f.pendingBlanks) < maxVTPendingBlanks {
				f.pendingBlanks = append(f.pendingBlanks, '\r')
			}
			f.col = 1
			return
		}
		f.out = append(f.out, '\r')
		f.col = 1
	case ' ':
		if !f.keepSGR && f.afterClear {
			f.bufferNonConsoleSpaces(1)
			f.col++
			f.hasOutput = true
			return
		}
		f.flushPendingForContent()
		f.out = append(f.out, ' ')
		f.col++
		f.hasOutput = true
		f.lineDirty = true
	case '\t':
		f.flushPendingForContent()
		f.out = append(f.out, '\t')
		f.col += 8 - ((f.col - 1) % 8)
		f.hasOutput = true
		f.lineDirty = true
	case '\b':
		f.flushPendingForContent()
		f.out = append(f.out, '\b')
		if f.col > 1 {
			f.col--
		}
	default:
		f.flushPendingForContent()
		f.out = append(f.out, b)
		f.hasOutput = true
		f.lineDirty = true
		// Do not advance column on UTF-8 continuation bytes (10xxxxxx).
		if b&0xc0 != 0x80 {
			f.col++
		}
	}
}

// parseCSIParams parses standard non-private CSI decimal parameters (digits
// and ';' only). Returns ok=false if any private marker (?, >, <, =),
// intermediate byte, or non-digit appears.
func parseCSIParams(buf []byte) (p1, p2 int, ok bool) {
	if len(buf) == 0 {
		return 0, 0, true
	}
	idx := 0
	val := 0
	for _, c := range buf {
		switch {
		case c >= '0' && c <= '9':
			if val < 100000 {
				val = val*10 + int(c-'0')
			}
		case c == ';':
			switch idx {
			case 0:
				p1 = val
			case 1:
				p2 = val
			}
			idx++
			val = 0
		default:
			return 0, 0, false
		}
	}
	switch idx {
	case 0:
		p1 = val
	case 1:
		p2 = val
	}
	return p1, p2, true
}

func (f *vtFilterWriter) breakSameRowLeftMove(targetCol int) {
	if f.emitSyntheticNewlines(1) == 0 {
		// Expansion budget exhausted: avoid underflowing row.
		return
	}
	f.row-- // Stay on the same logical row.
	f.col = 1
	if targetCol > 1 {
		f.emitSpaces(targetCol - 1)
	}
}

func (f *vtFilterWriter) handleCSI(final byte) {
	if f.csiOverflow {
		return
	}
	if final == 'm' {
		if f.stripSGRWhenCutting && keployLog.CutsChildOutput() {
			f.pendingSGR = f.pendingSGR[:0]
			return
		}
		if f.keepSGR {
			curOn := f.sgrActive || len(f.pendingSGR) > 0
			if leaves, alike := readSafeSGR(f.csiBuf, curOn); alike {
				seqLen := len(f.csiBuf) + 3
				if !f.sgrActive && leaves {
					if len(f.pendingSGR)+seqLen <= maxVTPendingSGR {
						f.pendingSGR = append(f.pendingSGR, 0x1b, '[')
						f.pendingSGR = append(f.pendingSGR, f.csiBuf...)
						f.pendingSGR = append(f.pendingSGR, 'm')
						return
					}
					f.flushPendingSGR()
					f.out = append(f.out, 0x1b, '[')
					f.out = append(f.out, f.csiBuf...)
					f.out = append(f.out, 'm')
					f.sgrActive = true
					return
				}
				if len(f.pendingSGR) > 0 {
					f.flushPendingSGR()
				}
				f.out = append(f.out, 0x1b, '[')
				f.out = append(f.out, f.csiBuf...)
				f.out = append(f.out, 'm')
				f.sgrActive = leaves
			}
		}
		return
	}

	p1, p2, ok := parseCSIParams(f.csiBuf)
	if !ok {
		// Private-mode CSI (e.g. ?25l, ?25h, ?9001h, ?1004h) or intermediate CSI: strip.
		return
	}

	switch final {
	case 'J': // ED: full screen clear (2 or 3).
		if p1 == 2 || p1 == 3 {
			f.pendingBlanks = f.pendingBlanks[:0]
			f.pendingBlankLines = 0
			f.pendingSpaces = 0
			f.afterClear = true
		}

	case 'H', 'f': // CUP / HVP: move cursor to 1-based (row, col).
		targetRow := p1
		if targetRow <= 0 {
			targetRow = 1
		}
		targetCol := p2
		if targetCol <= 0 {
			targetCol = 1
		}
		if !f.hasOutput {
			f.row = targetRow
			f.col = targetCol
			return
		}
		switch {
		case targetRow > f.row:
			f.emitSyntheticNewlines(targetRow - f.row)
			f.row = targetRow
			if targetCol > 1 {
				f.emitSpaces(targetCol - 1)
			}
		case targetRow < f.row:
			// Redraw jumping up: break current dirty line so frames never glue.
			if f.lineDirty {
				f.emitSyntheticNewlines(1)
			}
			f.row = targetRow
			f.col = 1
			if targetCol > 1 {
				f.emitSpaces(targetCol - 1)
			}
		default: // Same row.
			if targetCol > f.col {
				f.emitSpaces(targetCol - f.col)
			} else if targetCol < f.col && f.lineDirty {
				f.breakSameRowLeftMove(targetCol)
			}
		}

	case 'd': // VPA: move cursor to 1-based row.
		targetRow := p1
		if targetRow <= 0 {
			targetRow = 1
		}
		if !f.hasOutput {
			f.row = targetRow
			return
		}
		if targetRow > f.row {
			f.emitSyntheticNewlines(targetRow - f.row)
			f.row = targetRow
		} else if targetRow < f.row {
			if f.lineDirty {
				f.emitSyntheticNewlines(1)
			}
			f.row = targetRow
			f.col = 1
		}

	case 'C': // CUF: cursor forward N columns (ConPTY space-run optimization).
		n := p1
		if n <= 0 {
			n = 1
		}
		f.emitSpaces(n)

	case 'G': // CHA: cursor horizontal absolute column (1-based).
		targetCol := p1
		if targetCol <= 0 {
			targetCol = 1
		}
		if !f.hasOutput {
			f.col = targetCol
			return
		}
		if targetCol > f.col {
			f.emitSpaces(targetCol - f.col)
		} else if targetCol < f.col && f.lineDirty {
			f.breakSameRowLeftMove(targetCol)
		}

	case 'B', 'E': // CUD / CNL: cursor down N rows.
		n := p1
		if n <= 0 {
			n = 1
		}
		if !f.hasOutput {
			f.row += n
			if final == 'E' {
				f.col = 1
			}
			return
		}
		f.emitSyntheticNewlines(n)

	case 'A', 'F': // CUU / CPL: cursor up N rows (status-line redraw).
		n := p1
		if n <= 0 {
			n = 1
		}
		if f.lineDirty {
			if f.emitSyntheticNewlines(1) > 0 {
				f.row--
			}
		}
		f.row -= n
		if f.row < 1 {
			f.row = 1
		}
		f.col = 1
	}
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
			f.handleCSI(b)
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
//   - console: vtFilterWriter(keepSGR=consoleKeepSGR, stripSGRWhenCutting=consoleKeepSGR) -> NewChildOutputWriter -> vtFilterWriter(keepSGR=consoleKeepSGR) -> consoleDst
//   - tee (when non-nil): vtFilterWriter(keepSGR=false) -> NewPersistedChildOutputWriter -> vtFilterWriter(keepSGR=false) -> teeDst
//
// Pre-redaction filtering strips ConPTY control escapes so they cannot split a
// secret token across redaction boundaries. When an active redactor cuts console
// output (keployLog.CutsChildOutput() == true), stage 1 also strips SGR so SGR
// escapes inside a secret cannot bypass redaction, while reusing
// ChildOutputWriter directly for immediate prompt streaming and 64 KiB boundary
// holding. When nothing cuts console output (the default on interactive TTYs),
// safe SGR colours pass through untouched. Post-redaction filtering ensures a
// redactor cannot leave destructive CSI sequences before bytes reach consoleDst.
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
	console := newVTFilterWriter(consoleRedacted, consoleKeepSGR)
	console.stripSGRWhenCutting = consoleKeepSGR
	w := &conptyOutputWriter{
		console:     console,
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
