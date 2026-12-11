package utils

import (
	"bytes"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"

	keployLog "go.keploy.io/server/v3/utils/log"
	"go.uber.org/zap/zapcore"
)

func runVTFilter(input string, keepSGR bool, chunkSize int) string {
	var buf bytes.Buffer
	w := newVTFilterWriter(&buf, keepSGR)
	data := []byte(input)
	if chunkSize <= 0 {
		_, _ = w.Write(data)
	} else {
		for i := 0; i < len(data); i += chunkSize {
			end := i + chunkSize
			if end > len(data) {
				end = len(data)
			}
			_, _ = w.Write(data[i:end])
		}
	}
	_ = w.Flush()
	return buf.String()
}

func TestVTFilter_KeepSGRAndStripDestructive(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantTTY  string
		wantPipe string
	}{
		{
			name:     "conpty startup prelude stripped",
			in:       "\x1b[?25l\x1b[2J\x1b[m\x1b[H\x1b]0;C:\\Windows\\system32\\cmd.exe\x07\x1b[?25hServer started\r\n",
			wantTTY:  "\x1b[mServer started\r\n",
			wantPipe: "Server started\r\n",
		},
		{
			name:     "safe SGR colours preserved on TTY and stripped on pipe",
			in:       "\x1b[1;32mOK\x1b[0m \x1b[38;5;208mwarn\x1b[0m \x1b[38;2;10;20;30mrgb\x1b[0m\n",
			wantTTY:  "\x1b[1;32mOK\x1b[0m \x1b[38;5;208mwarn\x1b[0m \x1b[38;2;10;20;30mrgb\x1b[0m\n",
			wantPipe: "OK warn rgb\n",
		},
		{
			name:     "open SGR auto-closed before newline and on flush",
			in:       "\x1b[31mred line\ntrailing \x1b[34mblue",
			wantTTY:  "\x1b[31mred line\x1b[0m\ntrailing \x1b[34mblue\x1b[0m",
			wantPipe: "red line\ntrailing blue",
		},
		{
			name:     "unsafe SGR rejected (11, 12, 58, >255, private, truncated colour, >16 params)",
			in:       "\x1b[11mA\x1b[12mB\x1b[58;5;1mC\x1b[256mD\x1b[?31mE\x1b[38;5mF\x1b[38;3;1mG\x1b[1;1;1;1;1;1;1;1;1;1;1;1;1;1;1;1;1mH\n",
			wantTTY:  "ABCDEFGH\n",
			wantPipe: "ABCDEFGH\n",
		},
		{
			name:     "OSC with ST, DCS, DSR, charset designation, save/restore stripped",
			in:       "\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\\x1bPq#0;2;0;0;0\x1b\\\x1b[6n\x1b(B\x1b7\x1b8done\n",
			wantTTY:  "linkdone\n",
			wantPipe: "linkdone\n",
		},
		{
			name:     "ConPTY blank line via CUP preserves blank line instead of gluing",
			in:       "\x1b[?9001h\x1b[?1004h\x1b[?25l\x1b[2J\x1b[m\x1b[Ha\x1b[3;1Hb\r\n",
			wantTTY:  "\x1b[ma\n\nb\r\n",
			wantPipe: "a\n\nb\r\n",
		},
		{
			name:     "ConPTY ECH+CUF long space run expands spaces instead of collapsing",
			in:       "x\x1b[10X\x1b[10Cy\n",
			wantTTY:  "x          y\n",
			wantPipe: "x          y\n",
		},
		{
			name:     "redraw CUU+EL breaks dirty status line so frames never glue",
			in:       "status1\x1b[1A\x1b[2Kstatus2\n",
			wantTTY:  "status1\nstatus2\n",
			wantPipe: "status1\nstatus2\n",
		},
		{
			name:     "redraw CUU+EL after newline does not insert extra blank line",
			in:       "status1\n\x1b[1A\x1b[2Kstatus2\n",
			wantTTY:  "status1\nstatus2\n",
			wantPipe: "status1\nstatus2\n",
		},
		{
			name:     "docker compose / jest / gradle / dotnet multi-line CUP redraw does not glue frames",
			in:       "\x1b[1;1H[+] Running 1/2\x1b[2;1H - db Starting\x1b[1;1H[+] Running 2/2\x1b[2;1H - db Started\n",
			wantTTY:  "[+] Running 1/2\n - db Starting\n[+] Running 2/2\n - db Started\n",
			wantPipe: "[+] Running 1/2\n - db Starting\n[+] Running 2/2\n - db Started\n",
		},
		{
			name:     "300-column wide line passes through intact with zero wrapping",
			in:       strings.Repeat("W", 300) + "\r\n",
			wantTTY:  strings.Repeat("W", 300) + "\r\n",
			wantPipe: strings.Repeat("W", 300) + "\r\n",
		},
		{
			name:     "CUD and CHA expand bounded newlines and horizontal spaces",
			in:       "top\x1b[2B\x1b[5Gindented\n",
			wantTTY:  "top\n\n    indented\n",
			wantPipe: "top\n\n    indented\n",
		},
		{
			name:     "multi-row dirty CUU followed by CUP does not drift row or glue next line",
			in:       "row1\nrow2\x1b[1A\x1b[2Kredrawn1\x1b[2;1Hrow2b\n",
			wantTTY:  "row1\nrow2\nredrawn1\nrow2b\n",
			wantPipe: "row1\nrow2\nredrawn1\nrow2b\n",
		},
		{
			name:     "clear-screen trailing spaces and empty rows trimmed on non-console sinks",
			in:       "\x1b[2J\x1b[H\x1b[32mhello\x1b[0m" + strings.Repeat(" ", 2043) + "\r\nDONE" + strings.Repeat(" ", 2044) + "\r\n" + strings.Repeat("\r\n", 28),
			wantTTY:  "\x1b[32mhello\x1b[0m" + strings.Repeat(" ", 2043) + "\r\nDONE" + strings.Repeat(" ", 2044) + "\r\n" + strings.Repeat("\r\n", 28),
			wantPipe: "hello\r\nDONE\r\n",
		},
		{
			name:     "partial in-place update via same-row CUP reconstructs full line prefix",
			in:       "Downloading... 1/3\x1b[1;16H2/3\x1b[1;16H3/3\n",
			wantTTY:  "Downloading... 1/3\nDownloading... 2/3\nDownloading... 3/3\n",
			wantPipe: "Downloading... 1/3\nDownloading... 2/3\nDownloading... 3/3\n",
		},
		{
			name:     "open SGR auto-closed before CUP-expanded newline",
			in:       "\x1b[32mgreen\x1b[3;1Hnext\n",
			wantTTY:  "\x1b[32mgreen\x1b[0m\n\nnext\n",
			wantPipe: "green\n\nnext\n",
		},
		{
			name:     "UTF-8 multi-byte characters including 0x9b continuation bytes preserved",
			in:       "Keploy \U0001f430 \u203a \u00e9 \u4e2d\u6587 \x1b[32m\u2713\x1b[0m\n",
			wantTTY:  "Keploy \U0001f430 \u203a \u00e9 \u4e2d\u6587 \x1b[32m\u2713\x1b[0m\n",
			wantPipe: "Keploy \U0001f430 \u203a \u00e9 \u4e2d\u6587 \u2713\n",
		},
		{
			name:     "truncated incomplete escape at EOF is dropped cleanly",
			in:       "hello\x1b[31",
			wantTTY:  "hello",
			wantPipe: "hello",
		},
		{
			name:     "malformed CSI and OSC recover on newline without eating next line",
			in:       "a\x1b[12\nb\x1b]0;unterminated\nc\n",
			wantTTY:  "a\nb\nc\n",
			wantPipe: "a\nb\nc\n",
		},
		{
			name:     "oversized CSI parameter buffer dropped without leaking bytes",
			in:       "start" + "\x1b[" + strings.Repeat("1;", 200) + "m" + "end\n",
			wantTTY:  "startend\n",
			wantPipe: "startend\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, chunk := range []int{0, 1, 2, 3, 7} {
				gotTTY := runVTFilter(tc.in, true, chunk)
				if gotTTY != tc.wantTTY {
					t.Errorf("keepSGR=true chunk=%d: got %q, want %q", chunk, gotTTY, tc.wantTTY)
				}
				gotPipe := runVTFilter(tc.in, false, chunk)
				if gotPipe != tc.wantPipe {
					t.Errorf("keepSGR=false chunk=%d: got %q, want %q", chunk, gotPipe, tc.wantPipe)
				}
				if strings.ContainsRune(gotPipe, 0x1b) {
					t.Errorf("keepSGR=false chunk=%d leaked ESC: %q", chunk, gotPipe)
				}
			}
		})
	}
}

