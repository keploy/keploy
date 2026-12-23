package utils

import (
	"bytes"
	"strings"
	"testing"

	keployLog "go.keploy.io/server/v3/utils/log"
	"go.uber.org/zap/zapcore"
)

func runVTFilterSplits(input []byte, keepSGR bool, splitOffsets []int) string {
	var buf bytes.Buffer
	w := newVTFilterWriter(&buf, keepSGR)
	prev := 0
	for _, off := range splitOffsets {
		if off <= prev || off >= len(input) {
			continue
		}
		_, _ = w.Write(input[prev:off])
		prev = off
	}
	if prev < len(input) {
		_, _ = w.Write(input[prev:])
	}
	_ = w.Flush()
	return buf.String()
}

// buildMultiCutOffsets produces deterministic irregular split offsets with
// chunk sizes in [1, 17] derived from pattern bytes (falling back to a 1..17
// cycle when pattern is empty).
func buildMultiCutOffsets(total int, pattern []byte) []int {
	if total <= 1 {
		return nil
	}
	var offs []int
	pos := 0
	stepIdx := 0
	for pos < total {
		var sz int
		if len(pattern) > 0 {
			sz = int(pattern[stepIdx%len(pattern)])%17 + 1
		} else {
			sz = (stepIdx % 17) + 1
		}
		pos += sz
		if pos < total {
			offs = append(offs, pos)
		}
		stepIdx++
	}
	return offs
}

// verifyOnlySafeSGR checks that every ESC byte in out starts a valid safe SGR
// sequence matching utils/log/ansi.go's readSGR allowlist (no SGR 11/12/58, no
// private markers, <= maxVTSGRParams params <= 255) and that no SGR attribute
// remains active across a newline or at EOF.
func verifyOnlySafeSGR(t *testing.T, out string, input []byte) {
	t.Helper()
	sgrActive := false
	for i := 0; i < len(out); i++ {
		if out[i] == '\n' {
			if sgrActive {
				t.Fatalf("TTY SGR output left attribute active across newline: out=%q in=%q", out, input)
			}
			continue
		}
		if out[i] != 0x1b {
			continue
		}
		if i+2 >= len(out) || out[i+1] != '[' {
			t.Fatalf("TTY SGR output leaked non-CSI ESC at %d: out=%q in=%q", i, out, input)
		}
		end := i + 2
		for end < len(out) && out[end] != 'm' {
			c := out[end]
			if c != ';' && (c < '0' || c > '9') {
				t.Fatalf("TTY SGR output leaked non-SGR byte %q at %d: out=%q in=%q", c, end, out, input)
			}
			end++
		}
		if end >= len(out) {
			t.Fatalf("TTY SGR output leaked unterminated CSI at %d: out=%q in=%q", i, out, input)
		}
		params := []byte(out[i+2 : end])
		leaves, alike := readSafeSGR(params, sgrActive)
		if !alike {
			t.Fatalf("TTY SGR output leaked disallowed SGR %q: out=%q in=%q", out[i:end+1], out, input)
		}
		sgrActive = leaves
		i = end
	}
	if sgrActive {
		t.Fatalf("TTY SGR output left attribute active at EOF: out=%q in=%q", out, input)
	}
}

