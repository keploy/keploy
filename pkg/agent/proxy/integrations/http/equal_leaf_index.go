package http

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/xml"
	"errors"
	"hash/maphash"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/url"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
	"weak"

	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

// equalLeafProposal pairs a candidate recording with the number of
// non-ubiquitous raw leaves it shares with the live request.
type equalLeafProposal struct {
	mock               *models.Mock
	equalLeaves        int
	nonDateEqualLeaves int
	textWordHits       int
}

const (
	// equalLeafRarePostingThreshold is the maximum remaining posting length
	// scanned exhaustively during propose. Any bucket of size <= 1024 scores
	// every non-ubiquitous leaf completely with zero approximation; larger
	// buckets scan rare distinguishing leaves completely and bound huge
	// postings via monotonic claimed-prefix cursors so O(1) per-call cost holds.
	equalLeafRarePostingThreshold = 1024

	// equalLeafMaxJSONDepth caps JSON recursion during leaf extraction.
	equalLeafMaxJSONDepth = 64

	// equalLeafMaxEmbeddedJSONDepth caps nested JSON-in-string decoding.
	equalLeafMaxEmbeddedJSONDepth = 3

	// equalLeafMaxDateDays matches dynamicval.MaxRelativeTimeOffset (400 days):
	// dates further than 400 days from the clock are historical/fixed values,
	// never clock-relative distances.
	equalLeafMaxDateDays = 400

	// equalLeafMaxTimestampLen caps date/time parsing to match dynamicval.
	equalLeafMaxTimestampLen = 96

	// equalLeafDateBit tags date/time leaves (both RAW_DATE and DATE_DIST) in
	// bit 63 so propose counts non-date equal leaves separately from fitting
	// date leaves and ties equal/same-distance dates by recorded order.
	// equalLeafDateSlotBit tags secondary time-of-day slot hashes in bit 62 so
	// a single timestamp leaf matching both minute and slot buckets does not
	// outscore a raw-equal date leaf.
	equalLeafDateBit     uint64 = 1 << 63
	equalLeafDateSlotBit uint64 = 1 << 62
	equalLeafTagMask     uint64 = equalLeafDateBit | equalLeafDateSlotBit
)

var equalLeafHashSeed = maphash.MakeSeed()

// equalLeafPending coordinates single-flight bucket construction with
// per-waiter context cancellation.
type equalLeafPending struct {
	done chan struct{}
	b    *equalLeafBucket
	err  error
}

// equalLeafBucketCache caches equalLeafBucket instances per (routeKey, noiseKey)
// with single-flight ctx-aware construction.
type equalLeafBucketCache struct {
	mu      sync.Mutex
	buckets map[string]*equalLeafBucket
	pending map[string]*equalLeafPending
}

func (c *equalLeafBucketCache) getOrBuild(
	ctx context.Context,
	cacheKey string,
	build func(context.Context) (*equalLeafBucket, error),
) (*equalLeafBucket, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		if b := c.buckets[cacheKey]; b != nil {
			c.mu.Unlock()
			return b, nil
		}
		if p := c.pending[cacheKey]; p != nil {
			c.mu.Unlock()
			select {
			case <-p.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if p.err == nil && p.b != nil {
				return p.b, nil
			}
			continue
		}
		p := &equalLeafPending{done: make(chan struct{})}
		if c.pending == nil {
			c.pending = make(map[string]*equalLeafPending, 2)
		}
		c.pending[cacheKey] = p
		c.mu.Unlock()

		var (
			b   *equalLeafBucket
			err error
		)
		func() {
			defer func() {
				c.mu.Lock()
				p.b = b
				p.err = err
				if err == nil && b != nil {
					if c.buckets == nil {
						c.buckets = make(map[string]*equalLeafBucket, 4)
					}
					c.buckets[cacheKey] = b
				}
				if c.pending[cacheKey] == p {
					delete(c.pending, cacheKey)
				}
				close(p.done)
				c.mu.Unlock()
			}()
			b, err = build(ctx)
		}()
		return b, err
	}
}

// dynPoolEqualLeafTable attaches an equalLeafBucketCache to each live
// *dynamicPoolBucketIndex via weak pointers and runtime.AddCleanup so caches
// follow the index's exact lifetime without adding fields to other files.
var dynPoolEqualLeafTable = struct {
	mu sync.Mutex
	m  map[weak.Pointer[dynamicPoolBucketIndex]]*equalLeafBucketCache
}{
	m: make(map[weak.Pointer[dynamicPoolBucketIndex]]*equalLeafBucketCache),
}

func dynPoolEqualLeafCacheFor(ix *dynamicPoolBucketIndex) *equalLeafBucketCache {
	wp := weak.Make(ix)
	dynPoolEqualLeafTable.mu.Lock()
	c := dynPoolEqualLeafTable.m[wp]
	if c == nil {
		c = &equalLeafBucketCache{}
		dynPoolEqualLeafTable.m[wp] = c
		runtime.AddCleanup(ix, func(w weak.Pointer[dynamicPoolBucketIndex]) {
			dynPoolEqualLeafTable.mu.Lock()
			delete(dynPoolEqualLeafTable.m, w)
			dynPoolEqualLeafTable.mu.Unlock()
		}, wp)
	}
	dynPoolEqualLeafTable.mu.Unlock()
	return c
}

// equalLeafBucket is an inverted index from raw (unmasked, full-length) leaf
// hashes to fixed recording pointers for one route bucket. Leaves shared by
// every recording in the bucket (when len(recs) >= 2) are omitted so
// boilerplate never inflates counts or scans.
type equalLeafBucket struct {
	recs             []*models.Mock
	recIndex         map[*models.Mock]int
	recLeaves        [][]uint64       // sorted non-ubiquitous leaf hashes per recIdx
	postings         map[uint64][]int // leaf hash -> sorted recIdx slice
	recTextWordCount []int            // total multi-word text word count per recIdx (nil if none)
	textPostings     map[uint64][]int // non-ubiquitous text word hash -> sorted recIdx slice
	ubiqTextWords    map[uint64]struct{}
	hasTruncatedText bool
	textLenVaries    bool

	cursorMu           sync.Mutex
	cursorStamp        uint64
	cur                int
	claimedBits        []uint64
	postingCursors     map[uint64]int
	textPostingCursors map[uint64]int
}

func equalLeafNoiseKey(n strictNoise) (string, bool) {
	bKey, ok := bodyNoiseCacheKey(n)
	if !ok {
		return "", false
	}
	return urlNoiseKey(n.url) + "\x00" + bKey, true
}

// equalLeafBucketFor returns the single-flight ctx-aware equalLeafBucket for
// ix.byPath[key].
func (ix *strictIndex) equalLeafBucketFor(ctx context.Context, key string, n strictNoise) (*equalLeafBucket, error) {
	if ix == nil || key == "" {
		return nil, nil
	}
	pos := ix.byPath[key]
	if len(pos) == 0 {
		return nil, nil
	}
	build := func(buildCtx context.Context) (*equalLeafBucket, error) {
		return buildEqualLeafBucket(buildCtx, ix.entries, pos, n)
	}
	nk, ok := equalLeafNoiseKey(n)
	if !ok {
		return build(ctx)
	}
	return ix.equalLeaf.getOrBuild(ctx, key+"\x00"+nk, build)
}

// equalLeafBucketFor returns the single-flight ctx-aware equalLeafBucket for
// ix.byKey[key] over the fixed owned recordings slice entries.
func (ix *strictOwned) equalLeafBucketFor(ctx context.Context, key string, entries []*models.Mock, n strictNoise) (*equalLeafBucket, error) {
	if ix == nil || key == "" {
		return nil, nil
	}
	pos := ix.byKey[key]
	if len(pos) == 0 {
		return nil, nil
	}
	build := func(buildCtx context.Context) (*equalLeafBucket, error) {
		return buildEqualLeafBucket(buildCtx, entries, pos, n)
	}
	nk, ok := equalLeafNoiseKey(n)
	if !ok {
		return build(ctx)
	}
	return ix.equalLeaf.getOrBuild(ctx, key+"\x00"+nk, build)
}

// equalLeafBucketFor returns the single-flight ctx-aware equalLeafBucket for
// pk over the full, fixed bucket slice fullBucket (never a moving tail).
func (ix *dynamicPoolBucketIndex) equalLeafBucketFor(ctx context.Context, pk string, fullBucket []*models.Mock, n strictNoise) (*equalLeafBucket, error) {
	if ix == nil || pk == "" || len(fullBucket) == 0 {
		return nil, nil
	}
	build := func(buildCtx context.Context) (*equalLeafBucket, error) {
		return buildEqualLeafBucket(buildCtx, fullBucket, nil, n)
	}
	nk, ok := equalLeafNoiseKey(n)
	if !ok {
		return build(ctx)
	}
	return dynPoolEqualLeafCacheFor(ix).getOrBuild(ctx, pk+"\x00"+nk, build)
}

