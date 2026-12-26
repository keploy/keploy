package reportdb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"unsafe"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

const (
	// DefaultSpillThresholdBytes is the per-set unique body-byte threshold
	// (64 MiB) past which TestReport offloads TestResult bodies into an
	// unlinked temp file in os.TempDir() ($TMPDIR).
	DefaultSpillThresholdBytes int64 = 64 << 20

	spillWriteBufSize = 256 << 10
	spillReadBufSize  = 512 << 10
	maxRetainedEncBuf = 1 << 20
)

func (fe *TestReport) effectiveSpillThresholdBytes() int64 {
	if fe.SpillThresholdBytes != 0 {
		return fe.SpillThresholdBytes
	}
	return DefaultSpillThresholdBytes
}

func (fe *TestReport) spillWriteOptions() spillWriteOpts {
	return spillWriteOpts{
		maxFileBytes: fe.maxSpillFileBytes,
		writeHook:    fe.writeSpillHook,
	}
}

// spillHandle owns an open temporary spill file with atomic refcounting so
// streaming readers and shallow-read leases can hydrate bodies after releasing
// TestReport.m without racing ClearTestCaseResults or Close.
type spillHandle struct {
	f    *os.File
	path string // non-empty on Windows where open files cannot be unlinked
	refs atomic.Int32
}

func newSpillHandle(reportDir string) (*spillHandle, error) {
	f, path, err := openSpillFile(reportDir)
	if err != nil {
		return nil, err
	}
	h := &spillHandle{f: f, path: path}
	h.refs.Store(1)
	return h, nil
}

func (h *spillHandle) retain() {
	if h != nil {
		h.refs.Add(1)
	}
}

func (h *spillHandle) release(logger *zap.Logger) error {
	if h == nil {
		return nil
	}
	if h.refs.Add(-1) != 0 {
		return nil
	}
	var firstErr error
	path := h.path
	if h.f != nil {
		if err := h.f.Close(); err != nil {
			firstErr = err
			if logger != nil {
				logger.Warn("failed to close temporary test-result spill file", zap.String("path", path), zap.Error(err))
			}
		}
		h.f = nil
	}
	if path != "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			if firstErr == nil {
				firstErr = err
			}
			if logger != nil {
				logger.Warn("failed to remove temporary test-result spill file", zap.String("path", path), zap.Error(err))
			}
		}
		h.path = ""
	}
	return firstErr
}

// bodyRef locates one TestResult's offloaded body record inside spillHandle.f.
type bodyRef struct {
	off       int64
	size      int32
	hasBodies bool
}

type spillWriteOpts struct {
	maxFileBytes int64
	writeHook    func(off int64, n int) error
}

// offsetWriter writes at an explicit offset using WriteAt so concurrent
// readers using ReadAt never contend on or disturb the file offset.
type offsetWriter struct {
	f                  *os.File
	off                int64
	opts               spillWriteOpts
	checkedOff         *int64
	evictedOff         *int64
	pressureCheckedOff *int64
}

func (w *offsetWriter) Write(p []byte) (int, error) {
	if w.opts.writeHook != nil {
		if err := w.opts.writeHook(w.off, len(p)); err != nil {
			return 0, err
		}
	}
	if w.opts.maxFileBytes > 0 && w.off+int64(len(p)) > w.opts.maxFileBytes {
		return 0, errors.New("no space left on device")
	}
	if err := checkSpillFileFreeSpace(w.f, w.off, int64(len(p)), w.checkedOff); err != nil {
		return 0, err
	}
	written := 0
	for len(p) > 0 {
		n, err := w.f.WriteAt(p, w.off)
		w.off += int64(n)
		written += n
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	paceSpillPageCache(w.f, w.off, w.evictedOff, w.pressureCheckedOff)
	return written, nil
}

func readAllAt(f *os.File, buf []byte, off int64) error {
	for len(buf) > 0 {
		n, err := f.ReadAt(buf, off)
		buf = buf[n:]
		off += int64(n)
		if err != nil {
			if errors.Is(err, io.EOF) && len(buf) == 0 {
				return nil
			}
			return err
		}
	}
	return nil
}

// estimateResultBodyBytes estimates the unique byte size of the heavy body
// fields on r, deduplicating shared underlying string backing pointers so
// aliased strings (such as Res.Body and BodyResult[0].Expected) are only
// counted once.
func estimateResultBodyBytes(r *models.TestResult) int64 {
	type span struct {
		ptr *byte
		n   int
	}
	var stack [8]span
	seen := stack[:0]
	var total int64

	add := func(s string) {
		if len(s) == 0 {
			return
		}
		p := unsafe.StringData(s)
		for i := range seen {
			if seen[i].ptr == p {
				if len(s) > seen[i].n {
					total += int64(len(s) - seen[i].n)
					seen[i].n = len(s)
				}
				return
			}
		}
		seen = append(seen, span{ptr: p, n: len(s)})
		total += int64(len(s))
	}

	add(r.Req.Body)
	add(r.Res.Body)
	add(r.GrpcReq.Body.DecodedData)
	add(r.GrpcRes.Body.DecodedData)
	for i := range r.Result.BodyResult {
		add(r.Result.BodyResult[i].Expected)
		add(r.Result.BodyResult[i].Actual)
	}
	return total
}

func hasAnyBody(r *models.TestResult) bool {
	if r.Req.Body != "" || r.Res.Body != "" ||
		r.GrpcReq.Body.DecodedData != "" || r.GrpcRes.Body.DecodedData != "" {
		return true
	}
	for i := range r.Result.BodyResult {
		if r.Result.BodyResult[i].Expected != "" || r.Result.BodyResult[i].Actual != "" {
			return true
		}
	}
	return false
}

// clearRowBodies zeroes only the offloaded body string fields on r without
// mutating the caller's Result.BodyResult slice backing array.
func clearRowBodies(r *models.TestResult) {
	r.Req.Body = ""
	r.Res.Body = ""
	r.GrpcReq.Body.DecodedData = ""
	r.GrpcRes.Body.DecodedData = ""
	if len(r.Result.BodyResult) > 0 {
		cloned := make([]models.BodyResult, len(r.Result.BodyResult))
		copy(cloned, r.Result.BodyResult)
		for j := range cloned {
			cloned[j].Expected = ""
			cloned[j].Actual = ""
		}
		r.Result.BodyResult = cloned
	}
}

// encodeBodyRecord encodes the 6 heavy body fields of r into a compact
// length-prefixed binary record with in-row string deduplication. Returns
// (buf, false) when all body fields are empty.
func encodeBodyRecord(dst []byte, r *models.TestResult) ([]byte, bool) {
	if !hasAnyBody(r) {
		return dst[:0], false
	}

	var distinctArr [8]string
	distinct := distinctArr[:0]
	var slotArr [8]uint32
	slotIdx := slotArr[:0]

	addSlot := func(s string) {
		if s == "" {
			slotIdx = append(slotIdx, 0)
			return
		}
		p := unsafe.StringData(s)
		for i, d := range distinct {
			if len(d) == len(s) && (unsafe.StringData(d) == p || d == s) {
				slotIdx = append(slotIdx, uint32(i+1))
				return
			}
		}
		distinct = append(distinct, s)
		slotIdx = append(slotIdx, uint32(len(distinct)))
	}

	addSlot(r.Req.Body)
	addSlot(r.Res.Body)
	addSlot(r.GrpcReq.Body.DecodedData)
	addSlot(r.GrpcRes.Body.DecodedData)
	for j := range r.Result.BodyResult {
		addSlot(r.Result.BodyResult[j].Expected)
		addSlot(r.Result.BodyResult[j].Actual)
	}

	buf := dst[:0]
	buf = binary.AppendUvarint(buf, uint64(len(distinct)))
	for _, d := range distinct {
		buf = binary.AppendUvarint(buf, uint64(len(d)))
		buf = append(buf, d...)
	}
	buf = binary.AppendUvarint(buf, uint64(len(slotIdx)))
	for _, idx := range slotIdx {
		buf = binary.AppendUvarint(buf, uint64(idx))
	}
	return buf, true
}

// spillSeqReader buffers sequential reads from a spill file using ReadAt so
// streaming large sets coalesces thousands of small pread syscalls into large
// sequential chunks while still supporting arbitrary offsets.
type spillSeqReader struct {
	f        *os.File
	fileSize int64
	buf      []byte
	bufOff   int64
	bufLen   int
	aheadOff int64
	started  bool
}

func newSpillSeqReader(f *os.File, fileSize int64) *spillSeqReader {
	return &spillSeqReader{
		f:        f,
		fileSize: fileSize,
	}
}

// readSlice returns a slice holding size bytes starting at off. For records up
// to spillReadBufSize, the returned slice aliases the internal read buffer and
// remains valid until the next readSlice call; larger records read into
// overflowScratch.
func (r *spillSeqReader) readSlice(off int64, size int, overflowScratch *[]byte) ([]byte, error) {
	if r.f == nil {
		return nil, fmt.Errorf("%s spilled body handle is closed", utils.Emoji)
	}
	if !r.started {
		r.started = true
		adviseSpillReadStart(r.f, r.fileSize, &r.aheadOff)
	} else {
		adviseSpillReadAhead(r.f, off+int64(size), r.fileSize, &r.aheadOff)
	}
	if size > spillReadBufSize {
		buf := *overflowScratch
		if cap(buf) < size {
			buf = make([]byte, size)
		} else {
			buf = buf[:size]
		}
		if err := readAllAt(r.f, buf, off); err != nil {
			return nil, fmt.Errorf("%s failed to read spilled test result body: %w", utils.Emoji, err)
		}
		if cap(buf) > maxRetainedEncBuf {
			*overflowScratch = nil
		} else {
			*overflowScratch = buf
		}
		return buf, nil
	}
	if off >= r.bufOff && off+int64(size) <= r.bufOff+int64(r.bufLen) {
		rel := int(off - r.bufOff)
		return r.buf[rel : rel+size], nil
	}
	if r.buf == nil {
		r.buf = make([]byte, spillReadBufSize)
	}
	want := spillReadBufSize
	if r.fileSize > 0 && off < r.fileSize && r.fileSize-off < int64(want) {
		want = int(r.fileSize - off)
	}
	if want < size {
		want = size
	}
	total := 0
	for total < want {
		n, err := r.f.ReadAt(r.buf[total:want], off+int64(total))
		total += n
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("%s failed to read spilled test result body: %w", utils.Emoji, err)
		}
		if n == 0 {
			break
		}
	}
	if total < size {
		return nil, fmt.Errorf("%s failed to read spilled test result body: %w", utils.Emoji, io.ErrUnexpectedEOF)
	}
	r.bufOff = off
	r.bufLen = total
	return r.buf[:size], nil
}