func TestVTFilterFuzzSuiteChunkBoundaries(t *testing.T) {
	type corpusCase struct {
		name      string
		payload   string
		splitAts  []int
		wantTTY   string
		wantStrip string
	}

	// Targeted split offsets intentionally cut directly inside ESC, CSI params,
	// OSC payload, ST terminator (ESC + '\'), DCS/PM/SOS/APC payloads, bare
	// 2-byte ESC sequences, and UTF-8 runes.
	cases := []corpusCase{
		{
			name:      "split_inside_esc_and_csi_params",
			payload:   "pre\x1b[38;5;208morange\x1b[0mpost\n",
			splitAts:  []int{3, 4, 5, 7, 10, 14, 15, 22, 23, 25},
			wantTTY:   "pre\x1b[38;5;208morange\x1b[0mpost\n",
			wantStrip: "preorangepost\n",
		},
		{
			name:      "split_inside_osc_payload_and_st_terminator",
			payload:   "a\x1b]52;c;YWJjZGVm\x1b\\b\x1b]0;window-title\x07c\n",
			splitAts:  []int{1, 2, 3, 6, 11, 16, 17, 18, 20, 25, 34},
			wantTTY:   "abc\n",
			wantStrip: "abc\n",
		},
		{
			name:      "split_inside_dcs_and_apc_and_st",
			payload:   "x\x1bP+q544e\x1b\\y\x1b_Gi=1;AAAA\x1b\\z\n",
			splitAts:  []int{1, 2, 3, 6, 9, 10, 12, 13, 14, 18, 23, 24},
			wantTTY:   "xyz\n",
			wantStrip: "xyz\n",
		},
		{
			name:      "split_inside_pm_and_sos_and_st",
			payload:   "p\x1b^private\x1b\\q\x1bXstart\x1b\\r\n",
			splitAts:  []int{1, 2, 3, 6, 9, 10, 11, 13, 14, 15, 18, 20, 21},
			wantTTY:   "pqr\n",
			wantStrip: "pqr\n",
		},
		{
			name:      "split_inside_bare_two_byte_esc_sequences",
			payload:   "a\x1bcb\x1b7c\x1b8d\x1b=e\x1b>f\n",
			splitAts:  []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
			wantTTY:   "abcdef\n",
			wantStrip: "abcdef\n",
		},
		{
			name: "split_inside_utf8_multibyte_and_0x9b_continuation",
			// "\xd0\x9b" is Cyrillic El (contains 0x9b continuation byte);
			// "\xc3\xa9" is e-acute; "\xf0\x9f\x90\xb0" is 4-byte emoji.
			payload:   "\x1b[32m\xd0\x9b-\xc3\xa9-\xf0\x9f\x90\xb0\x1b[0m\n",
			splitAts:  []int{1, 3, 6, 8, 9, 11, 12, 13, 14, 16},
			wantTTY:   "\x1b[32m\xd0\x9b-\xc3\xa9-\xf0\x9f\x90\xb0\x1b[0m\n",
			wantStrip: "\xd0\x9b-\xc3\xa9-\xf0\x9f\x90\xb0\n",
		},
		{
			name:      "split_inside_destructive_sequences_and_open_sgr",
			payload:   "\x1b[2J\x1b[K\x1b[H\x1b[5A\x1b[?25l\x1b[?1049h\x1b[1;31merr\nnext",
			splitAts:  []int{1, 2, 3, 5, 7, 10, 14, 18, 23, 28, 33, 38},
			wantTTY:   "\x1b[1;31merr\x1b[0m\nnext",
			wantStrip: "err\nnext",
		},
		{
			name:      "split_inside_can_and_sub_aborting_csi_osc_string",
			payload:   "a\x1b[31\x18b\x1b]0;title\x1ac\x1bPdcs\x1b\x18d\x1b_apc\x1ae\x1b^pm\x18f\x1bXsos\x1ag\n",
			splitAts:  []int{1, 2, 4, 6, 7, 9, 12, 17, 18, 20, 24, 25, 26, 28, 32, 33, 36, 39, 43, 47},
			wantTTY:   "abcdefg\n",
			wantStrip: "abcdefg\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.payload)

			for _, keepSGR := range []bool{true, false} {
				want := tc.wantStrip
				if keepSGR {
					want = tc.wantTTY
				}

				// (a) Single write
				single := runVTFilter(tc.payload, keepSGR, 0)
				if single != want {
					t.Fatalf("keepSGR=%v single: got %q, want %q", keepSGR, single, want)
				}

				// (b) 1-byte, (c) 2-byte, (d) 3-byte chunks
				for _, chunkSize := range []int{1, 2, 3} {
					got := runVTFilter(tc.payload, keepSGR, chunkSize)
					if got != single {
						t.Fatalf("keepSGR=%v chunk=%d: got %q, want %q", keepSGR, chunkSize, got, single)
					}
				}

				// (e) Explicit split points inside escape/UTF-8 boundaries
				gotSplit := runVTFilterSplits(raw, keepSGR, tc.splitAts)
				if gotSplit != single {
					t.Fatalf("keepSGR=%v targeted splits: got %q, want %q", keepSGR, gotSplit, single)
				}

				// Every single 2-part split position
				for cut := 1; cut < len(raw); cut++ {
					gotCut := runVTFilterSplits(raw, keepSGR, []int{cut})
					if gotCut != single {
						t.Fatalf("keepSGR=%v split@%d: got %q, want %q", keepSGR, cut, gotCut, single)
					}
				}

				if keepSGR {
					verifyOnlySafeSGR(t, single, raw)
				} else if strings.ContainsRune(single, 0x1b) {
					t.Fatalf("keepSGR=false leaked ESC: %q", single)
				}
			}
		})
	}
}