var (
	equalLeafBuildCount  atomic.Int64
	equalLeafExtractHook atomic.Pointer[func(*models.Mock)]
)

func buildEqualLeafBucket(ctx context.Context, entries []*models.Mock, pos []int, n strictNoise) (*equalLeafBucket, error) {
	equalLeafBuildCount.Add(1)
	if ctx == nil {
		ctx = context.Background()
	}
	count := len(entries)
	if pos != nil {
		count = len(pos)
	}
	recs := make([]*models.Mock, 0, count)
	recIndex := make(map[*models.Mock]int, count)
	rawLeaves := make([][]uint64, 0, count)
	postings := make(map[uint64][]int, count*2)
	var recTextWordCount []int
	var textPostings map[uint64][]int
	hasTruncatedText := false
	minTextWC, maxTextWC := 0, 0
	hasTextWC := false

	for i := 0; i < count; i++ {
		if i&31 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		var m *models.Mock
		if pos != nil {
			idx := pos[i]
			if idx < 0 || idx >= len(entries) {
				continue
			}
			m = entries[idx]
		} else {
			m = entries[i]
		}
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		if _, dup := recIndex[m]; dup {
			continue
		}
		recIdx := len(recs)
		recs = append(recs, m)
		recIndex[m] = recIdx

		leaves, textWords, textWC, textTrunc := extractRecordedEqualLeafAndTextHashes(m, n)
		rawLeaves = append(rawLeaves, leaves)
		for _, h := range leaves {
			postings[h] = append(postings[h], recIdx)
		}
		if textTrunc {
			hasTruncatedText = true
		}
		if textWC > 0 {
			if recTextWordCount == nil {
				recTextWordCount = make([]int, count)
				textPostings = make(map[uint64][]int, count*4)
			}
			recTextWordCount[recIdx] = textWC
			for _, wh := range textWords {
				textPostings[wh] = append(textPostings[wh], recIdx)
			}
		}
		if !hasTextWC {
			minTextWC, maxTextWC, hasTextWC = textWC, textWC, true
		} else {
			if textWC < minTextWC {
				minTextWC = textWC
			}
			if textWC > maxTextWC {
				maxTextWC = textWC
			}
		}
	}

	totalRecs := len(recs)
	if totalRecs == 0 {
		return &equalLeafBucket{}, nil
	}
	if recTextWordCount != nil {
		recTextWordCount = recTextWordCount[:totalRecs]
	}
	textLenVaries := hasTextWC && minTextWC != maxTextWC

	// Drop leaves present in every recording of the bucket (when >= 2 recs).
	var dropped map[uint64]struct{}
	if totalRecs >= 2 {
		for h, pl := range postings {
			if len(pl) == totalRecs {
				if dropped == nil {
					dropped = make(map[uint64]struct{}, 8)
				}
				dropped[h] = struct{}{}
				delete(postings, h)
			}
		}
	}
	// Drop text words present in every recording of the bucket (when >= 2 recs),
	// recording them in ubiqTextWords so fast-stop knows whether a live text
	// shared ubiquitous words with recordings of differing lengths.
	var ubiqTextWords map[uint64]struct{}
	if totalRecs >= 2 && len(textPostings) > 0 {
		for wh, pl := range textPostings {
			if len(pl) == totalRecs {
				if ubiqTextWords == nil {
					ubiqTextWords = make(map[uint64]struct{}, 16)
				}
				ubiqTextWords[wh] = struct{}{}
				delete(textPostings, wh)
			}
		}
	}

	// Pack non-ubiquitous per-recording leaf slices into a single backing arena.
	totalKept := 0
	for _, ls := range rawLeaves {
		if len(dropped) == 0 {
			totalKept += len(ls)
			continue
		}
		for _, h := range ls {
			if _, ubiq := dropped[h]; !ubiq {
				totalKept++
			}
		}
	}
	arena := make([]uint64, 0, totalKept)
	recLeaves := make([][]uint64, totalRecs)
	for i, ls := range rawLeaves {
		start := len(arena)
		if len(dropped) == 0 {
			arena = append(arena, ls...)
		} else {
			for _, h := range ls {
				if _, ubiq := dropped[h]; !ubiq {
					arena = append(arena, h)
				}
			}
		}
		recLeaves[i] = arena[start:]
	}

	return &equalLeafBucket{
		recs:             recs,
		recIndex:         recIndex,
		recLeaves:        recLeaves,
		postings:         postings,
		recTextWordCount: recTextWordCount,
		textPostings:     textPostings,
		ubiqTextWords:    ubiqTextWords,
		hasTruncatedText: hasTruncatedText,
		textLenVaries:    textLenVaries,
	}, nil
}

func (b *equalLeafBucket) ensureStampLocked(cursorStamp uint64) {
	if b.cursorStamp == cursorStamp {
		return
	}
	b.cursorStamp = cursorStamp
	b.cur = 0
	clear(b.claimedBits)
	clear(b.postingCursors)
	clear(b.textPostingCursors)
}

func (b *equalLeafBucket) isClaimedLocked(idx int) bool {
	word := idx >> 6
	if word >= len(b.claimedBits) {
		return false
	}
	return (b.claimedBits[word] & (1 << uint(idx&63))) != 0
}

func (b *equalLeafBucket) markClaimedLocked(idx int) {
	word := idx >> 6
	if word >= len(b.claimedBits) {
		need := (len(b.recs) + 63) >> 6
		if need <= word {
			need = word + 1
		}
		grown := make([]uint64, need)
		copy(grown, b.claimedBits)
		b.claimedBits = grown
	}
	b.claimedBits[word] |= 1 << uint(idx&63)
}

// noteClaimed records that claimed has been claimed under cursorStamp and
// advances the bucket's free-prefix cursor past any contiguous claimed prefix.
// The cursor NEVER advances before a claim succeeds.
func (b *equalLeafBucket) noteClaimed(cursorStamp uint64, claimed *models.Mock) {
	if b == nil || cursorStamp == 0 || claimed == nil {
		return
	}
	idx, ok := b.recIndex[claimed]
	if !ok {
		return
	}
	b.cursorMu.Lock()
	b.ensureStampLocked(cursorStamp)
	b.markClaimedLocked(idx)
	for b.cur < len(b.recs) && b.isClaimedLocked(b.cur) {
		b.cur++
	}
	b.cursorMu.Unlock()
}

// equalLeavesOf returns the number of non-ubiquitous leaves shared between
// liveLeaves and m within bucket b.
func (b *equalLeafBucket) equalLeavesOf(liveLeaves []uint64, m *models.Mock) int {
	if b == nil || len(liveLeaves) == 0 || m == nil {
		return 0
	}
	idx, ok := b.recIndex[m]
	if !ok {
		return 0
	}
	return countSortedLeafIntersection(liveLeaves, b.recLeaves[idx])
}

func countSortedLeafIntersection(liveLeaves, recLeaves []uint64) int {
	nonDate, dateEq := countSortedLeafIntersectionDetailed(liveLeaves, recLeaves)
	return nonDate + dateEq
}

func countSortedLeafIntersectionDetailed(liveLeaves, recLeaves []uint64) (nonDateEq, dateEq int) {
	if len(liveLeaves) == 0 || len(recLeaves) == 0 {
		return 0, 0
	}
	var slotOnly bool
	if !slices.IsSorted(liveLeaves) {
		var seenSmall [16]uint64
		seenN := 0
		var seenMap map[uint64]struct{}
		for _, h := range liveLeaves {
			if _, found := slices.BinarySearch(recLeaves, h); !found {
				continue
			}
			if seenN < len(seenSmall) {
				if slices.Contains(seenSmall[:seenN], h) {
					continue
				}
				seenSmall[seenN] = h
				seenN++
			} else {
				if seenMap == nil {
					seenMap = make(map[uint64]struct{}, seenN*2)
					for _, prev := range seenSmall {
						seenMap[prev] = struct{}{}
					}
				}
				if _, dup := seenMap[h]; dup {
					continue
				}
				seenMap[h] = struct{}{}
			}
			if (h & equalLeafDateBit) == 0 {
				nonDateEq++
			} else if (h & equalLeafDateSlotBit) != 0 {
				slotOnly = true
			} else {
				dateEq++
			}
		}
		if dateEq == 0 && slotOnly {
			dateEq = 1
		}
		return nonDateEq, dateEq
	}
	i, j := 0, 0
	var lastMatched uint64
	hasLast := false
	for i < len(liveLeaves) && j < len(recLeaves) {
		lv, rv := liveLeaves[i], recLeaves[j]
		switch {
		case lv < rv:
			i++
		case lv > rv:
			j++
		default:
			if !hasLast || lv != lastMatched {
				if (lv & equalLeafDateBit) == 0 {
					nonDateEq++
				} else if (lv & equalLeafDateSlotBit) != 0 {
					slotOnly = true
				} else {
					dateEq++
				}
				lastMatched = lv
				hasLast = true
			}
			i++
			j++
		}
	}
	if dateEq == 0 && slotOnly {
		dateEq = 1
	}
	return nonDateEq, dateEq
}

