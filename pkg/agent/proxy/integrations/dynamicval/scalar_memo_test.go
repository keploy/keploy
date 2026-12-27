package dynamicval

import (
	"fmt"
	"testing"
	"time"
)

func TestScalarTokenMemo_CapAndClockParity(t *testing.T) {
	memo := NewScalarTokenMemo()
	got := NewKnownSet()
	want := NewKnownSet()

	// Feed 257+ distinct values plus repeats, upper/lower case, surrounding
	// spaces, dates, compact calendar dates, and values seen first as request
	// then as answer (and vice versa).
	specials := []string{
		"", "   ", "gzip", "  gzip  ", "GZIP",
		"2026-12-27", "  2026-12-27  ", "20261227", "19990101",
		"Alice Smith", "  Alice Smith  ", "ALICE SMITH",
		"Bearer tokenvalue123456",
		"550e8400-e29b-41d4-a716-446655440000",
		"550e8400e29b41d4a716446655440000",
	}
	for i := 0; i < 300; i++ {
		v := fmt.Sprintf("distinct-header-val-%04d", i)
		if i%2 == 0 {
			memo.AddRequestScalarAndTokens(got, v)
			want.AddRequestScalarAndTokens(v)
		} else {
			memo.AddAnswerScalarAndTokens(got, v)
			want.AddAnswerScalarAndTokens(v)
		}
	}
	for _, s := range specials {
		memo.AddRequestScalarAndTokens(got, s)
		want.AddRequestScalarAndTokens(s)
		memo.AddAnswerScalarAndTokens(got, s)
		want.AddAnswerScalarAndTokens(s)
	}
	if memo.Len() != MaxScalarTokenMemoEntries {
		t.Fatalf("memo.Len() = %d, want cap %d", memo.Len(), MaxScalarTokenMemoEntries)
	}
	got.Freeze()
	want.Freeze()
	if !got.EqualFrozen(want) {
		t.Fatalf("memoized KnownSet diverged from unmemoized reference")
	}

	// Verify SetRecordedAt fallback parity when a compact calendar token is
	// already in the memo.
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	memoCal := NewScalarTokenMemo()
	prime := NewKnownSet()
	memoCal.AddAnswerScalarAndTokens(prime, "20261227")
	memoCal.AddAnswerScalarAndTokens(prime, "19990101")

	gotClock := NewKnownSet()
	gotClock.SetRecordedAt(recAt)
	wantClock := NewKnownSet()
	wantClock.SetRecordedAt(recAt)
	for _, v := range []string{"20261227", "19990101", "202612", "order-id-999999"} {
		memoCal.AddAnswerScalarAndTokens(gotClock, v)
		wantClock.AddAnswerScalarAndTokens(v)
	}
	gotClock.Freeze()
	wantClock.Freeze()
	if !gotClock.EqualFrozen(wantClock) {
		t.Fatalf("SetRecordedAt compact-calendar parity mismatch with memo")
	}
}