func TestVTFilterFuzzSuiteTTYSGRAllowlist(t *testing.T) {
	// Valid SGR colours preserved.
	validIn := "\x1b[32mgreen\x1b[0m \x1b[1;31mboldred\x1b[0m \x1b[38;5;208morange\x1b[0m \x1b[48;2;1;2;3mbg\x1b[m \x1b[10mplain\n"
	gotValid := runVTFilter(validIn, true, 1)
	if gotValid != validIn {
		t.Fatalf("valid SGR altered:\ngot:  %q\nwant: %q", gotValid, validIn)
	}
	verifyOnlySafeSGR(t, gotValid, []byte(validIn))

	// Open SGR emits reset before '\n' (and not when already closed).
	openIn := "\x1b[32mline1\nline2\n\x1b[1;31mline3\x1b[0m\n\x1b[38;5;208mtail"
	wantOpen := "\x1b[32mline1\x1b[0m\nline2\n\x1b[1;31mline3\x1b[0m\n\x1b[38;5;208mtail\x1b[0m"
	if got := runVTFilter(openIn, true, 2); got != wantOpen {
		t.Fatalf("open SGR reset mismatch:\ngot:  %q\nwant: %q", got, wantOpen)
	}

	// Reject SGR 11 & 12 and strip all destructive/interactive sequences,
	// including PM, SOS, and bare 2-byte ESC sequences.
	destructiveIn := strings.Join([]string{
		"\x1b[11m", "\x1b[12m", "\x1b[1;11;32m", "\x1b[31;12m", "\x1b[58;5;1m",
		"\x1b[2J", "\x1b[K", "\x1b[H", "\x1b[5A", "\x1b[?25l", "\x1b[?1049h",
		"\x1b]0;title\x07", "\x1b]52;c;c2VjcmV0\x1b\\", "\x1b[6n", "\x1b[c", "\x1b[>0c",
		"\x1bP+q544e\x1b\\", "\x1b_Gi=1;AAAA\x1b\\",
		"\x1b^private\x1b\\", "\x1bXstart\x1b\\",
		"\x1bc", "\x1b7", "\x1b8", "\x1b=", "\x1b>",
		"SAFE_TEXT\n",
	}, "")
	gotDestructive := runVTFilter(destructiveIn, true, 1)
	if gotDestructive != "SAFE_TEXT\n" {
		t.Fatalf("destructive sequences leaked: got %q, want %q", gotDestructive, "SAFE_TEXT\n")
	}
}

