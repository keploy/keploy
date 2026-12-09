package proxy

import (
	"math"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// bootEpochBound records the earliest non-zero ReqTimestampMock observed for a
// positive recorded boot epoch. When all observed mocks for epoch were undated,
// earliestReq is zero.
type bootEpochBound struct {
	epoch       int
	earliestReq time.Time
}

const undatedBootEpochNsec int32 = -1

// compactBootBound is a pointer-free 16-byte representation of a single
// positive boot epoch's earliest request timestamp for a hashed window key.
// epoch == 0 is a sentinel indicating that multiple positive epochs (or an
// epoch > MaxInt32) were observed for this hash and live in byKeyMulti.
type compactBootBound struct {
	earliestSec  int64
	earliestNsec int32 // [0, 999_999_999], or undatedBootEpochNsec (-1) when undated
	epoch        int32 // >0 for inline single-epoch entry; 0 when spilled to byKeyMulti
}

func makeCompactBootBound(epoch int32, reqTs time.Time) compactBootBound {
	if reqTs.IsZero() {
		return compactBootBound{earliestNsec: undatedBootEpochNsec, epoch: epoch}
	}
	return compactBootBound{
		earliestSec:  reqTs.Unix(),
		earliestNsec: int32(reqTs.Nanosecond()),
		epoch:        epoch,
	}
}

func (b *compactBootBound) lower(reqTs time.Time) {
	if reqTs.IsZero() {
		return
	}
	sec := reqTs.Unix()
	nsec := int32(reqTs.Nanosecond())
	if b.earliestNsec == undatedBootEpochNsec || sec < b.earliestSec || (sec == b.earliestSec && nsec < b.earliestNsec) {
		b.earliestSec = sec
		b.earliestNsec = nsec
	}
}

func (b compactBootBound) beforeCutoff(cutoffSec int64, cutoffNsec int32, zeroCutoff bool) bool {
	if zeroCutoff {
		return true
	}
	if b.earliestNsec == undatedBootEpochNsec {
		return false
	}
	return b.earliestSec < cutoffSec || (b.earliestSec == cutoffSec && b.earliestNsec < cutoffNsec)
}

func (b compactBootBound) toBound() bootEpochBound {
	if b.earliestNsec == undatedBootEpochNsec {
		return bootEpochBound{epoch: int(b.epoch)}
	}
	return bootEpochBound{
		epoch:       int(b.epoch),
		earliestReq: time.Unix(b.earliestSec, int64(b.earliestNsec)).UTC(),
	}
}

// hashBootEpochKey computes a zero-allocation 64-bit FNV-1a digest of a Pass-2
// window key so bootEpochIndex retains no key strings and keeps its per-key
// map completely pointer-free. A hash collision only conservatively raises the
// returned max boot epoch upper bound and never hides a higher boot epoch.
func hashBootEpochKey(s string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	return h
}

// bootEpochIndex tracks positive recorded boot epochs (>0) and their earliest
// request timestamp, both store-wide and partitioned by Pass-2 window key
// (with unkeyed/pinned mocks tracked per kind).
//
// Finalized DiskMocks / UnfilteredWindow instances share an immutable
// *bootEpochIndex lock-free; MockManager guards mutable per-set updates inside
// bootEpochStore. A nil *bootEpochIndex means no mock with boot_epoch > 0 has
// been observed (the common single-boot fast path).
type bootEpochIndex struct {
	all           []bootEpochBound
	byKey         map[uint64]compactBootBound
	byKeyMulti    map[uint64][]bootEpochBound
	unkeyedByKind map[models.Kind][]bootEpochBound
}

// bootEpochStore guards a mutable per-set bootEpochIndex for MockManager.
// Single-boot sets (!hasAny.Load()) stay completely lock-free on reads and
// resets; multi-boot sets update in place in O(1) per mock under a leaf
// RWMutex with no index cloning.
type bootEpochStore struct {
	hasAny atomic.Bool
	mu     sync.RWMutex
	idx    *bootEpochIndex
}

func (s *bootEpochStore) reset() {
	if !s.hasAny.Load() {
		return
	}
	s.mu.Lock()
	s.idx = nil
	s.hasAny.Store(false)
	s.mu.Unlock()
}

func (s *bootEpochStore) maxBefore(cutoff time.Time, kind models.Kind, keys ...string) int {
	if s == nil || !s.hasAny.Load() {
		return 0
	}
	s.mu.RLock()
	ep := s.idx.maxBefore(cutoff, kind, keys...)
	s.mu.RUnlock()
	return ep
}

func (idx *bootEpochIndex) clone() *bootEpochIndex {
	if idx == nil {
		return &bootEpochIndex{}
	}
	out := &bootEpochIndex{
		all: append([]bootEpochBound(nil), idx.all...),
	}
	if len(idx.byKey) > 0 {
		out.byKey = make(map[uint64]compactBootBound, len(idx.byKey))
		for k, v := range idx.byKey {
			out.byKey[k] = v
		}
	}
	if len(idx.byKeyMulti) > 0 {
		out.byKeyMulti = make(map[uint64][]bootEpochBound, len(idx.byKeyMulti))
		for k, v := range idx.byKeyMulti {
			out.byKeyMulti[k] = append([]bootEpochBound(nil), v...)
		}
	}
	if len(idx.unkeyedByKind) > 0 {
		out.unkeyedByKind = make(map[models.Kind][]bootEpochBound, len(idx.unkeyedByKind))
		for k, v := range idx.unkeyedByKind {
			out.unkeyedByKind[k] = append([]bootEpochBound(nil), v...)
		}
	}
	return out
}

func upsertBootEpochBound(bounds []bootEpochBound, epoch int, reqTs time.Time) []bootEpochBound {
	for i := range bounds {
		if bounds[i].epoch == epoch {
			if !reqTs.IsZero() && (bounds[i].earliestReq.IsZero() || reqTs.Before(bounds[i].earliestReq)) {
				bounds[i].earliestReq = reqTs
			}
			return bounds
		}
	}
	return append(bounds, bootEpochBound{epoch: epoch, earliestReq: reqTs})
}

// add records a mock with epoch > 0 into a mutable (unshared) bootEpochIndex.
func (idx *bootEpochIndex) add(epoch int, reqTs time.Time, kind models.Kind, windowKeys []string) {
	if epoch <= 0 {
		return
	}
	idx.all = upsertBootEpochBound(idx.all, epoch, reqTs)
	if len(windowKeys) == 0 {
		if idx.unkeyedByKind == nil {
			idx.unkeyedByKind = make(map[models.Kind][]bootEpochBound)
		}
		idx.unkeyedByKind[kind] = upsertBootEpochBound(idx.unkeyedByKind[kind], epoch, reqTs)
		return
	}
	if idx.byKey == nil {
		idx.byKey = make(map[uint64]compactBootBound, len(windowKeys))
	}
	fitsCompact := epoch <= math.MaxInt32
	for _, k := range windowKeys {
		h := hashBootEpochKey(k)
		cur, ok := idx.byKey[h]
		if !ok {
			if fitsCompact {
				idx.byKey[h] = makeCompactBootBound(int32(epoch), reqTs)
				continue
			}
			idx.byKey[h] = compactBootBound{}
			if idx.byKeyMulti == nil {
				idx.byKeyMulti = make(map[uint64][]bootEpochBound)
			}
			idx.byKeyMulti[h] = []bootEpochBound{{epoch: epoch, earliestReq: reqTs}}
			continue
		}
		if cur.epoch > 0 {
			if fitsCompact && int(cur.epoch) == epoch {
				cur.lower(reqTs)
				idx.byKey[h] = cur
				continue
			}
			if idx.byKeyMulti == nil {
				idx.byKeyMulti = make(map[uint64][]bootEpochBound)
			}
			idx.byKeyMulti[h] = []bootEpochBound{cur.toBound(), {epoch: epoch, earliestReq: reqTs}}
			idx.byKey[h] = compactBootBound{}
			continue
		}
		idx.byKeyMulti[h] = upsertBootEpochBound(idx.byKeyMulti[h], epoch, reqTs)
	}
}

func maxBootEpochBefore(bounds []bootEpochBound, cutoff time.Time) int {
	hi := 0
	for _, b := range bounds {
		if b.epoch <= hi {
			continue
		}
		if cutoff.IsZero() || (!b.earliestReq.IsZero() && b.earliestReq.Before(cutoff)) {
			hi = b.epoch
		}
	}
	return hi
}

// maxBefore returns the highest positive boot epoch whose earliest request
// timestamp precedes cutoff (or across all timestamps when cutoff is zero).
// When keys are supplied, only entries matching kind's unkeyed/pinned bucket
// or any requested key are consulted; when keys are empty, all recorded
// positive epochs are consulted.
func (idx *bootEpochIndex) maxBefore(cutoff time.Time, kind models.Kind, keys ...string) int {
	if idx == nil {
		return 0
	}
	if len(keys) == 0 {
		return maxBootEpochBefore(idx.all, cutoff)
	}
	hi := 0
	if kind != "" {
		if ep := maxBootEpochBefore(idx.unkeyedByKind[kind], cutoff); ep > hi {
			hi = ep
		}
	}
	if ep := maxBootEpochBefore(idx.unkeyedByKind[""], cutoff); ep > hi {
		hi = ep
	}
	if len(idx.byKey) == 0 {
		return hi
	}
	zeroCutoff := cutoff.IsZero()
	var cutoffSec int64
	var cutoffNsec int32
	if !zeroCutoff {
		cutoffSec = cutoff.Unix()
		cutoffNsec = int32(cutoff.Nanosecond())
	}
	for _, k := range keys {
		h := hashBootEpochKey(k)
		b, ok := idx.byKey[h]
		if !ok {
			continue
		}
		if b.epoch > 0 {
			if int(b.epoch) > hi && b.beforeCutoff(cutoffSec, cutoffNsec, zeroCutoff) {
				hi = int(b.epoch)
			}
			continue
		}
		if ep := maxBootEpochBefore(idx.byKeyMulti[h], cutoff); ep > hi {
			hi = ep
		}
	}
	return hi
}
