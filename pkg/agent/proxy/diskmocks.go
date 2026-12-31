package proxy

import (
	"bytes"
	"cmp"
	"encoding/gob"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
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
	// keeper keeps the recordings RangeRecordedBefore (learn step), RangeKeys
	// (keyed reads), and small whole-kind/whole-set walks (estimated decoded
	// size <= maxWholeWalkKeeperBytes, all-or-nothing) decode
	// (SetRecordingKeeper); nil: each is decoded at each read. Larger whole-kind
	// or whole-set walks bypass keeper so scans never fill the learn tier.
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
	// (residentBudgetBytes); the first records up to it stay there, packed
	// contiguously in mem [0..memEnd), and once one does not fit, it and every
	// record after it go to the file, at their offset less memEnd. If a temp
	// file write fails (e.g. full /tmp), the store fails open into memory
	// (tailInMem=true) inside fileBuf up to fallbackCap total resident bytes.
	budget      int64
	fallbackCap int64
	mem         []byte
	memEnd      int64
	fileBuf     []byte // buffered disk writes [fileBufOff..offset-memEnd); holds in-mem tail when tailInMem is true
	fileBufOff  int64  // file offset corresponding to fileBuf[0]
	tailInMem   bool   // latched true on first disk write error within fallbackCap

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
	decodedAnswerBytes atomic.Int64

	// kindCache holds sorted (name, diskEntry) lists per models.Kind for
	// RangeKind so repeated pairing/miss lookups on large stores do not
	// rescan and re-sort all entries on every call (bounded by
	// maxKindCacheBytes; cleared on Add, ShrinkCaches, and Close).
	kindCache      map[models.Kind][]kindCandidate
	kindCacheBytes int64
	kindCacheGen   uint64
	cacheGen       atomic.Uint64
	keyCache       diskKeyIndexCache
	decodedCache   diskDecodedCache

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
	GlobalIdx         int
	Name              string
	Kind              models.Kind
	ReqTsNano         int64
	ResTsNano         int64
	PlaceTsNano       int64
	PreSetSortOrder   int64
	OrigLifetime      models.Lifetime
	Pinned            bool
	ReqKeyPinned      bool
	ProtocolPhase     bool
	StartupDeclarable bool
	AppStartExempt    bool
	BgScope           bool
	de                diskEntry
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
	name          string
	e             diskEntry
	origPerTest   bool
	protocolPhase bool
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
	// startupDeclarable records models.StartupDeclarable(m) at DiskMocks.Add time.
	startupDeclarable bool
	// appStartExempt records whether m is exempt from app-start later-pause
	// hiding (OpenAtStop, data-free SQS ack, StagedAtStaging, or CarryOver).
	appStartExempt bool
	// bgScope records whether m.Spec.Metadata["scope"] is "startup" or "worker".
	bgScope bool
	// reqKeyPinned records whether m must stay pinned on ExactPoolWindow even
	// for kinds using models.RegisterRequestKeys (universally pinned or keyless).
	reqKeyPinned bool
}

// responseSpillMinBytes: only answers at least this big are kept apart from
// their mock (an HTTP body, or the Mongo responses as encoded); smaller ones
// stay inline, decoded with the mock, as reading one apart on each serve costs
// more than it saves.
const responseSpillMinBytes = 8 * 1024

// residentBudgetBytes is how many bytes of encoded records a store keeps in
// memory before streaming the rest to its unlinked temp file (which stays hot
// in the OS page cache without pinning Go heap or inflating GC targets).
const residentBudgetBytes = 512 << 10

// defaultDiskFallbackCapBytes bounds how many total resident encoded bytes
// (mem + in-memory tail) a store may hold when the temp file cannot accept
// writes (e.g. a full /tmp), preserving prior in-memory replay behavior.
const defaultDiskFallbackCapBytes = 64 << 20

// diskWriteFilterFn is a test-only seam (nil in production) allowing cross-
// package upload tests to simulate temp-file write failures cleanly under -race.
var diskWriteFilterFn atomic.Pointer[func(off int64, n int) error]

// SetDiskMocksWriteFilterForTesting installs a temporary filter invoked before
// DiskMocks temp-file WriteAt calls and returns a restore function.
func SetDiskMocksWriteFilterForTesting(fn func(off int64, n int) error) func() {
	var ptr *func(off int64, n int) error
	if fn != nil {
		f := fn
		ptr = &f
	}
	prev := diskWriteFilterFn.Swap(ptr)
	return func() {
		diskWriteFilterFn.Store(prev)
	}
}

// spilledResponse is the elided response payload, stored apart from the mock so
// scans and the resident window hold only matchers. Exactly one field is set.
type spilledResponse struct {
	HTTP  *models.HTTPResp
	Mongo []models.MongoResponse
	MySQL []mysql.Response
	GRPC  *models.GrpcResp
}

func mysqlColumnsApproxBytes(cols []*mysql.ColumnDefinition41, limit int) int {
	n := 0
	for _, c := range cols {
		if c == nil {
			continue
		}
		n += 64 + len(c.Catalog) + len(c.Schema) + len(c.Table) + len(c.OrgTable) +
			len(c.Name) + len(c.OrgName) + len(c.Filler) + len(c.DefaultValue)
		for i := range c.ExtendedMetadata {
			n += 8 + len(c.ExtendedMetadata[i].Value)
		}
		if n >= limit {
			return n
		}
	}
	return n
}

func mysqlColumnEntriesApproxBytes(vals []mysql.ColumnEntry, limit int) int {
	n := 0
	for i := range vals {
		n += 16 + len(vals[i].Name)
		switch v := vals[i].Value.(type) {
		case string:
			n += len(v)
		case []byte:
			n += len(v)
		default:
			n += 16
		}
		if n >= limit {
			return n
		}
	}
	return n
}

// mysqlResponseMayExceedSpillMin estimates whether a MySQL response slice can
// reach responseSpillMinBytes without gob-encoding or SHA-256 hashing small
// result sets or protocol/ack packets.
func mysqlResponseMayExceedSpillMin(resps []mysql.Response) bool {
	approx := 0
	for i := range resps {
		approx += len(resps[i].Payload)
		if approx >= responseSpillMinBytes {
			return true
		}
		switch msg := resps[i].Message.(type) {
		case *mysql.TextResultSet:
			if msg == nil {
				continue
			}
			if len(msg.Rows)*32 >= responseSpillMinBytes-approx {
				return true
			}
			approx += len(msg.EOFAfterColumns)
			if msg.FinalResponse != nil {
				approx += len(msg.FinalResponse.Data) + len(msg.FinalResponse.Type)
			}
			if approx >= responseSpillMinBytes {
				return true
			}
			approx += mysqlColumnsApproxBytes(msg.Columns, responseSpillMinBytes-approx)
			if approx >= responseSpillMinBytes {
				return true
			}
			for _, row := range msg.Rows {
				if row == nil {
					continue
				}
				approx += 16 + mysqlColumnEntriesApproxBytes(row.Values, responseSpillMinBytes-approx)
				if approx >= responseSpillMinBytes {
					return true
				}
			}
		case *mysql.BinaryProtocolResultSet:
			if msg == nil {
				continue
			}
			if len(msg.Rows)*32 >= responseSpillMinBytes-approx {
				return true
			}
			approx += len(msg.EOFAfterColumns)
			if msg.FinalResponse != nil {
				approx += len(msg.FinalResponse.Data) + len(msg.FinalResponse.Type)
			}
			if approx >= responseSpillMinBytes {
				return true
			}
			approx += mysqlColumnsApproxBytes(msg.Columns, responseSpillMinBytes-approx)
			if approx >= responseSpillMinBytes {
				return true
			}
			for _, row := range msg.Rows {
				if row == nil {
					continue
				}
				approx += 16 + len(row.RowNullBuffer) + mysqlColumnEntriesApproxBytes(row.Values, responseSpillMinBytes-approx)
				if approx >= responseSpillMinBytes {
					return true
				}
			}
		case *mysql.GenericResponse:
			if msg == nil {
				continue
			}
			approx += len(msg.Data) + len(msg.Type)
			if approx >= responseSpillMinBytes {
				return true
			}
		case nil, *mysql.HandshakeV10Packet, *mysql.OKPacket, *mysql.ERRPacket,
			*mysql.EOFPacket, *mysql.StmtPrepareOkPacket, *mysql.AuthSwitchRequestPacket,
			*mysql.AuthMoreDataPacket, *mysql.AuthNextFactorPacket:
			continue
		default:
			return true
		}
	}
	return false
}

// grpcResponseSpillCandidate reports whether m carries a large unary gRPC
// response body (>= responseSpillMinBytes) eligible for spilling while keeping
// its lightweight headers/trailers/timestamp shell inline. Multi-message and
// streaming gRPC responses stay inline.
func grpcResponseSpillCandidate(m *models.Mock) bool {
	if m == nil || m.Kind != models.GRPC_EXPORT || m.Spec.GRPCResp == nil {
		return false
	}
	r := m.Spec.GRPCResp
	if len(r.AdditionalMessages) > 0 || r.OmittedMessages > 0 {
		return false
	}
	return len(r.Body.DecodedData) >= responseSpillMinBytes
}

