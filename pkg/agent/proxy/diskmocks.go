package proxy

import (
	"bytes"
	"cmp"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// DiskMocks keeps per-test mocks encoded, the first residentBudgetBytes of
// them in memory and the rest on the agent's local disk, and decodes only the
// mocks a given test needs (its request-time window) on demand, so resident
// RAM is O(config/startup + the budget + one window) instead of the whole
// delivered pool decoded.
type DiskMocks struct {
	mu             sync.Mutex
	f              *os.File
	path           string
	offset         int64
	entries        []diskEntry          // by place, then offset, after Finalize (sortRecorded)
	byName         map[string]diskEntry // name -> entry, by value so it survives sorting entries
	unnamedEntries []diskEntry          // entries added with m.Name == "" (non-compact mode only)
	finalize       bool
	logger         *zap.Logger
	closed         bool

	// carry indexes the carry-over entries (models.IsCarryOver at Add: a
	// RegisterCarryOver kind's, a StagingRelease need's), sorted by request
	// time when Finalize sorts entries, so the lookahead load reads only
	// them. Empty while nothing is registered.
	carry []diskEntry

	// staged indexes the entries a models.StagingWithStartup need declares
	// (models.IsStagedAtStaging at Add), sorted by request time when
	// Finalize sorts entries, so the set's staging call reads only them
	// beside the startup band (LoadStaged). Empty while no kind declares
	// one.
	staged []diskEntry

	// placed indexes the entries placed at their answer (models.IsAnswerPlaced
	// at Add), sorted by place with entries, so a mapping-mode test's load
	// reads only them beside the mocks its mapping names
	// (LoadAnswerPlaced). Empty while no kind registers one.
	placed []diskEntry

	// destinations is, for each recorded destination a mock on disk reached
	// (destinationKey) and, under the proven switch, each port one reached
	// (reachedPortKey), the entry of the first one recorded
	// (LoadDestinations). One entry per destination and port, resident.
	destinations map[string]diskEntry

	// http1Destinations is, for each recorded HTTP/1 destination a mock on
	// disk reached (http1DestinationKey), the entry of the first one recorded
	// (LoadHTTP1Destinations). Kept separate from destinations so
	// LoadDestinations stays unchanged while the ALPN decision knows every
	// HTTP/1-only host in the set across all test windows.
	http1Destinations map[string]diskEntry

	// statements is the statement catalog: for each statement a mock on disk
	// records (its kind and models.StatementKey), the entry of the first one
	// recorded (LoadStatements). One entry per statement, resident.
	statements map[string]diskEntry

	// onLoad, when set, is applied to every mock read from the store, as it
	// is decoded (readAt): what a test set's first cycle learned, put on the
	// recordings its retry cycles are served (SetOnLoad). nil until then.
	onLoad atomic.Pointer[func(*models.Mock)]
	// id names the store among the agent's, and loadGen how many times
	// its onLoad was set (SetOnLoad), in the keys of the recordings a
	// keeper keeps (SetRecordingKeeper): a key names one record as the
	// store reads it now.
	id      uint64
	loadGen atomic.Uint64
	// keeper keeps the recordings RangeRecordedBefore, RangeKeys, and
	// RangeKind decode (SetRecordingKeeper); nil: each is decoded at each read.
	keeper atomic.Pointer[RecordingKeeper]
	// recordedReads counts the records decoded through recordedAt
	// (RangeRecordedBefore, RangeKeys, RangeKind) and StreamRecorded.
	recordedReads atomic.Int64

	// byKey names, by kind and request key (models.RequestKeys), every mock
	// on disk under each key its parser declares, in the order Add took them
	// (LoadKeys).
	byKey map[string][]string

	// byKind names, by kind, every mock on disk, in the order Add took them
	// (RangeKind), each name once under the kind it was last added as
	// (kindOf); kept under the proven switch, and in either switch mode for
	// a kind placed at its answer (models.AnswerPlacedKind).
	byKind map[models.Kind][]string
	kindOf map[string]models.Kind

	// phase names the mocks on disk that are protocol-phase
	// (models.Mock.IsProtocolPhase at Add): few, so only those are listed
	// (RangeTimes); kept under the proven switch only. nil while none is.
	phase map[string]bool

	// clockOf is, of each mock on disk on a clock (models.Origin.Clock), its
	// clock's place in clocks (RangeTimes); a mock on none is not listed.
	// One record run stamps its mocks on one clock, so clocks holds few.
	// Kept under the proven switch only, nil while no mock is on a clock.
	clockOf map[string]uint16
	clocks  []string

	// budget is how many bytes of records the store keeps in memory
	// (residentBudgetBytes); the first records up to it stay there, in mem by
	// offset, and once one does not fit, it and every record after it go to
	// the file, at their offset less memEnd.
	budget                  int64
	mem                     map[int64][]byte
	memEnd                  int64
	fileBuf                 []byte // buffered disk writes flushed in chunks or before read-back
	fileBufOff              int64  // file offset corresponding to fileBuf[0]
	pendingSpills           []pendingSpill
	pendingStartOff         int64 // d.offset before the first un-flushed pendingSpill in fileBuf
	pageCacheContainerLimit int64 // optional Linux container memory limit (bytes); 0 disables writeback/eviction hints
	pageCacheCheckedOff     int64 // last file offset checked against container memory pressure (Linux)
	pageCacheSyncedOff      int64 // last file offset submitted to async writeback (Linux)
	pageCacheEvictedOff     int64 // last file offset evicted from page cache (Linux)
	freeSpaceCheckedOff     int64 // last file offset checked against free-space floor (Linux)

	// records decodes what the store reads, with decoders that live as long
	// as it does (gobRecords).
	records gobRecords

	// beforeCache holds decoded startup-band mocks for one (loadGen, cut,
	// entryCount) tuple so repeated strict-mode LoadBefore calls decode the
	// startup band once per test set (bounded by startupCacheBudget, cleared
	// on Add, SetOnLoad, and Close). Guarded by mu.
	startupCacheBudget int64
	beforeCache        beforeBandCache
	beforeDecodes      atomic.Int64
	loadBeforeCalls    atomic.Int64
	loadAllCalls       atomic.Int64
	diskLoads          atomic.Int64
	totalRecordBytes   atomic.Int64

	// kindCache holds sorted (name, diskEntry) lists per models.Kind for
	// RangeKind so repeated pairing/miss lookups on large stores do not
	// rescan and re-sort all entries on every call (bounded by
	// maxKindCacheBytes; cleared on Add, ShrinkCaches, and Close).
	kindCache      map[models.Kind][]kindCandidate
	kindCacheBytes int64
	kindCacheGen   uint64

	// compact, when non-nil (enabled by SetIndexBudget before Add), replaces
	// d.entries, d.byName, and the PROVEN auxiliary maps (byKind/kindOf/phase/
	// clockOf/byKey) with a pointer-free compact index + 1,024-bucket key index
	// that spills to unlinked temp files whenever RAM exceeds index budget (B/2).
	// Guarded by mu.
	compact            *compactDiskIndex
	sortByReqTime      bool
	windowKeyExtractor WindowKeyExtractor
	ingestAccs         map[models.Kind]integrations.WindowIngestAccumulator
	maxPreSetSortOrder int64
	bootEpochs         *bootEpochIndex
	bootEpochsShared   bool
	statedKinds        map[models.Kind]bool
	byKeyBytes         int64
	inPlaceSpilled     int
}

// IndexedMock pairs a decoded mock with its canonical 0-based globalIdx in a
// finalized DiskMocks store (used by Pass-2 unfiltered windowing to stamp
// deterministic {SortOrder: g+1, ID: g} keys without TreeDb.idIndex collisions).
type IndexedMock struct {
	GlobalIdx int
	Mock      *models.Mock
}

// OffHeapEntryMeta describes one finalized entry in DiskMocks for chunked
// off-heap walks (merged tree walk and recorded-before walk) without
// holding DiskMocks.mu across decode or visitor callbacks.
type OffHeapEntryMeta struct {
	GlobalIdx       int
	Name            string
	Kind            models.Kind
	ReqTsNano       int64
	PreSetSortOrder int64
	OrigLifetime    models.Lifetime
	de              diskEntry
}

// WindowKeyExtractor extracts optional multi-key window backstop keys, whether
// the mock must stay pinned resident, and up to 8 bits of protocol mini-flags
// for compactEntry at DiskMocks.Add time.
type WindowKeyExtractor func(m *models.Mock) (windowKeys []string, pinned bool, protoFlags uint8)

// spilledRespMeta holds the immutable pre-computed recorded response byte
// length and SHA-256 digest for a spilled response blob, attached directly to
// its diskEntry so readAt needs no secondary map or lock.
type spilledRespMeta struct {
	bytes  int64
	digest [32]byte
}

// defaultStartupBandCacheBytes caps the decoded startup-band cache kept by
// DiskMocks.LoadBefore (estimated as 2*recordLen + decodedOverhead per entry,
// matching recordedAt). A 3,581-mock startup band including a 14.69 MB request
// and 7.85 MB getMore fits under 128 MiB; entries past the cap decode on demand.
const defaultStartupBandCacheBytes int64 = 128 << 20

// maxKindCacheBytes caps the per-kind sorted entry metadata cached by
// RangeKind across all kinds in a DiskMocks store.
const maxKindCacheBytes int64 = 16 << 20

type kindCandidate struct {
	name string
	e    diskEntry
}

type beforeBandCache struct {
	valid      bool
	gen        uint64
	cut        int64
	entryCount int
	mocks      []*models.Mock
}

// diskEntry locates one stored mock: 48 B, held in entries and byName and in
// each index that lists the mock (carry, staged, placed, destinations,
// statements).
// For spilled HTTP/Mongo mocks the response is a separate blob at
// respOff/respLen; respOff -1 = inline.
type diskEntry struct {
	reqTsNano int64
	// resTsNano is the response time, for the in-flight load (LoadInFlight).
	resTsNano int64
	// placeTsNano is where the mock sits in the recording (models.PlaceOf):
	// its request time, or its answer's for a mock placed at its answer. The
	// window and start-up loads read it.
	placeTsNano int64
	off         int64
	length      int
	respOff     int64
	respLen     int
	// respMeta carries immutable (bytes, sha256) computed above d.mu.Lock for
	// spilled responses; nil for inline responses.
	respMeta *spilledRespMeta
	// messageDelivery records models.IsMessageDelivery(m) before a large HTTP
	// response is elided to disk, so readAt restores it via MarkMessageDelivery.
	messageDelivery bool
	// coldExcluded records whether m must never be offered by ColdCacheReadPool
	// (protocol-phase, undelivered, message delivery, or async recordings).
	coldExcluded bool
}

// responseSpillMinBytes: only answers at least this big are kept apart from
// their mock (an HTTP body, or the Mongo responses as encoded); smaller ones
// stay inline, decoded with the mock, as reading one apart on each serve costs
// more than it saves.
const responseSpillMinBytes = 8 * 1024

// spillWriteBufSize batches deferred in-place response spills into 1 MiB
// WriteAt calls while keeping pending mocks intact in RAM until the write
// succeeds (durable on ENOSPC).
const spillWriteBufSize = 1 << 20

// largeSpillStreamThreshold is the minimum estimated response payload size at
// which SpillResponseInPlace / SpillResponseDeferred streams directly to d.f
// instead of buffering through gobRecords.encBuf.
const largeSpillStreamThreshold = 4 << 20

// largeCopyChunkBytes bounds the scratch buffer used to stream large string
// bodies directly to d.f without allocating a full-body byte copy.
const largeCopyChunkBytes = 1 << 20

// residentBudgetBytes is how many bytes of encoded records a store keeps in
// memory before it writes the rest to its file.
const residentBudgetBytes = 64 << 20

// spilledResponse is the elided response payload, stored apart from the mock so
// the resident window holds only matchers. Exactly one field is populated.
type spilledResponse struct {
	HTTP  *models.HTTPResp
	Mongo []models.MongoResponse
}

type pendingSpill struct {
	mock        *models.Mock
	off         int64
	length      int
	respSize    int64
	isDelivery  bool
	isSplitHTTP bool
	split       splitHTTPBlob
}

type splitHTTPBlob struct {
	metaOff    int64
	metaLen    int
	bodyOff    int64
	bodyLen    int
	bodyRawOff int64
	bodyRawLen int
	binaryOff  int64
	binaryLen  int
	inMem      bool
}

type fileAtWriter struct {
	d       *DiskMocks
	fileOff int64
	written int64
}

func (w *fileAtWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := w.d.writeBytesAtFileLocked(p, w.fileOff+w.written)
	w.written += int64(n)
	if err != nil {
		return n, err
	}
	return n, nil
}

// NewDiskMocks creates the store over a fresh temp file, keeping up to
// residentBudgetBytes of records in memory; caller must Close it.
func NewDiskMocks(logger *zap.Logger) (*DiskMocks, error) {
	return newDiskMocks(logger, residentBudgetBytes)
}

// NewDiskMocksWithBudget creates a DiskMocks store keeping up to budget bytes
// of encoded records in memory and spilling the rest to its unlinked temp file.
func NewDiskMocksWithBudget(logger *zap.Logger, budget int64) (*DiskMocks, error) {
	return newDiskMocks(logger, budget)
}

var (
	// ErrDiskMocksTmpfsUnavailable reports that the temp directory is on tmpfs
	// (memory-backed) and no real-disk fallback directory is available.
	ErrDiskMocksTmpfsUnavailable = errors.New("disk mocks: temp directory is on tmpfs and no disk-backed fallback is available")

	// ErrDiskMocksLowDiskSpace reports that available space on the spill file's
	// filesystem fell below the safety floor.
	ErrDiskMocksLowDiskSpace = errors.New("disk mocks: available disk space below safety floor")
)

// newDiskMocks is NewDiskMocks keeping up to budget bytes of records in
// memory.
func newDiskMocks(logger *zap.Logger, budget int64) (*DiskMocks, error) {
	f, err := CreateRealDiskTempFile("keploy-diskmocks-*.gob")
	if err != nil {
		return nil, fmt.Errorf("disk mocks: create temp file: %w", err)
	}
	path := f.Name()
	if os.Remove(path) == nil {
		path = ""
	}
	return &DiskMocks{
		id:                 diskStores.Add(1),
		f:                  f,
		path:               path,
		byName:             make(map[string]diskEntry),
		logger:             logger,
		budget:             budget,
		records:            newGobRecords(),
		startupCacheBudget: defaultStartupBandCacheBytes,
	}, nil
}

// EligibleForDisk reports whether a mock goes to disk: only per-test mocks with
// valid timestamps. Reusable/config and missing-timestamp mocks stay resident
// (the filter routes them without a window check). Call DeriveLifetime first.
func EligibleForDisk(m *models.Mock) bool {
	if m == nil || m.TestModeInfo.Lifetime != models.LifetimePerTest || m.IsReadThrough() {
		return false
	}
	req := m.Spec.ReqTimestampMock
	res := m.Spec.ResTimestampMock
	if req.IsZero() || res.IsZero() || res.Before(req) {
		return false
	}
	return true
}

// EligibleForResponseSpill reports whether a disk-eligible mock's HTTP/Mongo
// response may be worth eliding from the window (matching never reads it): an
// HTTP body of responseSpillMinBytes or more, or any Mongo responses, which
// Add keeps apart only when they encode to responseSpillMinBytes or more.
func EligibleForResponseSpill(m *models.Mock) bool {
	if !EligibleForDisk(m) {
		return false
	}
	return EligibleForInPlaceResponseSpill(m)
}

// EligibleForInPlaceResponseSpill reports whether a non-read-through HTTP or
// Mongo mock carries a response payload eligible to be parked on disk and
// hydrated lazily at serve time via Mock.HydrateResponse, regardless of
// Lifetime (including lax-mode LifetimeSession HTTP/Mongo mocks kept in
// storage.filtered so matching semantics remain unchanged).
func EligibleForInPlaceResponseSpill(m *models.Mock) bool {
	if m == nil || m.IsReadThrough() || m.HasSpilledResponse() {
		return false
	}
	switch m.Kind {
	case models.HTTP:
		if m.Spec.HTTPResp == nil || models.HTTPResponsePayloadBytes(m.Spec.HTTPResp) < responseSpillMinBytes {
			return false
		}
		// Keep legacy Expect: 100-continue refusal mocks resident when they
		// lack MetadataExpectContinueRefused, since isExpectContinueRefused
		// inspects Spec.HTTPResp.StatusCode before response hydration.
		if isLegacyExpectContinueRefusalCandidate(m) {
			return false
		}
		return true
	case models.Mongo:
		return len(m.Spec.MongoResponses) > 0
	}
	return false
}

func isLegacyExpectContinueRefusalCandidate(m *models.Mock) bool {
	if m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil {
		return false
	}
	if m.Spec.Metadata[models.MetadataExpectContinueRefused] == "true" {
		return false
	}
	if m.Spec.HTTPResp.StatusCode < 300 {
		return false
	}
	if len(m.Spec.HTTPReq.Body) > 0 || len(m.Spec.HTTPReq.BodyRaw) > 0 || m.Spec.HTTPReq.BodyRef.Path != "" || m.Spec.HTTPReq.Binary != "" {
		return false
	}
	for k, v := range m.Spec.HTTPReq.Header {
		if strings.EqualFold(k, "expect") && strings.Contains(strings.ToLower(v), "100-continue") {
			return true
		}
	}
	return false
}

func inPlaceRespSize(m *models.Mock) int64 {
	if n, ok := models.RecordedResponseBytes(m); ok {
		return n
	}
	return -1
}

func estimatedSpillPayloadBytes(m *models.Mock) int64 {
	if m == nil {
		return 0
	}
	switch m.Kind {
	case models.HTTP:
		return int64(models.HTTPResponsePayloadBytes(m.Spec.HTTPResp))
	case models.Mongo:
		var n int64
		for i := range m.Spec.MongoResponses {
			switch v := m.Spec.MongoResponses[i].Message.(type) {
			case *models.MongoOpMessage:
				if v != nil {
					for _, sec := range v.Sections {
						n += int64(len(sec))
					}
				}
			case models.MongoOpMessage:
				for _, sec := range v.Sections {
					n += int64(len(sec))
				}
			case *models.MongoOpReply:
				if v != nil {
					for _, doc := range v.Documents {
						n += int64(len(doc))
					}
				}
			case models.MongoOpReply:
				for _, doc := range v.Documents {
					n += int64(len(doc))
				}
			case *models.MongoOpCompressed:
				if v != nil {
					n += int64(len(v.CompressedData))
				}
			case models.MongoOpCompressed:
				n += int64(len(v.CompressedData))
			case *models.MongoOpUnknown:
				if v != nil {
					n += int64(len(v.Data))
				}
			case models.MongoOpUnknown:
				n += int64(len(v.Data))
			}
		}
		return n
	}
	return 0
}

func (d *DiskMocks) commitSpilledMock(m *models.Mock, off int64, length int, respSize int64, isDelivery bool) {
	if isDelivery {
		m.MarkMessageDelivery()
	}
	if m.StoredSize() < int64(length) {
		m.SetStoredSize(int64(length))
	}
	m.SetSpilledSize(func() (*models.HTTPResp, []models.MongoResponse, error) {
		return d.loadResponse(off, length)
	}, respSize)
	m.Spec.HTTPResp = nil
	m.Spec.MongoResponses = nil
}

func (d *DiskMocks) commitStandaloneSpilledMock(m *models.Mock, off int64, length int, respSize int64, isDelivery bool) {
	if isDelivery {
		m.MarkMessageDelivery()
	}
	if m.StoredSize() < int64(length) {
		m.SetStoredSize(int64(length))
	}
	m.SetSpilledSize(func() (*models.HTTPResp, []models.MongoResponse, error) {
		return d.loadStandaloneResponse(off, length)
	}, respSize)
	m.Spec.HTTPResp = nil
	m.Spec.MongoResponses = nil
}

func (d *DiskMocks) commitSplitHTTPSpilledMock(m *models.Mock, sb splitHTTPBlob, totalLen int64, respSize int64, isDelivery bool) {
	if isDelivery {
		m.MarkMessageDelivery()
	}
	if m.StoredSize() < totalLen {
		m.SetStoredSize(totalLen)
	}
	m.SetSpilledSize(func() (*models.HTTPResp, []models.MongoResponse, error) {
		return d.loadSplitHTTPResponse(sb)
	}, respSize)
	m.Spec.HTTPResp = nil
	m.Spec.MongoResponses = nil
}

func (d *DiskMocks) writeBytesAtFileLocked(b []byte, fileOff int64) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	written := 0
	for written < len(b) {
		end := written + largeCopyChunkBytes
		if end > len(b) {
			end = len(b)
		}
		nw, err := d.writeAtFileLocked(b[written:end], fileOff+int64(written))
		if nw > 0 {
			d.noteFileWrittenLocked(fileOff+int64(written), int64(nw))
		}
		if err != nil {
			return written + nw, err
		}
		if nw != end-written {
			return written + nw, io.ErrShortWrite
		}
		written += nw
	}
	return written, nil
}

