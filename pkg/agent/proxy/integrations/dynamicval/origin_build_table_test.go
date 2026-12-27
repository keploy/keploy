package dynamicval

import (
	"math/rand"
	"slices"
	"testing"
)

type refRespSpan struct {
	firstStart int64
	firstEnd   int64
}

type refOriginMaps struct {
	flags          map[uint64]uint8
	firstMockHash  map[uint64]uint64
	firstReqOrder  map[uint64]int64
	firstRespOrder map[uint64]refRespSpan
}

func newRefOriginMaps() *refOriginMaps {
	return &refOriginMaps{
		flags:          make(map[uint64]uint8),
		firstMockHash:  make(map[uint64]uint64),
		firstReqOrder:  make(map[uint64]int64),
		firstRespOrder: make(map[uint64]refRespSpan),
	}
}

func (r *refOriginMaps) addFlag(h uint64, bit uint8) {
	bit &= originSlotFlagMask
	if bit == 0 {
		return
	}
	r.flags[h] |= bit
}

func (r *refOriginMaps) recordReqOrder(h uint64, reqOrder int64) {
	r.flags[h] |= originBitRecorded
	if prev, ok := r.firstReqOrder[h]; !ok || reqOrder < prev {
		r.firstReqOrder[h] = reqOrder
	}
}

func (r *refOriginMaps) recordRespOrder(h uint64, extraFlags uint8, startOrd, respOrder int64) {
	r.flags[h] |= originBitRecorded | (extraFlags & originSlotFlagMask)
	if prev, ok := r.firstRespOrder[h]; !ok {
		r.firstRespOrder[h] = refRespSpan{firstStart: startOrd, firstEnd: respOrder}
	} else {
		if respOrder < prev.firstEnd {
			prev.firstEnd = respOrder
		}
		if startOrd > 0 && (prev.firstStart == 0 || startOrd < prev.firstStart) {
			prev.firstStart = startOrd
		}
		r.firstRespOrder[h] = prev
	}
}

func (r *refOriginMaps) recordLegacyMock(h uint64, mockName string, mh uint64) {
	r.flags[h] |= originBitRecorded
	if mockName == "" {
		r.flags[h] |= originBitLegacyShared
		return
	}
	if prev, ok := r.firstMockHash[h]; !ok {
		r.firstMockHash[h] = mh
	} else if prev != mh {
		r.flags[h] |= originBitLegacyShared
	}
}

func (r *refOriginMaps) pruneCompactCalDate(h uint64) (uint8, bool) {
	delete(r.firstMockHash, h)
	delete(r.firstReqOrder, h)
	delete(r.firstRespOrder, h)
	f, ok := r.flags[h]
	if !ok {
		return 0, false
	}
	if f&originBitInbound != 0 {
		r.flags[h] = originBitOutside | originBitInbound
	} else {
		delete(r.flags, h)
	}
	return f, true
}

func (r *refOriginMaps) isOutside(h uint64) bool {
	if r.flags[h]&originBitOutside != 0 {
		return true
	}
	span, hasResp := r.firstRespOrder[h]
	if !hasResp {
		return false
	}
	reqOrd, hasReq := r.firstReqOrder[h]
	return !hasReq || span.firstEnd < reqOrd
}

func (r *refOriginMaps) freeze() (outside, recorded, shared []uint64, respStarts []respStartEntry) {
	for h, f := range r.flags {
		if r.isOutside(h) {
			outside = append(outside, h)
		} else if span, hasResp := r.firstRespOrder[h]; hasResp && span.firstStart > 0 {
			respStarts = append(respStarts, respStartEntry{h: h, start: span.firstStart})
		}
		if f&originBitRecorded != 0 {
			recorded = append(recorded, h)
		}
		if f&originBitLegacyShared != 0 {
			shared = append(shared, h)
		}
	}
	slices.Sort(outside)
	slices.Sort(recorded)
	slices.Sort(shared)
	slices.SortFunc(respStarts, func(a, b respStartEntry) int {
		if a.h < b.h {
			return -1
		}
		if a.h > b.h {
			return 1
		}
		return 0
	})
	return outside, recorded, shared, respStarts
}

