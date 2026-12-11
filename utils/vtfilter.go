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
	maxVTLinePrefixBytes  = 256
	maxVTPendingBlanks    = 64
	maxVTPendingSpaces    = maxVTExpandedSpaces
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
// preserved and an open SGR attribute is automatically closed with "\x1b[0m"
// before '\n' and on Flush so child colours cannot bleed into Keploy's own
// terminal lines. Destructive control sequences (screen clear, hide/show
// cursor, OSC title/hyperlinks, DCS/SOS/PM/APC, DSR, SGR 11/12/58, oversized
// parameter lists) are stripped, while ConPTY cursor layout moves (CUP/HVP,
// CUF, CHA, CUD/CNL, CUU/CPL, VPA) are translated into bounded newlines and
// spaces using a virtual cursor and bounded current-line prefix so blank lines,
// wide space runs, partial in-place updates, and live status redraws (docker
// compose, jest, .NET, Gradle) never glue lines or leave prefix-less fragments.
// Partial-update prefix reconstruction runs only for untruncated, control-free
// lines within maxVTLinePrefixBytes so long lines never synthesize truncated
// tokens or split UTF-8 runes; on a short line where an app intentionally
// overwrites only the tail of a previously printed value, the reconstructed
// prefix matches what remains visible on screen.
//
// When keepSGR is false (pipe, CI log, redirected stdout, --disable-ansi, or
// persisted tee sink), every VT escape sequence including SGR is stripped,
// trailing space padding before line endings is trimmed, and clear-screen
// empty-row padding is dropped so downstream readers and persisted logs see
// clean plain text.
type vtFilterWriter struct {
	mu                sync.Mutex
	dst               io.Writer
	keepSGR           bool
	state             vtState
	sgrActive         bool
	row               int
	col               int
	hasOutput         bool
	lineDirty         bool
	afterClear        bool
	pendingSpaces     int
	pendingBlanks     []byte
	pendingBlankLines int
	linePrefix        []byte
	linePrefixInvalid bool
	expandBudget      int
	csiBuf            []byte
	csiOverflow       bool
	strDiscard        int
	out               []byte
}