func (d *DiskMocks) writeStringAtFileLocked(s string, fileOff int64) (int, error) {
	if len(s) == 0 {
		return 0, nil
	}
	chunkSize := largeCopyChunkBytes
	if len(s) < chunkSize {
		chunkSize = len(s)
	}
	buf := make([]byte, chunkSize)
	written := 0
	for written < len(s) {
		n := copy(buf, s[written:])
		nw, err := d.writeAtFileLocked(buf[:n], fileOff+int64(written))
		if nw > 0 {
			d.noteFileWrittenLocked(fileOff+int64(written), int64(nw))
		}
		if err != nil {
			return written + nw, err
		}
		if nw != n {
			return written + nw, io.ErrShortWrite
		}
		written += nw
	}
	return written, nil
}

// spillSplitHTTPResponseLocked writes an HTTP response whose Body, BodyRaw, or
// Binary is non-empty by gob-encoding only the small HTTPResp metadata and
// writing the raw payload bytes directly (avoiding gob-encoding/decoding large
// bodies and avoiding any second encode of the body during gob type lessons).
// When deferToBuf is true and the record fits in spillWriteBufSize on d.f, it
// appends into d.fileBuf and queues a pendingSpill without clearing m until
// WriteAt succeeds. Caller holds d.mu.
func (d *DiskMocks) spillSplitHTTPResponseLocked(m *models.Mock, isDelivery bool, respSize int64, deferToBuf bool) (queued bool, committed []*models.Mock, err error) {
	meta := *m.Spec.HTTPResp
	body, bodyRaw, binary := meta.Body, meta.BodyRaw, meta.Binary
	meta.Body, meta.BodyRaw, meta.Binary = "", nil, ""
	rawBytes := int64(len(body)) + int64(len(bodyRaw)) + int64(len(binary))

	storeLesson := func(b []byte) (int64, int, error) {
		if len(d.pendingSpills) > 0 {
			flushed, fErr := d.flushPendingSpillsLocked()
			if fErr != nil {
				return 0, 0, fErr
			}
			committed = append(committed, flushed...)
		}
		return d.writeDurableLocked(b)
	}

	sr := spilledResponse{HTTP: &meta}
	metaBlob, encErr := d.records.encodeBorrowedLocked(&sr, true, d.offset, storeLesson)
	if encErr != nil {
		if d.records.enc == nil && d.offset < d.records.freshFrom {
			d.records.freshFrom = d.offset
		}
		d.records.releaseOversizedEncBufLocked()
		return false, committed, fmt.Errorf("disk mocks: encode response meta %q: %w", m.Name, encErr)
	}
	defer d.records.releaseOversizedEncBufLocked()

	metaLen := len(metaBlob)
	totalLen := int64(metaLen) + rawBytes

	// Case 1: Fits in the store's in-memory cache (for <= largeSpillStreamThreshold):
	// store one contiguous slice [meta | body | bodyRaw | binary] and commit immediately.
	// Only write into d.mem while d.offset == d.memEnd (nothing has been written
	// to d.f yet) so d.memEnd never advances past disk-resident records.
	if len(d.pendingSpills) == 0 && d.offset == d.memEnd && totalLen <= largeSpillStreamThreshold && d.offset+totalLen <= d.budget {
		baseOff := d.offset
		buf := make([]byte, int(totalLen))
		pos := copy(buf, metaBlob)
		bodyOff := baseOff + int64(pos)
		pos += copy(buf[pos:], body)
		bodyRawOff := baseOff + int64(pos)
		pos += copy(buf[pos:], bodyRaw)
		binaryOff := baseOff + int64(pos)
		copy(buf[pos:], binary)
		if d.mem == nil {
			d.mem = make(map[int64][]byte)
		}
		d.mem[baseOff] = buf
		d.offset += totalLen
		d.memEnd = d.offset
		d.inPlaceSpilled++
		sb := splitHTTPBlob{
			metaOff:    baseOff,
			metaLen:    metaLen,
			bodyOff:    bodyOff,
			bodyLen:    len(body),
			bodyRawOff: bodyRawOff,
			bodyRawLen: len(bodyRaw),
			binaryOff:  binaryOff,
			binaryLen:  len(binary),
			inMem:      true,
		}
		d.commitSplitHTTPSpilledMock(m, sb, totalLen, respSize, isDelivery)
		committed = append(committed, m)
		return false, committed, nil
	}

	// Flush any non-pending fileBuf bytes (e.g. from prior Add calls) before
	// writing or starting a new pendingSpills batch.
	if len(d.pendingSpills) == 0 && len(d.fileBuf) > 0 {
		if fErr := d.flushFileBufLocked(); fErr != nil {
			return false, committed, fmt.Errorf("disk mocks: flush buffer before %q: %w", m.Name, fErr)
		}
	}

	// Case 2: Deferred batching into d.fileBuf for < spillWriteBufSize responses.
	if deferToBuf && totalLen < spillWriteBufSize {
		if len(d.pendingSpills) > 0 && len(d.fileBuf)+int(totalLen) > spillWriteBufSize {
			flushed, fErr := d.flushPendingSpillsLocked()
			if fErr != nil {
				return false, committed, fmt.Errorf("disk mocks: flush pending spills before %q: %w", m.Name, fErr)
			}
			committed = append(committed, flushed...)
		}
		if len(d.pendingSpills) == 0 {
			d.fileBufOff = d.offset - d.memEnd
			d.pendingStartOff = d.offset
		}
		baseOff := d.offset
		cur := int64(metaLen)
		d.fileBuf = append(d.fileBuf, metaBlob...)
		bodyOff := baseOff + cur
		if len(body) > 0 {
			d.fileBuf = append(d.fileBuf, body...)
			cur += int64(len(body))
		}
		bodyRawOff := baseOff + cur
		if len(bodyRaw) > 0 {
			d.fileBuf = append(d.fileBuf, bodyRaw...)
			cur += int64(len(bodyRaw))
		}
		binaryOff := baseOff + cur
		if len(binary) > 0 {
			d.fileBuf = append(d.fileBuf, binary...)
			cur += int64(len(binary))
		}
		d.offset += cur
		sb := splitHTTPBlob{
			metaOff:    baseOff,
			metaLen:    metaLen,
			bodyOff:    bodyOff,
			bodyLen:    len(body),
			bodyRawOff: bodyRawOff,
			bodyRawLen: len(bodyRaw),
			binaryOff:  binaryOff,
			binaryLen:  len(binary),
		}
		d.pendingSpills = append(d.pendingSpills, pendingSpill{
			mock:        m,
			off:         baseOff,
			length:      int(cur),
			respSize:    respSize,
			isDelivery:  isDelivery,
			isSplitHTTP: true,
			split:       sb,
		})
		if len(d.fileBuf) >= spillWriteBufSize {
			flushed, fErr := d.flushPendingSpillsLocked()
			if fErr != nil {
				return false, committed, fmt.Errorf("disk mocks: flush pending spills after %q: %w", m.Name, fErr)
			}
			committed = append(committed, flushed...)
			return false, committed, nil
		}
		return true, committed, nil
	}

	// Case 3: Direct durable write / streaming to d.f (large responses or
	// synchronous SpillResponseInPlace). Flush any pending batch first.
	if len(d.pendingSpills) > 0 {
		flushed, fErr := d.flushPendingSpillsLocked()
		if fErr != nil {
			return false, committed, fmt.Errorf("disk mocks: flush pending spills before %q: %w", m.Name, fErr)
		}
		committed = append(committed, flushed...)
	}
	if fErr := d.checkDiskFreeSpaceLocked(d.offset-d.memEnd, totalLen); fErr != nil {
		return false, committed, fmt.Errorf("disk mocks: write response %q: %w", m.Name, fErr)
	}
	baseOff := d.offset
	fileOff := baseOff - d.memEnd
	if _, err := d.writeBytesAtFileLocked(metaBlob, fileOff); err != nil {
		return false, committed, fmt.Errorf("disk mocks: write response meta %q: %w", m.Name, err)
	}
	cur := int64(metaLen)
	bodyOff := baseOff + cur
	if len(body) > 0 {
		if _, err := d.writeStringAtFileLocked(body, fileOff+cur); err != nil {
			return false, committed, fmt.Errorf("disk mocks: write response body %q: %w", m.Name, err)
		}
		cur += int64(len(body))
	}
	bodyRawOff := baseOff + cur
	if len(bodyRaw) > 0 {
		if _, err := d.writeBytesAtFileLocked(bodyRaw, fileOff+cur); err != nil {
			return false, committed, fmt.Errorf("disk mocks: write response raw body %q: %w", m.Name, err)
		}
		cur += int64(len(bodyRaw))
	}
	binaryOff := baseOff + cur
	if len(binary) > 0 {
		if _, err := d.writeStringAtFileLocked(binary, fileOff+cur); err != nil {
			return false, committed, fmt.Errorf("disk mocks: write response binary %q: %w", m.Name, err)
		}
		cur += int64(len(binary))
	}
	sb := splitHTTPBlob{
		metaOff:    baseOff,
		metaLen:    metaLen,
		bodyOff:    bodyOff,
		bodyLen:    len(body),
		bodyRawOff: bodyRawOff,
		bodyRawLen: len(bodyRaw),
		binaryOff:  binaryOff,
		binaryLen:  len(binary),
	}
	d.offset += cur
	d.inPlaceSpilled++
	d.commitSplitHTTPSpilledMock(m, sb, cur, respSize, isDelivery)
	committed = append(committed, m)
	return false, committed, nil
}

// spillLargeResponseToFileLocked writes a large (>= largeSpillStreamThreshold)
// non-split response (Mongo or StreamBody HTTP) directly to d.f without
// inflating gobRecords.encBuf or retaining a large gob encoder buffer. Caller
// holds d.mu with d.pendingSpills empty and d.offset + estSize > d.budget. On
// error, d.offset and m's response remain completely untouched.
func (d *DiskMocks) spillLargeResponseToFileLocked(m *models.Mock, isDelivery bool, respSize int64) error {
	if err := d.flushFileBufLocked(); err != nil {
		return err
	}

	// Stream with a one-shot standalone gob.Encoder straight to d.f so
	// d.records.enc and d.records.encBuf never retain a multi-MB buffer and
	// large responses are never encoded twice.
	baseOff := d.offset
	fw := fileAtWriter{d: d, fileOff: baseOff - d.memEnd}
	sr := spilledResponse{HTTP: m.Spec.HTTPResp, Mongo: m.Spec.MongoResponses}
	if err := gob.NewEncoder(&fw).Encode(&sr); err != nil {
		return fmt.Errorf("disk mocks: stream response %q: %w", m.Name, err)
	}
	if fw.written > int64(math.MaxInt) {
		return fmt.Errorf("disk mocks: response %q exceeds max record size", m.Name)
	}
	d.offset += fw.written
	d.inPlaceSpilled++
	d.commitStandaloneSpilledMock(m, baseOff, int(fw.written), respSize, isDelivery)
	return nil
}

func hasSplitHTTPPayload(m *models.Mock) bool {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPResp == nil {
		return false
	}
	return len(m.Spec.HTTPResp.Body) > 0 || len(m.Spec.HTTPResp.BodyRaw) > 0 || len(m.Spec.HTTPResp.Binary) > 0
}