// grpcRespHeaderShell returns a lightweight copy of r with Headers, Trailers,
// Timestamp, and framing flags intact but Body.DecodedData elided, so scan-time
// readers (login wall, timestamps, passthrough status) need no hydration.
func grpcRespHeaderShell(r *models.GrpcResp) *models.GrpcResp {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Body.DecodedData = ""
	cp.AdditionalMessages = nil
	return &cp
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

// newDiskMocks is NewDiskMocks keeping up to budget bytes of records in
// memory.
func newDiskMocks(logger *zap.Logger, budget int64) (*DiskMocks, error) {
	f, err := os.CreateTemp("", "keploy-diskmocks-*.gob")
	if err != nil {
		return nil, fmt.Errorf("disk mocks: create temp file: %w", err)
	}
	path := f.Name()
	if os.Remove(path) == nil {
		path = ""
	}
	fallbackCap := int64(defaultDiskFallbackCapBytes)
	if budget > fallbackCap {
		fallbackCap = budget
	}
	return &DiskMocks{
		id:                 diskStores.Add(1),
		f:                  f,
		path:               path,
		byName:             make(map[string]diskEntry),
		logger:             logger,
		budget:             budget,
		fallbackCap:        fallbackCap,
		records:            newGobRecords(),
		startupCacheBudget: defaultStartupBandCacheBytes,
	}, nil
}

// SetDiskFallbackBudget sets the maximum total resident encoded bytes (mem +
// fail-open in-memory tail) this store may retain if temp-file writes fail.
func (d *DiskMocks) SetDiskFallbackBudget(capBytes int64) {
	if d == nil {
		return
	}
	d.mu.Lock()
	if capBytes < d.budget {
		capBytes = d.budget
	}
	d.fallbackCap = capBytes
	d.mu.Unlock()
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

func diskSpillCandidate(m *models.Mock) bool {
	if m == nil || m.IsReadThrough() {
		return false
	}
	switch m.Kind {
	case models.HTTP:
		return m.Spec.HTTPResp != nil && len(m.Spec.HTTPResp.Body) >= responseSpillMinBytes
	case models.Mongo:
		return len(m.Spec.MongoResponses) > 0
	case models.MySQL:
		return mysqlResponseMayExceedSpillMin(m.Spec.MySQLResponses)
	case models.GRPC_EXPORT:
		return grpcResponseSpillCandidate(m)
	}
	return false
}

// EligibleForResponseSpill reports whether a disk-eligible mock's response may
// be worth eliding from scans/windows (matching reads only the request): an
// HTTP body or unary gRPC body of responseSpillMinBytes or more, or Mongo /
// MySQL result-set responses, which Add keeps apart only when they encode to
// responseSpillMinBytes or more.
func EligibleForResponseSpill(m *models.Mock) bool {
	return EligibleForDisk(m) && diskSpillCandidate(m)
}

// Add stores a mock and indexes it; caller drops its resident ref after.
// A mock with a big answer (EligibleForResponseSpill, and for Mongo/MySQL
// responses that encode to responseSpillMinBytes or more) has its answer
// written as a separate blob and the record encoded with it elided. Called
// from the single-threaded ingest loop.
func (d *DiskMocks) Add(m *models.Mock) error {
	// Per-test HTTP/Mongo/MySQL/gRPC mocks and non-read-through session/config
	// mocks stored in an unfiltered DiskMocks spill large answers
	// (>= responseSpillMinBytes) so set-wide scans never decode multi-megabyte
	// response payloads. Read-through mocks are never spilled because
	// models.ReadThroughKey fails closed on spilled responses.
	spill := diskSpillCandidate(m)

	// Capture IsMessageDelivery, cold-cache exclusion flags, and response body
	// digest BEFORE taking d.mu so hashing large bodies (e.g. 88 MB) never
	// stalls concurrent DiskMocks readers.
	isDelivery := models.IsMessageDelivery(m)
	coldExcluded := m.IsProtocolPhase() || m.IsUndelivered() || isDelivery || m.IsAsync() || m.TestModeInfo.IsAsyncLane
	startupDeclarable := models.StartupDeclarable(m)
	appStartExempt := (m.Spec.Fault != nil && m.Spec.Fault.OpenAtStop) || isAppStartNoDataAck(m) || models.IsStagedAtStaging(m) || models.IsCarryOver(m)
	bgScope := m.Spec.Metadata["scope"] == "startup" || m.Spec.Metadata["scope"] == "worker"
	univPinned := integrations.IsUniversallyWindowPinned(m)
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
		sr := spilledResponse{
			HTTP:  m.Spec.HTTPResp,
			Mongo: m.Spec.MongoResponses,
			MySQL: m.Spec.MySQLResponses,
			GRPC:  m.Spec.GRPCResp,
		}
		var b []byte
		var err error
		standaloneSpill := spillMeta != nil && spillMeta.bytes >= standaloneSpillGobMinBytes
		// Large spilled responses (>= 256 KiB) encode as standalone gob
		// streams so they never grow the shared gob.Encoder buffer, never
		// pin a multi-megabyte type lesson in d.mem/lessons, and never grow
		// pooled keptDecoder read buffers on load.
		if standaloneSpill {
			b, err = d.records.encodeStandalone(&sr)
		} else {
			b, err = d.records.encodeLocked(&sr, true, d.offset, d.writeLocked)
		}
		if err != nil {
			return fmt.Errorf("disk mocks: encode response %q: %w", m.Name, err)
		}
		if (m.Kind == models.Mongo || m.Kind == models.MySQL) && len(b) < responseSpillMinBytes {
			spill, respBlob, spillMeta = false, nil, nil
		} else if standaloneSpill {
			respBlob = b
		} else {
			// Detach from d.records.encBuf before encoding m below.
			respBlob = bytes.Clone(b)
		}
	}

	// Elide a spilled response for encoding, then restore (caller drops m anyway).
	httpResp, mongoResp, mysqlResp, grpcResp := m.Spec.HTTPResp, m.Spec.MongoResponses, m.Spec.MySQLResponses, m.Spec.GRPCResp
	if spill {
		m.Spec.HTTPResp, m.Spec.MongoResponses, m.Spec.MySQLResponses = nil, nil, nil
		if m.Kind == models.GRPC_EXPORT {
			m.Spec.GRPCResp = grpcRespHeaderShell(grpcResp)
		} else {
			m.Spec.GRPCResp = nil
		}
	}
	rec, err := d.records.encodeLocked(m, false, d.offset, d.writeLocked)
	m.Spec.HTTPResp, m.Spec.MongoResponses, m.Spec.MySQLResponses, m.Spec.GRPCResp = httpResp, mongoResp, mysqlResp, grpcResp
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
		respMeta: spillMeta, messageDelivery: isDelivery, coldExcluded: coldExcluded, startupDeclarable: startupDeclarable, appStartExempt: appStartExempt, bgScope: bgScope}
	recBytes := int64(n)
	if spill && (m.Kind == models.MySQL || m.Kind == models.GRPC_EXPORT) {
		// Default readers hydrate spilled MySQL and gRPC answers into Go heap,
		// so EstimatedDecodedBytes and UnfilteredWindow sizing must include them.
		recBytes += int64(respLen)
	}
	d.totalRecordBytes.Add(recBytes)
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
		hasReqKey := false
		if reqKeys := models.RequestKeys(m); len(reqKeys) > 0 {
			meta.requestKeys = make([]string, 0, len(reqKeys))
			for _, k := range reqKeys {
				if k != "" {
					hasReqKey = true
					meta.requestKeys = append(meta.requestKeys, diskKey(m.Kind, k))
				}
			}
		}
		e.reqKeyPinned = univPinned || !models.HasRequestKeys(m.Kind) || !hasReqKey
		if !hasReqKey && models.HasRequestKeys(m.Kind) {
			meta.requestKeys = []string{diskKeyless(m.Kind)}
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
		hasReqKey := false
		for _, k := range models.RequestKeys(m) {
			if k == "" {
				continue
			}
			hasReqKey = true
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
		e.reqKeyPinned = univPinned || !models.HasRequestKeys(m.Kind) || !hasReqKey
		d.byName[m.Name] = e
		if len(d.entries) > 0 {
			d.entries[len(d.entries)-1] = e
		}
		if m.Name == "" && len(d.unnamedEntries) > 0 {
			d.unnamedEntries[len(d.unnamedEntries)-1] = e
		}
		if !hasReqKey && models.HasRequestKeys(m.Kind) {
			if d.byKey == nil {
				d.byKey = make(map[string][]string)
			}
			dk := diskKeyless(m.Kind)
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
	d.cacheGen.Store(d.kindCacheGen)
	d.keyCache.drop(d.kindCacheGen)
	d.decodedCache.drop(d.kindCacheGen)
	return nil
}

// diskWriteBufSize batches sequential disk appends into larger WriteAt calls
// to minimize per-mock write syscalls while keeping buffering bounded.
const diskWriteBufSize = 256 << 10

// writeFileAtLocked writes b to d.f at fileOff (honoring any test write filter).
// Caller holds d.mu.
func (d *DiskMocks) writeFileAtLocked(b []byte, fileOff int64) (int, error) {
	if fp := diskWriteFilterFn.Load(); fp != nil {
		if err := (*fp)(fileOff, len(b)); err != nil {
			return 0, err
		}
	}
	return d.f.WriteAt(b, fileOff)
}

// enterTailInMemLocked latches fail-open in-memory tail mode after a temp-file
// write error so the set keeps replaying up to d.fallbackCap total resident bytes.
// Caller holds d.mu.
func (d *DiskMocks) enterTailInMemLocked(err error) {
	if d.tailInMem {
		return
	}
	d.tailInMem = true
	if d.logger != nil {
		d.logger.Warn("disk mocks: temp file write failed; keeping tail in memory up to fallback budget",
			zap.Error(err),
			zap.Int64("fileWrittenBytes", d.fileBufOff),
			zap.Int64("fallbackCapBytes", d.fallbackCap))
	}
}

// flushFileBufLocked writes any buffered disk bytes to d.f. Caller holds d.mu.
func (d *DiskMocks) flushFileBufLocked() error {
	if len(d.fileBuf) == 0 || d.tailInMem {
		return nil
	}
	if _, err := d.writeFileAtLocked(d.fileBuf, d.fileBufOff); err != nil {
		return err
	}
	d.fileBuf = d.fileBuf[:0]
	return nil
}

// Flush flushes any buffered disk writes to the backing file. If the temp file
// cannot accept the final buffer and the total resident size fits fallbackCap,
// Flush fails open into in-memory tail mode instead of aborting the test set.
func (d *DiskMocks) Flush() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return fmt.Errorf("disk mocks: store closed")
	}
	if d.tailInMem || len(d.fileBuf) == 0 {
		return nil
	}
	if err := d.flushFileBufLocked(); err != nil {
		if d.memEnd+int64(len(d.fileBuf)) <= d.fallbackCap {
			d.enterTailInMemLocked(err)
			return nil
		}
		return err
	}
	return nil
}

// writeLocked appends b at the running offset and advances it: in memory
// while the records so far and b fit the budget, else to the file (buffered
// in up to diskWriteBufSize chunks), and so is every record after it, as the
// offset only grows. If a file write fails (e.g. full /tmp), writeLocked fails
// open into memory (tailInMem) inside d.fileBuf up to d.fallbackCap total
// resident bytes. writeLocked copies b into d.mem or d.fileBuf (or writes it
// directly to d.f), so callers may reuse b after writeLocked returns.
// Caller holds mu.
func (d *DiskMocks) writeLocked(b []byte) (int64, int, error) {
	off := d.offset
	if off+int64(len(b)) <= d.budget {
		d.mem = append(d.mem, b...)
		d.offset += int64(len(b))
		d.memEnd = d.offset
		return off, len(b), nil
	}
	fileOff := off - d.memEnd
	if d.tailInMem {
		if d.memEnd+int64(len(d.fileBuf))+int64(len(b)) > d.fallbackCap {
			return 0, 0, fmt.Errorf("disk mocks: temp file full and in-memory fallback budget (%d B) exceeded", d.fallbackCap)
		}
		d.fileBuf = append(d.fileBuf, b...)
		d.offset += int64(len(b))
		return off, len(b), nil
	}
	if len(d.fileBuf) == 0 {
		d.fileBufOff = fileOff
	}
	if len(d.fileBuf)+len(b) > diskWriteBufSize {
		if err := d.flushFileBufLocked(); err != nil {
			if d.memEnd+int64(len(d.fileBuf))+int64(len(b)) <= d.fallbackCap {
				d.enterTailInMemLocked(err)
				d.fileBuf = append(d.fileBuf, b...)
				d.offset += int64(len(b))
				return off, len(b), nil
			}
			return 0, 0, err
		}
		if len(b) >= diskWriteBufSize {
			n, err := d.writeFileAtLocked(b, fileOff)
			if err != nil {
				if d.memEnd+int64(len(b)) <= d.fallbackCap {
					d.fileBufOff = fileOff
					d.enterTailInMemLocked(err)
					d.fileBuf = append(d.fileBuf, b...)
					d.offset += int64(len(b))
					return off, len(b), nil
				}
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

// maxWalkScratchBytes bounds the retained capacity of a per-walk raw read
// buffer so a single oversized record cannot pin megabytes for the rest of a
// walk.
const maxWalkScratchBytes = 256 << 10

// walkScratch holds ONE reusable raw-record byte buffer for a single walk.
// Sequential walks reuse buf with zero locking overhead; the atomic busy flag
// guarantees race-freedom even if a caller invokes two escaped load closures
// concurrently (falling back to a local scratch only on contention).
type walkScratch struct {
	buf  []byte
	busy atomic.Bool
}

func (ws *walkScratch) acquire() (*[]byte, func()) {
	if ws != nil && ws.busy.CompareAndSwap(false, true) {
		return &ws.buf, func() { ws.busy.Store(false) }
	}
	var local []byte
	return &local, func() {}
}

// bytesAt returns the n bytes stored at off: the record itself while it is
// kept in memory (never changed, so it is read without a copy), else read
// from the in-memory fail-open tail or the file, which nothing writes again
// once written.
func (d *DiskMocks) bytesAt(off int64, n int) ([]byte, error) {
	return d.bytesAtInto(nil, off, n)
}

// bytesAtInto returns the n bytes stored at off, reusing *scratch when reading
// from the backing file. The returned slice must be treated as read-only and
// is valid only until the next bytesAtInto call using the same scratch.
// Oversized reads (> maxWalkScratchBytes) are not retained in *scratch.
func (d *DiskMocks) bytesAtInto(scratch *[]byte, off int64, n int) ([]byte, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("disk mocks: store closed")
	}
	if off < d.memEnd {
		if off < 0 || n < 0 || off+int64(n) > int64(len(d.mem)) {
			d.mu.Unlock()
			return nil, fmt.Errorf("disk mocks: no record of %d bytes at %d", n, off)
		}
		b := d.mem[off : off+int64(n)]
		d.mu.Unlock()
		return b, nil
	}
	fileOff := off - d.memEnd
	if !d.tailInMem && len(d.fileBuf) > 0 {
		if err := d.flushFileBufLocked(); err != nil {
			if d.memEnd+int64(len(d.fileBuf)) <= d.fallbackCap {
				d.enterTailInMemLocked(err)
			} else {
				d.mu.Unlock()
				return nil, err
			}
		}
	}
	if d.tailInMem && fileOff >= d.fileBufOff {
		rel := fileOff - d.fileBufOff
		if rel < 0 || n < 0 || rel+int64(n) > int64(len(d.fileBuf)) {
			d.mu.Unlock()
			return nil, fmt.Errorf("disk mocks: no fallback record of %d bytes at %d", n, off)
		}
		b := d.fileBuf[rel : rel+int64(n)]
		d.mu.Unlock()
		return b, nil
	}
	f := d.f
	d.mu.Unlock()
	var buf []byte
	if scratch != nil && n <= maxWalkScratchBytes {
		if cap(*scratch) < n {
			*scratch = make([]byte, n)
		}
		buf = (*scratch)[:n]
	} else {
		buf = make([]byte, n)
	}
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
	if !d.tailInMem && len(d.fileBuf) > 0 {
		if err := d.flushFileBufLocked(); err != nil {
			if d.memEnd+int64(len(d.fileBuf)) <= d.fallbackCap {
				d.enterTailInMemLocked(err)
			} else {
				if d.logger != nil {
					d.logger.Warn("disk mocks: flush buffered writes during finalize failed", zap.Error(err))
				}
				return err
			}
		}
	}
	// Release write-only buffers once loading is done so the store does not
	// retain gob encoder scratch buffers, type tables, or the 256 KiB disk
	// write buffer across the rest of replay (preserving d.fileBuf only when
	// tailInMem holds fail-open records from a full temp disk).
	if !d.tailInMem {
		d.fileBuf = nil
	} else if cap(d.fileBuf)-len(d.fileBuf) > 64<<10 {
		tight := make([]byte, len(d.fileBuf))
		copy(tight, d.fileBuf)
		d.fileBuf = tight
	}
	d.records.releaseWriterLocked(d.offset)
	if cap(d.mem)-len(d.mem) > 64<<10 {
		tight := make([]byte, len(d.mem))
		copy(tight, d.mem)
		d.mem = tight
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

// readAtRequestsOnly decodes the mock at an entry without hydrating spilled
// response payloads (HTTP, Mongo, MySQL, gRPC stay elided with a lazy
// serve-time hydrator attached). Only explicit RequestsOnly readers and
// destination-only catalogs call this directly; default readers call readAt.
func (d *DiskMocks) readAtRequestsOnly(e diskEntry) (*models.Mock, error) {
	return d.readAtRequestsOnlyBuf(e, nil)
}

// readAtRequestsOnlyBuf decodes the mock at e into a freshly allocated
// *models.Mock using scratch for the temporary raw disk read. Because
// encoding/gob copies every string and byte slice into freshly allocated
// destination memory, the returned *models.Mock never aliases *scratch.
func (d *DiskMocks) readAtRequestsOnlyBuf(e diskEntry, scratch *[]byte) (*models.Mock, error) {
	d.diskLoads.Add(1)
	buf, err := d.bytesAtInto(scratch, e.off, e.length)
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
		hydrate := func() (models.SpilledResponse, error) {
			return d.loadResponse(respOff, respLen)
		}
		if e.respMeta != nil {
			m.SetSpilledPayload(hydrate, e.respMeta.bytes, e.respMeta.digest)
		} else {
			m.SetResponsePayloadHydrator(hydrate)
		}
	} else if n := inlineDecodedAnswerBytes(m); n > 0 {
		d.decodedAnswerBytes.Add(n)
	}
	return m, nil
}

// readAt decodes the mock at an entry, into a mock of its own (gobRecords).
// Stored records never change, so reads are concurrency-safe. By default every
// reader (RangeKind, RangeAll, RangeKeys, RangeRecordedBefore, StreamRecorded,
// LoadByNames, LoadWindow, LoadBefore, LoadAll) receives complete MySQL and
// gRPC recordings (spilled MySQL/gRPC answers are hydrated here), while HTTP
// and Mongo keep their existing lazy serve-time hydration. Multi-recording
// scan/index callers that want spilled MySQL/gRPC payloads must explicitly opt
// in via the ...RequestsOnly methods.
func (d *DiskMocks) readAt(e diskEntry) (*models.Mock, error) {
	return d.readAtBuf(e, nil)
}

func (d *DiskMocks) readAtBuf(e diskEntry, scratch *[]byte) (*models.Mock, error) {
	m, err := d.readAtRequestsOnlyBuf(e, scratch)
	if err != nil {
		return nil, err
	}
	if m.HasSpilledResponse() && (m.Kind == models.MySQL || m.Kind == models.GRPC_EXPORT) {
		if err := m.HydrateResponse(); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func inlineDecodedAnswerBytes(m *models.Mock) int64 {
	if m == nil {
		return 0
	}
	if n, ok := models.RecordedResponseBytes(m); ok {
		return n
	}
	return 0
}

// DecodedAnswerBytes returns the cumulative encoded/payload response bytes
// decoded by this store (spilled blobs hydrated via HydrateResponse plus
// inline response payloads decoded during readAt). Scans over spilled mocks
// add 0 bytes until HydrateResponse runs.
func (d *DiskMocks) DecodedAnswerBytes() int64 { return d.decodedAnswerBytes.Load() }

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
		gen := d.kindCacheGen
		d.mu.Unlock()
		d.decodedCache.drop(gen)
	}()
	if f == nil {
		d.onLoad.Store(nil)
		return
	}
	d.onLoad.Store(&f)
}

// loadResponse reads and decodes an elided response blob on demand at serve.
func (d *DiskMocks) loadResponse(off int64, length int) (models.SpilledResponse, error) {
	buf, err := d.bytesAt(off, length)
	if err != nil {
		return models.SpilledResponse{}, fmt.Errorf("disk mocks: read response at %d: %w", off, err)
	}
	var sr *spilledResponse
	if hasTopLevelTypeDef(buf) {
		// Standalone large response blob: decode with a throwaway decoder so
		// pooled keptDecoders never retain multi-megabyte saferio read buffers.
		var standalone spilledResponse
		if err := gob.NewDecoder(bytes.NewReader(buf)).Decode(&standalone); err != nil {
			return models.SpilledResponse{}, fmt.Errorf("disk mocks: decode response at %d: %w", off, err)
		}
		sr = &standalone
	} else {
		sr, err = decodeRecord[spilledResponse](d, off, buf)
		if err != nil {
			return models.SpilledResponse{}, fmt.Errorf("disk mocks: decode response at %d: %w", off, err)
		}
	}
	d.decodedAnswerBytes.Add(int64(length))
	return models.SpilledResponse{
		HTTP:  sr.HTTP,
		Mongo: sr.Mongo,
		MySQL: sr.MySQL,
		GRPC:  sr.GRPC,
	}, nil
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

// CountBefore returns the number of entries whose placement timestamp is
// strictly before t without decoding any mocks.
func (d *DiskMocks) CountBefore(t time.Time) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return 0, fmt.Errorf("disk mocks: store closed")
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			return 0, err
		}
	}
	cut := t.UnixNano()
	if d.compact != nil {
		return d.compact.countBefore(cut)
	}
	return sort.Search(len(d.entries), func(k int) bool { return d.entries[k].placeTsNano >= cut }), nil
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
			if e.respOff >= 0 && decoded[k] != nil && !decoded[k].HasSpilledResponse() {
				est += 2 * int64(e.respLen)
			}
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
	var keep *RecordingKeeper
	if !isWholeSetBeforeCutoff(t) || diskEntriesFitKeeper(sel) {
		keep = d.keeper.Load()
	}
	var walkBuf []byte
	for _, e := range sel {
		m, err := d.recordedAtBuf(e, keep, &walkBuf)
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
	return d.streamRecorded(visit, false)
}

// StreamRecordedRequestsOnly streams every on-disk mock in ascending request
// timestamp order like StreamRecorded, leaving spilled response payloads
// elided on disk (with lazy hydrators attached). Only audited request/metadata
// scanners (e.g. background recording derivation and destination discovery)
// should call this.
func (d *DiskMocks) StreamRecordedRequestsOnly(visit func(m *models.Mock) bool) error {
	return d.streamRecorded(visit, true)
}

func (d *DiskMocks) streamRecorded(visit func(m *models.Mock) bool, requestsOnly bool) error {
	var walkBuf []byte
	decodeEntry := func(e diskEntry) (*models.Mock, error) {
		if requestsOnly {
			return d.readAtRequestsOnlyBuf(e, &walkBuf)
		}
		return d.readAtBuf(e, &walkBuf)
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
				m, err := decodeEntry(e)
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
		m, err := decodeEntry(e)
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

// SetRecordingKeeper has k keep the recordings RangeRecordedBefore (learn
// step), RangeKeys (keyed reads), and small whole-kind or whole-set walks
// (estimated decoded size <= maxWholeWalkKeeperBytes, all-or-nothing) decode,
// so repeated learn, keyed, and small-set scans decode each mock once for the
// set where k has room, and at each read where it has none, as with no keeper
// (nil). Whole-kind and whole-set walks above maxWholeWalkKeeperBytes always
// decode without k so large sets never fill the learn tier.
func (d *DiskMocks) SetRecordingKeeper(k RecordingKeeper) {
	if k == nil {
		d.keeper.Store(nil)
		return
	}
	d.keeper.Store(&k)
	d.decodedCache.drop(d.currentCacheGen())
}

// RecordedReads is how many records recordedAt (RangeRecordedBefore,
// RangeKeys, RangeKind) and StreamRecorded have decoded from storage.
func (d *DiskMocks) RecordedReads() int64 { return d.recordedReads.Load() }

// diskStores numbers the agent's stores (DiskMocks.id).
var diskStores atomic.Uint64

// decodedOverhead is about the bytes a decoded recording holds past its
// record's: its struct, its spec's and the maps and slices they hold.
const decodedOverhead = 1 << 10

// maxWholeWalkKeeperBytes is the all-or-nothing estimated decoded byte cap
// (using estDecodedBytes) under which a whole-kind (RangeKind) or whole-set
// sentinel (RangeRecordedBefore with year >= 2200) walk populates keeper.
// Above this cap the walk keeps nothing in keeper so large sets avoid filling
// the learn tier while small sets stay warm across repeated scans.
const maxWholeWalkKeeperBytes int64 = 8 << 20

func kindHydratesSpilledResp(kind models.Kind) bool {
	return kind == models.MySQL || kind == models.GRPC_EXPORT
}

func estDecodedBytes(e diskEntry) int64 {
	return 2*int64(e.length) + decodedOverhead
}

// estDecodedBytesFor estimates the decoded heap of e; when includeResp is true
// (MySQL/gRPC whole-kind walks where readAt hydrates spilled responses, and
// whole-set sentinel walks), spilled respLen is included using the store's
// 4.5x encoded-bytes ratio (EstimatedDecodedBytes).
func estDecodedBytesFor(e diskEntry, includeResp bool) int64 {
	n := estDecodedBytes(e)
	if includeResp && e.respLen > 0 {
		n += (int64(e.respLen) * 9) / 2
	}
	return n
}

func isWholeSetBeforeCutoff(t time.Time) bool {
	return t.Year() >= 2200
}

func diskEntriesFitKeeper(es []diskEntry) bool {
	var total int64
	for _, e := range es {
		total += estDecodedBytesFor(e, true)
		if total > maxWholeWalkKeeperBytes {
			return false
		}
	}
	return true
}

func kindCandidatesFitKeeper(cs []kindCandidate, kind models.Kind) bool {
	includeResp := kindHydratesSpilledResp(kind)
	var total int64
	for _, c := range cs {
		total += estDecodedBytesFor(c.e, includeResp)
		if total > maxWholeWalkKeeperBytes {
			return false
		}
	}
	return true
}

// recordedAt is e's recording as RangeRecordedBefore, RangeKeys, and small
// RangeKind walks hand it: kept by keep where one is set (nil: decoded now).
// Its key names the store, how its onLoad was set when it was read, and e's
// record.
func (d *DiskMocks) recordedAt(e diskEntry, keep *RecordingKeeper) (*models.Mock, error) {
	return d.recordedAtBuf(e, keep, nil)
}

func (d *DiskMocks) recordedAtBuf(e diskEntry, keep *RecordingKeeper, scratch *[]byte) (*models.Mock, error) {
	decode := func() (*models.Mock, error) {
		d.recordedReads.Add(1)
		return d.readAtBuf(e, scratch)
	}
	if keep == nil {
		return decode()
	}
	key := strconv.FormatUint(d.id, 10) + ":" + strconv.FormatUint(d.loadGen.Load(), 10) + ":" + strconv.FormatInt(e.off, 10)
	return (*keep)(key, estDecodedBytes(e), decode)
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
	return d.decodeAllRequestsOnly(sel)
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
	return d.decodeAllRequestsOnly(sel)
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

// ErrDiskMocksClosed is returned when an operation runs against a closed
// DiskMocks store.
var ErrDiskMocksClosed = errors.New("disk mocks: store closed")

// RangeKeys calls visit, in recorded order (request time), with each on-disk
// mock of kind indexed under any of keys (models.RequestKeys), once each, until
// visit returns false: its name, and load, which decodes it. Only what visit
// loads is decoded, so a caller that filters by name first decodes none it
// passes over: what a miss's diagnosis under exact serving reads for a
// recording of a test not begun yet (MockManager.FindStagedNotOwnedByKeys's
// recording source).
func (d *DiskMocks) RangeKeys(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
	return d.rangeKeysAppStartTimed(kind, keys, true, false, nil, nil, func(name string, _ int64, load func() (*models.Mock, error)) bool {
		return visit(name, load)
	})
}

// RangeKeysTimed visits EVERY on-disk entry of kind indexed under any of keys
// in ascending recorded request-time order (skipping no per-test entries),
// passing each entry's reqTsNano so multi-store callers can merge stores in
// recorded order without decoding.
func (d *DiskMocks) RangeKeysTimed(kind models.Kind, keys []string, visit func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool) error {
	return d.rangeKeysAppStartTimed(kind, keys, true, false, nil, nil, visit)
}

// RangeKeysSessionOnly is RangeKeys restricted to entries whose indexed
// lifetime is not models.LifetimePerTest (used by app-start disk lookup so
// non-resident per-test recordings belonging to tests are skipped before
// decoding).
func (d *DiskMocks) RangeKeysSessionOnly(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
	return d.rangeKeysAppStartTimed(kind, keys, true, true, nil, nil, func(name string, _ int64, load func() (*models.Mock, error)) bool {
		return visit(name, load)
	})
}

// RangeKeysAppStartTimed visits on-disk entries matching keys in ascending
// recorded request-time order, passing each entry's reqTsNano so multi-store
// callers can merge stores in recorded order without decoding:
//   - when includeNonResidentSession is true (unfilteredDisk), non-per-test
//     entries are always visited and per-test entries are visited only when
//     isResident(name) is true;
//   - when includeNonResidentSession is false (per-test diskMocks), only
//     entries for which isResident(name) is true are visited.
//
// Non-resident per-test entries are skipped by compact metadata before any
// disk decode.
func (d *DiskMocks) RangeKeysAppStartTimed(kind models.Kind, keys []string, includeNonResidentSession bool, isResident func(string) bool, visit func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool) error {
	return d.rangeKeysAppStartTimed(kind, keys, includeNonResidentSession, true, isResident, nil, visit)
}

// RangeKeysAppStartFiltered visits on-disk entries matching keys in ascending
// recorded request-time order, deciding phase visibility from compact in-memory
// metadata (skipMeta) BEFORE any disk decode. When includeOffHeapPerTest is
// true (e.g. ExactPoolWindow holds kind off-heap), non-resident LifetimePerTest
// entries are kept eligible and filtered solely by skipMeta instead of being
// dropped for !isResident(name).
func (d *DiskMocks) RangeKeysAppStartFiltered(kind models.Kind, keys []string, includeNonResidentSession, includeOffHeapPerTest bool, isResident func(string) bool, skipMeta func(OffHeapEntryMeta) bool, visit func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool) error {
	return d.rangeKeysAppStartTimed(kind, keys, includeNonResidentSession, !includeOffHeapPerTest, isResident, skipMeta, visit)
}

// RangeKeysFilteredRequestsOnly visits on-disk entries of kind matching any of
// keys in ascending recorded request-time order, evaluating skipMeta against
// compact in-memory metadata BEFORE any disk read or gob decode. Entries that
// pass skipMeta are decoded requests-only (spilled responses stay on disk) via
// a single reused walkScratch buffer with zero keeper retention, so streaming
// callers (such as background write index scans) never retain decoded mocks or
// hydrate spilled responses.
func (d *DiskMocks) RangeKeysFilteredRequestsOnly(kind models.Kind, keys []string, skipMeta func(OffHeapEntryMeta) bool, visit func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool) error {
	cs, err := d.lookupKeyCandidatesShared(kind, keys)
	if err != nil {
		return err
	}
	var ws walkScratch
	for _, c := range cs {
		if skipMeta != nil {
			lt := models.LifetimeSession
			if c.origPerTest {
				lt = models.LifetimePerTest
			}
			meta := OffHeapEntryMeta{
				GlobalIdx:         c.gIdx,
				Name:              c.name,
				Kind:              kind,
				ReqTsNano:         c.e.reqTsNano,
				ResTsNano:         c.e.resTsNano,
				PlaceTsNano:       c.e.placeTsNano,
				OrigLifetime:      lt,
				ProtocolPhase:     c.protocolPhase,
				StartupDeclarable: c.e.startupDeclarable,
				AppStartExempt:    c.e.appStartExempt,
				BgScope:           c.e.bgScope,
				de:                c.e,
			}
			if skipMeta(meta) {
				continue
			}
		}
		e := c.e
		gIdx := c.gIdx
		loader := func() (*models.Mock, error) {
			d.recordedReads.Add(1)
			buf, release := ws.acquire()
			defer release()
			mk, lerr := d.readAtRequestsOnlyBuf(e, buf)
			if lerr == nil && mk != nil && gIdx >= 0 {
				mk.TestModeInfo.ID = gIdx
			}
			return mk, lerr
		}
		if !visit(c.name, c.e.reqTsNano, loader) {
			return nil
		}
	}
	return nil
}

type diskKeyEntryRef struct {
	d         *DiskMocks
	e         diskEntry
	gIdx      int
	allowKeep bool
}

func (r *diskKeyEntryRef) load() (*models.Mock, error) {
	mk, lerr := r.d.loadSharedRecordedAt(r.e, r.allowKeep)
	if lerr == nil && mk != nil && r.gIdx >= 0 {
		mk.TestModeInfo.ID = r.gIdx
	}
	return mk, lerr
}

func (d *DiskMocks) rangeKeysAppStartTimed(kind models.Kind, keys []string, includeNonResidentSession, skipNonResidentPerTest bool, isResident func(string) bool, skipMeta func(OffHeapEntryMeta) bool, visit func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool) error {
	cs, err := d.lookupKeyCandidatesShared(kind, keys)
	if err != nil {
		return err
	}
	giantWalk := exceedsWholeWalkKeeperBudget(cs)
	visitedIdx := 0
	for _, c := range cs {
		if skipNonResidentPerTest {
			if !includeNonResidentSession {
				if isResident == nil || !isResident(c.name) {
					continue
				}
			} else if c.origPerTest {
				if isResident == nil || !isResident(c.name) {
					continue
				}
			}
		}
		if skipMeta != nil {
			lt := models.LifetimeSession
			if c.origPerTest {
				lt = models.LifetimePerTest
			}
			meta := OffHeapEntryMeta{
				GlobalIdx:         c.gIdx,
				Name:              c.name,
				Kind:              kind,
				ReqTsNano:         c.e.reqTsNano,
				ResTsNano:         c.e.resTsNano,
				PlaceTsNano:       c.e.placeTsNano,
				OrigLifetime:      lt,
				ProtocolPhase:     c.protocolPhase,
				StartupDeclarable: c.e.startupDeclarable,
				AppStartExempt:    c.e.appStartExempt,
				BgScope:           c.e.bgScope,
				de:                c.e,
			}
			if skipMeta(meta) {
				continue
			}
		}
		ref := diskKeyEntryRef{
			d:         d,
			e:         c.e,
			gIdx:      c.gIdx,
			allowKeep: !giantWalk || visitedIdx < maxPerWalkKeeperLoads,
		}
		visitedIdx++
		if !visit(c.name, c.e.reqTsNano, ref.load) {
			return nil
		}
	}
	return nil
}

// RangeKeysMeta visits lightweight metadata for each cold-cache-eligible
// on-disk mock of kind indexed under any of keys (models.RequestKeys), in
// key-index order (callers sort as needed), without decoding any mock body.
// Excluded recordings (protocol-phase, undelivered, message deliveries, async
// lanes) are skipped before visit. Each entry's Load decodes through
// DiskMocks' shared singleflight byte-bounded cache (dropped on revision
// change or Close), capping keeper retention on giant (>1,024-entry) walks.
func (d *DiskMocks) RangeKeysMeta(kind models.Kind, keys []string, visit func(agent.ColdCacheEntry) bool) error {
	if len(keys) == 0 {
		return nil
	}
	if len(keys) == 1 {
		cs, err := d.lookupKeyCandidatesShared(kind, keys)
		if err != nil {
			return err
		}
		giantWalk := exceedsWholeWalkKeeperBudget(cs)
		k := keys[0]
		emittedIdx := 0
		for _, c := range cs {
			if c.e.coldExcluded {
				continue
			}
			ref := diskColdEntryRef{
				d:         d,
				e:         c.e,
				allowKeep: !giantWalk || emittedIdx < maxPerWalkKeeperLoads,
			}
			emittedIdx++
			var recAt time.Time
			if c.e.reqTsNano != 0 {
				recAt = time.Unix(0, c.e.reqTsNano).UTC()
			}
			entry := agent.ColdCacheEntry{
				Name:         c.name,
				RecordedAt:   recAt,
				Key:          k,
				ColdExcluded: false,
				Load:         ref.load,
			}
			if !visit(entry) {
				return nil
			}
		}
		return nil
	}
	var seen map[string]struct{}
	emittedIdx := 0
	for _, k := range keys {
		if k == "" {
			continue
		}
		cs, err := d.lookupKeyCandidatesShared(kind, []string{k})
		if err != nil {
			return err
		}
		giantWalk := exceedsWholeWalkKeeperBudget(cs)
		for _, c := range cs {
			if c.e.coldExcluded {
				continue
			}
			if seen == nil {
				seen = make(map[string]struct{}, len(cs))
			}
			if _, dup := seen[c.name]; dup {
				continue
			}
			seen[c.name] = struct{}{}
			allowKeep := (!giantWalk && emittedIdx < maxKeeperWalkCount) || emittedIdx < maxPerWalkKeeperLoads
			ref := diskColdEntryRef{
				d:         d,
				e:         c.e,
				allowKeep: allowKeep,
			}
			emittedIdx++
			var recAt time.Time
			if c.e.reqTsNano != 0 {
				recAt = time.Unix(0, c.e.reqTsNano).UTC()
			}
			entry := agent.ColdCacheEntry{
				Name:         c.name,
				RecordedAt:   recAt,
				Key:          k,
				ColdExcluded: false,
				Load:         ref.load,
			}
			if !visit(entry) {
				return nil
			}
		}
	}
	return nil
}

type diskColdEntryRef struct {
	d         *DiskMocks
	e         diskEntry
	allowKeep bool
}

func (r *diskColdEntryRef) load() (*models.Mock, error) {
	return r.d.loadSharedRecordedAt(r.e, r.allowKeep)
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
	_, err := d.rangeKindFiltered(kind, visit, false, nil)
	return err
}

// RangeKindRequestsOnly ranges every on-disk mock of kind like RangeKind, but
// load decodes without hydrating spilled response payloads and bypasses the
// shared RecordingKeeper so spilled stubs are never cached for default readers.
func (d *DiskMocks) RangeKindRequestsOnly(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
	_, err := d.rangeKindFiltered(kind, visit, true, nil)
	return err
}

// RangeKindFiltered ranges on-disk mocks of kind (full or requests-only),
// evaluating skipMeta on compact in-memory metadata BEFORE invoking visit or
// decoding from disk, and reporting whether any entry was skipped by skipMeta.
func (d *DiskMocks) RangeKindFiltered(kind models.Kind, requestsOnly bool, skipMeta func(OffHeapEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return d.rangeKindFiltered(kind, visit, requestsOnly, skipMeta)
}

func (d *DiskMocks) rangeKindFiltered(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool, requestsOnly bool, skipMeta func(OffHeapEntryMeta) bool) (bool, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return false, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact != nil && !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return false, err
		}
	}
	shouldSkip := func(c kindCandidate) bool {
		if skipMeta == nil {
			return false
		}
		lt := models.LifetimeSession
		if c.origPerTest {
			lt = models.LifetimePerTest
		}
		return skipMeta(OffHeapEntryMeta{
			GlobalIdx:         -1,
			Name:              c.name,
			Kind:              kind,
			ReqTsNano:         c.e.reqTsNano,
			ResTsNano:         c.e.resTsNano,
			PlaceTsNano:       c.e.placeTsNano,
			OrigLifetime:      lt,
			ProtocolPhase:     c.protocolPhase,
			StartupDeclarable: c.e.startupDeclarable,
			AppStartExempt:    c.e.appStartExempt,
			BgScope:           c.e.bgScope,
			de:                c.e,
		})
	}
	if cached, ok := d.kindCache[kind]; ok {
		d.mu.Unlock()
		var keep *RecordingKeeper
		if !requestsOnly && kindCandidatesFitKeeper(cached, kind) {
			keep = d.keeper.Load()
		}
		var ws walkScratch
		skippedAny := false
		for _, c := range cached {
			if shouldSkip(c) {
				skippedAny = true
				continue
			}
			e := c.e
			var loader func() (*models.Mock, error)
			if requestsOnly {
				loader = func() (*models.Mock, error) {
					d.recordedReads.Add(1)
					buf, release := ws.acquire()
					defer release()
					return d.readAtRequestsOnlyBuf(e, buf)
				}
			} else {
				loader = func() (*models.Mock, error) {
					buf, release := ws.acquire()
					defer release()
					return d.recordedAtBuf(e, keep, buf)
				}
			}
			if !visit(c.name, loader) {
				return skippedAny, nil
			}
		}
		return skippedAny, nil
	}
	cacheGen := d.kindCacheGen
	var cs []kindCandidate
	skippedAny := false
	if d.compact != nil {
		if wantKindID, ok := d.compact.kindIDOf(kind); ok && d.compact.kindCounts[kind] > 0 {
			err := d.compact.rangeKindWithMeta(wantKindID, func(name string, ce compactEntry, de diskEntry) bool {
				cand := kindCandidate{
					name:          name,
					e:             de,
					origPerTest:   ce.origLifetime() == models.LifetimePerTest,
					protocolPhase: ce.flags&compactFlagProtocolPhase != 0,
				}
				if skipMeta != nil && shouldSkip(cand) {
					skippedAny = true
					return true
				}
				cs = append(cs, cand)
				return true
			})
			if err != nil {
				d.mu.Unlock()
				return false, err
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
				return false, err
			}
			if ok {
				cand := kindCandidate{name: name, e: e}
				if skipMeta != nil && shouldSkip(cand) {
					skippedAny = true
					continue
				}
				cs = append(cs, cand)
			}
		}
	}
	d.mu.Unlock()
	slices.SortFunc(cs, func(a, b kindCandidate) int { return recordedFirst(a.e, b.e, entryRequest) })
	if skipMeta == nil {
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
	}
	var keep *RecordingKeeper
	if !requestsOnly && kindCandidatesFitKeeper(cs, kind) {
		keep = d.keeper.Load()
	}
	var ws walkScratch
	for _, c := range cs {
		e := c.e
		var loader func() (*models.Mock, error)
		if requestsOnly {
			loader = func() (*models.Mock, error) {
				d.recordedReads.Add(1)
				buf, release := ws.acquire()
				defer release()
				return d.readAtRequestsOnlyBuf(e, buf)
			}
		} else {
			loader = func() (*models.Mock, error) {
				buf, release := ws.acquire()
				defer release()
				return d.recordedAtBuf(e, keep, buf)
			}
		}
		if !visit(c.name, loader) {
			return skippedAny, nil
		}
	}
	return skippedAny, nil
}

// RangeAll calls visit with every on-disk mock across ALL kinds, once each by
// name, until visit returns false: its name, and load, which decodes it on
// demand. Unlike RangeKind, RangeAll does not filter by kind or diskListsKind,
// so set-wide origin indexing observes every parser's on-disk recordings.
func (d *DiskMocks) RangeAll(visit func(name string, load func() (*models.Mock, error)) bool) error {
	return d.rangeAll(visit, false)
}

// RangeAllRequestsOnly ranges every on-disk mock across all kinds like
// RangeAll, leaving spilled response payloads elided on disk (with lazy
// hydrators attached) for explicit opt-in index/proof scanners that inspect
// requests or hydrate one ShallowCopy at a time.
func (d *DiskMocks) RangeAllRequestsOnly(visit func(name string, load func() (*models.Mock, error)) bool) error {
	return d.rangeAll(visit, true)
}

func (d *DiskMocks) rangeAll(visit func(name string, load func() (*models.Mock, error)) bool, requestsOnly bool) error {
	var ws walkScratch
	decodeEntry := func(e diskEntry) (*models.Mock, error) {
		buf, release := ws.acquire()
		defer release()
		if requestsOnly {
			return d.readAtRequestsOnlyBuf(e, buf)
		}
		return d.readAtBuf(e, buf)
	}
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
		if !visit(c.name, func() (*models.Mock, error) { return decodeEntry(e) }) {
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

// diskKeyless namespaces the per-kind keyless recordings list separately from
// diskKey(kind, key) so recordings of a keyed kind with no non-empty
// models.RequestKeys can be walked without scanning keyed recordings or
// colliding with any parser key.
func diskKeyless(kind models.Kind) string { return "\x00keyless\x00" + string(kind) }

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
	var walkBuf []byte
	for _, e := range sel {
		m, err := d.readAtBuf(e, &walkBuf)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func (d *DiskMocks) decodeAllRequestsOnly(sel []diskEntry) ([]*models.Mock, error) {
	out := make([]*models.Mock, 0, len(sel))
	var walkBuf []byte
	for _, e := range sel {
		m, err := d.readAtRequestsOnlyBuf(e, &walkBuf)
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
// (EligibleForResponseSpill), to be loaded only when served (diagnostics/tests).
func (d *DiskMocks) SpilledResponses() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.compact != nil {
		return d.compact.spilledCount
	}
	n := 0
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
	var walkBuf []byte
	for _, ie := range sel {
		m, err := d.readAtBuf(ie.de, &walkBuf)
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

// LoadPinnedForKindsWithIdx decodes pinned mocks whose Kind satisfies allow,
// up to limit entries (0 means unbounded). If more than limit matching pinned
// entries exist, it returns (nil, true, nil) without decoding any of them.
func (d *DiskMocks) LoadPinnedForKindsWithIdx(allow func(models.Kind) bool, limit int) ([]IndexedMock, bool, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, false, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil {
		d.mu.Unlock()
		return nil, false, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, false, err
		}
	}
	sel, overflow, err := d.compact.pinnedEntriesForKindsWithIdx(allow, limit)
	d.mu.Unlock()
	if err != nil || overflow {
		return nil, overflow, err
	}
	decoded, err := d.decodeIndexed(sel)
	return decoded, false, err
}

// LoadReqKeyPinnedForKindsWithIdx decodes entries marked compactProtoFlagReqKeyPinned
// (universally pinned or keyless) whose Kind satisfies allow, up to limit entries.
// If more than limit matching entries exist, returns (nil, true, nil) without decoding.
func (d *DiskMocks) LoadReqKeyPinnedForKindsWithIdx(allow func(models.Kind) bool, limit int) ([]IndexedMock, bool, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, false, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil {
		d.mu.Unlock()
		return nil, false, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, false, err
		}
	}
	sel, overflow, err := d.compact.reqKeyPinnedEntriesForKindsWithIdx(allow, limit)
	d.mu.Unlock()
	if err != nil || overflow {
		return nil, overflow, err
	}
	decoded, err := d.decodeIndexed(sel)
	return decoded, false, err
}

// HasWindowKeyIndex reports whether d holds a finalized-capable compact index
// populated by a WindowKeyExtractor (so compactFlagPinned accurately marks
// every pinned mock of each kind with a registered extractor).
func (d *DiskMocks) HasWindowKeyIndex() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.closed && d.compact != nil && d.windowKeyExtractor != nil
}

// RangePinnedKind visits every on-disk mock of kind marked pinned by
// WindowKeyExtractor (compactFlagPinned) without decoding any key-paged
// entries. Returns (false, nil) when d lacks a compact index or
// WindowKeyExtractor so callers can fall back to RangeKind cleanly.
func (d *DiskMocks) RangePinnedKind(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return false, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil || d.windowKeyExtractor == nil {
		d.mu.Unlock()
		return false, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return false, err
		}
	}
	sel, _, err := d.compact.pinnedEntriesForKindsWithIdx(func(k models.Kind) bool { return k == kind }, 0)
	d.mu.Unlock()
	if err != nil {
		return false, err
	}
	keep := d.keeper.Load()
	var ws walkScratch
	for _, item := range sel {
		e := item.de
		loader := func() (*models.Mock, error) {
			buf, release := ws.acquire()
			defer release()
			return d.recordedAtBuf(e, keep, buf)
		}
		if !visit(item.name, loader) {
			return true, nil
		}
	}
	return true, nil
}

// RangeHTTPWordSkelByKeys streams ONLY the HTTP request key fields (Name,
// Method, URL, Body) for on-disk HTTP mocks matching windowKeys plus all
// pinned HTTP mocks, using ONE reused raw scratch buffer, ONE keptDecoder, and
// ONE zeroed gob projection struct (skipping Header, HTTPResp, Metadata,
// Noise, and Variables at the wire level). Returns (false, nil) when d lacks a
// finalized window-key index so callers fall back to RangeHTTPWordSkelAll.
func (d *DiskMocks) RangeHTTPWordSkelByKeys(windowKeys []string, visit func(name, method, rawURL string, body []byte) bool) (bool, error) {
	if len(windowKeys) == 0 {
		return false, nil
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return false, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil || d.windowKeyExtractor == nil || d.compact.keyIndex == nil {
		d.mu.Unlock()
		return false, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return false, err
		}
	}
	wantKindID, hasHTTP := d.compact.kindIDOf(models.HTTP)
	if !hasHTTP || d.compact.kindCounts[models.HTTP] == 0 {
		d.mu.Unlock()
		return true, nil
	}
	var idxs []uint32
	for _, k := range windowKeys {
		if k == "" {
			continue
		}
		part, err := d.compact.keyIndex.lookupGlobalIdxs(k, true)
		if err != nil {
			d.mu.Unlock()
			return false, err
		}
		idxs = append(idxs, part...)
	}
	if len(idxs) > 1 {
		slices.Sort(idxs)
		idxs = slices.Compact(idxs)
	}
	var keyedSel []indexedDiskEntry
	if len(idxs) > 0 {
		var err error
		keyedSel, err = d.compact.globalIdxsEntriesWithIdx(idxs)
		if err != nil {
			d.mu.Unlock()
			return false, err
		}
	}
	pinnedSel, _, err := d.compact.pinnedEntriesForKindsWithIdx(func(k models.Kind) bool { return k == models.HTTP }, 0)
	d.mu.Unlock()
	if err != nil {
		return false, err
	}
	entries := make([]diskEntry, 0, len(keyedSel)+len(pinnedSel))
	seenIdx := make(map[int]struct{}, len(keyedSel)+len(pinnedSel))
	for _, item := range keyedSel {
		if item.ce.kindID != wantKindID {
			continue
		}
		if _, dup := seenIdx[item.globalIdx]; dup {
			continue
		}
		seenIdx[item.globalIdx] = struct{}{}
		entries = append(entries, item.de)
	}
	for _, item := range pinnedSel {
		if _, dup := seenIdx[item.globalIdx]; dup {
			continue
		}
		seenIdx[item.globalIdx] = struct{}{}
		entries = append(entries, item.de)
	}
	if err := d.streamHTTPWordSkelEntries(entries, visit); err != nil {
		return false, err
	}
	return true, nil
}

// RangeHTTPWordSkelAll streams ONLY the HTTP request key fields (Name, Method,
// URL, Body) for every on-disk HTTP mock without materializing d.kindCache or
// decoding full models.Mock structs.
func (d *DiskMocks) RangeHTTPWordSkelAll(visit func(name, method, rawURL string, body []byte) bool) error {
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
	var entries []diskEntry
	if d.compact != nil {
		if wantKindID, ok := d.compact.kindIDOf(models.HTTP); ok && d.compact.kindCounts[models.HTTP] > 0 {
			entries = make([]diskEntry, 0, d.compact.kindCounts[models.HTTP])
			err := d.compact.rangeKindWithMeta(wantKindID, func(_ string, _ compactEntry, de diskEntry) bool {
				entries = append(entries, de)
				return true
			})
			if err != nil {
				d.mu.Unlock()
				return err
			}
		}
	} else {
		names := d.byKind[models.HTTP]
		entries = make([]diskEntry, 0, len(names))
		seen := make(map[string]bool, len(names))
		for _, name := range names {
			if seen[name] || d.kindOf[name] != models.HTTP {
				continue
			}
			seen[name] = true
			e, ok, err := d.findByNameLocked(name)
			if err != nil {
				d.mu.Unlock()
				return err
			}
			if ok {
				entries = append(entries, e)
			}
		}
	}
	d.mu.Unlock()
	return d.streamHTTPWordSkelEntries(entries, visit)
}

func (d *DiskMocks) streamHTTPWordSkelEntries(entries []diskEntry, visit func(name, method, rawURL string, body []byte) bool) error {
	if len(entries) == 0 {
		return nil
	}
	wd := d.newRecordWalkDecoder()
	defer wd.close()
	var walkBuf []byte
	var proj httpWordSkelMockProj
	for _, e := range entries {
		d.diskLoads.Add(1)
		d.recordedReads.Add(1)
		raw, err := d.bytesAtInto(&walkBuf, e.off, e.length)
		if err != nil {
			return fmt.Errorf("disk mocks: read word-skel at %d: %w", e.off, err)
		}
		// Zero proj before EVERY decode: encoding/gob skips zero fields on the
		// wire and would otherwise retain prior Body/BodyRaw/Method/URL values.
		proj = httpWordSkelMockProj{}
		if err := wd.decodeInto(e.off, raw, &proj); err != nil {
			return fmt.Errorf("disk mocks: decode word-skel at %d: %w", e.off, err)
		}
		if proj.Kind != models.HTTP || proj.Spec.HTTPReq == nil {
			continue
		}
		r := proj.Spec.HTTPReq
		var body []byte
		if r.BodyUndecoded {
			body = []byte(r.BodyRaw)
		} else if r.Body != "" {
			body = []byte(r.Body)
		}
		if !visit(proj.Name, string(r.Method), r.URL, body) {
			return nil
		}
	}
	return nil
}

// LoadKeylessForKindsWithIdx decodes every mock indexed under diskKeyless(kind)
// (i.e. models.RequestKeys returned empty for a kind with RegisterRequestKeys)
// whose kind satisfies allow, returning overflow=true if more than limit
// matching entries exist (when limit > 0).
func (d *DiskMocks) LoadKeylessForKindsWithIdx(allow func(models.Kind) bool, limit int) ([]IndexedMock, bool, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, false, fmt.Errorf("disk mocks: store closed")
	}
	if d.compact == nil || d.compact.keyIndex == nil {
		d.mu.Unlock()
		return nil, false, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, false, err
		}
	}
	var globalIdxs []uint32
	for _, k := range d.compact.kinds {
		if allow != nil && !allow(k) {
			continue
		}
		idxs, err := d.compact.keyIndex.lookupGlobalIdxs(diskKeyless(k), false)
		if err != nil {
			d.mu.Unlock()
			return nil, false, err
		}
		if limit > 0 && len(globalIdxs)+len(idxs) > limit {
			d.mu.Unlock()
			return nil, true, nil
		}
		globalIdxs = append(globalIdxs, idxs...)
	}
	d.mu.Unlock()
	if len(globalIdxs) == 0 {
		return nil, false, nil
	}
	if len(globalIdxs) > 1 {
		slices.Sort(globalIdxs)
		globalIdxs = slices.Compact(globalIdxs)
	}
	mocks, err := d.LoadGlobalIdxsWithIdx(globalIdxs)
	return mocks, false, err
}

// KindsPresent returns the distinct mock kinds stored in this DiskMocks.
func (d *DiskMocks) KindsPresent() []models.Kind {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	if d.compact != nil {
		return d.compact.kindsPresent()
	}
	seen := make(map[models.Kind]struct{}, 4)
	for _, k := range d.kindOf {
		seen[k] = struct{}{}
	}
	out := make([]models.Kind, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	return out
}

// LoadKindWithIdx decodes every mock of kind in canonical sorted order along
// with its exact globalIdx.
func (d *DiskMocks) LoadKindWithIdx(kind models.Kind) ([]IndexedMock, error) {
	return d.LoadKindMatchingWithIdx(kind, nil)
}

// LoadKindMatchingWithIdx decodes only mocks of kind satisfying keep (checked
// against compact in-memory metadata with zero disk reads for rejected entries)
// in canonical sorted order along with each entry's exact globalIdx.
func (d *DiskMocks) LoadKindMatchingWithIdx(kind models.Kind, keep func(globalIdx int, name string, placeTsNano int64) bool) ([]IndexedMock, error) {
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
	sel, err := d.compact.kindEntriesMatchingWithIdx(kind, keep)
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
			PlaceTsNano:     ie.ce.placeTsNano,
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
		return OffHeapEntryMeta{}, false, ErrDiskMocksClosed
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
		GlobalIdx:         globalIdx,
		Name:              name,
		Kind:              kind,
		ReqTsNano:         ce.reqTsNano,
		ResTsNano:         ce.resTsNano,
		PlaceTsNano:       ce.placeTsNano,
		PreSetSortOrder:   d.compact.preSetSortOrders[de.off],
		OrigLifetime:      ce.origLifetime(),
		Pinned:            ce.flags&compactFlagPinned != 0,
		ReqKeyPinned:      ce.protoFlags&compactProtoFlagReqKeyPinned != 0,
		ProtocolPhase:     ce.flags&compactFlagProtocolPhase != 0,
		StartupDeclarable: ce.protoFlags&compactProtoFlagStartupDeclarable != 0,
		AppStartExempt:    ce.protoFlags&compactProtoFlagAppStartExempt != 0,
		BgScope:           ce.protoFlags&compactProtoFlagBgScope != 0,
		de:                de,
	}, true, nil
}

// HasAnyPass1Candidate reports whether any global index in idxs could possibly
// receive a negative timestamp-mode SortOrder (filtered partition: pinned,
// pre-set negative SortOrder, untimed, inside [tsStartNano, tsEndNano], or
// startup before tsFirstStartNano). Takes d.mu once with zero allocations for
// flat compact tables and fails safe (returns true) when segmented or overlays
// are present.
func (d *DiskMocks) HasAnyPass1Candidate(
	idxs []uint32,
	tsStartNano, tsEndNano int64,
	hasFirstStart bool,
	tsFirstStartNano int64,
	hasOverlays bool,
) (bool, error) {
	if hasOverlays || len(idxs) == 0 {
		return hasOverlays, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return false, ErrDiskMocksClosed
	}
	if d.compact == nil {
		return true, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			return false, err
		}
	}
	if d.compact.segmented {
		return true, nil
	}
	entries := d.compact.entries
	preSet := d.compact.preSetSortOrders
	hasPreSet := len(preSet) > 0
	n := len(entries)
	for _, g := range idxs {
		gi := int(g)
		if gi < 0 || gi >= n {
			return true, nil
		}
		ce := &entries[gi]
		if ce.flags&compactFlagPinned != 0 || ce.reqTsNano == 0 || ce.resTsNano == 0 {
			return true, nil
		}
		if hasPreSet && preSet[ce.off] < 0 {
			return true, nil
		}
		if (ce.placeTsNano >= tsStartNano && ce.placeTsNano <= tsEndNano) ||
			(hasFirstStart && ce.placeTsNano < tsFirstStartNano) {
			return true, nil
		}
	}
	return false, nil
}

// LookupEntryMetaByName returns off-heap metadata for name in O(log N)/O(1)
// without decoding the mock body.
func (d *DiskMocks) LookupEntryMetaByName(name string) (OffHeapEntryMeta, bool, error) {
	if name == "" {
		return OffHeapEntryMeta{}, false, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return OffHeapEntryMeta{}, false, ErrDiskMocksClosed
	}
	if d.compact == nil {
		e, ok := d.byName[name]
		if !ok {
			return OffHeapEntryMeta{}, false, nil
		}
		return OffHeapEntryMeta{
			GlobalIdx:         -1,
			Name:              name,
			ReqTsNano:         e.reqTsNano,
			ResTsNano:         e.resTsNano,
			PlaceTsNano:       e.placeTsNano,
			StartupDeclarable: e.startupDeclarable,
			AppStartExempt:    e.appStartExempt,
			BgScope:           e.bgScope,
			ReqKeyPinned:      e.reqKeyPinned,
			de:                e,
		}, true, nil
	}
	if !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			return OffHeapEntryMeta{}, false, err
		}
	}
	gIdx, ce, de, ok, err := d.compact.findMetaByName(name)
	if err != nil || !ok {
		return OffHeapEntryMeta{}, false, err
	}
	var kind models.Kind
	if int(ce.kindID) < len(d.compact.kinds) {
		kind = d.compact.kinds[ce.kindID]
	}
	return OffHeapEntryMeta{
		GlobalIdx:         gIdx,
		Name:              name,
		Kind:              kind,
		ReqTsNano:         ce.reqTsNano,
		ResTsNano:         ce.resTsNano,
		PlaceTsNano:       ce.placeTsNano,
		PreSetSortOrder:   d.compact.preSetSortOrders[de.off],
		OrigLifetime:      ce.origLifetime(),
		Pinned:            ce.flags&compactFlagPinned != 0,
		ReqKeyPinned:      ce.protoFlags&compactProtoFlagReqKeyPinned != 0,
		ProtocolPhase:     ce.flags&compactFlagProtocolPhase != 0,
		StartupDeclarable: ce.protoFlags&compactProtoFlagStartupDeclarable != 0,
		AppStartExempt:    ce.protoFlags&compactProtoFlagAppStartExempt != 0,
		BgScope:           ce.protoFlags&compactProtoFlagBgScope != 0,
		de:                de,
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

// HasCompactIndex reports whether the compact disk index is active on this
// store (enabled via SetIndexBudget prior to Add).
func (d *DiskMocks) HasCompactIndex() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	has := d.compact != nil
	d.mu.Unlock()
	return has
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
	d.cacheGen.Store(d.kindCacheGen)
	d.keyCache.drop(d.kindCacheGen)
	d.decodedCache.drop(d.kindCacheGen)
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
	if d.tailInMem {
		return d.fileBufOff
	}
	return d.offset - d.memEnd
}

// ResidentBytes returns the bytes of records kept in memory, at most the
// store's budget (or fallback cap when temp-file writes failed open into
// memory; diagnostics/tests).
func (d *DiskMocks) ResidentBytes() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tailInMem {
		return d.memEnd + int64(len(d.fileBuf))
	}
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
	d.tailInMem = false
	d.records.releaseWriterLocked(d.offset)
	d.records.clearDecoders()
	d.beforeCache = beforeBandCache{}
	d.kindCache = nil
	d.kindCacheBytes = 0
	d.kindCacheGen++
	d.cacheGen.Store(d.kindCacheGen)
	d.keyCache.drop(d.kindCacheGen)
	d.decodedCache.drop(d.kindCacheGen)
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