type consoleAndPersistedRedactor struct{}

const testSecretToken = "TOP_SECRET_TOKEN"

func (consoleAndPersistedRedactor) RedactEntry(*zapcore.Entry)       {}
func (consoleAndPersistedRedactor) RedactField(*zapcore.Field)       {}
func (consoleAndPersistedRedactor) RedactEncoded(text string) string { return text }
func (consoleAndPersistedRedactor) CutsChildOutput() bool            { return true }
func (consoleAndPersistedRedactor) RedactChildOutput(s string) string {
	return strings.ReplaceAll(s, testSecretToken, "[REDACTED]")
}
func (consoleAndPersistedRedactor) HoldChildOutput(text string) int {
	maxPrefix := len(testSecretToken) - 1
	if maxPrefix > len(text) {
		maxPrefix = len(text)
	}
	for n := maxPrefix; n > 0; n-- {
		if strings.HasPrefix(testSecretToken, text[len(text)-n:]) {
			return n
		}
	}
	return 0
}

// formatPreservingEscapeMutatingRedactor models a format-preserving redactor
// that preserves ESC, '[', ';' and digits while rewriting ASCII letters, which
// could turn a safe SGR ("\x1b[32m") into a destructive CSI ("\x1b[32J") if
// there were no post-redaction VT filter.
type formatPreservingEscapeMutatingRedactor struct{}

