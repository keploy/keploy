package proxy

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"os"
	"slices"
	"sort"
)

const (
	// keyBucketCount is the fixed number of hash partitions for segmented
	// key lookups on disk (1,024 × 16 B = 16 KiB header table in RAM).
	keyBucketCount = 1024

	// keySlotDiskBytes is the fixed binary wire size of one keySlot:
	// keyHash (8) + idx (4) + check (4) = 16 bytes, zero Go pointers.
	keySlotDiskBytes = 16

	// keyRunFlushCount caps the in-memory staging buffer during ingestion
	// (65,536 × 16 B = 1 MiB) before spilling raw postings to an unlinked file.
	keyRunFlushCount = 65536

	// keyFlagWindow marks bit 31 of keySlot.check to separate window backstop
	// keys (1) from models.RequestKeys postings (0) in the same compact index.
	keyFlagWindow uint32 = 1 << 31
	keyCheckMask  uint32 = (1 << 31) - 1

	// keyBucketPasses partitions disk-mode finalization into 8 passes of 128
	// buckets each so finalize peak RAM is <= ~1/8 of total posting bytes.
	keyBucketPasses = 8
)

// KeyCohortSummary reports exact off-heap cohort cardinality and canonical
// order bounds for a single key in O(log bucket) time without decoding mocks.
type KeyCohortSummary struct {
	TotalCount   int
	MinGlobalIdx uint32
	MaxGlobalIdx uint32
}

// keySlot is a 16-byte pointer-free posting entry mapping a 95-bit key hash
// pair to either a staging addSeq (before Finalize) or finalized globalIdx
// (after Finalize).
type keySlot struct {
	keyHash uint64
	idx     uint32
	check   uint32
}

type keyBucketHeader struct {
	fileOff int64
	count   int32
	_       int32
}

type loadedKeyBucket struct {
	bucketIdx int
	slots     []keySlot
	ramBytes  int64
}

func hashKeyPair(key string, isWindow bool) (uint64, uint32) {
	h64 := fnv1a64(key)
	h32 := fnv.New32a()
	// Domain-separate the 32-bit check hash with a fixed salt so (h64, check32)
	// gives 95 bits of collision resistance inside the 16-byte slot.
	const salt = "\x9e\x37\x79\xb9\x7f\x4a\x7c\x15"
	_, _ = h32.Write([]byte(salt))
	_, _ = h32.Write([]byte(key))
	check := h32.Sum32() & keyCheckMask
	if isWindow {
		check |= keyFlagWindow
	}
	return h64, check
}

func encodeKeySlot(dst []byte, s keySlot) {
	binary.LittleEndian.PutUint64(dst[0:8], s.keyHash)
	binary.LittleEndian.PutUint32(dst[8:12], s.idx)
	binary.LittleEndian.PutUint32(dst[12:16], s.check)
}

func decodeKeySlot(src []byte) keySlot {
	return keySlot{
		keyHash: binary.LittleEndian.Uint64(src[0:8]),
		idx:     binary.LittleEndian.Uint32(src[8:12]),
		check:   binary.LittleEndian.Uint32(src[12:16]),
	}
}

func compareKeySlot(a, b keySlot) int {
	if c := cmp.Compare(a.keyHash, b.keyHash); c != 0 {
		return c
	}
	if c := cmp.Compare(a.check, b.check); c != 0 {
		return c
	}
	return cmp.Compare(a.idx, b.idx)
}

func dedupSortedKeySlots(sl []keySlot) []keySlot {
	if len(sl) <= 1 {
		return sl
	}
	out := 1
	for i := 1; i < len(sl); i++ {
		if sl[i] != sl[out-1] {
			sl[out] = sl[i]
			out++
		}
	}
	return sl[:out]
}

// compactKeyIndex is a pointer-free multi-key inverted index owned by
// compactDiskIndex. It replaces DiskMocks' pointer-heavy byKey map AND serves
// O(1)-RAM key cohort lookups/streaming for off-heap mock window backstops.
type compactKeyIndex struct {
	budget int64

	// Staging state during ingestion (before finalize).
	staging       []keySlot
	rawFile       *os.File
	rawPath       string
	rawCount      int64 // number of slots persisted in rawFile
	totalPostings int64

	// Finalized flat state (used when totalPostings*16 fits inside budget/2).
	flat []keySlot

	// Finalized disk-bucketed state (1,024 sorted hash buckets on disk).
	segmented  bool
	idxFile    *os.File
	idxPath    string
	buckets    [keyBucketCount]keyBucketHeader
	cache      []*loadedKeyBucket
	cacheBytes int64
}

func newCompactKeyIndex(budget int64) *compactKeyIndex {
	return &compactKeyIndex{budget: budget}
}

