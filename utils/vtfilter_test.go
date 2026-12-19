package utils

import (
	"bytes"
	"fmt"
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
			name:     "same-row left CUP breaks line with bounded spacing without reprinting prior text",
			in:       "Downloading... 1/3\x1b[1;16H2/3\x1b[1;16H3/3\n",
			wantTTY:  "Downloading... 1/3\n               2/3\n               3/3\n",
			wantPipe: "Downloading... 1/3\n               2/3\n               3/3\n",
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
	return strings.ReplaceAll(strings.ReplaceAll(s, "32m", "32J"), "SECRET", "\x1b[32JXXXXXX")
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
		if gotConsole != "Bearer [REDACTED]\r\n" {
			t.Fatalf("console sink = %q, want %q", gotConsole, "Bearer [REDACTED]\r\n")
		}
		if strings.ContainsRune(gotConsole, 0x1b) {
			t.Fatalf("console sink leaked ESC while redactor cuts output: %q", gotConsole)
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
		if gotConsole != raw {
			t.Fatalf("console sink altered under TTY-aware persisted redactor:\ngot:  %q\nwant: %q", gotConsole, raw)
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

	// Repeated same-row CHA flood must also stay bounded <= 4x input and
	// remain chunk-boundary invariant.
	partialFlood := strings.Repeat("A", 256) + strings.Repeat("\x1b[256Ga", 1000) + "\n"
	gotPartial0 := runVTFilter(partialFlood, true, 0)
	gotPartial1 := runVTFilter(partialFlood, true, 1)
	if gotPartial0 != gotPartial1 {
		t.Fatalf("same-row CHA flood chunk invariance failed: len0=%d len1=%d", len(gotPartial0), len(gotPartial1))
	}
	if len(gotPartial0) > 4*len(partialFlood) {
		t.Fatalf("same-row CHA flood expanded %d -> %d bytes (%.1fx), want <= 4x", len(partialFlood), len(gotPartial0), float64(len(gotPartial0))/float64(len(partialFlood)))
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

func TestVTFilter_SameRowMovePast256NeverLeaksSecretFragment(t *testing.T) {
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	// Secret straddles byte 256 so a same-row cursor move past it never leaks a
	// fragment on either sink.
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

func TestVTFilter_SameRowMovePast256KeepsValidUTF8(t *testing.T) {
	// Multi-byte UTF-8 rune ("é" = 0xc3 0xa9) straddles byte 256; cursor moves
	// strictly left of f.col (260) so the same-row break path executes.
	prefix := strings.Repeat("x", 255) + "\u00e9 1%"
	for _, move := range []string{"\x1b[258G", "\x1b[1;258H", "\x1b[259G", "\x1b[1;259H"} {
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

	// Once output scrolls past clearScreenMaxRow (32) after an early clear,
	// later large blank gaps (>= 16 blank lines) are preserved verbatim.
	var scrolled strings.Builder
	scrolled.WriteString("\x1b[2J\x1b[H")
	var wantScrolled strings.Builder
	for i := 1; i <= 35; i++ {
		line := fmt.Sprintf("line-%02d\n", i)
		scrolled.WriteString(line)
		wantScrolled.WriteString(line)
	}
	gap := strings.Repeat("\n", 20) + "after-scroll\n"
	scrolled.WriteString(gap)
	wantScrolled.WriteString(gap)
	if got := runVTFilter(scrolled.String(), false, 7); got != wantScrolled.String() {
		t.Fatalf("blank gap after scrolling past initial clear was dropped: got %d newlines, want %d",
			strings.Count(got, "\n"), strings.Count(wantScrolled.String(), "\n"))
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
	// Prefix with clear-screen so spaces enter bufferNonConsoleSpaces and
	// verify the 2048-byte pending-space cap bounds single dst.Write calls.
	raw := "\x1b[2J\x1b[Ha" + strings.Repeat(" ", 128*1024) + "b"
	want := "a" + strings.Repeat(" ", 128*1024) + "b"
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
	if rec.buf.String() != want {
		t.Fatalf("literal spaces altered: got len=%d, want len=%d", rec.buf.Len(), len(want))
	}
	maxAllowed := chunkSize + maxVTPendingSpaces + 16
	if rec.maxWrite > maxAllowed {
		t.Fatalf("single dst.Write grew to %d bytes, want <= %d", rec.maxWrite, maxAllowed)
	}
}

func TestVTFilter_SameRowMoveAfterTabBackspaceOrCUBNeverReprints(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		forbidSub string
		wantSub   string
	}{
		{name: "tab", in: "a\tb\x1b[9GX\n", forbidSub: "\na\tb", wantSub: "X"},
		{name: "backspace", in: "abcd\bX\x1b[5GY\n", forbidSub: "\nabcd", wantSub: "Y"},
		{name: "CUB", in: "abcd\x1b[2DX\x1b[5GY\n", forbidSub: "\nabcd", wantSub: "Y"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, keepSGR := range []bool{false, true} {
				got := runVTFilter(tc.in, keepSGR, 1)
				if strings.Contains(got, tc.forbidSub) {
					t.Fatalf("keepSGR=%v reprinted stale prefix %q in %q", keepSGR, tc.forbidSub, got)
				}
				if !strings.Contains(got, tc.wantSub) {
					t.Fatalf("keepSGR=%v lost %q in %q", keepSGR, tc.wantSub, got)
				}
			}
		})
	}
}

// destructiveInjectingRedactor models a buggy redactor that emits a destructive
// CSI sequence in its replacement text so tests can verify the post-redaction
// VT filter still strips it before consoleDst.
type destructiveInjectingRedactor struct{}

func (destructiveInjectingRedactor) RedactEntry(*zapcore.Entry)       {}
func (destructiveInjectingRedactor) RedactField(*zapcore.Field)       {}
func (destructiveInjectingRedactor) RedactEncoded(text string) string { return text }
func (destructiveInjectingRedactor) CutsChildOutput() bool            { return true }
func (destructiveInjectingRedactor) RedactChildOutput(s string) string {
	return strings.ReplaceAll(s, "SECRET", "\x1b[32JXXXXXX")
}
func (destructiveInjectingRedactor) HoldChildOutput(text string) int {
	const tok = "SECRET"
	maxPrefix := len(tok) - 1
	if maxPrefix > len(text) {
		maxPrefix = len(text)
	}
	for n := maxPrefix; n > 0; n-- {
		if strings.HasPrefix(tok, text[len(text)-n:]) {
			return n
		}
	}
	return 0
}

func TestConPTYOutputWriter_RedactsSecretSplitBySGR(t *testing.T) {
	t.Run("SGR inside secret is redacted on both console and tee", func(t *testing.T) {
		keployLog.SetRedactor(consoleAndPersistedRedactor{})
		t.Cleanup(func() { keployLog.SetRedactor(nil) })

		cases := []struct {
			name        string
			raw         string
			wantConsole string
			wantTee     string
		}{
			{
				name:        "bold inside secret",
				raw:         "TOP_\x1b[1mSECRET\x1b[0m_TOKEN\r\n",
				wantConsole: "[REDACTED]\r\n",
				wantTee:     "[REDACTED]\r\n",
			},
			{
				name:        "coloured line with inner SGR inside secret strips SGR while cutting",
				raw:         "\x1b[32mBearer TOP_\x1b[1mSECRET\x1b[0m_TOKEN ok\x1b[0m\r\n",
				wantConsole: "Bearer [REDACTED] ok\r\n",
				wantTee:     "Bearer [REDACTED] ok\r\n",
			},
			{
				name:        "unclosed outer colour stripped cleanly while cutting",
				raw:         "\x1b[32mTOP_\x1b[1mSECRET\x1b[0m_TOKEN\n",
				wantConsole: "[REDACTED]\n",
				wantTee:     "[REDACTED]\n",
			},
			{
				name:        "secret split by SGR at EOF without newline",
				raw:         "TOP_\x1b[31mSECRET\x1b[0m_TOKEN",
				wantConsole: "[REDACTED]",
				wantTee:     "[REDACTED]",
			},
			{
				name:        "multiple secrets each split by SGR on one line",
				raw:         "a TOP_\x1b[1mSECRET\x1b[0m_TOKEN b TOP_\x1b[31mSECRET\x1b[0m_TOKEN c\r\n",
				wantConsole: "a [REDACTED] b [REDACTED] c\r\n",
				wantTee:     "a [REDACTED] b [REDACTED] c\r\n",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				for _, chunk := range []int{0, 1, 3, 7} {
					c, tee := runConPTYWriter(tc.raw, true, makeChunkCuts(len(tc.raw), chunk))
					if fr := findSecretFragment(c); fr != "" {
						t.Fatalf("chunk=%d console leaked secret fragment %q in %q", chunk, fr, c)
					}
					if fr := findSecretFragment(tee); fr != "" {
						t.Fatalf("chunk=%d tee leaked secret fragment %q in %q", chunk, fr, tee)
					}
					if c != tc.wantConsole {
						t.Fatalf("chunk=%d console = %q, want %q", chunk, c, tc.wantConsole)
					}
					if tee != tc.wantTee {
						t.Fatalf("chunk=%d tee = %q, want %q", chunk, tee, tc.wantTee)
					}
				}
			})
		}
	})

	t.Run("colour passes through untouched on console when no redactor cuts console", func(t *testing.T) {
		keployLog.SetRedactor(nil)
		c, tee := runConPTYWriter("\x1b[32mhello\x1b[0m\r\n", true, makeChunkCuts(16, 2))
		if c != "\x1b[32mhello\x1b[0m\r\n" {
			t.Fatalf("console lost SGR with no active redactor: %q", c)
		}
		if tee != "hello\r\n" {
			t.Fatalf("tee = %q, want %q", tee, "hello\r\n")
		}
	})

	t.Run("post-redaction filter still strips destructive CSI injected by redactor", func(t *testing.T) {
		keployLog.SetRedactor(destructiveInjectingRedactor{})
		t.Cleanup(func() { keployLog.SetRedactor(nil) })

		c, tee := runConPTYWriter("\x1b[32mSECRET\x1b[0m\n", true, makeChunkCuts(17, 2))
		if strings.Contains(c, "SECRET") || strings.Contains(c, "\x1b[32J") {
			t.Fatalf("console leaked secret or destructive CSI: %q", c)
		}
		if !strings.Contains(c, "XXXXXX") {
			t.Fatalf("console lost redacted text: %q", c)
		}
		if strings.ContainsRune(tee, 0x1b) || strings.Contains(tee, "SECRET") {
			t.Fatalf("tee leaked ESC or secret: %q", tee)
		}
	})
}

func TestConPTYOutputWriter_LongLineSecretAt64KiBCapRedacted(t *testing.T) {
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	for _, lead := range []string{"", "\x1b[32m"} {
		for k := 65536 - 20; k <= 65536+2; k++ {
			raw := lead + strings.Repeat("x", k-len(lead)) + testSecretToken + " end\r\n"
			for _, ch := range []int{0, 4096, 1000, 512} {
				for _, keep := range []bool{true, false} {
					c, tee := runConPTYWriter(raw, keep, makeChunkCuts(len(raw), ch))
					for _, s := range []struct{ n, v string }{{"console", c}, {"tee", tee}} {
						if fr := findSecretFragment(s.v); fr != "" {
							t.Fatalf("keep=%v %s lead=%q k=%d chunk=%d leaked %q", keep, s.n, lead, k, ch, fr)
						}
					}
				}
			}
		}
	}

	// Two-write split crossing 65,536 bytes before the line end arrives.
	raw := "\x1b[32m" + strings.Repeat("x", 65536-10) + testSecretToken + " end\r\n"
	for _, keep := range []bool{true, false} {
		c, tee := runConPTYWriter(raw, keep, []int{65546})
		for _, s := range []struct{ n, v string }{{"console", c}, {"tee", tee}} {
			if fr := findSecretFragment(s.v); fr != "" {
				t.Fatalf("two-write keep=%v %s leaked %q", keep, s.n, fr)
			}
		}
	}
}

func TestConPTYOutputWriter_PromptShownBeforeLineEnd(t *testing.T) {
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	for _, tc := range []struct{ raw, want string }{
		{"Enter value>", "Enter value>"},
		{"\x1b[32mPassword:\x1b[0m", "Password:"},
		{"build 10%\rbuild 50%", "build 50%"},
		{"Name> ", "Name> "},
		{"\x1b[1mName \x1b[0m> ", "Name > "},
		{"line1\r\nprompt$ ", "prompt$ "},
	} {
		for _, keep := range []bool{true, false} {
			var c bytes.Buffer
			w := newConPTYOutputWriter(&c, nil, keep)
			_, _ = w.Write([]byte(tc.raw))
			// No Flush: the child is waiting for input or drawing a progress bar.
			got := c.String()
			if !strings.Contains(got, tc.want) {
				t.Fatalf("keep=%v raw=%q: console before line end = %q, want %q", keep, tc.raw, got, tc.want)
			}
		}
	}
}

func TestVTFilter_SGRBeforeCRLFPreservedAcrossLines(t *testing.T) {
	// Windows ConPTY emits ASP.NET Core SimpleConsoleFormatter's foreground/
	// background SGR for the next line right before CRLF. Deferring opening SGR
	// until the next content byte keeps every line's "info" green without
	// leaving an unclosed SGR on the preceding line.
	in := "\x1b[32m\x1b[40minfo\x1b[m: Microsoft.Hosting.Lifetime[0]" +
		"\x1b[32m\x1b[40m\r\ninfo\x1b[m: Now listening on: http://localhost:5000" +
		"\x1b[32m\x1b[40m\r\ninfo\x1b[m: Application started.\r\n"
	wantTTY := "\x1b[32m\x1b[40minfo\x1b[m: Microsoft.Hosting.Lifetime[0]\r\n" +
		"\x1b[32m\x1b[40minfo\x1b[m: Now listening on: http://localhost:5000\r\n" +
		"\x1b[32m\x1b[40minfo\x1b[m: Application started.\r\n"
	wantPipe := "info: Microsoft.Hosting.Lifetime[0]\r\n" +
		"info: Now listening on: http://localhost:5000\r\n" +
		"info: Application started.\r\n"

	for _, chunk := range []int{0, 1, 2, 3, 7} {
		if got := runVTFilter(in, true, chunk); got != wantTTY {
			t.Fatalf("keepSGR=true chunk=%d:\ngot:  %q\nwant: %q", chunk, got, wantTTY)
		}
		if got := runVTFilter(in, false, chunk); got != wantPipe {
			t.Fatalf("keepSGR=false chunk=%d:\ngot:  %q\nwant: %q", chunk, got, wantPipe)
		}
	}

	// Idempotent across the two-stage conptyOutputWriter when no redactor cuts console.
	keployLog.SetRedactor(nil)
	c, tee := runConPTYWriter(in, true, makeChunkCuts(len(in), 3))
	if c != wantTTY {
		t.Fatalf("conptyOutputWriter console (no redactor):\ngot:  %q\nwant: %q", c, wantTTY)
	}
	if tee != wantPipe {
		t.Fatalf("conptyOutputWriter tee:\ngot:  %q\nwant: %q", tee, wantPipe)
	}

	// Open SGR that ALREADY coloured text on line 1 must still auto-close before '\n'.
	if got := runVTFilter("\x1b[32mgreen\r\nnext\n", true, 1); got != "\x1b[32mgreen\r\x1b[0m\nnext\n" {
		t.Fatalf("open SGR with text on line 1 = %q, want auto-close before LF", got)
	}

	// Dangling SGR at EOF with no following content must not leave colour open.
	if got := runVTFilter("hello\x1b[32m\r\n", true, 1); got != "hello\r\n" {
		t.Fatalf("dangling SGR at EOF = %q, want %q", got, "hello\r\n")
	}

	// Oversized SGR flood stays strictly bounded and chunk-invariant.
	sgrFlood := strings.Repeat("\x1b[32m", 100) + "hi\n"
	gotFlood0 := runVTFilter(sgrFlood, true, 0)
	gotFlood1 := runVTFilter(sgrFlood, true, 1)
	if gotFlood0 != gotFlood1 {
		t.Fatalf("SGR flood chunk invariance failed: len0=%d len1=%d", len(gotFlood0), len(gotFlood1))
	}
	if len(gotFlood0) > len(sgrFlood)+16 {
		t.Fatalf("SGR flood grew %d -> %d", len(sgrFlood), len(gotFlood0))
	}

	// When an active redactor cuts console output, SGR before CRLF must never
	// emit ESC bytes or interfere with redaction.
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })
	secIn := "\x1b[32m\x1b[40minfo\x1b[m: " + testSecretToken +
		"\x1b[32m\x1b[40m\r\ninfo\x1b[m: TOP_\x1b[1mSECRET\x1b[0m_TOKEN\r\n"
	for _, chunk := range []int{0, 1, 5} {
		gotC, gotT := runConPTYWriter(secIn, true, makeChunkCuts(len(secIn), chunk))
		wantRed := "info: [REDACTED]\r\ninfo: [REDACTED]\r\n"
		if gotC != wantRed || gotT != wantRed {
			t.Fatalf("cutting redactor chunk=%d:\nconsole=%q\ntee=%q\nwant=%q", chunk, gotC, gotT, wantRed)
		}
	}

	// Mid-stream false -> true redactor transition while opening SGR is pending
	// must drop pendingSGR rather than emitting it into the cutting redactor.
	keployLog.SetRedactor(nil)
	var flipC, flipT bytes.Buffer
	fw := newConPTYOutputWriter(&flipC, &flipT, true)
	_, _ = fw.Write([]byte("head\x1b[32m\x1b[40m\r\n"))
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	_, _ = fw.Write([]byte("info: " + testSecretToken + "\r\n"))
	_ = fw.Flush()
	if strings.ContainsRune(flipC.String(), 0x1b) {
		t.Fatalf("mid-stream flip leaked pending SGR into cutting console: %q", flipC.String())
	}
	if findSecretFragment(flipC.String()) != "" || findSecretFragment(flipT.String()) != "" {
		t.Fatalf("mid-stream flip leaked secret: console=%q tee=%q", flipC.String(), flipT.String())
	}
}

func TestConPTYOutputWriter_ZeroWidthEscapesInsideSecretRedacted(t *testing.T) {
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	zeroWidthSeqs := []string{
		"\x1b[1m", "\x1b[0m", "\x1b[m", "\x1b[;m", "\x1b[22;39m", "\x1b[38;5;196m", "\x1b[38;2;1;2;3m",
		"\x1b[48;5;21m", "\x1b[1;4;7m", "\x1b[0;1m",
		"\x1b[58;5;1m", "\x1b[38:2::1:2:3m", "\x1b[11m", "\x1b[?1m", "\x1b[38;5m",
		"\x1b[?25l", "\x1b[?25h", "\x1b[K", "\x1b[0K", "\x1b[3X", "\x1b[6n", "\x1b[c", "\x1b[0 q", "\x1b[>0c",
		"\x1b]0;title\x07", "\x1b]0;title\x1b\\", "\x1b]8;;http://e.x/\x1b\\", "\x1bP1$r\x1b\\", "\x1b_apc\x1b\\",
		"\x1b(B", "\x1b=", "\x1b>", "\x1b7\x1b8", "\x1b[s\x1b[u",
		"\x1b[1m\x1b[0m", "\x1b[31m\x1b]0;t\x07\x1b[0m",
	}

	t.Run("single zero-width escape at every byte inside secret", func(t *testing.T) {
		pres := []string{"", "\x1b[32mBearer "}
		posts := []string{"", " ok\x1b[0m"}
		ends := []string{"\r\n", "\r", ""}
		for _, seq := range zeroWidthSeqs {
			for pos := 1; pos < len(testSecretToken); pos++ {
				for _, pre := range pres {
					for _, post := range posts {
						for _, end := range ends {
							raw := pre + testSecretToken[:pos] + seq + testSecretToken[pos:] + post + end
							for _, ch := range []int{0, 1, 7} {
								for _, keep := range []bool{true, false} {
									c, tee := runConPTYWriter(raw, keep, makeChunkCuts(len(raw), ch))
									for _, s := range []struct{ n, v string }{{"console", c}, {"tee", tee}} {
										if fr := findSecretFragment(s.v); fr != "" || !utf8.ValidString(s.v) {
											t.Fatalf("keep=%v %s raw=%q chunk=%d -> %q (frag=%q)", keep, s.n, raw, ch, s.v, fr)
										}
									}
								}
							}
						}
					}
				}
			}
		}
	})

	t.Run("two zero-width escapes at independent positions inside secret", func(t *testing.T) {
		seqs := []string{"\x1b[1m", "\x1b[0m", "\x1b[38;5;2m", "\x1b[?25l", "\x1b]0;t\x07", "\x1b[K"}
		for _, a := range seqs {
			for _, b := range seqs {
				for p := 1; p < len(testSecretToken); p++ {
					for q := p; q < len(testSecretToken); q++ {
						raw := "\x1b[33mx " + testSecretToken[:p] + a + testSecretToken[p:q] + b + testSecretToken[q:] + " y\x1b[0m\r\n"
						for _, ch := range []int{0, 1, 5} {
							for _, keep := range []bool{true, false} {
								c, tee := runConPTYWriter(raw, keep, makeChunkCuts(len(raw), ch))
								if findSecretFragment(c) != "" || findSecretFragment(tee) != "" {
									t.Fatalf("keep=%v raw=%q chunk=%d -> console=%q tee=%q", keep, raw, ch, c, tee)
								}
							}
						}
					}
				}
			}
		}
	})
}

func TestVTFilter_SameRowMovesNeverReprint(t *testing.T) {
	for _, keep := range []bool{true, false} {
		for _, mv := range []string{"\x1b[1;5H", "\x1b[5G", "\x1b[1;1H", "\x1b[1G"} {
			raw := "abcdefghij" + mv + "Z\n"
			got := runVTFilter(raw, keep, 1)
			if strings.Count(got, "abcd") != 1 {
				t.Fatalf("keep=%v mv=%q reprinted prior bytes: %q", keep, mv, got)
			}
		}
	}
}

func runConPTYWriter(raw string, keepSGR bool, cuts []int) (string, string) {
	var c, tee bytes.Buffer
	w := newConPTYOutputWriter(&c, &tee, keepSGR)
	data := []byte(raw)
	prev := 0
	for _, off := range cuts {
		if off <= prev || off >= len(data) {
			continue
		}
		_, _ = w.Write(data[prev:off])
		prev = off
	}
	if prev < len(data) {
		_, _ = w.Write(data[prev:])
	}
	_ = w.Flush()
	return c.String(), tee.String()
}

func makeChunkCuts(n, chunk int) []int {
	if chunk <= 0 {
		return nil
	}
	var cuts []int
	for i := chunk; i < n; i += chunk {
		cuts = append(cuts, i)
	}
	return cuts
}

// findSecretFragment returns the first 4-byte window of testSecretToken found in s.
func findSecretFragment(s string) string {
	for i := 0; i+4 <= len(testSecretToken); i++ {
		if strings.Contains(s, testSecretToken[i:i+4]) {
			return testSecretToken[i : i+4]
		}
	}
	return ""
}

func checkNoSecretFragmentOrInvalidUTF8(t *testing.T, label, raw string, cuts []int) (string, string) {
	t.Helper()
	var lastC, lastT string
	for _, keep := range []bool{true, false} {
		c, tee := runConPTYWriter(raw, keep, cuts)
		for _, s := range []struct{ n, v string }{{"console", c}, {"tee", tee}} {
			if fr := findSecretFragment(s.v); fr != "" {
				t.Errorf("%s keepSGR=%v %s sink carries secret fragment %q: %q", label, keep, s.n, fr, s.v)
			}
			if !utf8.ValidString(s.v) {
				t.Errorf("%s keepSGR=%v %s sink invalid UTF-8: %q", label, keep, s.n, s.v)
			}
		}
		lastC, lastT = c, tee
	}
	return lastC, lastT
}

func TestVTFilter_CapSweepNeverLeaksSecretFragment(t *testing.T) {
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	for off := 240; off <= 272; off++ {
		line := strings.Repeat("x", off) + testSecretToken + " 1%"
		oneCol := off + len(testSecretToken) + 2
		for _, mv := range []struct {
			name string
			seq  string
			body string
		}{
			{"CHA-after", fmt.Sprintf("\x1b[%dG", oneCol), "2%"},
			{"CUP-after", fmt.Sprintf("\x1b[1;%dH", oneCol), "2%"},
			{"CUP-secret-start", fmt.Sprintf("\x1b[1;%dH", off+1), "masked**********"},
			{"CHA-before", fmt.Sprintf("\x1b[%dG", off-3), "zz"},
			{"CUP-col1", "\x1b[1;1H", "q"},
		} {
			raw := line + mv.seq + mv.body + "\r\n"
			for _, chunk := range []int{0, 1, 7, 13, 64} {
				checkNoSecretFragmentOrInvalidUTF8(t, fmt.Sprintf("off=%d %s chunk=%d", off, mv.name, chunk), raw, makeChunkCuts(len(raw), chunk))
			}
			for cut := off - 1; cut <= off+len(testSecretToken)+len(" 1%")+len(mv.seq)+1; cut++ {
				checkNoSecretFragmentOrInvalidUTF8(t, fmt.Sprintf("off=%d %s cut=%d", off, mv.name, cut), raw, []int{cut})
			}
		}
	}
}

func TestVTFilter_RepeatedRewritesNearCapBoundedAndNoSecretLeak(t *testing.T) {
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	for _, off := range []int{10, 200, 238, 239, 240, 241, 250, 255, 256, 257} {
		var b strings.Builder
		b.WriteString(strings.Repeat("y", off) + testSecretToken + " 0%")
		oneCol := off + len(testSecretToken) + 2
		for i := 0; i < 1500; i++ {
			fmt.Fprintf(&b, "\x1b[1;%dH%d%%", oneCol, i%10)
		}
		b.WriteString("\r\n")
		raw := b.String()
		c, tee := checkNoSecretFragmentOrInvalidUTF8(t, fmt.Sprintf("off=%d", off), raw, makeChunkCuts(len(raw), 5))
		if len(c) > 4*len(raw)+4096 || len(tee) > 4*len(raw)+4096 {
			t.Errorf("off=%d output not bounded: in=%d console=%d tee=%d", off, len(raw), len(c), len(tee))
		}
	}
}

func TestVTFilter_MultiByteRuneAtCapValidUTF8AndNoSecretLeak(t *testing.T) {
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	for _, r := range []string{"\u00e9", "\u20ac", "\U0001D538"} {
		for k := 248; k <= 258; k++ {
			line := strings.Repeat("x", k) + r + testSecretToken + " 1%"
			oneCol := k + 1 + len(testSecretToken) + 2
			for _, seq := range []string{
				fmt.Sprintf("\x1b[%dG", oneCol),
				fmt.Sprintf("\x1b[1;%dH", oneCol),
				fmt.Sprintf("\x1b[1;%dH", k+1),
				fmt.Sprintf("\x1b[1;%dH", k+2),
			} {
				raw := line + seq + "Z\r\n"
				for _, chunk := range []int{0, 1, 3} {
					checkNoSecretFragmentOrInvalidUTF8(t, fmt.Sprintf("rune=%q k=%d seq=%q chunk=%d", r, k, seq, chunk), raw, makeChunkCuts(len(raw), chunk))
				}
			}
		}
	}
}

func TestVTFilter_UnmodelledMovesNearCapNoSecretLeak(t *testing.T) {
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	for _, off := range []int{20, 240, 250} {
		base := strings.Repeat("w", off) + testSecretToken + " 1%"
		oneCol := off + len(testSecretToken) + 2
		for _, pre := range []string{
			fmt.Sprintf("\x1b[%d`", off+5), fmt.Sprintf("\x1b[%da", 3), fmt.Sprintf("\x1b[%dX", 4),
			"\x1b[3@", "\x1b[3P", "\x1b[K", "\x1b[1K", "\x1b[s", "\x1b[u", "\x1b7", "\x1b8",
			"\x1b[5D", "\b", "\t", "\b\b", fmt.Sprintf("\x1b[%dX\x1b[%dC", 3, 3), "\x1b[1m", "\x1b[0m",
		} {
			for _, seq := range []string{fmt.Sprintf("\x1b[%dG", oneCol), fmt.Sprintf("\x1b[1;%dH", oneCol)} {
				raw := base + pre + seq + "2%\r\n"
				for _, chunk := range []int{0, 1, 7} {
					checkNoSecretFragmentOrInvalidUTF8(t, fmt.Sprintf("off=%d pre=%q seq=%q chunk=%d", off, pre, seq, chunk), raw, makeChunkCuts(len(raw), chunk))
				}
			}
		}
	}
}

func TestVTFilter_CombiningMarksZWJAndWideCharsNoSecretLeak(t *testing.T) {
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "combining marks before secret spinner",
			raw:  "a\u0301\u0301\u0301 " + testSecretToken + " 1%\x1b[1;20H2\r\n",
		},
		{
			name: "ZWJ emoji before secret spinner",
			raw:  "\U0001F468\u200d\U0001F469\u200d\U0001F467 " + testSecretToken + " 1%\x1b[1;21H2\r\n",
		},
		{
			name: "wide CJK before overwritten secret mask",
			raw:  "\u4e2d\u6587\u4ee4\u724c:" + testSecretToken + "\x1b[1;10H" + strings.Repeat("*", 16) + "\r\n",
		},
		{
			name: "wide CJK spinner after secret",
			raw:  "\u4e2d " + testSecretToken + " 1%\x1b[1;21H2\r\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, chunk := range []int{0, 1, 5} {
				checkNoSecretFragmentOrInvalidUTF8(t, tc.name, tc.raw, makeChunkCuts(len(tc.raw), chunk))
			}
		})
	}
}