// SpillResponseInPlace writes m's HTTP or Mongo response payload synchronously
// to d's backing store, clears m.Spec.HTTPResp / m.Spec.MongoResponses, and
// installs a lazy hydrator plus O(1) recorded byte size on m via
// Mock.SetSpilledSize (skipping eager SHA-256). Matching and filter routing see
// the exact same mock metadata/request/lifetime while response bodies stay off
// the Go heap until served. Returns (false, nil) when m is ineligible or its
// encoded Mongo response is below responseSpillMinBytes.
func (d *DiskMocks) SpillResponseInPlace(m *models.Mock) (bool, error) {
	if d == nil || !EligibleForInPlaceResponseSpill(m) {
		return false, nil
	}
	isDelivery := models.IsMessageDelivery(m)
	respSize := inPlaceRespSize(m)
	estSize := estimatedSpillPayloadBytes(m)

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return false, fmt.Errorf("disk mocks: store closed")
	}
	if len(d.pendingSpills) > 0 {
		if _, err := d.flushPendingSpillsLocked(); err != nil {
			return false, fmt.Errorf("disk mocks: flush pending spills before %q: %w", m.Name, err)
		}
	}
	if hasSplitHTTPPayload(m) {
		if _, _, err := d.spillSplitHTTPResponseLocked(m, isDelivery, respSize, false); err != nil {
			return false, err
		}
		return true, nil
	}
	if estSize >= largeSpillStreamThreshold && (d.offset >= d.budget || estSize > d.budget-d.offset) {
		if err := d.spillLargeResponseToFileLocked(m, isDelivery, respSize); err != nil {
			return false, err
		}
		return true, nil
	}

	sr := spilledResponse{HTTP: m.Spec.HTTPResp, Mongo: m.Spec.MongoResponses}
	// Use writeDurableLocked for both gob type lessons and the response blob so
	// every byte is verified in d.mem or written to d.f before clearing
	// m.Spec.HTTPResp / m.Spec.MongoResponses. On mid-stream ENOSPC, no bytes
	// are stranded in d.fileBuf and the mock retains its original response.
	respBlob, err := d.records.encodeBorrowedLocked(&sr, true, d.offset, d.writeDurableLocked)
	if err != nil {
		d.records.releaseOversizedEncBufLocked()
		return false, fmt.Errorf("disk mocks: encode response %q: %w", m.Name, err)
	}
	if m.Kind == models.Mongo && len(respBlob) < responseSpillMinBytes {
		d.records.releaseOversizedEncBufLocked()
		return false, nil
	}
	off, n, err := d.writeDurableLocked(respBlob)
	d.records.releaseOversizedEncBufLocked()
	if err != nil {
		return false, fmt.Errorf("disk mocks: write response %q: %w", m.Name, err)
	}
	d.inPlaceSpilled++
	d.commitSpilledMock(m, off, n, respSize, isDelivery)
	return true, nil
}

// SpillResponseDeferred encodes m's HTTP or Mongo response into a 1 MiB write
// buffer while keeping m.Spec.HTTPResp / m.Spec.MongoResponses intact in memory
// until ONE batched WriteAt succeeds (or commits immediately when the record
// fits in d.mem or exceeds spillWriteBufSize / largeSpillStreamThreshold).
// Returns:
//   - queued: true when m is buffered in pendingSpills awaiting FlushPendingSpills
//   - committed: every mock durably written and cleared during this call
//   - err: write/encode error; on failure, d.offset and d.fileBuf are rewound
//     and all un-flushed pending mocks plus m retain their responses intact.
func (d *DiskMocks) SpillResponseDeferred(m *models.Mock) (queued bool, committed []*models.Mock, err error) {
	if d == nil || !EligibleForInPlaceResponseSpill(m) {
		return false, nil, nil
	}
	isDelivery := models.IsMessageDelivery(m)
	respSize := inPlaceRespSize(m)
	estSize := estimatedSpillPayloadBytes(m)

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return false, nil, fmt.Errorf("disk mocks: store closed")
	}

	if hasSplitHTTPPayload(m) {
		return d.spillSplitHTTPResponseLocked(m, isDelivery, respSize, true)
	}

	// Large non-split responses (>= 4 MiB) destined for d.f flush any pending
	// batch first and stream directly to d.f without touching gobRecords.encBuf.
	if estSize >= largeSpillStreamThreshold && (d.offset >= d.budget || estSize > d.budget-d.offset) {
		if len(d.pendingSpills) > 0 {
			flushed, fErr := d.flushPendingSpillsLocked()
			if fErr != nil {
				return false, nil, fmt.Errorf("disk mocks: flush pending spills before %q: %w", m.Name, fErr)
			}
			committed = append(committed, flushed...)
		}
		if fErr := d.checkDiskFreeSpaceLocked(d.offset-d.memEnd, int64(len(d.fileBuf))+estSize); fErr != nil {
			return false, committed, fmt.Errorf("disk mocks: write response %q: %w", m.Name, fErr)
		}
		if sErr := d.spillLargeResponseToFileLocked(m, isDelivery, respSize); sErr != nil {
			return false, committed, sErr
		}
		committed = append(committed, m)
		return false, committed, nil
	}

	storeLesson := func(b []byte) (int64, int, error) {
		if len(d.pendingSpills) > 0 {
			flushed, fErr := d.flushPendingSpillsLocked()
			if fErr != nil {
				return 0, 0, fErr
			}
			committed = append(committed, flushed...)
		}
		return d.writeDurableLocked(b)
	}

	sr := spilledResponse{HTTP: m.Spec.HTTPResp, Mongo: m.Spec.MongoResponses}
	respBlob, encErr := d.records.encodeBorrowedLocked(&sr, true, d.offset, storeLesson)
	if encErr != nil {
		if d.records.enc == nil && d.offset < d.records.freshFrom {
			d.records.freshFrom = d.offset
		}
		d.records.releaseOversizedEncBufLocked()
		return false, committed, fmt.Errorf("disk mocks: encode response %q: %w", m.Name, encErr)
	}
	if m.Kind == models.Mongo && len(respBlob) < responseSpillMinBytes {
		d.records.releaseOversizedEncBufLocked()
		return false, committed, nil
	}

	// Fits in the store's in-memory cache: store an owned clone and commit immediately.
	if len(d.pendingSpills) == 0 && d.offset == d.memEnd && d.offset+int64(len(respBlob)) <= d.budget {
		off := d.offset
		if d.mem == nil {
			d.mem = make(map[int64][]byte)
		}
		d.mem[off] = bytes.Clone(respBlob)
		n := len(respBlob)
		d.offset += int64(n)
		d.memEnd = d.offset
		d.inPlaceSpilled++
		d.records.releaseOversizedEncBufLocked()
		d.commitSpilledMock(m, off, n, respSize, isDelivery)
		committed = append(committed, m)
		return false, committed, nil
	}

	// Flush any non-pending fileBuf bytes (e.g. from prior Add calls) before
	// starting a new pendingSpills batch so fileBuf belongs exclusively to
	// pendingSpills and can be rewound cleanly on ENOSPC.
	if len(d.pendingSpills) == 0 && len(d.fileBuf) > 0 {
		if fErr := d.flushFileBufLocked(); fErr != nil {
			d.records.releaseOversizedEncBufLocked()
			return false, committed, fmt.Errorf("disk mocks: flush buffer before %q: %w", m.Name, fErr)
		}
	}

	// If adding respBlob would overflow the 1 MiB batch buffer, flush existing
	// pending spills first in one batched WriteAt.
	if len(d.pendingSpills) > 0 && len(d.fileBuf)+len(respBlob) > spillWriteBufSize {
		flushed, fErr := d.flushPendingSpillsLocked()
		if fErr != nil {
			d.records.releaseOversizedEncBufLocked()
			return false, committed, fmt.Errorf("disk mocks: flush pending spills before %q: %w", m.Name, fErr)
		}
		committed = append(committed, flushed...)
	}

	// A single record >= 1 MiB writes directly to d.f without copying into fileBuf.
	if len(respBlob) >= spillWriteBufSize {
		off := d.offset
		fileOff := off - d.memEnd
		if fErr := d.checkDiskFreeSpaceLocked(fileOff, int64(len(respBlob))); fErr != nil {
			d.records.releaseOversizedEncBufLocked()
			return false, committed, fmt.Errorf("disk mocks: write response %q: %w", m.Name, fErr)
		}
		n, wErr := d.writeBytesAtFileLocked(respBlob, fileOff)
		d.records.releaseOversizedEncBufLocked()
		if wErr != nil {
			return false, committed, fmt.Errorf("disk mocks: write response %q: %w", m.Name, wErr)
		}
		d.offset += int64(n)
		d.inPlaceSpilled++
		d.commitSpilledMock(m, off, n, respSize, isDelivery)
		committed = append(committed, m)
		return false, committed, nil
	}

	// Buffer into d.fileBuf while leaving m.Spec.HTTPResp / MongoResponses intact.
	if len(d.pendingSpills) == 0 {
		d.fileBufOff = d.offset - d.memEnd
		d.pendingStartOff = d.offset
	}
	off := d.offset
	n := len(respBlob)
	d.fileBuf = append(d.fileBuf, respBlob...)
	d.offset += int64(n)
	d.pendingSpills = append(d.pendingSpills, pendingSpill{
		mock:       m,
		off:        off,
		length:     n,
		respSize:   respSize,
		isDelivery: isDelivery,
	})
	d.records.releaseOversizedEncBufLocked()

	if len(d.fileBuf) >= spillWriteBufSize {
		flushed, fErr := d.flushPendingSpillsLocked()
		if fErr != nil {
			return false, committed, fmt.Errorf("disk mocks: flush pending spills after %q: %w", m.Name, fErr)
		}
		committed = append(committed, flushed...)
		return false, committed, nil
	}
	return true, committed, nil
}

// HasPendingSpills reports whether deferred response spills are buffered in
// d.fileBuf awaiting FlushPendingSpills.
func (d *DiskMocks) HasPendingSpills() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.pendingSpills) > 0
}

