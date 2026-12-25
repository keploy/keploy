package dynamicval

import (
	"fmt"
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
			name: "within one test elapsed distance never overrides recorded order",
			candidates: []CandidateRank{
				{RecordedIndex: 0, OwnTest: true, ElapsedDistance: 50 * time.Millisecond, EqualLeaves: 2},
				{RecordedIndex: 1, OwnTest: true, ElapsedDistance: 200 * time.Microsecond, EqualLeaves: 2},
			},
			wantIndex: 0,
			wantFound: true,
		},
		{
			name: "cross-test elapsed distance under 1ms is equal so recorded order wins",
			candidates: []CandidateRank{
				{RecordedIndex: 0, OwnTest: false, ElapsedDistance: 800 * time.Microsecond, EqualLeaves: 2},
				{RecordedIndex: 1, OwnTest: false, ElapsedDistance: 200 * time.Microsecond, EqualLeaves: 2},
			},
			wantIndex: 0,
			wantFound: true,
		},
		{
			name: "cross-test elapsed distance 1ms or more prefers closer foreign test",
			candidates: []CandidateRank{
				{RecordedIndex: 0, OwnTest: false, ElapsedDistance: 15 * time.Millisecond, EqualLeaves: 2},
				{RecordedIndex: 1, OwnTest: false, ElapsedDistance: 800 * time.Microsecond, EqualLeaves: 2},
			},
			wantIndex: 1,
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

func TestSharedRank_RepeatingTextKeepsOtherUnclearLeaves(t *testing.T) {
	// In repeating-text mode, only the repeating-text unclear leaf is excused;
	// another unrelated unclear leaf on candidate 0 must still lose to candidate 1.
	var c0, c1 CandidateRank
	c0.RecordedIndex = 0
	c0.TextMode = TextOrderRecordedOrder
	c0.ObserveLeaf(LeafComparison{Equal: false, Verdict: VerdictUnclear, Reason: ReasonMostlyDifferentText})
	c0.ObserveLeaf(LeafComparison{Equal: false, Verdict: VerdictUnclear, Reason: "other unclear field"})

	c1.RecordedIndex = 1
	c1.TextMode = TextOrderRecordedOrder
	c1.ObserveLeaf(LeafComparison{Equal: false, Verdict: VerdictUnclear, Reason: ReasonMostlyDifferentText})

	res := PickBestCandidate([]CandidateRank{c0, c1})
	if !res.Found || res.Index != 1 {
		t.Fatalf("candidate with extra non-text unclear leaf must lose even in repeating-text mode, got %+v", res)
	}
}

func TestSharedRank_SameTest2000CallsHalfAndDoubleSpeedFollowsRecordedOrder(t *testing.T) {
	// Red row: one test, 2,000 equal-looking calls, replayed at half speed (2x
	// elapsed) and at double speed (0.5x elapsed). Within one test, distance in
	// time must NEVER pick among recordings of the same test; recorded order
	// must win 2,000 of 2,000 calls at both speeds.
	const n = 2000
	for _, tc := range []struct {
		name      string
		speedMult float64
	}{
		{name: "half_speed", speedMult: 2.0},
		{name: "double_speed", speedMult: 0.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cands := make([]CandidateRank, n)
			for i := 0; i < n; i++ {
				cands[i] = CandidateRank{
					RecordedIndex: i,
					OwnTest:       true,
					EqualLeaves:   3,
				}
			}
			for call := 0; call < n; call++ {
				liveElapsed := time.Duration(float64(call)*tc.speedMult) * 5 * time.Millisecond
				for i := call; i < n; i++ {
					recElapsed := time.Duration(i) * 5 * time.Millisecond
					diff := liveElapsed - recElapsed
					if diff < 0 {
						diff = -diff
					}
					cands[i].ElapsedDistance = diff
				}
				res := PickBestCandidate(cands[call:])
				if !res.Found || res.Index != 0 {
					t.Fatalf("%s call %d: picked offset %d, want 0 (recorded index %d)", tc.name, call, res.Index, call)
				}
				cands[call].AlreadyServed = true
			}
		})
	}
}