func (formatPreservingEscapeMutatingRedactor) RedactEntry(*zapcore.Entry)       {}
func (formatPreservingEscapeMutatingRedactor) RedactField(*zapcore.Field)       {}
func (formatPreservingEscapeMutatingRedactor) RedactEncoded(text string) string { return text }
func (formatPreservingEscapeMutatingRedactor) CutsChildOutput() bool            { return true }
func (formatPreservingEscapeMutatingRedactor) RedactChildOutput(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "32m", "32J"), "SECRET", "XXXXXX")
}
func (formatPreservingEscapeMutatingRedactor) HoldChildOutput(string) int { return 0 }

func TestConPTYOutputWriter_RedactsBeforeAnySinkAndStripsTeeVT(t *testing.T) {
	t.Run("active console redactor cuts secret even when split by ConPTY escape", func(t *testing.T) {
		keployLog.SetRedactor(consoleAndPersistedRedactor{})
		t.Cleanup(func() { keployLog.SetRedactor(nil) })

		var consoleBuf, teeBuf bytes.Buffer
		w := newConPTYOutputWriter(&consoleBuf, &teeBuf, true)
		raw := "\x1b[?25l\x1b[32mBearer TOP_SECRET\x1b[?25h_TOKEN\x1b[0m\r\n"
		for i := 0; i < len(raw); i++ {
			_, _ = w.Write([]byte{raw[i]})
		}
		_ = w.Flush()

		gotConsole := consoleBuf.String()
		gotTee := teeBuf.String()
		if strings.Contains(gotConsole, "TOP_SECRET_TOKEN") {
			t.Fatalf("console sink leaked secret: %q", gotConsole)
		}
		if strings.Contains(gotTee, "TOP_SECRET_TOKEN") {
			t.Fatalf("tee sink leaked secret: %q", gotTee)
		}
		if !strings.Contains(gotConsole, "\x1b[32mBearer [REDACTED]\x1b[0m") {
			t.Fatalf("console sink lost SGR or redaction: %q", gotConsole)
		}
		if strings.ContainsRune(gotTee, 0x1b) {
			t.Fatalf("tee sink leaked ANSI escape: %q", gotTee)
		}
		if gotTee != "Bearer [REDACTED]\r\n" {
			t.Fatalf("tee sink = %q, want %q", gotTee, "Bearer [REDACTED]\r\n")
		}
	})

	t.Run("TTY-aware persisted redactor preserves console SGR and redacts plain tee", func(t *testing.T) {
		keployLog.SetRedactor(ttyAwarePersistedRedactor{})
		t.Cleanup(func() { keployLog.SetRedactor(nil) })

		var consoleBuf, teeBuf bytes.Buffer
		w := newConPTYOutputWriter(&consoleBuf, &teeBuf, true)
		raw := "\x1b[36mtoken PERSISTED_SECRET\x1b[0m\n-----BEGIN PRIVATE KEY-----\nMIIE_BODY_SECRET\n-----END PRIVATE KEY-----\ndone\n"
		_, _ = w.Write([]byte(raw))
		_ = w.Flush()

		gotConsole := consoleBuf.String()
		gotTee := teeBuf.String()
		if !strings.Contains(gotConsole, "\x1b[36m") {
			t.Fatalf("console sink dropped SGR colour: %q", gotConsole)
		}
		if strings.ContainsRune(gotTee, 0x1b) {
			t.Fatalf("persisted tee leaked ANSI escape: %q", gotTee)
		}
		if strings.Contains(gotTee, "PERSISTED_SECRET") || strings.Contains(gotTee, "MIIE_BODY_SECRET") {
			t.Fatalf("persisted tee leaked secret while CutsChildOutput=false: %q", gotTee)
		}
		if !strings.Contains(gotTee, "token [CUT]\n") || !strings.Contains(gotTee, "done\n") {
			t.Fatalf("persisted tee missing expected redacted lines: %q", gotTee)
		}
	})

	t.Run("post-redaction VT filter strips destructive CSI created by letter-mutating redactor", func(t *testing.T) {
		keployLog.SetRedactor(formatPreservingEscapeMutatingRedactor{})
		t.Cleanup(func() { keployLog.SetRedactor(nil) })

		var consoleBuf, teeBuf bytes.Buffer
		w := newConPTYOutputWriter(&consoleBuf, &teeBuf, true)
		_, _ = w.Write([]byte("\x1b[32mSECRET\x1b[0m\n"))
		_ = w.Flush()

		gotConsole := consoleBuf.String()
		gotTee := teeBuf.String()
		if strings.Contains(gotConsole, "SECRET") || strings.Contains(gotConsole, "\x1b[32J") {
			t.Fatalf("console sink leaked secret or destructive CSI: %q", gotConsole)
		}
		if !strings.Contains(gotConsole, "XXXXXX") {
			t.Fatalf("console sink lost redacted payload: %q", gotConsole)
		}
		if strings.ContainsRune(gotTee, 0x1b) || strings.Contains(gotTee, "SECRET") {
			t.Fatalf("tee sink leaked ESC or secret: %q", gotTee)
		}
	})

	t.Run("nil consoleDst does not panic", func(t *testing.T) {
		var teeBuf bytes.Buffer
		w := newConPTYOutputWriter(nil, &teeBuf, true)
		_, _ = w.Write([]byte("\x1b[32mok\x1b[0m\n"))
		_ = w.Flush()
		if teeBuf.String() != "ok\n" {
			t.Fatalf("tee = %q, want %q", teeBuf.String(), "ok\n")
		}
	})
}