// FlushPendingSpills writes all buffered deferred response spills to d.f in one
// batched WriteAt and, only after the write succeeds, installs lazy hydrators
// and clears each mock's in-memory response payload. On write error (e.g.
// ENOSPC), rewinds d.offset and d.fileBuf and leaves every pending mock intact.
func (d *DiskMocks) FlushPendingSpills() ([]*models.Mock, error) {
	if d == nil {
		return nil, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	return d.flushPendingSpillsLocked()
}

// flushPendingSpillsLocked commits or cleanly rolls back d.pendingSpills.
// Caller holds d.mu.
func (d *DiskMocks) flushPendingSpillsLocked() ([]*models.Mock, error) {
	if len(d.pendingSpills) == 0 {
		return nil, nil
	}
	if err := d.checkDiskFreeSpaceLocked(d.fileBufOff, int64(len(d.fileBuf))); err != nil {
		d.offset = d.pendingStartOff
		if d.records.enc == nil && d.offset < d.records.freshFrom {
			d.records.freshFrom = d.offset
		}
		d.fileBuf = d.fileBuf[:0]
		d.pendingSpills = d.pendingSpills[:0]
		return nil, err
	}
	n, err := d.writeAtFileLocked(d.fileBuf, d.fileBufOff)
	if err != nil || n != len(d.fileBuf) {
		if err == nil {
			err = io.ErrShortWrite
		}
		d.offset = d.pendingStartOff
		if d.records.enc == nil && d.offset < d.records.freshFrom {
			d.records.freshFrom = d.offset
		}
		d.fileBuf = d.fileBuf[:0]
		d.pendingSpills = d.pendingSpills[:0]
		return nil, err
	}
	d.noteFileWrittenLocked(d.fileBufOff, int64(n))
	d.fileBuf = d.fileBuf[:0]

	pending := d.pendingSpills
	d.pendingSpills = nil
	d.inPlaceSpilled += len(pending)

	committed := make([]*models.Mock, 0, len(pending))
	for i := range pending {
		p := pending[i]
		if p.isSplitHTTP {
			d.commitSplitHTTPSpilledMock(p.mock, p.split, int64(p.length), p.respSize, p.isDelivery)
		} else {
			d.commitSpilledMock(p.mock, p.off, p.length, p.respSize, p.isDelivery)
		}
		committed = append(committed, p.mock)
	}
	return committed, nil
}

// Add stores a mock and indexes it; caller drops its resident ref after.
// A mock with a big answer (EligibleForResponseSpill, and for Mongo
// responses that encode to responseSpillMinBytes or more) has its answer
// written as a separate blob and the record encoded with it elided. Called
// from the single-threaded ingest loop.
func (d *DiskMocks) Add(m *models.Mock) error {
	// Reuse EligibleForInPlaceResponseSpill for both filtered and unfiltered
	// HTTP/Mongo mocks so large Body, BodyRaw, Binary, and StreamBody responses
	// spill consistently while read-through mocks and legacy Expect: 100-continue
	// refusal mocks stay inline.
	spill := EligibleForInPlaceResponseSpill(m)

	// Capture IsMessageDelivery, cold-cache exclusion flags, and response body
	// digest BEFORE taking d.mu so hashing large bodies (e.g. 88 MB) never
	// stalls concurrent DiskMocks readers.
	isDelivery := models.IsMessageDelivery(m)
	coldExcluded := m.IsProtocolPhase() || m.IsUndelivered() || isDelivery || m.IsAsync() || m.TestModeInfo.IsAsyncLane
	var spillMeta *spilledRespMeta
	if spill {
		var meta spilledRespMeta
		meta.bytes, meta.digest = models.ResponsePayloadDigest(m)
		spillMeta = &meta
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return fmt.Errorf("disk mocks: store closed")
	}
	var respBlob []byte
	if spill {
		sr := spilledResponse{HTTP: m.Spec.HTTPResp, Mongo: m.Spec.MongoResponses}
		b, err := d.records.encodeLocked(&sr, true, d.offset, d.writeLocked)
		if err != nil {
			return fmt.Errorf("disk mocks: encode response %q: %w", m.Name, err)
		}
		respBlob = b
		if m.Kind == models.Mongo && len(respBlob) < responseSpillMinBytes {
			spill, respBlob, spillMeta = false, nil, nil
		}
	}

	// Elide a spilled response for encoding, then restore (caller drops m anyway).
	httpResp, mongoResp := m.Spec.HTTPResp, m.Spec.MongoResponses
	if spill {
		m.Spec.HTTPResp, m.Spec.MongoResponses = nil, nil
	}
	rec, err := d.records.encodeLocked(m, false, d.offset, d.writeLocked)
	m.Spec.HTTPResp, m.Spec.MongoResponses = httpResp, mongoResp
	if err != nil {
		return fmt.Errorf("disk mocks: encode %q: %w", m.Name, err)
	}

	respOff := int64(-1)
	respLen := 0
	if spill {
		off, n, err := d.writeLocked(respBlob)
		if err != nil {
			return fmt.Errorf("disk mocks: write response %q: %w", m.Name, err)
		}
		respOff, respLen = off, n
	}
	off, n, err := d.writeLocked(rec)
	if err != nil {
		return fmt.Errorf("disk mocks: write %q: %w", m.Name, err)
	}
	e := diskEntry{reqTsNano: placeNano(m.Spec.ReqTimestampMock), resTsNano: placeNano(m.Spec.ResTimestampMock),
		placeTsNano: placeNano(models.PlaceOf(m)), off: off, length: n, respOff: respOff, respLen: respLen,
		respMeta: spillMeta, messageDelivery: isDelivery, coldExcluded: coldExcluded}
	d.totalRecordBytes.Add(int64(n))
	if m.TestModeInfo.SortOrder > d.maxPreSetSortOrder {
		d.maxPreSetSortOrder = m.TestModeInfo.SortOrder
	}
	bootEp := models.BootEpochOf(m)
	var bootWindowKeys []string
	bootKeysExtracted := false
	if m.StatesLifetime() {
		if d.statedKinds == nil {
			d.statedKinds = make(map[models.Kind]bool)
		}
		d.statedKinds[m.Kind] = true
	}
	if d.ingestAccs != nil {
		if acc := d.ingestAccs[m.Kind]; acc != nil {
			acc.Add(m)
		}
	}
	if d.compact != nil {
		var meta compactAddMeta
		meta.listedKind = diskListsKind(m.Kind)
		if provenswitch.ExactMatching() {
			meta.protocolPhase = m.IsProtocolPhase()
			meta.clockID, meta.hasClock = d.internClockLocked(mockClock(m))
		}
		if reqKeys := models.RequestKeys(m); len(reqKeys) > 0 {
			meta.requestKeys = make([]string, 0, len(reqKeys))
			for _, k := range reqKeys {
				if k != "" {
					meta.requestKeys = append(meta.requestKeys, diskKey(m.Kind, k))
				}
			}
		}
		if d.windowKeyExtractor != nil {
			meta.windowKeys, meta.pinned, meta.protoFlags = d.windowKeyExtractor(m)
			bootWindowKeys = meta.windowKeys
			bootKeysExtracted = true
		}
		if err := d.compact.add(m, e, meta); err != nil {
			return fmt.Errorf("disk mocks: compact index %q: %w", m.Name, err)
		}
	} else {
		d.byName[m.Name] = e
		if m.Name == "" {
			d.unnamedEntries = append(d.unnamedEntries, e)
		}
		d.entries = append(d.entries, e)
		// Listed by kind (RangeKind) for the kinds diskListsKind names.
		if diskListsKind(m.Kind) {
			if d.byKind == nil {
				d.byKind, d.kindOf = make(map[models.Kind][]string), make(map[string]models.Kind)
			}
			// A mock added again under its name is listed once; added as another
			// kind, it is that kind's (RangeKind skips the stale listing).
			if prev, again := d.kindOf[m.Name]; !again || prev != m.Kind {
				d.byKind[m.Kind] = append(d.byKind[m.Kind], m.Name)
				d.kindOf[m.Name] = m.Kind
			}
		}
		// The teardown bound reads which are protocol-phase (RangeTimes), under
		// the proven switch only.
		if provenswitch.ExactMatching() {
			if m.IsProtocolPhase() {
				if d.phase == nil {
					d.phase = make(map[string]bool)
				}
				d.phase[m.Name] = true
			} else {
				delete(d.phase, m.Name)
			}
			d.noteClockLocked(m.Name, mockClock(m))
		}
		for _, k := range models.RequestKeys(m) {
			if d.byKey == nil {
				d.byKey = make(map[string][]string)
			}
			dk := diskKey(m.Kind, k)
			if _, exists := d.byKey[dk]; !exists {
				d.byKeyBytes += int64(len(dk)) + 48
			}
			d.byKey[dk] = append(d.byKey[dk], m.Name)
			d.byKeyBytes += int64(len(m.Name)) + 16
		}
	}
	if bootEp > 0 {
		if !bootKeysExtracted && d.windowKeyExtractor != nil {
			bootWindowKeys, _, _ = d.windowKeyExtractor(m)
		}
		if d.bootEpochs == nil {
			d.bootEpochs = &bootEpochIndex{}
		} else if d.bootEpochsShared {
			// Copy-on-write only if a caller appends after a window has
			// already borrowed the finalized snapshot.
			d.bootEpochs = d.bootEpochs.clone()
			d.bootEpochsShared = false
		}
		d.bootEpochs.add(bootEp, m.Spec.ReqTimestampMock, m.Kind, bootWindowKeys)
	}
	if models.IsCarryOver(m) {
		d.carry = append(d.carry, e)
	}
	if models.IsStagedAtStaging(m) {
		d.staged = append(d.staged, e)
	}
	if models.IsAnswerPlaced(m) {
		d.placed = append(d.placed, e)
	}
	// Under the proven switch the store also keeps the first mock of each
	// port the recording reached (reachedPortKey), for the loopback rules
	// keploy mock replay reads (recordedPorts.seed): its staging reads only
	// what was recorded before the set's first test.
	if k := destinationKey(m); k != "" {
		if first, ok := d.destinations[k]; !ok || e.reqTsNano < first.reqTsNano {
			if d.destinations == nil {
				d.destinations = make(map[string]diskEntry)
			}
			d.destinations[k] = e
		}
	}
	if provenswitch.ExactMatching() {
		var rpBuf [32]byte
		if rp := appendReachedPortKey(rpBuf[:0], m); len(rp) > 0 {
			if first, ok := d.destinations[string(rp)]; !ok || e.reqTsNano < first.reqTsNano {
				if d.destinations == nil {
					d.destinations = make(map[string]diskEntry)
				}
				d.destinations[string(rp)] = e
			}
		}
	}
	if k := http1DestinationKey(m); k != "" {
		if first, ok := d.http1Destinations[k]; !ok || e.reqTsNano < first.reqTsNano {
			if d.http1Destinations == nil {
				d.http1Destinations = make(map[string]diskEntry)
			}
			d.http1Destinations[k] = e
		}
	}
	if k := models.StatementKey(m); k != "" {
		key := string(m.Kind) + "\x00" + k
		if first, ok := d.statements[key]; !ok || e.reqTsNano < first.reqTsNano {
			if d.statements == nil {
				d.statements = make(map[string]diskEntry)
			}
			d.statements[key] = e
		}
	}
	d.finalize = false
	d.beforeCache = beforeBandCache{}
	d.kindCache = nil
	d.kindCacheBytes = 0
	d.kindCacheGen++
	return nil
}

// diskWriteBufSize batches sequential disk appends into larger WriteAt calls
// to minimize per-mock write syscalls while keeping buffering bounded.
const diskWriteBufSize = 256 << 10

var (
	diskMocksWriteHookMu sync.RWMutex
	diskMocksWriteHook   func(f *os.File, b []byte, off int64) (int, error)
)

// SetDiskMocksWriteAtForTest overrides DiskMocks file WriteAt calls for tests
// (e.g. simulating mid-stream ENOSPC) and returns a restore function.
func SetDiskMocksWriteAtForTest(fn func(f *os.File, b []byte, off int64) (int, error)) func() {
	diskMocksWriteHookMu.Lock()
	prev := diskMocksWriteHook
	diskMocksWriteHook = fn
	diskMocksWriteHookMu.Unlock()
	return func() {
		diskMocksWriteHookMu.Lock()
		diskMocksWriteHook = prev
		diskMocksWriteHookMu.Unlock()
	}
}

func (d *DiskMocks) writeAtFileLocked(b []byte, fileOff int64) (int, error) {
	diskMocksWriteHookMu.RLock()
	hook := diskMocksWriteHook
	diskMocksWriteHookMu.RUnlock()
	if hook != nil {
		return hook(d.f, b, fileOff)
	}
	return d.f.WriteAt(b, fileOff)
}

// flushFileBufLocked writes any buffered disk bytes to d.f. Caller holds d.mu.
func (d *DiskMocks) flushFileBufLocked() error {
	if len(d.pendingSpills) > 0 {
		_, err := d.flushPendingSpillsLocked()
		return err
	}
	if len(d.fileBuf) == 0 {
		return nil
	}
	n, err := d.writeAtFileLocked(d.fileBuf, d.fileBufOff)
	if err != nil {
		return err
	}
	if n != len(d.fileBuf) {
		return io.ErrShortWrite
	}
	d.noteFileWrittenLocked(d.fileBufOff, int64(n))
	d.fileBuf = d.fileBuf[:0]
	return nil
}

// writeDurableLocked appends b either into d.mem (while within budget) or
// directly to d.f after flushing any pending fileBuf, never leaving unverified
// bytes buffered in d.fileBuf. Caller holds mu.
func (d *DiskMocks) writeDurableLocked(b []byte) (int64, int, error) {
	off := d.offset
	if len(d.pendingSpills) == 0 && off == d.memEnd && off+int64(len(b)) <= d.budget {
		if d.mem == nil {
			d.mem = make(map[int64][]byte)
		}
		d.mem[off] = bytes.Clone(b)
		d.offset += int64(len(b))
		d.memEnd = d.offset
		return off, len(b), nil
	}
	if err := d.checkDiskFreeSpaceLocked(off-d.memEnd, int64(len(d.fileBuf)+len(b))); err != nil {
		return 0, 0, err
	}
	if err := d.flushFileBufLocked(); err != nil {
		return 0, 0, err
	}
	off = d.offset
	fileOff := off - d.memEnd
	n, err := d.writeBytesAtFileLocked(b, fileOff)
	if err != nil {
		return 0, 0, err
	}
	d.offset += int64(n)
	return off, n, nil
}

// Flush flushes any buffered disk writes to the backing file.
func (d *DiskMocks) Flush() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return fmt.Errorf("disk mocks: store closed")
	}
	return d.flushFileBufLocked()
}

// writeLocked appends b at the running offset and advances it: in memory
// while the records so far and b fit the budget, else to the file (buffered
// in up to diskWriteBufSize chunks), and so is every record after it, as the
// offset only grows. The store keeps b, which nothing may change after.
// Caller holds mu.
func (d *DiskMocks) writeLocked(b []byte) (int64, int, error) {
	if len(d.pendingSpills) > 0 {
		if _, err := d.flushPendingSpillsLocked(); err != nil {
			return 0, 0, err
		}
	}
	off := d.offset
	if off == d.memEnd && off+int64(len(b)) <= d.budget {
		if d.mem == nil {
			d.mem = make(map[int64][]byte)
		}
		d.mem[off] = b
		d.offset += int64(len(b))
		d.memEnd = d.offset
		return off, len(b), nil
	}
	fileOff := off - d.memEnd
	if err := d.checkDiskFreeSpaceLocked(fileOff, int64(len(d.fileBuf)+len(b))); err != nil {
		return 0, 0, err
	}
	if len(d.fileBuf) == 0 {
		d.fileBufOff = fileOff
	}
	if len(d.fileBuf)+len(b) > diskWriteBufSize {
		if err := d.flushFileBufLocked(); err != nil {
			return 0, 0, err
		}
		if len(b) >= diskWriteBufSize {
			n, err := d.writeBytesAtFileLocked(b, fileOff)
			if err != nil {
				return 0, 0, err
			}
			d.offset += int64(n)
			return off, n, nil
		}
		d.fileBufOff = fileOff
	}
	d.fileBuf = append(d.fileBuf, b...)
	d.offset += int64(len(b))
	return off, len(b), nil
}

func (d *DiskMocks) readFileBytes(off int64, length int) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	fileOff := off - d.memEnd
	if fileOff < 0 {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: file read offset %d precedes memEnd %d", off, d.memEnd)
	}
	if len(d.fileBuf) > 0 && fileOff+int64(length) > d.fileBufOff {
		if len(d.pendingSpills) > 0 {
			d.mu.Unlock()
			return nil, fmt.Errorf("disk mocks: read at %d overlaps uncommitted pending spills", off)
		}
		if err := d.flushFileBufLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	f := d.f
	d.mu.Unlock()
	buf := make([]byte, length)
	if _, err := f.ReadAt(buf, fileOff); err != nil {
		return nil, err
	}
	return buf, nil
}

// bytesAt returns the n bytes stored at off: the record itself while it is
// kept in memory (never changed, so it is read without a copy), else read
// from the file, which nothing writes again once written.
func (d *DiskMocks) bytesAt(off int64, n int) ([]byte, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if off < d.memEnd {
		b, ok := d.mem[off]
		d.mu.Unlock()
		if !ok || len(b) != n {
			return nil, fmt.Errorf("disk mocks: no record of %d bytes at %d", n, off)
		}
		return b, nil
	}
	fileOff := off - d.memEnd
	if len(d.fileBuf) > 0 && fileOff+int64(n) > d.fileBufOff {
		if len(d.pendingSpills) > 0 {
			d.mu.Unlock()
			return nil, fmt.Errorf("disk mocks: read at %d overlaps uncommitted pending spills", off)
		}
		if err := d.flushFileBufLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	f := d.f
	d.mu.Unlock()
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, fileOff); err != nil {
		return nil, err
	}
	return buf, nil
}

// Finalize flushes any buffered disk writes and sorts the index and the
// answer-placed one by place (models.PlaceOf: the request timestamp, or the
// answer's for a mock placed at its answer) for binary search, and the
// carry-over and staged indexes by request timestamp, which their loads search
// by, the mocks of one time in the order they were added (sortRecorded). A
// carry-over or staged mock is never placed at its answer
// (models.IsAnswerPlaced, held so by
// models.TestPlaceOfIsTheAnswerForAMockPlacedAtItsAnswer), so its place is
// its request time, and a sort of those two by place would order them
// alike. Idempotent.
func (d *DiskMocks) Finalize() {
	d.mu.Lock()
	defer d.mu.Unlock()
	_ = d.finalizeLocked()
}

// finalizeLocked flushes buffered disk writes and sorts/finalizes all indexes.
// Caller holds d.mu. Returns an error (without marking d.finalize=true) if
// compact index finalization fails.
func (d *DiskMocks) finalizeLocked() error {
	if d.closed {
		return fmt.Errorf("disk mocks: store closed")
	}
	if len(d.fileBuf) > 0 {
		if err := d.flushFileBufLocked(); err != nil {
			if d.logger != nil {
				d.logger.Warn("disk mocks: flush buffered writes during finalize failed", zap.Error(err))
			}
			return err
		}
	}
	if d.finalize {
		return nil
	}
	if d.compact != nil {
		if err := d.compact.finalize(); err != nil {
			if d.logger != nil {
				d.logger.Warn("disk mocks: finalize compact index failed", zap.Error(err))
			}
			return err
		}
	} else {
		sortRecorded(d.entries, entryPlace)
	}
	sortRecorded(d.carry, entryRequest)
	sortRecorded(d.staged, entryRequest)
	sortRecorded(d.placed, entryPlace)
	d.finalize = true
	return nil
}

// sortRecorded sorts entries by at, and the entries of one time by their
// offset in the store: the order Add took them in, as it writes each at a
// running offset, which is the mock file's order, the order they were
// recorded in. Every frame of one client write is read at that write's time,
// so a pipeline of commands records many mocks of one request time, and a
// parser answers a repeated command from its recordings in turn (a counter
// read again and again): a sort by time alone, which may reorder entries of
// one time, would have them answered out of turn. No two entries share an
// offset, so the order is total.
func sortRecorded(entries []diskEntry, at func(diskEntry) int64) {
	slices.SortFunc(entries, func(a, b diskEntry) int { return recordedFirst(a, b, at) })
}

// recordedFirst compares two entries by at, and two of one time by their
// offset (sortRecorded).
func recordedFirst(a, b diskEntry, at func(diskEntry) int64) int {
	if c := cmp.Compare(at(a), at(b)); c != 0 {
		return c
	}
	return cmp.Compare(a.off, b.off)
}

func entryPlace(e diskEntry) int64   { return e.placeTsNano }
func entryRequest(e diskEntry) int64 { return e.reqTsNano }

// readAt decodes the mock at an entry, into a mock of its own (gobRecords).
// Stored records never change, so reads are concurrency-safe. Elided
// responses get a lazy serve-time loader.
func (d *DiskMocks) readAt(e diskEntry) (*models.Mock, error) {
	d.diskLoads.Add(1)
	buf, err := d.bytesAt(e.off, e.length)
	if err != nil {
		return nil, fmt.Errorf("disk mocks: read at %d: %w", e.off, err)
	}
	m, err := decodeRecord[models.Mock](d, e.off, buf)
	if err != nil {
		return nil, fmt.Errorf("disk mocks: decode at %d: %w", e.off, err)
	}
	if f := d.onLoad.Load(); f != nil {
		(*f)(m)
	}
	m.SetStoredSize(int64(e.length + e.respLen))
	if e.messageDelivery {
		m.MarkMessageDelivery()
	}
	if e.respOff >= 0 {
		respOff, respLen := e.respOff, e.respLen
		hydrate := func() (*models.HTTPResp, []models.MongoResponse, error) {
			return d.loadResponse(respOff, respLen)
		}
		if e.respMeta != nil {
			m.SetSpilled(hydrate, e.respMeta.bytes, e.respMeta.digest)
		} else {
			m.SetResponseHydrator(hydrate)
		}
	}
	return m, nil
}