func (k *compactKeyIndex) ramBytes() int64 {
	b := int64(len(k.staging))*keySlotDiskBytes +
		int64(len(k.flat))*keySlotDiskBytes +
		k.cacheBytes
	if k.segmented {
		b += keyBucketCount * 16
	}
	return b
}

func (k *compactKeyIndex) addKey(addSeq uint32, key string, isWindow bool) error {
	if key == "" {
		return nil
	}
	h64, check := hashKeyPair(key, isWindow)
	return k.addSlot(keySlot{keyHash: h64, idx: addSeq, check: check})
}

func (k *compactKeyIndex) addSlot(s keySlot) error {
	k.staging = append(k.staging, s)
	k.totalPostings++
	if len(k.staging) >= keyRunFlushCount {
		return k.flushStaging()
	}
	return nil
}

func (k *compactKeyIndex) ensureRawFile() error {
	if k.rawFile != nil {
		return nil
	}
	f, err := CreateRealDiskTempFileNoFloor("keploy-keyidx-raw-*.bin")
	if err != nil {
		return fmt.Errorf("key index: create raw file: %w", err)
	}
	p := f.Name()
	if os.Remove(p) == nil {
		p = ""
	}
	k.rawFile = f
	k.rawPath = p
	k.rawCount = 0
	return nil
}

func (k *compactKeyIndex) flushStaging() error {
	if len(k.staging) == 0 {
		return nil
	}
	if err := k.ensureRawFile(); err != nil {
		return err
	}
	buf := make([]byte, len(k.staging)*keySlotDiskBytes)
	for i, s := range k.staging {
		encodeKeySlot(buf[i*keySlotDiskBytes:(i+1)*keySlotDiskBytes], s)
	}
	if _, err := k.rawFile.WriteAt(buf, k.rawCount*keySlotDiskBytes); err != nil {
		return fmt.Errorf("key index: write raw postings: %w", err)
	}
	k.rawCount += int64(len(k.staging))
	k.staging = k.staging[:0]
	return nil
}

// unseal moves finalized postings back into raw staging so subsequent Add calls
// after Finalize preserve all previously indexed keys. Because compactDiskIndex
// unseals segments in globalIdx order 0..N-1, each slot's globalIdx IS its new
// addSeq.
func (k *compactKeyIndex) unseal() error {
	if len(k.flat) > 0 {
		old := k.flat
		k.flat = nil
		k.totalPostings = 0
		for _, s := range old {
			if err := k.addSlot(s); err != nil {
				return err
			}
		}
		return nil
	}
	if !k.segmented {
		return nil
	}
	k.totalPostings = 0
	for b := 0; b < keyBucketCount; b++ {
		bh := k.buckets[b]
		if bh.count == 0 {
			continue
		}
		raw := make([]byte, int(bh.count)*keySlotDiskBytes)
		if _, err := k.idxFile.ReadAt(raw, bh.fileOff); err != nil {
			return fmt.Errorf("key index: unseal bucket %d: %w", b, err)
		}
		for i := 0; i < int(bh.count); i++ {
			if err := k.addSlot(decodeKeySlot(raw[i*keySlotDiskBytes : (i+1)*keySlotDiskBytes])); err != nil {
				return err
			}
		}
	}
	k.closeIdxFile()
	k.segmented = false
	k.buckets = [keyBucketCount]keyBucketHeader{}
	k.cache = nil
	k.cacheBytes = 0
	return nil
}

func (k *compactKeyIndex) streamRawSlots(fn func(s keySlot) error) error {
	if k.rawFile != nil && k.rawCount > 0 {
		const chunkSlots = 16384
		buf := make([]byte, chunkSlots*keySlotDiskBytes)
		var pos int64
		for pos < k.rawCount {
			n := int64(chunkSlots)
			if rem := k.rawCount - pos; rem < n {
				n = rem
			}
			slice := buf[:n*keySlotDiskBytes]
			if _, err := k.rawFile.ReadAt(slice, pos*keySlotDiskBytes); err != nil {
				return fmt.Errorf("key index: read raw postings: %w", err)
			}
			for i := int64(0); i < n; i++ {
				if err := fn(decodeKeySlot(slice[i*keySlotDiskBytes : (i+1)*keySlotDiskBytes])); err != nil {
					return err
				}
			}
			pos += n
		}
	}
	for _, s := range k.staging {
		if err := fn(s); err != nil {
			return err
		}
	}
	return nil
}