type matchedPosting struct {
	hash  uint64
	list  []int
	start int
}

type recScore struct {
	nonDateEq int
	dateEq    int
	slotHit   bool
	textHits  int
}

type scoredRec struct {
	recIdx    int
	nonDateEq int
	dateEq    int
	textHits  int
}

// propose returns up to limit free recordings ordered by (equalLeaves DESC,
// recorded order ASC), along with maxEqual across the returned proposals.
func (b *equalLeafBucket) propose(
	ctx context.Context,
	cursorStamp uint64,
	liveLeaves []uint64,
	isFree func(*models.Mock) bool,
	limit int,
) (proposals []equalLeafProposal, maxEqual int) {
	proposals, maxEqual, _ = b.proposeWithText(ctx, cursorStamp, liveLeaves, nil, 0, false, isFree, limit)
	return proposals, maxEqual
}

// proposeWithText returns up to limit free recordings ordered by (nonDateEq
// DESC, dateEq DESC, text-word Dice/F1 DESC, recorded order ASC), along with
// maxEqual and bucket-level text-word match metadata.
//
// When no live leaf or non-ubiquitous text word hits any posting (e.g.
// homogeneous unclear buckets of 2,000 or 10,000 calls), proposeWithText skips
// posting scans entirely and returns the first limit free recordings from the
// bucket's claimed-prefix cursor in O(1) time.
func (b *equalLeafBucket) proposeWithText(
	ctx context.Context,
	cursorStamp uint64,
	liveLeaves []uint64,
	liveTextWords []uint64,
	liveTextWordCount int,
	liveTextTruncated bool,
	isFree func(*models.Mock) bool,
	limit int,
) (proposals []equalLeafProposal, maxEqual int, meta equalLeafProposalMeta) {
	if b == nil || len(b.recs) == 0 || limit <= 0 {
		return nil, 0, meta
	}
	meta.fromTextIndex = liveTextWordCount > 0 && len(b.recTextWordCount) > 0 && !liveTextTruncated && !b.hasTruncatedText
	meta.bucketTextLenVaries = b.textLenVaries
	ctxCanceled := func() bool { return ctx != nil && ctx.Err() != nil }
	free := func(m *models.Mock) bool {
		if isFree == nil {
			return true
		}
		return isFree(m)
	}

	cur := 0
	if cursorStamp != 0 {
		b.cursorMu.Lock()
		b.ensureStampLocked(cursorStamp)
		cur = b.cur
		b.cursorMu.Unlock()
	}

	// Collect matched non-ubiquitous exact-leaf postings.
	var matchedStack [16]matchedPosting
	matched := matchedStack[:0]
	if len(b.postings) > 0 && len(liveLeaves) > 0 {
		var prevH uint64
		hasPrev := false
		for _, h := range liveLeaves {
			if hasPrev && h == prevH {
				continue
			}
			prevH = h
			hasPrev = true
			pl := b.postings[h]
			if len(pl) == 0 {
				continue
			}
			start := 0
			if cur > 0 {
				start = sort.SearchInts(pl, cur)
				if start >= len(pl) {
					continue
				}
			}
			matched = append(matched, matchedPosting{hash: h, list: pl, start: start})
		}
	}

	// Collect matched non-ubiquitous multi-word text postings.
	var matchedTextStack [32]matchedPosting
	matchedText := matchedTextStack[:0]
	if len(liveTextWords) > 0 && (len(b.textPostings) > 0 || len(b.ubiqTextWords) > 0) {
		var prevW uint64
		hasPrev := false
		for _, wh := range liveTextWords {
			if hasPrev && wh == prevW {
				continue
			}
			prevW = wh
			hasPrev = true
			if !meta.liveHadUbiqTextWord && len(b.ubiqTextWords) > 0 {
				if _, ubiq := b.ubiqTextWords[wh]; ubiq {
					meta.liveHadUbiqTextWord = true
				}
			}
			if len(b.textPostings) == 0 {
				continue
			}
			pl := b.textPostings[wh]
			if len(pl) == 0 {
				continue
			}
			start := 0
			if cur > 0 {
				start = sort.SearchInts(pl, cur)
				if start >= len(pl) {
					continue
				}
			}
			matchedText = append(matchedText, matchedPosting{hash: wh, list: pl, start: start})
		}
	}

	// Fast O(1) path: zero matched leaf or text postings -> collect up to limit
	// free recordings directly from the claimed-prefix cursor.
	if len(matched) == 0 && len(matchedText) == 0 {
		out := make([]equalLeafProposal, 0, min(limit, len(b.recs)))
		for i := cur; i < len(b.recs) && len(out) < limit; i++ {
			if (i-cur)&63 == 63 && ctxCanceled() {
				break
			}
			if free(b.recs[i]) {
				out = append(out, equalLeafProposal{mock: b.recs[i], equalLeaves: 0})
			}
		}
		if len(out) < limit && cur > 0 {
			for i := 0; i < cur && len(out) < limit; i++ {
				if i&63 == 63 && ctxCanceled() {
					break
				}
				if free(b.recs[i]) {
					out = append(out, equalLeafProposal{mock: b.recs[i], equalLeaves: 0})
				}
			}
		}
		return out, 0, meta
	}

	// Advance per-posting claimed-prefix cursors (strictly over indices already
	// confirmed claimed via noteClaimed) and sort matched postings rarest-first.
	if cursorStamp != 0 {
		b.cursorMu.Lock()
		if b.cursorStamp == cursorStamp {
			for i := range matched {
				mp := &matched[i]
				pc := b.postingCursors[mp.hash]
				if pc < mp.start {
					pc = mp.start
				}
				for pc < len(mp.list) && b.isClaimedLocked(mp.list[pc]) {
					pc++
				}
				if pc > b.postingCursors[mp.hash] {
					if b.postingCursors == nil {
						b.postingCursors = make(map[uint64]int, 8)
					}
					b.postingCursors[mp.hash] = pc
				}
				mp.start = pc
			}
			for i := range matchedText {
				mp := &matchedText[i]
				pc := b.textPostingCursors[mp.hash]
				if pc < mp.start {
					pc = mp.start
				}
				for pc < len(mp.list) && b.isClaimedLocked(mp.list[pc]) {
					pc++
				}
				if pc > b.textPostingCursors[mp.hash] {
					if b.textPostingCursors == nil {
						b.textPostingCursors = make(map[uint64]int, 16)
					}
					b.textPostingCursors[mp.hash] = pc
				}
				mp.start = pc
			}
		}
		b.cursorMu.Unlock()
	}

	// Compact out postings that have no unclaimed entries left.
	nValid := 0
	for i := range matched {
		if matched[i].start < len(matched[i].list) {
			matched[nValid] = matched[i]
			nValid++
		}
	}
	matched = matched[:nValid]

	nTextValid := 0
	for i := range matchedText {
		if matchedText[i].start < len(matchedText[i].list) {
			matchedText[nTextValid] = matchedText[i]
			nTextValid++
		}
	}
	matchedText = matchedText[:nTextValid]

	if len(matched) > 1 {
		sort.Slice(matched, func(i, j int) bool {
			li := len(matched[i].list) - matched[i].start
			lj := len(matched[j].list) - matched[j].start
			if li != lj {
				return li < lj
			}
			return matched[i].hash < matched[j].hash
		})
	}
	if len(matchedText) > 1 {
		sort.Slice(matchedText, func(i, j int) bool {
			li := len(matchedText[i].list) - matchedText[i].start
			lj := len(matchedText[j].list) - matchedText[j].start
			if li != lj {
				return li < lj
			}
			return matchedText[i].hash < matchedText[j].hash
		})
	}

	counts := make(map[int]recScore, min(limit*2, 128))
	hadHuge := false
	hugeLimit := max(limit*2, 128)
	steps := 0

	for _, mp := range matched {
		isDate := (mp.hash & equalLeafDateBit) != 0
		isSlot := (mp.hash & equalLeafDateSlotBit) != 0
		rem := len(mp.list) - mp.start
		if rem <= equalLeafRarePostingThreshold {
			for _, recIdx := range mp.list[mp.start:] {
				steps++
				if steps&63 == 0 && ctxCanceled() {
					break
				}
				if sc, already := counts[recIdx]; already {
					if !isDate {
						sc.nonDateEq++
					} else if isSlot {
						sc.slotHit = true
					} else {
						sc.dateEq++
					}
					counts[recIdx] = sc
					continue
				}
				if free(b.recs[recIdx]) {
					var sc recScore
					if !isDate {
						sc.nonDateEq = 1
					} else if isSlot {
						sc.slotHit = true
					} else {
						sc.dateEq = 1
					}
					counts[recIdx] = sc
				}
			}
			continue
		}
		hadHuge = true
		foundFree := 0
		for _, recIdx := range mp.list[mp.start:] {
			steps++
			if steps&63 == 0 && ctxCanceled() {
				break
			}
			if _, already := counts[recIdx]; already {
				continue
			}
			if free(b.recs[recIdx]) {
				counts[recIdx] = recScore{nonDateEq: 1}
				foundFree++
				if foundFree >= hugeLimit {
					break
				}
			}
		}
	}

	// Scan rarest-first multi-word text postings under a strict work cap so
	// distinctive prompt words find candidates anywhere in a large bucket (even
	// past position 64) while random-prose pools stay O(1).
	textSteps := 0
	for _, mp := range matchedText {
		if textSteps >= maxTextPostingSteps {
			break
		}
		rem := len(mp.list) - mp.start
		if rem <= equalLeafRarePostingThreshold {
			for _, recIdx := range mp.list[mp.start:] {
				textSteps++
				if textSteps&63 == 0 && ctxCanceled() {
					break
				}
				if sc, already := counts[recIdx]; already {
					sc.textHits++
					counts[recIdx] = sc
					if sc.textHits > meta.maxTextWordHits {
						meta.maxTextWordHits = sc.textHits
					}
					if textSteps >= maxTextPostingSteps {
						break
					}
					continue
				}
				if free(b.recs[recIdx]) {
					counts[recIdx] = recScore{textHits: 1}
					if meta.maxTextWordHits < 1 {
						meta.maxTextWordHits = 1
					}
				}
				if textSteps >= maxTextPostingSteps {
					break
				}
			}
			continue
		}
		foundFree := 0
		for _, recIdx := range mp.list[mp.start:] {
			textSteps++
			if textSteps&63 == 0 && ctxCanceled() {
				break
			}
			if sc, already := counts[recIdx]; already {
				sc.textHits++
				counts[recIdx] = sc
				if sc.textHits > meta.maxTextWordHits {
					meta.maxTextWordHits = sc.textHits
				}
				if textSteps >= maxTextPostingSteps {
					break
				}
				continue
			}
			if free(b.recs[recIdx]) {
				counts[recIdx] = recScore{textHits: 1}
				if meta.maxTextWordHits < 1 {
					meta.maxTextWordHits = 1
				}
				foundFree++
				if foundFree >= hugeLimit {
					break
				}
			}
			if textSteps >= maxTextPostingSteps {
				break
			}
		}
	}

	// When any exact-leaf posting exceeded the rare threshold, compute exact
	// non-ubiquitous non-date and fitting-date leaf counts for every discovered
	// candidate while preserving its accumulated text-word hits.
	scored := make([]scoredRec, 0, len(counts))
	if hadHuge {
		for recIdx, sc := range counts {
			nd, de := countSortedLeafIntersectionDetailed(liveLeaves, b.recLeaves[recIdx])
			if nd > 0 || de > 0 || sc.textHits > 0 {
				scored = append(scored, scoredRec{recIdx: recIdx, nonDateEq: nd, dateEq: de, textHits: sc.textHits})
			}
		}
	} else {
		for recIdx, sc := range counts {
			de := sc.dateEq
			if de == 0 && sc.slotHit {
				de = 1
			}
			if sc.nonDateEq > 0 || de > 0 || sc.textHits > 0 {
				scored = append(scored, scoredRec{recIdx: recIdx, nonDateEq: sc.nonDateEq, dateEq: de, textHits: sc.textHits})
			}
		}
	}

	sort.Slice(scored, func(i, j int) bool {
		if scored[i].nonDateEq != scored[j].nonDateEq {
			return scored[i].nonDateEq > scored[j].nonDateEq
		}
		if scored[i].dateEq != scored[j].dateEq {
			return scored[i].dateEq > scored[j].dateEq
		}
		hi, hj := scored[i].textHits, scored[j].textHits
		if hi != 0 || hj != 0 {
			if hi == 0 {
				return false
			}
			if hj == 0 {
				return true
			}
			denI := int64(liveTextWordCount)
			if scored[i].recIdx < len(b.recTextWordCount) {
				denI += int64(b.recTextWordCount[scored[i].recIdx])
			}
			denJ := int64(liveTextWordCount)
			if scored[j].recIdx < len(b.recTextWordCount) {
				denJ += int64(b.recTextWordCount[scored[j].recIdx])
			}
			if denI <= 0 {
				denI = 1
			}
			if denJ <= 0 {
				denJ = 1
			}
			lhs := int64(hi) * denJ
			rhs := int64(hj) * denI
			if lhs != rhs {
				return lhs > rhs
			}
		}
		return scored[i].recIdx < scored[j].recIdx
	})

	out := make([]equalLeafProposal, 0, min(limit, len(b.recs)))
	picked := make(map[int]struct{}, min(limit, len(scored)))
	for _, sc := range scored {
		if len(out) >= limit {
			break
		}
		out = append(out, equalLeafProposal{
			mock:               b.recs[sc.recIdx],
			equalLeaves:        sc.nonDateEq + sc.dateEq,
			nonDateEqualLeaves: sc.nonDateEq,
			textWordHits:       sc.textHits,
		})
		picked[sc.recIdx] = struct{}{}
	}
	if len(out) > 0 {
		maxEqual = out[0].equalLeaves
	}

	// Fill any remaining proposal slots with free recordings in recorded order
	// (equalLeaves = 0) so callers always have up to limit ranked proposals.
	if len(out) < limit {
		for i := cur; i < len(b.recs) && len(out) < limit; i++ {
			if (i-cur)&63 == 63 && ctxCanceled() {
				break
			}
			if _, seen := picked[i]; seen {
				continue
			}
			if free(b.recs[i]) {
				out = append(out, equalLeafProposal{mock: b.recs[i], equalLeaves: 0})
				picked[i] = struct{}{}
			}
		}
		if len(out) < limit && cur > 0 {
			for i := 0; i < cur && len(out) < limit; i++ {
				if i&63 == 63 && ctxCanceled() {
					break
				}
				if _, seen := picked[i]; seen {
					continue
				}
				if free(b.recs[i]) {
					out = append(out, equalLeafProposal{mock: b.recs[i], equalLeaves: 0})
					picked[i] = struct{}{}
				}
			}
		}
	}
	return out, maxEqual, meta
}