// DecodersBuilt returns how many gob decoders the store has made to read
// what it holds (gobRecords; diagnostics/tests).
func (d *DiskMocks) DecodersBuilt() int64 { return d.records.built.Load() }

// Encodes returns how many gob encode calls the store has performed
// (gobRecords; diagnostics/tests).
func (d *DiskMocks) Encodes() int64 { return d.records.encodes.Load() }

// SetOnLoad has f applied to every mock the store reads from now on, as it is
// decoded, before any caller holds it: the agent puts on them what a test
// set's first cycle learned, for its retry cycles (learn.KeptLearning.Into).
// A mock read before keeps what it was read with.
func (d *DiskMocks) SetOnLoad(f func(*models.Mock)) {
	// The generation the keeper's keys name (recordedAt) and beforeCache
	// validate against moves only after the Store, deferred. Moved before it,
	// a read in between would take the new generation's key, decode with the
	// old onLoad, and the keeper or beforeCache would hand that stale
	// recording to every later read of the set. In this order a read in
	// between keys its recording by the old generation, which no read after
	// the bump asks again.
	defer func() {
		d.loadGen.Add(1)
		d.mu.Lock()
		d.beforeCache = beforeBandCache{}
		d.mu.Unlock()
	}()
	if f == nil {
		d.onLoad.Store(nil)
		return
	}
	d.onLoad.Store(&f)
}

// loadResponse reads and decodes an elided response blob on demand at serve.
func (d *DiskMocks) loadResponse(off int64, length int) (*models.HTTPResp, []models.MongoResponse, error) {
	buf, err := d.bytesAt(off, length)
	if err != nil {
		return nil, nil, fmt.Errorf("disk mocks: read response at %d: %w", off, err)
	}
	sr, err := decodeRecord[spilledResponse](d, off, buf)
	if err != nil {
		return nil, nil, fmt.Errorf("disk mocks: decode response at %d: %w", off, err)
	}
	return sr.HTTP, sr.Mongo, nil
}

// loadStandaloneResponse reads and decodes a large response written as a
// standalone gob stream directly to d.f.
func (d *DiskMocks) loadStandaloneResponse(off int64, length int) (*models.HTTPResp, []models.MongoResponse, error) {
	buf, err := d.bytesAt(off, length)
	if err != nil {
		return nil, nil, fmt.Errorf("disk mocks: read standalone response at %d: %w", off, err)
	}
	d.records.built.Add(1)
	var sr spilledResponse
	if err := gob.NewDecoder(bytes.NewReader(buf)).Decode(&sr); err != nil {
		return nil, nil, fmt.Errorf("disk mocks: decode standalone response at %d: %w", off, err)
	}
	return sr.HTTP, sr.Mongo, nil
}

// loadSplitHTTPResponse reconstructs an HTTP response whose metadata was
// gob-encoded separately from its raw Body / BodyRaw / Binary bytes.
func (d *DiskMocks) loadSplitHTTPResponse(sb splitHTTPBlob) (*models.HTTPResp, []models.MongoResponse, error) {
	totalLen := int64(sb.metaLen) + int64(sb.bodyLen) + int64(sb.bodyRawLen) + int64(sb.binaryLen)
	if sb.inMem || totalLen <= largeSpillStreamThreshold {
		buf, err := d.bytesAt(sb.metaOff, int(totalLen))
		if err != nil {
			return nil, nil, fmt.Errorf("disk mocks: read split HTTP response at %d: %w", sb.metaOff, err)
		}
		sr, err := decodeRecord[spilledResponse](d, sb.metaOff, buf[:sb.metaLen])
		if err != nil {
			return nil, nil, fmt.Errorf("disk mocks: decode response meta at %d: %w", sb.metaOff, err)
		}
		resp := sr.HTTP
		if resp == nil {
			return nil, nil, fmt.Errorf("disk mocks: split HTTP response meta at %d had nil HTTPResp", sb.metaOff)
		}
		pos := sb.metaLen
		if sb.bodyLen > 0 {
			b := buf[pos : pos+sb.bodyLen]
			resp.Body = unsafe.String(unsafe.SliceData(b), len(b))
			pos += sb.bodyLen
		}
		if sb.bodyRawLen > 0 {
			b := buf[pos : pos+sb.bodyRawLen : pos+sb.bodyRawLen]
			if sb.inMem {
				b = bytes.Clone(b)
			}
			resp.BodyRaw = models.BinaryBytes(b)
			pos += sb.bodyRawLen
		}
		if sb.binaryLen > 0 {
			b := buf[pos : pos+sb.binaryLen]
			resp.Binary = unsafe.String(unsafe.SliceData(b), len(b))
		}
		return resp, nil, nil
	}

	metaBuf, err := d.bytesAt(sb.metaOff, sb.metaLen)
	if err != nil {
		return nil, nil, fmt.Errorf("disk mocks: read response meta at %d: %w", sb.metaOff, err)
	}
	sr, err := decodeRecord[spilledResponse](d, sb.metaOff, metaBuf)
	if err != nil {
		return nil, nil, fmt.Errorf("disk mocks: decode response meta at %d: %w", sb.metaOff, err)
	}
	resp := sr.HTTP
	if resp == nil {
		return nil, nil, fmt.Errorf("disk mocks: split HTTP response meta at %d had nil HTTPResp", sb.metaOff)
	}
	if sb.bodyLen > 0 {
		b, err := d.readFileBytes(sb.bodyOff, sb.bodyLen)
		if err != nil {
			return nil, nil, fmt.Errorf("disk mocks: read response body at %d: %w", sb.bodyOff, err)
		}
		resp.Body = unsafe.String(unsafe.SliceData(b), len(b))
	}
	if sb.bodyRawLen > 0 {
		b, err := d.readFileBytes(sb.bodyRawOff, sb.bodyRawLen)
		if err != nil {
			return nil, nil, fmt.Errorf("disk mocks: read response raw body at %d: %w", sb.bodyRawOff, err)
		}
		resp.BodyRaw = models.BinaryBytes(b)
	}
	if sb.binaryLen > 0 {
		b, err := d.readFileBytes(sb.binaryOff, sb.binaryLen)
		if err != nil {
			return nil, nil, fmt.Errorf("disk mocks: read response binary at %d: %w", sb.binaryOff, err)
		}
		resp.Binary = unsafe.String(unsafe.SliceData(b), len(b))
	}
	return resp, nil, nil
}

// LoadWindow returns mocks placed in [start,end] (inclusive, matching
// SetMocksWithWindow): their request timestamp, or their answer's for a mock
// placed at its answer (models.PlaceOf).
func (d *DiskMocks) LoadWindow(start, end time.Time) ([]*models.Mock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	lo := start.UnixNano()
	hi := end.UnixNano()
	// An inverted window selects nothing: the scan below runs from the first
	// entry >= lo while entries are <= hi, so hi < lo yields an empty band and
	// the test replays with no per-test mocks at all — a whole test's worth of
	// hard misses, reported as if the recording were empty.
	//
	// It reaches here from a recorded pair whose response timestamp precedes
	// its request (clock skew on the recording host, most often a container
	// clock stepping). Normalising to the degenerate [lo, lo] keeps the mock
	// whose request time anchors the window instead of dropping everything,
	// and says so once rather than failing silently.
	if hi < lo {
		d.logger.Info("test window is inverted (end before start); clamping to the start instant "+
			"so the window selects the anchoring mock rather than nothing — the recording's "+
			"response timestamp precedes its request, usually a clock step on the recording host",
			zap.Time("start", start), zap.Time("end", end))
		hi = lo
	}
	var sel []diskEntry
	if d.compact != nil {
		var err error
		sel, err = d.compact.entriesInPlaceRange(lo, hi)
		d.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return d.decodeAll(sel)
	}
	i := sort.Search(len(d.entries), func(k int) bool { return d.entries[k].placeTsNano >= lo })
	sel = make([]diskEntry, 0)
	for ; i < len(d.entries) && d.entries[i].placeTsNano <= hi; i++ {
		sel = append(sel, d.entries[i])
	}
	d.mu.Unlock()
	return d.decodeAll(sel)
}

// LoadInFlight returns the mocks in flight at at that were sent after from:
// request time in (from, at), response time at or after at
// (models.SentInGapAnsweredBy), that the in-flight rule applies to
// (models.InFlightEligible). For a test window starting at at, with from the
// end of the gap before it (models.WindowSchedule.GapBefore), they are the
// calls in flight when the test began. A mock with no response time is not
// one. It scans the entries by place, from from to at (a mock the in-flight
// rule applies to is placed at its request; one placed at its answer, which
// it does not, would be placed past at), and decodes only those answered at
// or after at.
func (d *DiskMocks) LoadInFlight(from, at time.Time) ([]*models.Mock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	lo, hi := from.UnixNano(), at.UnixNano()
	var sel []diskEntry
	if d.compact != nil {
		var err error
		sel, err = d.compact.entriesInFlight(lo, hi)
		d.mu.Unlock()
		if err != nil {
			return nil, err
		}
	} else {
		i := sort.Search(len(d.entries), func(k int) bool { return d.entries[k].placeTsNano > lo })
		sel = make([]diskEntry, 0)
		for ; i < len(d.entries) && d.entries[i].placeTsNano < hi; i++ {
			if e := d.entries[i]; e.resTsNano >= hi && e.resTsNano > 0 {
				sel = append(sel, e)
			}
		}
		d.mu.Unlock()
	}
	decoded, err := d.decodeAll(sel)
	if err != nil {
		return nil, err
	}
	out := decoded[:0]
	for _, m := range decoded {
		if models.InFlightEligible(m) && models.SentInGapAnsweredBy(m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock, from, at) {
			out = append(out, m)
		}
	}
	return out, nil
}

// LoadCarryOver returns the carry-over mocks (models.IsCarryOver) with request
// timestamp in [from, to] (inclusive), for the agent's lookahead load of the
// carry-over tier. It reads only those entries, whatever else the range holds.
func (d *DiskMocks) LoadCarryOver(from, to time.Time) ([]*models.Mock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	lo, hi := from.UnixNano(), to.UnixNano()
	i := sort.Search(len(d.carry), func(k int) bool { return d.carry[k].reqTsNano >= lo })
	sel := make([]diskEntry, 0)
	for ; i < len(d.carry) && d.carry[i].reqTsNano <= hi; i++ {
		sel = append(sel, d.carry[i])
	}
	d.mu.Unlock()
	return d.decodeAll(sel)
}

// LoadStaged returns, in recorded order, the mocks a
// models.StagingWithStartup need declares with request timestamp in
// [from, to] (inclusive): what the set's staging call stages beside the
// startup band (LoadBefore), from the band's cutoff to the end of the
// staging's window. It reads only those entries.
func (d *DiskMocks) LoadStaged(from, to time.Time) ([]*models.Mock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	lo, hi := from.UnixNano(), to.UnixNano()
	i := sort.Search(len(d.staged), func(k int) bool { return d.staged[k].reqTsNano >= lo })
	sel := make([]diskEntry, 0)
	for ; i < len(d.staged) && d.staged[i].reqTsNano <= hi; i++ {
		sel = append(sel, d.staged[i])
	}
	d.mu.Unlock()
	return d.decodeAll(sel)
}

// LoadAnswerPlaced returns, in placed order, the mocks placed at their answer
// (models.IsAnswerPlaced) whose answer is in [from, to] (inclusive, as
// LoadWindow's): what a mapping-mode test window serves beside the mocks its
// mapping names (pkg.FilterTcsMocksMappingInWindow). It reads only those
// entries, whatever else the window holds. An inverted window holds none, as
// the filter's does.
func (d *DiskMocks) LoadAnswerPlaced(from, to time.Time) ([]*models.Mock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	lo, hi := from.UnixNano(), to.UnixNano()
	i := sort.Search(len(d.placed), func(k int) bool { return d.placed[k].placeTsNano >= lo })
	sel := make([]diskEntry, 0)
	for ; i < len(d.placed) && d.placed[i].placeTsNano <= hi; i++ {
		sel = append(sel, d.placed[i])
	}
	d.mu.Unlock()
	return d.decodeAll(sel)
}

// LoadBefore returns mocks placed strictly before t (models.PlaceOf) — the
// startup band routed to the startup tree. Repeated calls for the same
// (loadGen, t) reuse a bounded decoded band cache and hand out ShallowCopy
// instances so filter TestModeInfo mutations and serve-time HydrateResponse
// never alias cached originals; entries past startupCacheBudget decode on
// demand. A consumer's poll sent as the app boots and answered in a test is
// placed at its answer, and is that test's, not start-up traffic.
func (d *DiskMocks) LoadBefore(t time.Time) ([]*models.Mock, error) {
	d.loadBeforeCalls.Add(1)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	// Capture loadGen before any readAt/onLoad read so a concurrent SetOnLoad
	// cannot cause a stale decode to be cached under the new generation.
	gen := d.loadGen.Load()
	cut := t.UnixNano()
	entryCount := d.entryCountLocked()
	if d.beforeCache.valid && d.beforeCache.gen == gen && d.beforeCache.cut == cut && d.beforeCache.entryCount == entryCount {
		cached := d.beforeCache.mocks
		var uncachedIdx []int
		var uncachedEntries []diskEntry
		for k, m := range cached {
			if m == nil {
				e, err := d.entryAtLocked(k)
				if err != nil {
					d.mu.Unlock()
					return nil, err
				}
				uncachedIdx = append(uncachedIdx, k)
				uncachedEntries = append(uncachedEntries, e)
			}
		}
		d.mu.Unlock()
		out := make([]*models.Mock, len(cached))
		for k, m := range cached {
			if m != nil {
				out[k] = m.ShallowCopy()
			}
		}
		for j, e := range uncachedEntries {
			d.beforeDecodes.Add(1)
			m, err := d.readAt(e)
			if err != nil {
				return nil, err
			}
			out[uncachedIdx[j]] = m
		}
		return out, nil
	}
	var sel []diskEntry
	if d.compact != nil {
		var err error
		sel, err = d.compact.entriesBefore(cut)
		if err != nil {
			d.mu.Unlock()
			return nil, err
		}
	} else {
		i := sort.Search(entryCount, func(k int) bool { return d.entries[k].placeTsNano >= cut })
		if i > 0 {
			sel = append([]diskEntry(nil), d.entries[:i]...)
		}
	}
	if len(sel) == 0 {
		if d.beforeCache.valid && d.beforeCache.cut != cut {
			d.beforeCache = beforeBandCache{}
		}
		d.mu.Unlock()
		return nil, nil
	}
	budget := d.startupCacheBudget
	d.mu.Unlock()

	decoded := make([]*models.Mock, len(sel))
	for k, e := range sel {
		d.beforeDecodes.Add(1)
		m, err := d.readAt(e)
		if err != nil {
			return nil, err
		}
		decoded[k] = m
	}

	if budget > 0 && d.loadGen.Load() == gen {
		cached := make([]*models.Mock, len(sel))
		var used int64
		for k, e := range sel {
			est := 2*int64(e.length) + decodedOverhead
			if used+est <= budget {
				cached[k] = decoded[k]
				used += est
			}
		}
		d.mu.Lock()
		if !d.closed && d.finalize && d.entryCountLocked() == entryCount && d.startupCacheBudget == budget && d.loadGen.Load() == gen {
			d.beforeCache = beforeBandCache{
				valid:      true,
				gen:        gen,
				cut:        cut,
				entryCount: entryCount,
				mocks:      cached,
			}
		}
		d.mu.Unlock()
		out := make([]*models.Mock, len(decoded))
		for k, m := range decoded {
			if cached[k] != nil {
				out[k] = m.ShallowCopy()
			} else {
				out[k] = m
			}
		}
		return out, nil
	}
	return decoded, nil
}

// SetStartupCacheBudget sets the byte budget for LoadBefore's decoded startup
// band cache (0 disables caching) and clears any cached band.
func (d *DiskMocks) SetStartupCacheBudget(budget int64) {
	d.mu.Lock()
	d.startupCacheBudget = budget
	d.beforeCache = beforeBandCache{}
	d.mu.Unlock()
}