// TestOriginBuildTable_2000RandomSetsEqualReference verifies across 2,000
// seeded random sets (covering small sets, multi-run flushes, out-of-order
// timestamps, negative/zero orders, streaming spans, inbound flags, legacy
// mock-name sharing, and SetRecordedAt compact-calendar pruning) that
// originBuildTable produces the exact same hashes, flags, and earliest order
// positions as the legacy 4-map representation both before and after Freeze.
func TestOriginBuildTable_2000RandomSetsEqualReference(t *testing.T) {
	const totalSets = 2000
	for seed := int64(0); seed < totalSets; seed++ {
		rng := rand.New(rand.NewSource(100000 + seed))
		ref := newRefOriginMaps()
		var tbl originBuildTable

		// Mix small, medium, and cross-flush (>4096) sets so every path
		// (buffer growth, linear-probe collisions, run flush, k-way merge,
		// backward-shift delete, run tombstone prune) is exercised thoroughly.
		var universeSize, ops int
		switch {
		case seed%250 == 0:
			universeSize = 5200
			ops = 6200
		case seed%50 == 0:
			universeSize = 4200
			ops = 4800
		default:
			universeSize = 1 + rng.Intn(96)
			ops = 1 + rng.Intn(180)
		}

		// Build a key universe that includes 0 and deliberate low-bit collisions.
		universe := make([]uint64, universeSize)
		for i := range universe {
			switch i {
			case 0:
				universe[i] = 0
			case 1:
				universe[i] = 1 << 13
			case 2:
				universe[i] = 2 << 13
			default:
				universe[i] = rng.Uint64()
			}
		}

		randOrd := func() int64 {
			switch rng.Intn(6) {
			case 0:
				return 0
			case 1:
				return -int64(1 + rng.Intn(50))
			case 2:
				return int64(1 + rng.Intn(20))
			default:
				return minRecordedOrderNano + int64(rng.Intn(5000))*1_000_000
			}
		}

		for op := 0; op < ops; op++ {
			h := universe[rng.Intn(len(universe))]
			switch rng.Intn(10) {
			case 0, 1, 2:
				ord := randOrd()
				ref.recordReqOrder(h, ord)
				tbl.recordReqOrder(h, ord)
			case 3, 4, 5:
				respOrd := randOrd()
				startOrd := int64(0)
				if rng.Intn(3) == 0 {
					// Streaming span (startOrd != respOrd)
					startOrd = randOrd()
					if startOrd < 0 {
						startOrd = 0
					}
				} else if respOrd > 0 {
					startOrd = respOrd
				}
				var extra uint8
				if rng.Intn(5) == 0 {
					extra = originBitLegacyShared
				}
				ref.recordRespOrder(h, extra, startOrd, respOrd)
				tbl.recordRespOrder(h, extra, startOrd, respOrd)
			case 6:
				bits := []uint8{
					originBitRecorded,
					originBitOutside | originBitInbound,
					originBitOutside | originBitRecorded,
					originBitLegacyShared | originBitRecorded,
				}
				b := bits[rng.Intn(len(bits))]
				ref.addFlag(h, b)
				tbl.addFlag(h, b)
			case 7:
				names := []string{"", "m-a", "m-b", "m-c"}
				nm := names[rng.Intn(len(names))]
				var mh uint64
				if nm != "" {
					mh = hashStringASCIIFold(nm)
				}
				ref.recordLegacyMock(h, nm, mh)
				tbl.recordLegacyMock(h, nm, mh)
			case 8:
				rf, rok := ref.pruneCompactCalDate(h)
				gf, gok := tbl.pruneCompactCalDate(h)
				if rf != gf || rok != gok {
					t.Fatalf("seed=%d op=%d pruneCompactCalDate(%d): got (%d,%v) want (%d,%v)", seed, op, h, gf, gok, rf, rok)
				}
			case 9:
				// Mid-build lookup parity check
				gotE, gotOK := tbl.lookup(h)
				wantFlags, wantOK := ref.flags[h]
				if gotOK != wantOK {
					t.Fatalf("seed=%d op=%d lookup(%d) ok=%v want=%v", seed, op, h, gotOK, wantOK)
				}
				if gotOK {
					if gotE.flags != wantFlags {
						t.Fatalf("seed=%d op=%d flags(%d)=%d want=%d", seed, op, h, gotE.flags, wantFlags)
					}
					if gotE.isOutside() != ref.isOutside(h) {
						t.Fatalf("seed=%d op=%d isOutside(%d)=%v want=%v", seed, op, h, gotE.isOutside(), ref.isOutside(h))
					}
					wantReq, wantHasReq := ref.firstReqOrder[h]
					if gotE.hasReq != wantHasReq || (wantHasReq && gotE.firstReq != wantReq) {
						t.Fatalf("seed=%d op=%d firstReq(%d)=(%v,%d) want=(%v,%d)", seed, op, h, gotE.hasReq, gotE.firstReq, wantHasReq, wantReq)
					}
					wantResp, wantHasResp := ref.firstRespOrder[h]
					if gotE.hasResp != wantHasResp || (wantHasResp && (gotE.firstRespStart != wantResp.firstStart || gotE.firstRespEnd != wantResp.firstEnd)) {
						t.Fatalf("seed=%d op=%d firstResp(%d)=(%v,%d,%d) want=(%v,%d,%d)",
							seed, op, h, gotE.hasResp, gotE.firstRespStart, gotE.firstRespEnd,
							wantHasResp, wantResp.firstStart, wantResp.firstEnd)
					}
				}
			}
		}

		if gotLen, wantLen := tbl.distinctLen(), len(ref.flags); gotLen != wantLen {
			t.Fatalf("seed=%d distinctLen=%d want=%d", seed, gotLen, wantLen)
		}

		// Verify frozen output parity (hashes + first positions).
		wantOut, wantRec, wantShared, wantStarts := ref.freeze()
		gotOut, gotRec, gotShared, gotStarts := tbl.freezeInto()
		if !slices.Equal(gotOut, wantOut) {
			t.Fatalf("seed=%d outsideHashes mismatch: len got=%d want=%d", seed, len(gotOut), len(wantOut))
		}
		if !slices.Equal(gotRec, wantRec) {
			t.Fatalf("seed=%d recordHashes mismatch: len got=%d want=%d", seed, len(gotRec), len(wantRec))
		}
		if !slices.Equal(gotShared, wantShared) {
			t.Fatalf("seed=%d sharedHashes mismatch: len got=%d want=%d", seed, len(gotShared), len(wantShared))
		}
		if !slices.Equal(gotStarts, wantStarts) {
			t.Fatalf("seed=%d respStarts mismatch: len got=%d want=%d", seed, len(gotStarts), len(wantStarts))
		}
	}
}