// equalLeafHashes computes (and caches per call on *req) the sorted,
// deduplicated raw equal-leaf hashes for r under noise n, liveClock, and
// knownFromInbound.
func (r *req) equalLeafHashes(n strictNoise, liveClock time.Time, knownFromInbound func(string) bool) []uint64 {
	leaves, _, _, _ := r.equalLeafAndTextHashes(n, liveClock, knownFromInbound)
	return leaves
}

func (r *req) equalLeafAndTextHashes(n strictNoise, liveClock time.Time, knownFromInbound func(string) bool) (leaves []uint64, textWords []uint64, textWordCount int, textTruncated bool) {
	if r == nil {
		return nil, nil, 0, false
	}
	hasKnown := knownFromInbound != nil
	nk, cacheable := equalLeafNoiseKey(n)
	if cacheable && r.eqLeafSet && r.eqLeafKey == nk && r.eqLeafHasKnown == hasKnown && r.eqLeafClock.Equal(liveClock) {
		return r.eqLeafVals, r.eqTextWords, r.eqTextWordCount, r.eqTextTruncated
	}
	leaves, textWords, textWordCount, textTruncated = extractLiveEqualLeafAndTextHashes(r, n, liveClock, knownFromInbound)
	if cacheable {
		r.eqLeafSet = true
		r.eqLeafKey = nk
		r.eqLeafClock = liveClock
		r.eqLeafHasKnown = hasKnown
		r.eqLeafVals = leaves
		r.eqTextWords = textWords
		r.eqTextWordCount = textWordCount
		r.eqTextTruncated = textTruncated
	}
	return leaves, textWords, textWordCount, textTruncated
}

// leafCollector accumulates raw equal-leaf hashes, optional multi-word text
// hashes for similarity proposal ranking, and applies date/time distance
// tagging consistently on both live and recorded sides.
type leafCollector struct {
	hashes           []uint64
	collectText      bool
	textWordHashes   []uint64
	seenTextWords    map[uint64]struct{}
	textWordCount    int
	textTruncated    bool
	clock            time.Time
	isRecorded       bool
	knownFromInbound func(string) bool
}