func TestVTFilterFuzzSuiteStripAllMode(t *testing.T) {
	// Note: ESC[H after emitted output on row 1 breaks the dirty line so
	// redraw frames never glue together; PM, SOS, and bare 2-byte ESC strip cleanly.
	raw := "\x1b[32mOK\x1b[0m \x1b[1;31mFAIL\x1b[38;5;208m " +
		"\x1b[2J\x1b[K\x1b[H\x1b[5A\x1b[?25l\x1b[?1049h" +
		"\x1b]0;title\x07\x1b]52;c;YWJj\x1b\\\x1b[6n\x1bPdcs\x1b\\\x1b_apc\x1b\\" +
		"\x1b^private\x1b\\\x1bXstart\x1b\\\x1bc\x1b7\x1b8\x1b=\x1b>" +
		"utf8:\xd0\x9b-\xc3\xa9-\xf0\x9f\x90\xb0\n"
	want := "OK FAIL \nutf8:\xd0\x9b-\xc3\xa9-\xf0\x9f\x90\xb0\n"

	for _, chunk := range []int{0, 1, 2, 3} {
		got := runVTFilter(raw, false, chunk)
		if got != want {
			t.Fatalf("strip-all chunk=%d: got %q, want %q", chunk, got, want)
		}
		if strings.ContainsRune(got, 0x1b) {
			t.Fatalf("strip-all chunk=%d leaked ESC byte: %q", chunk, got)
		}
	}

	// Non-TTY console + WithOutputTee fan-out must strip all ESC on both sinks
	// (and tee must still strip all ESC when console is an ANSI TTY).
	var nonTTYConsole, teeNonTTY bytes.Buffer
	wNonTTY := newConPTYOutputWriter(&nonTTYConsole, &teeNonTTY, false)
	_, _ = wNonTTY.Write([]byte(raw))
	_ = wNonTTY.Flush()
	if nonTTYConsole.String() != want || teeNonTTY.String() != want {
		t.Fatalf("non-TTY fan-out mismatch: console=%q tee=%q want=%q", nonTTYConsole.String(), teeNonTTY.String(), want)
	}
	if strings.ContainsRune(nonTTYConsole.String(), 0x1b) || strings.ContainsRune(teeNonTTY.String(), 0x1b) {
		t.Fatalf("non-TTY fan-out leaked ESC: console=%q tee=%q", nonTTYConsole.String(), teeNonTTY.String())
	}

	var ttyConsole, teeTTY bytes.Buffer
	wTTY := newConPTYOutputWriter(&ttyConsole, &teeTTY, true)
	_, _ = wTTY.Write([]byte(raw))
	_ = wTTY.Flush()
	if teeTTY.String() != want {
		t.Fatalf("tee under TTY console mismatch: got %q, want %q", teeTTY.String(), want)
	}
	if strings.ContainsRune(teeTTY.String(), 0x1b) {
		t.Fatalf("tee under TTY console leaked ESC: %q", teeTTY.String())
	}
	verifyOnlySafeSGR(t, ttyConsole.String(), []byte(raw))
}

type vtOrderTestRedactor struct {
	secrets []string
}

func (vtOrderTestRedactor) RedactEntry(*zapcore.Entry)       {}
func (vtOrderTestRedactor) RedactField(*zapcore.Field)       {}
func (vtOrderTestRedactor) RedactEncoded(text string) string { return text }
func (vtOrderTestRedactor) CutsChildOutput() bool            { return true }
func (r vtOrderTestRedactor) RedactChildOutput(s string) string {
	out := s
	for _, sec := range r.secrets {
		out = strings.ReplaceAll(out, sec, "<REDACTED>")
	}
	return out
}
func (r vtOrderTestRedactor) HoldChildOutput(text string) int {
	// Hold tail bytes that could start any configured secret across unended writes.
	maxHold := 0
	for _, sec := range r.secrets {
		limit := min(len(text), len(sec)-1)
		for n := limit; n > maxHold; n-- {
			if strings.HasPrefix(sec, text[len(text)-n:]) {
				maxHold = n
				break
			}
		}
	}
	return maxHold
}