// hydrateRowBodiesFromBytes decodes raw into dst. When transient is true, the
// decoded strings alias raw via unsafe.String and BodyResult reuses
// bodyResScratch; callers must only use transient=true when dst is consumed
// synchronously before the next readSlice call (internal report streaming).
func hydrateRowBodiesFromBytes(raw []byte, dst *models.TestResult, transient bool, bodyResScratch *[]models.BodyResult) error {
	rem := raw
	dCount, n := binary.Uvarint(rem)
	if n <= 0 || dCount > uint64(len(rem)) {
		return fmt.Errorf("%s corrupt spilled body record header", utils.Emoji)
	}
	rem = rem[n:]

	var distinctArr [8]string
	var distinct []string
	if dCount <= uint64(len(distinctArr)) {
		distinct = distinctArr[:dCount]
	} else {
		distinct = make([]string, dCount)
	}
	for i := uint64(0); i < dCount; i++ {
		slen, n := binary.Uvarint(rem)
		if n <= 0 || slen > uint64(len(rem)-n) {
			return fmt.Errorf("%s corrupt spilled body string length", utils.Emoji)
		}
		rem = rem[n:]
		if slen == 0 {
			distinct[i] = ""
		} else if transient {
			distinct[i] = unsafe.String(unsafe.SliceData(rem[:slen]), int(slen))
		} else {
			distinct[i] = string(rem[:slen])
		}
		rem = rem[slen:]
	}

	sCount, n := binary.Uvarint(rem)
	if n <= 0 || sCount < 4 || (sCount-4)%2 != 0 {
		return fmt.Errorf("%s corrupt spilled body slot count", utils.Emoji)
	}
	rem = rem[n:]

	nextSlot := func() (string, error) {
		idx, n := binary.Uvarint(rem)
		if n <= 0 || idx > dCount {
			return "", fmt.Errorf("%s corrupt spilled body slot index", utils.Emoji)
		}
		rem = rem[n:]
		if idx == 0 {
			return "", nil
		}
		return distinct[idx-1], nil
	}

	var err error
	if dst.Req.Body, err = nextSlot(); err != nil {
		return err
	}
	if dst.Res.Body, err = nextSlot(); err != nil {
		return err
	}
	if dst.GrpcReq.Body.DecodedData, err = nextSlot(); err != nil {
		return err
	}
	if dst.GrpcRes.Body.DecodedData, err = nextSlot(); err != nil {
		return err
	}

	bodyPairs := int((sCount - 4) / 2)
	if len(dst.Result.BodyResult) > 0 && bodyPairs > 0 {
		var cloned []models.BodyResult
		if transient && bodyResScratch != nil {
			need := len(dst.Result.BodyResult)
			if cap(*bodyResScratch) < need {
				*bodyResScratch = make([]models.BodyResult, need)
			}
			cloned = (*bodyResScratch)[:need]
		} else {
			cloned = make([]models.BodyResult, len(dst.Result.BodyResult))
		}
		copy(cloned, dst.Result.BodyResult)
		for j := 0; j < bodyPairs; j++ {
			exp, err := nextSlot()
			if err != nil {
				return err
			}
			act, err := nextSlot()
			if err != nil {
				return err
			}
			if j < len(cloned) {
				cloned[j].Expected = exp
				cloned[j].Actual = act
			}
		}
		dst.Result.BodyResult = cloned
	} else {
		for j := 0; j < bodyPairs*2; j++ {
			if _, err := nextSlot(); err != nil {
				return err
			}
		}
	}
	return nil
}

// hydrateRowBodiesReader reads ref through sr and decodes bodies onto dst.
func hydrateRowBodiesReader(sr *spillSeqReader, ref bodyRef, dst *models.TestResult, scratch *[]byte, transient bool, bodyResScratch *[]models.BodyResult) error {
	if !ref.hasBodies || ref.size <= 0 {
		return nil
	}
	raw, err := sr.readSlice(ref.off, int(ref.size), scratch)
	if err != nil {
		return err
	}
	return hydrateRowBodiesFromBytes(raw, dst, transient, bodyResScratch)
}

type verdictEntry struct {
	testCaseID    string
	status        models.TestStatus
	unsent        bool
	callUnmatched bool
}