func (lc *leafCollector) collectTextLeafWords(kind byte, path string, val string) {
	if !lc.collectText || len(val) == 0 {
		return
	}
	if !strings.ContainsAny(val, " \t\r\n") || !hasAtLeastTextWords(val, 2) {
		return
	}
	scanVal := val
	if len(scanVal) > maxTextRankScanBytes {
		scanVal = scanVal[:maxTextRankScanBytes]
		lc.textTruncated = true
	}
	var prefixHash maphash.Hash
	prefixHash.SetSeed(equalLeafHashSeed)
	_ = prefixHash.WriteByte('W')
	_ = prefixHash.WriteByte(kind)
	_, _ = prefixHash.WriteString(path)
	_ = prefixHash.WriteByte(0)
	base := prefixHash.Sum64()

	leafAdded := 0
	pos := 0
	for {
		lo, hi, nextPos, ok := nextTextRankWord(scanVal, pos)
		if !ok {
			break
		}
		pos = nextPos
		if isTextRankDateOrTimeToken(scanVal[lo:hi]) {
			continue
		}
		lc.textWordCount++
		wh := base ^ (hashTextRankWordLowerFNV64(scanVal, lo, hi) * 0x9e3779b97f4a7c15)
		if wh == 0 {
			wh = 1
		}
		if lc.seenTextWords == nil {
			lc.seenTextWords = make(map[uint64]struct{}, 32)
		}
		if _, dup := lc.seenTextWords[wh]; dup {
			continue
		}
		if leafAdded >= maxIndexedTextWordsPerLeaf || len(lc.textWordHashes) >= maxIndexedTextWordsPerRec {
			lc.textTruncated = true
			continue
		}
		lc.seenTextWords[wh] = struct{}{}
		lc.textWordHashes = append(lc.textWordHashes, wh)
		leafAdded++
	}
}

func (lc *leafCollector) rollbackTextTo(prevLen, prevCount int, prevTrunc bool) {
	if prevLen < len(lc.textWordHashes) {
		for _, wh := range lc.textWordHashes[prevLen:] {
			delete(lc.seenTextWords, wh)
		}
		lc.textWordHashes = lc.textWordHashes[:prevLen]
	}
	lc.textWordCount = prevCount
	lc.textTruncated = prevTrunc
}

func dedupSortedUint64(xs []uint64) []uint64 {
	if len(xs) <= 1 {
		return xs
	}
	slices.Sort(xs)
	n := 1
	for i := 1; i < len(xs); i++ {
		if xs[i] != xs[n-1] {
			xs[n] = xs[i]
			n++
		}
	}
	return xs[:n]
}

func (lc *leafCollector) addHash(h uint64) {
	lc.hashes = append(lc.hashes, h&^equalLeafTagMask)
}

func (lc *leafCollector) addDateHash(h uint64, isSlot bool) {
	v := (h &^ equalLeafTagMask) | equalLeafDateBit
	if isSlot {
		v |= equalLeafDateSlotBit
	}
	lc.hashes = append(lc.hashes, v)
}

func (lc *leafCollector) finish() []uint64 {
	return dedupSortedUint64(lc.hashes)
}

func (lc *leafCollector) finishWithText() ([]uint64, []uint64, int, bool) {
	return dedupSortedUint64(lc.hashes), dedupSortedUint64(lc.textWordHashes), lc.textWordCount, lc.textTruncated
}

// emitScalarLeaf hashes a scalar (path, value) leaf. If value parses as a
// date/time/epoch within +/-400 days of lc.clock, clock-distance rules apply:
//   - Recorded side: emits DATE_DIST (clock-distance bucket) AND RAW_DATE.
//   - Live side: emits RAW_DATE only when knownFromInbound(val) is true,
//     otherwise emits both DATE_DIST and RAW_DATE with equal date-match weight
//     so recorded order picks the earliest unserved fitting recording.
func (lc *leafCollector) emitScalarLeaf(kind byte, path string, val string, isNumeric bool) {
	if dt, ok := classifyDateTimeLeaf(val, isNumeric); ok {
		lc.emitDateTimeLeaf(kind, path, val, dt)
		return
	}
	var h maphash.Hash
	h.SetSeed(equalLeafHashSeed)
	_ = h.WriteByte(kind)
	_, _ = h.WriteString(path)
	_ = h.WriteByte(0)
	if isNumeric {
		_ = h.WriteByte('n')
	} else {
		_ = h.WriteByte('s')
	}
	_, _ = h.WriteString(val)
	lc.addHash(h.Sum64())
	if !isNumeric && lc.collectText {
		lc.collectTextLeafWords(kind, path, val)
	}
}

func (lc *leafCollector) emitScalarBytesLeaf(kind byte, path string, val []byte) {
	if len(val) >= 8 && len(val) <= equalLeafMaxTimestampLen {
		s := unsafe.String(unsafe.SliceData(val), len(val))
		if dt, ok := classifyDateTimeLeaf(s, false); ok {
			lc.emitDateTimeLeaf(kind, path, s, dt)
			return
		}
	}
	var h maphash.Hash
	h.SetSeed(equalLeafHashSeed)
	_ = h.WriteByte(kind)
	_, _ = h.WriteString(path)
	_ = h.WriteByte(0)
	_ = h.WriteByte('s')
	_, _ = h.Write(val)
	lc.addHash(h.Sum64())
	if lc.collectText && len(val) > 0 {
		lc.collectTextLeafWords(kind, path, unsafe.String(unsafe.SliceData(val), len(val)))
	}
}

func (lc *leafCollector) emitConstLeaf(kind byte, path string, tag byte) {
	var h maphash.Hash
	h.SetSeed(equalLeafHashSeed)
	_ = h.WriteByte(kind)
	_, _ = h.WriteString(path)
	_ = h.WriteByte(0)
	_ = h.WriteByte(tag)
	lc.addHash(h.Sum64())
}

func (lc *leafCollector) emitRawDateLeaf(kind byte, path string, rawVal string) {
	var h maphash.Hash
	h.SetSeed(equalLeafHashSeed)
	_ = h.WriteByte('D') // RAW_DATE tag
	_ = h.WriteByte(kind)
	_, _ = h.WriteString(path)
	_ = h.WriteByte(0)
	_, _ = h.WriteString(rawVal)
	lc.addDateHash(h.Sum64(), false)
}

func (lc *leafCollector) emitDateDistLeaf(kind byte, path string, subKind byte, fmtCode uint8, v1, v2 int64) {
	var h maphash.Hash
	h.SetSeed(equalLeafHashSeed)
	_ = h.WriteByte('T') // DATE_DIST tag
	_ = h.WriteByte(kind)
	_ = h.WriteByte(subKind)
	_ = h.WriteByte(fmtCode)
	_, _ = h.WriteString(path)
	var buf [16]byte
	binary.LittleEndian.PutUint64(buf[:8], uint64(v1))
	binary.LittleEndian.PutUint64(buf[8:], uint64(v2))
	_, _ = h.Write(buf[:])
	lc.addDateHash(h.Sum64(), subKind == 's')
}

func (lc *leafCollector) emitDateTimeLeaf(kind byte, path string, rawVal string, dt parsedDateTimeLeaf) {
	if lc.clock.IsZero() {
		lc.emitRawDateLeaf(kind, path, rawVal)
		return
	}
	clkUTC := lc.clock.UTC()
	var dayDelta int64
	if dt.isDateOnly || dt.isMidnight {
		valDay := time.Date(dt.t.Year(), dt.t.Month(), dt.t.Day(), 0, 0, 0, 0, time.UTC)
		clkDay := time.Date(clkUTC.Year(), clkUTC.Month(), clkUTC.Day(), 0, 0, 0, 0, time.UTC)
		dayDelta = int64(valDay.Sub(clkDay) / (24 * time.Hour))
		if dayDelta > equalLeafMaxDateDays || dayDelta < -equalLeafMaxDateDays {
			// Historical/fixed date beyond 400-day clock horizon: always raw.
			lc.emitRawDateLeaf(kind, path, rawVal)
			return
		}
		if lc.isRecorded {
			lc.emitDateDistLeaf(kind, path, 'd', dt.fmtCode, dayDelta, 0)
			lc.emitRawDateLeaf(kind, path, rawVal)
			return
		}
		if lc.knownFromInbound != nil && lc.knownFromInbound(rawVal) {
			lc.emitRawDateLeaf(kind, path, rawVal)
			return
		}
		// Emit both DATE_DIST and RAW_DATE with equal date-match weight so
		// non-date equal leaves and recorded order pick the earliest unserved
		// fitting recording (whether equal or at the same clock distance).
		lc.emitDateDistLeaf(kind, path, 'd', dt.fmtCode, dayDelta, 0)
		lc.emitRawDateLeaf(kind, path, rawVal)
		return
	}

	// Date-time or numeric epoch: check 400-day horizon using calendar day first
	// to avoid time.Duration overflow on extreme timestamps.
	valDay := time.Date(dt.t.Year(), dt.t.Month(), dt.t.Day(), 0, 0, 0, 0, time.UTC)
	clkDay := time.Date(clkUTC.Year(), clkUTC.Month(), clkUTC.Day(), 0, 0, 0, 0, time.UTC)
	dayDelta = int64(valDay.Sub(clkDay) / (24 * time.Hour))
	if dayDelta > equalLeafMaxDateDays+1 || dayDelta < -(equalLeafMaxDateDays+1) {
		lc.emitRawDateLeaf(kind, path, rawVal)
		return
	}
	delta := dt.t.Sub(clkUTC)
	const maxDur = time.Duration(equalLeafMaxDateDays) * 24 * time.Hour
	if delta > maxDur || delta < -maxDur {
		lc.emitRawDateLeaf(kind, path, rawVal)
		return
	}

	minBucket := int64(math.Round(delta.Seconds() / 60.0))
	emitSlot := dt.isDateTime && dt.t.Second() == 0 && dt.t.Nanosecond() == 0
	slotHM := int64(dt.t.Hour()*60 + dt.t.Minute())

	if lc.isRecorded {
		lc.emitDateDistLeaf(kind, path, 'm', dt.fmtCode, minBucket, 0)
		if emitSlot {
			lc.emitDateDistLeaf(kind, path, 's', dt.fmtCode, dayDelta, slotHM)
		}
		lc.emitRawDateLeaf(kind, path, rawVal)
		return
	}
	if lc.knownFromInbound != nil && lc.knownFromInbound(rawVal) {
		lc.emitRawDateLeaf(kind, path, rawVal)
		return
	}
	lc.emitDateDistLeaf(kind, path, 'm', dt.fmtCode, minBucket, 0)
	if emitSlot {
		lc.emitDateDistLeaf(kind, path, 's', dt.fmtCode, dayDelta, slotHM)
	}
	lc.emitRawDateLeaf(kind, path, rawVal)
}

