package proxy

import (
	"cmp"
	"container/heap"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"os"
	"slices"
	"sort"

	"go.keploy.io/server/v3/pkg/models"
)

const (
	// indexSegmentEntries is the maximum number of entries per sorted time
	// segment when the compact disk index spills to its companion temp file.
	// 16,384 entries × ~84 bytes (64 B entry + ~20 B name) ≈ 1.35 MiB/segment.
	indexSegmentEntries = 16384

	// compactEntryDiskBytes is the fixed binary wire size of one compactEntry.
	compactEntryDiskBytes = 64

	// nameBucketCount is the fixed number of hash partitions for segmented
	// name lookups on disk (256 × 16 B = 4 KiB in RAM).
	nameBucketCount = 256

	// nameSlotDiskBytes is the fixed binary size of one segmented name-index
	// slot: hash (8) + segIdx (4) + localIdx (2) + pad (2) = 16 bytes.
	nameSlotDiskBytes = 16

	compactFlagDelivery      uint8 = 1 << 0
	compactFlagSpilledMeta   uint8 = 1 << 1
	compactFlagProtocolPhase uint8 = 1 << 2
	compactFlagHasClock      uint8 = 1 << 3
	compactFlagListedKind    uint8 = 1 << 4
	compactFlagPinned        uint8 = 1 << 5
	// Bits 6-7 store the mock's original models.Lifetime (0=PerTest,
	// 1=Session, 2=Connection) at zero extra byte cost per entry.
	compactFlagLifetimeShift       = 6
	compactFlagLifetimeMask  uint8 = 0x3 << compactFlagLifetimeShift
	// Bit 3 of compactEntry.protoFlags marks recordings that cannot be paged by
	// models.RequestKeys on ExactPoolWindow (universally pinned: read-through,
	// undated, odd-timestamped, models.IsWindowPinned; or keyless/unregistered
	// for models.RequestKeys). Computed at DiskMocks.Add time with 0 extra bytes.
	compactProtoFlagReqKeyPinned uint8 = 1 << 3
	// Bit 4 of compactEntry.protoFlags marks recordings whose Metadata["scope"]
	// is "startup" or "worker" (computed at DiskMocks.Add time, 0 extra bytes/entry)
	// so background-write index scans can skip in-window non-bg recordings in RAM.
	compactProtoFlagBgScope uint8 = 1 << 4
	// Bit 5 of compactEntry.protoFlags marks recordings exempt from
	// app-start later-pause hiding (OpenAtStop faults, data-free SQS acks,
	// StagedAtStaging, CarryOver) at zero extra bytes per entry.
	compactProtoFlagAppStartExempt uint8 = 1 << 5
	// Bit 6 of compactEntry.protoFlags marks recordings for which
	// models.StartupDeclarable(m) is true (computed at DiskMocks.Add time,
	// 0 extra bytes per entry).
	compactProtoFlagStartupDeclarable uint8 = 1 << 6
	// Bit 7 of compactEntry.protoFlags marks recordings excluded from
	// ColdCacheReadPool (protocol-phase, undelivered, message delivery, async).
	compactProtoFlagColdExcluded uint8 = 1 << 7
)

func (e compactEntry) origLifetime() models.Lifetime {
	return models.Lifetime((e.flags & compactFlagLifetimeMask) >> compactFlagLifetimeShift)
}

// compactEntry is a 64-byte pointer-free disk index entry. Holding zero Go
// pointers keeps GC scan time at 0ms even for 1M+ mock pools.
// Field order is chosen for zero internal padding: 6×8 + 2×4 + 3×2 + 2×1 = 64 B.
type compactEntry struct {
	reqTsNano   int64
	resTsNano   int64
	placeTsNano int64
	off         int64
	respOff     int64
	nameHash    uint64
	length      int32
	respLen     int32
	kindID      uint16
	nameLen     uint16
	clockID     uint16
	flags       uint8
	protoFlags  uint8
}

// compactAddMeta carries per-mock metadata captured at DiskMocks.Add that is
// folded directly into compactEntry (0 extra bytes/entry) and compactKeyIndex.
type compactAddMeta struct {
	protocolPhase bool
	hasClock      bool
	clockID       uint16
	listedKind    bool
	pinned        bool
	protoFlags    uint8
	requestKeys   []string // models.RequestKeys(m), formatted via diskKey(kind, k)
	windowKeys    []string // optional window backstop keys (fine + coarse)
}