func isCallUnmatchedFailure(r *models.TestResult) bool {
	return r != nil && r.Status == models.TestStatusFailed && slices.Contains(r.FailureInfo.Category, models.CallUnmatched)
}

// isUnsentTestResult reports whether r was never sent to the application
// (either every template failure was a load-time refusal, or the selected test
// case was not on disk) so --must-pass keeps it rather than deleting it.
func isUnsentTestResult(r *models.TestResult) bool {
	if r.FailureInfo.NotFound != "" {
		return true
	}
	if len(r.TemplateFailures) == 0 {
		return false
	}
	for _, f := range r.TemplateFailures {
		if !f.Refused {
			return false
		}
	}
	return true
}

type stagedEntry struct {
	row       models.TestResult
	ref       bodyRef
	bodyBytes int64
}

// resultBucket stores a single (testRunID, testSetID)'s TestResult rows.
// Lightweight metadata stays in memory in b.mem so all non-body fields,
// empty slices/maps, and pointers remain untouched; once unique body bytes
// exceed the spill threshold, heavy body strings are offloaded to an unlinked
// temp file and referenced by b.refs. All methods require TestReport.m.
type resultBucket struct {
	mem          []models.TestResult
	refs         []bodyRef // parallel to mem
	memBodyBytes int64     // unique body bytes currently retained in memory across mem + staged

	staged      map[string]stagedEntry
	stagedOrder []string

	handle              *spillHandle
	bwTarget            *offsetWriter
	bw                  *bufio.Writer
	recBuf              []byte
	spillBytes          int64
	freeSpaceCheckedOff int64
	pageEvictedOff      int64
	pressureCheckedOff  int64
	spillDisabled       bool
	warnedSpill         bool

	verdicts       []verdictEntry
	verdictsSynced bool
}

func (b *resultBucket) spilled() bool {
	return b.handle != nil && b.spillBytes > 0
}

func (b *resultBucket) ensureSpillHandle(reportDir string, logger *zap.Logger) error {
	if b.handle != nil {
		return nil
	}
	h, err := newSpillHandle(reportDir)
	if err != nil {
		b.spillDisabled = true
		if !b.warnedSpill && logger != nil {
			b.warnedSpill = true
			logger.Warn("failed to open temporary spill file for test results; keeping rows in memory", zap.Error(err))
		}
		return err
	}
	b.handle = h
	b.freeSpaceCheckedOff = 0
	b.pageEvictedOff = 0
	b.pressureCheckedOff = 0
	b.bwTarget = &offsetWriter{
		f:                  h.f,
		checkedOff:         &b.freeSpaceCheckedOff,
		evictedOff:         &b.pageEvictedOff,
		pressureCheckedOff: &b.pressureCheckedOff,
	}
	return nil
}

func (b *resultBucket) writeBodyRecord(row *models.TestResult, opts spillWriteOpts) (bodyRef, error) {
	raw, ok := encodeBodyRecord(b.recBuf, row)
	b.recBuf = raw
	if !ok {
		return bodyRef{}, nil
	}
	if len(raw) > math.MaxInt32 {
		return bodyRef{}, fmt.Errorf("spilled body record exceeds max size: %d bytes", len(raw))
	}
	startOff := b.spillBytes
	b.bwTarget.off = startOff
	b.bwTarget.opts = opts
	if _, err := b.bwTarget.Write(raw); err != nil {
		return bodyRef{}, err
	}
	b.spillBytes = startOff + int64(len(raw))
	if cap(b.recBuf) > maxRetainedEncBuf {
		b.recBuf = nil
	}
	return bodyRef{
		off:       startOff,
		size:      int32(len(raw)),
		hasBodies: true,
	}, nil
}

// rollbackSpillToMemory reads every already-spilled row back into memory and
// closes the spill file so a full or low-space disk immediately reclaims all
// spill blocks without losing any test result.
func (b *resultBucket) rollbackSpillToMemory(logger *zap.Logger) {
	if b.handle == nil {
		return
	}
	if b.spillBytes == 0 {
		_ = b.handle.release(logger)
		b.handle = nil
		b.bw = nil
		b.bwTarget = nil
		return
	}
	var scratch []byte
	sr := newSpillSeqReader(b.handle.f, b.spillBytes)
	for i := range b.mem {
		if i < len(b.refs) && b.refs[i].hasBodies {
			if err := hydrateRowBodiesReader(sr, b.refs[i], &b.mem[i], &scratch, false, nil); err != nil {
				if logger != nil {
					logger.Warn("failed to hydrate spilled row during disk-full rollback; keeping spill file open", zap.Error(err))
				}
				return
			}
			b.refs[i] = bodyRef{}
			b.memBodyBytes += estimateResultBodyBytes(&b.mem[i])
		}
	}
	for _, id := range b.stagedOrder {
		entry, ok := b.staged[id]
		if !ok || !entry.ref.hasBodies {
			continue
		}
		if err := hydrateRowBodiesReader(sr, entry.ref, &entry.row, &scratch, false, nil); err != nil {
			if logger != nil {
				logger.Warn("failed to hydrate staged spilled row during disk-full rollback; keeping spill file open", zap.Error(err))
			}
			return
		}
		entry.ref = bodyRef{}
		b.staged[id] = entry
		b.memBodyBytes += entry.bodyBytes
	}
	_ = b.handle.release(logger)
	b.handle = nil
	b.bw = nil
	b.bwTarget = nil
	b.spillBytes = 0
	b.freeSpaceCheckedOff = 0
	b.pageEvictedOff = 0
	b.pressureCheckedOff = 0
}

// tryOffloadRow writes row's bodies to b.handle and clears them from row ONLY
// after bw.Flush() succeeds. On write error (e.g. disk full or below free-space
// floor), row's bodies stay intact in memory, b.spillDisabled is latched, a
// warning is logged once, and already-spilled rows are read back into memory
// with the spill file closed so disk space is reclaimed immediately.
func (b *resultBucket) tryOffloadRow(row *models.TestResult, opts spillWriteOpts, logger *zap.Logger) (bodyRef, bool) {
	if b.spillDisabled || b.handle == nil {
		return bodyRef{}, false
	}
	if !hasAnyBody(row) {
		return bodyRef{}, true
	}
	ref, err := b.writeBodyRecord(row, opts)
	if err != nil {
		b.spillDisabled = true
		if !b.warnedSpill && logger != nil {
			b.warnedSpill = true
			logger.Warn("failed to spill test result body to temporary file; moving rows back to memory and closing spill file", zap.Error(err))
		}
		b.rollbackSpillToMemory(logger)
		return bodyRef{}, false
	}
	if ref.hasBodies {
		clearRowBodies(row)
	}
	return ref, true
}

const initialSpillFreeOSMinBytes int64 = 32 << 20