type parsedDateTimeLeaf struct {
	t          time.Time
	fmtCode    uint8
	isDateOnly bool
	isMidnight bool
	isDateTime bool
}

const (
	dtFmtDateISO uint8 = iota + 1
	dtFmtDateCompact
	dtFmtDateDMY
	dtFmtDateDotYMD
	dtFmtDateDotDMY
	dtFmtDateNamedDMY
	dtFmtDateNamedYMD
	dtFmtCompactDateHour
	dtFmtRFC3339
	dtFmtISOSecond
	dtFmtSQLSecond
	dtFmtEpochSec
	dtFmtEpochMilli
	dtFmtEpochMicro
	dtFmtEpochNano
)

func equalLeafAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func classifyDateTimeLeaf(s string, isNumeric bool) (parsedDateTimeLeaf, bool) {
	n := len(s)
	if n < 8 || n > equalLeafMaxTimestampLen {
		return parsedDateTimeLeaf{}, false
	}

	// Fast digit/epoch paths (works for both JSON numbers and numeric strings).
	if equalLeafAllDigits(s) {
		switch n {
		case 8:
			if !isNumeric {
				if t, err := time.Parse("20060102", s); err == nil && t.Year() >= 2000 && t.Year() <= 2100 {
					return parsedDateTimeLeaf{t: t.UTC(), fmtCode: dtFmtDateCompact, isDateOnly: true}, true
				}
			}
			return parsedDateTimeLeaf{}, false
		case 10:
			// Check compact YYYYMMDDHH before 10-digit Unix seconds (matching dynamicval).
			if t, err := time.Parse("2006010215", s); err == nil && t.Year() >= 2000 && t.Year() <= 2100 {
				return parsedDateTimeLeaf{t: t.UTC(), fmtCode: dtFmtCompactDateHour, isDateTime: true}, true
			}
			if v, err := strconv.ParseInt(s, 10, 64); err == nil && v >= 1_000_000_000 && v <= 4_102_444_800 {
				return parsedDateTimeLeaf{t: time.Unix(v, 0).UTC(), fmtCode: dtFmtEpochSec}, true
			}
			return parsedDateTimeLeaf{}, false
		case 13:
			if v, err := strconv.ParseInt(s, 10, 64); err == nil && v >= 1_000_000_000_000 && v <= 4_102_444_800_000 {
				return parsedDateTimeLeaf{t: time.UnixMilli(v).UTC(), fmtCode: dtFmtEpochMilli}, true
			}
			return parsedDateTimeLeaf{}, false
		case 16:
			if v, err := strconv.ParseInt(s, 10, 64); err == nil && v >= 1_000_000_000_000_000 && v <= 4_102_444_800_000_000 {
				return parsedDateTimeLeaf{t: time.UnixMicro(v).UTC(), fmtCode: dtFmtEpochMicro}, true
			}
			return parsedDateTimeLeaf{}, false
		case 19:
			if v, err := strconv.ParseInt(s, 10, 64); err == nil && v >= 1_000_000_000_000_000_000 && v <= 4_102_444_800_000_000_000 {
				return parsedDateTimeLeaf{t: time.Unix(0, v).UTC(), fmtCode: dtFmtEpochNano}, true
			}
			return parsedDateTimeLeaf{}, false
		default:
			return parsedDateTimeLeaf{}, false
		}
	}
	if isNumeric {
		return parsedDateTimeLeaf{}, false
	}

	// Plain date formats (matching dynamicval.plainDateKind).
	switch n {
	case 10:
		if s[4] == '-' && s[7] == '-' {
			if t, err := time.Parse("2006-01-02", s); err == nil {
				return parsedDateTimeLeaf{t: t.UTC(), fmtCode: dtFmtDateISO, isDateOnly: true}, true
			}
		} else if s[2] == '/' && s[5] == '/' {
			if t, err := time.Parse("02/01/2006", s); err == nil {
				return parsedDateTimeLeaf{t: t.UTC(), fmtCode: dtFmtDateDMY, isDateOnly: true}, true
			}
		} else if s[4] == '.' && s[7] == '.' {
			if t, err := time.Parse("2006.01.02", s); err == nil {
				return parsedDateTimeLeaf{t: t.UTC(), fmtCode: dtFmtDateDotYMD, isDateOnly: true}, true
			}
		} else if s[2] == '.' && s[5] == '.' {
			if t, err := time.Parse("02.01.2006", s); err == nil {
				return parsedDateTimeLeaf{t: t.UTC(), fmtCode: dtFmtDateDotDMY, isDateOnly: true}, true
			}
		}
		return parsedDateTimeLeaf{}, false
	case 11:
		if s[2] == '-' && s[6] == '-' {
			if t, err := time.Parse("02-Jan-2006", s); err == nil {
				return parsedDateTimeLeaf{t: t.UTC(), fmtCode: dtFmtDateNamedDMY, isDateOnly: true}, true
			}
		} else if s[4] == '-' && s[8] == '-' {
			if t, err := time.Parse("2006-Jan-02", s); err == nil {
				return parsedDateTimeLeaf{t: t.UTC(), fmtCode: dtFmtDateNamedYMD, isDateOnly: true}, true
			}
		}
		return parsedDateTimeLeaf{}, false
	}

	// ISO / RFC3339 / SQL date-times (fast prefix check: YYYY-MM-DD[T ]).
	if n >= 19 && s[4] == '-' && s[7] == '-' && (s[10] == 'T' || s[10] == 't' || s[10] == ' ') && s[13] == ':' && s[16] == ':' {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			u := t.UTC()
			return parsedDateTimeLeaf{
				t:          u,
				fmtCode:    dtFmtRFC3339,
				isMidnight: u.Hour() == 0 && u.Minute() == 0 && u.Second() == 0 && u.Nanosecond() == 0,
				isDateTime: true,
			}, true
		}
		if t, err := time.Parse("2006-01-02T15:04:05.999999999", s); err == nil {
			u := t.UTC()
			return parsedDateTimeLeaf{
				t:          u,
				fmtCode:    dtFmtISOSecond,
				isMidnight: u.Hour() == 0 && u.Minute() == 0 && u.Second() == 0 && u.Nanosecond() == 0,
				isDateTime: true,
			}, true
		}
		if t, err := time.Parse("2006-01-02 15:04:05.999999999Z07:00", s); err == nil {
			u := t.UTC()
			return parsedDateTimeLeaf{
				t:          u,
				fmtCode:    dtFmtSQLSecond,
				isMidnight: u.Hour() == 0 && u.Minute() == 0 && u.Second() == 0 && u.Nanosecond() == 0,
				isDateTime: true,
			}, true
		}
		if t, err := time.Parse("2006-01-02 15:04:05.999999999", s); err == nil {
			u := t.UTC()
			return parsedDateTimeLeaf{
				t:          u,
				fmtCode:    dtFmtSQLSecond,
				isMidnight: u.Hour() == 0 && u.Minute() == 0 && u.Second() == 0 && u.Nanosecond() == 0,
				isDateTime: true,
			}, true
		}
	}

	return parsedDateTimeLeaf{}, false
}

func extractLiveEqualLeafHashes(r *req, n strictNoise, liveClock time.Time, knownFromInbound func(string) bool) []uint64 {
	leaves, _, _, _ := extractLiveEqualLeafAndTextHashes(r, n, liveClock, knownFromInbound)
	return leaves
}

func extractLiveEqualLeafAndTextHashes(r *req, n strictNoise, liveClock time.Time, knownFromInbound func(string) bool) ([]uint64, []uint64, int, bool) {
	lc := leafCollector{
		collectText:      true,
		clock:            liveClock,
		isRecorded:       false,
		knownFromInbound: knownFromInbound,
	}
	if r.url != nil && r.url.RawQuery != "" {
		collectQueryEqualLeaves(&lc, parseQueryValuesForFP(r.url.RawQuery), n)
	}
	ct := ""
	if r.header != nil {
		ct = r.header.Get("Content-Type")
	}
	collectBodyEqualLeaves(&lc, ct, r.body, n)
	return lc.finishWithText()
}

