package dynamicval_test

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

func TestLargeBody_SharedPrefixWordCheck_And_RepeatedTokenScan(t *testing.T) {
	t.Run("shared_prefix_300k_no_word_hash_alloc_storm", func(t *testing.T) {
		pad := strings.Repeat("the same words. ", 18750) // ~300 KB
		rec := pad + "request 1 call 1"
		live := pad + "request 57 call 2"
		opts := dynamicval.Options{
			RecordedAt: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC),
		}
		// Warm once
		v, _, _ := dynamicval.MatchFieldValueVerdict("body.text", rec, live, opts)
		if v == dynamicval.VerdictDifferent {
			t.Fatalf("expected non-different verdict for 99.9%% shared-prefix 300KB text, got %v", v)
		}

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		const iters = 20
		t0 := time.Now()
		for i := 0; i < iters; i++ {
			v2, _, _ := dynamicval.MatchFieldValueVerdict("body.text", rec, live, opts)
			if v2 != v {
				t.Fatalf("verdict mismatch on iter %d: got %v want %v", i, v2, v)
			}
		}
		elapsed := time.Since(t0)
		runtime.ReadMemStats(&after)
		bytesPerCall := (after.TotalAlloc - before.TotalAlloc) / iters
		t.Logf("[300KB MatchFieldValueVerdict x%d] wall=%v perCall=%v allocPerCall=%.1f KiB",
			iters, elapsed, elapsed/iters, float64(bytesPerCall)/1024)
		if bytesPerCall > 128*1024 {
			t.Errorf("300KB MatchFieldValueVerdict allocated %.1f KiB/call (want <= 128 KiB/call)", float64(bytesPerCall)/1024)
		}

		// Correctness: >50% differing words in >4KB text still reports ReasonMostlyDifferentText.
		diffRec := strings.Repeat("alpha beta gamma delta ", 300) + "common tail words here"
		diffLive := strings.Repeat("one two three four ", 300) + "common tail words here"
		if vd, _, reason := dynamicval.MatchFieldValueVerdict("body.text", diffRec, diffLive, opts); vd != dynamicval.VerdictUnclear || reason != dynamicval.ReasonMostlyDifferentText {
			t.Fatalf("expected (VerdictUnclear, ReasonMostlyDifferentText) for mostly-differing >4KB text, got (%v, %q)", vd, reason)
		}
	})

	t.Run("repeated_2mb_known_set_scan_fast_and_exact", func(t *testing.T) {
		pad := strings.Repeat("the same words. ", 125000) // ~2 MB
		tailUUID := "4ad4c893-0f2f-489c-b272-d0e286192da0"
		body := `{"id":"` + tailUUID + `","text":"Dec note ` + pad + `Dec 29, 2026 request 99 call 1 token-tail-999999"}`

		const iters = 5
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		t0 := time.Now()
		for i := 0; i < iters; i++ {
			ks := dynamicval.NewKnownSet()
			ks.AddRequestTokensFromText(body)
			if !ks.InRecordedSet(tailUUID) {
				t.Fatalf("KnownSet missing UUID %q from 2MB body", tailUUID)
			}
			if !ks.InRecordedSet("token-tail-999999") {
				t.Fatalf("KnownSet missing tail token from 2MB body")
			}
		}
		elapsed := time.Since(t0)
		runtime.ReadMemStats(&after)
		perCall := elapsed / iters
		bytesPerCall := (after.TotalAlloc - before.TotalAlloc) / iters
		t.Logf("[2MB AddRequestTokensFromText x%d] wall=%v perCall=%v allocPerCall=%.1f KiB",
			iters, elapsed, perCall, float64(bytesPerCall)/1024)
		if perCall > 20*time.Millisecond {
			t.Errorf("2MB AddRequestTokensFromText took %v/call (want <= 20ms/call)", perCall)
		}
		if bytesPerCall > 256*1024 {
			t.Errorf("2MB AddRequestTokensFromText allocated %.1f KiB/call (want <= 256 KiB/call)", float64(bytesPerCall)/1024)
		}

		// Correctness: named month appearing earlier must not prevent multi-word
		// date span ("Dec 29, 2026") later in a >4KB body from being indexed.
		ksDate := dynamicval.NewKnownSet()
		ksDate.AddTokensFromText("Dec foo " + strings.Repeat("the same words. ", 400) + "Dec 29, 2026 tail-id-42")
		if !ksDate.Contains("Dec 29, 2026") {
			t.Fatalf("KnownSet missed multi-word date span after earlier bare month token in >4KB text")
		}
		if !ksDate.Contains("tail-id-42") {
			t.Fatalf("KnownSet missed tail token after date span in >4KB text")
		}
	})
}