func TestVTFilterFuzzSuiteRedactionOrdering(t *testing.T) {
	const (
		ghSecret     = "ghp_abcdef1234567890"
		bearerSecret = "Bearer token123secret"
	)
	keployLog.SetRedactor(vtOrderTestRedactor{
		secrets: []string{ghSecret, bearerSecret},
	})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	// Secrets split across stripped ConPTY control escapes (private CSI,
	// erase-in-line, PM, SOS, bare 2-byte ESC) while wrapped in allowed SGR
	// colour codes.
	payload := "\x1b[32mghp_abc\x1b[?25ldef1234567890\x1b[0m\n" +
		"\x1b[1;33mAuthorization: Bearer tok\x1b[Ken123\x1b^private\x1b\\secret\x1b[0m\n" +
		"\x1b[36mpartial ghp_abc\x1b[2K\x1bXstart\x1b\\\x1b7def1234567890"

	for _, chunk := range []int{0, 1, 2, 5} {
		// Direct vtFilterWriter -> ChildOutputWriter composition (TTY mode).
		var ttyOut bytes.Buffer
		childW := keployLog.NewChildOutputWriter(&ttyOut)
		filterW := newVTFilterWriter(childW, true)
		data := []byte(payload)
		if chunk == 0 {
			_, _ = filterW.Write(data)
		} else {
			for i := 0; i < len(data); i += chunk {
				end := min(i+chunk, len(data))
				_, _ = filterW.Write(data[i:end])
			}
		}
		_ = filterW.Flush()

		gotTTY := ttyOut.String()
		for _, leaked := range []string{ghSecret, "ghp_abc", "def1234567890", bearerSecret, "token123secret"} {
			if strings.Contains(gotTTY, leaked) {
				t.Fatalf("chunk=%d TTY vtFilter->ChildOutputWriter leaked %q in %q", chunk, leaked, gotTTY)
			}
		}
		wantTTY := "\x1b[32m<REDACTED>\x1b[0m\n\x1b[1;33mAuthorization: <REDACTED>\x1b[0m\n\x1b[36mpartial <REDACTED>\x1b[0m"
		if gotTTY != wantTTY {
			t.Fatalf("chunk=%d TTY vtFilter->ChildOutputWriter:\ngot:  %q\nwant: %q", chunk, gotTTY, wantTTY)
		}
		verifyOnlySafeSGR(t, gotTTY, data)

		// Direct vtFilterWriter -> ChildOutputWriter composition (strip-all mode).
		var stripOut bytes.Buffer
		stripChildW := keployLog.NewChildOutputWriter(&stripOut)
		stripFilterW := newVTFilterWriter(stripChildW, false)
		if chunk == 0 {
			_, _ = stripFilterW.Write(data)
		} else {
			for i := 0; i < len(data); i += chunk {
				end := min(i+chunk, len(data))
				_, _ = stripFilterW.Write(data[i:end])
			}
		}
		_ = stripFilterW.Flush()

		gotStrip := stripOut.String()
		if strings.ContainsRune(gotStrip, 0x1b) {
			t.Fatalf("chunk=%d strip-all leaked ESC: %q", chunk, gotStrip)
		}
		wantStrip := "<REDACTED>\nAuthorization: <REDACTED>\npartial <REDACTED>"
		if gotStrip != wantStrip {
			t.Fatalf("chunk=%d strip-all:\ngot:  %q\nwant: %q", chunk, gotStrip, wantStrip)
		}

		// Full conptyOutputWriter (pre-filter -> redactor -> post-filter) fan-out.
		var fanConsole, fanTee bytes.Buffer
		fanW := newConPTYOutputWriter(&fanConsole, &fanTee, true)
		if chunk == 0 {
			_, _ = fanW.Write(data)
		} else {
			for i := 0; i < len(data); i += chunk {
				end := min(i+chunk, len(data))
				_, _ = fanW.Write(data[i:end])
			}
		}
		_ = fanW.Flush()

		// While an active redactor cuts console output (CutsChildOutput() == true),
		// conptyOutputWriter strips SGR before ChildOutputWriter so SGR inside a
		// secret cannot bypass redaction.
		if fanConsole.String() != wantStrip {
			t.Fatalf("chunk=%d conptyOutputWriter console:\ngot:  %q\nwant: %q", chunk, fanConsole.String(), wantStrip)
		}
		if fanTee.String() != wantStrip {
			t.Fatalf("chunk=%d conptyOutputWriter tee:\ngot:  %q\nwant: %q", chunk, fanTee.String(), wantStrip)
		}
		if strings.ContainsRune(fanConsole.String(), 0x1b) {
			t.Fatalf("chunk=%d conptyOutputWriter console leaked ESC while cutting: %q", chunk, fanConsole.String())
		}
		if strings.ContainsRune(fanTee.String(), 0x1b) {
			t.Fatalf("chunk=%d conptyOutputWriter tee leaked ESC: %q", chunk, fanTee.String())
		}
	}
}