func extractRecordedEqualLeafHashes(m *models.Mock, n strictNoise) []uint64 {
	leaves, _, _, _ := extractRecordedEqualLeafAndTextHashes(m, n)
	return leaves
}

func extractRecordedEqualLeafAndTextHashes(m *models.Mock, n strictNoise) ([]uint64, []uint64, int, bool) {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil, nil, 0, false
	}
	r := m.Spec.HTTPReq
	lc := leafCollector{
		collectText: true,
		clock:       recordedTimestampOf(m),
		isRecorded:  true,
	}
	_, vals := recordedStrictURL(m)
	if len(vals) > 0 {
		collectQueryEqualLeaves(&lc, vals, n)
	}
	ct := headerValue(r.Header, "Content-Type")
	var body []byte
	if r.BodyUndecoded {
		if len(r.BodyRaw) > 0 {
			body = []byte(r.BodyRaw)
		}
	} else if len(r.Body) > 0 {
		body = unsafe.Slice(unsafe.StringData(r.Body), len(r.Body))
	}
	if fn := equalLeafExtractHook.Load(); fn != nil && len(body) > 0 {
		(*fn)(m)
	}
	collectBodyEqualLeaves(&lc, ct, body, n)
	return lc.finishWithText()
}

func collectQueryEqualLeaves(lc *leafCollector, vals url.Values, n strictNoise) {
	if len(vals) == 0 {
		return
	}
	for k, vs := range vals {
		if strings.HasPrefix(strings.ToLower(k), "keploy") {
			continue
		}
		if len(n.url) > 0 && maskURLNoise(k, n.url) != k {
			continue
		}
		for _, v := range vs {
			if len(n.url) > 0 && maskURLNoise(v, n.url) != v {
				continue
			}
			lc.emitScalarLeaf('Q', k, v, false)
		}
	}
}

func collectBodyEqualLeaves(lc *leafCollector, contentType string, body []byte, n strictNoise) {
	if len(body) == 0 {
		return
	}
	before := len(lc.hashes)
	mt := mediaTypeKey(contentType)

	// 1. Multipart bodies: stream each part directly into maphash (no size cap).
	if isMultipartMediaType(mt) {
		if collectMultipartEqualLeaves(lc, contentType, body) {
			return
		}
		emitWholeBinaryLeaf(lc, body)
		return
	}

	// 2. Form bodies (application/x-www-form-urlencoded).
	if mt == "application/x-www-form-urlencoded" {
		first, hasFirst := firstNonWSByte(body)
		if !hasFirst || (first != '{' && first != '[') {
			if collectFormEqualLeaves(lc, body, n.body) {
				return
			}
		}
	}

	first, hasFirst := firstNonWSByte(body)

	// 3. JSON / NDJSON bodies (streaming jsontext.Decoder, no size cap).
	if hasFirst && (first == '{' || first == '[') {
		if collectJSONOrNDJSONEqualLeaves(lc, body, n.body, 0, nil) {
			if len(lc.hashes) == before {
				emitWholeBinaryLeaf(lc, body)
			}
			return
		}
	}

	// 4. XML / SOAP bodies (streaming encoding/xml.Decoder, no size cap).
	if equalLeafIsXMLMediaType(mt) || (hasFirst && first == '<') {
		if collectXMLEqualLeaves(lc, body) {
			return
		}
	}

	// 5. NDJSON / plain text bodies (streaming line split, no size cap).
	if isNDJSONOrTextMediaType(mt) || looksLikeMultilineText(body) {
		if collectTextOrNDJSONEqualLeaves(lc, body, n.body) {
			return
		}
	}

	// 6. Single-line UTF-8 plain text without explicit text/* media type
	// (e.g. empty Content-Type or application/graphql) still indexes its text
	// words alongside the whole-body hash so text similarity matches it.
	if lc.collectText && isUTF8Text(body) {
		if len(body) <= maxTextRankScanBytes {
			lc.collectTextLeafWords('B', "", unsafe.String(unsafe.SliceData(body), len(body)))
		} else {
			lc.textTruncated = true
		}
	}
	// 7. Binary / other bodies: whole-body (len + full streaming hash).
	emitWholeBinaryLeaf(lc, body)
}

func equalLeafIsXMLMediaType(mt string) bool {
	return mt == "application/xml" || mt == "text/xml" || strings.HasSuffix(mt, "+xml")
}

func isNDJSONOrTextMediaType(mt string) bool {
	return mt == "application/x-ndjson" || mt == "application/ndjson" || strings.HasPrefix(mt, "text/")
}

func looksLikeMultilineText(body []byte) bool {
	sample := body
	if len(sample) > 512 {
		sample = sample[:512]
	}
	hasNL := false
	for _, b := range sample {
		if b == '\n' {
			hasNL = true
			continue
		}
		if b == 0 || (b < 0x20 && b != '\r' && b != '\t') {
			return false
		}
	}
	return hasNL
}

func emitWholeBinaryLeaf(lc *leafCollector, body []byte) {
	var h maphash.Hash
	h.SetSeed(equalLeafHashSeed)
	_ = h.WriteByte('B')
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(body)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(body)
	lc.addHash(h.Sum64())
}

func collectMultipartEqualLeaves(lc *leafCollector, contentType string, body []byte) bool {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || params["boundary"] == "" {
		return false
	}
	formData := strings.EqualFold(mt, "multipart/form-data")
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	parts := 0
	var ph maphash.Hash
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			if parts > 0 {
				lc.textTruncated = true
			}
			return parts > 0
		}
		if err != nil {
			if parts > 0 {
				lc.textTruncated = true
			}
			return parts > 0
		}
		name := multipartPartName(formData, p, parts)
		filename := p.FileName()
		ph.SetSeed(equalLeafHashSeed)
		partLen, copyErr := io.Copy(&ph, p)
		_ = p.Close()
		if copyErr != nil {
			if parts > 0 {
				lc.textTruncated = true
			}
			return parts > 0
		}
		contentSum := ph.Sum64()

		var lh maphash.Hash
		lh.SetSeed(equalLeafHashSeed)
		_ = lh.WriteByte('M')
		_, _ = lh.WriteString(name)
		_ = lh.WriteByte(0)
		_, _ = lh.WriteString(filename)
		var buf [16]byte
		binary.LittleEndian.PutUint64(buf[:8], uint64(partLen))
		binary.LittleEndian.PutUint64(buf[8:], contentSum)
		_, _ = lh.Write(buf[:])
		lc.addHash(lh.Sum64())

		// Also emit a filename-independent content leaf for file parts so an
		// identical large file uploaded under an app-made filename still ranks
		// above a different file.
		if filename != "" {
			lh.SetSeed(equalLeafHashSeed)
			_ = lh.WriteByte('m')
			_, _ = lh.WriteString(name)
			_ = lh.WriteByte(0)
			_, _ = lh.Write(buf[:])
			lc.addHash(lh.Sum64())
		}
		parts++
	}
}

func collectFormEqualLeaves(lc *leafCollector, body []byte, nl matcher.NoiseLookup) bool {
	bodyStr := unsafe.String(unsafe.SliceData(body), len(body))
	vals := parseQueryValuesForFP(bodyStr)
	if len(vals) == 0 {
		return false
	}
	for k, vs := range vals {
		if !nl.Empty() {
			if _, pats, noisy := nl.Entry(k); noisy {
				if len(pats) == 0 {
					continue
				}
				for _, v := range vs {
					if nl.Covers(k, v, true) {
						continue
					}
					lc.emitScalarLeaf('F', k, v, false)
				}
				continue
			}
		}
		for _, v := range vs {
			lc.emitScalarLeaf('F', k, v, false)
		}
	}
	return true
}

func collectJSONOrNDJSONEqualLeaves(lc *leafCollector, body []byte, nl matcher.NoiseLookup, embedDepth int, prefix []byte) bool {
	dec := jsontext.NewDecoder(
		bytes.NewReader(body),
		jsontext.AllowInvalidUTF8(true),
		jsontext.AllowDuplicateNames(true),
	)
	var stackBuf [256]byte
	pathBuf := stackBuf[:0]
	if len(prefix) > 0 {
		pathBuf = append(pathBuf, prefix...)
	}
	if !extractJSONValueLeaves(lc, dec, body, 0, embedDepth, nl, pathBuf) {
		return false
	}
	// Check if there are additional NDJSON documents in the stream.
	for {
		k := dec.PeekKind()
		if k == 0 {
			if _, err := dec.ReadToken(); errors.Is(err, io.EOF) {
				return true
			}
			return false
		}
		if k != '{' && k != '[' {
			return false
		}
		if !extractJSONValueLeaves(lc, dec, body, 0, embedDepth, nl, pathBuf) {
			return false
		}
	}
}