// spillAllInMemory transitions the bucket to spilled mode and offloads every
// unspilled row currently in b.mem and b.staged using coalesced 256 KiB
// buffered writes. Bodies are cleared ONLY after each flushed batch succeeds;
// if any write or flush fails mid-way, unflushed rows stay intact in memory
// and already-flushed rows are rolled back to memory with zero data loss.
// Returns true when at least initialSpillFreeOSMinBytes were offloaded so the
// caller can release freed heap spans to the OS once the bucket lock is
// dropped.
func (b *resultBucket) spillAllInMemory(reportDir string, opts spillWriteOpts, logger *zap.Logger) bool {
	if err := b.ensureSpillHandle(reportDir, logger); err != nil {
		return false
	}

	type pendingSpill struct {
		memIdx    int
		stagedID  string
		ref       bodyRef
		bodyBytes int64
	}

	b.bwTarget.off = b.spillBytes
	b.bwTarget.opts = opts
	bw := bufio.NewWriterSize(b.bwTarget, spillWriteBufSize)
	b.bw = bw
	defer func() {
		b.bw = nil
		if cap(b.recBuf) > maxRetainedEncBuf {
			b.recBuf = nil
		}
	}()

	var offloaded int64
	nextOff := b.spillBytes
	pending := make([]pendingSpill, 0, 32)

	failAndRollback := func(err error) bool {
		b.spillDisabled = true
		if !b.warnedSpill && logger != nil {
			b.warnedSpill = true
			logger.Warn("failed to spill test result body to temporary file; moving rows back to memory and closing spill file", zap.Error(err))
		}
		b.rollbackSpillToMemory(logger)
		return false
	}

	flushPending := func() error {
		if len(pending) == 0 {
			return nil
		}
		if err := bw.Flush(); err != nil {
			return err
		}
		b.spillBytes = nextOff
		for _, p := range pending {
			if p.memIdx >= 0 {
				clearRowBodies(&b.mem[p.memIdx])
				b.refs[p.memIdx] = p.ref
			} else {
				entry := b.staged[p.stagedID]
				clearRowBodies(&entry.row)
				entry.ref = p.ref
				b.staged[p.stagedID] = entry
			}
			offloaded += p.bodyBytes
			b.memBodyBytes -= p.bodyBytes
			if b.memBodyBytes < 0 {
				b.memBodyBytes = 0
			}
		}
		pending = pending[:0]
		return nil
	}

	queueRow := func(memIdx int, stagedID string, row *models.TestResult, sz int64) error {
		raw, ok := encodeBodyRecord(b.recBuf, row)
		b.recBuf = raw
		if !ok {
			return nil
		}
		if len(raw) > math.MaxInt32 {
			return fmt.Errorf("spilled body record exceeds max size: %d bytes", len(raw))
		}
		if len(pending) > 0 && bw.Buffered()+len(raw) > spillWriteBufSize {
			if err := flushPending(); err != nil {
				return err
			}
		}
		startOff := nextOff
		if _, err := bw.Write(raw); err != nil {
			return err
		}
		nextOff += int64(len(raw))
		pending = append(pending, pendingSpill{
			memIdx:    memIdx,
			stagedID:  stagedID,
			ref:       bodyRef{off: startOff, size: int32(len(raw)), hasBodies: true},
			bodyBytes: sz,
		})
		if bw.Buffered() >= spillWriteBufSize || len(raw) > spillWriteBufSize {
			return flushPending()
		}
		return nil
	}

	for i := range b.mem {
		if b.refs[i].hasBodies || !hasAnyBody(&b.mem[i]) {
			continue
		}
		sz := estimateResultBodyBytes(&b.mem[i])
		if err := queueRow(i, "", &b.mem[i], sz); err != nil {
			return failAndRollback(err)
		}
	}
	for _, id := range b.stagedOrder {
		entry, ok := b.staged[id]
		if !ok || entry.ref.hasBodies || !hasAnyBody(&entry.row) {
			continue
		}
		if err := queueRow(-1, id, &entry.row, entry.bodyBytes); err != nil {
			return failAndRollback(err)
		}
	}
	if err := flushPending(); err != nil {
		return failAndRollback(err)
	}
	return offloaded >= initialSpillFreeOSMinBytes
}

// append records a finalized row directly in b.mem. It offloads onto an
// already-open spill file if one exists, and initiates a new spill past
// threshold only when allowStartSpill is true (opted in by a caller that can
// stream spilled results back without materializing the full slice).
func (b *resultBucket) append(r *models.TestResult, threshold int64, allowStartSpill bool, reportDir string, opts spillWriteOpts, logger *zap.Logger) bool {
	row := *r
	sz := estimateResultBodyBytes(&row)

	var ref bodyRef
	if b.handle != nil && !b.spillDisabled {
		if offRef, ok := b.tryOffloadRow(&row, opts, logger); ok {
			ref = offRef
		} else {
			b.memBodyBytes += sz
		}
	} else {
		b.memBodyBytes += sz
	}

	b.mem = append(b.mem, row)
	b.refs = append(b.refs, ref)
	if b.verdictsSynced {
		b.verdicts = append(b.verdicts, verdictEntry{
			testCaseID:    row.TestCaseID,
			status:        row.Status,
			unsent:        isUnsentTestResult(&row),
			callUnmatched: isCallUnmatchedFailure(&row),
		})
	}

	if allowStartSpill && b.handle == nil && threshold >= 0 && !b.spillDisabled && b.memBodyBytes > threshold {
		return b.spillAllInMemory(reportDir, opts, logger)
	}
	return false
}

func (b *resultBucket) stage(r *models.TestResult, threshold int64, reportDir string, opts spillWriteOpts, logger *zap.Logger) bool {
	row := *r
	id := row.TestCaseID
	sz := estimateResultBodyBytes(&row)

	if b.staged == nil {
		b.staged = make(map[string]stagedEntry)
	}
	if prev, exists := b.staged[id]; exists {
		if !prev.ref.hasBodies {
			b.memBodyBytes -= prev.bodyBytes
			if b.memBodyBytes < 0 {
				b.memBodyBytes = 0
			}
		}
	} else {
		b.stagedOrder = append(b.stagedOrder, id)
	}

	var ref bodyRef
	if b.handle != nil && !b.spillDisabled {
		if offRef, ok := b.tryOffloadRow(&row, opts, logger); ok {
			ref = offRef
		} else {
			b.memBodyBytes += sz
		}
	} else {
		b.memBodyBytes += sz
	}

	b.staged[id] = stagedEntry{
		row:       row,
		ref:       ref,
		bodyBytes: sz,
	}

	if b.handle == nil && threshold >= 0 && !b.spillDisabled && b.memBodyBytes > threshold {
		return b.spillAllInMemory(reportDir, opts, logger)
	}
	return false
}

func (b *resultBucket) takeStaged(testCaseID string) {
	if len(b.staged) == 0 {
		return
	}
	entry, ok := b.staged[testCaseID]
	if !ok {
		return
	}
	delete(b.staged, testCaseID)
	b.stagedOrder = slices.DeleteFunc(b.stagedOrder, func(id string) bool { return id == testCaseID })
	b.mem = append(b.mem, entry.row)
	b.refs = append(b.refs, entry.ref)
	if b.verdictsSynced {
		b.verdicts = append(b.verdicts, verdictEntry{
			testCaseID:    entry.row.TestCaseID,
			status:        entry.row.Status,
			unsent:        isUnsentTestResult(&entry.row),
			callUnmatched: isCallUnmatchedFailure(&entry.row),
		})
	}
}

func (b *resultBucket) flushStaged() {
	if len(b.stagedOrder) == 0 {
		b.staged = nil
		return
	}
	b.mem = slices.Grow(b.mem, len(b.stagedOrder))
	b.refs = slices.Grow(b.refs, len(b.stagedOrder))
	if b.verdictsSynced {
		b.verdicts = slices.Grow(b.verdicts, len(b.stagedOrder))
	}
	for _, id := range b.stagedOrder {
		entry, ok := b.staged[id]
		if !ok {
			continue
		}
		b.mem = append(b.mem, entry.row)
		b.refs = append(b.refs, entry.ref)
		if b.verdictsSynced {
			b.verdicts = append(b.verdicts, verdictEntry{
				testCaseID:    entry.row.TestCaseID,
				status:        entry.row.Status,
				unsent:        isUnsentTestResult(&entry.row),
				callUnmatched: isCallUnmatchedFailure(&entry.row),
			})
		}
	}
	b.staged = nil
	b.stagedOrder = nil
}