// TestOriginBuildTable_CompactionTriggerPreservesExactParity forces >64 run
// flushes with repeated keys across runs so compactRuns executes and verifies
// bit-for-bit equality against refOriginMaps.
func TestOriginBuildTable_CompactionTriggerPreservesExactParity(t *testing.T) {
	ref := newRefOriginMaps()
	var tbl originBuildTable

	// 5,000 repeated keys inserted across 66 waves -> triggers >64 flushes and compactRuns().
	keys := make([]uint64, 5000)
	for i := range keys {
		keys[i] = uint64(i+1)*0x9e3779b97f4a7c15 ^ 0x55aa55aa
	}
	for wave := 0; wave < 66; wave++ {
		ord := minRecordedOrderNano + int64(66-wave)*1_000_000 // reversed timestamps!
		for j := 0; j < 4200; j++ {
			h := keys[(wave*313+j)%len(keys)]
			if (j+wave)%3 == 0 {
				ref.recordRespOrder(h, 0, ord, ord)
				tbl.recordRespOrder(h, 0, ord, ord)
			} else {
				ref.recordReqOrder(h, ord)
				tbl.recordReqOrder(h, ord)
			}
		}
	}
	if len(tbl.runs) >= originMaxRuns {
		t.Fatalf("expected compactRuns to keep len(runs) < %d, got %d", originMaxRuns, len(tbl.runs))
	}
	wantOut, wantRec, wantShared, wantStarts := ref.freeze()
	gotOut, gotRec, gotShared, gotStarts := tbl.freezeInto()
	if !slices.Equal(gotOut, wantOut) || !slices.Equal(gotRec, wantRec) ||
		!slices.Equal(gotShared, wantShared) || !slices.Equal(gotStarts, wantStarts) {
		t.Fatalf("compaction parity mismatch: out=%d/%d rec=%d/%d shared=%d/%d starts=%d/%d",
			len(gotOut), len(wantOut), len(gotRec), len(wantRec),
			len(gotShared), len(wantShared), len(gotStarts), len(wantStarts))
	}
}