// finalize translates all raw postings from addSeq to finalized globalIdx via
// seqToGlobal and builds either a pointer-free flat sorted slice (when small)
// or a 1,024-bucket disk-backed hash table (when exceeding budget/2).
func (k *compactKeyIndex) finalize(seqToGlobal []uint32, budget int64) error {
	k.budget = budget
	if k.totalPostings == 0 {
		k.closeRawFile()
		k.closeIdxFile()
		k.staging = nil
		k.flat = nil
		k.segmented = false
		k.buckets = [keyBucketCount]keyBucketHeader{}
		k.cache = nil
		k.cacheBytes = 0
		return nil
	}

	// Keep flat pointer-free slice when it fits comfortably inside half the
	// key-index budget (or when budget <= 0).
	flatLimit := budget / 2
	if budget <= 0 || k.totalPostings*keySlotDiskBytes <= flatLimit {
		flat := make([]keySlot, 0, k.totalPostings)
		err := k.streamRawSlots(func(s keySlot) error {
			if int(s.idx) < len(seqToGlobal) {
				s.idx = seqToGlobal[s.idx]
				flat = append(flat, s)
			}
			return nil
		})
		if err != nil {
			return err
		}
		slices.SortFunc(flat, compareKeySlot)
		flat = dedupSortedKeySlots(flat)
		k.closeRawFile()
		k.closeIdxFile()
		k.staging = nil
		k.flat = flat
		k.totalPostings = int64(len(flat))
		k.segmented = false
		k.buckets = [keyBucketCount]keyBucketHeader{}
		k.cache = nil
		k.cacheBytes = 0
		return nil
	}

	// Disk-bucketed mode: write 1,024 sorted hash buckets in keyBucketPasses
	// streaming passes so finalize peak RAM stays a small fraction of total
	// postings even at 1M+ mocks.
	f, err := CreateRealDiskTempFileNoFloor("keploy-keyidx-seg-*.bin")
	if err != nil {
		return fmt.Errorf("key index: create segment file: %w", err)
	}
	p := f.Name()
	if os.Remove(p) == nil {
		p = ""
	}

	var headers [keyBucketCount]keyBucketHeader
	var writeOff int64
	var finalCount int64
	bucketsPerPass := keyBucketCount / keyBucketPasses

	for pass := 0; pass < keyBucketPasses; pass++ {
		loB := pass * bucketsPerPass
		hiB := loB + bucketsPerPass
		part := make([][]keySlot, bucketsPerPass)
		err := k.streamRawSlots(func(s keySlot) error {
			b := int(s.keyHash & (keyBucketCount - 1))
			if b < loB || b >= hiB {
				return nil
			}
			if int(s.idx) < len(seqToGlobal) {
				s.idx = seqToGlobal[s.idx]
				part[b-loB] = append(part[b-loB], s)
			}
			return nil
		})
		if err != nil {
			_ = f.Close()
			_ = removeIfNamed(p)
			return err
		}
		for rel := 0; rel < bucketsPerPass; rel++ {
			sl := part[rel]
			if len(sl) == 0 {
				continue
			}
			slices.SortFunc(sl, compareKeySlot)
			sl = dedupSortedKeySlots(sl)
			buf := make([]byte, len(sl)*keySlotDiskBytes)
			for i, s := range sl {
				encodeKeySlot(buf[i*keySlotDiskBytes:(i+1)*keySlotDiskBytes], s)
			}
			if _, err := f.WriteAt(buf, writeOff); err != nil {
				_ = f.Close()
				_ = removeIfNamed(p)
				return fmt.Errorf("key index: write bucket %d: %w", loB+rel, err)
			}
			headers[loB+rel] = keyBucketHeader{
				fileOff: writeOff,
				count:   int32(len(sl)),
			}
			writeOff += int64(len(buf))
			finalCount += int64(len(sl))
			part[rel] = nil
		}
	}

	k.closeRawFile()
	k.closeIdxFile()
	k.staging = nil
	k.flat = nil
	k.idxFile = f
	k.idxPath = p
	k.buckets = headers
	k.segmented = true
	k.totalPostings = finalCount
	k.cache = nil
	k.cacheBytes = 0
	return nil
}