func extractJSONValueLeaves(
	lc *leafCollector,
	dec *jsontext.Decoder,
	body []byte,
	depth int,
	embedDepth int,
	nl matcher.NoiseLookup,
	pathBuf []byte,
) bool {
	switch dec.PeekKind() {
	case '{':
		if depth+1 > equalLeafMaxJSONDepth {
			return false
		}
		if _, err := dec.ReadToken(); err != nil {
			return false
		}
		for dec.PeekKind() != '}' {
			if dec.PeekKind() != '"' {
				return false
			}
			kb, ks, isB, ok := readJSONStringZeroCopy(dec, body)
			if !ok {
				return false
			}
			prevLen := len(pathBuf)
			if prevLen > 0 {
				pathBuf = append(pathBuf, '.')
			}
			if isB {
				pathBuf = append(pathBuf, kb...)
			} else {
				pathBuf = append(pathBuf, ks...)
			}
			if !nl.Empty() {
				childPath := unsafe.String(unsafe.SliceData(pathBuf), len(pathBuf))
				_, pats, noisy := nl.Entry(childPath)
				if noisy && len(pats) == 0 {
					if err := dec.SkipValue(); err != nil {
						return false
					}
					pathBuf = pathBuf[:prevLen]
					continue
				}
				if noisy && len(pats) > 0 && !isJSONContainerKind(dec.PeekKind()) {
					if err := dec.SkipValue(); err != nil {
						return false
					}
					pathBuf = pathBuf[:prevLen]
					continue
				}
			}
			if !extractJSONValueLeaves(lc, dec, body, depth+1, embedDepth, nl, pathBuf) {
				return false
			}
			pathBuf = pathBuf[:prevLen]
		}
		if _, err := dec.ReadToken(); err != nil {
			return false
		}
		return true

	case '[':
		if depth+1 > equalLeafMaxJSONDepth {
			return false
		}
		if _, err := dec.ReadToken(); err != nil {
			return false
		}
		prevLen := len(pathBuf)
		pathBuf = append(pathBuf, '[', ']')
		var elemPats []string
		elemNoisy := false
		if !nl.Empty() {
			elemPath := unsafe.String(unsafe.SliceData(pathBuf), len(pathBuf))
			_, elemPats, elemNoisy = nl.Entry(elemPath)
		}
		for dec.PeekKind() != ']' {
			switch {
			case elemNoisy && len(elemPats) == 0:
				if err := dec.SkipValue(); err != nil {
					return false
				}
			case elemNoisy && len(elemPats) > 0 && !isJSONContainerKind(dec.PeekKind()):
				if err := dec.SkipValue(); err != nil {
					return false
				}
			default:
				if !extractJSONValueLeaves(lc, dec, body, depth+1, embedDepth, nl, pathBuf) {
					return false
				}
			}
		}
		if _, err := dec.ReadToken(); err != nil {
			return false
		}
		_ = prevLen
		return true

	case '"':
		sb, ss, isB, ok := readJSONStringZeroCopy(dec, body)
		if !ok {
			return false
		}
		path := unsafe.String(unsafe.SliceData(pathBuf), len(pathBuf))
		// Handle JSON-inside-a-string (e.g. {"payload":"{\"uuid\":\"...\",\"kind\":\"A\"}"})
		// up to bounded nesting depth so inner static leaves still match.
		if embedDepth < equalLeafMaxEmbeddedJSONDepth {
			var rawBytes []byte
			if isB {
				rawBytes = sb
			} else {
				rawBytes = unsafe.Slice(unsafe.StringData(ss), len(ss))
			}
			if len(rawBytes) >= 2 {
				if fb, okFB := firstNonWSByte(rawBytes); okFB && (fb == '{' || fb == '[') {
					innerPrefix := make([]byte, 0, len(pathBuf)+1)
					innerPrefix = append(innerPrefix, pathBuf...)
					innerPrefix = append(innerPrefix, '$')
					beforeEmbed := len(lc.hashes)
					beforeTextLen, beforeTextCnt, beforeTextTrunc := len(lc.textWordHashes), lc.textWordCount, lc.textTruncated
					if collectJSONOrNDJSONEqualLeaves(lc, rawBytes, nl, embedDepth+1, innerPrefix) && len(lc.hashes) > beforeEmbed {
						return true
					}
					lc.hashes = lc.hashes[:beforeEmbed]
					lc.rollbackTextTo(beforeTextLen, beforeTextCnt, beforeTextTrunc)
				}
			}
		}
		if isB {
			lc.emitScalarBytesLeaf('J', path, sb)
		} else {
			lc.emitScalarLeaf('J', path, ss, false)
		}
		return true

	case '0':
		tok, err := dec.ReadToken()
		if err != nil || tok.Kind() != '0' {
			return false
		}
		raw := tok.String()
		path := unsafe.String(unsafe.SliceData(pathBuf), len(pathBuf))
		// Preserve exact epoch integer classification (10/13/16/19 digits) before
		// float normalization so 13-digit ms epochs keep clock-distance semantics.
		if len(raw) >= 10 && len(raw) <= 19 && equalLeafAllDigits(raw) {
			if dt, ok := classifyDateTimeLeaf(raw, true); ok {
				lc.emitDateTimeLeaf('J', path, raw, dt)
				return true
			}
		}
		if f, ferr := tok.Float(); ferr == nil {
			if f == 0 {
				f = 0
			}
			var h maphash.Hash
			h.SetSeed(equalLeafHashSeed)
			_ = h.WriteByte('J')
			_, _ = h.WriteString(path)
			_ = h.WriteByte(0)
			_ = h.WriteByte('n')
			var buf [8]byte
			binary.LittleEndian.PutUint64(buf[:], math.Float64bits(f))
			_, _ = h.Write(buf[:])
			lc.addHash(h.Sum64())
			return true
		}
		lc.emitScalarLeaf('J', path, raw, true)
		return true

	case 't':
		if _, err := dec.ReadToken(); err != nil {
			return false
		}
		lc.emitConstLeaf('J', unsafe.String(unsafe.SliceData(pathBuf), len(pathBuf)), 't')
		return true

	case 'f':
		if _, err := dec.ReadToken(); err != nil {
			return false
		}
		lc.emitConstLeaf('J', unsafe.String(unsafe.SliceData(pathBuf), len(pathBuf)), 'f')
		return true

	case 'n':
		if _, err := dec.ReadToken(); err != nil {
			return false
		}
		lc.emitConstLeaf('J', unsafe.String(unsafe.SliceData(pathBuf), len(pathBuf)), 'z')
		return true

	default:
		return false
	}
}

type xmlElemState struct {
	path string
	text bytes.Buffer
}

func collectXMLEqualLeaves(lc *leafCollector, body []byte) bool {
	dec := xml.NewDecoder(bytes.NewReader(body))
	var stack []xmlElemState
	before := len(lc.hashes)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return len(lc.hashes) > before
		}
		if err != nil {
			return len(lc.hashes) > before
		}
		switch t := tok.(type) {
		case xml.StartElement:
			p := t.Name.Local
			if len(stack) > 0 {
				p = stack[len(stack)-1].path + "/" + p
			}
			stack = append(stack, xmlElemState{path: p})
			for _, attr := range t.Attr {
				if attr.Name.Space == "xmlns" || attr.Name.Local == "xmlns" {
					continue
				}
				lc.emitScalarLeaf('X', p+"/@"+attr.Name.Local, attr.Value, false)
			}
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text.Write(t)
			}
		case xml.EndElement:
			if len(stack) > 0 {
				top := &stack[len(stack)-1]
				trimmed := bytes.TrimSpace(top.text.Bytes())
				if len(trimmed) > 0 {
					lc.emitScalarBytesLeaf('X', top.path, trimmed)
				}
				stack = stack[:len(stack)-1]
			}
		}
	}
}

func collectTextOrNDJSONEqualLeaves(lc *leafCollector, body []byte, nl matcher.NoiseLookup) bool {
	before := len(lc.hashes)
	linePrefix := []byte("line")
	rem := body
	for len(rem) > 0 {
		var line []byte
		if idx := bytes.IndexByte(rem, '\n'); idx >= 0 {
			line = rem[:idx]
			rem = rem[idx+1:]
		} else {
			line = rem
			rem = nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if line[0] == '{' || line[0] == '[' {
			beforeLine := len(lc.hashes)
			beforeTextLen, beforeTextCnt, beforeTextTrunc := len(lc.textWordHashes), lc.textWordCount, lc.textTruncated
			if collectJSONOrNDJSONEqualLeaves(lc, line, nl, 0, linePrefix) && len(lc.hashes) > beforeLine {
				continue
			}
			lc.hashes = lc.hashes[:beforeLine]
			lc.rollbackTextTo(beforeTextLen, beforeTextCnt, beforeTextTrunc)
		}
		var h maphash.Hash
		h.SetSeed(equalLeafHashSeed)
		_ = h.WriteByte('L')
		_, _ = h.Write(line)
		lc.addHash(h.Sum64())
		if lc.collectText {
			lc.collectTextLeafWords('L', "", unsafe.String(unsafe.SliceData(line), len(line)))
		}
	}
	return len(lc.hashes) > before
}
