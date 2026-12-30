package dynamicval

import (
	"slices"
)

const (
	originSlotHasReq   uint8 = 1 << 4
	originSlotHasResp  uint8 = 1 << 5
	originSlotHasExtra uint8 = 1 << 6
	originSlotFlagMask uint8 = 0x0F

	originBufInitCap   = 16
	originBufMaxCap    = 8192
	originBufFlushLen  = 4096
	originRunChunkSize = 512
	originMaxRuns      = 32
	originMaxRunOrds   = 65530
)

type originExtraOrders struct {
	hasReq         bool
	hasResp        bool
	hasFirstMock   bool
	firstReq       int64
	firstRespStart int64
	firstRespEnd   int64
	firstMockHash  uint64
}

type originRunChunk struct {
	keys   []uint64
	ordIdx []uint16
	state  []uint8
}

type originRun struct {
	chunks []originRunChunk
	ords   []int64
}

func makeOriginRunFromSlices(keys []uint64, ordIdx []uint16, state []uint8, ords []int64) originRun {
	n := len(keys)
	if n == 0 {
		return originRun{}
	}
	numChunks := (n + originRunChunkSize - 1) / originRunChunkSize
	chunks := make([]originRunChunk, numChunks)
	for ci := 0; ci < numChunks; ci++ {
		lo := ci * originRunChunkSize
		hi := lo + originRunChunkSize
		if hi > n {
			hi = n
		}
		m := hi - lo
		ck := make([]uint64, m)
		co := make([]uint16, m)
		cs := make([]uint8, m)
		copy(ck, keys[lo:hi])
		copy(co, ordIdx[lo:hi])
		copy(cs, state[lo:hi])
		chunks[ci] = originRunChunk{keys: ck, ordIdx: co, state: cs}
	}
	return originRun{chunks: chunks, ords: ords}
}