func (k *compactKeyIndex) loadBucket(bucketIdx int) (*loadedKeyBucket, error) {
	for i, b := range k.cache {
		if b.bucketIdx == bucketIdx {
			if i < len(k.cache)-1 {
				copy(k.cache[i:], k.cache[i+1:])
				k.cache[len(k.cache)-1] = b
			}
			return b, nil
		}
	}
	bh := k.buckets[bucketIdx]
	if bh.count == 0 {
		return nil, nil
	}
	cnt := int(bh.count)
	raw := make([]byte, cnt*keySlotDiskBytes)
	if _, err := k.idxFile.ReadAt(raw, bh.fileOff); err != nil {
		return nil, fmt.Errorf("key index: read bucket %d: %w", bucketIdx, err)
	}
	slots := make([]keySlot, cnt)
	for i := 0; i < cnt; i++ {
		slots[i] = decodeKeySlot(raw[i*keySlotDiskBytes : (i+1)*keySlotDiskBytes])
	}
	ramBytes := int64(cnt) * keySlotDiskBytes
	lb := &loadedKeyBucket{
		bucketIdx: bucketIdx,
		slots:     slots,
		ramBytes:  ramBytes,
	}

	// Cap bucket cache to min(16 MiB, budget/2) while keeping at least the newly
	// loaded bucket valid for the caller.
	maxCache := int64(16 << 20)
	if k.budget > 0 && k.budget/2 < maxCache {
		maxCache = k.budget / 2
	}
	if maxCache < ramBytes {
		maxCache = ramBytes
	}
	for len(k.cache) > 0 && k.cacheBytes+ramBytes > maxCache {
		evicted := k.cache[0]
		k.cache = k.cache[1:]
		k.cacheBytes -= evicted.ramBytes
	}
	k.cache = append(k.cache, lb)
	k.cacheBytes += ramBytes
	return lb, nil
}

func findKeySlotRange(slots []keySlot, h64 uint64, check uint32) (int, int) {
	lo := sort.Search(len(slots), func(i int) bool {
		if slots[i].keyHash != h64 {
			return slots[i].keyHash > h64
		}
		return slots[i].check >= check
	})
	hi := lo
	for hi < len(slots) && slots[hi].keyHash == h64 && slots[hi].check == check {
		hi++
	}
	return lo, hi
}

func (k *compactKeyIndex) matchingSlice(key string, isWindow bool) ([]keySlot, error) {
	if k.totalPostings == 0 || key == "" {
		return nil, nil
	}
	h64, check := hashKeyPair(key, isWindow)
	if !k.segmented {
		if len(k.flat) == 0 {
			return nil, nil
		}
		lo, hi := findKeySlotRange(k.flat, h64, check)
		return k.flat[lo:hi], nil
	}
	lb, err := k.loadBucket(int(h64 & (keyBucketCount - 1)))
	if err != nil || lb == nil {
		return nil, err
	}
	lo, hi := findKeySlotRange(lb.slots, h64, check)
	return lb.slots[lo:hi], nil
}

func (k *compactKeyIndex) summary(key string, isWindow bool) (KeyCohortSummary, error) {
	sl, err := k.matchingSlice(key, isWindow)
	if err != nil || len(sl) == 0 {
		return KeyCohortSummary{}, err
	}
	return KeyCohortSummary{
		TotalCount:   len(sl),
		MinGlobalIdx: sl[0].idx,
		MaxGlobalIdx: sl[len(sl)-1].idx,
	}, nil
}

func (k *compactKeyIndex) lookupGlobalIdxs(key string, isWindow bool) ([]uint32, error) {
	sl, err := k.matchingSlice(key, isWindow)
	if err != nil || len(sl) == 0 {
		return nil, err
	}
	out := make([]uint32, len(sl))
	for i, s := range sl {
		out[i] = s.idx
	}
	return out, nil
}

func (k *compactKeyIndex) streamGlobalIdxs(key string, isWindow bool, chunkSize int, fn func([]uint32) bool) error {
	if chunkSize <= 0 {
		chunkSize = 4096
	}
	sl, err := k.matchingSlice(key, isWindow)
	if err != nil || len(sl) == 0 {
		return err
	}
	buf := make([]uint32, 0, min(chunkSize, len(sl)))
	for i := 0; i < len(sl); i += chunkSize {
		end := i + chunkSize
		if end > len(sl) {
			end = len(sl)
		}
		buf = buf[:0]
		for j := i; j < end; j++ {
			buf = append(buf, sl[j].idx)
		}
		if !fn(buf) {
			return nil
		}
	}
	return nil
}

func (k *compactKeyIndex) shrinkCache() {
	k.cache = nil
	k.cacheBytes = 0
}

func (k *compactKeyIndex) closeRawFile() {
	if k.rawFile != nil {
		_ = k.rawFile.Close()
		_ = removeIfNamed(k.rawPath)
		k.rawFile = nil
		k.rawPath = ""
		k.rawCount = 0
	}
}

func (k *compactKeyIndex) closeIdxFile() {
	if k.idxFile != nil {
		_ = k.idxFile.Close()
		_ = removeIfNamed(k.idxPath)
		k.idxFile = nil
		k.idxPath = ""
	}
}

func (k *compactKeyIndex) close() {
	k.closeRawFile()
	k.closeIdxFile()
	k.staging = nil
	k.flat = nil
	k.buckets = [keyBucketCount]keyBucketHeader{}
	k.cache = nil
	k.cacheBytes = 0
	k.segmented = false
	k.totalPostings = 0
}