// SetPageCacheContainerLimit configures the Linux container memory limit (in
// bytes) used to pace non-blocking async writeback (every 8 MiB from byte 0)
// and evict already-written-out file pages once resident + un-evicted file
// pages pass 75% of the limit while keeping the newest 32 MiB hot. A
// non-positive value disables writeback and eviction hints.
func (d *DiskMocks) SetPageCacheContainerLimit(limitBytes int64) {
	if d == nil {
		return
	}
	d.mu.Lock()
	if limitBytes < 0 {
		limitBytes = 0
	}
	d.pageCacheContainerLimit = limitBytes
	d.mu.Unlock()
}

// BeforeDecodes returns how many records LoadBefore has decoded from storage
// (diagnostics/tests).
func (d *DiskMocks) BeforeDecodes() int64 { return d.beforeDecodes.Load() }

// LoadBeforeCalls returns how many times LoadBefore has been invoked
// (diagnostics/tests).
func (d *DiskMocks) LoadBeforeCalls() int64 { return d.loadBeforeCalls.Load() }

// LoadAllCalls returns how many times LoadAll has been invoked
// (diagnostics/tests).
func (d *DiskMocks) LoadAllCalls() int64 { return d.loadAllCalls.Load() }

// LoadGen returns the current SetOnLoad generation counter.
func (d *DiskMocks) LoadGen() uint64 { return d.loadGen.Load() }

// RangeRecordedBefore visits the mocks recorded before t, or at t's own
// instant (integrations.RecordedBeforeReader), by request time (wherever they are placed: one placed at its answer may sit
// past t), in recorded order, until visit returns false, for the learn
// step's earlier places (MockManager.RangeRecordedBefore). Each is decoded
// for visit alone, one at a time, and kept by no one: what the store keeps
// on disk is never in memory at once.
func (d *DiskMocks) RangeRecordedBefore(t time.Time, visit func(m *models.Mock) bool) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fmt.Errorf("disk mocks: store closed")
	}
	if d.compact != nil && !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return err
		}
	}
	cut := t.UnixNano()
	var sel []diskEntry
	alreadySorted := false
	if d.compact != nil {
		var err error
		sel, alreadySorted, err = d.compact.entriesReqBefore(cut)
		d.mu.Unlock()
		if err != nil {
			return err
		}
	} else {
		if d.finalize && len(d.placed) == 0 {
			n := sort.Search(len(d.entries), func(i int) bool {
				return d.entries[i].reqTsNano > cut
			})
			if n > 0 {
				sel = append([]diskEntry(nil), d.entries[:n]...)
			}
			alreadySorted = true
		} else {
			for _, e := range d.entries {
				if e.reqTsNano <= cut {
					sel = append(sel, e)
				}
			}
		}
		d.mu.Unlock()
	}
	if !alreadySorted {
		sortRecorded(sel, entryRequest)
	}
	keep := d.keeper.Load()
	for _, e := range sel {
		m, err := d.recordedAt(e, keep)
		if err != nil {
			return err
		}
		if !visit(m) {
			return nil
		}
	}
	return nil
}

// StreamRecorded visits every mock in the store in recorded request-time order
// (tie-broken by store offset), decoding one mock at a time directly without
// caching into the learn RecordingKeeper. Each decoded mock is eligible for GC
// as soon as visit returns unless visit retains it.
func (d *DiskMocks) StreamRecorded(visit func(m *models.Mock) bool) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fmt.Errorf("disk mocks: store closed")
	}
	if d.compact != nil && !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return err
		}
	}
	if d.compact != nil && d.compact.segmented && !d.compact.anyAnswerPlaced {
		segCount := len(d.compact.segments)
		d.mu.Unlock()
		for s := 0; s < segCount; s++ {
			d.mu.Lock()
			if d.closed {
				d.mu.Unlock()
				return fmt.Errorf("disk mocks: store closed")
			}
			if !d.compact.segmented || s >= len(d.compact.segments) {
				d.mu.Unlock()
				return fmt.Errorf("disk mocks: index unsealed during stream")
			}
			seg, err := d.compact.loadSegment(s)
			if err != nil {
				d.mu.Unlock()
				return err
			}
			batch := make([]diskEntry, len(seg.entries))
			for i, ce := range seg.entries {
				batch[i] = d.compact.toDiskEntry(ce)
			}
			d.mu.Unlock()
			for _, e := range batch {
				d.recordedReads.Add(1)
				m, err := d.readAt(e)
				if err != nil {
					return err
				}
				if !visit(m) {
					return nil
				}
			}
		}
		return nil
	}
	var sel []diskEntry
	if d.compact != nil {
		var err error
		sel, err = d.compact.allEntries()
		d.mu.Unlock()
		if err != nil {
			return err
		}
	} else {
		sel = append([]diskEntry(nil), d.entries...)
		d.mu.Unlock()
	}
	sortRecorded(sel, entryRequest)
	for _, e := range sel {
		d.recordedReads.Add(1)
		m, err := d.readAt(e)
		if err != nil {
			return err
		}
		if !visit(m) {
			return nil
		}
	}
	return nil
}

// RecordingKeeper keeps a recording key names as decode reads it, for the
// learn step's reads of the set's recordings (learn.Tracker.KeepRecording):
// size is about the bytes the decoded recording holds. It hands each read a
// recording of its own, as decode does.
type RecordingKeeper func(key string, size int64, decode func() (*models.Mock, error)) (*models.Mock, error)

// SetRecordingKeeper has k keep the recordings RangeRecordedBefore, RangeKeys,
// and RangeKind decode, so repeated learn/pairing/diagnosis reads decode each
// mock once for the set where k has room, and at each read where it has none,
// as with no keeper (nil).
func (d *DiskMocks) SetRecordingKeeper(k RecordingKeeper) {
	if k == nil {
		d.keeper.Store(nil)
		return
	}
	d.keeper.Store(&k)
}

// RecordedReads is how many records recordedAt (RangeRecordedBefore,
// RangeKeys, RangeKind) and StreamRecorded have decoded from storage.
func (d *DiskMocks) RecordedReads() int64 { return d.recordedReads.Load() }

// diskStores numbers the agent's stores (DiskMocks.id).
var diskStores atomic.Uint64

// decodedOverhead is about the bytes a decoded recording holds past its
// record's: its struct, its spec's and the maps and slices they hold.
const decodedOverhead = 1 << 10

// recordedAt is e's recording as RangeRecordedBefore, RangeKeys, and RangeKind
// hand it: kept by keep where one is set (nil: decoded now). Its key names the
// store, how its onLoad was set when it was read, and e's record.
func (d *DiskMocks) recordedAt(e diskEntry, keep *RecordingKeeper) (*models.Mock, error) {
	decode := func() (*models.Mock, error) {
		d.recordedReads.Add(1)
		return d.readAt(e)
	}
	if keep == nil {
		return decode()
	}
	key := strconv.FormatUint(d.id, 10) + ":" + strconv.FormatUint(d.loadGen.Load(), 10) + ":" + strconv.FormatInt(e.off, 10)
	return (*keep)(key, 2*int64(e.length)+decodedOverhead, decode)
}

// LoadStatements returns the statement catalog: for each statement the mocks
// on disk record (models.StatementKey), the first one recorded, in recorded
// order. A client may prepare a statement at app start that its recordings hold
// only inside tests, which the startup band (LoadBefore) does not reach: the
// agent reads these once, when the set is stored, and seeds them on the proxy
// describe-only, so a parser can answer the prepare and never serves them.
func (d *DiskMocks) LoadStatements() ([]*models.Mock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	sel := make([]diskEntry, 0, len(d.statements))
	for _, e := range d.statements {
		sel = append(sel, e)
	}
	d.mu.Unlock()
	sortRecorded(sel, entryRequest)
	return d.decodeAll(sel)
}

// LoadDestinations returns, in recorded order, the first mock on disk of
// each recorded destination (destinationKey) and, under the proven switch, of
// each port the recording reached (reachedPortKey), each mock once: what the
// recording says of its destinations, bounded by how many it reached, for the
// proxy's destination rules to read before any of them is staged
// (Proxy.SeedRecordedDestinations).
func (d *DiskMocks) LoadDestinations() ([]*models.Mock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	sel := make([]diskEntry, 0, len(d.destinations))
	seen := make(map[int64]bool, len(d.destinations))
	for _, e := range d.destinations {
		// One mock may be the first of a destination and of a port.
		if !seen[e.off] {
			seen[e.off] = true
			sel = append(sel, e)
		}
	}
	d.mu.Unlock()
	sortRecorded(sel, entryRequest)
	return d.decodeAll(sel)
}

// LoadHTTP1Destinations returns, in recorded order, the first mock on disk of
// each recorded HTTP/1 destination (http1DestinationKey), each mock once, for
// the replay ALPN decision (Proxy.SeedRecordedHTTP1Destinations).
func (d *DiskMocks) LoadHTTP1Destinations() ([]*models.Mock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	sel := make([]diskEntry, 0, len(d.http1Destinations))
	seen := make(map[int64]bool, len(d.http1Destinations))
	for _, e := range d.http1Destinations {
		if !seen[e.off] {
			seen[e.off] = true
			sel = append(sel, e)
		}
	}
	d.mu.Unlock()
	sortRecorded(sel, entryRequest)
	return d.decodeAll(sel)
}

// LoadByNames returns mocks by name (mapping-based replay ignores the window).
func (d *DiskMocks) LoadByNames(names []string) ([]*models.Mock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact != nil && !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	sel := make([]diskEntry, 0, len(names))
	for _, n := range names {
		e, ok, err := d.findByNameLocked(n)
		if err != nil {
			d.mu.Unlock()
			return nil, err
		}
		if ok {
			sel = append(sel, e)
		}
	}
	d.mu.Unlock()
	return d.decodeAll(sel)
}

// RangeKeys calls visit, in recorded order (request time), with each on-disk
// mock of kind indexed under any of keys (models.RequestKeys), once each, until
// visit returns false: its name, and load, which decodes it. Only what visit
// loads is decoded, so a caller that filters by name first decodes none it
// passes over: what a miss's diagnosis under exact serving reads for a
// recording of a test not begun yet (MockManager.FindStagedNotOwnedByKeys's
// recording source).
func (d *DiskMocks) RangeKeys(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
	type candidate struct {
		name string
		e    diskEntry
	}
	var cs []candidate
	seen := map[string]bool{}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fmt.Errorf("disk mocks: store closed")
	}
	if d.compact != nil && !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return err
		}
	}
	if d.compact != nil {
		wantKindID, hasKind := d.compact.kindIDOf(kind)
		if hasKind && d.compact.keyIndex != nil {
			hasDup := d.compact.hasDupNames()
			for _, k := range keys {
				if k == "" {
					continue
				}
				idxs, err := d.compact.keyIndex.lookupGlobalIdxs(diskKey(kind, k), false)
				if err != nil {
					d.mu.Unlock()
					return err
				}
				for _, gIdx := range idxs {
					name, ce, de, err := d.compact.entryWithNameAt(int(gIdx))
					if err != nil {
						d.mu.Unlock()
						return err
					}
					if ce.kindID != wantKindID || seen[name] {
						continue
					}
					seen[name] = true
					if hasDup {
						latest, ok, err := d.findByNameLocked(name)
						if err != nil {
							d.mu.Unlock()
							return err
						}
						if !ok {
							continue
						}
						de = latest
					}
					cs = append(cs, candidate{name: name, e: de})
				}
			}
		}
	} else {
		for _, k := range keys {
			for _, name := range d.byKey[diskKey(kind, k)] {
				if seen[name] {
					continue
				}
				seen[name] = true
				e, ok, err := d.findByNameLocked(name)
				if err != nil {
					d.mu.Unlock()
					return err
				}
				if ok {
					cs = append(cs, candidate{name: name, e: e})
				}
			}
		}
	}
	d.mu.Unlock()
	slices.SortFunc(cs, func(a, b candidate) int { return recordedFirst(a.e, b.e, entryRequest) })
	keep := d.keeper.Load()
	for _, c := range cs {
		e := c.e
		if !visit(c.name, func() (*models.Mock, error) { return d.recordedAt(e, keep) }) {
			return nil
		}
	}
	return nil
}

// RangeKeysMeta visits lightweight metadata for each cold-cache-eligible
// on-disk mock of kind indexed under any of keys (models.RequestKeys), in
// key-index order (callers sort as needed), without decoding any mock body.
// Excluded recordings (protocol-phase, undelivered, message deliveries, async
// lanes) are skipped before visit. Each entry's Load decodes that single
// recording directly via readAt without caching decoded bodies in memory.
func (d *DiskMocks) RangeKeysMeta(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
	type candidate struct {
		name string
		key  string
		e    diskEntry
	}
	var cs []candidate
	var seen map[string]bool
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fmt.Errorf("disk mocks: store closed")
	}
	if d.compact != nil && !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return err
		}
	}
	if d.compact != nil {
		wantKindID, hasKind := d.compact.kindIDOf(kind)
		if hasKind && d.compact.keyIndex != nil {
			hasDup := d.compact.hasDupNames()
			needSeen := len(keys) > 1 || hasDup
			if needSeen {
				seen = map[string]bool{}
			}
			for _, k := range keys {
				if k == "" {
					continue
				}
				idxs, err := d.compact.keyIndex.lookupGlobalIdxs(diskKey(kind, k), false)
				if err != nil {
					d.mu.Unlock()
					return err
				}
				if cs == nil && len(idxs) > 0 {
					cs = make([]candidate, 0, len(idxs))
				}
				if !needSeen && len(idxs) > 1 {
					needSeen = true
					seen = make(map[string]bool, len(idxs))
				}
				for _, gIdx := range idxs {
					name, ce, de, err := d.compact.entryWithNameAt(int(gIdx))
					if err != nil {
						d.mu.Unlock()
						return err
					}
					if ce.kindID != wantKindID {
						continue
					}
					if needSeen {
						if seen[name] {
							continue
						}
						seen[name] = true
					}
					if hasDup {
						latest, ok, err := d.findByNameLocked(name)
						if err != nil {
							d.mu.Unlock()
							return err
						}
						if !ok {
							continue
						}
						de = latest
					}
					if de.coldExcluded {
						continue
					}
					cs = append(cs, candidate{name: name, key: k, e: de})
				}
			}
		}
	} else {
		seen = map[string]bool{}
		for _, k := range keys {
			if k == "" {
				continue
			}
			for _, name := range d.byKey[diskKey(kind, k)] {
				if seen[name] {
					continue
				}
				seen[name] = true
				if d.kindOf != nil {
					if k2, ok := d.kindOf[name]; ok && k2 != kind {
						continue
					}
				}
				e, ok, err := d.findByNameLocked(name)
				if err != nil {
					d.mu.Unlock()
					return err
				}
				if ok && !e.coldExcluded {
					cs = append(cs, candidate{name: name, key: k, e: e})
				}
			}
		}
	}
	d.mu.Unlock()
	for _, c := range cs {
		ref := diskColdEntryRef{d: d, e: c.e}
		var recAt time.Time
		if c.e.reqTsNano != 0 {
			recAt = time.Unix(0, c.e.reqTsNano).UTC()
		}
		entry := agent.ColdCacheEntry{
			Name:         c.name,
			RecordedAt:   recAt,
			Key:          c.key,
			ColdExcluded: false,
			Load:         ref.load,
		}
		if !visit(entry) {
			return nil
		}
	}
	return nil
}

type diskColdEntryRef struct {
	d *DiskMocks
	e diskEntry
}

func (r *diskColdEntryRef) load() (*models.Mock, error) {
	return r.d.readAt(r.e)
}

// diskListsKind reports whether the on-disk store lists kind's mocks by kind
// (Add, RangeKind). Record's full round pairs by kind under the proven switch:
// every replay under the switch keeps the index (a name per on-disk mock), so
// that one can. Without the switch it lists only the kinds whose parser holds
// a call while the set still holds an unserved recording of it
// (models.AnswerPlacedKind), which reads them by kind. The set as recorded
// (MockManager.RangeRecordedSet) tells a whole set only for a kind this
// names, so a kind the disk does not list is never told whole with its
// on-disk recordings missing.
func diskListsKind(kind models.Kind) bool {
	return provenswitch.ExactMatching() || models.AnswerPlacedKind(kind)
}