func (b *resultBucket) flushStagedInOrder(rank map[string]int) {
	if len(b.stagedOrder) > 1 && len(rank) > 0 {
		fallback := len(rank)
		at := func(id string) int {
			if p, ok := rank[id]; ok {
				return p
			}
			return fallback
		}
		slices.SortStableFunc(b.stagedOrder, func(a, c string) int {
			return at(a) - at(c)
		})
	}
	b.flushStaged()
}

type verdictRowSync struct {
	testCaseID           string
	status               models.TestStatus
	failureInfo          models.FailureInfo
	depsChecked          bool
	depsConsumed         int
	depResult            []models.DepResult
	templateFailures     []models.TemplateFailure
	uncertainAnswers     []models.UncertainAnswerNotice
	uncertainAnswerCount int
}

func captureVerdictRowSync(r *models.TestResult) verdictRowSync {
	return verdictRowSync{
		testCaseID:           r.TestCaseID,
		status:               r.Status,
		failureInfo:          r.FailureInfo,
		depsChecked:          r.Result.DepsChecked,
		depsConsumed:         r.Result.DepsConsumed,
		depResult:            r.Result.DepResult,
		templateFailures:     r.TemplateFailures,
		uncertainAnswers:     r.UncertainAnswers,
		uncertainAnswerCount: r.UncertainAnswerCount,
	}
}

func applyVerdictRowSync(dst *models.TestResult, src verdictRowSync) {
	dst.Status = src.status
	dst.FailureInfo = src.failureInfo
	dst.Result.DepsChecked = src.depsChecked
	dst.Result.DepsConsumed = src.depsConsumed
	dst.Result.DepResult = src.depResult
	dst.TemplateFailures = src.templateFailures
	dst.UncertainAnswers = src.uncertainAnswers
	dst.UncertainAnswerCount = src.uncertainAnswerCount
}

type verdictReconciler struct {
	rows []verdictRowSync
	idx  int
	byID map[string][]verdictRowSync
}

func (vr *verdictReconciler) apply(row *models.TestResult) {
	if len(vr.rows) == 0 {
		return
	}
	if vr.byID == nil {
		if vr.idx < len(vr.rows) && vr.rows[vr.idx].testCaseID == row.TestCaseID {
			applyVerdictRowSync(row, vr.rows[vr.idx])
			vr.idx++
			return
		}
		vr.byID = make(map[string][]verdictRowSync, len(vr.rows)-vr.idx)
		for _, v := range vr.rows[vr.idx:] {
			vr.byID[v.testCaseID] = append(vr.byID[v.testCaseID], v)
		}
	}
	if q := vr.byID[row.TestCaseID]; len(q) > 0 {
		applyVerdictRowSync(row, q[0])
		vr.byID[row.TestCaseID] = q[1:]
	}
}

func applyVerdictsToRows(rows []models.TestResult, synced []verdictRowSync) {
	vr := verdictReconciler{rows: synced}
	for i := range rows {
		vr.apply(&rows[i])
	}
}

func (b *resultBucket) verdictIDs() (failedIDs, passedIDs []string) {
	failedIDs = make([]string, 0)
	passedIDs = make([]string, 0)
	if !b.verdictsSynced {
		for i := range b.mem {
			switch b.mem[i].Status {
			case models.TestStatusFailed:
				failedIDs = append(failedIDs, b.mem[i].TestCaseID)
			case models.TestStatusPassed:
				passedIDs = append(passedIDs, b.mem[i].TestCaseID)
			}
		}
		return failedIDs, passedIDs
	}
	for _, v := range b.verdicts {
		switch v.status {
		case models.TestStatusFailed:
			failedIDs = append(failedIDs, v.testCaseID)
		case models.TestStatusPassed:
			passedIDs = append(passedIDs, v.testCaseID)
		}
	}
	return failedIDs, passedIDs
}

func (b *resultBucket) mustPassVerdicts() (failedIDs, passedIDs, deletableIDs, unsentIDs []string) {
	failedIDs = make([]string, 0)
	passedIDs = make([]string, 0)
	deletableIDs = make([]string, 0)
	unsentIDs = make([]string, 0)
	if !b.verdictsSynced {
		for i := range b.mem {
			switch b.mem[i].Status {
			case models.TestStatusFailed:
				failedIDs = append(failedIDs, b.mem[i].TestCaseID)
				if isUnsentTestResult(&b.mem[i]) {
					unsentIDs = append(unsentIDs, b.mem[i].TestCaseID)
				} else {
					deletableIDs = append(deletableIDs, b.mem[i].TestCaseID)
				}
			case models.TestStatusPassed:
				passedIDs = append(passedIDs, b.mem[i].TestCaseID)
			}
		}
		return failedIDs, passedIDs, deletableIDs, unsentIDs
	}
	for _, v := range b.verdicts {
		switch v.status {
		case models.TestStatusFailed:
			failedIDs = append(failedIDs, v.testCaseID)
			if v.unsent {
				unsentIDs = append(unsentIDs, v.testCaseID)
			} else {
				deletableIDs = append(deletableIDs, v.testCaseID)
			}
		case models.TestStatusPassed:
			passedIDs = append(passedIDs, v.testCaseID)
		}
	}
	return failedIDs, passedIDs, deletableIDs, unsentIDs
}

func (b *resultBucket) hasCallUnmatchedFailure() bool {
	if !b.verdictsSynced {
		for i := range b.mem {
			if isCallUnmatchedFailure(&b.mem[i]) {
				return true
			}
		}
		return false
	}
	for _, v := range b.verdicts {
		if v.callUnmatched {
			return true
		}
	}
	return false
}

func (b *resultBucket) updateVerdictsFromResults(results []models.TestResult) {
	verdicts := make([]verdictEntry, len(results))
	synced := make([]verdictRowSync, len(results))
	for i := range results {
		verdicts[i] = verdictEntry{
			testCaseID:    results[i].TestCaseID,
			status:        results[i].Status,
			unsent:        isUnsentTestResult(&results[i]),
			callUnmatched: isCallUnmatchedFailure(&results[i]),
		}
		synced[i] = captureVerdictRowSync(&results[i])
	}
	b.verdicts = verdicts
	b.verdictsSynced = true
	applyVerdictsToRows(b.mem, synced)
}

func (b *resultBucket) close(logger *zap.Logger) error {
	var err error
	if b.handle != nil {
		err = b.handle.release(logger)
		b.handle = nil
	}
	b.bw = nil
	b.bwTarget = nil
	b.recBuf = nil
	b.mem = nil
	b.refs = nil
	b.staged = nil
	b.stagedOrder = nil
	b.verdicts = nil
	b.verdictsSynced = false
	b.spillBytes = 0
	b.freeSpaceCheckedOff = 0
	b.pageEvictedOff = 0
	b.memBodyBytes = 0
	return err
}

// bucketSnapshot is a lock-free view of a resultBucket's committed rows at a
// point in time. Callers must call release() when finished.
type bucketSnapshot struct {
	handle    *spillHandle
	logger    *zap.Logger
	mem       []models.TestResult
	refs      []bodyRef
	spillSize int64
}