func assertVTFilterInvariants(t *testing.T, data []byte) {
	t.Helper()
	input := string(data)

	wholePipe := runVTFilter(input, false, 0)
	if strings.ContainsRune(wholePipe, 0x1b) {
		t.Fatalf("keepSGR=false leaked ESC in %q (input=%q)", wholePipe, input)
	}
	for _, chunk := range []int{1, 3} {
		if got := runVTFilter(input, false, chunk); got != wholePipe {
			t.Fatalf("keepSGR=false chunk=%d mismatch:\ngot:  %q\nwant: %q\nin:   %q", chunk, got, wholePipe, input)
		}
	}

	wholeTTY := runVTFilter(input, true, 0)
	for _, chunk := range []int{1, 3} {
		if got := runVTFilter(input, true, chunk); got != wholeTTY {
			t.Fatalf("keepSGR=true chunk=%d mismatch:\ngot:  %q\nwant: %q\nin:   %q", chunk, got, wholeTTY, input)
		}
	}

	// Verify every ESC in keepSGR=true output is a valid safe SGR sequence and
	// no SGR attribute bleeds past '\n' or EOF.
	sgrActive := false
	for i := 0; i < len(wholeTTY); i++ {
		if wholeTTY[i] == '\n' {
			if sgrActive {
				t.Fatalf("keepSGR=true left SGR active across newline in %q (input=%q)", wholeTTY, input)
			}
			continue
		}
		if wholeTTY[i] != 0x1b {
			continue
		}
		if i+2 >= len(wholeTTY) || wholeTTY[i+1] != '[' {
			t.Fatalf("keepSGR=true leaked non-CSI ESC at %d in %q (input=%q)", i, wholeTTY, input)
		}
		end := i + 2
		for end < len(wholeTTY) && wholeTTY[end] != 'm' {
			end++
		}
		if end >= len(wholeTTY) {
			t.Fatalf("keepSGR=true leaked unterminated CSI at %d in %q (input=%q)", i, wholeTTY, input)
		}
		leaves, alike := readSafeSGR([]byte(wholeTTY[i+2:end]), sgrActive)
		if !alike {
			t.Fatalf("keepSGR=true leaked unsafe SGR %q in %q (input=%q)", wholeTTY[i:end+1], wholeTTY, input)
		}
		sgrActive = leaves
		i = end
	}
	if sgrActive {
		t.Fatalf("keepSGR=true left SGR active at EOF in %q (input=%q)", wholeTTY, input)
	}
}