// RangeKind calls visit, in recorded order (request time), with each on-disk
// mock of kind, once each, until visit returns false: its name, and load,
// which decodes it. Only what visit loads is decoded. What record's full
// round's pairing reads of the recordings of a test not begun yet
// (MockManager.PairingCandidates's source), and a parser of the staged set
// as recorded (MockManager.RangeRecordedSet).
func (d *DiskMocks) RangeKind(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fmt.Errorf("disk mocks: store closed")
	}
	if d.compact != nil && !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return err
		}
	}
	if cached, ok := d.kindCache[kind]; ok {
		d.mu.Unlock()
		keep := d.keeper.Load()
		for _, c := range cached {
			e := c.e
			if !visit(c.name, func() (*models.Mock, error) { return d.recordedAt(e, keep) }) {
				return nil
			}
		}
		return nil
	}
	cacheGen := d.kindCacheGen
	var cs []kindCandidate
	if d.compact != nil {
		if wantKindID, ok := d.compact.kindIDOf(kind); ok && d.compact.kindCounts[kind] > 0 {
			err := d.compact.rangeKindWithMeta(wantKindID, func(name string, _ compactEntry, de diskEntry) bool {
				cs = append(cs, kindCandidate{name: name, e: de})
				return true
			})
			if err != nil {
				d.mu.Unlock()
				return err
			}
		}
	} else {
		names := d.byKind[kind]
		cs = make([]kindCandidate, 0, len(names))
		seen := make(map[string]bool, len(names))
		for _, name := range names {
			if seen[name] || d.kindOf[name] != kind {
				continue
			}
			seen[name] = true
			e, ok, err := d.findByNameLocked(name)
			if err != nil {
				d.mu.Unlock()
				return err
			}
			if ok {
				cs = append(cs, kindCandidate{name: name, e: e})
			}
		}
	}
	d.mu.Unlock()
	slices.SortFunc(cs, func(a, b kindCandidate) int { return recordedFirst(a.e, b.e, entryRequest) })
	var estBytes int64
	for _, c := range cs {
		estBytes += int64(len(c.name)) + 96
	}
	if estBytes <= maxKindCacheBytes {
		d.mu.Lock()
		if !d.closed && d.kindCacheGen == cacheGen && d.kindCacheBytes+estBytes <= maxKindCacheBytes {
			if d.kindCache == nil {
				d.kindCache = make(map[models.Kind][]kindCandidate, 4)
			}
			if _, exists := d.kindCache[kind]; !exists {
				d.kindCache[kind] = cs
				d.kindCacheBytes += estBytes
			}
		}
		d.mu.Unlock()
	}
	keep := d.keeper.Load()
	for _, c := range cs {
		e := c.e
		if !visit(c.name, func() (*models.Mock, error) { return d.recordedAt(e, keep) }) {
			return nil
		}
	}
	return nil
}

// RangeAll calls visit with every on-disk mock across ALL kinds, once each by
// name, until visit returns false: its name, and load, which decodes it on
// demand. Unlike RangeKind, RangeAll does not filter by kind or diskListsKind,
// so set-wide origin indexing observes every parser's on-disk recordings.
func (d *DiskMocks) RangeAll(visit func(name string, load func() (*models.Mock, error)) bool) error {
	type candidate struct {
		name string
		e    diskEntry
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fmt.Errorf("disk mocks: store closed")
	}
	if d.compact != nil && !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return err
		}
	}
	var cs []candidate
	if d.compact != nil {
		err := d.compact.rangeAllEntries(func(name string, de diskEntry) bool {
			cs = append(cs, candidate{name: name, e: de})
			return true
		})
		if err != nil {
			d.mu.Unlock()
			return err
		}
	} else {
		// Emit every named mock once (using byName's latest entry) plus every
		// truly unnamed entry (tracked explicitly in unnamedEntries so
		// superseded duplicates of named mocks can never leak out).
		cs = make([]candidate, 0, len(d.byName)+len(d.unnamedEntries))
		for name, e := range d.byName {
			if name == "" {
				continue
			}
			cs = append(cs, candidate{name: name, e: e})
		}
		for _, e := range d.unnamedEntries {
			cs = append(cs, candidate{name: fmt.Sprintf("__disk_%d", e.off), e: e})
		}
	}
	d.mu.Unlock()
	for _, c := range cs {
		e := c.e
		if !visit(c.name, func() (*models.Mock, error) { return d.readAt(e) }) {
			return nil
		}
	}
	return nil
}

// RangeTimes calls visit with every mock on disk, each once, in no order:
// its name, its place (models.PlaceOf, as Add computed it; the zero time for
// a mock with none, which bounds nothing), whether it is
// protocol-phase (models.Mock.IsProtocolPhase) and its clock
// (models.Origin.Clock, "" for none; both told under the proven switch
// only, the only one the teardown bound reads them under), until visit
// returns false. Nothing is decoded: the places are the store's own, kept
// as each mock was added. It
// is what bounds a set's teardown under keploy mock replay
// (MockManager.SetRecordingTimes): the latest recording of the set's tests,
// which the staging does not read. visit runs under the store's lock, so it
// must not call the store.
func (d *DiskMocks) RangeTimes(visit func(name string, place time.Time, protocolPhase bool, clock string) bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return fmt.Errorf("disk mocks: store closed")
	}
	if d.compact != nil {
		if !d.finalize {
			if err := d.finalizeLocked(); err != nil {
				return err
			}
		}
		return d.compact.rangeNamesWithMeta(func(name string, ce compactEntry, e diskEntry) bool {
			clock := ""
			if ce.flags&compactFlagHasClock != 0 && int(ce.clockID) < len(d.clocks) {
				clock = d.clocks[ce.clockID]
			}
			var place time.Time
			if e.placeTsNano != 0 {
				place = time.Unix(0, e.placeTsNano)
			}
			return visit(name, place, ce.flags&compactFlagProtocolPhase != 0, clock)
		})
	}
	emit := func(name string, e diskEntry) bool {
		clock := ""
		if i, ok := d.clockOf[name]; ok {
			clock = d.clocks[i]
		}
		var place time.Time
		if e.placeTsNano != 0 {
			place = time.Unix(0, e.placeTsNano)
		}
		return visit(name, place, d.phase[name], clock)
	}
	for name, e := range d.byName {
		if !emit(name, e) {
			return nil
		}
	}
	return nil
}

// internClockLocked interns clock into d.clocks and returns its uint16 ID.
// Returns (0, false) for an empty clock or past math.MaxUint16 clocks (fail
// closed: read as on no clock, matching noteClockLocked). Caller holds d.mu.
func (d *DiskMocks) internClockLocked(clock string) (uint16, bool) {
	if clock == "" {
		return 0, false
	}
	for j, c := range d.clocks {
		if c == clock {
			return uint16(j), true
		}
	}
	if len(d.clocks) > math.MaxUint16 {
		return 0, false
	}
	id := uint16(len(d.clocks))
	d.clocks = append(d.clocks, clock)
	return id, true
}

// placeNano is place (models.PlaceOf) in Unix nanoseconds as the store keeps
// it: 0 for the zero place of a mock with no request time, which RangeTimes
// tells as the zero time, not the zero time's UnixNano, which overflows to a
// time in 1754 that it told as a place. Like that time, 0 sorts before every
// recorded place.
func placeNano(place time.Time) int64 {
	if place.IsZero() {
		return 0
	}
	return place.UnixNano()
}

// noteClockLocked notes name's clock for RangeTimes, "" for none: a mock
// added again under its name takes its latest clock. The store's lock is
// held.
func (d *DiskMocks) noteClockLocked(name, clock string) {
	if clock == "" {
		delete(d.clockOf, name)
		return
	}
	i := -1
	for j, c := range d.clocks {
		if c == clock {
			i = j
			break
		}
	}
	if i < 0 {
		if len(d.clocks) > math.MaxUint16 {
			// Never in practice (a record run names one clock); past it a
			// mock reads as on no clock, which bounds every one: fail closed.
			delete(d.clockOf, name)
			return
		}
		i = len(d.clocks)
		d.clocks = append(d.clocks, clock)
	}
	if d.clockOf == nil {
		d.clockOf = make(map[string]uint16)
	}
	d.clockOf[name] = uint16(i)
}

// diskKey is the byKey index of kind and request key.
func diskKey(kind models.Kind, key string) string { return string(kind) + "\x00" + key }

// LoadAll returns every on-disk mock (lax mode needs the full per-test set).
func (d *DiskMocks) LoadAll() ([]*models.Mock, error) {
	d.loadAllCalls.Add(1)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	var sel []diskEntry
	if d.compact != nil {
		if !d.finalize {
			if err := d.finalizeLocked(); err != nil {
				d.mu.Unlock()
				return nil, err
			}
		}
		var err error
		sel, err = d.compact.allEntries()
		d.mu.Unlock()
		if err != nil {
			return nil, err
		}
	} else {
		sel = append([]diskEntry(nil), d.entries...)
		d.mu.Unlock()
	}
	return d.decodeAll(sel)
}

func (d *DiskMocks) decodeAll(sel []diskEntry) ([]*models.Mock, error) {
	out := make([]*models.Mock, 0, len(sel))
	for _, e := range sel {
		m, err := d.readAt(e)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// EarliestReqTs returns the earliest non-zero on-disk request timestamp (zero
// if empty or if every entry is untimed); folded into the replay freeze anchor
// since boot mocks often live on disk.
func (d *DiskMocks) EarliestReqTs() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.compact != nil {
		if !d.compact.hasEarliestReq {
			return time.Time{}
		}
		return time.Unix(0, d.compact.earliestReqNano)
	}
	// entries are sorted by place once finalized, and a mock placed at its
	// answer may be the earliest asked: the minimum is read either way,
	// skipping untimed entries (reqTsNano == 0).
	var min int64
	found := false
	for _, e := range d.entries {
		if e.reqTsNano == 0 {
			continue
		}
		if !found || e.reqTsNano < min {
			min = e.reqTsNano
			found = true
		}
	}
	if !found {
		return time.Time{}
	}
	return time.Unix(0, min)
}

// Len returns the on-disk mock count (diagnostics/tests).
func (d *DiskMocks) Len() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.entryCountLocked()
}

// SpilledResponses returns how many on-disk mocks keep their response apart
// (EligibleForResponseSpill or SpillResponseInPlace), to be loaded only when
// served (diagnostics/tests).
func (d *DiskMocks) SpilledResponses() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.compact != nil {
		return d.compact.spilledCount + d.inPlaceSpilled
	}
	n := d.inPlaceSpilled
	for _, e := range d.entries {
		if e.respOff >= 0 {
			n++
		}
	}
	return n
}

// SetIndexBudget enables the pointer-free compact disk index bounded to
// budget bytes (B/2), spilling sorted time segments to disk if needed.
// Must be called before Add.
func (d *DiskMocks) SetIndexBudget(budget int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if budget <= 0 || len(d.entries) > 0 || (d.compact != nil && d.compact.totalCount > 0) {
		return
	}
	d.byName = nil
	d.compact = newCompactDiskIndex(budget)
	d.compact.sortByReqTime = d.sortByReqTime
}

// SetSortByReqTime configures the store's canonical order to (reqTsNano, off)
// instead of (placeTsNano, off), matching filterConfigMocksMappingMode's exact
// sort order for Pass-2 unfiltered windowing. Must be called before Add.
func (d *DiskMocks) SetSortByReqTime() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.entries) > 0 || (d.compact != nil && d.compact.totalCount > 0) {
		return
	}
	d.sortByReqTime = true
	if d.compact != nil {
		d.compact.sortByReqTime = true
	}
}

// SetWindowKeyExtractor registers an optional per-mock extractor that populates
// window backstop keys, pinned flags, and protocol mini-flags inside the
// compact disk index at Add time, and initializes registered per-kind ingest
// accumulators. Must be called before Add.
func (d *DiskMocks) SetWindowKeyExtractor(fn WindowKeyExtractor) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.entries) > 0 || (d.compact != nil && d.compact.totalCount > 0) {
		return
	}
	d.windowKeyExtractor = fn
	if fn != nil {
		d.ingestAccs = integrations.NewWindowIngestAccumulators()
	} else {
		d.ingestAccs = nil
	}
}

// MaxFullSortOrder returns max(int64(N), max pre-set SortOrder across all
// ingested mocks), used to advance pkg.UpdateSortCounterIfHigher across the
// entire pool at windowed staging.
func (d *DiskMocks) MaxFullSortOrder() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := int64(d.entryCountLocked())
	if d.maxPreSetSortOrder > n {
		return d.maxPreSetSortOrder
	}
	return n
}

// bootEpochSnapshot returns an immutable snapshot of the store's positive
// recorded boot epochs and their earliest request timestamps (nil when no
// recording carries boot_epoch > 0). Shares d.bootEpochs directly with zero
// cloning; any subsequent Add copies on write.
func (d *DiskMocks) bootEpochSnapshot() *bootEpochIndex {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.bootEpochs == nil {
		return nil
	}
	d.bootEpochsShared = true
	return d.bootEpochs
}

// StatedKinds returns a copy of all kinds that had at least one mock with
// StatesLifetime() == true ingested into this store.
func (d *DiskMocks) StatedKinds() map[models.Kind]bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.statedKinds) == 0 {
		return nil
	}
	out := make(map[models.Kind]bool, len(d.statedKinds))
	for k, v := range d.statedKinds {
		out[k] = v
	}
	return out
}

// GlobalPoolMeta returns the finalized result of the WindowIngestAccumulator
// registered for kind, or nil if none was registered.
func (d *DiskMocks) GlobalPoolMeta(kind models.Kind) any {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ingestAccs == nil {
		return nil
	}
	acc := d.ingestAccs[kind]
	if acc == nil {
		return nil
	}
	return acc.Result()
}

// FindGlobalIdxRangeByReqTs returns the half-open canonical index range
// [loIdx, hiIdx) of entries whose reqTsNano falls in [loNano, hiNano].
// Requires SetIndexBudget + SetSortByReqTime.
func (d *DiskMocks) FindGlobalIdxRangeByReqTs(loNano, hiNano int64) (int, int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return 0, 0, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil {
		return 0, 0, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			return 0, 0, err
		}
	}
	return d.compact.findGlobalIdxRangeByReqTs(loNano, hiNano)
}

func (d *DiskMocks) decodeIndexed(sel []indexedDiskEntry) ([]IndexedMock, error) {
	if len(sel) == 0 {
		return nil, nil
	}
	out := make([]IndexedMock, 0, len(sel))
	for _, ie := range sel {
		m, err := d.readAt(ie.de)
		if err != nil {
			return nil, err
		}
		out = append(out, IndexedMock{GlobalIdx: ie.globalIdx, Mock: m})
	}
	return out, nil
}