func (b *resultBucket) snapshot(logger *zap.Logger) *bucketSnapshot {
	snap := &bucketSnapshot{
		handle:    b.handle,
		logger:    logger,
		spillSize: b.spillBytes,
	}
	if b.handle != nil {
		b.handle.retain()
	}
	if len(b.mem) > 0 {
		snap.mem = make([]models.TestResult, len(b.mem))
		copy(snap.mem, b.mem)
		snap.refs = make([]bodyRef, len(b.refs))
		copy(snap.refs, b.refs)
	}
	return snap
}

func (s *bucketSnapshot) release() {
	if s == nil {
		return
	}
	if s.handle != nil {
		_ = s.handle.release(s.logger)
		s.handle = nil
	}
	s.mem = nil
	s.refs = nil
}

func (s *bucketSnapshot) rangeRows(ctx context.Context, transient bool, fn func(*models.TestResult) error) error {
	if s == nil {
		return nil
	}
	var scratch []byte
	var bodyResScratch []models.BodyResult
	var f *os.File
	var sr *spillSeqReader
	if s.handle != nil {
		f = s.handle.f
		sr = newSpillSeqReader(f, s.spillSize)
	}
	var readEvictedOff, maxReadEnd int64
	defer func() {
		if f != nil && maxReadEnd > readEvictedOff {
			evictSpillReadPages(f, maxReadEnd, &readEvictedOff, true)
		}
	}()
	for i := range s.mem {
		if err := ctx.Err(); err != nil {
			return err
		}
		row := s.mem[i]
		if i < len(s.refs) && s.refs[i].hasBodies {
			ref := s.refs[i]
			if err := hydrateRowBodiesReader(sr, ref, &row, &scratch, transient, &bodyResScratch); err != nil {
				return err
			}
			if end := ref.off + int64(ref.size); end > maxReadEnd {
				maxReadEnd = end
				evictSpillReadPages(f, maxReadEnd, &readEvictedOff, false)
			}
		}
		if err := fn(&row); err != nil {
			if errors.Is(err, ErrStopIteration) {
				return nil
			}
			return err
		}
	}
	return nil
}

// spillLease carries a retained spillHandle and parallel TestCaseID/bodyRef
// slices across context.Context from GetTestCaseResultsShallow to InsertReport
// so InsertReport can hydrate and marshal each row's bodies one at a time.
type spillLeaseKey struct{}

type spillLease struct {
	handle    *spillHandle
	ids       []string
	refs      []bodyRef
	spillSize int64
}

func withSpillLease(ctx context.Context, lease *spillLease) context.Context {
	if lease == nil {
		return ctx
	}
	return context.WithValue(ctx, spillLeaseKey{}, lease)
}

func spillLeaseFromContext(ctx context.Context) *spillLease {
	if ctx == nil {
		return nil
	}
	lease, _ := ctx.Value(spillLeaseKey{}).(*spillLease)
	return lease
}

func (fe *TestReport) ensureBucketLocked(testRunID, testSetID string) *resultBucket {
	if fe.tests == nil {
		fe.tests = make(map[string]map[string]*resultBucket)
	}
	testSet := fe.tests[testRunID]
	if testSet == nil {
		testSet = make(map[string]*resultBucket)
		fe.tests[testRunID] = testSet
	}
	bucket := testSet[testSetID]
	if bucket == nil {
		bucket = &resultBucket{}
		testSet[testSetID] = bucket
	}
	return bucket
}

// EnableResultSpill opts (testRunID, testSetID) into starting a spill file
// directly from InsertTestCaseResult once unique body bytes exceed the spill
// threshold. Only callers that stream reports back without calling
// GetTestCaseResults opt in; wrappers that expose only the ReportDB interface
// never opt in and keep rows resident with their original shared strings.
// Stored outside fe.tests so opting in never creates an empty bucket.
func (fe *TestReport) EnableResultSpill(testRunID, testSetID string) {
	fe.m.Lock()
	defer fe.m.Unlock()
	if fe.spillEnabled == nil {
		fe.spillEnabled = make(map[string]map[string]bool)
	}
	sets := fe.spillEnabled[testRunID]
	if sets == nil {
		sets = make(map[string]bool)
		fe.spillEnabled[testRunID] = sets
	}
	sets[testSetID] = true
}

func (fe *TestReport) isResultSpillEnabledLocked(testRunID, testSetID string) bool {
	if fe.spillEnabled == nil {
		return false
	}
	return fe.spillEnabled[testRunID][testSetID]
}

// StageJudgedTestCaseResult stores a judged TestResult in the bucket's staged
// area (sharing the bucket's spill threshold and spill file so heavy bodies
// offload immediately during replay), replacing any prior staged row for the
// same TestCaseID while preserving first-seen order.
func (fe *TestReport) StageJudgedTestCaseResult(_ context.Context, testRunID string, testSetID string, result *models.TestResult) error {
	if result == nil {
		return nil
	}
	fe.m.Lock()
	bucket := fe.ensureBucketLocked(testRunID, testSetID)
	freedLargeSpill := bucket.stage(result, fe.effectiveSpillThresholdBytes(), fe.Path, fe.spillWriteOptions(), fe.Logger)
	fe.m.Unlock()
	if freedLargeSpill {
		debug.FreeOSMemory()
	}
	return nil
}

// TakeStagedTestCaseResult removes testCaseID from the bucket's staged area
// (if present) and commits it into the bucket's committed rows in-place
// without re-hydrating spilled bodies.
func (fe *TestReport) TakeStagedTestCaseResult(_ context.Context, testRunID string, testSetID string, testCaseID string) error {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return nil
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		return nil
	}
	bucket.takeStaged(testCaseID)
	return nil
}

// FlushStagedTestCaseResults commits all remaining staged rows for
// (testRunID, testSetID) in first-seen order without copying or re-hydrating
// their spilled bodies.
func (fe *TestReport) FlushStagedTestCaseResults(_ context.Context, testRunID string, testSetID string) error {
	return fe.FlushStagedTestCaseResultsInOrder(context.Background(), testRunID, testSetID, nil)
}

// FlushStagedTestCaseResultsInOrder commits all remaining staged rows for
// (testRunID, testSetID) stably ordered by rank (or first-seen order when rank
// is empty) without copying or re-hydrating their spilled bodies.
func (fe *TestReport) FlushStagedTestCaseResultsInOrder(_ context.Context, testRunID string, testSetID string, rank map[string]int) error {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return nil
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		return nil
	}
	bucket.flushStagedInOrder(rank)
	return nil
}

// GetTestCaseResultsShallow returns a shallow copy of the stored TestResult
// metadata rows (with spilled bodies left empty) together with a context
// attacher and release function for a spill lease that allows InsertReport to
// stream each row's bodies from disk one row at a time. Context cancellation
// is ignored so aborted or mid-set halted runs always read back every row.
func (fe *TestReport) GetTestCaseResultsShallow(_ context.Context, testRunID string, testSetID string) (rows []models.TestResult, attach func(context.Context) context.Context, release func(), err error) {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return []models.TestResult{}, nil, nil, fmt.Errorf("%s found no test results for test report with id: %s", utils.Emoji, testRunID)
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		return []models.TestResult{}, nil, nil, fmt.Errorf("%s found no test results for test set with id: %s", utils.Emoji, testSetID)
	}

	rows = make([]models.TestResult, len(bucket.mem))
	copy(rows, bucket.mem)

	if !bucket.spilled() {
		noopAttach := func(c context.Context) context.Context { return c }
		noopRelease := func() {}
		return rows, noopAttach, noopRelease, nil
	}

	bucket.handle.retain()
	ids := make([]string, len(bucket.mem))
	for i := range bucket.mem {
		ids[i] = bucket.mem[i].TestCaseID
	}
	refs := make([]bodyRef, len(bucket.refs))
	copy(refs, bucket.refs)
	lease := &spillLease{
		handle:    bucket.handle,
		ids:       ids,
		refs:      refs,
		spillSize: bucket.spillBytes,
	}
	var released atomic.Bool
	logger := fe.Logger
	release = func() {
		if released.CompareAndSwap(false, true) {
			_ = lease.handle.release(logger)
		}
	}
	attach = func(c context.Context) context.Context {
		return withSpillLease(c, lease)
	}
	return rows, attach, release, nil
}