func TestVTFilter_CursorExpansionBounded(t *testing.T) {
	// Single huge CUF must never exceed maxVTExpandedSpaces (kills unbounded CUF mutant).
	hugeCUF := "x\x1b[999999Cy\n"
	gotCUF := runVTFilter(hugeCUF, false, 1)
	if len(gotCUF) > maxVTExpandedSpaces+3 {
		t.Fatalf("huge CUF expanded to %d bytes, want <= %d", len(gotCUF), maxVTExpandedSpaces+3)
	}
	if !strings.HasPrefix(gotCUF, "x ") || !strings.HasSuffix(gotCUF, " y\n") {
		t.Fatalf("huge CUF lost flanking text: %q", gotCUF[:min(len(gotCUF), 32)])
	}

	// Single huge CUD must never exceed maxVTExpandedNewlines (kills unbounded CUD mutant).
	hugeCUD := "top\x1b[999999Bbot\n"
	gotCUD := runVTFilter(hugeCUD, true, 1)
	if nl := strings.Count(gotCUD, "\n"); nl > maxVTExpandedNewlines+1 {
		t.Fatalf("huge CUD produced %d newlines, want <= %d", nl, maxVTExpandedNewlines+1)
	}

	// Repeated CUF flood (6 KB) must be bounded by the stream expansion budget
	// (~3x input, never 42x / 256 KB) and remain chunk-boundary invariant.
	cufFlood := strings.Repeat("\x1b[999C", 1000) + "end\n"
	gotFlood0 := runVTFilter(cufFlood, true, 0)
	gotFlood1 := runVTFilter(cufFlood, true, 1)
	if gotFlood0 != gotFlood1 {
		t.Fatalf("CUF flood chunk invariance failed: len0=%d len1=%d", len(gotFlood0), len(gotFlood1))
	}
	if len(gotFlood0) > 4*len(cufFlood) {
		t.Fatalf("CUF flood expanded %d -> %d bytes (%.1fx), want <= 4x", len(cufFlood), len(gotFlood0), float64(len(gotFlood0))/float64(len(cufFlood)))
	}

	// Repeated CUP flood must also stay bounded <= 4x input.
	cupFlood := "a" + strings.Repeat("\x1b[1;1H\x1b[30;1H", 1000) + "z\n"
	gotCup := runVTFilter(cupFlood, true, 2)
	if len(gotCup) > 4*len(cupFlood) {
		t.Fatalf("CUP flood expanded %d -> %d bytes (%.1fx), want <= 4x", len(cupFlood), len(gotCup), float64(len(gotCup))/float64(len(cupFlood)))
	}

	// Repeated partial-update prefix-reconstruction flood must also stay bounded
	// <= 4x input and remain chunk-boundary invariant.
	partialFlood := strings.Repeat("A", 256) + strings.Repeat("\x1b[256Ga", 1000) + "\n"
	gotPartial0 := runVTFilter(partialFlood, true, 0)
	gotPartial1 := runVTFilter(partialFlood, true, 1)
	if gotPartial0 != gotPartial1 {
		t.Fatalf("partial-update flood chunk invariance failed: len0=%d len1=%d", len(gotPartial0), len(gotPartial1))
	}
	if len(gotPartial0) > 4*len(partialFlood) {
		t.Fatalf("partial-update flood expanded %d -> %d bytes (%.1fx), want <= 4x", len(partialFlood), len(gotPartial0), float64(len(gotPartial0))/float64(len(partialFlood)))
	}
}