// LoadPinnedWithIdx decodes every mock marked pinned by WindowKeyExtractor in
// canonical sorted order along with its exact globalIdx.
func (d *DiskMocks) LoadPinnedWithIdx() ([]IndexedMock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil {
		d.mu.Unlock()
		return nil, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	sel, err := d.compact.pinnedEntriesWithIdx()
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return d.decodeIndexed(sel)
}

// LoadKindWithIdx decodes every mock of kind in canonical sorted order along
// with its exact globalIdx.
func (d *DiskMocks) LoadKindWithIdx(kind models.Kind) ([]IndexedMock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil {
		d.mu.Unlock()
		return nil, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	sel, err := d.compact.kindEntriesWithIdx(kind)
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return d.decodeIndexed(sel)
}

// LoadGlobalRangeWithIdx decodes entries in [startIdx, endIdx) in canonical
// sorted order along with each entry's exact globalIdx.
func (d *DiskMocks) LoadGlobalRangeWithIdx(startIdx, endIdx int) ([]IndexedMock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil {
		d.mu.Unlock()
		return nil, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	sel, err := d.compact.globalRangeEntriesWithIdx(startIdx, endIdx)
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return d.decodeIndexed(sel)
}

// LoadGlobalIdxsWithIdx decodes the entries at idxs along with each entry's
// exact globalIdx.
func (d *DiskMocks) LoadGlobalIdxsWithIdx(idxs []uint32) ([]IndexedMock, error) {
	if len(idxs) == 0 {
		return nil, nil
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil {
		d.mu.Unlock()
		return nil, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	sel, err := d.compact.globalIdxsEntriesWithIdx(idxs)
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return d.decodeIndexed(sel)
}

// LoadNamesWithIdx decodes every named mock present in the store in canonical
// globalIdx order along with its exact globalIdx.
func (d *DiskMocks) LoadNamesWithIdx(names map[string]bool) ([]IndexedMock, error) {
	if len(names) == 0 {
		return nil, nil
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil {
		d.mu.Unlock()
		return nil, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	sel := make([]indexedDiskEntry, 0, len(names))
	for name, ok := range names {
		if !ok {
			continue
		}
		ie, found, err := d.compact.findByNameWithIdx(name)
		if err != nil {
			d.mu.Unlock()
			return nil, err
		}
		if found {
			sel = append(sel, ie)
		}
	}
	d.mu.Unlock()
	slices.SortFunc(sel, func(a, b indexedDiskEntry) int {
		return cmp.Compare(a.globalIdx, b.globalIdx)
	})
	return d.decodeIndexed(sel)
}

// LookupWindowKeyGlobalIdxs returns the sorted canonical globalIdxs indexed
// under a window backstop key.
func (d *DiskMocks) LookupWindowKeyGlobalIdxs(key string) ([]uint32, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil || d.compact.keyIndex == nil {
		return nil, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			return nil, err
		}
	}
	return d.compact.keyIndex.lookupGlobalIdxs(key, true)
}

// LookupRequestKeyGlobalIdxs returns the deduplicated sorted canonical
// globalIdxs indexed under any of keys for kind (models.RequestKeys).
func (d *DiskMocks) LookupRequestKeyGlobalIdxs(kind models.Kind, keys []string) ([]uint32, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil || d.compact.keyIndex == nil {
		return nil, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			return nil, err
		}
	}
	var merged []uint32
	for _, k := range keys {
		if k == "" {
			continue
		}
		idxs, err := d.compact.keyIndex.lookupGlobalIdxs(diskKey(kind, k), false)
		if err != nil {
			return nil, err
		}
		merged = append(merged, idxs...)
	}
	if len(merged) <= 1 {
		return merged, nil
	}
	slices.Sort(merged)
	return slices.Compact(merged), nil
}

// ReadOffHeapChunk returns up to chunkSize finalized entry metadata rows
// starting at startIdx in canonical order without decoding any mocks.
func (d *DiskMocks) ReadOffHeapChunk(startIdx, chunkSize int) ([]OffHeapEntryMeta, error) {
	if chunkSize <= 0 {
		chunkSize = 256
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil {
		return nil, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			return nil, err
		}
	}
	total := d.compact.totalCount
	if startIdx < 0 {
		startIdx = 0
	}
	if startIdx >= total {
		return nil, nil
	}
	endIdx := startIdx + chunkSize
	if endIdx > total {
		endIdx = total
	}
	sel, err := d.compact.globalRangeEntriesWithIdx(startIdx, endIdx)
	if err != nil {
		return nil, err
	}
	out := make([]OffHeapEntryMeta, 0, len(sel))
	for _, ie := range sel {
		var kind models.Kind
		if int(ie.ce.kindID) < len(d.compact.kinds) {
			kind = d.compact.kinds[ie.ce.kindID]
		}
		out = append(out, OffHeapEntryMeta{
			GlobalIdx:       ie.globalIdx,
			Name:            ie.name,
			Kind:            kind,
			ReqTsNano:       ie.ce.reqTsNano,
			PreSetSortOrder: d.compact.preSetSortOrders[ie.de.off],
			OrigLifetime:    ie.ce.origLifetime(),
			de:              ie.de,
		})
	}
	return out, nil
}

// DecodeOffHeapMeta decodes the mock identified by meta without holding d.mu.
func (d *DiskMocks) DecodeOffHeapMeta(meta OffHeapEntryMeta) (*models.Mock, error) {
	return d.readAt(meta.de)
}

// LookupEntryMetaAt returns the metadata for globalIdx without decoding the mock.
func (d *DiskMocks) LookupEntryMetaAt(globalIdx int) (OffHeapEntryMeta, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return OffHeapEntryMeta{}, false, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil {
		return OffHeapEntryMeta{}, false, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			return OffHeapEntryMeta{}, false, err
		}
	}
	if globalIdx < 0 || globalIdx >= d.compact.totalCount {
		return OffHeapEntryMeta{}, false, nil
	}
	name, ce, de, err := d.compact.entryWithNameAt(globalIdx)
	if err != nil {
		return OffHeapEntryMeta{}, false, err
	}
	var kind models.Kind
	if int(ce.kindID) < len(d.compact.kinds) {
		kind = d.compact.kinds[ce.kindID]
	}
	return OffHeapEntryMeta{
		GlobalIdx:       globalIdx,
		Name:            name,
		Kind:            kind,
		ReqTsNano:       ce.reqTsNano,
		PreSetSortOrder: d.compact.preSetSortOrders[de.off],
		OrigLifetime:    ce.origLifetime(),
		de:              de,
	}, true, nil
}

// SortedPreSetMeta returns metadata for all entries carrying a non-zero
// pre-set TestModeInfo.SortOrder, sorted in exact tree order
// ({PreSetSortOrder, GlobalIdx}), together with the set of their globalIdxs.
// Returns (nil, nil, nil) in O(1) when no entry carries a pre-set SortOrder.
func (d *DiskMocks) SortedPreSetMeta() ([]OffHeapEntryMeta, map[uint32]struct{}, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.compact == nil || len(d.compact.preSetSortOrders) == 0 {
		return nil, nil, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			return nil, nil, err
		}
	}
	want := len(d.compact.preSetSortOrders)
	out := make([]OffHeapEntryMeta, 0, want)
	idxSet := make(map[uint32]struct{}, want)
	for pos := 0; pos < d.compact.totalCount && len(out) < want; pos += 512 {
		end := pos + 512
		if end > d.compact.totalCount {
			end = d.compact.totalCount
		}
		items, err := d.compact.globalRangeEntriesWithIdx(pos, end)
		if err != nil {
			return nil, nil, err
		}
		if len(items) == 0 {
			break
		}
		for _, ie := range items {
			ps, ok := d.compact.preSetSortOrders[ie.de.off]
			if !ok || ps == 0 {
				continue
			}
			var kind models.Kind
			if int(ie.ce.kindID) < len(d.compact.kinds) {
				kind = d.compact.kinds[ie.ce.kindID]
			}
			out = append(out, OffHeapEntryMeta{
				GlobalIdx:       ie.globalIdx,
				Name:            ie.name,
				Kind:            kind,
				ReqTsNano:       ie.ce.reqTsNano,
				PreSetSortOrder: ps,
				OrigLifetime:    ie.ce.origLifetime(),
				de:              ie.de,
			})
			idxSet[uint32(ie.globalIdx)] = struct{}{}
		}
	}
	slices.SortFunc(out, func(a, b OffHeapEntryMeta) int {
		if a.PreSetSortOrder != b.PreSetSortOrder {
			if a.PreSetSortOrder < b.PreSetSortOrder {
				return -1
			}
			return 1
		}
		return a.GlobalIdx - b.GlobalIdx
	})
	return out, idxSet, nil
}

// WindowKeySummary returns the exact count and canonical [min, max] globalIdx
// bounds for a window backstop key in O(log bucket) time without decoding any
// mocks. Requires SetIndexBudget.
func (d *DiskMocks) WindowKeySummary(key string) (KeyCohortSummary, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return KeyCohortSummary{}, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil || d.compact.keyIndex == nil {
		return KeyCohortSummary{}, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			return KeyCohortSummary{}, err
		}
	}
	return d.compact.keyIndex.summary(key, true)
}

// LoadWindowKeyMocks decodes all mocks indexed under a window backstop key in
// canonical sorted order. Requires SetIndexBudget.
func (d *DiskMocks) LoadWindowKeyMocks(key string) ([]*models.Mock, error) {
	var out []*models.Mock
	err := d.StreamWindowKeyMocks(key, 4096, func(chunk []*models.Mock) bool {
		out = append(out, chunk...)
		return true
	})
	return out, err
}

// StreamWindowKeyMocks decodes mocks indexed under a window backstop key in
// bounded chunks of up to chunkSize in canonical sorted order, keeping heap
// bounded even for giant skewed cohorts. Stops early when visit returns false.
func (d *DiskMocks) StreamWindowKeyMocks(key string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	if chunkSize <= 0 {
		chunkSize = 4096
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil || d.compact.keyIndex == nil {
		d.mu.Unlock()
		return nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return err
		}
	}
	var allEntries []diskEntry
	var streamErr error
	// Collect globalIdx chunks under lock, decode each chunk outside lock.
	idxs, err := d.compact.keyIndex.lookupGlobalIdxs(key, true)
	if err != nil {
		d.mu.Unlock()
		return err
	}
	d.mu.Unlock()
	if len(idxs) == 0 {
		return nil
	}
	for pos := 0; pos < len(idxs); pos += chunkSize {
		end := pos + chunkSize
		if end > len(idxs) {
			end = len(idxs)
		}
		d.mu.Lock()
		if d.closed {
			d.mu.Unlock()
			return fmt.Errorf("disk mocks: store closed")
		}
		allEntries = allEntries[:0]
		for _, gIdx := range idxs[pos:end] {
			de, eErr := d.compact.entryAt(int(gIdx))
			if eErr != nil {
				streamErr = eErr
				break
			}
			allEntries = append(allEntries, de)
		}
		d.mu.Unlock()
		if streamErr != nil {
			return streamErr
		}
		chunk := make([]*models.Mock, 0, len(allEntries))
		for _, de := range allEntries {
			m, rErr := d.readAt(de)
			if rErr != nil {
				return rErr
			}
			chunk = append(chunk, m)
		}
		if !visit(chunk) {
			return nil
		}
	}
	return nil
}

// LoadPinnedMocks decodes every mock marked pinned by WindowKeyExtractor at Add
// time, in canonical sorted order.
func (d *DiskMocks) LoadPinnedMocks() ([]*models.Mock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil {
		d.mu.Unlock()
		return nil, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	var sel []diskEntry
	err := d.compact.rangeNamesWithMeta(func(_ string, ce compactEntry, de diskEntry) bool {
		if ce.flags&compactFlagPinned != 0 {
			sel = append(sel, de)
		}
		return true
	})
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	slices.SortFunc(sel, func(a, b diskEntry) int {
		if c := cmp.Compare(a.placeTsNano, b.placeTsNano); c != 0 {
			return c
		}
		return cmp.Compare(a.off, b.off)
	})
	out := make([]*models.Mock, 0, len(sel))
	for _, de := range sel {
		m, rErr := d.readAt(de)
		if rErr != nil {
			return nil, rErr
		}
		out = append(out, m)
	}
	return out, nil
}

// LoadGlobalRange decodes finalized entries in [startIdx, endIdx) (clamped to
// [0, Len())) in canonical sorted order, used to load contiguous time-local
// sections without scanning outside the section.
func (d *DiskMocks) LoadGlobalRange(startIdx, endIdx int) ([]*models.Mock, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact != nil && !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	total := d.entryCountLocked()
	if startIdx < 0 {
		startIdx = 0
	}
	if endIdx > total {
		endIdx = total
	}
	if startIdx >= endIdx {
		d.mu.Unlock()
		return nil, nil
	}
	sel := make([]diskEntry, 0, endIdx-startIdx)
	for i := startIdx; i < endIdx; i++ {
		de, err := d.entryAtLocked(i)
		if err != nil {
			d.mu.Unlock()
			return nil, err
		}
		sel = append(sel, de)
	}
	d.mu.Unlock()
	out := make([]*models.Mock, 0, len(sel))
	for _, de := range sel {
		m, err := d.readAt(de)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// IndexBytes returns the honest approximate RAM bytes currently held by this
// store's in-memory index structures (entries, name index, cached segments,
// key/kind/phase/clock auxiliary maps).
func (d *DiskMocks) IndexBytes() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	aux := d.byKeyBytes +
		d.kindCacheBytes +
		int64(len(d.kindOf))*64 +
		int64(len(d.phase))*48 +
		int64(len(d.clockOf))*48
	if d.compact != nil {
		return d.compact.ramBytes() + aux
	}
	// Legacy uncompacted estimate: 72 B/entry + ~140 B/byName entry.
	return int64(len(d.entries))*72 + int64(len(d.byName))*140 + aux
}

// CompactIndexBytes returns only the RAM bytes held by the compact time+name
// index (excluding PROVEN-only auxiliary maps such as byKey/byKind/phase/clock).
func (d *DiskMocks) CompactIndexBytes() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.compact != nil {
		return d.compact.ramBytes()
	}
	return int64(len(d.entries))*72 + int64(len(d.byName))*140
}

// IndexSegmented reports whether the compact disk index has spilled sorted time
// segments to its companion temp file to stay within its index budget.
func (d *DiskMocks) IndexSegmented() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.compact != nil && d.compact.segmented
}

// EstimatedDecodedBytes estimates the Go heap footprint if every stored mock in
// this store were decoded simultaneously, using the measured ~3 KB/mock and
// 4.5x encoded-bytes ratio (never encoded bytes alone).
func (d *DiskMocks) EstimatedDecodedBytes() int64 {
	n := int64(d.Len())
	if n == 0 {
		return 0
	}
	byRatio := (d.totalRecordBytes.Load() * 9) / 2
	byCount := n * 3072
	if byRatio > byCount {
		return byRatio
	}
	return byCount
}

// DiskLoads returns the cumulative number of individual mock decodes from this
// store (diagnostics/observability).
func (d *DiskMocks) DiskLoads() int64 { return d.diskLoads.Load() }

// CountByKind returns the number of mocks of kind stored in this DiskMocks
// (available when compact index is active; 0 otherwise).
func (d *DiskMocks) CountByKind(kind models.Kind) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.compact != nil {
		return d.compact.kindCounts[kind]
	}
	return 0
}

// ShrinkCaches drops optional in-memory caches (startup band cache and
// segmented index LRU) under memory pressure fail-safe.
func (d *DiskMocks) ShrinkCaches() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.beforeCache = beforeBandCache{}
	d.kindCache = nil
	d.kindCacheBytes = 0
	d.kindCacheGen++
	if d.compact != nil {
		d.compact.shrinkCache()
	}
}

func (d *DiskMocks) entryCountLocked() int {
	if d.compact != nil {
		return d.compact.totalCount
	}
	return len(d.entries)
}

func (d *DiskMocks) entryAtLocked(idx int) (diskEntry, error) {
	if d.compact != nil {
		return d.compact.entryAt(idx)
	}
	return d.entries[idx], nil
}

func (d *DiskMocks) findByNameLocked(name string) (diskEntry, bool, error) {
	if d.compact != nil {
		return d.compact.findByName(name)
	}
	e, ok := d.byName[name]
	return e, ok, nil
}

// DiskBytes returns total bytes written to the file (diagnostics/tests).
func (d *DiskMocks) DiskBytes() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.offset - d.memEnd
}

// ResidentBytes returns the bytes of records kept in memory, at most the
// store's budget (diagnostics/tests).
func (d *DiskMocks) ResidentBytes() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.memEnd
}

// Close closes and removes the temp file. Idempotent; later ops then fail.
func (d *DiskMocks) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	d.mem = nil
	d.fileBuf = nil
	d.pendingSpills = nil
	d.beforeCache = beforeBandCache{}
	d.kindCache = nil
	d.kindCacheBytes = 0
	d.kindCacheGen++
	if d.compact != nil {
		d.compact.close()
	}
	var firstErr error
	if d.f != nil {
		if err := d.f.Close(); err != nil {
			firstErr = err
		}
		if err := removeIfNamed(d.path); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func removeIfNamed(path string) error {
	if path == "" {
		return nil
	}
	return os.Remove(path)
}