// RangeTestCaseResults streams every stored TestResult for (testRunID,
// testSetID) one row at a time without materializing all hydrated bodies in
// memory at once. Returning ErrStopIteration stops iteration cleanly.
func (fe *TestReport) RangeTestCaseResults(ctx context.Context, testRunID string, testSetID string, fn func(*models.TestResult) error) error {
	if fn == nil {
		return nil
	}
	fe.m.Lock()
	testRun, ok := fe.tests[testRunID]
	if !ok {
		fe.m.Unlock()
		return fmt.Errorf("%s found no test results for test report with id: %s", utils.Emoji, testRunID)
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		fe.m.Unlock()
		return fmt.Errorf("%s found no test results for test set with id: %s", utils.Emoji, testSetID)
	}
	snap := bucket.snapshot(fe.Logger)
	fe.m.Unlock()
	defer snap.release()

	return snap.rangeRows(ctx, false, fn)
}

// GetTestCaseVerdictIDs returns the failed and passed test case IDs for
// (testRunID, testSetID) without reading spilled bodies or materializing full
// TestResult rows.
func (fe *TestReport) GetTestCaseVerdictIDs(_ context.Context, testRunID string, testSetID string) (failedIDs []string, passedIDs []string, err error) {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return nil, nil, fmt.Errorf("%s found no test results for test report with id: %s", utils.Emoji, testRunID)
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		return nil, nil, fmt.Errorf("%s found no test results for test set with id: %s", utils.Emoji, testSetID)
	}
	failedIDs, passedIDs = bucket.verdictIDs()
	return failedIDs, passedIDs, nil
}

// GetTestCaseMustPassVerdicts returns the post-hook failed, passed, deletable,
// and unsent test case IDs for (testRunID, testSetID) without reading spilled
// payloads or materializing full TestResult rows.
func (fe *TestReport) GetTestCaseMustPassVerdicts(_ context.Context, testRunID string, testSetID string) (failedIDs []string, passedIDs []string, deletableIDs []string, unsentIDs []string, err error) {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return nil, nil, nil, nil, fmt.Errorf("%s found no test results for test report with id: %s", utils.Emoji, testRunID)
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		return nil, nil, nil, nil, fmt.Errorf("%s found no test results for test set with id: %s", utils.Emoji, testSetID)
	}
	failedIDs, passedIDs, deletableIDs, unsentIDs = bucket.mustPassVerdicts()
	return failedIDs, passedIDs, deletableIDs, unsentIDs, nil
}

// IsTestSetSpilled reports whether (testRunID, testSetID)'s stored results
// have offloaded bodies to a temporary spill file.
func (fe *TestReport) IsTestSetSpilled(testRunID string, testSetID string) bool {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return false
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		return false
	}
	return bucket.spilled()
}

// Close closes and removes any open temporary spill files held by TestReport.
func (fe *TestReport) Close() error {
	fe.m.Lock()
	defer fe.m.Unlock()

	var firstErr error
	for runID, sets := range fe.tests {
		for setID, bucket := range sets {
			if err := bucket.close(fe.Logger); err != nil && firstErr == nil {
				firstErr = err
			}
			delete(sets, setID)
		}
		delete(fe.tests, runID)
	}
	clear(fe.spillEnabled)
	return firstErr
}

func (fe *TestReport) snapshotNonEmptyBucket(testRunID, testSetID string) (*bucketSnapshot, bool) {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return nil, false
	}
	bucket, ok := testRun[testSetID]
	if !ok || len(bucket.mem) == 0 {
		return nil, false
	}
	return bucket.snapshot(fe.Logger), true
}

// HasCallUnmatchedFailure reports whether any failed test case in
// (testRunID, testSetID) carries models.CallUnmatched without hydrating
// spilled payloads.
func (fe *TestReport) HasCallUnmatchedFailure(_ context.Context, testRunID, testSetID string) (bool, error) {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return false, fmt.Errorf("%s found no test results for test report with id: %s", utils.Emoji, testRunID)
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		return false, fmt.Errorf("%s found no test results for test set with id: %s", utils.Emoji, testSetID)
	}
	return bucket.hasCallUnmatchedFailure(), nil
}

// SyncTestCaseVerdicts updates the bucket's in-memory verdicts from shallow or
// post-reconciliation TestResult rows without clearing spilled payloads.
func (fe *TestReport) SyncTestCaseVerdicts(testRunID, testSetID string, results []models.TestResult) {
	fe.syncBucketVerdicts(testRunID, testSetID, results)
}

func (fe *TestReport) syncBucketVerdicts(testRunID, testSetID string, results []models.TestResult) {
	fe.m.Lock()
	defer fe.m.Unlock()

	testRun, ok := fe.tests[testRunID]
	if !ok {
		return
	}
	bucket, ok := testRun[testSetID]
	if !ok {
		return
	}
	bucket.updateVerdictsFromResults(results)
}

func writeReportStreamFromBucket(ctx context.Context, w io.Writer, format yaml.Format, testReport *models.TestReport, snap *bucketSnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	head := *testReport
	head.Tests = nil
	sanitizeHeadForYAML(&head)

	rangeFn := func(cb func(*models.TestResult) error) error {
		return snap.rangeRows(ctx, true, cb)
	}
	if format == yaml.FormatJSON {
		return writeReportStreamJSONIter(w, &head, len(snap.mem), false, rangeFn)
	}
	return writeReportStreamYAMLIter(w, format == yaml.FormatYAML, &head, len(snap.mem), rangeFn)
}

func writeReportStreamWithLease(ctx context.Context, w io.Writer, format yaml.Format, testReport *models.TestReport, lease *spillLease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	head := *testReport
	head.Tests = nil
	sanitizeHeadForYAML(&head)

	tests := testReport.Tests
	rangeFn := func(cb func(*models.TestResult) error) error {
		var refsByID map[string][]bodyRef
		var cursor map[string]int
		var scratch []byte
		var bodyResScratch []models.BodyResult
		var f *os.File
		var sr *spillSeqReader
		if lease.handle != nil {
			f = lease.handle.f
			sr = newSpillSeqReader(f, lease.spillSize)
		}
		var readEvictedOff, maxReadEnd int64
		defer func() {
			if f != nil && maxReadEnd > readEvictedOff {
				evictSpillReadPages(f, maxReadEnd, &readEvictedOff, true)
			}
		}()
		for i := range tests {
			if err := ctx.Err(); err != nil {
				return err
			}
			row := tests[i]
			var ref bodyRef
			var hasRef bool
			if refsByID == nil {
				if i < len(lease.ids) && lease.ids[i] == row.TestCaseID {
					ref = lease.refs[i]
					hasRef = true
				} else {
					rem := len(lease.ids) - i
					if rem < 0 {
						rem = 0
					}
					refsByID = make(map[string][]bodyRef, rem)
					cursor = make(map[string]int, rem)
					for k := i; k < len(lease.ids); k++ {
						id := lease.ids[k]
						refsByID[id] = append(refsByID[id], lease.refs[k])
					}
				}
			}
			if refsByID != nil {
				if refs := refsByID[row.TestCaseID]; len(refs) > 0 {
					idx := cursor[row.TestCaseID]
					if idx < len(refs) {
						ref = refs[idx]
						cursor[row.TestCaseID] = idx + 1
						hasRef = true
					}
				}
			}
			if hasRef && ref.hasBodies && !hasAnyBody(&row) {
				if err := hydrateRowBodiesReader(sr, ref, &row, &scratch, true, &bodyResScratch); err != nil {
					return err
				}
				if end := ref.off + int64(ref.size); end > maxReadEnd {
					maxReadEnd = end
					evictSpillReadPages(f, maxReadEnd, &readEvictedOff, false)
				}
			}
			if err := cb(&row); err != nil {
				return err
			}
		}
		return nil
	}

	if format == yaml.FormatJSON {
		return writeReportStreamJSONIter(w, &head, len(tests), tests == nil, rangeFn)
	}
	return writeReportStreamYAMLIter(w, format == yaml.FormatYAML, &head, len(tests), rangeFn)
}