func TestVTFilter_RandomChunkInvarianceAndSafety(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	tokens := []string{
		"hello ", "world", "\r\n", "\n", "\x1b", "\x1b[", "\x1b[0m", "\x1b[1;32m",
		"\x1b[38;5;208m", "\x1b[38;2;1;2;3m", "\x1b[11m", "\x1b[58;5;1m", "\x1b[999m",
		"\x1b[?25l", "\x1b[?25h", "\x1b[2J", "\x1b[H", "\x1b[6n", "\x1b]0;title\x07",
		"\x1b]8;;url\x1b\\", "\x1bPdcs\x1b\\", "\x1b(B", "\x1b7", "\x18", "\x1a",
		"\U0001f430", "\u203a", "\u00e9", "\x1b[31", "\x1b]0;unterm",
	}
	for iter := 0; iter < 500; iter++ {
		var b strings.Builder
		n := 1 + rng.Intn(24)
		for j := 0; j < n; j++ {
			b.WriteString(tokens[rng.Intn(len(tokens))])
		}
		assertVTFilterInvariants(t, []byte(b.String()))
	}
}

func FuzzVTFilter(f *testing.F) {
	seeds := [][]byte{
		[]byte("\x1b[?25l\x1b[2J\x1b[m\x1b[H\x1b]0;cmd.exe\x07\x1b[?25hready\r\n"),
		[]byte("\x1b[1;31merror\x1b[0m\n\x1b[38;5;208mwarn"),
		[]byte("\x1b[11m\x1b[12m\x1b[58;5;1m\x1b[256m\x1b[?31m\x1b[38;5m"),
		[]byte("\x1b]8;;https://example.com\x1b\\text\x1bPq#0\x1b\\\x1b[6n"),
		[]byte("\x1b^privacy-message\x1b\\\x1bXsos-string\x1b\\\x1b_apc-cmd\x1b\\\x1b7\x1b8\x1bc\x1b=\x1b>ok\n"),
		[]byte("a\x1b[3;1Hb\r\nx\x1b[10X\x1b[10Cy\nstatus1\x1b[1A\x1b[2Kstatus2\n"),
		[]byte("UTF8 \U0001f430 \u203a \u00e9 \x1b[32m\u2713"),
		[]byte("truncated\x1b[31"),
		[]byte("a\x1b[12\nb\x1b]0;no-bel\nc"),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		assertVTFilterInvariants(t, data)
	})
}

