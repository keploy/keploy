package http

import (
	"fmt"
	"sync"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

type fakeCursorMockDB struct {
	integrations.MockMemDb
	mu      sync.Mutex
	cursors map[string]int
}

func (f *fakeCursorMockDB) MockCursorIndex(key string, _ int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cursors[key]
}

func (f *fakeCursorMockDB) AdvanceMockCursor(key string, from, to int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cursors == nil {
		f.cursors = make(map[string]int)
	}
	if f.cursors[key] != from {
		return false
	}
	f.cursors[key] = to
	return true
}

// TestUniformKeyedSessionCache_OverlappingCancelHandsOutLowestReleasedFirst
// verifies INBOX 07:18 #1 / 07:58 #2: when two (or more) calls overlap on
// uniformKeyedSessionCache and an earlier caller cancels before claiming, its
// released slot is kept in ascending order and handed out BEFORE advancing past
// e.nextIdx so no unused recording is ever skipped.
func TestUniformKeyedSessionCache_OverlappingCancelHandsOutLowestReleasedFirst(t *testing.T) {
	makeMocks := func(n int, cm models.ConsumeMode) []*models.Mock {
		out := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			out[i] = &models.Mock{
				Name: fmt.Sprintf("rec-%02d", i),
				Kind: models.HTTP,
				TestModeInfo: models.TestModeInfo{
					Consume: cm,
				},
			}
		}
		return out
	}
	neverSpentName := func(string) bool { return false }
	neverSpentMock := func(*models.Mock) bool { return false }

	for _, tc := range []struct {
		name     string
		cm       models.ConsumeMode
		stateful bool
		withCurs bool
	}{
		{name: "cursor_saturate_with_cursor", cm: models.ConsumeCursorSaturate, stateful: true, withCurs: true},
		{name: "cursor_saturate_no_cursor", cm: models.ConsumeCursorSaturate, stateful: true, withCurs: false},
		{name: "consume_reuse_non_stateful", cm: models.ConsumeReuse, stateful: false, withCurs: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cache uniformKeyedSessionCache
			entry := &uniformKeyedSessionEntry{
				uniform: true,
				sorted:  makeMocks(6, tc.cm),
			}
			var db integrations.MockMemDb
			var fdb *fakeCursorMockDB
			if tc.withCurs {
				fdb = &fakeCursorMockDB{cursors: make(map[string]int)}
				db = fdb
			}

			// Caller A takes slot 0; overlapping caller B takes slot 1;
			// overlapping caller C takes slot 2 (nextIdx is now 3).
			cA, idxA := cache.pickNextReserved(entry, db, tc.stateful, neverSpentName, neverSpentMock)
			cB, idxB := cache.pickNextReserved(entry, db, tc.stateful, neverSpentName, neverSpentMock)
			cC, idxC := cache.pickNextReserved(entry, db, tc.stateful, neverSpentName, neverSpentMock)
			if idxA != 0 || idxB != 1 || idxC != 2 || len(cA) != 1 || len(cB) != 1 || len(cC) != 1 {
				t.Fatalf("initial reservations got (%d,%d,%d), want (0,1,2)", idxA, idxB, idxC)
			}

			// Caller B claims slot 1 (commit: rewind=false, cursor marked).
			if fdb != nil {
				fdb.AdvanceMockCursor(servedKeyFor(cB[0], false), 0, 1)
			}
			cache.releaseIdx(entry, idxB, false)

			// Caller C and Caller A both cancel out-of-order (slot 2 then slot 0).
			cache.releaseIdx(entry, idxC, true)
			cache.releaseIdx(entry, idxA, true)

			// Next caller D MUST receive lowest released slot 0 (NOT slot 3!).
			cD, idxD := cache.pickNextReserved(entry, db, tc.stateful, neverSpentName, neverSpentMock)
			if idxD != 0 || len(cD) != 1 || cD[0].Name != "rec-00" {
				t.Fatalf("after overlapping cancel, caller D got idx=%d mock=%v, want idx=0 (rec-00)", idxD, cD)
			}
			if fdb != nil {
				fdb.AdvanceMockCursor(servedKeyFor(cD[0], false), 0, 1)
			}
			cache.releaseIdx(entry, idxD, false)

			// Next caller E MUST receive next lowest released slot 2 (NOT slot 3!).
			cE, idxE := cache.pickNextReserved(entry, db, tc.stateful, neverSpentName, neverSpentMock)
			if idxE != 2 || len(cE) != 1 || cE[0].Name != "rec-02" {
				t.Fatalf("caller E got idx=%d mock=%v, want idx=2 (rec-02)", idxE, cE)
			}
			if fdb != nil {
				fdb.AdvanceMockCursor(servedKeyFor(cE[0], false), 0, 1)
			}
			cache.releaseIdx(entry, idxE, false)

			// Next caller F advances cleanly to slot 3 (slot 1 was already claimed and is NOT re-served).
			cF, idxF := cache.pickNextReserved(entry, db, tc.stateful, neverSpentName, neverSpentMock)
			if idxF != 3 || len(cF) != 1 || cF[0].Name != "rec-03" {
				t.Fatalf("caller F got idx=%d mock=%v, want idx=3 (rec-03)", idxF, cF)
			}
			cache.releaseIdx(entry, idxF, false)
		})
	}
}