func writeReportStreamYAMLIter(w io.Writer, withVersionComment bool, head *models.TestReport, total int, rangeFn func(func(*models.TestResult) error) error) error {
	headBytes, err := yamlLib.Marshal(head)
	if err != nil {
		return fmt.Errorf("%s failed to marshal report document. error: %s", utils.Emoji, err.Error())
	}
	before, after := splitReportYAMLAtTestSet(headBytes)

	if withVersionComment {
		if _, err := io.WriteString(w, utils.GetVersionAsComment()); err != nil {
			return err
		}
	}
	if len(before) > 0 {
		if _, err := w.Write(before); err != nil {
			return err
		}
	}
	if total > 0 {
		if _, err := io.WriteString(w, "tests:\n"); err != nil {
			return err
		}
		var itemWrap singleTestYAML
		const testsPrefix = "tests:\n"
		if err := rangeFn(func(tc *models.TestResult) error {
			itemWrap.Tests[0] = sanitizeTestForYAML(*tc)
			one, merr := yamlLib.Marshal(&itemWrap)
			if merr != nil {
				return fmt.Errorf("%s failed to marshal report document. error: %s", utils.Emoji, merr.Error())
			}
			if !bytes.HasPrefix(one, []byte(testsPrefix)) {
				return fmt.Errorf("%s failed to marshal report test item: unexpected YAML header", utils.Emoji)
			}
			_, werr := w.Write(one[len(testsPrefix):])
			return werr
		}); err != nil {
			return err
		}
	}
	if len(after) > 0 {
		if _, err := w.Write(after); err != nil {
			return err
		}
	}
	return nil
}

func writeReportStreamJSONIter(w io.Writer, head *models.TestReport, total int, isNil bool, rangeFn func(func(*models.TestResult) error) error) error {
	headBytes, err := json.MarshalIndent(head, "", "  ")
	if err != nil {
		return fmt.Errorf("%s failed to marshal report document. error: %s", utils.Emoji, err.Error())
	}
	const testsNullMarker = "\n  \"tests\": null,\n"
	idx := bytes.Index(headBytes, []byte(testsNullMarker))
	if idx < 0 {
		return fmt.Errorf("%s failed to locate tests field in marshaled JSON report head", utils.Emoji)
	}
	if isNil {
		_, err = w.Write(headBytes)
		return err
	}
	before := headBytes[:idx+1]
	after := headBytes[idx+len(testsNullMarker):]
	if total == 0 {
		if _, err := w.Write(before); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "  \"tests\": [],\n"); err != nil {
			return err
		}
		_, err = w.Write(after)
		return err
	}
	if _, err := w.Write(before); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "  \"tests\": [\n"); err != nil {
		return err
	}
	var compactBuf bytes.Buffer
	enc := json.NewEncoder(&compactBuf)
	var outBuf []byte
	const maxRetainedJSONBuf = 1 << 20
	seen := 0
	if err := rangeFn(func(tc *models.TestResult) error {
		item := sanitizeTestForYAML(*tc)
		compactBuf.Reset()
		if merr := enc.Encode(&item); merr != nil {
			return fmt.Errorf("%s failed to marshal report document. error: %s", utils.Emoji, merr.Error())
		}
		raw := compactBuf.Bytes()
		if len(raw) > 0 && raw[len(raw)-1] == '\n' {
			raw = raw[:len(raw)-1]
		}
		outBuf = appendIndentedJSON(outBuf[:0], raw, "    ", "  ")
		seen++
		if seen < total {
			outBuf = append(outBuf, ',', '\n')
		} else {
			outBuf = append(outBuf, '\n')
		}
		if _, werr := w.Write(outBuf); werr != nil {
			return werr
		}
		if compactBuf.Cap() > maxRetainedJSONBuf {
			compactBuf = bytes.Buffer{}
			enc = json.NewEncoder(&compactBuf)
		}
		if cap(outBuf) > maxRetainedJSONBuf {
			outBuf = nil
		}
		return nil
	}); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "  ],\n"); err != nil {
		return err
	}
	_, err = w.Write(after)
	return err
}

// appendIndentedJSON formats compact JSON src with prefix and indent, producing
// byte-identical output to encoding/json.Indent while scanning string literals
// in bulk via bytes.IndexByte instead of byte-by-byte.
func appendIndentedJSON(dst, src []byte, prefix, indent string) []byte {
	dst = append(dst, prefix...)
	depth := 0
	n := len(src)
	i := 0
	appendNewline := func() {
		dst = append(dst, '\n')
		dst = append(dst, prefix...)
		for d := 0; d < depth; d++ {
			dst = append(dst, indent...)
		}
	}
	for i < n {
		c := src[i]
		switch c {
		case '"':
			start := i
			i++
			for i < n {
				q := bytes.IndexByte(src[i:], '"')
				if q < 0 {
					i = n
					break
				}
				end := i + q
				// Count immediately preceding backslashes to see if quote is escaped.
				bs := 0
				for k := end - 1; k >= start+1 && src[k] == '\\'; k-- {
					bs++
				}
				i = end + 1
				if bs%2 == 0 {
					break
				}
			}
			dst = append(dst, src[start:i]...)
		case ' ', '\t', '\r', '\n':
			i++
		case '{', '[':
			dst = append(dst, c)
			i++
			// Match encoding/json.Indent: empty {} or [] stays on one line.
			j := i
			for j < n && (src[j] == ' ' || src[j] == '\t' || src[j] == '\r' || src[j] == '\n') {
				j++
			}
			if j < n && ((c == '{' && src[j] == '}') || (c == '[' && src[j] == ']')) {
				dst = append(dst, src[j])
				i = j + 1
			} else {
				depth++
				appendNewline()
			}
		case '}', ']':
			if depth > 0 {
				depth--
			}
			appendNewline()
			dst = append(dst, c)
			i++
		case ',':
			dst = append(dst, ',')
			appendNewline()
			i++
		case ':':
			dst = append(dst, ':', ' ')
			i++
		default:
			start := i
			i++
			for i < n {
				b := src[i]
				if b == ',' || b == '}' || b == ']' || b == ':' || b == '"' || b == '{' || b == '[' || b == ' ' || b == '\t' || b == '\r' || b == '\n' {
					break
				}
				i++
			}
			dst = append(dst, src[start:i]...)
		}
	}
	return dst
}