func vtFilterFuzzSeeds() [][]byte {
	return [][]byte{
		[]byte("\x1b[?25l\x1b[2J\x1b[K\x1b[H\x1b[5A\x1b[?1049hready\r\n"),
		[]byte("\x1b[32mok\x1b[0m \x1b[1;31merr\x1b[0m \x1b[38;5;208mwarn"),
		[]byte("\x1b[11m\x1b[12m\x1b[58;5;1m\x1b[256m\x1b[?31m\x1b[38;5m\x1b[48;2;1;2m"),
		[]byte("\x1b]0;title\x07\x1b]52;c;YWJj\x1b\\\x1b[6n\x1b[c\x1b[>0c\x1bP+q544e\x1b\\\x1b_Gi=1;AAAA\x1b\\ok"),
		[]byte("\x1b^private\x1b\\\x1bXstart\x1b\\\x1bc\x1b7\x1b8\x1b=\x1b>ok\n"),
		[]byte("utf8 \xd0\x9b \xc3\xa9 \xf0\x9f\x90\xb0 \x1b[32mcolor"),
		[]byte("cut\x1b[38;5;"),
		[]byte("a\x1b]0;unterminated\nb\x1b[12\nc"),
		[]byte("x\x1b[31\x18y\x1b]0;t\x1az\x1bPd\x1b\x18w"),
	}
}

func FuzzVTFilterStripAll(f *testing.F) {
	for _, s := range vtFilterFuzzSeeds() {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		input := string(data)
		single := runVTFilter(input, false, 0)
		if strings.ContainsRune(single, 0x1b) {
			t.Fatalf("FuzzVTFilterStripAll leaked ESC in %q (input=%q)", single, input)
		}
		for _, chunk := range []int{1, 2, 3} {
			if got := runVTFilter(input, false, chunk); got != single {
				t.Fatalf("FuzzVTFilterStripAll chunk=%d mismatch: got %q, want %q (input=%q)", chunk, got, single, input)
			}
		}
		if len(data) > 1 {
			if got := runVTFilterSplits(data, false, []int{len(data) / 2}); got != single {
				t.Fatalf("FuzzVTFilterStripAll mid-split mismatch: got %q, want %q (input=%q)", got, single, input)
			}
			multi := buildMultiCutOffsets(len(data), data)
			if got := runVTFilterSplits(data, false, multi); got != single {
				t.Fatalf("FuzzVTFilterStripAll multi-cut mismatch: got %q, want %q (input=%q)", got, single, input)
			}
		}
	})
}

func FuzzVTFilterTTYSGR(f *testing.F) {
	for _, s := range vtFilterFuzzSeeds() {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		input := string(data)
		single := runVTFilter(input, true, 0)
		verifyOnlySafeSGR(t, single, data)
		for _, chunk := range []int{1, 2, 3} {
			if got := runVTFilter(input, true, chunk); got != single {
				t.Fatalf("FuzzVTFilterTTYSGR chunk=%d mismatch: got %q, want %q (input=%q)", chunk, got, single, input)
			}
		}
		if len(data) > 1 {
			if got := runVTFilterSplits(data, true, []int{len(data) / 2}); got != single {
				t.Fatalf("FuzzVTFilterTTYSGR mid-split mismatch: got %q, want %q (input=%q)", got, single, input)
			}
			multi := buildMultiCutOffsets(len(data), data)
			if got := runVTFilterSplits(data, true, multi); got != single {
				t.Fatalf("FuzzVTFilterTTYSGR multi-cut mismatch: got %q, want %q (input=%q)", got, single, input)
			}
		}
	})
}

