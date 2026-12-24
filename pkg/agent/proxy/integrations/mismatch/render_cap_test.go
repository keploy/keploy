package mismatch

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestWithRenderedRequestsRuneSafe4KiBCap(t *testing.T) {
	t.Run("under_and_exact_cap_unchanged", func(t *testing.T) {
		short := "GET /orders HTTP/1.1\nHost: api.example.com\n\n{\"ok\":true}"
		exact := strings.Repeat("a", MaxRenderedRequestBytes)
		rep := NewReport(ProtocolHTTP, "GET /orders").
			WithRenderedRequests(short, exact).
			Build()
		if rep.ClosestMockReq != short {
			t.Fatalf("short ClosestMockReq modified: got len=%d want len=%d", len(rep.ClosestMockReq), len(short))
		}
		if rep.ReceivedReq != exact {
			t.Fatalf("exact 4KiB ReceivedReq modified: got len=%d want len=%d", len(rep.ReceivedReq), len(exact))
		}
	})

	t.Run("oversized_ascii_capped_to_4KiB", func(t *testing.T) {
		if renderedTruncateSuffix != "...(truncated)" {
			t.Fatalf("renderedTruncateSuffix = %q, want %q", renderedTruncateSuffix, "...(truncated)")
		}
		for i := 0; i < len(renderedTruncateSuffix); i++ {
			if renderedTruncateSuffix[i] >= 0x80 {
				t.Fatalf("renderedTruncateSuffix contains non-ASCII byte 0x%02x at %d", renderedTruncateSuffix[i], i)
			}
		}
		bigMock := strings.Repeat("M", 64<<10)
		bigLive := strings.Repeat("L", MaxRenderedRequestBytes+1)
		rep := NewReport(ProtocolMongo, "find users").
			WithRenderedRequests(bigMock, bigLive).
			Build()
		for name, got := range map[string]string{
			"ClosestMockReq": rep.ClosestMockReq,
			"ReceivedReq":    rep.ReceivedReq,
		} {
			if len(got) > MaxRenderedRequestBytes {
				t.Fatalf("%s len = %d, exceeds %d", name, len(got), MaxRenderedRequestBytes)
			}
			if !strings.HasSuffix(got, "...(truncated)") {
				t.Fatalf("%s missing ASCII truncation suffix: %q", name, got[max(0, len(got)-32):])
			}
			if !utf8.ValidString(got) {
				t.Fatalf("%s is not valid UTF-8", name)
			}
		}
	})

	t.Run("multibyte_utf8_boundaries_never_split_rune", func(t *testing.T) {
		// Test 2-byte, 3-byte, and 4-byte UTF-8 runes straddling every byte
		// offset near the cutoff (MaxRenderedRequestBytes - len(suffix) = 4082).
		runes := []string{"é", "日", "🚀"}
		for _, r := range runes {
			for pad := 4076; pad <= 4086; pad++ {
				payload := strings.Repeat("x", pad) + strings.Repeat(r, 32)
				rep := NewReport(ProtocolGeneric, "call").
					WithRenderedRequests(payload, payload).
					Build()
				for _, got := range []string{rep.ClosestMockReq, rep.ReceivedReq} {
					if len(got) > MaxRenderedRequestBytes {
						t.Fatalf("rune=%q pad=%d: len=%d > %d", r, pad, len(got), MaxRenderedRequestBytes)
					}
					if !utf8.ValidString(got) {
						t.Fatalf("rune=%q pad=%d: split UTF-8 rune detected", r, pad)
					}
					if !strings.HasSuffix(got, renderedTruncateSuffix) {
						t.Fatalf("rune=%q pad=%d: missing truncation suffix", r, pad)
					}
					prefix := strings.TrimSuffix(got, renderedTruncateSuffix)
					if !strings.HasPrefix(payload, prefix) {
						t.Fatalf("rune=%q pad=%d: truncated prefix does not match original input", r, pad)
					}
				}
			}
		}
	})
}