func FuzzVTFilterWithRedactor(f *testing.F) {
	f.Add([]byte("\x1b[32m"), []byte("\x1b[0m\n"))
	f.Add([]byte("\x1b[?25lprefix "), []byte(" \x1b[?25hsuffix\r\n"))
	f.Add([]byte("\x1b]0;title\x07"), []byte("\x1b^pm\x1b\\\x1bXsos\x1b\\\x1b7"))
	f.Add([]byte("line1\x1b[3;1H"), []byte("\x1b[1A\x1b[2K\n"))

	f.Fuzz(func(t *testing.T, before, after []byte) {
		keployLog.SetRedactor(consoleAndPersistedRedactor{})
		defer keployLog.SetRedactor(nil)

		// Plant the secret cleanly between arbitrary fuzz bytes (separated by
		// newlines from any unterminated CSI/OSC prefix in `before` so the
		// planted token itself is visible ground text, never swallowed inside
		// a random unclosed OSC/DCS started in `before`).
		payload := make([]byte, 0, len(before)+len(testSecretToken)+len(after)+2)
		payload = append(payload, before...)
		payload = append(payload, '\n')
		payload = append(payload, testSecretToken...)
		payload = append(payload, '\n')
		payload = append(payload, after...)

		var consoleBuf, teeBuf bytes.Buffer
		w := newConPTYOutputWriter(&consoleBuf, &teeBuf, true)
		// Stream in small chunks to stress boundary holding.
		for i := 0; i < len(payload); i += 5 {
			end := i + 5
			if end > len(payload) {
				end = len(payload)
			}
			_, _ = w.Write(payload[i:end])
		}
		_ = w.Flush()

		if strings.Contains(consoleBuf.String(), testSecretToken) {
			t.Fatalf("console sink leaked planted secret: %q", consoleBuf.String())
		}
		if strings.Contains(teeBuf.String(), testSecretToken) {
			t.Fatalf("tee sink leaked planted secret: %q", teeBuf.String())
		}
		if strings.ContainsRune(teeBuf.String(), 0x1b) {
			t.Fatalf("tee sink leaked ESC: %q", teeBuf.String())
		}
	})
}

func TestVTFilter_PartialUpdateNeverLeaksSecretFragmentAtPrefixCap(t *testing.T) {
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	// Secret straddles maxVTLinePrefixBytes (256): 245 'x' + 11 bytes of
	// "TOP_SECRET_" reach byte 256, while "TOKEN" sits past the cap.
	prefix := strings.Repeat("x", 245) + testSecretToken + " 1%"
	secretHead := testSecretToken[:11] // "TOP_SECRET_"

	for _, tc := range []struct {
		name string
		move string
	}{
		{name: "CHA", move: "\x1b[263G"},
		{name: "CUP", move: "\x1b[1;263H"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := prefix + tc.move + "2%\r\n"
			for _, chunk := range []int{0, 1, 7} {
				var consoleBuf, teeBuf bytes.Buffer
				w := newConPTYOutputWriter(&consoleBuf, &teeBuf, true)
				data := []byte(raw)
				if chunk == 0 {
					_, _ = w.Write(data)
				} else {
					for i := 0; i < len(data); i += chunk {
						end := i + chunk
						if end > len(data) {
							end = len(data)
						}
						_, _ = w.Write(data[i:end])
					}
				}
				_ = w.Flush()

				gotConsole := consoleBuf.String()
				gotTee := teeBuf.String()
				for _, sink := range []struct {
					name string
					got  string
				}{
					{"console", gotConsole},
					{"tee", gotTee},
				} {
					if strings.Contains(sink.got, testSecretToken) || strings.Contains(sink.got, secretHead) {
						t.Fatalf("chunk=%d %s sink leaked secret fragment %q: %q", chunk, sink.name, secretHead, sink.got)
					}
					if !strings.Contains(sink.got, "[REDACTED]") {
						t.Fatalf("chunk=%d %s sink missing redaction marker: %q", chunk, sink.name, sink.got)
					}
					if !strings.Contains(sink.got, "2%") {
						t.Fatalf("chunk=%d %s sink lost repaint payload: %q", chunk, sink.name, sink.got)
					}
				}
			}
		})
	}
}

func TestVTFilter_PartialUpdateKeepsValidUTF8AtPrefixCap(t *testing.T) {
	// Multi-byte UTF-8 rune ("é" = 0xc3 0xa9) straddles byte 256.
	prefix := strings.Repeat("x", 255) + "\u00e9 1%"
	for _, move := range []string{"\x1b[260G", "\x1b[1;260H"} {
		raw := prefix + move + "Z\r\n"
		for _, keepSGR := range []bool{false, true} {
			for _, chunk := range []int{0, 1, 7} {
				got := runVTFilter(raw, keepSGR, chunk)
				if !utf8.ValidString(got) {
					t.Fatalf("keepSGR=%v chunk=%d move=%q produced invalid UTF-8: %q", keepSGR, chunk, move, got)
				}
				if !strings.Contains(got, "Z") {
					t.Fatalf("keepSGR=%v chunk=%d move=%q lost suffix Z: %q", keepSGR, chunk, move, got)
				}
			}
		}
	}
}