func FuzzConPTYOutputWriterRedactsPlantedSecret(f *testing.F) {
	const plantedSecret = "sk_planted_secret_9f8e7d6c"

	f.Add([]byte("\x1b[32mprefix "), []byte("\x1b[?25l"), []byte("\x1b[0m\n"), []byte{1, 2, 3, 5, 7})
	f.Add([]byte("\x1b]0;title\x07"), []byte("\x1b[K"), []byte("\x1b[?1049h"), []byte{2, 4, 1, 9, 13})
	f.Add([]byte("\x1b^private\x1b\\"), []byte("\x1bXstart\x1b\\"), []byte("\x1bc\x1b7\x1b8\x1b=\x1b>"), []byte{1, 1, 2, 17})
	f.Add([]byte("\x1b[11m\x1b[58;5;1m"), []byte("\x1b[2K"), []byte("\x1b[38;5;208mopen"), []byte{3, 6, 11})
	f.Add([]byte("line1\x1b[3;1H"), []byte("\x1b7"), []byte("\x1b[1A\x1b[2K\n"), []byte{5, 1, 8, 2})

	f.Fuzz(func(t *testing.T, before, mid, after, chunkPattern []byte) {
		keployLog.SetRedactor(vtOrderTestRedactor{
			secrets: []string{plantedSecret},
		})
		defer keployLog.SetRedactor(nil)

		// Exercise three placements of the planted secret in one stream:
		//  1. Interleaved directly with fuzzed bytes (before / mid / after).
		//  2. Ground-state secret preceded by CAN + newline so an unclosed
		//     escape in `before` cannot trivially swallow the token.
		//  3. Secret split mid-token by stripped escapes (private CSI, PM, SOS,
		//     bare 2-byte ESC) inside an active SGR sequence.
		payload := make([]byte, 0, len(before)+len(mid)+len(after)+len(plantedSecret)*3+64)
		payload = append(payload, before...)
		payload = append(payload, plantedSecret[:10]...)
		payload = append(payload, mid...)
		payload = append(payload, plantedSecret[10:]...)
		payload = append(payload, 0x18, '\n')
		payload = append(payload, plantedSecret...)
		payload = append(payload, '\n')
		payload = append(payload, "\x1b[32m"...)
		payload = append(payload, plantedSecret[:8]...)
		payload = append(payload, "\x1b[?25l"...)
		payload = append(payload, plantedSecret[8:16]...)
		payload = append(payload, "\x1b^private\x1b\\\x1bXstart\x1b\\\x1b7"...)
		payload = append(payload, plantedSecret[16:]...)
		payload = append(payload, '\n')
		payload = append(payload, after...)

		var consoleBuf, teeBuf bytes.Buffer
		w := newConPTYOutputWriter(&consoleBuf, &teeBuf, true)
		offsets := buildMultiCutOffsets(len(payload), chunkPattern)
		prev := 0
		for _, off := range offsets {
			_, _ = w.Write(payload[prev:off])
			prev = off
		}
		if prev < len(payload) {
			_, _ = w.Write(payload[prev:])
		}
		_ = w.Flush()

		gotConsole := consoleBuf.String()
		gotTee := teeBuf.String()

		if strings.Contains(gotConsole, plantedSecret) {
			t.Fatalf("console sink leaked planted secret: console=%q payload=%q", gotConsole, payload)
		}
		if strings.Contains(gotTee, plantedSecret) {
			t.Fatalf("tee sink leaked planted secret: tee=%q payload=%q", gotTee, payload)
		}
		if strings.ContainsRune(gotTee, 0x1b) {
			t.Fatalf("tee sink leaked ESC byte: tee=%q payload=%q", gotTee, payload)
		}
		verifyOnlySafeSGR(t, gotConsole, payload)
	})
}