func fnv1a64(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func encodeCompactEntry(dst []byte, e compactEntry) {
	binary.LittleEndian.PutUint64(dst[0:8], uint64(e.reqTsNano))
	binary.LittleEndian.PutUint64(dst[8:16], uint64(e.resTsNano))
	binary.LittleEndian.PutUint64(dst[16:24], uint64(e.placeTsNano))
	binary.LittleEndian.PutUint64(dst[24:32], uint64(e.off))
	binary.LittleEndian.PutUint64(dst[32:40], uint64(e.respOff))
	binary.LittleEndian.PutUint64(dst[40:48], e.nameHash)
	binary.LittleEndian.PutUint32(dst[48:52], uint32(e.length))
	binary.LittleEndian.PutUint32(dst[52:56], uint32(e.respLen))
	binary.LittleEndian.PutUint16(dst[56:58], e.kindID)
	binary.LittleEndian.PutUint16(dst[58:60], e.nameLen)
	binary.LittleEndian.PutUint16(dst[60:62], e.clockID)
	dst[62] = e.flags
	dst[63] = e.protoFlags
}

func decodeCompactEntry(src []byte) compactEntry {
	return compactEntry{
		reqTsNano:   int64(binary.LittleEndian.Uint64(src[0:8])),
		resTsNano:   int64(binary.LittleEndian.Uint64(src[8:16])),
		placeTsNano: int64(binary.LittleEndian.Uint64(src[16:24])),
		off:         int64(binary.LittleEndian.Uint64(src[24:32])),
		respOff:     int64(binary.LittleEndian.Uint64(src[32:40])),
		nameHash:    binary.LittleEndian.Uint64(src[40:48]),
		length:      int32(binary.LittleEndian.Uint32(src[48:52])),
		respLen:     int32(binary.LittleEndian.Uint32(src[52:56])),
		kindID:      binary.LittleEndian.Uint16(src[56:58]),
		nameLen:     binary.LittleEndian.Uint16(src[58:60]),
		clockID:     binary.LittleEndian.Uint16(src[60:62]),
		flags:       src[62],
		protoFlags:  src[63],
	}
}

type indexSegmentHeader struct {
	minPlaceTs   int64
	maxPlaceTs   int64
	minReqTs     int64
	maxReqTs     int64
	startIdx     int32
	count        int32
	spilledCount int32
	fileOff      int64
	entriesBytes int32
	namesBytes   int32
}

type nameBucketHeader struct {
	fileOff int64
	count   int32
}

type loadedIndexSegment struct {
	segIdx   int
	entries  []compactEntry
	nameOffs []uint32
	nameSlab []byte
	ramBytes int64
}

func (s *loadedIndexSegment) nameOf(i int) string {
	off := s.nameOffs[i]
	n := uint32(s.entries[i].nameLen)
	return string(s.nameSlab[off : off+n])
}

func (s *loadedIndexSegment) nameEquals(i int, want string) bool {
	if int(s.entries[i].nameLen) != len(want) {
		return false
	}
	off := s.nameOffs[i]
	n := uint32(len(want))
	return string(s.nameSlab[off:off+n]) == want
}

type unsortedRun struct {
	fileOff      int64
	count        int
	entriesBytes int64
	namesBytes   int64
}

type segNameSlot struct {
	hash     uint64
	segIdx   uint32
	localIdx uint16
	off      int64 // tie-break: higher off wins for duplicate names
}

// compactDiskIndex stores DiskMocks entries with zero Go pointers and
// automatically spills sorted time segments to an unlinked temp file whenever
// the index footprint would exceed indexBudget (B/2).
type compactDiskIndex struct {
	budget        int64
	sortByReqTime bool // when true (unfiltered window), canonical order is (reqTsNano, off) matching filterConfigMocksMappingMode

	// Interned kind table (small: <= ~20 kinds).
	kinds      []models.Kind
	kindLookup map[models.Kind]uint16
	kindCounts map[models.Kind]int

	// Spilled response metadata (only populated for >= 8 KiB spilled responses).
	spilledMeta map[int64]spilledRespMeta

	// Sparse map of pre-set non-zero TestModeInfo.SortOrder keyed by entry offset
	// (0 bytes when mocks carry SortOrder == 0), so merged walk keys are exact
	// {preSetSortOrder or g+1, g}.
	preSetSortOrders map[int64]int64

	totalCount      int
	spilledCount    int
	earliestReqNano int64
	hasEarliestReq  bool
	anyAnswerPlaced bool

	// In-memory flat buffer (used while unsegmented, or as staging chunk before
	// flushing a run when ingesting above budget).
	entries  []compactEntry
	nameOffs []uint32
	addSeqs  []uint32 // monotonic Add sequence for keyIndex translation (cleared on finalize)
	nameSlab []byte

	// Flat sorted name lookup built at Finalize() when unsegmented: parallel
	// pointer-free slices sorted by (nameHash asc, entry.off desc).
	flatNameHashes []uint64
	flatNameIdx    []int32
	flatHasDupName bool

	// Unsorted runs spilled during Add() when raw entries exceed budget/2.
	runFile *os.File
	runPath string
	runOff  int64
	runs    []unsortedRun

	// Finalized time-segmented index on disk.
	segmented      bool
	segHasDupNames bool
	idxFile        *os.File
	idxPath        string
	segments       []indexSegmentHeader
	nameBuckets    [nameBucketCount]nameBucketHeader

	// Bounded LRU cache of loaded segments (MRU at end).
	segCache      []*loadedIndexSegment
	segCacheBytes int64

	// Pointer-free multi-key inverted index (replaces DiskMocks.byKey and
	// serves off-heap window backstop lookups).
	keyIndex *compactKeyIndex
}

func newCompactDiskIndex(budget int64) *compactDiskIndex {
	return &compactDiskIndex{
		budget:     budget,
		kindLookup: make(map[models.Kind]uint16),
		kindCounts: make(map[models.Kind]int),
		keyIndex:   newCompactKeyIndex(budget / 2),
	}
}

func (c *compactDiskIndex) kindIDOf(k models.Kind) (uint16, bool) {
	id, ok := c.kindLookup[k]
	return id, ok
}

func (c *compactDiskIndex) internKind(k models.Kind) uint16 {
	if id, ok := c.kindLookup[k]; ok {
		return id
	}
	id := uint16(len(c.kinds))
	c.kinds = append(c.kinds, k)
	c.kindLookup[k] = id
	return id
}

func (c *compactDiskIndex) toDiskEntry(ce compactEntry) diskEntry {
	var meta *spilledRespMeta
	if ce.flags&compactFlagSpilledMeta != 0 && c.spilledMeta != nil {
		if m, ok := c.spilledMeta[ce.respOff]; ok {
			cp := m
			meta = &cp
		}
	}
	return diskEntry{
		reqTsNano:         ce.reqTsNano,
		resTsNano:         ce.resTsNano,
		placeTsNano:       ce.placeTsNano,
		off:               ce.off,
		length:            int(ce.length),
		respOff:           ce.respOff,
		respLen:           int(ce.respLen),
		respMeta:          meta,
		messageDelivery:   ce.flags&compactFlagDelivery != 0,
		coldExcluded:      ce.protoFlags&compactProtoFlagColdExcluded != 0 || ce.flags&(compactFlagDelivery|compactFlagProtocolPhase) != 0,
		startupDeclarable: ce.protoFlags&compactProtoFlagStartupDeclarable != 0,
		appStartExempt:    ce.protoFlags&compactProtoFlagAppStartExempt != 0,
		bgScope:           ce.protoFlags&compactProtoFlagBgScope != 0,
		reqKeyPinned:      ce.protoFlags&compactProtoFlagReqKeyPinned != 0,
	}
}

func (c *compactDiskIndex) flatRAMBytes() int64 {
	return int64(len(c.entries))*compactEntryDiskBytes +
		int64(len(c.nameOffs))*4 +
		int64(len(c.addSeqs))*4 +
		int64(len(c.nameSlab)) +
		int64(len(c.flatNameHashes))*8 +
		int64(len(c.flatNameIdx))*4
}

func (c *compactDiskIndex) ramBytes() int64 {
	b := c.flatRAMBytes() +
		int64(len(c.segments))*64 +
		c.segCacheBytes +
		int64(len(c.spilledMeta))*56
	if c.segmented {
		b += nameBucketCount * 16
	}
	if c.keyIndex != nil {
		b += c.keyIndex.ramBytes()
	}
	return b
}

func (c *compactDiskIndex) add(m *models.Mock, e diskEntry, meta compactAddMeta) error {
	if c.segmented {
		// Unseal back into runs if Add is called after Finalize (rare).
		if err := c.unsealToRuns(); err != nil {
			return err
		}
	} else if len(c.flatNameHashes) > 0 {
		// Re-opening a finalized flat index for additional Add() calls:
		// restore sequential addSeqs 0..N-1 matching current finalized globalIdx
		// and unseal keyIndex so existing postings stay aligned.
		if c.keyIndex != nil {
			if err := c.keyIndex.unseal(); err != nil {
				return err
			}
		}
		c.addSeqs = make([]uint32, len(c.entries))
		for i := range c.entries {
			c.addSeqs[i] = uint32(i)
		}
	}
	c.flatNameHashes = nil
	c.flatNameIdx = nil
	c.flatHasDupName = false

	var flags uint8
	if e.messageDelivery {
		flags |= compactFlagDelivery
	}
	if e.respMeta != nil && e.respOff >= 0 {
		flags |= compactFlagSpilledMeta
		if c.spilledMeta == nil {
			c.spilledMeta = make(map[int64]spilledRespMeta)
		}
		c.spilledMeta[e.respOff] = *e.respMeta
	}
	if meta.protocolPhase {
		flags |= compactFlagProtocolPhase
	}
	if meta.hasClock {
		flags |= compactFlagHasClock
	}
	if meta.listedKind {
		flags |= compactFlagListedKind
	}
	if meta.pinned {
		flags |= compactFlagPinned
	}
	flags |= (uint8(m.TestModeInfo.Lifetime) & 0x3) << compactFlagLifetimeShift

	name := m.Name
	if len(name) > 65535 {
		name = name[:65535]
	}
	addSeq := uint32(c.totalCount)
	protoFlags := meta.protoFlags &^ (compactProtoFlagReqKeyPinned | compactProtoFlagBgScope | compactProtoFlagColdExcluded | compactProtoFlagStartupDeclarable | compactProtoFlagAppStartExempt)
	if e.reqKeyPinned {
		protoFlags |= compactProtoFlagReqKeyPinned
	}
	if e.bgScope {
		protoFlags |= compactProtoFlagBgScope
	}
	if e.coldExcluded {
		protoFlags |= compactProtoFlagColdExcluded
	}
	if e.startupDeclarable || models.StartupDeclarable(m) {
		protoFlags |= compactProtoFlagStartupDeclarable
	}
	if e.appStartExempt {
		protoFlags |= compactProtoFlagAppStartExempt
	}
	ce := compactEntry{
		reqTsNano:   e.reqTsNano,
		resTsNano:   e.resTsNano,
		placeTsNano: e.placeTsNano,
		off:         e.off,
		respOff:     e.respOff,
		nameHash:    fnv1a64(name),
		length:      int32(e.length),
		respLen:     int32(e.respLen),
		kindID:      c.internKind(m.Kind),
		nameLen:     uint16(len(name)),
		clockID:     meta.clockID,
		flags:       flags,
		protoFlags:  protoFlags,
	}
	c.kindCounts[m.Kind]++
	c.totalCount++
	if e.respOff >= 0 {
		c.spilledCount++
	}
	if e.reqTsNano != 0 && (!c.hasEarliestReq || e.reqTsNano < c.earliestReqNano) {
		c.earliestReqNano = e.reqTsNano
		c.hasEarliestReq = true
	}
	if e.placeTsNano != e.reqTsNano {
		c.anyAnswerPlaced = true
	}

	if m.TestModeInfo.SortOrder != 0 {
		if c.preSetSortOrders == nil {
			c.preSetSortOrders = make(map[int64]int64)
		}
		c.preSetSortOrders[e.off] = m.TestModeInfo.SortOrder
	}
	c.nameOffs = append(c.nameOffs, uint32(len(c.nameSlab)))
	c.addSeqs = append(c.addSeqs, addSeq)
	c.nameSlab = append(c.nameSlab, name...)
	c.entries = append(c.entries, ce)

	if c.keyIndex != nil {
		for _, rk := range meta.requestKeys {
			if err := c.keyIndex.addKey(addSeq, rk, false); err != nil {
				return err
			}
		}
		for _, wk := range meta.windowKeys {
			if err := c.keyIndex.addKey(addSeq, wk, true); err != nil {
				return err
			}
		}
	}

	// Bound ingestion RAM: if the buffered entries would push past half the
	// index budget (or hit segment size while already spilling), flush a sorted
	// run to disk immediately so 1M+ ingestion never spikes above budget.
	if c.budget > 0 {
		spillThreshold := c.budget / 2
		if spillThreshold < 256<<10 {
			spillThreshold = 256 << 10
		}
		if (len(c.runs) > 0 && len(c.entries) >= indexSegmentEntries) ||
			(len(c.entries) >= 1024 && c.flatRAMBytes() > spillThreshold) ||
			len(c.nameSlab) > (1<<30) {
			if err := c.flushRun(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *compactDiskIndex) unsealToRuns() error {
	if c.keyIndex != nil {
		if err := c.keyIndex.unseal(); err != nil {
			return err
		}
	}
	// Move existing finalized segments back as sorted runs in runFile.
	// Segments are streamed in globalIdx order 0..N-1, so new addSeq == globalIdx.
	var seq uint32
	for i := range c.segments {
		seg, err := c.loadSegment(i)
		if err != nil {
			return err
		}
		c.entries = append(c.entries[:0], seg.entries...)
		c.nameOffs = append(c.nameOffs[:0], seg.nameOffs...)
		c.addSeqs = c.addSeqs[:0]
		for range seg.entries {
			c.addSeqs = append(c.addSeqs, seq)
			seq++
		}
		c.nameSlab = append(c.nameSlab[:0], seg.nameSlab...)
		if err := c.flushRun(); err != nil {
			return err
		}
	}
	c.entries = nil
	c.nameOffs = nil
	c.addSeqs = nil
	c.nameSlab = nil
	c.segments = nil
	c.segCache = nil
	c.segCacheBytes = 0
	c.segmented = false
	c.closeIdxFile()
	return nil
}

func (c *compactDiskIndex) ensureRunFile() error {
	if c.runFile != nil {
		return nil
	}
	f, err := os.CreateTemp("", "keploy-diskidx-runs-*.bin")
	if err != nil {
		return fmt.Errorf("disk index: create run file: %w", err)
	}
	p := f.Name()
	if os.Remove(p) == nil {
		p = ""
	}
	c.runFile = f
	c.runPath = p
	c.runOff = 0
	return nil
}

func (c *compactDiskIndex) flushRun() error {
	if len(c.entries) == 0 {
		return nil
	}
	if err := c.ensureRunFile(); err != nil {
		return err
	}
	// Sort this run by (placeTsNano, off) before flushing.
	c.sortFlatEntries()

	n := len(c.entries)
	entBytes := n * compactEntryDiskBytes
	seqBytes := n * 4
	buf := make([]byte, entBytes+seqBytes+len(c.nameSlab))
	for i, ce := range c.entries {
		encodeCompactEntry(buf[i*compactEntryDiskBytes:(i+1)*compactEntryDiskBytes], ce)
	}
	for i := 0; i < n; i++ {
		var seq uint32
		if i < len(c.addSeqs) {
			seq = c.addSeqs[i]
		}
		off := entBytes + i*4
		binary.LittleEndian.PutUint32(buf[off:off+4], seq)
	}
	namePos := entBytes + seqBytes
	for i, ce := range c.entries {
		off := c.nameOffs[i]
		ln := uint32(ce.nameLen)
		copy(buf[namePos:namePos+int(ln)], c.nameSlab[off:off+ln])
		namePos += int(ln)
	}
	if _, err := c.runFile.WriteAt(buf[:namePos], c.runOff); err != nil {
		return fmt.Errorf("disk index: write run: %w", err)
	}
	c.runs = append(c.runs, unsortedRun{
		fileOff:      c.runOff,
		count:        n,
		entriesBytes: int64(entBytes),
		namesBytes:   int64(namePos - (entBytes + seqBytes)),
	})
	c.runOff += int64(namePos)
	c.entries = c.entries[:0]
	c.nameOffs = c.nameOffs[:0]
	c.addSeqs = c.addSeqs[:0]
	c.nameSlab = c.nameSlab[:0]
	return nil
}

func (c *compactDiskIndex) entrySortTs(ce compactEntry) int64 {
	if c.sortByReqTime {
		return ce.reqTsNano
	}
	return ce.placeTsNano
}

// sortFlatEntries sorts c.entries (and c.nameOffs / c.addSeqs in lockstep) by
// (placeTsNano, off), or by (reqTsNano, off) when sortByReqTime is enabled.
func (c *compactDiskIndex) sortFlatEntries() {
	n := len(c.entries)
	if n <= 1 {
		return
	}
	order := make([]int32, n)
	for i := range order {
		order[i] = int32(i)
	}
	slices.SortFunc(order, func(a, b int32) int {
		ea, eb := c.entries[a], c.entries[b]
		if cmpVal := cmp.Compare(c.entrySortTs(ea), c.entrySortTs(eb)); cmpVal != 0 {
			return cmpVal
		}
		return cmp.Compare(ea.off, eb.off)
	})
	newEnt := make([]compactEntry, n)
	newOffs := make([]uint32, n)
	var newSeqs []uint32
	if len(c.addSeqs) == n {
		newSeqs = make([]uint32, n)
	}
	for i, idx := range order {
		newEnt[i] = c.entries[idx]
		newOffs[i] = c.nameOffs[idx]
		if newSeqs != nil {
			newSeqs[i] = c.addSeqs[idx]
		}
	}
	c.entries = newEnt
	c.nameOffs = newOffs
	c.addSeqs = newSeqs
}

func (c *compactDiskIndex) finalize() error {
	if len(c.runs) > 0 {
		return c.finalizeSegmented()
	}
	// Check if flat index (including the 12 B/entry sorted name index) fits in budget.
	projected := c.flatRAMBytes() + int64(len(c.entries))*12
	if c.budget > 0 && len(c.entries) > 0 && projected > c.budget {
		if err := c.flushRun(); err != nil {
			return err
		}
		return c.finalizeSegmented()
	}
	c.sortFlatEntries()
	c.buildFlatNameIndex()
	if c.keyIndex != nil {
		seqToGlobal := make([]uint32, c.totalCount)
		for i, seq := range c.addSeqs {
			if int(seq) < len(seqToGlobal) {
				seqToGlobal[seq] = uint32(i)
			}
		}
		keyBudget := c.budget / 2
		if keyBudget <= 0 && c.budget > 0 {
			keyBudget = c.budget
		}
		if err := c.keyIndex.finalize(seqToGlobal, keyBudget); err != nil {
			return err
		}
	}
	c.addSeqs = nil
	return nil
}

func (c *compactDiskIndex) buildFlatNameIndex() {
	n := len(c.entries)
	if n == 0 {
		c.flatNameHashes = nil
		c.flatNameIdx = nil
		c.flatHasDupName = false
		return
	}
	idx := make([]int32, n)
	for i := range idx {
		idx[i] = int32(i)
	}
	slices.SortFunc(idx, func(a, b int32) int {
		ea, eb := c.entries[a], c.entries[b]
		if cmpVal := cmp.Compare(ea.nameHash, eb.nameHash); cmpVal != 0 {
			return cmpVal
		}
		// Higher offset first so re-added mock names resolve to the latest Add.
		return cmp.Compare(eb.off, ea.off)
	})
	hashes := make([]uint64, n)
	hasDup := false
	for i, pos := range idx {
		h := c.entries[pos].nameHash
		hashes[i] = h
		if i > 0 && h == hashes[i-1] {
			hasDup = true
		}
	}
	c.flatNameHashes = hashes
	c.flatNameIdx = idx
	c.flatHasDupName = hasDup
}

type runReader struct {
	f             *os.File
	run           unsortedRun
	sortByReqTime bool
	pos           int
	seqOff        int64
	nameOff       int64
	entBuf        []byte
	seqBuf        [4]byte
	curEntry      compactEntry
	curSeq        uint32
	curName       []byte
	hasCur        bool
}

func newRunReader(f *os.File, run unsortedRun, sortByReqTime bool) (*runReader, error) {
	seqOff := run.fileOff + run.entriesBytes
	r := &runReader{
		f:             f,
		run:           run,
		sortByReqTime: sortByReqTime,
		seqOff:        seqOff,
		nameOff:       seqOff + int64(run.count)*4,
		entBuf:        make([]byte, compactEntryDiskBytes),
	}
	if err := r.advance(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *runReader) advance() error {
	if r.pos >= r.run.count {
		r.hasCur = false
		return nil
	}
	entOff := r.run.fileOff + int64(r.pos)*compactEntryDiskBytes
	if _, err := r.f.ReadAt(r.entBuf, entOff); err != nil {
		return err
	}
	r.curEntry = decodeCompactEntry(r.entBuf)
	if _, err := r.f.ReadAt(r.seqBuf[:], r.seqOff+int64(r.pos)*4); err != nil {
		return err
	}
	r.curSeq = binary.LittleEndian.Uint32(r.seqBuf[:])
	ln := int(r.curEntry.nameLen)
	if cap(r.curName) < ln {
		r.curName = make([]byte, ln)
	} else {
		r.curName = r.curName[:ln]
	}
	if ln > 0 {
		if _, err := r.f.ReadAt(r.curName, r.nameOff); err != nil {
			return err
		}
		r.nameOff += int64(ln)
	}
	r.pos++
	r.hasCur = true
	return nil
}

type mergeHeap []*runReader

func (h mergeHeap) Len() int { return len(h) }
func (h mergeHeap) Less(i, j int) bool {
	a, b := h[i].curEntry, h[j].curEntry
	ta, tb := a.placeTsNano, b.placeTsNano
	if h[i].sortByReqTime {
		ta, tb = a.reqTsNano, b.reqTsNano
	}
	if ta != tb {
		return ta < tb
	}
	return a.off < b.off
}
func (h mergeHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *mergeHeap) Push(x any)   { *h = append(*h, x.(*runReader)) }
func (h *mergeHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	old[n-1] = nil
	*h = old[:n-1]
	return x
}

func (c *compactDiskIndex) finalizeSegmented() error {
	if len(c.entries) > 0 {
		if err := c.flushRun(); err != nil {
			return err
		}
	}
	f, err := os.CreateTemp("", "keploy-diskidx-seg-*.bin")
	if err != nil {
		return fmt.Errorf("disk index: create segment file: %w", err)
	}
	p := f.Name()
	if os.Remove(p) == nil {
		p = ""
	}

	// Open readers for all sorted runs and k-way merge into fixed-size segments.
	var mh mergeHeap
	for _, run := range c.runs {
		rr, err := newRunReader(c.runFile, run, c.sortByReqTime)
		if err != nil {
			_ = f.Close()
			_ = removeIfNamed(p)
			return err
		}
		if rr.hasCur {
			mh = append(mh, rr)
		}
	}
	heap.Init(&mh)

	// Per-bucket temp slices for segmented name lookup; written to idxFile right
	// after the time segments so RAM is freed immediately.
	var buckets [nameBucketCount][]segNameSlot

	segEnt := make([]compactEntry, 0, indexSegmentEntries)
	segNameSlab := make([]byte, 0, indexSegmentEntries*24)
	var segments []indexSegmentHeader
	var writeOff int64
	var globalStart int32

	flushSeg := func() error {
		if len(segEnt) == 0 {
			return nil
		}
		segIdx := uint32(len(segments))
		entBytes := len(segEnt) * compactEntryDiskBytes
		buf := make([]byte, entBytes+len(segNameSlab))
		minPlace, maxPlace := segEnt[0].placeTsNano, segEnt[0].placeTsNano
		minReq, maxReq := segEnt[0].reqTsNano, segEnt[0].reqTsNano
		var spilled int32
		for i, ce := range segEnt {
			encodeCompactEntry(buf[i*compactEntryDiskBytes:(i+1)*compactEntryDiskBytes], ce)
			if ce.placeTsNano < minPlace {
				minPlace = ce.placeTsNano
			}
			if ce.placeTsNano > maxPlace {
				maxPlace = ce.placeTsNano
			}
			if ce.reqTsNano < minReq {
				minReq = ce.reqTsNano
			}
			if ce.reqTsNano > maxReq {
				maxReq = ce.reqTsNano
			}
			if ce.respOff >= 0 {
				spilled++
			}
			b := ce.nameHash & (nameBucketCount - 1)
			buckets[b] = append(buckets[b], segNameSlot{
				hash:     ce.nameHash,
				segIdx:   segIdx,
				localIdx: uint16(i),
				off:      ce.off,
			})
		}
		copy(buf[entBytes:], segNameSlab)
		if _, err := f.WriteAt(buf, writeOff); err != nil {
			return fmt.Errorf("disk index: write segment: %w", err)
		}
		segments = append(segments, indexSegmentHeader{
			minPlaceTs:   minPlace,
			maxPlaceTs:   maxPlace,
			minReqTs:     minReq,
			maxReqTs:     maxReq,
			startIdx:     globalStart,
			count:        int32(len(segEnt)),
			spilledCount: spilled,
			fileOff:      writeOff,
			entriesBytes: int32(entBytes),
			namesBytes:   int32(len(segNameSlab)),
		})
		writeOff += int64(len(buf))
		globalStart += int32(len(segEnt))
		segEnt = segEnt[:0]
		segNameSlab = segNameSlab[:0]
		return nil
	}

	// Cap segment size so at least 1 segment always fits inside c.budget.
	maxSegEntries := indexSegmentEntries
	if c.budget > 0 {
		// ~96 B/entry loaded in RAM (64 B entry + 4 B off + ~28 B name)
		fit := int(c.budget / 128)
		if fit < 64 {
			fit = 64
		}
		if fit < maxSegEntries {
			maxSegEntries = fit
		}
	}

	var seqToGlobal []uint32
	if c.keyIndex != nil && c.keyIndex.totalPostings > 0 {
		seqToGlobal = make([]uint32, c.totalCount)
	}
	var mergedIdx uint32
	for mh.Len() > 0 {
		rr := heap.Pop(&mh).(*runReader)
		if seqToGlobal != nil && int(rr.curSeq) < len(seqToGlobal) {
			seqToGlobal[rr.curSeq] = mergedIdx
		}
		mergedIdx++
		segEnt = append(segEnt, rr.curEntry)
		segNameSlab = append(segNameSlab, rr.curName...)
		if err := rr.advance(); err != nil {
			_ = f.Close()
			_ = removeIfNamed(p)
			return err
		}
		if rr.hasCur {
			heap.Push(&mh, rr)
		}
		if len(segEnt) >= maxSegEntries {
			if err := flushSeg(); err != nil {
				_ = f.Close()
				_ = removeIfNamed(p)
				return err
			}
		}
	}
	if err := flushSeg(); err != nil {
		_ = f.Close()
		_ = removeIfNamed(p)
		return err
	}

	if c.keyIndex != nil {
		keyBudget := c.budget / 2
		if keyBudget <= 0 && c.budget > 0 {
			keyBudget = c.budget
		}
		if err := c.keyIndex.finalize(seqToGlobal, keyBudget); err != nil {
			_ = f.Close()
			_ = removeIfNamed(p)
			return err
		}
	}

	// Write the 256 sorted name-hash buckets to idxFile.
	var bucketHeaders [nameBucketCount]nameBucketHeader
	hasDupHash := false
	for b := 0; b < nameBucketCount; b++ {
		sl := buckets[b]
		if len(sl) == 0 {
			continue
		}
		slices.SortFunc(sl, func(a, bb segNameSlot) int {
			if cmpVal := cmp.Compare(a.hash, bb.hash); cmpVal != 0 {
				return cmpVal
			}
			// Latest offset first for duplicate names.
			return cmp.Compare(bb.off, a.off)
		})
		for i := 1; i < len(sl); i++ {
			if sl[i].hash == sl[i-1].hash {
				hasDupHash = true
				break
			}
		}
		buf := make([]byte, len(sl)*nameSlotDiskBytes)
		for i, s := range sl {
			base := i * nameSlotDiskBytes
			binary.LittleEndian.PutUint64(buf[base:base+8], s.hash)
			binary.LittleEndian.PutUint32(buf[base+8:base+12], s.segIdx)
			binary.LittleEndian.PutUint16(buf[base+12:base+14], s.localIdx)
		}
		if _, err := f.WriteAt(buf, writeOff); err != nil {
			_ = f.Close()
			_ = removeIfNamed(p)
			return fmt.Errorf("disk index: write name bucket: %w", err)
		}
		bucketHeaders[b] = nameBucketHeader{fileOff: writeOff, count: int32(len(sl))}
		writeOff += int64(len(buf))
		buckets[b] = nil
	}

	c.closeRunFile()
	c.closeIdxFile()
	c.idxFile = f
	c.idxPath = p
	c.segments = segments
	c.nameBuckets = bucketHeaders
	c.segmented = true
	c.segHasDupNames = hasDupHash
	c.entries = nil
	c.nameOffs = nil
	c.nameSlab = nil
	c.flatNameHashes = nil
	c.flatNameIdx = nil
	c.segCache = nil
	c.segCacheBytes = 0
	return nil
}

func (c *compactDiskIndex) loadSegment(segIdx int) (*loadedIndexSegment, error) {
	// Check LRU cache (MRU at end).
	for i, s := range c.segCache {
		if s.segIdx == segIdx {
			if i < len(c.segCache)-1 {
				copy(c.segCache[i:], c.segCache[i+1:])
				c.segCache[len(c.segCache)-1] = s
			}
			return s, nil
		}
	}
	hdr := c.segments[segIdx]
	totalLen := int(hdr.entriesBytes) + int(hdr.namesBytes)
	raw := make([]byte, totalLen)
	if _, err := c.idxFile.ReadAt(raw, hdr.fileOff); err != nil {
		return nil, fmt.Errorf("disk index: read segment %d: %w", segIdx, err)
	}
	cnt := int(hdr.count)
	entries := make([]compactEntry, cnt)
	nameOffs := make([]uint32, cnt)
	var namePos uint32
	for i := 0; i < cnt; i++ {
		ce := decodeCompactEntry(raw[i*compactEntryDiskBytes : (i+1)*compactEntryDiskBytes])
		entries[i] = ce
		nameOffs[i] = namePos
		namePos += uint32(ce.nameLen)
	}
	nameSlab := make([]byte, int(hdr.namesBytes))
	copy(nameSlab, raw[int(hdr.entriesBytes):])

	ramBytes := int64(cnt)*(compactEntryDiskBytes+4) + int64(len(nameSlab))
	seg := &loadedIndexSegment{
		segIdx:   segIdx,
		entries:  entries,
		nameOffs: nameOffs,
		nameSlab: nameSlab,
		ramBytes: ramBytes,
	}

	// Evict oldest cached segments to stay within budget (always keeping at
	// least the newly loaded segment so the caller's pointer stays valid).
	maxCache := c.budget - int64(len(c.segments))*64 - nameBucketCount*16
	if maxCache < ramBytes {
		maxCache = ramBytes
	}
	for len(c.segCache) > 0 && c.segCacheBytes+ramBytes > maxCache {
		evicted := c.segCache[0]
		c.segCache = c.segCache[1:]
		c.segCacheBytes -= evicted.ramBytes
	}
	c.segCache = append(c.segCache, seg)
	c.segCacheBytes += ramBytes
	return seg, nil
}

func (c *compactDiskIndex) shrinkCache() {
	c.segCache = nil
	c.segCacheBytes = 0
	if c.keyIndex != nil {
		c.keyIndex.shrinkCache()
	}
}

func (c *compactDiskIndex) findByName(name string) (diskEntry, bool, error) {
	if c.totalCount == 0 {
		return diskEntry{}, false, nil
	}
	h := fnv1a64(name)
	if !c.segmented {
		if len(c.flatNameHashes) == len(c.entries) && len(c.entries) > 0 {
			pos := sort.Search(len(c.flatNameHashes), func(i int) bool { return c.flatNameHashes[i] >= h })
			for ; pos < len(c.flatNameHashes) && c.flatNameHashes[pos] == h; pos++ {
				idx := c.flatNameIdx[pos]
				ce := c.entries[idx]
				if int(ce.nameLen) == len(name) {
					off := c.nameOffs[idx]
					if string(c.nameSlab[off:off+uint32(len(name))]) == name {
						return c.toDiskEntry(ce), true, nil
					}
				}
			}
			return diskEntry{}, false, nil
		}
		// Unfinalized flat fallback: reverse scan so latest Add wins.
		for i := len(c.entries) - 1; i >= 0; i-- {
			ce := c.entries[i]
			if ce.nameHash == h && int(ce.nameLen) == len(name) {
				off := c.nameOffs[i]
				if string(c.nameSlab[off:off+uint32(len(name))]) == name {
					return c.toDiskEntry(ce), true, nil
				}
			}
		}
		return diskEntry{}, false, nil
	}

	bh := c.nameBuckets[h&(nameBucketCount-1)]
	if bh.count == 0 {
		return diskEntry{}, false, nil
	}
	buf := make([]byte, int(bh.count)*nameSlotDiskBytes)
	if _, err := c.idxFile.ReadAt(buf, bh.fileOff); err != nil {
		return diskEntry{}, false, fmt.Errorf("disk index: read name bucket: %w", err)
	}
	cnt := int(bh.count)
	pos := sort.Search(cnt, func(i int) bool {
		return binary.LittleEndian.Uint64(buf[i*nameSlotDiskBytes:i*nameSlotDiskBytes+8]) >= h
	})
	for ; pos < cnt; pos++ {
		base := pos * nameSlotDiskBytes
		if binary.LittleEndian.Uint64(buf[base:base+8]) != h {
			break
		}
		segIdx := int(binary.LittleEndian.Uint32(buf[base+8 : base+12]))
		localIdx := int(binary.LittleEndian.Uint16(buf[base+12 : base+14]))
		seg, err := c.loadSegment(segIdx)
		if err != nil {
			return diskEntry{}, false, err
		}
		if localIdx < len(seg.entries) && seg.nameEquals(localIdx, name) {
			return c.toDiskEntry(seg.entries[localIdx]), true, nil
		}
	}
	return diskEntry{}, false, nil
}

// findMetaByName looks up name in O(log N) (flat) or O(1) hash-bucket
// (segmented) and returns its global index, compact entry, and disk entry.
func (c *compactDiskIndex) findMetaByName(name string) (int, compactEntry, diskEntry, bool, error) {
	if c.totalCount == 0 {
		return -1, compactEntry{}, diskEntry{}, false, nil
	}
	h := fnv1a64(name)
	if !c.segmented {
		if len(c.flatNameHashes) == len(c.entries) && len(c.entries) > 0 {
			pos := sort.Search(len(c.flatNameHashes), func(i int) bool { return c.flatNameHashes[i] >= h })
			for ; pos < len(c.flatNameHashes) && c.flatNameHashes[pos] == h; pos++ {
				idx := int(c.flatNameIdx[pos])
				ce := c.entries[idx]
				if int(ce.nameLen) == len(name) {
					off := c.nameOffs[idx]
					if string(c.nameSlab[off:off+uint32(len(name))]) == name {
						return idx, ce, c.toDiskEntry(ce), true, nil
					}
				}
			}
			return -1, compactEntry{}, diskEntry{}, false, nil
		}
		for i := len(c.entries) - 1; i >= 0; i-- {
			ce := c.entries[i]
			if ce.nameHash == h && int(ce.nameLen) == len(name) {
				off := c.nameOffs[i]
				if string(c.nameSlab[off:off+uint32(len(name))]) == name {
					return i, ce, c.toDiskEntry(ce), true, nil
				}
			}
		}
		return -1, compactEntry{}, diskEntry{}, false, nil
	}

	bh := c.nameBuckets[h&(nameBucketCount-1)]
	if bh.count == 0 {
		return -1, compactEntry{}, diskEntry{}, false, nil
	}
	buf := make([]byte, int(bh.count)*nameSlotDiskBytes)
	if _, err := c.idxFile.ReadAt(buf, bh.fileOff); err != nil {
		return -1, compactEntry{}, diskEntry{}, false, fmt.Errorf("disk index: read name bucket: %w", err)
	}
	cnt := int(bh.count)
	pos := sort.Search(cnt, func(i int) bool {
		return binary.LittleEndian.Uint64(buf[i*nameSlotDiskBytes:i*nameSlotDiskBytes+8]) >= h
	})
	for ; pos < cnt; pos++ {
		base := pos * nameSlotDiskBytes
		if binary.LittleEndian.Uint64(buf[base:base+8]) != h {
			break
		}
		segIdx := int(binary.LittleEndian.Uint32(buf[base+8 : base+12]))
		localIdx := int(binary.LittleEndian.Uint16(buf[base+12 : base+14]))
		seg, err := c.loadSegment(segIdx)
		if err != nil {
			return -1, compactEntry{}, diskEntry{}, false, err
		}
		if localIdx < len(seg.entries) && seg.nameEquals(localIdx, name) {
			ce := seg.entries[localIdx]
			gIdx := int(c.segments[segIdx].startIdx) + localIdx
			return gIdx, ce, c.toDiskEntry(ce), true, nil
		}
	}
	return -1, compactEntry{}, diskEntry{}, false, nil
}

func (c *compactDiskIndex) entriesInPlaceRange(lo, hi int64) ([]diskEntry, error) {
	var sel []diskEntry
	if !c.segmented {
		i := sort.Search(len(c.entries), func(k int) bool { return c.entries[k].placeTsNano >= lo })
		for ; i < len(c.entries) && c.entries[i].placeTsNano <= hi; i++ {
			sel = append(sel, c.toDiskEntry(c.entries[i]))
		}
		return sel, nil
	}
	// Binary search first segment whose maxPlaceTs >= lo.
	s := sort.Search(len(c.segments), func(k int) bool { return c.segments[k].maxPlaceTs >= lo })
	for ; s < len(c.segments) && c.segments[s].minPlaceTs <= hi; s++ {
		seg, err := c.loadSegment(s)
		if err != nil {
			return nil, err
		}
		i := sort.Search(len(seg.entries), func(k int) bool { return seg.entries[k].placeTsNano >= lo })
		for ; i < len(seg.entries) && seg.entries[i].placeTsNano <= hi; i++ {
			sel = append(sel, c.toDiskEntry(seg.entries[i]))
		}
	}
	return sel, nil
}

func (c *compactDiskIndex) entriesInFlight(lo, hi int64) ([]diskEntry, error) {
	var sel []diskEntry
	if !c.segmented {
		i := sort.Search(len(c.entries), func(k int) bool { return c.entries[k].placeTsNano > lo })
		for ; i < len(c.entries) && c.entries[i].placeTsNano < hi; i++ {
			if ce := c.entries[i]; ce.resTsNano >= hi && ce.resTsNano > 0 {
				sel = append(sel, c.toDiskEntry(ce))
			}
		}
		return sel, nil
	}
	s := sort.Search(len(c.segments), func(k int) bool { return c.segments[k].maxPlaceTs > lo })
	for ; s < len(c.segments) && c.segments[s].minPlaceTs < hi; s++ {
		seg, err := c.loadSegment(s)
		if err != nil {
			return nil, err
		}
		i := sort.Search(len(seg.entries), func(k int) bool { return seg.entries[k].placeTsNano > lo })
		for ; i < len(seg.entries) && seg.entries[i].placeTsNano < hi; i++ {
			if ce := seg.entries[i]; ce.resTsNano >= hi && ce.resTsNano > 0 {
				sel = append(sel, c.toDiskEntry(ce))
			}
		}
	}
	return sel, nil
}

func (c *compactDiskIndex) countBefore(cut int64) (int, error) {
	if !c.segmented {
		return sort.Search(len(c.entries), func(k int) bool { return c.entries[k].placeTsNano >= cut }), nil
	}
	count := 0
	for s := 0; s < len(c.segments) && c.segments[s].minPlaceTs < cut; s++ {
		hdr := c.segments[s]
		if hdr.maxPlaceTs < cut {
			count += int(hdr.count)
			continue
		}
		seg, err := c.loadSegment(s)
		if err != nil {
			return 0, err
		}
		count += sort.Search(len(seg.entries), func(k int) bool { return seg.entries[k].placeTsNano >= cut })
		return count, nil
	}
	return count, nil
}

func (c *compactDiskIndex) entriesBefore(cut int64) ([]diskEntry, error) {
	var sel []diskEntry
	if !c.segmented {
		i := sort.Search(len(c.entries), func(k int) bool { return c.entries[k].placeTsNano >= cut })
		if i == 0 {
			return nil, nil
		}
		sel = make([]diskEntry, i)
		for k := 0; k < i; k++ {
			sel[k] = c.toDiskEntry(c.entries[k])
		}
		return sel, nil
	}
	for s := 0; s < len(c.segments) && c.segments[s].minPlaceTs < cut; s++ {
		seg, err := c.loadSegment(s)
		if err != nil {
			return nil, err
		}
		for _, ce := range seg.entries {
			if ce.placeTsNano >= cut {
				return sel, nil
			}
			sel = append(sel, c.toDiskEntry(ce))
		}
	}
	return sel, nil
}

func (c *compactDiskIndex) entryAt(globalIdx int) (diskEntry, error) {
	if !c.segmented {
		return c.toDiskEntry(c.entries[globalIdx]), nil
	}
	s := sort.Search(len(c.segments), func(k int) bool {
		return int(c.segments[k].startIdx+c.segments[k].count) > globalIdx
	})
	seg, err := c.loadSegment(s)
	if err != nil {
		return diskEntry{}, err
	}
	return c.toDiskEntry(seg.entries[globalIdx-int(c.segments[s].startIdx)]), nil
}

func (c *compactDiskIndex) entryWithNameAt(globalIdx int) (string, compactEntry, diskEntry, error) {
	if !c.segmented {
		ce := c.entries[globalIdx]
		off := c.nameOffs[globalIdx]
		name := string(c.nameSlab[off : off+uint32(ce.nameLen)])
		return name, ce, c.toDiskEntry(ce), nil
	}
	s := sort.Search(len(c.segments), func(k int) bool {
		return int(c.segments[k].startIdx+c.segments[k].count) > globalIdx
	})
	seg, err := c.loadSegment(s)
	if err != nil {
		return "", compactEntry{}, diskEntry{}, err
	}
	local := globalIdx - int(c.segments[s].startIdx)
	ce := seg.entries[local]
	return seg.nameOf(local), ce, c.toDiskEntry(ce), nil
}

func (c *compactDiskIndex) hasDupNames() bool {
	if c.segmented {
		return c.segHasDupNames
	}
	return c.flatHasDupName
}

func (c *compactDiskIndex) allEntries() ([]diskEntry, error) {
	if !c.segmented {
		sel := make([]diskEntry, len(c.entries))
		for i, ce := range c.entries {
			sel[i] = c.toDiskEntry(ce)
		}
		return sel, nil
	}
	sel := make([]diskEntry, 0, c.totalCount)
	for s := range c.segments {
		seg, err := c.loadSegment(s)
		if err != nil {
			return nil, err
		}
		for _, ce := range seg.entries {
			sel = append(sel, c.toDiskEntry(ce))
		}
	}
	return sel, nil
}

func (c *compactDiskIndex) entriesReqBefore(cut int64) ([]diskEntry, bool, error) {
	reqOrdered := c.sortByReqTime || !c.anyAnswerPlaced
	if !c.segmented {
		if reqOrdered {
			n := sort.Search(len(c.entries), func(i int) bool {
				return c.entries[i].reqTsNano > cut
			})
			if n == 0 {
				return nil, true, nil
			}
			sel := make([]diskEntry, n)
			for i := 0; i < n; i++ {
				sel[i] = c.toDiskEntry(c.entries[i])
			}
			return sel, true, nil
		}
		var sel []diskEntry
		for _, ce := range c.entries {
			if ce.reqTsNano <= cut {
				sel = append(sel, c.toDiskEntry(ce))
			}
		}
		return sel, false, nil
	}
	var sel []diskEntry
	if reqOrdered {
		for s, hdr := range c.segments {
			if hdr.minReqTs > cut {
				break
			}
			seg, err := c.loadSegment(s)
			if err != nil {
				return nil, false, err
			}
			n := len(seg.entries)
			if hdr.maxReqTs > cut {
				n = sort.Search(len(seg.entries), func(i int) bool {
					return seg.entries[i].reqTsNano > cut
				})
			}
			for i := 0; i < n; i++ {
				sel = append(sel, c.toDiskEntry(seg.entries[i]))
			}
		}
		return sel, true, nil
	}
	for s, hdr := range c.segments {
		if hdr.minReqTs > cut {
			continue
		}
		seg, err := c.loadSegment(s)
		if err != nil {
			return nil, false, err
		}
		for _, ce := range seg.entries {
			if ce.reqTsNano <= cut {
				sel = append(sel, c.toDiskEntry(ce))
			}
		}
	}
	return sel, false, nil
}

func (c *compactDiskIndex) rangeNames(fn func(name string, e diskEntry) bool) error {
	return c.rangeNamesWithMeta(func(name string, _ compactEntry, de diskEntry) bool {
		return fn(name, de)
	})
}

// rangeAllEntries visits every non-empty mock name once (latest Add wins,
// matching rangeNamesWithMeta) AND visits every unnamed mock (name == "")
// individually with a synthetic "__disk_<off>" name so unnamed mocks never
// collapse in flat or segmented compact mode.
func (c *compactDiskIndex) rangeAllEntries(fn func(name string, e diskEntry) bool) error {
	if !c.segmented {
		// Fast path when finalized with unique nameHashes: every entry is unique.
		if len(c.flatNameIdx) == len(c.entries) && len(c.entries) > 0 && !c.flatHasDupName {
			for i, ce := range c.entries {
				off := c.nameOffs[i]
				name := string(c.nameSlab[off : off+uint32(ce.nameLen)])
				de := c.toDiskEntry(ce)
				if name == "" {
					name = fmt.Sprintf("__disk_%d", de.off)
				}
				if !fn(name, de) {
					return nil
				}
			}
			return nil
		}
		// Finalized with duplicates: flatNameIdx is ordered (nameHash asc, off desc),
		// so the first occurrence of any non-empty name is the latest Add.
		if len(c.flatNameIdx) == len(c.entries) && len(c.entries) > 0 {
			seen := make(map[string]struct{}, len(c.entries))
			for _, idx := range c.flatNameIdx {
				ce := c.entries[idx]
				off := c.nameOffs[idx]
				name := string(c.nameSlab[off : off+uint32(ce.nameLen)])
				de := c.toDiskEntry(ce)
				if name == "" {
					if !fn(fmt.Sprintf("__disk_%d", de.off), de) {
						return nil
					}
					continue
				}
				if _, dup := seen[name]; dup {
					continue
				}
				seen[name] = struct{}{}
				if !fn(name, de) {
					return nil
				}
			}
			return nil
		}
		// Unfinalized flat fallback: reverse scan visits highest off first.
		seen := make(map[string]struct{}, len(c.entries))
		for i := len(c.entries) - 1; i >= 0; i-- {
			ce := c.entries[i]
			off := c.nameOffs[i]
			name := string(c.nameSlab[off : off+uint32(ce.nameLen)])
			de := c.toDiskEntry(ce)
			if name == "" {
				if !fn(fmt.Sprintf("__disk_%d", de.off), de) {
					return nil
				}
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			if !fn(name, de) {
				return nil
			}
		}
		return nil
	}
	// Segmented mode with unique hashes: stream segments forward in O(1) RAM.
	if !c.segHasDupNames {
		for s := range c.segments {
			seg, err := c.loadSegment(s)
			if err != nil {
				return err
			}
			for i, ce := range seg.entries {
				name := seg.nameOf(i)
				de := c.toDiskEntry(ce)
				if name == "" {
					name = fmt.Sprintf("__disk_%d", de.off)
				}
				if !fn(name, de) {
					return nil
				}
			}
		}
		return nil
	}
	// Segmented mode with duplicate names/hashes: keep latest Add for non-empty
	// names and keep every unnamed entry individually.
	latest := make(map[string]diskEntry, c.totalCount)
	var unnamed []diskEntry
	for s := range c.segments {
		seg, err := c.loadSegment(s)
		if err != nil {
			return err
		}
		for i, ce := range seg.entries {
			name := seg.nameOf(i)
			de := c.toDiskEntry(ce)
			if name == "" {
				unnamed = append(unnamed, de)
				continue
			}
			if prev, exists := latest[name]; !exists || de.off > prev.off {
				latest[name] = de
			}
		}
	}
	for name, de := range latest {
		if !fn(name, de) {
			return nil
		}
	}
	for _, de := range unnamed {
		if !fn(fmt.Sprintf("__disk_%d", de.off), de) {
			return nil
		}
	}
	return nil
}

func (c *compactDiskIndex) rangeNamesWithMeta(fn func(name string, ce compactEntry, e diskEntry) bool) error {
	if !c.segmented {
		// Fast path when finalized with unique nameHashes: O(1) extra RAM!
		if len(c.flatNameIdx) == len(c.entries) && len(c.entries) > 0 && !c.flatHasDupName {
			for i, ce := range c.entries {
				off := c.nameOffs[i]
				name := string(c.nameSlab[off : off+uint32(ce.nameLen)])
				if !fn(name, ce, c.toDiskEntry(ce)) {
					return nil
				}
			}
			return nil
		}
		// When finalized with duplicates, c.flatNameIdx is ordered by (nameHash asc, off desc),
		// so the first occurrence of any name is always the latest Add (highest off).
		if len(c.flatNameIdx) == len(c.entries) && len(c.entries) > 0 {
			seen := make(map[string]struct{}, len(c.entries))
			for _, idx := range c.flatNameIdx {
				ce := c.entries[idx]
				off := c.nameOffs[idx]
				name := string(c.nameSlab[off : off+uint32(ce.nameLen)])
				if _, dup := seen[name]; dup {
					continue
				}
				seen[name] = struct{}{}
				if !fn(name, ce, c.toDiskEntry(ce)) {
					return nil
				}
			}
			return nil
		}
		// Unfinalized flat fallback: entries are in Add order, so reverse scan
		// visits highest off first.
		seen := make(map[string]struct{}, len(c.entries))
		for i := len(c.entries) - 1; i >= 0; i-- {
			ce := c.entries[i]
			off := c.nameOffs[i]
			name := string(c.nameSlab[off : off+uint32(ce.nameLen)])
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			if !fn(name, ce, c.toDiskEntry(ce)) {
				return nil
			}
		}
		return nil
	}
	// Segmented mode: when no two entries share a nameHash, every name is
	// guaranteed unique so stream segments forward with O(1) extra RAM.
	if !c.segHasDupNames {
		for s := range c.segments {
			seg, err := c.loadSegment(s)
			if err != nil {
				return err
			}
			for i, ce := range seg.entries {
				if !fn(seg.nameOf(i), ce, c.toDiskEntry(ce)) {
					return nil
				}
			}
		}
		return nil
	}
	// Duplicate names/hashes present: resolve each name to its latest Add (highest off).
	type latestRec struct {
		ce compactEntry
		de diskEntry
	}
	latest := make(map[string]latestRec, c.totalCount)
	for s := range c.segments {
		seg, err := c.loadSegment(s)
		if err != nil {
			return err
		}
		for i, ce := range seg.entries {
			name := seg.nameOf(i)
			de := c.toDiskEntry(ce)
			if prev, exists := latest[name]; !exists || de.off > prev.de.off {
				latest[name] = latestRec{ce: ce, de: de}
			}
		}
	}
	for name, rec := range latest {
		if !fn(name, rec.ce, rec.de) {
			return nil
		}
	}
	return nil
}

func (c *compactDiskIndex) rangeKindWithMeta(wantKindID uint16, fn func(name string, ce compactEntry, e diskEntry) bool) error {
	if !c.segmented && len(c.flatNameIdx) == len(c.entries) && len(c.entries) > 0 && !c.flatHasDupName {
		for i, ce := range c.entries {
			if ce.kindID != wantKindID || ce.flags&compactFlagListedKind == 0 {
				continue
			}
			off := c.nameOffs[i]
			name := string(c.nameSlab[off : off+uint32(ce.nameLen)])
			if !fn(name, ce, c.toDiskEntry(ce)) {
				return nil
			}
		}
		return nil
	}
	if c.segmented && !c.segHasDupNames {
		for s := range c.segments {
			seg, err := c.loadSegment(s)
			if err != nil {
				return err
			}
			for i, ce := range seg.entries {
				if ce.kindID != wantKindID || ce.flags&compactFlagListedKind == 0 {
					continue
				}
				if !fn(seg.nameOf(i), ce, c.toDiskEntry(ce)) {
					return nil
				}
			}
		}
		return nil
	}
	return c.rangeNamesWithMeta(func(name string, ce compactEntry, de diskEntry) bool {
		if ce.kindID == wantKindID && ce.flags&compactFlagListedKind != 0 {
			return fn(name, ce, de)
		}
		return true
	})
}

type indexedDiskEntry struct {
	globalIdx int
	name      string
	ce        compactEntry
	de        diskEntry
}

// findGlobalIdxRangeByReqTs returns the half-open canonical index range
// [loIdx, hiIdx) of entries whose reqTsNano is in [loNano, hiNano]. Requires
// c.sortByReqTime == true (entries ordered by (reqTsNano, off)).
func (c *compactDiskIndex) findGlobalIdxRangeByReqTs(loNano, hiNano int64) (int, int, error) {
	if c.totalCount == 0 || hiNano < loNano {
		return 0, 0, nil
	}
	if !c.segmented {
		loIdx := sort.Search(len(c.entries), func(i int) bool {
			return c.entries[i].reqTsNano >= loNano
		})
		hiIdx := sort.Search(len(c.entries), func(i int) bool {
			return c.entries[i].reqTsNano > hiNano
		})
		return loIdx, hiIdx, nil
	}
	// First segment whose maxReqTs >= loNano.
	firstSeg := sort.Search(len(c.segments), func(s int) bool {
		return c.segments[s].maxReqTs >= loNano
	})
	if firstSeg >= len(c.segments) || c.segments[firstSeg].minReqTs > hiNano {
		return 0, 0, nil
	}
	seg, err := c.loadSegment(firstSeg)
	if err != nil {
		return 0, 0, err
	}
	loLocal := sort.Search(len(seg.entries), func(i int) bool {
		return seg.entries[i].reqTsNano >= loNano
	})
	loIdx := int(c.segments[firstSeg].startIdx) + loLocal

	// First segment whose minReqTs > hiNano -> the last matching segment is just before it.
	afterSeg := sort.Search(len(c.segments), func(s int) bool {
		return c.segments[s].minReqTs > hiNano
	})
	lastSeg := afterSeg - 1
	if lastSeg < firstSeg {
		return loIdx, loIdx, nil
	}
	if lastSeg != firstSeg {
		seg, err = c.loadSegment(lastSeg)
		if err != nil {
			return 0, 0, err
		}
	}
	hiLocal := sort.Search(len(seg.entries), func(i int) bool {
		return seg.entries[i].reqTsNano > hiNano
	})
	hiIdx := int(c.segments[lastSeg].startIdx) + hiLocal
	if hiIdx < loIdx {
		hiIdx = loIdx
	}
	return loIdx, hiIdx, nil
}

func (c *compactDiskIndex) rangeEntriesWithIdx(fn func(globalIdx int, name string, ce compactEntry, de diskEntry) bool) error {
	if !c.segmented {
		for i, ce := range c.entries {
			off := c.nameOffs[i]
			name := string(c.nameSlab[off : off+uint32(ce.nameLen)])
			if !fn(i, name, ce, c.toDiskEntry(ce)) {
				return nil
			}
		}
		return nil
	}
	for s, hdr := range c.segments {
		seg, err := c.loadSegment(s)
		if err != nil {
			return err
		}
		base := int(hdr.startIdx)
		for i, ce := range seg.entries {
			if !fn(base+i, seg.nameOf(i), ce, c.toDiskEntry(ce)) {
				return nil
			}
		}
	}
	return nil
}

func (c *compactDiskIndex) pinnedEntriesWithIdx() ([]indexedDiskEntry, error) {
	var sel []indexedDiskEntry
	err := c.rangeEntriesWithIdx(func(g int, name string, ce compactEntry, de diskEntry) bool {
		if ce.flags&compactFlagPinned != 0 {
			sel = append(sel, indexedDiskEntry{globalIdx: g, name: name, ce: ce, de: de})
		}
		return true
	})
	return sel, err
}

func (c *compactDiskIndex) pinnedEntriesForKindsWithIdx(allow func(models.Kind) bool, limit int) ([]indexedDiskEntry, bool, error) {
	if allow == nil {
		return nil, false, nil
	}
	allowedIDs := make(map[uint16]struct{}, len(c.kinds))
	for i, k := range c.kinds {
		if allow(k) {
			allowedIDs[uint16(i)] = struct{}{}
		}
	}
	if len(allowedIDs) == 0 {
		return nil, false, nil
	}
	var sel []indexedDiskEntry
	overflow := false
	err := c.rangeEntriesWithIdx(func(g int, name string, ce compactEntry, de diskEntry) bool {
		if ce.flags&compactFlagPinned == 0 {
			return true
		}
		if _, ok := allowedIDs[ce.kindID]; !ok {
			return true
		}
		if limit > 0 && len(sel) >= limit {
			overflow = true
			return false
		}
		sel = append(sel, indexedDiskEntry{globalIdx: g, name: name, ce: ce, de: de})
		return true
	})
	if err != nil {
		return nil, false, err
	}
	if overflow {
		return nil, true, nil
	}
	return sel, false, nil
}

func (c *compactDiskIndex) reqKeyPinnedEntriesForKindsWithIdx(allow func(models.Kind) bool, limit int) ([]indexedDiskEntry, bool, error) {
	if allow == nil {
		return nil, false, nil
	}
	allowedIDs := make(map[uint16]struct{}, len(c.kinds))
	for i, k := range c.kinds {
		if allow(k) {
			allowedIDs[uint16(i)] = struct{}{}
		}
	}
	if len(allowedIDs) == 0 {
		return nil, false, nil
	}
	var sel []indexedDiskEntry
	overflow := false
	err := c.rangeEntriesWithIdx(func(g int, name string, ce compactEntry, de diskEntry) bool {
		if ce.protoFlags&compactProtoFlagReqKeyPinned == 0 {
			return true
		}
		if _, ok := allowedIDs[ce.kindID]; !ok {
			return true
		}
		if limit > 0 && len(sel) >= limit {
			overflow = true
			return false
		}
		sel = append(sel, indexedDiskEntry{globalIdx: g, name: name, ce: ce, de: de})
		return true
	})
	if err != nil {
		return nil, false, err
	}
	if overflow {
		return nil, true, nil
	}
	return sel, false, nil
}

func (c *compactDiskIndex) kindsPresent() []models.Kind {
	if len(c.kinds) == 0 {
		return nil
	}
	out := make([]models.Kind, len(c.kinds))
	copy(out, c.kinds)
	return out
}

func (c *compactDiskIndex) kindEntriesWithIdx(kind models.Kind) ([]indexedDiskEntry, error) {
	return c.kindEntriesMatchingWithIdx(kind, nil)
}

func (c *compactDiskIndex) kindEntriesMatchingWithIdx(kind models.Kind, keep func(globalIdx int, name string, placeTsNano int64) bool) ([]indexedDiskEntry, error) {
	kindID, ok := c.kindIDOf(kind)
	if !ok {
		return nil, nil
	}
	var sel []indexedDiskEntry
	err := c.rangeEntriesWithIdx(func(g int, name string, ce compactEntry, de diskEntry) bool {
		if ce.kindID == kindID {
			if keep == nil || keep(g, name, de.placeTsNano) {
				sel = append(sel, indexedDiskEntry{globalIdx: g, name: name, ce: ce, de: de})
			}
		}
		return true
	})
	return sel, err
}

func (c *compactDiskIndex) globalRangeEntriesWithIdx(startIdx, endIdx int) ([]indexedDiskEntry, error) {
	if startIdx < 0 {
		startIdx = 0
	}
	if endIdx > c.totalCount {
		endIdx = c.totalCount
	}
	if startIdx >= endIdx {
		return nil, nil
	}
	sel := make([]indexedDiskEntry, 0, endIdx-startIdx)
	if !c.segmented {
		for i := startIdx; i < endIdx; i++ {
			ce := c.entries[i]
			off := c.nameOffs[i]
			name := string(c.nameSlab[off : off+uint32(ce.nameLen)])
			sel = append(sel, indexedDiskEntry{globalIdx: i, name: name, ce: ce, de: c.toDiskEntry(ce)})
		}
		return sel, nil
	}
	s := sort.Search(len(c.segments), func(k int) bool {
		return int(c.segments[k].startIdx+c.segments[k].count) > startIdx
	})
	for ; s < len(c.segments); s++ {
		hdr := c.segments[s]
		base := int(hdr.startIdx)
		if base >= endIdx {
			break
		}
		seg, err := c.loadSegment(s)
		if err != nil {
			return nil, err
		}
		lo := 0
		if startIdx > base {
			lo = startIdx - base
		}
		hi := len(seg.entries)
		if endIdx-base < hi {
			hi = endIdx - base
		}
		for i := lo; i < hi; i++ {
			ce := seg.entries[i]
			sel = append(sel, indexedDiskEntry{globalIdx: base + i, name: seg.nameOf(i), ce: ce, de: c.toDiskEntry(ce)})
		}
	}
	return sel, nil
}

func (c *compactDiskIndex) globalIdxsEntriesWithIdx(idxs []uint32) ([]indexedDiskEntry, error) {
	if len(idxs) == 0 {
		return nil, nil
	}
	sel := make([]indexedDiskEntry, 0, len(idxs))
	for _, g := range idxs {
		gi := int(g)
		if gi < 0 || gi >= c.totalCount {
			continue
		}
		name, ce, de, err := c.entryWithNameAt(gi)
		if err != nil {
			return nil, err
		}
		sel = append(sel, indexedDiskEntry{globalIdx: gi, name: name, ce: ce, de: de})
	}
	return sel, nil
}

func (c *compactDiskIndex) findByNameWithIdx(name string) (indexedDiskEntry, bool, error) {
	if c.totalCount == 0 {
		return indexedDiskEntry{}, false, nil
	}
	h := fnv1a64(name)
	if !c.segmented {
		if len(c.flatNameHashes) == len(c.entries) && len(c.entries) > 0 {
			pos := sort.Search(len(c.flatNameHashes), func(i int) bool { return c.flatNameHashes[i] >= h })
			for ; pos < len(c.flatNameHashes) && c.flatNameHashes[pos] == h; pos++ {
				idx := int(c.flatNameIdx[pos])
				ce := c.entries[idx]
				if int(ce.nameLen) == len(name) {
					off := c.nameOffs[idx]
					if string(c.nameSlab[off:off+uint32(len(name))]) == name {
						return indexedDiskEntry{globalIdx: idx, name: name, ce: ce, de: c.toDiskEntry(ce)}, true, nil
					}
				}
			}
			return indexedDiskEntry{}, false, nil
		}
		for i := len(c.entries) - 1; i >= 0; i-- {
			ce := c.entries[i]
			if ce.nameHash == h && int(ce.nameLen) == len(name) {
				off := c.nameOffs[i]
				if string(c.nameSlab[off:off+uint32(len(name))]) == name {
					return indexedDiskEntry{globalIdx: i, name: name, ce: ce, de: c.toDiskEntry(ce)}, true, nil
				}
			}
		}
		return indexedDiskEntry{}, false, nil
	}
	bh := c.nameBuckets[h&(nameBucketCount-1)]
	if bh.count == 0 {
		return indexedDiskEntry{}, false, nil
	}
	buf := make([]byte, int(bh.count)*nameSlotDiskBytes)
	if _, err := c.idxFile.ReadAt(buf, bh.fileOff); err != nil {
		return indexedDiskEntry{}, false, fmt.Errorf("disk index: read name bucket: %w", err)
	}
	cnt := int(bh.count)
	pos := sort.Search(cnt, func(i int) bool {
		return binary.LittleEndian.Uint64(buf[i*nameSlotDiskBytes:i*nameSlotDiskBytes+8]) >= h
	})
	for ; pos < cnt; pos++ {
		base := pos * nameSlotDiskBytes
		if binary.LittleEndian.Uint64(buf[base:base+8]) != h {
			break
		}
		segIdx := int(binary.LittleEndian.Uint32(buf[base+8 : base+12]))
		localIdx := int(binary.LittleEndian.Uint16(buf[base+12 : base+14]))
		seg, err := c.loadSegment(segIdx)
		if err != nil {
			return indexedDiskEntry{}, false, err
		}
		if localIdx < len(seg.entries) && seg.nameEquals(localIdx, name) {
			g := int(c.segments[segIdx].startIdx) + localIdx
			ce := seg.entries[localIdx]
			return indexedDiskEntry{globalIdx: g, name: name, ce: ce, de: c.toDiskEntry(ce)}, true, nil
		}
	}
	return indexedDiskEntry{}, false, nil
}

func (c *compactDiskIndex) closeRunFile() {
	if c.runFile != nil {
		_ = c.runFile.Close()
		_ = removeIfNamed(c.runPath)
		c.runFile = nil
		c.runPath = ""
		c.runs = nil
	}
}

func (c *compactDiskIndex) closeIdxFile() {
	if c.idxFile != nil {
		_ = c.idxFile.Close()
		_ = removeIfNamed(c.idxPath)
		c.idxFile = nil
		c.idxPath = ""
	}
}

func (c *compactDiskIndex) close() {
	c.closeRunFile()
	c.closeIdxFile()
	if c.keyIndex != nil {
		c.keyIndex.close()
	}
	c.entries = nil
	c.nameOffs = nil
	c.addSeqs = nil
	c.nameSlab = nil
	c.flatNameHashes = nil
	c.flatNameIdx = nil
	c.flatHasDupName = false
	c.segments = nil
	c.segCache = nil
	c.segCacheBytes = 0
	c.spilledMeta = nil
	c.preSetSortOrders = nil
}