func TestVTFilter_BudgetLagOverwrittenSecretNoLeak(t *testing.T) {
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	drain := "a\x1b[2040Cb\r\nc\x1b[2040Cd\r\n"
	line3 := "e\x1b[100C" + strings.Repeat("x", 50) + testSecretToken + strings.Repeat("y", 100)
	secStart := 152
	for col := secStart - 80; col <= secStart; col++ {
		mask := strings.Repeat("*", secStart+len(testSecretToken)-col+2)
		raw := drain + line3 + fmt.Sprintf("\x1b[3;%dH", col) + mask + "\r\n"
		for _, keep := range []bool{true, false} {
			c, tee := runConPTYWriter(raw, keep, nil)
			for _, s := range []struct{ n, v string }{{"console", c}, {"tee", tee}} {
				if fr := findSecretFragment(s.v); fr != "" {
					t.Fatalf("col=%d keepSGR=%v %s sink leaked secret fragment %q", col, keep, s.n, fr)
				}
			}
		}
	}
}

func TestVTFilter_CursorOnlyMoveIntoSecretNoLeak(t *testing.T) {
	keployLog.SetRedactor(consoleAndPersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	raw := testSecretToken + " 1%\x1b[1;15H\r\n"
	for _, chunk := range []int{0, 1, 5} {
		checkNoSecretFragmentOrInvalidUTF8(t, "cursor-only", raw, makeChunkCuts(len(raw), chunk))
	}
}

type vtFuzzGen struct {
	d []byte
	i int
}

func (g *vtFuzzGen) n(max int) int {
	if max <= 1 {
		return 0
	}
	v := 0
	if g.i < len(g.d) {
		v = int(g.d[g.i])
		g.i++
	}
	if max > 256 && g.i < len(g.d) {
		v = v<<8 | int(g.d[g.i])
		g.i++
	}
	return v % max
}

type vtFuzzGlyph struct {
	s     string
	cells int
}

var vtFuzzNarrowGlyphs = []vtFuzzGlyph{
	{"a", 1}, {"b", 1}, {"x", 1}, {"z", 1}, {"0", 1}, {"7", 1}, {" ", 1}, {".", 1},
	{"=", 1}, {"/", 1}, {"-", 1}, {"\u00e9", 1}, {"\u0436", 1}, {"\u20ac", 1},
	{"\U0001D538", 1},
}

var vtFuzzWideGlyphs = append(append([]vtFuzzGlyph(nil), vtFuzzNarrowGlyphs...),
	vtFuzzGlyph{"\u4e2d", 2}, vtFuzzGlyph{"\u6587", 2}, vtFuzzGlyph{"e\u0301", 1},
	vtFuzzGlyph{"\U0001F600", 2})

func buildSecretRepaintStream(g *vtFuzzGen, glyphs []vtFuzzGlyph) string {
	var b strings.Builder
	lines := 1 + g.n(3)
	for row := 1; row <= lines; row++ {
		col := 1
		bytesOnLine := 0
		target := 0
		if g.n(4) == 0 {
			target = g.n(60)
		} else {
			target = 225 + g.n(60)
		}
		for bytesOnLine < target {
			gl := glyphs[g.n(len(glyphs))]
			if g.n(16) == 0 {
				b.WriteString([]string{"\x1b[1m", "\x1b[0m", "\x1b[32m", "\x1b[39m"}[g.n(4)])
			}
			b.WriteString(gl.s)
			bytesOnLine += len(gl.s)
			col += gl.cells
		}
		secStart, secEnd := 0, 0
		if g.n(5) != 0 {
			secStart = col
			if g.n(4) == 0 {
				// Also test SGR embedded inside the planted secret.
				b.WriteString(testSecretToken[:4] + "\x1b[1m" + testSecretToken[4:10] + "\x1b[0m" + testSecretToken[10:])
			} else {
				b.WriteString(testSecretToken)
			}
			col += len(testSecretToken)
			secEnd = col
		}
		tail := g.n(8)
		for i := 0; i < tail; i++ {
			gl := glyphs[g.n(len(glyphs))]
			b.WriteString(gl.s)
			col += gl.cells
		}
		secretWhole := secEnd > secStart
		ops := g.n(7)
		for o := 0; o < ops; o++ {
			switch g.n(6) {
			case 0, 1, 2:
				var colTarget int
				if secretWhole && g.n(2) == 0 && col > secEnd {
					colTarget = secEnd + g.n(col-secEnd+1)
				} else if secretWhole {
					colTarget = 1 + g.n(secStart)
				} else {
					colTarget = 1 + g.n(col)
				}
				if colTarget < 1 {
					colTarget = 1
				}
				if g.n(2) == 0 {
					fmt.Fprintf(&b, "\x1b[%d;%dH", row, colTarget)
				} else {
					fmt.Fprintf(&b, "\x1b[%dG", colTarget)
				}
				if secretWhole && colTarget <= secStart {
					secretWhole = false
				}
				col = colTarget
				nw := g.n(12)
				for i := 0; i < nw; i++ {
					gl := glyphs[g.n(len(glyphs))]
					b.WriteString(gl.s)
					col += gl.cells
				}
			case 3:
				k := 1 + g.n(30)
				fmt.Fprintf(&b, "\x1b[%dC", k)
				col += k
			case 4:
				k := 1 + g.n(30)
				fmt.Fprintf(&b, "\x1b[%dX\x1b[%dC", k, k)
				col += k
			case 5:
				nw := g.n(10)
				for i := 0; i < nw; i++ {
					gl := glyphs[g.n(len(glyphs))]
					b.WriteString(gl.s)
					col += gl.cells
				}
			}
		}
		if g.n(3) == 0 {
			b.WriteString("\n")
		} else {
			b.WriteString("\r\n")
		}
	}
	return b.String()
}

func runSecretRepaintFuzz(t *testing.T, data []byte, glyphs []vtFuzzGlyph) {
	g := &vtFuzzGen{d: data}
	keep := g.n(2) == 0
	raw := buildSecretRepaintStream(g, glyphs)
	var cuts []int
	pos := 0
	for pos < len(raw) {
		pos += 1 + g.n(40)
		if pos < len(raw) {
			cuts = append(cuts, pos)
		}
	}
	c, tee := runConPTYWriter(raw, keep, cuts)
	for _, s := range []struct{ n, v string }{{"console", c}, {"tee", tee}} {
		if fr := findSecretFragment(s.v); fr != "" {
			t.Fatalf("keepSGR=%v %s sink carries secret fragment %q\nraw=%q\nout=%q", keep, s.n, fr, raw, s.v)
		}
		if utf8.ValidString(raw) && !utf8.ValidString(s.v) {
			t.Fatalf("keepSGR=%v %s sink invalid UTF-8\nraw=%q\nout=%q", keep, s.n, raw, s.v)
		}
		if len(s.v) > 4*len(raw)+4096 {
			t.Fatalf("keepSGR=%v %s sink unbounded: in=%d out=%d", keep, s.n, len(raw), len(s.v))
		}
	}
}

func addSecretRepaintSeeds(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 1, 3, 200, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add([]byte(strings.Repeat("\x05\x11\x03\x07", 40)))
	f.Add([]byte(strings.Repeat("\xff\x80\x01", 60)))
}

func FuzzVTFilterSecretRepaintNarrow(f *testing.F) {
	addSecretRepaintSeeds(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		keployLog.SetRedactor(consoleAndPersistedRedactor{})
		defer keployLog.SetRedactor(nil)
		runSecretRepaintFuzz(t, data, vtFuzzNarrowGlyphs)
	})
}

func FuzzVTFilterSecretRepaintWide(f *testing.F) {
	addSecretRepaintSeeds(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		keployLog.SetRedactor(consoleAndPersistedRedactor{})
		defer keployLog.SetRedactor(nil)
		runSecretRepaintFuzz(t, data, vtFuzzWideGlyphs)
	})
}