func newVTFilterWriter(dst io.Writer, keepSGR bool) *vtFilterWriter {
	return &vtFilterWriter{
		dst:          dst,
		keepSGR:      keepSGR,
		row:          1,
		col:          1,
		expandBudget: maxVTExpandBudget,
		csiBuf:       make([]byte, 0, 32),
		linePrefix:   make([]byte, 0, 64),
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

func (f *vtFilterWriter) flushPendingForContent() {
	f.flushPendingBlanksForContent()
	if f.pendingSpaces > 0 {
		for i := 0; i < f.pendingSpaces; i++ {
			f.out = append(f.out, ' ')
			f.recordPrefixByte(' ')
		}
		f.pendingSpaces = 0
	}
}

func (f *vtFilterWriter) resetLinePrefix() {
	f.linePrefix = f.linePrefix[:0]
	f.linePrefixInvalid = false
}

func (f *vtFilterWriter) invalidateLinePrefix() {
	f.linePrefix = f.linePrefix[:0]
	f.linePrefixInvalid = true
}

func (f *vtFilterWriter) recordPrefixByte(b byte) {
	if f.linePrefixInvalid {
		return
	}
	if b < 0x20 || b == 0x7f || len(f.linePrefix) >= maxVTLinePrefixBytes {
		f.invalidateLinePrefix()
		return
	}
	f.linePrefix = append(f.linePrefix, b)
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
		f.recordPrefixByte(' ')
	}
	f.lineDirty = true
	f.pendingSpaces = maxVTPendingSpaces
}

// prefixForCol returns the UTF-8 prefix of f.linePrefix covering the first
// targetCol-1 columns, plus how many columns that prefix covered.
func (f *vtFilterWriter) prefixForCol(targetCol int) (prefix []byte, cols int) {
	wantCols := targetCol - 1
	if wantCols <= 0 || len(f.linePrefix) == 0 {
		return nil, 0
	}
	i := 0
	for i < len(f.linePrefix) && cols < wantCols {
		// Advance one full UTF-8 rune.
		i++
		for i < len(f.linePrefix) && f.linePrefix[i]&0xc0 == 0x80 {
			i++
		}
		cols++
	}
	return f.linePrefix[:i], cols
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
		f.resetLinePrefix()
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
	f.resetLinePrefix()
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
	for i := 0; i < n; i++ {
		f.out = append(f.out, ' ')
		f.recordPrefixByte(' ')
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
		f.resetLinePrefix()
	case ' ':
		if !f.keepSGR {
			f.bufferNonConsoleSpaces(1)
			f.col++
			f.hasOutput = true
			return
		}
		f.out = append(f.out, ' ')
		f.recordPrefixByte(' ')
		f.col++
		f.hasOutput = true
		f.lineDirty = true
	case '\t':
		f.flushPendingForContent()
		f.out = append(f.out, '\t')
		f.invalidateLinePrefix()
		f.col += 8 - ((f.col - 1) % 8)
		f.hasOutput = true
		f.lineDirty = true
	case '\b':
		f.flushPendingForContent()
		f.out = append(f.out, '\b')
		f.invalidateLinePrefix()
		if f.col > 1 {
			f.col--
		}
	default:
		f.flushPendingForContent()
		f.out = append(f.out, b)
		f.recordPrefixByte(b)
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

func (f *vtFilterWriter) handleSameRowPartialUpdate(targetCol int) {
	// Capture preserved prefix before emitNewline clears f.linePrefix.
	// Never rebuild from a truncated or ambiguous prefix (e.g. a line longer
	// than maxVTLinePrefixBytes, or one containing tabs/backspaces/CUB), so a
	// secret or multi-byte UTF-8 rune straddling the cap can never be cut.
	var (
		rawPrefix  []byte
		prefixCols int
	)
	if !f.linePrefixInvalid {
		rawPrefix, prefixCols = f.prefixForCol(targetCol)
		if len(f.linePrefix) >= maxVTLinePrefixBytes && prefixCols < targetCol-1 {
			rawPrefix = nil
		}
	}
	var savedPrefix []byte
	if len(rawPrefix) > 0 {
		savedPrefix = append([]byte(nil), rawPrefix...)
	}

	if f.emitSyntheticNewlines(1) == 0 {
		// Expansion budget exhausted: avoid gluing prefix or underflowing row.
		return
	}
	f.row-- // Stay on the same logical row.
	f.col = 1

	if len(savedPrefix) > 0 && len(savedPrefix) <= f.expandBudget {
		// Re-emit the preserved prefix (charged against expandBudget so
		// repeated partial-update floods stay strictly bounded) so in-place
		// updates like "Downloading... 1/3" -> CUP(1;16) "2/3" reconstruct the
		// full line instead of printing prefix-less fragments.
		f.expandBudget -= len(savedPrefix)
		f.flushPendingForContent()
		body := savedPrefix
		trailSpaces := 0
		if !f.keepSGR {
			for len(body) > 0 && body[len(body)-1] == ' ' {
				body = body[:len(body)-1]
				trailSpaces++
			}
		}
		f.out = append(f.out, body...)
		f.linePrefix = append(f.linePrefix[:0], body...)
		f.linePrefixInvalid = false
		if trailSpaces > 0 {
			f.bufferNonConsoleSpaces(trailSpaces)
		}
		f.col = 1 + prefixCols
		f.lineDirty = true
	}
	if rem := targetCol - f.col; rem > 0 {
		f.emitSpaces(rem)
	}
}

func (f *vtFilterWriter) handleCSI(final byte) {
	if f.csiOverflow {
		return
	}
	if final == 'm' {
		if f.keepSGR {
			if leaves, alike := readSafeSGR(f.csiBuf, f.sgrActive); alike {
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
			f.resetLinePrefix()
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
				f.handleSameRowPartialUpdate(targetCol)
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

	case 'D': // CUB: cursor back invalidates the linear line-prefix model.
		f.invalidateLinePrefix()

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
			f.handleSameRowPartialUpdate(targetCol)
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