func findInRun(run *originRun, h uint64) (int, int, bool) {
	nc := len(run.chunks)
	if nc == 0 {
		return 0, 0, false
	}
	lo, hi := 0, nc
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if run.chunks[mid].keys[0] <= h {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	ci := lo - 1
	if ci < 0 {
		return 0, 0, false
	}
	pos, ok := slices.BinarySearch(run.chunks[ci].keys, h)
	return ci, pos, ok
}

type originResolvedEntry struct {
	flags          uint8
	hasReq         bool
	hasResp        bool
	firstReq       int64
	firstRespStart int64
	firstRespEnd   int64
}

func (e *originResolvedEntry) mergeInline(st uint8, ord int64) {
	e.flags |= st & originSlotFlagMask
	if st&originSlotHasReq != 0 {
		if !e.hasReq || ord < e.firstReq {
			e.firstReq = ord
			e.hasReq = true
		}
	}
	if st&originSlotHasResp != 0 {
		startOrd := int64(0)
		if ord > 0 {
			startOrd = ord
		}
		if !e.hasResp {
			e.firstRespStart = startOrd
			e.firstRespEnd = ord
			e.hasResp = true
		} else {
			if ord < e.firstRespEnd {
				e.firstRespEnd = ord
			}
			if startOrd > 0 && (e.firstRespStart == 0 || startOrd < e.firstRespStart) {
				e.firstRespStart = startOrd
			}
		}
	}
}

func (e *originResolvedEntry) mergeExtra(ex originExtraOrders) {
	if ex.hasReq {
		if !e.hasReq || ex.firstReq < e.firstReq {
			e.firstReq = ex.firstReq
			e.hasReq = true
		}
	}
	if ex.hasResp {
		if !e.hasResp {
			e.firstRespStart = ex.firstRespStart
			e.firstRespEnd = ex.firstRespEnd
			e.hasResp = true
		} else {
			if ex.firstRespEnd < e.firstRespEnd {
				e.firstRespEnd = ex.firstRespEnd
			}
			if ex.firstRespStart > 0 && (e.firstRespStart == 0 || ex.firstRespStart < e.firstRespStart) {
				e.firstRespStart = ex.firstRespStart
			}
		}
	}
}

func (e *originResolvedEntry) isOutside() bool {
	if e.flags&originBitOutside != 0 {
		return true
	}
	if !e.hasResp {
		return false
	}
	return !e.hasReq || e.firstRespEnd < e.firstReq
}

// originBuildTable stores build-time per-hash origin flags and earliest
// request/response order timestamps in a compact, pointer-free layout:
//   - Small sets (<= 4,096 distinct hashes, including per-mock scratch sets)
//     live in a lazily grown open-addressing buffer.
//   - Larger sets flush full 4,096-entry buffers into 100%-dense sorted runs
//     (11 bytes/entry + deduplicated per-run order log), keeping live build
//     memory ~4-5x smaller than separate Go maps while producing bit-for-bit
//     identical frozen tables regardless of mock arrival order.
type originBuildTable struct {
	bufKeys        []uint64
	bufOrdIdx      []uint16
	bufState       []uint8
	bufLen         int
	bufReq         int
	bufResp        int
	bufOrds        []int64
	bufLastOrd     int64
	bufLastIdx     uint16
	runs           []originRun
	runEntries     int
	runReq         int
	runResp        int
	runRespHint    int
	extra          map[uint64]originExtraOrders
	extraReq       int
	extraResp      int
	extraFirstMock int
}

func (t *originBuildTable) isEmpty() bool {
	return t.bufLen == 0 && len(t.runs) == 0
}

func (t *originBuildTable) reset() {
	if len(t.bufState) > 0 {
		clear(t.bufState)
	}
	t.bufLen = 0
	t.bufReq = 0
	t.bufResp = 0
	if len(t.bufOrds) > 0 {
		t.bufOrds = t.bufOrds[:1]
		t.bufOrds[0] = 0
	}
	t.bufLastOrd = 0
	t.bufLastIdx = 0
	t.runs = nil
	t.runEntries = 0
	t.runReq = 0
	t.runResp = 0
	t.runRespHint = 0
	if len(t.extra) > 0 {
		clear(t.extra)
	}
	t.extraReq = 0
	t.extraResp = 0
	t.extraFirstMock = 0
}

func (t *originBuildTable) release() {
	t.bufKeys = nil
	t.bufOrdIdx = nil
	t.bufState = nil
	t.bufLen = 0
	t.bufReq = 0
	t.bufResp = 0
	t.bufOrds = nil
	t.bufLastOrd = 0
	t.bufLastIdx = 0
	t.runs = nil
	t.runEntries = 0
	t.runReq = 0
	t.runResp = 0
	t.runRespHint = 0
	t.extra = nil
	t.extraReq = 0
	t.extraResp = 0
	t.extraFirstMock = 0
}

func (t *originBuildTable) setExtra(h uint64, ex originExtraOrders) {
	if t.extra == nil {
		t.extra = make(map[uint64]originExtraOrders, 16)
	}
	if prev, ok := t.extra[h]; ok {
		if prev.hasReq {
			t.extraReq--
		}
		if prev.hasResp {
			t.extraResp--
		}
		if prev.hasFirstMock {
			t.extraFirstMock--
		}
	}
	if ex.hasReq {
		t.extraReq++
	}
	if ex.hasResp {
		t.extraResp++
	}
	if ex.hasFirstMock {
		t.extraFirstMock++
	}
	t.extra[h] = ex
}

func (t *originBuildTable) deleteExtra(h uint64) {
	if t.extra == nil {
		return
	}
	if prev, ok := t.extra[h]; ok {
		if prev.hasReq {
			t.extraReq--
		}
		if prev.hasResp {
			t.extraResp--
		}
		if prev.hasFirstMock {
			t.extraFirstMock--
		}
		delete(t.extra, h)
	}
}

func (t *originBuildTable) ensureBuf(minEntries int) {
	if len(t.bufKeys) == 0 {
		capSize := originBufInitCap
		for capSize < originBufMaxCap && capSize*3/4 < minEntries {
			capSize <<= 1
		}
		t.bufKeys = make([]uint64, capSize)
		t.bufOrdIdx = make([]uint16, capSize)
		t.bufState = make([]uint8, capSize)
		t.bufOrds = []int64{0}
		t.bufLastOrd = 0
		t.bufLastIdx = 0
		return
	}
	if t.bufLen >= originBufFlushLen || len(t.bufOrds) >= originMaxRunOrds {
		t.flushBufToRun()
		return
	}
	if (t.bufLen+1)*4 >= len(t.bufKeys)*3 && len(t.bufKeys) < originBufMaxCap {
		t.growBuf()
	}
}

func (t *originBuildTable) growBuf() {
	newCap := len(t.bufKeys) << 1
	if newCap > originBufMaxCap {
		newCap = originBufMaxCap
	}
	newKeys := make([]uint64, newCap)
	newOrdIdx := make([]uint16, newCap)
	newState := make([]uint8, newCap)
	mask := uint64(newCap - 1)
	for i, st := range t.bufState {
		if st == 0 {
			continue
		}
		k := t.bufKeys[i]
		idx := int(k & mask)
		for newState[idx] != 0 {
			idx = (idx + 1) & int(mask)
		}
		newKeys[idx] = k
		newOrdIdx[idx] = t.bufOrdIdx[i]
		newState[idx] = st
	}
	t.bufKeys = newKeys
	t.bufOrdIdx = newOrdIdx
	t.bufState = newState
}

func (t *originBuildTable) internBufOrd(ord int64) uint16 {
	if ord == 0 {
		return 0
	}
	if ord == t.bufLastOrd {
		return t.bufLastIdx
	}
	idx := uint16(len(t.bufOrds))
	t.bufOrds = append(t.bufOrds, ord)
	t.bufLastOrd = ord
	t.bufLastIdx = idx
	return idx
}

func (t *originBuildTable) findOrInsertBuf(h uint64) (idx int, existed bool) {
	mask := uint64(len(t.bufKeys) - 1)
	idx = int(h & mask)
	for {
		st := t.bufState[idx]
		if st == 0 {
			t.bufKeys[idx] = h
			t.bufOrdIdx[idx] = 0
			t.bufLen++
			return idx, false
		}
		if t.bufKeys[idx] == h {
			return idx, true
		}
		idx = (idx + 1) & int(mask)
	}
}

func (t *originBuildTable) findBuf(h uint64) (int, bool) {
	if len(t.bufKeys) == 0 || t.bufLen == 0 {
		return -1, false
	}
	mask := uint64(len(t.bufKeys) - 1)
	idx := int(h & mask)
	for {
		st := t.bufState[idx]
		if st == 0 {
			return -1, false
		}
		if t.bufKeys[idx] == h {
			return idx, true
		}
		idx = (idx + 1) & int(mask)
	}
}

func (t *originBuildTable) addFlag(h uint64, bit uint8) {
	bit &= originSlotFlagMask
	if bit == 0 {
		return
	}
	t.ensureBuf(1)
	idx, _ := t.findOrInsertBuf(h)
	t.bufState[idx] |= bit
}

func (t *originBuildTable) addFlagsBatch(hashes []uint64, bit uint8) {
	bit &= originSlotFlagMask
	if bit == 0 || len(hashes) == 0 {
		return
	}
	if len(t.bufKeys) == 0 {
		t.ensureBuf(len(hashes))
	}
	for _, h := range hashes {
		t.ensureBuf(1)
		idx, _ := t.findOrInsertBuf(h)
		t.bufState[idx] |= bit
	}
}

func (t *originBuildTable) recordReqOrder(h uint64, reqOrder int64) {
	t.ensureBuf(1)
	idx, existed := t.findOrInsertBuf(h)
	st := t.bufState[idx] | originBitRecorded
	if !existed || (st&(originSlotHasReq|originSlotHasResp|originSlotHasExtra) == 0) {
		t.bufState[idx] = st | originSlotHasReq
		t.bufOrdIdx[idx] = t.internBufOrd(reqOrder)
		t.bufReq++
		return
	}
	if st&originSlotHasExtra != 0 {
		t.bufState[idx] = st
		ex := t.extra[h]
		if !ex.hasReq || reqOrder < ex.firstReq {
			ex.firstReq = reqOrder
			ex.hasReq = true
			t.setExtra(h, ex)
		}
		return
	}
	if st&originSlotHasResp == 0 {
		// Inline req-only entry.
		t.bufState[idx] = st | originSlotHasReq
		prevOrd := t.bufOrds[t.bufOrdIdx[idx]]
		if reqOrder < prevOrd {
			t.bufOrdIdx[idx] = t.internBufOrd(reqOrder)
		}
		return
	}
	// Transition from inline resp-only to extra (both req and resp present).
	prevResp := t.bufOrds[t.bufOrdIdx[idx]]
	prevStart := int64(0)
	if prevResp > 0 {
		prevStart = prevResp
	}
	t.promoteToExtra(h, idx, st, originExtraOrders{
		hasReq:         true,
		hasResp:        true,
		firstReq:       reqOrder,
		firstRespStart: prevStart,
		firstRespEnd:   prevResp,
	})
}

func (t *originBuildTable) recordRespOrder(h uint64, extraFlags uint8, startOrd, respOrder int64) {
	t.ensureBuf(1)
	idx, existed := t.findOrInsertBuf(h)
	st := t.bufState[idx] | originBitRecorded | (extraFlags & originSlotFlagMask)
	inlineOK := (respOrder > 0 && startOrd == respOrder) || (respOrder == 0 && startOrd == 0)
	if !existed || (st&(originSlotHasReq|originSlotHasResp|originSlotHasExtra) == 0) {
		if inlineOK {
			t.bufState[idx] = st | originSlotHasResp
			t.bufOrdIdx[idx] = t.internBufOrd(respOrder)
			t.bufResp++
			return
		}
		t.promoteToExtra(h, idx, st, originExtraOrders{
			hasResp:        true,
			firstRespStart: startOrd,
			firstRespEnd:   respOrder,
		})
		return
	}
	if st&originSlotHasExtra != 0 {
		t.bufState[idx] = st
		ex := t.extra[h]
		if !ex.hasResp {
			ex.hasResp = true
			ex.firstRespStart = startOrd
			ex.firstRespEnd = respOrder
		} else {
			if respOrder < ex.firstRespEnd {
				ex.firstRespEnd = respOrder
			}
			if startOrd > 0 && (ex.firstRespStart == 0 || startOrd < ex.firstRespStart) {
				ex.firstRespStart = startOrd
			}
		}
		t.setExtra(h, ex)
		return
	}
	if st&originSlotHasReq == 0 {
		// Inline resp-only entry: stay inline only when both old and new
		// orders keep firstStart == firstEnd (both > 0, or both == 0).
		prevResp := t.bufOrds[t.bufOrdIdx[idx]]
		if inlineOK && (prevResp > 0) == (respOrder > 0) {
			t.bufState[idx] = st | originSlotHasResp
			if respOrder < prevResp {
				t.bufOrdIdx[idx] = t.internBufOrd(respOrder)
			}
			return
		}
		prevStart := int64(0)
		if prevResp > 0 {
			prevStart = prevResp
		}
		ex := originExtraOrders{
			hasResp:        true,
			firstRespStart: prevStart,
			firstRespEnd:   prevResp,
		}
		if respOrder < ex.firstRespEnd {
			ex.firstRespEnd = respOrder
		}
		if startOrd > 0 && (ex.firstRespStart == 0 || startOrd < ex.firstRespStart) {
			ex.firstRespStart = startOrd
		}
		t.promoteToExtra(h, idx, st, ex)
		return
	}
	// Transition from inline req-only to extra (both req and resp present).
	prevReq := t.bufOrds[t.bufOrdIdx[idx]]
	t.promoteToExtra(h, idx, st, originExtraOrders{
		hasReq:         true,
		hasResp:        true,
		firstReq:       prevReq,
		firstRespStart: startOrd,
		firstRespEnd:   respOrder,
	})
}

func (t *originBuildTable) promoteToExtra(h uint64, idx int, st uint8, ex originExtraOrders) {
	oldSt := t.bufState[idx]
	if oldSt&originSlotHasReq != 0 {
		t.bufReq--
	}
	if oldSt&originSlotHasResp != 0 {
		t.bufResp--
	}
	if existing, ok := t.extra[h]; ok {
		if ex.hasReq {
			if !existing.hasReq || ex.firstReq < existing.firstReq {
				existing.firstReq = ex.firstReq
				existing.hasReq = true
			}
		}
		if ex.hasResp {
			if !existing.hasResp {
				existing.hasResp = true
				existing.firstRespStart = ex.firstRespStart
				existing.firstRespEnd = ex.firstRespEnd
			} else {
				if ex.firstRespEnd < existing.firstRespEnd {
					existing.firstRespEnd = ex.firstRespEnd
				}
				if ex.firstRespStart > 0 && (existing.firstRespStart == 0 || ex.firstRespStart < existing.firstRespStart) {
					existing.firstRespStart = ex.firstRespStart
				}
			}
		}
		if ex.hasFirstMock && !existing.hasFirstMock {
			existing.hasFirstMock = true
			existing.firstMockHash = ex.firstMockHash
		}
		ex = existing
	}
	t.setExtra(h, ex)
	t.bufState[idx] = (st &^ (originSlotHasReq | originSlotHasResp)) | originSlotHasExtra
	t.bufOrdIdx[idx] = 0
}

func (t *originBuildTable) recordLegacyMock(h uint64, mockName string, mh uint64) {
	t.ensureBuf(1)
	idx, _ := t.findOrInsertBuf(h)
	t.bufState[idx] |= originBitRecorded
	if mockName == "" {
		t.bufState[idx] |= originBitLegacyShared
		return
	}
	if t.extra == nil {
		t.extra = make(map[uint64]originExtraOrders, 16)
	}
	if ex, ok := t.extra[h]; ok && ex.hasFirstMock {
		if ex.firstMockHash != mh {
			t.bufState[idx] |= originBitLegacyShared
		}
		return
	}
	// Preserve any existing inline order on idx before marking extra.
	st := t.bufState[idx]
	var ex originExtraOrders
	if st&originSlotHasExtra != 0 {
		ex = t.extra[h]
	} else if st&originSlotHasReq != 0 {
		ex.hasReq = true
		ex.firstReq = t.bufOrds[t.bufOrdIdx[idx]]
	} else if st&originSlotHasResp != 0 {
		ord := t.bufOrds[t.bufOrdIdx[idx]]
		ex.hasResp = true
		ex.firstRespEnd = ord
		if ord > 0 {
			ex.firstRespStart = ord
		}
	}
	ex.hasFirstMock = true
	ex.firstMockHash = mh
	t.promoteToExtra(h, idx, st, ex)
}

func (t *originBuildTable) deleteBufSlot(idx int) {
	mask := uint64(len(t.bufKeys) - 1)
	oldSt := t.bufState[idx]
	if oldSt&originSlotHasReq != 0 {
		t.bufReq--
	}
	if oldSt&originSlotHasResp != 0 {
		t.bufResp--
	}
	t.bufLen--
	// Knuth Algorithm R backward-shift deletion (tombstone-free).
	cur := idx
	next := (cur + 1) & int(mask)
	for t.bufState[next] != 0 {
		home := int(t.bufKeys[next] & mask)
		// Check whether next is cyclically at or past cur relative to home.
		if (next > cur && (home <= cur || home > next)) ||
			(next < cur && (home <= cur && home > next)) {
			t.bufKeys[cur] = t.bufKeys[next]
			t.bufOrdIdx[cur] = t.bufOrdIdx[next]
			t.bufState[cur] = t.bufState[next]
			cur = next
		}
		next = (next + 1) & int(mask)
	}
	t.bufState[cur] = 0
	t.bufKeys[cur] = 0
	t.bufOrdIdx[cur] = 0
}

// pruneCompactCalDate implements SetRecordedAt's pruning of compact calendar
// tokens near the capture clock, returning the prior flags (and whether h was
// present) so KnownSet can update answerDates/reqDates identically.
func (t *originBuildTable) pruneCompactCalDate(h uint64) (prevFlags uint8, found bool) {
	resolved, ok := t.lookup(h)
	if !ok {
		return 0, false
	}
	prevFlags = resolved.flags
	keepInbound := prevFlags&originBitInbound != 0
	t.deleteExtra(h)
	if idx, inBuf := t.findBuf(h); inBuf {
		if keepInbound {
			oldSt := t.bufState[idx]
			if oldSt&originSlotHasReq != 0 {
				t.bufReq--
			}
			if oldSt&originSlotHasResp != 0 {
				t.bufResp--
			}
			t.bufState[idx] = originBitOutside | originBitInbound
			t.bufOrdIdx[idx] = 0
		} else {
			t.deleteBufSlot(idx)
		}
	}
	for r := range t.runs {
		run := &t.runs[r]
		if ci, pos, hit := findInRun(run, h); hit && run.chunks[ci].state[pos] != 0 {
			oldSt := run.chunks[ci].state[pos]
			if oldSt&originSlotHasReq != 0 {
				t.runReq--
			}
			if oldSt&originSlotHasResp != 0 {
				t.runResp--
			}
			if keepInbound {
				run.chunks[ci].state[pos] = originBitOutside | originBitInbound
				run.chunks[ci].ordIdx[pos] = 0
			} else {
				run.chunks[ci].state[pos] = 0
				run.chunks[ci].ordIdx[pos] = 0
				t.runEntries--
			}
		}
	}
	return prevFlags, true
}

func (t *originBuildTable) flushBufToRun() {
	if t.bufLen == 0 {
		if len(t.bufOrds) > 0 {
			t.bufOrds = t.bufOrds[:1]
			t.bufOrds[0] = 0
		}
		t.bufLastOrd = 0
		t.bufLastIdx = 0
		return
	}
	type sortItem struct {
		key    uint64
		ordIdx uint16
		state  uint8
	}
	items := make([]sortItem, 0, t.bufLen)
	respCount := 0
	for i, st := range t.bufState {
		if st == 0 {
			continue
		}
		items = append(items, sortItem{
			key:    t.bufKeys[i],
			ordIdx: t.bufOrdIdx[i],
			state:  st,
		})
		if st&(originSlotHasResp|originBitOutside) != 0 {
			respCount++
		}
	}
	slices.SortFunc(items, func(a, b sortItem) int {
		if a.key < b.key {
			return -1
		}
		if a.key > b.key {
			return 1
		}
		return 0
	})
	numChunks := (len(items) + originRunChunkSize - 1) / originRunChunkSize
	chunks := make([]originRunChunk, numChunks)
	for ci := 0; ci < numChunks; ci++ {
		lo := ci * originRunChunkSize
		hi := lo + originRunChunkSize
		if hi > len(items) {
			hi = len(items)
		}
		m := hi - lo
		ck := make([]uint64, m)
		co := make([]uint16, m)
		cs := make([]uint8, m)
		for j := 0; j < m; j++ {
			it := items[lo+j]
			ck[j] = it.key
			co[j] = it.ordIdx
			cs[j] = it.state
		}
		chunks[ci] = originRunChunk{keys: ck, ordIdx: co, state: cs}
	}
	var ords []int64
	if len(t.bufOrds) > 1 {
		ords = make([]int64, len(t.bufOrds))
		copy(ords, t.bufOrds)
	}
	t.runs = append(t.runs, originRun{
		chunks: chunks,
		ords:   ords,
	})
	t.runEntries += len(items)
	t.runReq += t.bufReq
	t.runResp += t.bufResp
	t.runRespHint += respCount

	clear(t.bufState)
	t.bufLen = 0
	t.bufReq = 0
	t.bufResp = 0
	t.bufOrds = t.bufOrds[:1]
	t.bufOrds[0] = 0
	t.bufLastOrd = 0
	t.bufLastIdx = 0

	if len(t.runs) >= originMaxRuns {
		t.compactRuns()
	}
}

type originRunCursor struct {
	runIdx   int
	chunkIdx int
	pos      int
	key      uint64
}

func pushRunCursor(h *[]originRunCursor, c originRunCursor) {
	*h = append(*h, c)
	i := len(*h) - 1
	for i > 0 {
		p := (i - 1) >> 1
		if (*h)[p].key <= (*h)[i].key {
			break
		}
		(*h)[p], (*h)[i] = (*h)[i], (*h)[p]
		i = p
	}
}

func siftDownRunCursor(h []originRunCursor, i int) {
	n := len(h)
	for {
		l := (i << 1) + 1
		if l >= n {
			return
		}
		smallest := l
		if r := l + 1; r < n && h[r].key < h[l].key {
			smallest = r
		}
		if h[i].key <= h[smallest].key {
			return
		}
		h[i], h[smallest] = h[smallest], h[i]
		i = smallest
	}
}

func nextLiveInRun(run *originRun, ci, pos int, releaseRuns bool) (int, int, bool) {
	for ci < len(run.chunks) {
		st := run.chunks[ci].state
		for pos < len(st) {
			if st[pos] != 0 {
				return ci, pos, true
			}
			pos++
		}
		if releaseRuns {
			run.chunks[ci] = originRunChunk{}
		}
		ci++
		pos = 0
	}
	return ci, 0, false
}

// compactRuns merges all accumulated sorted runs into deduplicated runs so
// adversarial workloads repeating the same hashes never grow len(runs) without
// bound.
func (t *originBuildTable) compactRuns() {
	if len(t.runs) <= 1 {
		return
	}
	var newRuns []originRun
	newTotal := 0
	newReq := 0
	newResp := 0
	newRespHint := 0
	var curChunks []originRunChunk
	var chunkKeys []uint64
	var chunkOrdIdx []uint16
	var chunkState []uint8
	curOrds := []int64{0}
	var lastOrd int64
	var lastIdx uint16

	flushChunk := func() {
		if len(chunkKeys) == 0 {
			return
		}
		curChunks = append(curChunks, originRunChunk{
			keys:   chunkKeys,
			ordIdx: chunkOrdIdx,
			state:  chunkState,
		})
		newTotal += len(chunkKeys)
		chunkKeys = nil
		chunkOrdIdx = nil
		chunkState = nil
	}

	flushCompact := func() {
		flushChunk()
		if len(curChunks) == 0 {
			return
		}
		var ords []int64
		if len(curOrds) > 1 {
			ords = make([]int64, len(curOrds))
			copy(ords, curOrds)
		}
		newRuns = append(newRuns, originRun{
			chunks: curChunks,
			ords:   ords,
		})
		curChunks = nil
		curOrds = []int64{0}
		lastOrd = 0
		lastIdx = 0
	}

	internCompactOrd := func(ord int64) uint16 {
		if ord == 0 {
			return 0
		}
		if ord == lastOrd {
			return lastIdx
		}
		idx := uint16(len(curOrds))
		curOrds = append(curOrds, ord)
		lastOrd = ord
		lastIdx = idx
		return idx
	}

	t.mergeRuns(true, func(h uint64, e originResolvedEntry) {
		if len(curOrds) >= originMaxRunOrds {
			flushCompact()
		}
		st := e.flags & originSlotFlagMask
		var oidx uint16
		switch {
		case e.hasReq && e.hasResp:
			ex := t.extra[h]
			ex.hasReq = true
			ex.firstReq = e.firstReq
			ex.hasResp = true
			ex.firstRespStart = e.firstRespStart
			ex.firstRespEnd = e.firstRespEnd
			t.setExtra(h, ex)
			st |= originSlotHasExtra
		case e.hasReq:
			st |= originSlotHasReq
			oidx = internCompactOrd(e.firstReq)
			newReq++
			if ex, ok := t.extra[h]; ok && (ex.hasReq || ex.hasResp) {
				if ex.hasFirstMock {
					ex.hasReq = false
					ex.hasResp = false
					t.setExtra(h, ex)
				} else {
					t.deleteExtra(h)
				}
			}
		case e.hasResp:
			if (e.firstRespEnd > 0 && e.firstRespStart == e.firstRespEnd) || (e.firstRespEnd == 0 && e.firstRespStart == 0) {
				st |= originSlotHasResp
				oidx = internCompactOrd(e.firstRespEnd)
				newResp++
				if ex, ok := t.extra[h]; ok && (ex.hasReq || ex.hasResp) {
					if ex.hasFirstMock {
						ex.hasReq = false
						ex.hasResp = false
						t.setExtra(h, ex)
					} else {
						t.deleteExtra(h)
					}
				}
			} else {
				ex := t.extra[h]
				ex.hasResp = true
				ex.firstRespStart = e.firstRespStart
				ex.firstRespEnd = e.firstRespEnd
				t.setExtra(h, ex)
				st |= originSlotHasExtra
			}
		}
		if len(chunkKeys) == 0 {
			chunkKeys = make([]uint64, 0, originRunChunkSize)
			chunkOrdIdx = make([]uint16, 0, originRunChunkSize)
			chunkState = make([]uint8, 0, originRunChunkSize)
		}
		chunkKeys = append(chunkKeys, h)
		chunkOrdIdx = append(chunkOrdIdx, oidx)
		chunkState = append(chunkState, st)
		if len(chunkKeys) >= originRunChunkSize {
			flushChunk()
		}
		if e.hasResp || e.flags&originBitOutside != 0 {
			newRespHint++
		}
	})
	flushCompact()
	t.runs = newRuns
	t.runEntries = newTotal
	t.runReq = newReq
	t.runResp = newResp
	t.runRespHint = newRespHint
}

// mergeRuns performs a k-way merge across t.runs in ascending key order.
// When releaseRuns is true, each 512-entry chunk is released as soon as it is
// exhausted so Freeze keeps peak memory minimal.
func (t *originBuildTable) mergeRuns(releaseRuns bool, fn func(h uint64, e originResolvedEntry)) {
	nRuns := len(t.runs)
	if nRuns == 0 {
		return
	}
	if nRuns == 1 {
		run := &t.runs[0]
		for ci := range run.chunks {
			ch := &run.chunks[ci]
			for i, st := range ch.state {
				if st == 0 {
					continue
				}
				h := ch.keys[i]
				var e originResolvedEntry
				var ord int64
				if oi := int(ch.ordIdx[i]); oi > 0 && oi < len(run.ords) {
					ord = run.ords[oi]
				}
				e.mergeInline(st, ord)
				if t.extra != nil {
					if ex, ok := t.extra[h]; ok {
						e.mergeExtra(ex)
					}
				}
				fn(h, e)
			}
			if releaseRuns {
				run.chunks[ci] = originRunChunk{}
			}
		}
		if releaseRuns {
			t.runs[0] = originRun{}
		}
		return
	}

	heap := make([]originRunCursor, 0, nRuns)
	for r := 0; r < nRuns; r++ {
		if ci, pos, ok := nextLiveInRun(&t.runs[r], 0, 0, releaseRuns); ok {
			pushRunCursor(&heap, originRunCursor{runIdx: r, chunkIdx: ci, pos: pos, key: t.runs[r].chunks[ci].keys[pos]})
		} else if releaseRuns {
			t.runs[r] = originRun{}
		}
	}
	for len(heap) > 0 {
		h := heap[0].key
		var e originResolvedEntry
		for len(heap) > 0 && heap[0].key == h {
			c := heap[0]
			run := &t.runs[c.runIdx]
			ch := &run.chunks[c.chunkIdx]
			st := ch.state[c.pos]
			var ord int64
			if oi := int(ch.ordIdx[c.pos]); oi > 0 && oi < len(run.ords) {
				ord = run.ords[oi]
			}
			e.mergeInline(st, ord)
			nextCI, nextPos, ok := nextLiveInRun(run, c.chunkIdx, c.pos+1, releaseRuns)
			if ok {
				heap[0].chunkIdx = nextCI
				heap[0].pos = nextPos
				heap[0].key = run.chunks[nextCI].keys[nextPos]
				siftDownRunCursor(heap, 0)
			} else {
				if releaseRuns {
					t.runs[c.runIdx] = originRun{}
				}
				last := len(heap) - 1
				heap[0] = heap[last]
				heap = heap[:last]
				if len(heap) > 0 {
					siftDownRunCursor(heap, 0)
				}
			}
		}
		if t.extra != nil {
			if ex, ok := t.extra[h]; ok {
				e.mergeExtra(ex)
			}
		}
		fn(h, e)
	}
}

func (t *originBuildTable) lookup(h uint64) (originResolvedEntry, bool) {
	var e originResolvedEntry
	found := false
	if idx, ok := t.findBuf(h); ok {
		st := t.bufState[idx]
		var ord int64
		if oi := int(t.bufOrdIdx[idx]); oi > 0 && oi < len(t.bufOrds) {
			ord = t.bufOrds[oi]
		}
		e.mergeInline(st, ord)
		found = true
	}
	for r := range t.runs {
		run := &t.runs[r]
		if ci, pos, ok := findInRun(run, h); ok && run.chunks[ci].state[pos] != 0 {
			ch := &run.chunks[ci]
			st := ch.state[pos]
			var ord int64
			if oi := int(ch.ordIdx[pos]); oi > 0 && oi < len(run.ords) {
				ord = run.ords[oi]
			}
			e.mergeInline(st, ord)
			found = true
		}
	}
	if found && t.extra != nil {
		if ex, ok := t.extra[h]; ok {
			e.mergeExtra(ex)
		}
	}
	return e, found
}

func (t *originBuildTable) hasFlag(h uint64, bit uint8) bool {
	if idx, ok := t.findBuf(h); ok && t.bufState[idx]&bit != 0 {
		return true
	}
	for r := range t.runs {
		run := &t.runs[r]
		if ci, pos, ok := findInRun(run, h); ok && run.chunks[ci].state[pos]&bit != 0 {
			return true
		}
	}
	return false
}

func (t *originBuildTable) containsAny(h uint64) bool {
	if _, ok := t.findBuf(h); ok {
		return true
	}
	for r := range t.runs {
		run := &t.runs[r]
		if ci, pos, ok := findInRun(run, h); ok && run.chunks[ci].state[pos] != 0 {
			return true
		}
	}
	return false
}

// forEachResolved invokes fn once per distinct hash in t (sorted when runs are
// present; buffer scan order when small and run-free).
func (t *originBuildTable) forEachResolved(fn func(h uint64, e originResolvedEntry)) {
	if len(t.runs) == 0 {
		for i, st := range t.bufState {
			if st == 0 {
				continue
			}
			h := t.bufKeys[i]
			var e originResolvedEntry
			var ord int64
			if oi := int(t.bufOrdIdx[i]); oi > 0 && oi < len(t.bufOrds) {
				ord = t.bufOrds[oi]
			}
			e.mergeInline(st, ord)
			if t.extra != nil {
				if ex, ok := t.extra[h]; ok {
					e.mergeExtra(ex)
				}
			}
			fn(h, e)
		}
		return
	}
	// Build a temporary run for buf without mutating t (safe under RLock).
	if t.bufLen == 0 {
		t.mergeRuns(false, fn)
		return
	}
	type sortItem struct {
		key    uint64
		ordIdx uint16
		state  uint8
	}
	items := make([]sortItem, 0, t.bufLen)
	for i, st := range t.bufState {
		if st != 0 {
			items = append(items, sortItem{key: t.bufKeys[i], ordIdx: t.bufOrdIdx[i], state: st})
		}
	}
	slices.SortFunc(items, func(a, b sortItem) int {
		if a.key < b.key {
			return -1
		}
		if a.key > b.key {
			return 1
		}
		return 0
	})
	keys := make([]uint64, len(items))
	ordIdx := make([]uint16, len(items))
	state := make([]uint8, len(items))
	for i, it := range items {
		keys[i] = it.key
		ordIdx[i] = it.ordIdx
		state[i] = it.state
	}
	bufRun := makeOriginRunFromSlices(keys, ordIdx, state, t.bufOrds)
	allRuns := make([]originRun, len(t.runs)+1)
	copy(allRuns, t.runs)
	allRuns[len(t.runs)] = bufRun
	tmp := originBuildTable{runs: allRuns, extra: t.extra}
	tmp.mergeRuns(false, fn)
}

func (t *originBuildTable) distinctLen() int {
	if len(t.runs) == 0 {
		return t.bufLen
	}
	n := 0
	t.forEachResolved(func(_ uint64, _ originResolvedEntry) {
		n++
	})
	return n
}

type respStartEntry struct {
	h     uint64
	start int64
}

// freezeInto compacts all buffered and flushed entries into sorted output
// slices and releases all mutable build tables progressively so input chunks
// are freed in lockstep as output slices grow.
func (t *originBuildTable) freezeInto() (outside, recorded, shared []uint64, respStarts []respStartEntry) {
	outside, _, recorded, shared, respStarts = t.freezeIntoWithOutsideRespStarts()
	return outside, recorded, shared, respStarts
}

func (t *originBuildTable) freezeIntoWithOutsideRespStarts() (outside []uint64, outsideRespStarts []int64, recorded, shared []uint64, respStarts []respStartEntry) {
	if t.bufLen > 0 {
		t.flushBufToRun()
	}
	// Release active buffer before allocating output slices.
	t.bufKeys = nil
	t.bufOrdIdx = nil
	t.bufState = nil
	t.bufOrds = nil
	t.bufLen = 0
	t.bufReq = 0
	t.bufResp = 0
	if len(t.runs) == 0 {
		t.extra = nil
		t.extraReq = 0
		t.extraResp = 0
		t.extraFirstMock = 0
		return nil, nil, nil, nil, nil
	}
	initOut := t.runRespHint
	if initOut > t.runEntries {
		initOut = t.runEntries
	}
	if initOut > originBufFlushLen {
		initOut = originBufFlushLen
	}
	initRec := t.runEntries
	if initRec > originBufFlushLen {
		initRec = originBufFlushLen
	}
	outside = make([]uint64, 0, initOut)
	outsideRespStarts = make([]int64, 0, initOut)
	hasTimedOutside := false
	recorded = make([]uint64, 0, initRec)
	// mergeRuns emits keys in strictly ascending sorted order and drops each
	// 512-entry chunk as it finishes, so outside, recorded, shared, and
	// respStarts are already sorted with zero sort pass and minimal overlap.
	t.mergeRuns(true, func(h uint64, e originResolvedEntry) {
		if e.isOutside() {
			outside = append(outside, h)
			var respStart int64
			if e.flags&originBitOutside == 0 && e.hasResp && e.firstRespStart > 0 {
				respStart = e.firstRespStart
				hasTimedOutside = true
			}
			outsideRespStarts = append(outsideRespStarts, respStart)
		} else if e.hasResp && e.firstRespStart > 0 {
			respStarts = append(respStarts, respStartEntry{h: h, start: e.firstRespStart})
		}
		if e.flags&originBitRecorded != 0 {
			recorded = append(recorded, h)
		}
		if e.flags&originBitLegacyShared != 0 {
			shared = append(shared, h)
		}
	})
	t.runs = nil
	t.runEntries = 0
	t.runReq = 0
	t.runResp = 0
	t.runRespHint = 0
	t.extra = nil
	t.extraReq = 0
	t.extraResp = 0
	t.extraFirstMock = 0
	// Release any spare append growth capacity now that all build runs are freed
	// so the frozen index retains exact-sized backing arrays.
	outside = trimUint64Cap(outside)
	if !hasTimedOutside {
		outsideRespStarts = nil
	} else {
		outsideRespStarts = trimInt64Cap(outsideRespStarts)
	}
	recorded = trimUint64Cap(recorded)
	shared = trimUint64Cap(shared)
	respStarts = trimRespStartsCap(respStarts)
	return outside, outsideRespStarts, recorded, shared, respStarts
}

func trimInt64Cap(s []int64) []int64 {
	if len(s) == 0 {
		return nil
	}
	if cap(s)-len(s) <= 64 {
		return s
	}
	out := make([]int64, len(s))
	copy(out, s)
	return out
}

func trimUint64Cap(s []uint64) []uint64 {
	if len(s) == 0 {
		return nil
	}
	if cap(s)-len(s) <= 64 {
		return s
	}
	out := make([]uint64, len(s))
	copy(out, s)
	return out
}

func trimRespStartsCap(s []respStartEntry) []respStartEntry {
	if len(s) == 0 {
		return nil
	}
	if cap(s)-len(s) <= 32 {
		return s
	}
	out := make([]respStartEntry, len(s))
	copy(out, s)
	return out
}

// estimatedBytes reports the build-table footprint in the same per-entry
// budget units as the legacy 4-map representation (flags*32 +
// firstMockHash*32 + firstReqOrder*32 + firstRespOrder*48) so the 64 MiB
// OriginIndex build cap trips at the same dataset size and preserves identical
// IndexIncomplete / IndexBudgetCapped behavior. O(1).
func (t *originBuildTable) estimatedBytes() int64 {
	return int64(t.bufLen+t.runEntries)*32 +
		int64(t.bufReq+t.runReq+t.extraReq)*32 +
		int64(t.bufResp+t.runResp+t.extraResp)*48 +
		int64(t.extraFirstMock)*32
}