func TestVTFilter_PreservesBlankLinesAndRealGapsAfterClear(t *testing.T) {
	// Normal streams (no clear-screen): never drop blank lines regardless of count.
	manyLF := "a" + strings.Repeat("\n", 100) + "b\n"
	if got := runVTFilter(manyLF, false, 7); got != manyLF {
		t.Fatalf("many LF blank lines truncated: got %d newlines, want 101", strings.Count(got, "\n"))
	}
	manyCRLF := "a" + strings.Repeat("\r\n", 40) + "b\r\n"
	if got := runVTFilter(manyCRLF, false, 5); got != manyCRLF {
		t.Fatalf("many CRLF blank lines truncated: got %d CRLF, want 41", strings.Count(got, "\r\n"))
	}

	// After clear-screen, real blank-line gaps between content stay intact.
	gapAfterClear := "\x1b[2J\x1b[Hhead\r\n\r\n\r\n\r\nbody\r\n"
	wantGap := "head\r\n\r\n\r\n\r\nbody\r\n"
	for _, chunk := range []int{0, 1, 3} {
		if got := runVTFilter(gapAfterClear, false, chunk); got != wantGap {
			t.Fatalf("chunk=%d gap after clear: got %q, want %q", chunk, got, wantGap)
		}
	}

	// Clear-screen trailing blank-row fill at EOF is still dropped cleanly.
	clearFill := "\x1b[2J\x1b[Hhead\r\n" + strings.Repeat("\r\n", 28)
	if got := runVTFilter(clearFill, false, 7); got != "head\r\n" {
		t.Fatalf("clear-screen trailing fill not dropped: got %q, want %q", got, "head\r\n")
	}
}

type maxWriteRecorder struct {
	buf      bytes.Buffer
	maxWrite int
}

func (r *maxWriteRecorder) Write(p []byte) (int, error) {
	if len(p) > r.maxWrite {
		r.maxWrite = len(p)
	}
	return r.buf.Write(p)
}

func TestVTFilter_LiteralSpacesWriteSizeBounded(t *testing.T) {
	const chunkSize = 4096
	raw := "a" + strings.Repeat(" ", 128*1024) + "b"
	rec := &maxWriteRecorder{}
	w := newVTFilterWriter(rec, false)
	data := []byte(raw)
	for i := 0; i < len(data); i += chunkSize {
		end := i + chunkSize
		if end > len(data) {
			end = len(data)
		}
		if _, err := w.Write(data[i:end]); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if rec.buf.String() != raw {
		t.Fatalf("literal spaces altered: got len=%d, want len=%d", rec.buf.Len(), len(raw))
	}
	maxAllowed := chunkSize + maxVTPendingSpaces + 16
	if rec.maxWrite > maxAllowed {
		t.Fatalf("single dst.Write grew to %d bytes, want <= %d", rec.maxWrite, maxAllowed)
	}
}

func TestVTFilter_PartialUpdateSkipsRebuildAfterTabBackspaceOrCUB(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		forbidSub string
	}{
		{name: "tab", in: "a\tb\x1b[9GX\n", forbidSub: "\na\tb"},
		{name: "backspace", in: "abcd\b\x1b[3GX\n", forbidSub: "\nabcd"},
		{name: "CUB", in: "abcd\x1b[2D\x1b[3GX\n", forbidSub: "\nabcd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, keepSGR := range []bool{false, true} {
				got := runVTFilter(tc.in, keepSGR, 1)
				if strings.Contains(got, tc.forbidSub) {
					t.Fatalf("keepSGR=%v rebuilt ambiguous prefix %q in %q", keepSGR, tc.forbidSub, got)
				}
				if !strings.Contains(got, "X") {
					t.Fatalf("keepSGR=%v lost X in %q", keepSGR, got)
				}
			}
		})
	}
}
