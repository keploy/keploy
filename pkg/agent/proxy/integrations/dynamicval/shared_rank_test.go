package dynamicval

import (
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSharedRank_Table(t *testing.T) {
	tests := []struct {
		name          string
		candidates    []CandidateRank
		wantIndex     int
		wantFound     bool
		wantAmbiguous bool
	}{
		{
			name: "marked noise field equal wins over marked different",
			candidates: []CandidateRank{
				{RecordedIndex: 0, MarkedDifferentLeaves: 1, EqualLeaves: 2},
				{RecordedIndex: 1, MarkedDifferentLeaves: 0, MarkedEqualLeaves: 1, EqualLeaves: 2},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "marked noise field different still fits when sole candidate",
			candidates: []CandidateRank{
				{RecordedIndex: 0, Refused: false, MarkedDifferentLeaves: 2, EqualLeaves: 1},
			},
			wantIndex: 0,
			wantFound: true,
		},
		{
			name: "marked noise field unclear loses to marked equal as if unmarked",
			candidates: []CandidateRank{
				{RecordedIndex: 0, MarkedUnclearLeaves: 1, EqualLeaves: 2},
				{RecordedIndex: 1, MarkedUnclearLeaves: 0, MarkedEqualLeaves: 1, EqualLeaves: 2},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "marked noise field app-minted loses to marked equal as if unmarked",
			candidates: []CandidateRank{
				{RecordedIndex: 0, EqualLeaves: 2},
				{RecordedIndex: 1, MarkedEqualLeaves: 1, EqualLeaves: 2},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "marked time field matching clock distance beats marked wrong-clock candidate",
			candidates: []CandidateRank{
				{RecordedIndex: 0, MarkedDifferentLeaves: 1, WrongClockTimestamps: 1},
				{RecordedIndex: 1, MarkedSameClockDates: 1},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "marked time field matching clock distance beats unmarked candidate without clock match",
			candidates: []CandidateRank{
				{RecordedIndex: 0, EqualLeaves: 3},
				{RecordedIndex: 1, MarkedSameClockDates: 1, EqualLeaves: 3},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "same template embedded clock beats mostly different text",
			candidates: []CandidateRank{
				{RecordedIndex: 0, MostlyDifferentTextCount: 1, UnclearLeaves: 1},
				{RecordedIndex: 1, SameClockTemplateDates: 1},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "same template matching embedded clock beats same template wrong embedded clock",
			candidates: []CandidateRank{
				{RecordedIndex: 0, WrongClockTimestamps: 1},
				{RecordedIndex: 1, SameClockTemplateDates: 1},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "mostly different text ranks behind exact fit",
			candidates: []CandidateRank{
				{RecordedIndex: 0, MostlyDifferentTextCount: 1, EqualLeaves: 5},
				{RecordedIndex: 1, MostlyDifferentTextCount: 0, EqualLeaves: 1},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "mostly different text ranks behind app-minted fit",
			candidates: []CandidateRank{
				{RecordedIndex: 0, MostlyDifferentTextCount: 1, UnclearLeaves: 1},
				{RecordedIndex: 1, MostlyDifferentTextCount: 0, UnclearLeaves: 0},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "mostly different text ranks behind non-mostly-different unclear fit",
			candidates: []CandidateRank{
				{RecordedIndex: 0, MostlyDifferentTextCount: 1, UnclearLeaves: 1},
				{RecordedIndex: 1, MostlyDifferentTextCount: 0, UnclearLeaves: 2},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "inbound known date exact wins over clock shifted without ambiguity",
			candidates: []CandidateRank{
				{RecordedIndex: 0, SameClockDateMatches: 1, EqualLeaves: 2},
				{RecordedIndex: 1, InboundKnownDateExact: 1, EqualDateMatches: 1, EqualLeaves: 2},
			},
			wantIndex:     1,
			wantFound:     true,
			wantAmbiguous: false,
		},
		{
			name: "non-inbound equal date vs same-clock date yesterday-first keeps recorded order and flags ambiguity",
			candidates: []CandidateRank{
				{RecordedIndex: 0, SameClockDateMatches: 1, EqualLeaves: 2},
				{RecordedIndex: 1, EqualDateMatches: 1, EqualLeaves: 2},
			},
			wantIndex:     0,
			wantFound:     true,
			wantAmbiguous: true,
		},
		{
			name: "non-inbound equal date vs same-clock date today-first keeps recorded order and flags ambiguity",
			candidates: []CandidateRank{
				{RecordedIndex: 0, EqualDateMatches: 1, EqualLeaves: 2},
				{RecordedIndex: 1, SameClockDateMatches: 1, EqualLeaves: 2},
			},
			wantIndex:     0,
			wantFound:     true,
			wantAmbiguous: true,
		},
		{
			name: "two identical equal dates do not flag equal-vs-clock ambiguity",
			candidates: []CandidateRank{
				{RecordedIndex: 0, EqualDateMatches: 1, EqualLeaves: 2},
				{RecordedIndex: 1, EqualDateMatches: 1, EqualLeaves: 2},
			},
			wantIndex:     0,
			wantFound:     true,
			wantAmbiguous: false,
		},
		{
			name: "two unclear texts never ranked by closeness so recorded order wins",
			candidates: []CandidateRank{
				{RecordedIndex: 0, UnclearLeaves: 1, EqualLeaves: 1},
				{RecordedIndex: 1, UnclearLeaves: 1, EqualLeaves: 1},
			},
			wantIndex: 0,
			wantFound: true,
		},
		{
			name: "mapped recording wins first when it fits",
			candidates: []CandidateRank{
				{RecordedIndex: 0, MappedToOpenTest: false, EqualLeaves: 5},
				{RecordedIndex: 1, MappedToOpenTest: true, EqualLeaves: 1},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "mapped recording never overrules a refused candidate",
			candidates: []CandidateRank{
				{RecordedIndex: 0, MappedToOpenTest: true, Refused: true, EqualLeaves: 10},
				{RecordedIndex: 1, MappedToOpenTest: false, Refused: false, EqualLeaves: 1},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "unserved beats already-served even when served is mapped",
			candidates: []CandidateRank{
				{RecordedIndex: 0, AlreadyServed: true, MappedToOpenTest: true, OwnTest: true},
				{RecordedIndex: 1, AlreadyServed: false, MappedToOpenTest: false, OwnTest: false},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "own-test unserved beats other-test unserved",
			candidates: []CandidateRank{
				{RecordedIndex: 0, OwnTest: false, EqualLeaves: 4},
				{RecordedIndex: 1, OwnTest: true, EqualLeaves: 1},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "known-pair match beats fewer known-pair matches when earlier tiers tie",
			candidates: []CandidateRank{
				{RecordedIndex: 0, KnownPairMatches: 0, EqualLeaves: 5},
				{RecordedIndex: 1, KnownPairMatches: 1, EqualLeaves: 1},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "fewer differing marked values beats own-test owner and closer elapsed time",
			candidates: []CandidateRank{
				{RecordedIndex: 0, OwnTest: true, MappedToOpenTest: true, MarkedDifferentLeaves: 1, ElapsedDistance: 200 * time.Microsecond, EqualLeaves: 5},
				{RecordedIndex: 1, OwnTest: false, MappedToOpenTest: false, MarkedDifferentLeaves: 0, MarkedEqualLeaves: 1, ElapsedDistance: 25 * time.Millisecond, EqualLeaves: 5},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "cross-test elapsed distance under 1ms is equal so recorded order wins",
			candidates: []CandidateRank{
				{RecordedIndex: 0, OwnTest: false, OwnerTest: "test-a", ElapsedDistance: 800 * time.Microsecond, EqualLeaves: 2},
				{RecordedIndex: 1, OwnTest: false, OwnerTest: "test-b", ElapsedDistance: 200 * time.Microsecond, EqualLeaves: 2},
			},
			wantIndex: 0,
			wantFound: true,
		},
		{
			name: "cross-test elapsed distance 1ms or more prefers closer test",
			candidates: []CandidateRank{
				{RecordedIndex: 0, OwnTest: false, OwnerTest: "test-a", ElapsedDistance: 15 * time.Millisecond, EqualLeaves: 2},
				{RecordedIndex: 1, OwnTest: false, OwnerTest: "test-b", ElapsedDistance: 800 * time.Microsecond, EqualLeaves: 2},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "within same open test elapsed distance never overrides recorded order",
			candidates: []CandidateRank{
				{RecordedIndex: 0, OwnTest: true, ElapsedDistance: 15 * time.Millisecond, EqualLeaves: 2},
				{RecordedIndex: 1, OwnTest: true, ElapsedDistance: 800 * time.Microsecond, EqualLeaves: 2},
			},
			wantIndex: 0,
			wantFound: true,
		},
		{
			name: "missing vs differing ID counts as one difference each and falls through to owner",
			candidates: []CandidateRank{
				{RecordedIndex: 0, OwnTest: false, DifferingValues: 1, EqualLeaves: 3},
				{RecordedIndex: 1, OwnTest: true, DifferingValues: 1, EqualLeaves: 3},
			},
			wantIndex: 1,
			wantFound: true,
		},
		{
			name: "all candidates refused returns not found",
			candidates: []CandidateRank{
				{RecordedIndex: 0, Refused: true, MappedToOpenTest: true},
				{RecordedIndex: 1, Refused: true},
			},
			wantIndex: -1,
			wantFound: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := PickBestCandidate(tc.candidates)
			if got.Index != tc.wantIndex || got.Found != tc.wantFound || got.AmbiguousEqualVsClock != tc.wantAmbiguous {
				t.Fatalf("PickBestCandidate() = %+v, want {Index:%d Found:%v AmbiguousEqualVsClock:%v}",
					got, tc.wantIndex, tc.wantFound, tc.wantAmbiguous)
			}
		})
	}
}

func TestSharedRank_ObserveLeafMarkedAsUnmarked(t *testing.T) {
	// Marked field equal wins over marked field different; sole marked-different candidate still fits.
	var c0, c1 CandidateRank
	c0.RecordedIndex = 0
	c0.ObserveLeaf(LeafComparison{Equal: true})
	c0.ObserveLeaf(LeafComparison{Marked: true, Equal: false, Verdict: VerdictDifferent})

	c1.RecordedIndex = 1
	c1.ObserveLeaf(LeafComparison{Equal: true})
	c1.ObserveLeaf(LeafComparison{Marked: true, Equal: true})

	if c0.Refused {
		t.Fatalf("marked differing leaf must never refuse candidate")
	}
	res := PickBestCandidate([]CandidateRank{c0, c1})
	if !res.Found || res.Index != 1 {
		t.Fatalf("got %+v, want index 1 (marked equal beats marked different)", res)
	}

	sole := PickBestCandidate([]CandidateRank{c0})
	if !sole.Found || sole.Index != 0 {
		t.Fatalf("sole marked-different candidate must fit, got %+v", sole)
	}

	// Marked time field at right clock distance beats marked time field at wrong clock.
	var t0, t1 CandidateRank
	t0.RecordedIndex = 0
	t0.ObserveLeaf(LeafComparison{
		Marked:              true,
		Equal:               false,
		Verdict:             VerdictDifferent,
		IsDateOrTime:        true,
		WrongClockTimestamp: true,
	})
	t1.RecordedIndex = 1
	t1.ObserveLeaf(LeafComparison{
		Marked:            true,
		Equal:             false,
		Verdict:           VerdictAppMinted,
		Kind:              KindTimestamp,
		IsDateOrTime:      true,
		SameClockDistance: true,
	})
	resTime := PickBestCandidate([]CandidateRank{t0, t1})
	if !resTime.Found || resTime.Index != 1 {
		t.Fatalf("marked same-clock time must win, got %+v", resTime)
	}
}

func TestSharedRank_EmbeddedClockTextsReverseOrder(t *testing.T) {
	// Two recorded texts with embedded timestamps asked in reverse order.
	type rec struct {
		template string
		ts       string
	}
	recorded := []rec{
		{template: "billing-summary", ts: "2026-12-24T10:00:00Z"},
		{template: "security-audit", ts: "2026-12-24T10:00:00Z"},
	}
	liveCalls := []rec{
		{template: "security-audit", ts: "2026-12-25T10:00:00Z"},
		{template: "billing-summary", ts: "2026-12-25T10:00:00Z"},
	}
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	served := make([]bool, len(recorded))
	picked := make([]int, 0, len(liveCalls))
	for _, live := range liveCalls {
		cands := make([]CandidateRank, len(recorded))
		for i, r := range recorded {
			c := CandidateRank{
				RecordedIndex: i,
				AlreadyServed: served[i],
			}
			if r.template == live.template {
				sameClock := SameClockDistance(r.ts, live.ts, opts)
				c.ObserveLeaf(LeafComparison{
					Equal:               false,
					Verdict:             VerdictAppMinted,
					Reason:              ReasonSameTemplateDifferentEmbeddedDates,
					SameClockDistance:   sameClock,
					WrongClockTimestamp: !sameClock,
				})
			} else {
				c.ObserveLeaf(LeafComparison{
					Equal:   false,
					Verdict: VerdictUnclear,
					Reason:  ReasonMostlyDifferentText,
				})
			}
			cands[i] = c
		}
		res := PickBestCandidate(cands)
		if !res.Found {
			t.Fatalf("no candidate matched live %+v", live)
		}
		served[res.Index] = true
		picked = append(picked, res.Index)
	}

	if picked[0] != 1 || picked[1] != 0 {
		t.Fatalf("picked order = %v, want [1 0]", picked)
	}
}

func TestSharedRank_KindMeasuredNeverReorders(t *testing.T) {
	// 40 recordings with identical operation and varying duration_ms.
	// On replay, live call 0 coincides literally with recording #27's duration_ms.
	// KindMeasured must never cause recording #27 to reorder ahead of #0.
	const total = 40
	recDurations := make([]int, total)
	for i := 0; i < total; i++ {
		recDurations[i] = 10 + i
	}
	liveDurations := make([]int, total)
	for i := 0; i < total; i++ {
		liveDurations[i] = recDurations[(i+27)%total]
	}

	served := make([]bool, total)
	for step, liveDur := range liveDurations {
		cands := make([]CandidateRank, total)
		for i, recDur := range recDurations {
			c := CandidateRank{
				RecordedIndex: i,
				AlreadyServed: served[i],
			}
			c.ObserveLeaf(LeafComparison{Equal: true}) // "op": "sync"
			c.ObserveLeaf(LeafComparison{
				Equal:   recDur == liveDur,
				Verdict: VerdictAppMinted,
				Kind:    KindMeasured,
			})
			cands[i] = c
		}
		res := PickBestCandidate(cands)
		if !res.Found || res.Index != step {
			t.Fatalf("step %d (live duration_ms=%d): got %+v, want index %d", step, liveDur, res, step)
		}
		served[res.Index] = true
	}
}

func TestSharedRank_EqualVsClockFullReplay(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	opts := Options{FieldName: "date", RecordedAt: recAt, Now: now}

	runReplay := func(recorded, live []string, inboundDates map[string]bool) ([]string, []bool) {
		served := make([]bool, len(recorded))
		picked := make([]string, 0, len(live))
		ambig := make([]bool, 0, len(live))
		for _, lv := range live {
			cands := make([]CandidateRank, len(recorded))
			for i, rv := range recorded {
				c := CandidateRank{
					RecordedIndex: i,
					AlreadyServed: served[i],
				}
				c.ObserveLeaf(LeafComparison{Equal: true}) // non-date equal field
				if rv == lv {
					c.Literal = true
					c.ObserveLeaf(LeafComparison{
						Equal:            true,
						IsDateOrTime:     true,
						InboundKnownDate: inboundDates[lv],
					})
				} else if SameClockDistance(rv, lv, opts) {
					c.ObserveLeaf(LeafComparison{
						Equal:             false,
						Verdict:           VerdictAppMinted,
						Kind:              KindTimestamp,
						IsDateOrTime:      true,
						SameClockDistance: true,
					})
				} else {
					c.ObserveLeaf(LeafComparison{
						Equal:               false,
						Verdict:             VerdictDifferent,
						IsDateOrTime:        true,
						WrongClockTimestamp: true,
					})
				}
				cands[i] = c
			}
			res := PickBestCandidate(cands)
			if !res.Found {
				t.Fatalf("no candidate matched live date %q", lv)
			}
			served[res.Index] = true
			picked = append(picked, recorded[res.Index])
			ambig = append(ambig, res.AmbiguousEqualVsClock)
		}
		return picked, ambig
	}

	// Non-inbound moving dates in [yesterday, today] order: recorded order wins + ambiguous on overlap.
	picked, ambig := runReplay(
		[]string{"2026-12-23", "2026-12-24"},
		[]string{"2026-12-24", "2026-12-25"},
		nil,
	)
	if picked[0] != "2026-12-23" || picked[1] != "2026-12-24" {
		t.Fatalf("non-inbound [yesterday,today]: got %v, want [2026-12-23 2026-12-24]", picked)
	}
	if !ambig[0] || ambig[1] {
		t.Fatalf("non-inbound [yesterday,today] ambiguity = %v, want [true false]", ambig)
	}

	// Non-inbound in [today, yesterday] order asking for 2026-12-24 first: recorded order wins + ambiguous.
	picked2, ambig2 := runReplay(
		[]string{"2026-12-24", "2026-12-23"},
		[]string{"2026-12-24", "2026-12-25"},
		nil,
	)
	if picked2[0] != "2026-12-24" || !ambig2[0] {
		t.Fatalf("non-inbound [today,yesterday]: got picked=%v ambig=%v, want 2026-12-24 with ambig=true", picked2, ambig2)
	}

	// Inbound known date 2026-12-24: exact date wins over clock-shifted without ambiguity.
	picked3, ambig3 := runReplay(
		[]string{"2026-12-23", "2026-12-24"},
		[]string{"2026-12-24", "2026-12-23"},
		map[string]bool{"2026-12-24": true, "2026-12-23": true},
	)
	if picked3[0] != "2026-12-24" || picked3[1] != "2026-12-23" {
		t.Fatalf("inbound known dates: got %v, want [2026-12-24 2026-12-23]", picked3)
	}
	if ambig3[0] || ambig3[1] {
		t.Fatalf("inbound known dates must not flag ambiguity, got %v", ambig3)
	}

	// Full 7-day ascending loop (D-6..D recorded -> D-5..D+1 live) with Literal: true
	// on every exact-match recording: all 7 calls must serve in order 0..6, with
	// AmbiguousEqualVsClock=true on the 6 overlapping days (D-5..D) and false on D+1.
	recorded7 := []string{
		"2026-12-18",
		"2026-12-19",
		"2026-12-20",
		"2026-12-21",
		"2026-12-22",
		"2026-12-23",
		"2026-12-24",
	}
	live7 := []string{
		"2026-12-19",
		"2026-12-20",
		"2026-12-21",
		"2026-12-22",
		"2026-12-23",
		"2026-12-24",
		"2026-12-25",
	}
	picked7, ambig7 := runReplay(recorded7, live7, nil)
	for i := range recorded7 {
		if picked7[i] != recorded7[i] {
			t.Fatalf("7-day ascending loop step %d: got %q, want %q (all=%v)", i, picked7[i], recorded7[i], picked7)
		}
		wantAmbig := i < len(recorded7)-1
		if ambig7[i] != wantAmbig {
			t.Fatalf("7-day ascending loop step %d: AmbiguousEqualVsClock=%v, want %v", i, ambig7[i], wantAmbig)
		}
	}
}

func TestSharedRank_RepeatingTexts200Writes(t *testing.T) {
	simulate := func(recorded, live []string, threshold int) (picked []int, swaps int, finalMode TextOrderMode) {
		counts := make(map[string]int, len(recorded))
		for _, s := range recorded {
			counts[s]++
		}
		state := NewRepeatingTextState(threshold)
		served := make([]bool, len(recorded))
		picked = make([]int, len(live))

		for step, lv := range live {
			mode := state.Mode()
			cands := make([]CandidateRank, len(recorded))
			for i, rv := range recorded {
				eq := rv == lv
				c := CandidateRank{
					RecordedIndex:       i,
					AlreadyServed:       served[i],
					TextMode:            mode,
					ExactTextEqual:      eq,
					TextOccurrenceCount: counts[rv],
				}
				if eq {
					c.ObserveLeaf(LeafComparison{Equal: true})
				} else {
					c.ObserveLeaf(LeafComparison{
						Equal:   false,
						Verdict: VerdictUnclear,
						Reason:  ReasonMostlyDifferentText,
					})
				}
				cands[i] = c
			}
			res := PickBestCandidate(cands)
			if !res.Found {
				t.Fatalf("step %d: expected fitting candidate", step)
			}
			served[res.Index] = true
			picked[step] = res.Index
			if res.Index != step {
				swaps++
			}
			state.ObserveServe(recorded[res.Index] == lv)
		}
		return picked, swaps, state.Mode()
	}

	t.Run("unique fixed texts asked out of order prefer exact equal", func(t *testing.T) {
		recorded := []string{
			"dispatch invoice batch alpha",
			"dispatch invoice batch beta",
			"dispatch invoice batch gamma",
		}
		live := []string{
			"dispatch invoice batch gamma",
			"dispatch invoice batch alpha",
			"dispatch invoice batch beta",
		}
		picked, _, mode := simulate(recorded, live, 1)
		want := []int{2, 0, 1}
		for i := range want {
			if picked[i] != want[i] {
				t.Fatalf("picked = %v, want %v", picked, want)
			}
		}
		if mode != TextOrderUniqueEqualFirst {
			t.Fatalf("mode = %v, want %v", mode, TextOrderUniqueEqualFirst)
		}
	})

	for _, threshold := range []int{1, 2} {
		t.Run(fmt.Sprintf("200 writes new texts per run with recording 57 coincidence threshold=%d", threshold), func(t *testing.T) {
			const n = 200
			recorded := make([]string, n)
			live := make([]string, n)
			for i := 0; i < n; i++ {
				recorded[i] = fmt.Sprintf("finished in %d ms (rec-%03d)", 100+i, i)
				live[i] = fmt.Sprintf("finished in %d ms (live-%03d)", 500+i, i)
			}
			// Recording #57 literally says "finished in 12 ms", and live write
			// right after threshold also happens to say "finished in 12 ms".
			recorded[57] = "finished in 12 ms"
			live[threshold] = "finished in 12 ms"

			picked, swaps, mode := simulate(recorded, live, threshold)
			if swaps != 0 {
				t.Fatalf("threshold=%d: got %d swaps (first mismatch at write %d -> rec %d), want 0 swaps",
					threshold, swaps, threshold, picked[threshold])
			}
			if mode != TextOrderRecordedOrder {
				t.Fatalf("threshold=%d: final mode = %v, want %v", threshold, mode, TextOrderRecordedOrder)
			}
		})
	}

	t.Run("200 writes with repeating texts in pool stay in recorded order from write 0", func(t *testing.T) {
		const n = 200
		recorded := make([]string, n)
		live := make([]string, n)
		for i := 0; i < n; i++ {
			recorded[i] = fmt.Sprintf("finished in %d ms", 10+(i%6))
			live[i] = fmt.Sprintf("finished in %d ms", 10+((i+2)%6))
		}
		// Write 0 live is "finished in 12 ms", which appears 33 times in recorded (including index 2 and 57).
		_, swaps, mode := simulate(recorded, live, 1)
		if swaps != 0 {
			t.Fatalf("repeating pool texts caused %d swaps, want 0", swaps)
		}
		if mode != TextOrderRecordedOrder {
			t.Fatalf("final mode = %v, want %v", mode, TextOrderRecordedOrder)
		}
	})

	t.Run("threshold 2 requires consecutive non-equal serves and latches until reset", func(t *testing.T) {
		st := NewRepeatingTextState(2)
		if st.Mode() != TextOrderUniqueEqualFirst {
			t.Fatalf("initial mode = %v, want unique_equal_first", st.Mode())
		}
		st.ObserveServe(false)
		if st.Mode() != TextOrderUniqueEqualFirst || st.ConsecutiveDifferentTextServes() != 1 {
			t.Fatalf("after 1 diff: mode=%v consec=%d", st.Mode(), st.ConsecutiveDifferentTextServes())
		}
		// Equal serve resets the consecutive streak.
		st.ObserveServe(true)
		if st.Mode() != TextOrderUniqueEqualFirst || st.ConsecutiveDifferentTextServes() != 0 {
			t.Fatalf("after equal reset: mode=%v consec=%d", st.Mode(), st.ConsecutiveDifferentTextServes())
		}
		// Two consecutive non-equal serves latch TextOrderRecordedOrder.
		st.ObserveServe(false)
		st.ObserveServe(false)
		if st.Mode() != TextOrderRecordedOrder {
			t.Fatalf("after 2 consecutive diffs: mode=%v, want recorded_order", st.Mode())
		}
		// Subsequent equal serve must stay latched in TextOrderRecordedOrder.
		st.ObserveServe(true)
		if st.Mode() != TextOrderRecordedOrder {
			t.Fatalf("must stay latched in recorded_order after equal serve, got %v", st.Mode())
		}
		st.Reset()
		if st.Mode() != TextOrderUniqueEqualFirst || st.ConsecutiveDifferentTextServes() != 0 {
			t.Fatalf("after Reset: mode=%v consec=%d", st.Mode(), st.ConsecutiveDifferentTextServes())
		}
	})
}

func TestSharedRank_RepeatingTextTrackerConcurrency(t *testing.T) {
	tracker := NewRepeatingTextTracker(2)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			testKey := fmt.Sprintf("test-%d", id%2)
			shape := fmt.Sprintf("POST /log/%d", id%3)
			for i := 0; i < 100; i++ {
				_ = tracker.Mode(testKey, shape)
				tracker.ObserveServe(testKey, shape, i%3 == 0)
			}
		}(g)
	}
	wg.Wait()

	if tracker.Mode("test-0", "POST /log/0") != TextOrderRecordedOrder {
		t.Fatalf("expected recorded_order after concurrent non-equal serves")
	}
	tracker.Reset("test-0", "POST /log/0")
	if tracker.Mode("test-0", "POST /log/0") != TextOrderUniqueEqualFirst {
		t.Fatalf("expected unique_equal_first after Reset")
	}
	tracker.ResetTest("test-1")
	if tracker.Mode("test-1", "POST /log/1") != TextOrderUniqueEqualFirst {
		t.Fatalf("expected unique_equal_first after ResetTest")
	}
	tracker.ResetAll()
	if tracker.Mode("test-0", "POST /log/2") != TextOrderUniqueEqualFirst {
		t.Fatalf("expected unique_equal_first after ResetAll")
	}
}

func TestSharedRank_OneDoorOverlappingMarkedBusinessField(t *testing.T) {
	// Red row from INBOX 22:48 / prbatch 20:47:
	// 10 overlapping requests of one kind, a business field (e.g. messages[].content)
	// marked on 10/10 recordings, and then on 7/10 recordings. Each live request
	// matches exactly one recording's business field value. Even when another
	// recording claims OwnTest=true with closer ElapsedDistance, fewest differing
	// values (marked fields included) must choose the exact recording: 10/10.
	for _, markedCount := range []int{10, 7} {
		t.Run(fmt.Sprintf("marked_%d_of_10", markedCount), func(t *testing.T) {
			const n = 10
			served := make([]bool, n)
			right := 0
			// Ask in reverse order so wrong owner/time would pick index 0..9 instead of 9..0.
			for step := 0; step < n; step++ {
				liveVal := n - 1 - step
				cands := make([]CandidateRank, n)
				for i := 0; i < n; i++ {
					marked := i < markedCount
					c := CandidateRank{
						RecordedIndex:   i,
						AlreadyServed:   served[i],
						OwnTest:         i == step, // deliberately wrong owner
						ElapsedDistance: time.Duration(i+1) * time.Millisecond,
					}
					c.ObserveLeaf(LeafComparison{Equal: true}) // common endpoint/op
					// New-every-run request ID differs in all recordings equally.
					c.ObserveLeaf(LeafComparison{
						Equal:   false,
						Verdict: VerdictAppMinted,
						Kind:    KindUUID,
					})
					// Business field: exact on recording i == liveVal, differing on others.
					// Under one-door, a field marked on >=1 recording of the kind is excused
					// from refusal for all recordings of the kind, while still counting as a
					// differing value when not equal.
					if i == liveVal {
						c.ObserveLeaf(LeafComparison{Marked: marked, Equal: true})
					} else {
						c.ObserveLeaf(LeafComparison{Marked: true, Equal: false, Verdict: VerdictDifferent})
					}
					cands[i] = c
				}
				res := PickBestCandidate(cands)
				if !res.Found {
					t.Fatalf("step %d: expected candidate, got none", step)
				}
				served[res.Index] = true
				if res.Index == liveVal {
					right++
				}
			}
			if right != n {
				t.Fatalf("marked %d/10: got %d/%d right, want %d/%d", markedCount, right, n, n, n)
			}
		})
	}
}

func TestSharedRank_StrictWeakOrdering(t *testing.T) {
	pool := []CandidateRank{
		{RecordedIndex: 0, Refused: true, MappedToOpenTest: true},
		{RecordedIndex: 1, AlreadyServed: true, MappedToOpenTest: true},
		{RecordedIndex: 2, MappedToOpenTest: true, OwnTest: true, EqualLeaves: 1},
		{RecordedIndex: 3, OwnTest: true, InboundKnownDateExact: 1, EqualDateMatches: 1},
		{RecordedIndex: 4, MarkedDifferentLeaves: 1, EqualLeaves: 4},
		{RecordedIndex: 5, MostlyDifferentTextCount: 1, UnclearLeaves: 1},
		{RecordedIndex: 6, UnclearLeaves: 1, KnownPairMatches: 1},
		{RecordedIndex: 7, DifferingValues: 1, OwnTest: true},
		{RecordedIndex: 8, DifferingValues: 2, OwnTest: true},
		{RecordedIndex: 9, OwnTest: true, ElapsedDistance: 400 * time.Microsecond},
		{RecordedIndex: 10, OwnTest: true, ElapsedDistance: 950 * time.Microsecond},
		{RecordedIndex: 11, OwnTest: true, ElapsedDistance: time.Millisecond},
		{RecordedIndex: 12, OwnTest: true, ElapsedDistance: 5 * time.Millisecond},
		{RecordedIndex: 13, KnownPairMatches: 2},
		{RecordedIndex: 14, SameClockDateMatches: 1},
		{RecordedIndex: 15, EqualDateMatches: 1},
		{RecordedIndex: 16, SameClockTemplateDates: 1},
		{RecordedIndex: 17, WrongClockTimestamps: 1},
		{RecordedIndex: 18, EqualLeaves: 3},
		{RecordedIndex: 19, MarkedEqualLeaves: 3},
		{RecordedIndex: 20, TextMode: TextOrderUniqueEqualFirst, ExactTextEqual: true, TextOccurrenceCount: 1},
		{RecordedIndex: 21, TextMode: TextOrderUniqueEqualFirst, ExactTextEqual: true, TextOccurrenceCount: 3},
		{RecordedIndex: 22, TextMode: TextOrderRecordedOrder, ExactTextEqual: true, TextOccurrenceCount: 1},
	}

	for i, a := range pool {
		if c := CompareCandidateRank(a, a); c != 0 {
			t.Fatalf("reflexivity violated at %d: %d", i, c)
		}
		for j, b := range pool {
			ab := CompareCandidateRank(a, b)
			ba := CompareCandidateRank(b, a)
			if ab != -ba {
				t.Fatalf("antisymmetry violated for (%d,%d): %d vs %d", i, j, ab, ba)
			}
			for k, c := range pool {
				bc := CompareCandidateRank(b, c)
				ac := CompareCandidateRank(a, c)
				if ab < 0 && bc < 0 && !(ac < 0) {
					t.Fatalf("transitivity violated for (%d,%d,%d): ab=%d bc=%d ac=%d", i, j, k, ab, bc, ac)
				}
				if ab == 0 && bc == 0 && ac != 0 {
					t.Fatalf("equivalence transitivity violated for (%d,%d,%d)", i, j, k)
				}
			}
		}
	}
}

func TestSharedRank_ZeroAllocs(t *testing.T) {
	a := CandidateRank{RecordedIndex: 0, SameClockDateMatches: 1, EqualLeaves: 4}
	b := CandidateRank{RecordedIndex: 1, EqualDateMatches: 1, EqualLeaves: 4}
	cands := []CandidateRank{
		{RecordedIndex: 0, MostlyDifferentTextCount: 1, UnclearLeaves: 1},
		{RecordedIndex: 1, MarkedDifferentLeaves: 1, EqualLeaves: 3},
		{RecordedIndex: 2, SameClockDateMatches: 1, EqualLeaves: 4},
		{RecordedIndex: 3, EqualDateMatches: 1, EqualLeaves: 4},
	}

	if allocs := testing.AllocsPerRun(100, func() {
		_ = CompareCandidateRank(a, b)
	}); allocs != 0 {
		t.Fatalf("CompareCandidateRank allocs = %v, want 0", allocs)
	}

	if allocs := testing.AllocsPerRun(100, func() {
		_ = PickBestCandidate(cands)
	}); allocs != 0 {
		t.Fatalf("PickBestCandidate allocs = %v, want 0", allocs)
	}

	if allocs := testing.AllocsPerRun(100, func() {
		_ = IsAmbiguousEqualVsClock(a, b)
	}); allocs != 0 {
		t.Fatalf("IsAmbiguousEqualVsClock allocs = %v, want 0", allocs)
	}

	var r CandidateRank
	obs := LeafComparison{
		Marked:            true,
		Equal:             false,
		Verdict:           VerdictAppMinted,
		Kind:              KindTimestamp,
		IsDateOrTime:      true,
		SameClockDistance: true,
	}
	if allocs := testing.AllocsPerRun(100, func() {
		r = CandidateRank{}
		r.ObserveLeaf(obs)
	}); allocs != 0 {
		t.Fatalf("ObserveLeaf allocs = %v, want 0", allocs)
	}
}

func BenchmarkCompareCandidateRank(b *testing.B) {
	a := CandidateRank{
		OwnTest:              true,
		KnownPairMatches:     2,
		SameClockDateMatches: 1,
		EqualLeaves:          6,
		MarkedEqualLeaves:    1,
		RecordedIndex:        12,
	}
	other := CandidateRank{
		OwnTest:           true,
		KnownPairMatches:  2,
		EqualDateMatches:  1,
		EqualLeaves:       6,
		MarkedEqualLeaves: 1,
		RecordedIndex:     27,
	}
	b.ReportAllocs()
	var sink int
	for i := 0; i < b.N; i++ {
		sink += CompareCandidateRank(a, other)
	}
	if sink == 1<<62 {
		b.Fatal("unreachable")
	}
}

func BenchmarkPickBestCandidate(b *testing.B) {
	for _, size := range []int{16, 200} {
		b.Run(fmt.Sprintf("n=%d", size), func(b *testing.B) {
			cands := make([]CandidateRank, size)
			for i := range cands {
				cands[i] = CandidateRank{
					OwnTest:       true,
					EqualLeaves:   4,
					RecordedIndex: i,
				}
			}
			cands[size/2].SameClockDateMatches = 1
			cands[size-1].EqualDateMatches = 1

			b.ReportAllocs()
			b.ResetTimer()
			var sink int
			for i := 0; i < b.N; i++ {
				res := PickBestCandidate(cands)
				sink += res.Index
			}
			if sink == 1<<62 {
				b.Fatal("unreachable")
			}
		})
	}
}

func TestSharedRank_CanonicalEmbeddedDateReasonString(t *testing.T) {
	const want = "same template with different embedded dates"
	if ReasonSameTemplateDifferentEmbeddedDates != want {
		t.Fatalf("ReasonSameTemplateDifferentEmbeddedDates = %q, want %q", ReasonSameTemplateDifferentEmbeddedDates, want)
	}
	const wantMostly = "mostly different text"
	if ReasonMostlyDifferentText != wantMostly {
		t.Fatalf("ReasonMostlyDifferentText = %q, want %q", ReasonMostlyDifferentText, wantMostly)
	}
}

func TestSharedRank_MetadataDiffAerospikeCASAndZooKeeper(t *testing.T) {
	// Aerospike CAS: same bins, gen 3 (recorded OK) vs gen 4 (recorded gen error).
	// Live write sends gen 4 with a dynamic timestamp bin (so neither is Literal).
	// Candidate 1 (MetadataDiff=0) must beat Candidate 0 (MetadataDiff=1).
	cands := []CandidateRank{
		{
			RecordedIndex: 0,
			OwnTest:       true,
			EqualLeaves:   3,
			MetadataDiff:  1, // gen 3 != gen 4
		},
		{
			RecordedIndex: 1,
			OwnTest:       true,
			EqualLeaves:   3,
			MetadataDiff:  0, // gen 4 == gen 4
		},
	}
	res := PickBestCandidate(cands)
	if !res.Found || res.Index != 1 {
		t.Fatalf("Aerospike CAS generation tie-break: got %+v, want index 1 (gen 4)", res)
	}

	// ZooKeeper version/TTL tie-break: MetadataDiff=0 beats MetadataDiff=1 even
	// when the differing-metadata candidate claims OwnTest=true.
	zkCands := []CandidateRank{
		{
			RecordedIndex: 0,
			OwnTest:       true,
			EqualLeaves:   4,
			MetadataDiff:  1, // version/TTL differs
		},
		{
			RecordedIndex: 1,
			OwnTest:       false,
			EqualLeaves:   4,
			MetadataDiff:  0, // version/TTL exact
		},
	}
	zkRes := PickBestCandidate(zkCands)
	if !zkRes.Found || zkRes.Index != 1 {
		t.Fatalf("ZooKeeper metadata tie-break: got %+v, want index 1", zkRes)
	}
}

func TestSharedRank_LiteralMatchFirst(t *testing.T) {
	// Non-date exact literal match beats an otherwise-tied non-literal match.
	res := PickBestCandidate([]CandidateRank{
		{
			RecordedIndex: 0,
			OwnTest:       true,
			Literal:       false,
			EqualLeaves:   5,
		},
		{
			RecordedIndex: 1,
			OwnTest:       true,
			Literal:       true,
			EqualLeaves:   5,
		},
	})
	if !res.Found || res.Index != 1 {
		t.Fatalf("non-date Literal match should beat tied non-literal match, got %+v", res)
	}

	// Literal match (0 diffs) beats a mapped/own-test candidate with a non-literal difference.
	resDiff := PickBestCandidate([]CandidateRank{
		{
			RecordedIndex:    0,
			Literal:          false,
			MappedToOpenTest: true,
			OwnTest:          true,
			DifferingValues:  1,
			KnownPairMatches: 2,
			EqualLeaves:      5,
		},
		{
			RecordedIndex: 1,
			Literal:       true,
			EqualLeaves:   5,
		},
	})
	if !resDiff.Found || resDiff.Index != 1 {
		t.Fatalf("0-diff Literal match should beat differing candidate via Tier 1, got %+v", resDiff)
	}

	// Inbound-known-date Literal match beats tied non-literal match.
	resInbound := PickBestCandidate([]CandidateRank{
		{
			RecordedIndex:         0,
			OwnTest:               true,
			InboundKnownDateExact: 1,
			EqualDateMatches:      1,
			EqualLeaves:           3,
			Literal:               false,
		},
		{
			RecordedIndex:         1,
			OwnTest:               true,
			InboundKnownDateExact: 1,
			EqualDateMatches:      1,
			EqualLeaves:           3,
			Literal:               true,
		},
	})
	if !resInbound.Found || resInbound.Index != 1 {
		t.Fatalf("inbound-known-date Literal match should beat tied non-literal, got %+v", resInbound)
	}

	// Refused literal never wins.
	resRefused := PickBestCandidate([]CandidateRank{
		{RecordedIndex: 0, Literal: true, Refused: true},
		{RecordedIndex: 1, Literal: false, EqualLeaves: 1},
	})
	if !resRefused.Found || resRefused.Index != 1 {
		t.Fatalf("Refused literal must not win, got %+v", resRefused)
	}

	// AlreadyServed literal never beats unserved fitting candidate.
	resServed := PickBestCandidate([]CandidateRank{
		{RecordedIndex: 0, Literal: true, AlreadyServed: true},
		{RecordedIndex: 1, Literal: false, AlreadyServed: false, EqualLeaves: 1},
	})
	if !resServed.Found || resServed.Index != 1 {
		t.Fatalf("AlreadyServed literal must not beat unserved candidate, got %+v", resServed)
	}
}

func TestSharedRank_Heartbeat50BackgroundJitterUnusedFirst(t *testing.T) {
	// 50 background POST /heartbeat {"ts": now} calls outside any test with
	// random 1..5ms jitter. Even when an already-served candidate happens to
	// have smaller elapsed distance (1ms vs 5ms), unserved (!AlreadyServed)
	// must ALWAYS win so no recording repeats.
	const n = 50
	rng := rand.New(rand.NewSource(20261225))
	served := make([]bool, n)
	picked := make([]int, 0, n)

	for step := 0; step < n; step++ {
		cands := make([]CandidateRank, n)
		for i := 0; i < n; i++ {
			jitter := time.Duration(1+rng.Intn(5)) * time.Millisecond
			if served[i] {
				// Deliberately give served recordings tighter clock jitter (1ms).
				jitter = time.Millisecond
			}
			c := CandidateRank{
				RecordedIndex:   i,
				AlreadyServed:   served[i],
				OwnTest:         false,
				ElapsedDistance: jitter,
			}
			c.ObserveLeaf(LeafComparison{Equal: true}) // POST /heartbeat
			c.ObserveLeaf(LeafComparison{
				Equal:             false,
				Verdict:           VerdictAppMinted,
				Kind:              KindTimestamp,
				IsDateOrTime:      true,
				SameClockDistance: true,
			})
			cands[i] = c
		}
		// Give unserved candidates equal 1ms-bucket timing only if desired, or
		// check that NO already-served index is ever chosen again regardless of jitter.
		res := PickBestCandidate(cands)
		if !res.Found {
			t.Fatalf("heartbeat %d: expected candidate", step)
		}
		if served[res.Index] {
			t.Fatalf("heartbeat %d: re-served already-served recording %d despite unserved candidates available", step, res.Index)
		}
		served[res.Index] = true
		picked = append(picked, res.Index)
	}

	if len(picked) != n {
		t.Fatalf("served %d heartbeats, want %d", len(picked), n)
	}
}

func TestSharedRank_FixedDayFromEarlierAnswerNeverPicksMovedDay(t *testing.T) {
	// GET /reports?day=2026-12-24 recorded on 2026-12-24 alongside
	// GET /reports?day=2026-12-23, replayed on 2026-12-25.
	// 2026-12-24 came from an earlier DB answer (known date) or inbound request.
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	t.Run("known_from_earlier_db_answer_blocks_clock_shift_even_if_marked", func(t *testing.T) {
		opts := Options{
			FieldName:   "day",
			RecordedAt:  recAt,
			Now:         now,
			IsKnownDate: func(v string) bool { return v == "2026-12-24" },
		}
		recorded := []string{"2026-12-23", "2026-12-24"}
		liveDay := "2026-12-24"
		cands := make([]CandidateRank, len(recorded))
		for i, rv := range recorded {
			c := CandidateRank{RecordedIndex: i}
			c.ObserveLeaf(LeafComparison{Equal: true}) // GET /reports
			if rv == liveDay {
				c.Literal = true
				c.ObserveLeaf(LeafComparison{Marked: true, Equal: true, IsDateOrTime: true})
			} else {
				sameClock := SameClockDistance(rv, liveDay, opts)
				c.ObserveLeaf(LeafComparison{
					Marked:              true,
					Equal:               false,
					Verdict:             VerdictDifferent,
					IsDateOrTime:        true,
					SameClockDistance:   sameClock,
					WrongClockTimestamp: !sameClock,
				})
			}
			cands[i] = c
		}
		res := PickBestCandidate(cands)
		if !res.Found || res.Index != 1 {
			t.Fatalf("fixed day from earlier answer picked %+v (day=%s), want index 1 (2026-12-24)", res, recorded[res.Index])
		}
	})

	t.Run("inbound_known_date_beats_moved_date_when_both_fit", func(t *testing.T) {
		// Even when both reach ranking (23rd at index 0 with SameClockDateMatches=1,
		// 24th at index 1 with InboundKnownDateExact=1), 24th MUST win.
		cands := []CandidateRank{
			{RecordedIndex: 0, SameClockDateMatches: 1, EqualLeaves: 2},
			{RecordedIndex: 1, InboundKnownDateExact: 1, EqualDateMatches: 1, EqualLeaves: 2},
		}
		res := PickBestCandidate(cands)
		if !res.Found || res.Index != 1 {
			t.Fatalf("inbound fixed day picked %+v, want index 1 (2026-12-24)", res)
		}
	})

	t.Run("equal_date_never_loses_to_moved_date_at_same_tier", func(t *testing.T) {
		// EqualDateMatches stands level with SameClockDateMatches (never behind it).
		c0 := CandidateRank{RecordedIndex: 0, EqualDateMatches: 1, EqualLeaves: 2}
		c1 := CandidateRank{RecordedIndex: 1, SameClockDateMatches: 1, EqualLeaves: 2}
		if cmp := CompareCandidateRank(c0, c1); cmp >= 0 {
			t.Fatalf("equal date at index 0 lost to moved date at index 1: cmp=%d", cmp)
		}
	})
}

func TestSharedRank_OneDoorMixed17Marked3Unmarked(t *testing.T) {
	// One-door ranking rule: 17 marked fields + 3 unmarked fields.
	// Differing marked fields count in diff count -> owner -> <1ms elapsed -> recorded order.
	buildRank := func(recIdx int, markedDiffs int, ownTest bool, elapsed time.Duration) CandidateRank {
		r := CandidateRank{
			RecordedIndex:   recIdx,
			OwnTest:         ownTest,
			ElapsedDistance: elapsed,
		}
		// 3 unmarked equal fields.
		for i := 0; i < 3; i++ {
			r.ObserveLeaf(LeafComparison{Marked: false, Equal: true})
		}
		// 17 marked fields: markedDiffs differ, remainder equal.
		for i := 0; i < 17; i++ {
			if i < markedDiffs {
				r.ObserveLeaf(LeafComparison{Marked: true, Equal: false, Verdict: VerdictDifferent})
			} else {
				r.ObserveLeaf(LeafComparison{Marked: true, Equal: true})
			}
		}
		return r
	}

	// 1. Fewer differing marked fields (1 vs 2) beats OwnTest=true and tighter elapsed time.
	r1 := PickBestCandidate([]CandidateRank{
		buildRank(0, 2, true, 100*time.Microsecond),
		buildRank(1, 1, false, 20*time.Millisecond),
	})
	if !r1.Found || r1.Index != 1 {
		t.Fatalf("fewer marked diffs must beat owner/elapsed: got %+v, want index 1", r1)
	}

	// 2. Tied differing marked fields (1 vs 1) -> OwnTest=true beats OwnTest=false.
	r2 := PickBestCandidate([]CandidateRank{
		buildRank(0, 1, false, 100*time.Microsecond),
		buildRank(1, 1, true, 15*time.Millisecond),
	})
	if !r2.Found || r2.Index != 1 {
		t.Fatalf("owner must break tied diff count: got %+v, want index 1", r2)
	}

	// 3. Within the same open test (OwnTest=true), elapsed distance never
	//    overrides recorded order.
	r3SameTest := PickBestCandidate([]CandidateRank{
		buildRank(0, 1, true, 4*time.Millisecond),
		buildRank(1, 1, true, 700*time.Microsecond),
	})
	if !r3SameTest.Found || r3SameTest.Index != 0 {
		t.Fatalf("within same test recorded order must win over elapsed distance: got %+v, want index 0", r3SameTest)
	}

	// 4. Across different tests (OwnTest=false), elapsed distance <1ms vs >=1ms
	//    picks the closer test, while both <1ms tie to recorded order.
	r4a := buildRank(0, 1, false, 4*time.Millisecond)
	r4a.OwnerTest = "test-far"
	r4b := buildRank(1, 1, false, 700*time.Microsecond)
	r4b.OwnerTest = "test-near"
	r4 := PickBestCandidate([]CandidateRank{r4a, r4b})
	if !r4.Found || r4.Index != 1 {
		t.Fatalf("cross-test closer elapsed bucket must win: got %+v, want index 1", r4)
	}

	r5a := buildRank(0, 1, false, 900*time.Microsecond)
	r5a.OwnerTest = "test-a"
	r5b := buildRank(1, 1, false, 200*time.Microsecond)
	r5b.OwnerTest = "test-b"
	r5 := PickBestCandidate([]CandidateRank{r5a, r5b})
	if !r5.Found || r5.Index != 0 {
		t.Fatalf("cross-test both <1ms must tie and fall back to recorded order: got %+v, want index 0", r5)
	}
}

func TestSharedRank_FieldMaskKindKeyGraphQLSQLRedis(t *testing.T) {
	// GraphQL: POST /graphql with CreateOrder vs GetUser must have distinct kind keys.
	// A noise mark on variables.id for CreateOrder must NOT excuse variables.id
	// on GetUser(7) against recorded GetUser(3).
	masks := NewFieldMaskUnion()
	createOrderKind := FieldMaskKindKey("http", "POST /graphql", "CreateOrder")
	getUserKind := FieldMaskKindKey("http", "POST /graphql", "GetUser")
	if createOrderKind == getUserKind {
		t.Fatalf("expected distinct GraphQL kind keys, both were %q", createOrderKind)
	}

	masks.Add(createOrderKind, "variables.id")
	if !masks.IsMarked(createOrderKind, "variables.id") {
		t.Fatal("expected variables.id marked for CreateOrder")
	}
	if masks.IsMarked(getUserKind, "variables.id") {
		t.Fatal("variables.id mark from CreateOrder must NOT leak to GetUser")
	}

	// Simulate live GetUser(7) compared against recorded GetUser(3):
	// variables.id is unmarked for GetUser, so VerdictDifferent MUST refuse.
	var getUserCand CandidateRank
	getUserCand.RecordedIndex = 0
	getUserCand.ObserveLeaf(LeafComparison{Equal: true}) // operationName = GetUser
	getUserCand.ObserveLeaf(LeafComparison{
		Marked:  masks.IsMarked(getUserKind, "variables.id"),
		Equal:   false,
		Verdict: VerdictDifferent,
	})
	if !getUserCand.Refused {
		t.Fatal("GetUser(7) vs GetUser(3) must be refused when mark belonged only to CreateOrder")
	}
	if res := PickBestCandidate([]CandidateRank{getUserCand}); res.Found {
		t.Fatalf("expected no fitting candidate for GetUser(7) vs GetUser(3), got %+v", res)
	}

	// SQL shapes and Redis commands are also isolated by FieldMaskKindKey.
	sqlInsert := FieldMaskKindKey("postgres", "orders", "INSERT INTO orders (id, total) VALUES ($1, $2)")
	sqlSelect := FieldMaskKindKey("postgres", "orders", "SELECT * FROM orders WHERE id = $1")
	masks.Add(sqlInsert, "param.1")
	if masks.IsMarked(sqlSelect, "param.1") {
		t.Fatal("SQL INSERT mark must not leak to SQL SELECT")
	}

	redisSet := FieldMaskKindKey("redis", "", "SET")
	redisGet := FieldMaskKindKey("redis", "", "GET")
	masks.Add(redisSet, "arg.2")
	if masks.IsMarked(redisGet, "arg.2") {
		t.Fatal("Redis SET mark must not leak to Redis GET")
	}
}

func TestSharedRank_OrderedCommonWordsAndStrictWeakOrderingExtended(t *testing.T) {
	// Pre-computed OrderedCommonWords breaks unclear multi-word text ties.
	live := "summarize quarterly revenue metrics for north america region in detail"
	recFar := "completely unrelated diagnostic dump about kernel memory allocator"
	recNear := "summarize quarterly revenue metrics for europe region in detail"

	farCount := RankOrderedCommonWordCount(recFar, live)
	nearCount := RankOrderedCommonWordCount(recNear, live)
	if nearCount <= farCount {
		t.Fatalf("RankOrderedCommonWordCount near=%d <= far=%d", nearCount, farCount)
	}

	var c0, c1 CandidateRank
	c0.RecordedIndex = 0
	c0.ObserveLeaf(LeafComparison{
		Equal:              false,
		Verdict:            VerdictUnclear,
		Reason:             ReasonMostlyDifferentText,
		OrderedCommonWords: farCount,
	})
	c1.RecordedIndex = 1
	c1.ObserveLeaf(LeafComparison{
		Equal:              false,
		Verdict:            VerdictUnclear,
		Reason:             ReasonMostlyDifferentText,
		OrderedCommonWords: nearCount,
	})
	res := PickBestCandidate([]CandidateRank{c0, c1})
	if !res.Found || res.Index != 1 {
		t.Fatalf("higher OrderedCommonWords should break unclear text tie, got %+v", res)
	}

	// Verify strict weak ordering across Literal, MetadataDiff, and OrderedCommonWords.
	pool := []CandidateRank{
		{RecordedIndex: 0, Refused: true, Literal: true},
		{RecordedIndex: 1, AlreadyServed: true, Literal: true},
		{RecordedIndex: 2, Literal: true, MetadataDiff: 0},
		{RecordedIndex: 3, Literal: false, MetadataDiff: 0, EqualLeaves: 2},
		{RecordedIndex: 4, Literal: false, MetadataDiff: 1, EqualLeaves: 2},
		{RecordedIndex: 5, Literal: false, MetadataDiff: 2, EqualLeaves: 2},
		{RecordedIndex: 6, UnclearLeaves: 1, OrderedCommonWords: 12},
		{RecordedIndex: 7, UnclearLeaves: 1, OrderedCommonWords: 4},
		{RecordedIndex: 8, UnclearLeaves: 1, OrderedCommonWords: 0},
		{RecordedIndex: 9, TextMode: TextOrderRecordedOrder, Literal: true, OrderedCommonWords: 50},
		{RecordedIndex: 10, TextMode: TextOrderRecordedOrder, Literal: false, OrderedCommonWords: 1},
		{RecordedIndex: 11, OwnTest: true, SameClockDateMatches: 1, Literal: false, EqualLeaves: 2},
		{RecordedIndex: 12, OwnTest: true, EqualDateMatches: 1, Literal: true, EqualLeaves: 2},
		{RecordedIndex: 13, OwnTest: true, InboundKnownDateExact: 1, EqualDateMatches: 1, Literal: true, EqualLeaves: 2},
	}
	for i, a := range pool {
		if c := CompareCandidateRank(a, a); c != 0 {
			t.Fatalf("reflexivity violated at %d: %d", i, c)
		}
		for j, b := range pool {
			ab := CompareCandidateRank(a, b)
			ba := CompareCandidateRank(b, a)
			if ab != -ba {
				t.Fatalf("antisymmetry violated for (%d,%d): %d vs %d", i, j, ab, ba)
			}
			for k, c := range pool {
				bc := CompareCandidateRank(b, c)
				ac := CompareCandidateRank(a, c)
				if ab < 0 && bc < 0 && !(ac < 0) {
					t.Fatalf("transitivity violated for (%d,%d,%d): ab=%d bc=%d ac=%d", i, j, k, ab, bc, ac)
				}
			}
		}
	}
}

func BenchmarkSharedRankWholeMatch2000x1024Words(b *testing.B) {
	const (
		numCandidates = 2000
		numWords      = 1024
	)
	makePrompt := func(seed int) string {
		var sb strings.Builder
		sb.Grow(numWords * 8)
		for w := 0; w < numWords; w++ {
			if w > 0 {
				sb.WriteByte(' ')
			}
			if w%16 == 0 {
				fmt.Fprintf(&sb, "tok%d", seed+w)
			} else {
				fmt.Fprintf(&sb, "word%d", w%128)
			}
		}
		return sb.String()
	}

	recorded := make([]string, numCandidates)
	for i := 0; i < numCandidates; i++ {
		recorded[i] = makePrompt(i * 7)
	}
	live := makePrompt(1337 * 7)
	cands := make([]CandidateRank, numCandidates)

	b.ReportAllocs()
	b.ResetTimer()
	var sink int
	for iter := 0; iter < b.N; iter++ {
		liveIdx := NewWordOverlapIndex(live)
		for i := 0; i < numCandidates; i++ {
			common := liveIdx.OrderedCommonWords(recorded[i])
			c := CandidateRank{
				RecordedIndex: i,
				OwnTest:       true,
			}
			c.ObserveLeaf(LeafComparison{
				Equal:              false,
				Verdict:            VerdictUnclear,
				Reason:             ReasonMostlyDifferentText,
				OrderedCommonWords: common,
			})
			cands[i] = c
		}
		res := PickBestCandidate(cands)
		sink += res.Index
	}
	if sink == 1<<62 {
		b.Fatal("unreachable")
	}
}

func TestSharedRank_WordOverlapIndexExactMultiLaneZeroAllocs(t *testing.T) {
	// Build two 140-word texts crossing multiple 64-bit lanes and verify exact
	// match against a naive O(N*M) DP LCS oracle, plus zero allocs per call.
	var sbA, sbB strings.Builder
	wordsA := make([]string, 0, 140)
	wordsB := make([]string, 0, 140)
	for i := 0; i < 140; i++ {
		wa := fmt.Sprintf("w%d", i%37)
		if i%5 == 0 {
			wa = fmt.Sprintf("onlya%d", i)
		}
		wordsA = append(wordsA, wa)
		if i > 0 {
			sbA.WriteByte(' ')
		}
		sbA.WriteString(wa)

		wb := fmt.Sprintf("w%d", (i+3)%37)
		if i%7 == 0 {
			wb = fmt.Sprintf("onlyb%d", i)
		}
		wordsB = append(wordsB, wb)
		if i > 0 {
			sbB.WriteByte(' ')
		}
		sbB.WriteString(wb)
	}

	// Naive DP LCS oracle.
	dp := make([][]int, len(wordsA)+1)
	for i := range dp {
		dp[i] = make([]int, len(wordsB)+1)
	}
	for i := 1; i <= len(wordsA); i++ {
		for j := 1; j <= len(wordsB); j++ {
			if wordsA[i-1] == wordsB[j-1] {
				dp[i][j] = dp[i-1][j-1] + 1
			} else if dp[i-1][j] >= dp[i][j-1] {
				dp[i][j] = dp[i-1][j]
			} else {
				dp[i][j] = dp[i][j-1]
			}
		}
	}
	want := dp[len(wordsA)][len(wordsB)]

	recStr := sbA.String()
	liveStr := sbB.String()
	idx := NewWordOverlapIndex(liveStr)
	got := idx.OrderedCommonWords(recStr)
	if got != want {
		t.Fatalf("WordOverlapIndex.OrderedCommonWords() = %d, want DP oracle %d", got, want)
	}
	if got2 := RankOrderedCommonWordCount(recStr, liveStr); got2 != want {
		t.Fatalf("RankOrderedCommonWordCount() = %d, want DP oracle %d", got2, want)
	}

	if allocs := testing.AllocsPerRun(50, func() {
		_ = idx.OrderedCommonWords(recStr)
	}); allocs != 0 {
		t.Fatalf("WordOverlapIndex.OrderedCommonWords allocs = %v, want 0", allocs)
	}
}

func TestSharedRank_SameTest2000CallsHalfAndDoubleSpeed(t *testing.T) {
	// One test with 2,000 equal-looking calls (Kafka/SQS/Pulsar style) recorded
	// 10ms apart, replayed at half speed (0.5x -> 20ms apart) and double speed
	// (2.0x -> 5ms apart). Elapsed distance decides only WHICH test a recording
	// comes from, never which of several recordings of the same test: all
	// 2,000/2,000 must serve in exact recorded order (0 swaps).
	const total = 2000
	const recStep = 10 * time.Millisecond

	absDur := func(d time.Duration) time.Duration {
		if d < 0 {
			return -d
		}
		return d
	}

	type scenario struct {
		name      string
		liveStep  time.Duration
		ownTest   bool
		ownerTest string
	}
	scenarios := []scenario{
		{name: "open_test_half_speed_0.5x", liveStep: 20 * time.Millisecond, ownTest: true, ownerTest: "test-1"},
		{name: "open_test_double_speed_2.0x", liveStep: 5 * time.Millisecond, ownTest: true, ownerTest: "test-1"},
		{name: "foreign_same_test_half_speed_0.5x", liveStep: 20 * time.Millisecond, ownTest: false, ownerTest: "test-kafka-1"},
		{name: "foreign_same_test_double_speed_2.0x", liveStep: 5 * time.Millisecond, ownTest: false, ownerTest: "test-kafka-1"},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			served := make([]bool, total)
			cands := make([]CandidateRank, total)
			swaps := 0

			for step := 0; step < total; step++ {
				liveElapsed := time.Duration(step) * sc.liveStep
				for i := 0; i < total; i++ {
					recElapsed := time.Duration(i) * recStep
					cands[i] = CandidateRank{
						RecordedIndex:   i,
						AlreadyServed:   served[i],
						OwnTest:         sc.ownTest,
						OwnerTest:       sc.ownerTest,
						ElapsedDistance: absDur(liveElapsed - recElapsed),
						EqualLeaves:     3,
					}
				}
				res := PickBestCandidate(cands)
				if !res.Found {
					t.Fatalf("step %d: expected candidate, got none", step)
				}
				if res.Index != step {
					swaps++
					if swaps == 1 {
						t.Fatalf("step %d: got index %d, want exact recorded order %d", step, res.Index, step)
					}
				}
				served[res.Index] = true
			}
			if swaps != 0 {
				t.Fatalf("%s: got %d swaps across %d calls, want 0", sc.name, swaps, total)
			}
		})
	}

	t.Run("cross_test_tie_picks_closer_test_and_preserves_recorded_order_within_it", func(t *testing.T) {
		// Two different foreign tests with identical field fit:
		// test-far has calls at 20ms and 25ms; test-near has call 0 at 50ms and
		// call 1 at 2ms. Elapsed distance chooses WHICH test (test-near wins at
		// min 2ms < 20ms), and within test-near recorded order chooses index 0.
		cands := []CandidateRank{
			{RecordedIndex: 0, OwnTest: false, OwnerTest: "test-far", ElapsedDistance: 20 * time.Millisecond, EqualLeaves: 3},
			{RecordedIndex: 1, OwnTest: false, OwnerTest: "test-near", ElapsedDistance: 50 * time.Millisecond, EqualLeaves: 3},
			{RecordedIndex: 2, OwnTest: false, OwnerTest: "test-near", ElapsedDistance: 2 * time.Millisecond, EqualLeaves: 3},
			{RecordedIndex: 3, OwnTest: false, OwnerTest: "test-far", ElapsedDistance: 25 * time.Millisecond, EqualLeaves: 3},
		}
		res := PickBestCandidate(cands)
		if !res.Found || res.Index != 1 {
			t.Fatalf("cross-test tie: got %+v, want index 1 (earliest recording of closer test-near)", res)
		}
	})

	t.Run("strict_weak_ordering_across_open_and_foreign_tests_with_elapsed", func(t *testing.T) {
		pool := []CandidateRank{
			{RecordedIndex: 0, MappedToOpenTest: true, OwnTest: true, OwnerTest: "open", ElapsedDistance: 50 * time.Millisecond, EqualLeaves: 2},
			{RecordedIndex: 1, MappedToOpenTest: true, OwnTest: true, OwnerTest: "open", ElapsedDistance: 100 * time.Microsecond, EqualLeaves: 2},
			{RecordedIndex: 2, OwnTest: true, OwnerTest: "open", ElapsedDistance: 50 * time.Millisecond, EqualLeaves: 2},
			{RecordedIndex: 3, OwnTest: true, OwnerTest: "open", ElapsedDistance: 100 * time.Microsecond, EqualLeaves: 2},
			{RecordedIndex: 4, OwnTest: false, OwnerTest: "test-a", ElapsedDistance: 50 * time.Millisecond, EqualLeaves: 2},
			{RecordedIndex: 5, OwnTest: false, OwnerTest: "test-a", ElapsedDistance: 5 * time.Millisecond, EqualLeaves: 2},
			{RecordedIndex: 6, OwnTest: false, OwnerTest: "test-b", ElapsedDistance: 20 * time.Millisecond, EqualLeaves: 2},
			{RecordedIndex: 7, OwnTest: false, OwnerTest: "test-b", ElapsedDistance: 400 * time.Microsecond, EqualLeaves: 2},
			{RecordedIndex: 8, OwnTest: false, OwnerTest: "", ElapsedDistance: 900 * time.Microsecond, EqualLeaves: 2},
		}
		for i, a := range pool {
			if c := CompareCandidateRank(a, a); c != 0 {
				t.Fatalf("reflexivity violated at %d: %d", i, c)
			}
			for j, b := range pool {
				ab := CompareCandidateRank(a, b)
				ba := CompareCandidateRank(b, a)
				if ab != -ba {
					t.Fatalf("antisymmetry violated for (%d,%d): %d vs %d", i, j, ab, ba)
				}
				for k, c := range pool {
					bc := CompareCandidateRank(b, c)
					ac := CompareCandidateRank(a, c)
					if ab < 0 && bc < 0 && !(ac < 0) {
						t.Fatalf("transitivity violated for (%d,%d,%d): ab=%d bc=%d ac=%d", i, j, k, ab, bc, ac)
					}
					if ab == 0 && bc == 0 && ac != 0 {
						t.Fatalf("equivalence transitivity violated for (%d,%d,%d)", i, j, k)
					}
				}
			}
		}
	})
}

func TestSharedRank_ForeignLiteralNeverBeatsOwnTestMovedDate(t *testing.T) {
	// A foreign-test Literal=true candidate (OwnTest=false) must NEVER beat an
	// open-test OwnTest=true candidate with SameClockDateMatches=1.
	cands := []CandidateRank{
		{
			RecordedIndex:        0,
			OwnTest:              true,
			SameClockDateMatches: 1,
			EqualLeaves:          2,
			Literal:              false,
		},
		{
			RecordedIndex:    1,
			OwnTest:          false,
			OwnerTest:        "other-test",
			EqualDateMatches: 1,
			EqualLeaves:      2,
			Literal:          true,
		},
	}
	res := PickBestCandidate(cands)
	if !res.Found || res.Index != 0 {
		t.Fatalf("foreign Literal must not beat OwnTest SameClockDateMatches: got %+v, want index 0", res)
	}

	// Same check with MappedToOpenTest=true and non-date Literal foreign candidate.
	candsMapped := []CandidateRank{
		{
			RecordedIndex:        0,
			MappedToOpenTest:     true,
			OwnTest:              true,
			SameClockDateMatches: 1,
			EqualLeaves:          2,
			Literal:              false,
		},
		{
			RecordedIndex: 1,
			OwnTest:       false,
			OwnerTest:     "other-test",
			EqualLeaves:   2,
			Literal:       true,
		},
	}
	resMapped := PickBestCandidate(candsMapped)
	if !resMapped.Found || resMapped.Index != 0 {
		t.Fatalf("foreign Literal must not beat MappedToOpenTest candidate: got %+v, want index 0", resMapped)
	}
}

func TestSharedRank_BackgroundPollNoOpenTestRecordedOrder(t *testing.T) {
	// Background polls with no open test (OwnTest=false, OwnerTest="") and
	// varying ElapsedDistance must serve in exact recorded order r1, r2, r3
	// rather than reordering by closest elapsed distance.
	served := make([]bool, 3)
	elapsed := []time.Duration{
		25 * time.Millisecond,
		8 * time.Millisecond,
		1 * time.Millisecond,
	}
	for step := 0; step < 3; step++ {
		cands := make([]CandidateRank, 3)
		for i := 0; i < 3; i++ {
			cands[i] = CandidateRank{
				RecordedIndex:   i,
				AlreadyServed:   served[i],
				OwnTest:         false,
				OwnerTest:       "",
				ElapsedDistance: elapsed[i],
				EqualLeaves:     2,
			}
		}
		res := PickBestCandidate(cands)
		if !res.Found || res.Index != step {
			t.Fatalf("background poll step %d: got %+v, want exact recorded index %d", step, res, step)
		}
		served[res.Index] = true
	}
}
