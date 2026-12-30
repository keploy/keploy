package generic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash/maphash"
	"io"
	"math"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const (
	maxGenericDynamicValBytes      = 2 * 1024 * 1024
	oversizedPrefixBytes           = 64 * 1024
	maxGenericDynamicJSONNodes     = 65536
	maxGenericDynamicJSONDepth     = 32
	maxGenericDynamicArrayOrder    = 64
	maxBipartitePairChecks         = 4096
	maxBipartiteDFSSteps           = 16384
	maxGenericDynamicLineCount     = 2048
	maxGenericDynamicTokCount      = 512
	maxGenericDynamicEchoEntries   = 4096
	maxGenericBinaryUUIDSlots      = 4
	maxGenericDynamicParsedEntries = 4096
	maxGenericDynamicParsedBytes   = 32 * 1024 * 1024
	maxGenericDynamicTotalNodes    = 8 * 1024 * 1024
)

// genericDynamicTotalNodesLimit defaults to maxGenericDynamicTotalNodes and is
// only lowered by unit tests exercising work-limit fail-closed handling.
var genericDynamicTotalNodesLimit = maxGenericDynamicTotalNodes

const (
	maxGenericDynamicScopes = 64
)

type genericVerdictKind uint8

const (
	verdictSame genericVerdictKind = iota
	verdictAppMade
	verdictUnclear
	verdictDifferent
)

func (k genericVerdictKind) String() string {
	switch k {
	case verdictSame:
		return "same"
	case verdictAppMade:
		return "app_made"
	case verdictUnclear:
		return "unclear"
	case verdictDifferent:
		return "different"
	default:
		return "unknown"
	}
}

type genericRefusalReason string

const (
	reasonMethod           genericRefusalReason = "method"
	reasonPathShape        genericRefusalReason = "path_shape"
	reasonCommand          genericRefusalReason = "command"
	reasonTableName        genericRefusalReason = "table_name"
	reasonKeyMismatch      genericRefusalReason = "key_mismatch"
	reasonItemCount        genericRefusalReason = "item_count"
	reasonMeaningHeader    genericRefusalReason = "meaning_header"
	reasonDynamicVal       genericRefusalReason = "dynamicval_different"
	reasonTDSReadUnboundID genericRefusalReason = "tds_read_unbound_id"
)

type genericMatchVerdict struct {
	kind               genericVerdictKind
	reason             genericRefusalReason
	place              string
	fromUnclearWrite   bool
	refusedTDSWhereKey bool
}

// refuseGeneric is the sole constructor of verdictDifferent in the generic
// parser. Every refusal MUST name one of the closed-list reasons and a place.
func refuseGeneric(reason genericRefusalReason, place string) genericMatchVerdict {
	if place == "" {
		place = "payload"
	}
	return genericMatchVerdict{
		kind:   verdictDifferent,
		reason: reason,
		place:  place,
	}
}

func sameVerdict() genericMatchVerdict {
	return genericMatchVerdict{kind: verdictSame}
}

func appMadeVerdict() genericMatchVerdict {
	return genericMatchVerdict{kind: verdictAppMade}
}

func unclearVerdict(place string) genericMatchVerdict {
	return genericMatchVerdict{kind: verdictUnclear, place: place}
}

func (v genericMatchVerdict) isRefused() bool {
	return v.kind == verdictDifferent
}

var genericDynamicLiveJSONDecodeCount atomic.Int64
var genericStagedSnapHits atomic.Int64
var genericStagedOwnLeafBuilds atomic.Int64

type compiledJSONObjEntry struct {
	key string
	val any
}

type compiledJSONObj struct {
	scalars    []compiledJSONObjEntry
	containers []compiledJSONObjEntry
	byKey      map[string]any
}

type preparedGenericPayload struct {
	raw             []byte
	tdsConnID       string
	isUTF8          bool
	isJSON          bool
	jsonKind        uint8 // 0=none, 1=object, 2=array, 3=other
	jsonLen         int
	jsonVal         any
	linesOnce       sync.Once
	lines           []textLinePart
	amqpOnce        sync.Once
	amqpFrames      []amqp091Frame
	amqpOK          bool
	amqpBodyMu      sync.Mutex
	amqpBodyPreps   map[int]*preparedGenericPayload
	boltOnce        sync.Once
	boltMsgs        []packStreamStruct
	boltOK          bool
	boltMemBytes    int
	ownerFieldsOnce sync.Once
	ownerFields     map[string]string
	ownerFieldNames map[string]string
	boltCharged     atomic.Bool
	mqttOnce        sync.Once
	pauseShapeOnce  sync.Once
	pauseShapeKey   string
	mqttPkt         mqttPublishPacket
	mqttOK          bool
	mqttBodyPrep    *preparedGenericPayload
	stompOnce       sync.Once
	stompFrame      stompSendFrame
	stompOK         bool
	stompBodyPrep   *preparedGenericPayload
	tdsOnce         sync.Once
	tdsInfo         *preparedTDSInfo
	hookTDSOnce     sync.Once
	hookTDSRaw      []byte
	hookTDSInfo     *preparedTDSInfo
	hookTDSOK       bool
	owner           *genericDynamicEchoState
	approxBytes     int
}

func estimatePackStreamValueBytes(v any, depth int) int {
	if depth > 16 {
		return 16
	}
	switch x := v.(type) {
	case string:
		return 16 + len(x)
	case []byte:
		return 24 + len(x)
	case []any:
		n := 24 + len(x)*16
		for _, el := range x {
			n += estimatePackStreamValueBytes(el, depth+1)
		}
		return n
	case packStreamMap:
		n := 48 + len(x.entries)*48
		for k, val := range x.entries {
			n += len(k) + estimatePackStreamValueBytes(val, depth+1)
		}
		return n
	case packStreamStruct:
		n := 32 + len(x.fields)*16
		for _, f := range x.fields {
			n += estimatePackStreamValueBytes(f, depth+1)
		}
		return n
	default:
		return 16
	}
}

func (p *preparedGenericPayload) getBoltMessages() ([]packStreamStruct, bool) {
	if p == nil {
		return nil, false
	}
	p.boltOnce.Do(func() {
		p.boltMsgs, p.boltOK = parseBoltPackStreamMessages(p.raw)
		if p.boltOK {
			est := 32
			for _, m := range p.boltMsgs {
				est += estimatePackStreamValueBytes(m, 0)
			}
			p.boltMemBytes = est
			if p.owner != nil && p.boltCharged.CompareAndSwap(false, true) {
				p.owner.mu.Lock()
				p.owner.parsedBytes += est
				p.owner.mu.Unlock()
			}
		}
	})
	return p.boltMsgs, p.boltOK
}

func (p *preparedGenericPayload) getAMQPFrames() ([]amqp091Frame, bool) {
	if p == nil {
		return nil, false
	}
	p.amqpOnce.Do(func() {
		p.amqpFrames, p.amqpOK = parseAMQP091Frames(p.raw)
	})
	return p.amqpFrames, p.amqpOK
}

func (p *preparedGenericPayload) getAMQPBodyPrep(frameIdx int, body []byte, countLive bool) *preparedGenericPayload {
	if p == nil {
		return prepareGenericPayload(body, countLive)
	}
	p.amqpBodyMu.Lock()
	if p.amqpBodyPreps != nil {
		if cached, ok := p.amqpBodyPreps[frameIdx]; ok && cached != nil && bytes.Equal(cached.raw, body) {
			p.amqpBodyMu.Unlock()
			return cached
		}
	}
	p.amqpBodyMu.Unlock()
	prep := prepareGenericPayload(body, countLive)
	p.amqpBodyMu.Lock()
	if p.amqpBodyPreps == nil {
		p.amqpBodyPreps = make(map[int]*preparedGenericPayload, 2)
	}
	if existing, ok := p.amqpBodyPreps[frameIdx]; ok && existing != nil && bytes.Equal(existing.raw, body) {
		p.amqpBodyMu.Unlock()
		return existing
	}
	p.amqpBodyPreps[frameIdx] = prep
	p.amqpBodyMu.Unlock()
	return prep
}

func (p *preparedGenericPayload) getMQTTPayload(countLive bool) (mqttPublishPacket, *preparedGenericPayload, bool) {
	if p == nil {
		return mqttPublishPacket{}, nil, false
	}
	p.mqttOnce.Do(func() {
		raw := stripMQTTPingReqEdges(p.raw)
		pkt, ok := parseMQTTPublishPacket(raw)
		if !ok {
			return
		}
		p.mqttPkt = pkt
		p.mqttOK = true
		if len(pkt.payload) > 0 {
			p.mqttBodyPrep = prepareGenericPayload(pkt.payload, countLive)
		}
	})
	return p.mqttPkt, p.mqttBodyPrep, p.mqttOK
}

func (p *preparedGenericPayload) getSTOMPBody(countLive bool) (stompSendFrame, *preparedGenericPayload, bool) {
	if p == nil {
		return stompSendFrame{}, nil, false
	}
	p.stompOnce.Do(func() {
		f, ok := parseSTOMPSendFrame(p.raw)
		if !ok {
			return
		}
		p.stompFrame = f
		p.stompOK = true
		if len(f.body) > 0 {
			p.stompBodyPrep = prepareGenericPayload(f.body, countLive)
		}
	})
	return p.stompFrame, p.stompBodyPrep, p.stompOK
}

func (p *preparedGenericPayload) getLines() []textLinePart {
	if p == nil {
		return nil
	}
	p.linesOnce.Do(func() {
		p.lines = splitLinesPreserveEOL(string(p.raw))
	})
	return p.lines
}

func compileJSONValue(v any) (any, int) {
	switch tv := v.(type) {
	case map[string]any:
		obj := &compiledJSONObj{
			byKey: make(map[string]any, len(tv)),
		}
		approx := 64 + len(tv)*48
		for k, child := range tv {
			compiledChild, childBytes := compileJSONValue(child)
			approx += len(k) + childBytes
			obj.byKey[k] = compiledChild
			switch compiledChild.(type) {
			case []any, *compiledJSONObj:
				obj.containers = append(obj.containers, compiledJSONObjEntry{key: k, val: compiledChild})
			default:
				obj.scalars = append(obj.scalars, compiledJSONObjEntry{key: k, val: compiledChild})
			}
		}
		slices.SortFunc(obj.scalars, func(a, b compiledJSONObjEntry) int {
			_, aStr := a.val.(string)
			_, bStr := b.val.(string)
			if aStr != bStr {
				if !aStr {
					return -1
				}
				return 1
			}
			return strings.Compare(a.key, b.key)
		})
		slices.SortFunc(obj.containers, func(a, b compiledJSONObjEntry) int {
			return strings.Compare(a.key, b.key)
		})
		return obj, approx
	case []any:
		out := make([]any, len(tv))
		approx := 32 + len(tv)*16
		for i, child := range tv {
			compiledChild, childBytes := compileJSONValue(child)
			out[i] = compiledChild
			approx += childBytes
		}
		return out, approx
	case string:
		return tv, len(tv) + 16
	case json.Number:
		return tv, len(tv) + 16
	default:
		return tv, 16
	}
}

func isUTF8TextPayload(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	for _, b := range raw {
		if b < 0x20 && b != '\t' && b != '\r' && b != '\n' {
			return false
		}
		if b == 0x7f {
			return false
		}
	}
	return true
}

type genericLivePrepCacheKey struct{}

type genericLivePrepCache struct {
	raw  []byte
	prep *preparedGenericPayload
}

func withGenericLivePrepCache(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	if _, ok := ctx.Value(genericLivePrepCacheKey{}).(*genericLivePrepCache); ok {
		return ctx
	}
	return context.WithValue(ctx, genericLivePrepCacheKey{}, &genericLivePrepCache{})
}

func getOrPrepareLivePayload(ctx context.Context, raw []byte) *preparedGenericPayload {
	if ctx != nil {
		if c, ok := ctx.Value(genericLivePrepCacheKey{}).(*genericLivePrepCache); ok && c != nil {
			if c.prep != nil && bytes.Equal(c.raw, raw) {
				return c.prep
			}
			prep := prepareGenericPayload(raw, true)
			c.raw = raw
			c.prep = prep
			return prep
		}
	}
	return prepareGenericPayload(raw, true)
}

func prepareGenericPayload(raw []byte, countLive bool) *preparedGenericPayload {
	p := &preparedGenericPayload{
		raw:         raw,
		isUTF8:      isUTF8TextPayload(raw),
		approxBytes: len(raw) + 96,
	}
	if !p.isUTF8 {
		return p
	}
	trim := bytes.TrimSpace(raw)
	if looksLikeJSONContainer(trim) {
		if countLive {
			genericDynamicLiveJSONDecodeCount.Add(1)
		}
		if decoded, ok := decodeJSONUseNumber(trim); ok {
			compiled, approx := compileJSONValue(decoded)
			p.isJSON = true
			p.jsonVal = compiled
			p.approxBytes += approx
			switch cv := compiled.(type) {
			case *compiledJSONObj:
				p.jsonKind = 1
				p.jsonLen = len(cv.byKey)
			case []any:
				p.jsonKind = 2
				p.jsonLen = len(cv)
			default:
				p.jsonKind = 3
			}
		}
	}
	return p
}

type genericDynamicBinding struct {
	rec  string
	live string
}

type genericDynamicMatchOutcome struct {
	index                    int
	bindings                 []genericDynamicBinding
	echoEpoch                uint64
	scopeKey                 genericDynamicScopeKey
	hasScope                 bool
	unclear                  bool
	softDateUnclear          bool
	softBoltBookmarks        bool
	softCHClientMeta         bool
	exactLiteral             bool
	hasSameDistDate          bool
	unclearField             string
	unclearReason            string
	lookAlike                bool
	shapeBucketNeverRecorded bool
}

type genericDynamicEchoSlot struct{}

type genericDynamicScopeKey struct {
	scope        string
	stagingEpoch uint64
}

type genericAnsweredOwnLive struct {
	liveDigest [32]byte
	liveLen    int
	mock       *models.Mock
}

type genericAnsweredOwnEntry struct {
	mock            *models.Mock
	liveMock        *models.Mock
	cqlNormDigest   [32]byte
	cqlNormLen      int
	cqlNormTS       []byte
	cqlAnsweredAt   time.Time
	hasCQLNorm      bool
	ldapNormDigest  [32]byte
	ldapNormLen     int
	hasLDAPNorm     bool
	boltNormDigest  [32]byte
	boltNormLen     int
	hasBoltNorm     bool
	chNormDigest    [32]byte
	chNormLen       int
	hasCHNorm       bool
	tdsNormDigest   [32]byte
	tdsNormLen      int
	hasTDSNorm      bool
	mcBinNormDigest [32]byte
	mcBinNormLen    int
	hasMCBinNorm    bool
}

type genericDynamicScopeBindings struct {
	bound               map[string]string
	revBound            map[string]string
	answeredOwnLive     map[uint64][]genericAnsweredOwnLive
	answeredOwnRecorded map[uint64][]genericAnsweredOwnLive
	answeredOwnMocks    []genericAnsweredOwnEntry
	answeredOwnCount    int
	lentPagedBg         map[any]struct{}
	servedBgOnce        map[any]struct{}
	skippedFreeText     map[string]struct{}
	bgLeafLen           int
	bgLeafFirst         *models.Mock
	bgLeafLast          *models.Mock
	bgLeafIdx           *genericBucketLeafIndex
	bgLeafBuilding      chan struct{}
	tdsOwnMockInfo      map[*models.Mock]*tdsOwnMockSummary
	tdsReadUnboundMemo  map[tdsReadUnboundKey]bool
	noticed             bool
	unclearNoticed      bool
	incompleteNoticed   bool
}

type genericMaskedPieceEntry struct {
	mock       *models.Mock
	recOrd     int
	headAnchor [8]byte
	headLen    uint8
	tailAnchor [8]byte
	tailLen    uint8
}

type genericStagedSlot struct {
	mock *models.Mock
	slot int
}

type genericStagedSnapKey struct {
	scope genericDynamicScopeKey
	gen   uint64
}

type amqpUnitClaim struct {
	key     string
	total   int
	unitIdx int
}

// genericStagedSnapshot is a (scopeKey, StagingGeneration)-keyed immutable
// partition of one staging's Generic mocks, avoiding O(N) GetSessionMocks(),
// InBackground(), and Pass 1/Pass 2 scans on every call in 2k-10k test sets.
// Dropped immediately on WhenRestaged or generation advance; bypassed on any
// retry after a refused consume.
type genericStagedSnapshot struct {
	gen uint64

	filtered []*models.Mock
	ownUnf   []*models.Mock
	ownAll   []*models.Mock
	bgUnf    []*models.Mock

	mockSlot map[*models.Mock]int

	filteredSingle map[uint64]genericStagedSlot
	filteredMulti  map[uint64][]genericStagedSlot
	ownUnfSingle   map[uint64]genericStagedSlot
	ownUnfMulti    map[uint64][]genericStagedSlot
	bgUnfSingle    map[uint64]genericStagedSlot
	bgUnfMulti     map[uint64][]genericStagedSlot

	// O(1) Pass 2 masked-exact index preserving recorded order (recOrd) and
	// TCP chunk-coalescing independence via maskedPieceMask + maskedAll.
	maskedFilteredByPiece map[uint64][]genericMaskedPieceEntry
	maskedOwnUnfByPiece   map[uint64][]genericMaskedPieceEntry
	maskedBgUnfByPiece    map[uint64][]genericMaskedPieceEntry
	maskedFilteredFall    []genericMaskedPieceEntry
	maskedOwnUnfFall      []genericMaskedPieceEntry
	maskedBgUnfFall       []genericMaskedPieceEntry
	maskedFilteredAll     []genericMaskedPieceEntry
	maskedOwnUnfAll       []genericMaskedPieceEntry
	maskedBgUnfAll        []genericMaskedPieceEntry
	maskedFiltPieceMask   uint64
	maskedOwnPieceMask    uint64
	maskedBgPieceMask     uint64
	hasNoiseFiltered      bool
	hasNoiseOwnUnf        bool
	hasNoiseBgUnf         bool
	hasUnmaskedOwn        bool
	tdsLogin7             []*models.Mock
	tdsPrelogin           []*models.Mock

	mu                sync.Mutex
	gone              []bool
	firstFiltered     int
	firstOwnUnf       int
	firstOwnAll       int
	firstBgUnf        int
	multiCursor       map[uint64]int
	bgMultiDiffResp   map[uint64]bool
	bgMultiPollCursor map[uint64]int

	ownLeafMu       sync.Mutex
	ownLeafIdx      *genericBucketLeafIndex
	ownLeafBuilding chan struct{}

	nonExactOutsideOnce sync.Once
	nonExactOutsideSet  map[*models.Mock]bool
	nonExactOutsideList []*models.Mock

	sameCallOnce sync.Once
	sameCallIdx  *genericSameCallIndex

	prefixExactOnce  sync.Once
	prefixSpecsExact []recordedSpec

	// Non-exact consume carryover guards: when ExactServing is off, each
	// UpdateUnFilteredMock/DeleteFilteredMock bumps StagingGeneration by
	// 1-2 without changing OutsidePoolRevision or WindowSnapshot. Tracking
	// own consumes on the echo state lets concurrent callers share one build
	// while any external restage or window change misses immediately.
	nonExact             bool
	nonExactBaseGen      uint64
	nonExactBaseConsumes uint64
	nonExactOutRev       uint64
	nonExactWinSig       genericWindowSig
}

// nonExactOutsidePartition partitions ALL recordings in s.ownAll (from index 0,
// including already-used entries before firstOwnAll) once per snapshot into the
// set and slice of recordings belonging to no test window. Keeping this cached
// on the snapshot avoids per-call ownership recomputation and lets default-mode
// writes keep ownLeafHint active via skipFn while giving the pause guard the
// complete outside history.
func (s *genericStagedSnapshot) nonExactOutsidePartition(db integrations.MockMemDb) (map[*models.Mock]bool, []*models.Mock) {
	if s == nil {
		return nil, nil
	}
	s.nonExactOutsideOnce.Do(func() {
		var out []*models.Mock
		var outSet map[*models.Mock]bool
		for _, m := range s.ownAll {
			if m == nil {
				continue
			}
			if genericOutsideMockBelongsToNoTest(db, m) {
				if outSet == nil {
					outSet = make(map[*models.Mock]bool)
				}
				outSet[m] = true
				out = append(out, m)
			}
		}
		s.nonExactOutsideSet = outSet
		s.nonExactOutsideList = out
	})
	return s.nonExactOutsideSet, s.nonExactOutsideList
}

type genericSameCallSlot struct {
	idx  int
	mock *models.Mock
}

type genericSameCallIndex struct {
	seed   maphash.Seed
	byRaw  map[uint64][]genericSameCallSlot
	byNorm map[uint64][]genericSameCallSlot
}

type genericWindowSig struct {
	active         bool
	firstTestFired bool
	reached        int
}

func genericWindowSigOf(db integrations.MockMemDb) genericWindowSig {
	if db == nil {
		return genericWindowSig{}
	}
	root := unwrapGenericBaseDB(db)
	if root == nil {
		root = db
	}
	ws := root.WindowSnapshot()
	sig := genericWindowSig{
		active:         ws.Active,
		firstTestFired: ws.FirstTestFired,
	}
	if rp, ok := root.(integrations.RunPlacer); ok {
		sig.reached = rp.RunPlace().Reached
	}
	return sig
}

func (s *genericDynamicEchoState) beginNonExactConsume() func(ok bool) {
	if s == nil {
		return func(bool) {}
	}
	s.nonExactConsumeInFlight.Add(1)
	return func(ok bool) {
		if ok {
			s.nonExactConsumes.Add(1)
		}
		s.nonExactConsumeInFlight.Add(-1)
	}
}

func (s *genericStagedSnapshot) nonExactGenAllowed(gen uint64, echo *genericDynamicEchoState) bool {
	if s == nil || echo == nil || !s.nonExact {
		return false
	}
	cur := echo.nonExactConsumes.Load()
	inFlight := echo.nonExactConsumeInFlight.Load()
	if inFlight < 0 {
		inFlight = 0
	}
	var delta uint64
	if cur > s.nonExactBaseConsumes {
		delta = cur - s.nonExactBaseConsumes
	}
	// Each consume on MockManager bumps stagedByKind by at most 2.
	// Callers that sampled gen before a concurrent consume bumped postGen
	// (gen < nonExactBaseGen) still match the same (scope, outRev, winSig)
	// snapshot and reuse this strictly fresher build.
	allowed := s.nonExactBaseGen + (delta+uint64(inFlight))*2
	return gen <= allowed
}

func (s *genericDynamicEchoState) waitInFlightLiveTakes(maxWait time.Duration) bool {
	if s == nil || s.inFlightLiveTakes.Load() <= 0 {
		return false
	}
	deadline := time.Now().Add(maxWait)
	for s.inFlightLiveTakes.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(500 * time.Microsecond)
	}
	return true
}

type genericStagedBuildCall struct {
	done chan struct{}
	snap *genericStagedSnapshot
	err  error
}

type genericNonExactSnapKey struct {
	scope  genericDynamicScopeKey
	outRev uint64
	winSig genericWindowSig
}

func (s *genericStagedSnapshot) ownLeafHint(baseOffset int, echo *genericDynamicEchoState, echoEpoch uint64) *genericLeafIndexHint {
	if s == nil || len(s.ownAll) <= 32 {
		return nil
	}
	return &genericLeafIndexHint{
		baseOffset: baseOffset,
		getIfBuilt: func() *genericBucketLeafIndex {
			s.ownLeafMu.Lock()
			idx := s.ownLeafIdx
			s.ownLeafMu.Unlock()
			return idx
		},
		getOrBuild: func(ctx context.Context) *genericBucketLeafIndex {
			for {
				s.ownLeafMu.Lock()
				if s.ownLeafIdx != nil {
					idx := s.ownLeafIdx
					s.ownLeafMu.Unlock()
					return idx
				}
				if ch := s.ownLeafBuilding; ch != nil {
					s.ownLeafMu.Unlock()
					if ctx != nil {
						select {
						case <-ch:
						case <-ctx.Done():
							return nil
						}
					} else {
						<-ch
					}
					continue
				}
				ch := make(chan struct{})
				s.ownLeafBuilding = ch
				s.ownLeafMu.Unlock()
				built, ok := buildGenericBucketLeafIndex(ctx, s.ownAll, echo, echoEpoch)
				s.ownLeafMu.Lock()
				if ok && built != nil && s.ownLeafIdx == nil {
					s.ownLeafIdx = built
					genericStagedOwnLeafBuilds.Add(1)
				}
				idx := s.ownLeafIdx
				if s.ownLeafBuilding == ch {
					s.ownLeafBuilding = nil
				}
				close(ch)
				s.ownLeafMu.Unlock()
				return idx
			}
		},
	}
}

func hashMaskedPieceKey(numPieces, pieceIdx int, pieceBytes []byte) uint64 {
	var h maphash.Hash
	h.SetSeed(exchangeSeed)
	var meta [8]byte
	binary.LittleEndian.PutUint32(meta[0:4], uint32(numPieces))
	binary.LittleEndian.PutUint32(meta[4:8], uint32(pieceIdx))
	_, _ = h.Write(meta[:])
	_, _ = h.Write(pieceBytes)
	return h.Sum64()
}

func pieceCountBit(n int) uint64 {
	if n <= 0 || n >= 63 {
		return 1 << 63
	}
	return uint64(1) << uint(n)
}

func decodeUnmaskedPieceBytes(p models.Payload, nc *util.NoiseChecker) ([]byte, bool) {
	if len(p.Message) != 1 {
		return nil, false
	}
	msg := p.Message[0]
	if nc.IsNoisy(msg.Data) {
		return nil, false
	}
	if msg.Type == models.String && nc.IsNoisyWithin(msg.Data) {
		return nil, false
	}
	switch msg.Type {
	case models.String:
		return []byte(msg.Data), true
	case binaryPayload:
		if exceedsBase64DecodedLimit(msg.Data, maxGenericDynamicValBytes) {
			return nil, false
		}
		dec, err := util.DecodeBase64(msg.Data)
		if err != nil {
			return nil, false
		}
		return dec, true
	default:
		return nil, false
	}
}

func indexMaskedMockEntry(m *models.Mock, recOrd int, nc *util.NoiseChecker, byPiece map[uint64][]genericMaskedPieceEntry, fall *[]genericMaskedPieceEntry, all *[]genericMaskedPieceEntry, pieceMask *uint64) {
	if nc == nil {
		nc = util.NewNoiseChecker(m.Noise)
	}
	if hasWholeMaskedBinaryPiece(m.Spec.GenericRequests, nc) {
		return
	}
	entry := genericMaskedPieceEntry{mock: m, recOrd: recOrd}
	recs := m.Spec.GenericRequests
	if len(recs) > 0 {
		if b, ok := decodeUnmaskedPieceBytes(recs[0], nc); ok && len(b) > 0 {
			n := min(len(b), 8)
			copy(entry.headAnchor[:n], b[:n])
			entry.headLen = uint8(n)
		}
		if b, ok := decodeUnmaskedPieceBytes(recs[len(recs)-1], nc); ok && len(b) > 0 {
			n := min(len(b), 8)
			copy(entry.tailAnchor[:n], b[len(b)-n:])
			entry.tailLen = uint8(n)
		}
	}
	*pieceMask |= pieceCountBit(len(recs))
	*all = append(*all, entry)
	indexed := false
	for idx, p := range recs {
		b, ok := decodeUnmaskedPieceBytes(p, nc)
		if !ok {
			continue
		}
		k := hashMaskedPieceKey(len(recs), idx, b)
		byPiece[k] = append(byPiece[k], entry)
		indexed = true
		break
	}
	if !indexed {
		*fall = append(*fall, entry)
	}
}

func (snap *genericStagedSnapshot) isGone(m *models.Mock) bool {
	if snap == nil || m == nil {
		return false
	}
	slot, ok := snap.mockSlot[m]
	if !ok {
		return false
	}
	snap.mu.Lock()
	g := snap.gone[slot]
	snap.mu.Unlock()
	return g
}

func (snap *genericStagedSnapshot) markGone(m *models.Mock) {
	if snap == nil || m == nil {
		return
	}
	slot, ok := snap.mockSlot[m]
	if !ok {
		return
	}
	snap.mu.Lock()
	snap.gone[slot] = true
	for snap.firstFiltered < len(snap.filtered) {
		if !snap.gone[snap.mockSlot[snap.filtered[snap.firstFiltered]]] {
			break
		}
		snap.firstFiltered++
	}
	for snap.firstOwnUnf < len(snap.ownUnf) {
		if !snap.gone[snap.mockSlot[snap.ownUnf[snap.firstOwnUnf]]] {
			break
		}
		snap.firstOwnUnf++
	}
	for snap.firstOwnAll < len(snap.ownAll) {
		if !snap.gone[snap.mockSlot[snap.ownAll[snap.firstOwnAll]]] {
			break
		}
		snap.firstOwnAll++
	}
	for snap.firstBgUnf < len(snap.bgUnf) {
		if !snap.gone[snap.mockSlot[snap.bgUnf[snap.firstBgUnf]]] {
			break
		}
		snap.firstBgUnf++
	}
	snap.mu.Unlock()
}

func (snap *genericStagedSnapshot) cursors() (ff, fo, fa, fb int) {
	if snap == nil {
		return 0, 0, 0, 0
	}
	snap.mu.Lock()
	ff, fo, fa, fb = snap.firstFiltered, snap.firstOwnUnf, snap.firstOwnAll, snap.firstBgUnf
	snap.mu.Unlock()
	return ff, fo, fa, fb
}

func hashTaggedSameCallBytes(seed maphash.Seed, tag byte, extra int, b []byte) uint64 {
	var h maphash.Hash
	h.SetSeed(seed)
	var hdr [5]byte
	hdr[0] = tag
	binary.LittleEndian.PutUint32(hdr[1:5], uint32(extra))
	_, _ = h.Write(hdr[:])
	_, _ = h.Write(b)
	return h.Sum64()
}

func (snap *genericStagedSnapshot) getPrefixSpecsExact() []recordedSpec {
	if snap == nil {
		return nil
	}
	snap.prefixExactOnce.Do(func() {
		total := len(snap.ownAll) + len(snap.bgUnf)
		if total == 0 {
			return
		}
		specs := make([]recordedSpec, 0, total)
		for _, m := range snap.ownAll {
			if sp, ok := buildRecordedSpec(m, true); ok {
				specs = append(specs, sp)
			}
		}
		for _, m := range snap.bgUnf {
			if sp, ok := buildRecordedSpec(m, true); ok {
				specs = append(specs, sp)
			}
		}
		snap.prefixSpecsExact = specs
	})
	return snap.prefixSpecsExact
}

func (snap *genericStagedSnapshot) getOrBuildSameCallIndex() *genericSameCallIndex {
	snap.sameCallOnce.Do(func() {
		idx := &genericSameCallIndex{
			seed:   maphash.MakeSeed(),
			byRaw:  make(map[uint64][]genericSameCallSlot, len(snap.ownAll)),
			byNorm: make(map[uint64][]genericSameCallSlot, len(snap.ownAll)),
		}
		for i, cand := range snap.ownAll {
			if cand == nil || len(cand.Spec.GenericRequests) == 0 || len(cand.Spec.GenericResponses) == 0 || models.IsMessageDelivery(cand) {
				continue
			}
			raw, okRaw := recordedPayloadsBytes(cand.Spec.GenericRequests, 64*1024)
			if !okRaw || len(raw) == 0 {
				continue
			}
			slot := genericSameCallSlot{idx: i, mock: cand}
			rk := maphash.Bytes(idx.seed, raw)
			idx.byRaw[rk] = append(idx.byRaw[rk], slot)
			if norm, ok := normalizeAMQPSetupForColdCache(raw); ok {
				k := hashTaggedSameCallBytes(idx.seed, 1, 0, norm)
				idx.byNorm[k] = append(idx.byNorm[k], slot)
			}
			if norm, ts, ok := normalizeCQLForColdCache(raw); ok {
				k := hashTaggedSameCallBytes(idx.seed, 2, len(ts), norm)
				idx.byNorm[k] = append(idx.byNorm[k], slot)
			}
			if op, okOp := parseLDAPBERRequestOp(raw); okOp && (op == 0x60 || op == 0x63 || op == 0x6e) {
				if norm, ok := normalizeLDAPMessageID(raw); ok {
					k := hashTaggedSameCallBytes(idx.seed, 3, 0, norm)
					idx.byNorm[k] = append(idx.byNorm[k], slot)
				}
			}
			if norm, ok := normalizeClickHouseQueryForColdCache(raw); ok {
				k := hashTaggedSameCallBytes(idx.seed, 4, 0, norm)
				idx.byNorm[k] = append(idx.byNorm[k], slot)
			}
			if norm, ok := normalizeBoltBookmarksForColdCache(raw); ok {
				k := hashTaggedSameCallBytes(idx.seed, 5, 0, norm)
				idx.byNorm[k] = append(idx.byNorm[k], slot)
			}
			if norm, ok := normalizeTDSForColdCache(raw); ok {
				k := hashTaggedSameCallBytes(idx.seed, 6, 0, norm)
				idx.byNorm[k] = append(idx.byNorm[k], slot)
			}
			if norm, ok := normalizeMemcachedBinaryReadForColdCache(raw); ok {
				k := hashTaggedSameCallBytes(idx.seed, 7, 0, norm)
				idx.byNorm[k] = append(idx.byNorm[k], slot)
			}
		}
		snap.sameCallIdx = idx
	})
	return snap.sameCallIdx
}

func (snap *genericStagedSnapshot) findNextUnusedSameRecordedCall(answered *models.Mock, fa int, refused map[any]struct{}) *models.Mock {
	if snap == nil || answered == nil || len(answered.Spec.GenericRequests) == 0 || fa >= len(snap.ownAll) {
		return nil
	}
	if len(snap.ownAll) <= 32 {
		return findNextUnusedSameRecordedCall(answered, snap.ownAll[fa:], func(m *models.Mock) bool {
			return snap.isGone(m) || isRefusedMock(refused, m)
		})
	}
	ansRaw, okAns := recordedPayloadsBytes(answered.Spec.GenericRequests, 64*1024)
	if !okAns || len(ansRaw) == 0 {
		return nil
	}
	idx := snap.getOrBuildSameCallIndex()
	if idx == nil {
		return nil
	}
	bestIdx := len(snap.ownAll)
	var bestMock *models.Mock
	checkBucket := func(bucket []genericSameCallSlot, verify func(candRaw []byte) bool) {
		for _, sl := range bucket {
			if sl.idx < fa {
				continue
			}
			if sl.idx >= bestIdx {
				break
			}
			cand := sl.mock
			if cand == nil || cand == answered || snap.isGone(cand) || isRefusedMock(refused, cand) {
				continue
			}
			candRaw, okC := recordedPayloadsBytes(cand.Spec.GenericRequests, 64*1024)
			if !okC || len(candRaw) == 0 {
				continue
			}
			if verify(candRaw) {
				bestIdx = sl.idx
				bestMock = cand
				break
			}
		}
	}
	checkBucket(idx.byRaw[maphash.Bytes(idx.seed, ansRaw)], func(candRaw []byte) bool {
		return bytes.Equal(ansRaw, candRaw)
	})
	if ansNorm, ok := normalizeAMQPSetupForColdCache(ansRaw); ok {
		k := hashTaggedSameCallBytes(idx.seed, 1, 0, ansNorm)
		checkBucket(idx.byNorm[k], func(candRaw []byte) bool {
			cn, okC := normalizeAMQPSetupForColdCache(candRaw)
			return okC && bytes.Equal(ansNorm, cn)
		})
	}
	if ansNorm, ansTS, ok := normalizeCQLForColdCache(ansRaw); ok {
		k := hashTaggedSameCallBytes(idx.seed, 2, len(ansTS), ansNorm)
		checkBucket(idx.byNorm[k], func(candRaw []byte) bool {
			cn, cts, okC := normalizeCQLForColdCache(candRaw)
			return okC && len(cts) == len(ansTS) && bytes.Equal(ansNorm, cn)
		})
	}
	if op, okOp := parseLDAPBERRequestOp(ansRaw); okOp && (op == 0x60 || op == 0x63 || op == 0x6e) {
		if ansNorm, ok := normalizeLDAPMessageID(ansRaw); ok {
			k := hashTaggedSameCallBytes(idx.seed, 3, 0, ansNorm)
			checkBucket(idx.byNorm[k], func(candRaw []byte) bool {
				cn, okC := normalizeLDAPMessageID(candRaw)
				return okC && bytes.Equal(ansNorm, cn)
			})
		}
	}
	if ansNorm, ok := normalizeClickHouseQueryForColdCache(ansRaw); ok {
		k := hashTaggedSameCallBytes(idx.seed, 4, 0, ansNorm)
		checkBucket(idx.byNorm[k], func(candRaw []byte) bool {
			cn, okC := normalizeClickHouseQueryForColdCache(candRaw)
			return okC && bytes.Equal(ansNorm, cn)
		})
	}
	if ansNorm, ok := normalizeBoltBookmarksForColdCache(ansRaw); ok {
		k := hashTaggedSameCallBytes(idx.seed, 5, 0, ansNorm)
		checkBucket(idx.byNorm[k], func(candRaw []byte) bool {
			cn, okC := normalizeBoltBookmarksForColdCache(candRaw)
			return okC && bytes.Equal(ansNorm, cn)
		})
	}
	if ansNorm, ok := normalizeTDSForColdCache(ansRaw); ok {
		k := hashTaggedSameCallBytes(idx.seed, 6, 0, ansNorm)
		checkBucket(idx.byNorm[k], func(candRaw []byte) bool {
			cn, okC := normalizeTDSForColdCache(candRaw)
			return okC && bytes.Equal(ansNorm, cn)
		})
	}
	if ansNorm, ok := normalizeMemcachedBinaryReadForColdCache(ansRaw); ok {
		k := hashTaggedSameCallBytes(idx.seed, 7, 0, ansNorm)
		checkBucket(idx.byNorm[k], func(candRaw []byte) bool {
			cn, okC := normalizeMemcachedBinaryReadForColdCache(candRaw)
			return okC && bytes.Equal(ansNorm, cn)
		})
	}
	return bestMock
}

func (snap *genericStagedSnapshot) findNormalizedReadMatch(reqBuff [][]byte, fa int, baseOpts dynamicval.Options, refused map[any]struct{}) (*models.Mock, bool) {
	if snap == nil || fa >= len(snap.ownAll) {
		return nil, false
	}
	if len(snap.ownAll) <= 32 {
		return findNormalizedReadMatch(snap.ownAll[fa:], reqBuff, baseOpts, func(m *models.Mock) bool {
			return snap.isGone(m) || isRefusedMock(refused, m)
		})
	}
	probe, ok := prepareNormalizedLiveReadProbe(reqBuff)
	if !ok || (!probe.hasAMQPNorm && !probe.hasCQLNorm && !probe.hasLDAPNorm && !probe.hasBoltNorm && !probe.hasCHNorm && !probe.hasTDSNorm && !probe.hasMCBinNorm) {
		return nil, false
	}
	idx := snap.getOrBuildSameCallIndex()
	if idx == nil {
		return nil, false
	}
	bestIdx := len(snap.ownAll)
	var bestMock *models.Mock
	firstIdx := len(snap.ownAll)
	var firstMock *models.Mock
	scanBucket := func(bucket []genericSameCallSlot) {
		for _, sl := range bucket {
			if sl.idx < fa {
				continue
			}
			if sl.idx >= bestIdx {
				break
			}
			m := sl.mock
			if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 ||
				genericMockHasRequestMask(m) || models.IsMessageDelivery(m) ||
				snap.isGone(m) || isRefusedMock(refused, m) {
				continue
			}
			recRaw, okRec := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
			if !okRec {
				continue
			}
			if probe.matchesRaw(recRaw, m.Spec.ReqTimestampMock, baseOpts) {
				if !probe.hasCQLNorm || fitIDMatchScore(recRaw, probe.raw) == 4 {
					bestIdx = sl.idx
					bestMock = m
					break
				}
				if sl.idx < firstIdx {
					firstIdx = sl.idx
					firstMock = m
				}
			}
		}
	}
	if probe.hasAMQPNorm {
		scanBucket(idx.byNorm[hashTaggedSameCallBytes(idx.seed, 1, 0, probe.amqpNorm)])
	}
	if probe.hasCQLNorm {
		scanBucket(idx.byNorm[hashTaggedSameCallBytes(idx.seed, 2, len(probe.cqlTS), probe.cqlNorm)])
	}
	if probe.hasLDAPNorm {
		scanBucket(idx.byNorm[hashTaggedSameCallBytes(idx.seed, 3, 0, probe.ldapNorm)])
	}
	if probe.hasCHNorm {
		scanBucket(idx.byNorm[hashTaggedSameCallBytes(idx.seed, 4, 0, probe.chNorm)])
	}
	if probe.hasBoltNorm {
		scanBucket(idx.byNorm[hashTaggedSameCallBytes(idx.seed, 5, 0, probe.boltNorm)])
	}
	if probe.hasTDSNorm {
		scanBucket(idx.byNorm[hashTaggedSameCallBytes(idx.seed, 6, 0, probe.tdsNorm)])
	}
	if probe.hasMCBinNorm {
		scanBucket(idx.byNorm[hashTaggedSameCallBytes(idx.seed, 7, 0, probe.mcBinNorm)])
	}
	if bestMock != nil {
		return bestMock, true
	}
	if firstMock != nil {
		return firstMock, true
	}
	return nil, false
}

func (snap *genericStagedSnapshot) pickLiteralByRecorded(single map[uint64]genericStagedSlot, multi map[uint64][]genericStagedSlot, recKey uint64, target *models.Mock, refused map[any]struct{}) *models.Mock {
	if target == nil || (len(single) == 0 && len(multi) == 0) {
		return nil
	}
	if s, ok := single[recKey]; ok && s.mock != nil && s.mock != target {
		snap.mu.Lock()
		g := snap.gone[s.slot]
		snap.mu.Unlock()
		if !g && (refused == nil || !isRefusedMock(refused, s.mock)) {
			if sameRequests(s.mock.Spec.GenericRequests, target.Spec.GenericRequests) {
				return s.mock
			}
		}
	}
	if multi == nil {
		return nil
	}
	bucket := multi[recKey]
	for _, s := range bucket {
		if s.mock == nil || s.mock == target || (refused != nil && isRefusedMock(refused, s.mock)) {
			continue
		}
		snap.mu.Lock()
		g := snap.gone[s.slot]
		snap.mu.Unlock()
		if g {
			continue
		}
		if sameRequests(s.mock.Spec.GenericRequests, target.Spec.GenericRequests) {
			return s.mock
		}
	}
	return nil
}

func sameGenericResponses(a, b []models.Payload) bool {
	return sameRequests(a, b)
}

// pickLiteralBgRead picks a literal-matching background read from snap.
// When multiple matching recordings share the key with differing answers
// (e.g. poll states A1 -> A2 -> A3), it steps through unused recordings in
// recorded order and repeats the last matching recording once all are served.
// When all matching recordings share one answer, it stays on the O(1)
// repeatable-read fast path.
func (snap *genericStagedSnapshot) pickLiteralBgRead(
	mockDb integrations.MockMemDb,
	reqKey uint64,
	sentReq *sentRequest,
	reqBuff [][]byte,
	refused map[any]struct{},
	nowClock time.Time,
	mockReplay bool,
) (matched *models.Mock, answersDiffer bool, newlyClaimed bool) {
	// Check bgUnfMulti FIRST: insertLiteralSlot keeps the first entry in
	// bgUnfSingle even when multiple recordings share reqKey in bgUnfMulti.
	if snap.bgUnfMulti != nil {
		if bucket := snap.bgUnfMulti[reqKey]; len(bucket) > 0 {
			snap.mu.Lock()
			diff, checked := snap.bgMultiDiffResp[reqKey]
			if !checked {
				var firstResp []models.Payload
				hasFirst := false
				for _, s := range bucket {
					if s.mock == nil {
						continue
					}
					if !hasFirst {
						firstResp = s.mock.Spec.GenericResponses
						hasFirst = true
					} else if !sameGenericResponses(firstResp, s.mock.Spec.GenericResponses) {
						diff = true
						break
					}
				}
				if snap.bgMultiDiffResp == nil {
					snap.bgMultiDiffResp = make(map[uint64]bool, 8)
				}
				snap.bgMultiDiffResp[reqKey] = diff
			}
			cursor := 0
			if diff && snap.bgMultiPollCursor != nil {
				cursor = snap.bgMultiPollCursor[reqKey]
				if cursor < 0 || cursor > len(bucket) {
					cursor = 0
				}
			}
			snap.mu.Unlock()

			if !diff {
				m := snap.pickLiteral(nil, snap.bgUnfMulti, reqKey, sentReq, refused)
				return m, false, false
			}

			// when multiple differing answers exist
			// across pauses, try recordings from the present pause first;
			// fall back to full recorded order only if none is in curPause.
			if !mockReplay && mockDb != nil {
				if curP, schedP, hasP := integrations.CurrentPauseIndex(unwrapGenericRootDB(mockDb)); hasP && schedP != nil && curP > 0 {
					var lastCur *models.Mock
					for i := 0; i < len(bucket); i++ {
						m := bucket[i].mock
						if m == nil || (refused != nil && isRefusedMock(refused, m)) {
							continue
						}
						if rp, placed := integrations.RecordingPauseIndex(schedP, m); !placed || rp != curP {
							continue
						}
						if !sentReq.isRecorded(m.Spec.GenericRequests, nil, true) {
							continue
						}
						lastCur = m
						if isOutsideServedOnDB(mockDb, m) || integrations.IsRecordingUsed(mockDb, m) {
							continue
						}
						if tryClaimOutsideServedOnDB(mockDb, m) {
							return m, true, true
						}
					}
					if lastCur != nil {
						return lastCur, true, false
					}
					// If all present-pause poll rows were consumed into
					// SpentBackground on earlier calls, repeat the last
					// present-pause answer instead of falling back to an
					// earlier pause.
					if spentBg := integrations.SpentBackground(mockDb, models.GENERIC); len(spentBg) > 0 {
						for i := len(spentBg) - 1; i >= 0; i-- {
							m := spentBg[i]
							if m == nil || (refused != nil && isRefusedMock(refused, m)) {
								continue
							}
							if rp, placed := integrations.RecordingPauseIndex(schedP, m); !placed || rp != curP {
								continue
							}
							if sentReq.isRecorded(m.Spec.GenericRequests, nil, true) {
								return m, true, false
							}
						}
					}
				}
			}

			var lastEligible *models.Mock
			for i := cursor; i < len(bucket); i++ {
				m := bucket[i].mock
				if m == nil || (refused != nil && isRefusedMock(refused, m)) {
					continue
				}
				if !sentReq.isRecorded(m.Spec.GenericRequests, nil, true) {
					continue
				}
				lastEligible = m
				if isOutsideServedOnDB(mockDb, m) || integrations.IsRecordingUsed(mockDb, m) {
					continue
				}
				if tryClaimOutsideServedOnDB(mockDb, m) {
					if refused == nil {
						snap.mu.Lock()
						if snap.bgMultiPollCursor == nil {
							snap.bgMultiPollCursor = make(map[uint64]int, 8)
						}
						if i+1 > snap.bgMultiPollCursor[reqKey] {
							snap.bgMultiPollCursor[reqKey] = i + 1
						}
						snap.mu.Unlock()
					}
					return m, true, true
				}
			}
			if lastEligible == nil && cursor > 0 {
				for i := len(bucket) - 1; i >= 0; i-- {
					m := bucket[i].mock
					if m == nil || (refused != nil && isRefusedMock(refused, m)) {
						continue
					}
					if !sentReq.isRecorded(m.Spec.GenericRequests, nil, true) {
						continue
					}
					lastEligible = m
					break
				}
			}
			return lastEligible, lastEligible != nil, false
		}
	}
	if s, ok := snap.bgUnfSingle[reqKey]; ok && s.mock != nil {
		snap.mu.Lock()
		g := snap.gone[s.slot]
		snap.mu.Unlock()
		if !g && (refused == nil || !isRefusedMock(refused, s.mock)) &&
			sentReq.isRecorded(s.mock.Spec.GenericRequests, nil, true) {
			return s.mock, false, false
		}
	}
	return nil, false, false
}

func (snap *genericStagedSnapshot) pickLiteral(single map[uint64]genericStagedSlot, multi map[uint64][]genericStagedSlot, reqKey uint64, req *sentRequest, refused map[any]struct{}) *models.Mock {
	if len(single) == 0 && len(multi) == 0 {
		return nil
	}
	if s, ok := single[reqKey]; ok && s.mock != nil {
		snap.mu.Lock()
		g := snap.gone[s.slot]
		snap.mu.Unlock()
		if !g && (refused == nil || !isRefusedMock(refused, s.mock)) {
			if req.isRecorded(s.mock.Spec.GenericRequests, nil, true) {
				return s.mock
			}
		}
	}
	if multi == nil {
		return nil
	}
	bucket := multi[reqKey]
	if len(bucket) == 0 {
		return nil
	}
	// Advance a per-bucket cursor past leading gone slots so N identical literal
	// recordings run in O(1) amortized instead of O(N^2), holding snap.mu once
	// per call to find the first non-gone, non-refused candidate. Every staged
	// mock has a unique slot index across filtered/ownUnf/bgUnf, so
	// bucket[0].slot uniquely identifies this bucket with zero collisions.
	cursorKey := uint64(bucket[0].slot)
	for {
		snap.mu.Lock()
		start := snap.multiCursor[cursorKey]
		if start > len(bucket) {
			start = 0
		}
		for start < len(bucket) && (bucket[start].mock == nil || snap.gone[bucket[start].slot]) {
			start++
		}
		if start > 0 {
			if snap.multiCursor == nil {
				snap.multiCursor = make(map[uint64]int, 8)
			}
			snap.multiCursor[cursorKey] = start
		}
		var cand *models.Mock
		nextIdx := start
		for nextIdx < len(bucket) {
			s := bucket[nextIdx]
			nextIdx++
			if s.mock == nil || snap.gone[s.slot] {
				continue
			}
			if refused != nil && isRefusedMock(refused, s.mock) {
				continue
			}
			cand = s.mock
			break
		}
		snap.mu.Unlock()
		if cand == nil {
			return nil
		}
		if req.isRecorded(cand.Spec.GenericRequests, nil, true) {
			return cand
		}
		// Rare hash-key collision: continue checking the remaining entries in
		// this bucket sequentially without mutating the shared cursor.
		for i := nextIdx; i < len(bucket); i++ {
			s := bucket[i]
			if s.mock == nil {
				continue
			}
			if refused != nil && isRefusedMock(refused, s.mock) {
				continue
			}
			snap.mu.Lock()
			g := snap.gone[s.slot]
			snap.mu.Unlock()
			if g {
				continue
			}
			if req.isRecorded(s.mock.Spec.GenericRequests, nil, true) {
				return s.mock
			}
		}
		return nil
	}
}

func chunksHeadTail8(reqBuff [][]byte) (head [8]byte, headN int, tail [8]byte, tailN int) {
	for _, c := range reqBuff {
		for _, b := range c {
			if headN >= 8 {
				break
			}
			head[headN] = b
			headN++
		}
		if headN >= 8 {
			break
		}
	}
	var rev [8]byte
	for ci := len(reqBuff) - 1; ci >= 0 && tailN < 8; ci-- {
		c := reqBuff[ci]
		for bi := len(c) - 1; bi >= 0 && tailN < 8; bi-- {
			rev[tailN] = c[bi]
			tailN++
		}
	}
	for i := 0; i < tailN; i++ {
		tail[i] = rev[tailN-1-i]
	}
	return head, headN, tail, tailN
}

func isRefusedMock(refused map[any]struct{}, m *models.Mock) bool {
	if len(refused) == 0 {
		return false
	}
	_, skip := refused[genericRefusedKey(m)]
	return skip
}

func reqBuffLooksLikeJSON(reqBuff [][]byte) bool {
	for _, piece := range reqBuff {
		for _, b := range piece {
			if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
				continue
			}
			return b == '{' || b == '['
		}
	}
	return false
}

func (snap *genericStagedSnapshot) pickMasked(byPiece map[uint64][]genericMaskedPieceEntry, fall []genericMaskedPieceEntry, all []genericMaskedPieceEntry, pieceMask uint64, hasNoise bool, bucketTotal int, reqBuff [][]byte, req *sentRequest, refused map[any]struct{}) *models.Mock {
	if !hasNoise {
		return nil
	}
	// A noise mark only decides whether a recording MAY fit; ranking runs as
	// if no field were marked. Short-circuit in O(1) only when every entry in
	// this bucket is whole-piece masked (zero unmarked siblings to compete
	// with), the live call is not a structured JSON object/array (where
	// partial leaf equality ranks candidates), and the live call carries no
	// date/time candidate; otherwise defer to Door (d) full unified ranking.
	if len(all) < bucketTotal || reqBuffLooksLikeJSON(reqBuff) {
		return nil
	}
	for _, piece := range reqBuff {
		if reqBytesContainDateCandidate(piece) {
			return nil
		}
	}
	liveHead, liveHeadN, liveTail, liveTailN := chunksHeadTail8(reqBuff)
	bestOrd := int(^uint(0) >> 1)
	var bestMock *models.Mock
	tryEntry := func(e genericMaskedPieceEntry) {
		if e.recOrd >= bestOrd {
			return
		}
		// Exact prefix/suffix anchor filter (holds across arbitrary TCP
		// rechunking because an unmasked first/last recorded piece must match
		// the joined live stream's leading/trailing bytes verbatim).
		if e.headLen > 0 {
			hn := int(e.headLen)
			if liveHeadN < hn || !bytes.Equal(liveHead[:hn], e.headAnchor[:hn]) {
				return
			}
		}
		if e.tailLen > 0 {
			tn := int(e.tailLen)
			if liveTailN < tn || !bytes.Equal(liveTail[liveTailN-tn:liveTailN], e.tailAnchor[:tn]) {
				return
			}
		}
		if snap.isGone(e.mock) {
			return
		}
		if isRefusedMock(refused, e.mock) {
			return
		}
		if req.isRecordedMasked(e.mock.Spec.GenericRequests, util.NewNoiseChecker(e.mock.Noise)) {
			bestOrd = e.recOrd
			bestMock = e.mock
		}
	}
	if len(byPiece) > 0 && len(reqBuff) > 0 {
		for idx, piece := range reqBuff {
			k := hashMaskedPieceKey(len(reqBuff), idx, piece)
			for _, e := range byPiece[k] {
				tryEntry(e)
			}
		}
	}
	for _, e := range fall {
		tryEntry(e)
	}
	// If TCP coalescing/splitting could match another recorded masked mock with
	// a different chunk boundary or chunk count, scan `all` so recorded order
	// stays exact.
	liveBit := pieceCountBit(len(reqBuff))
	if pieceMask != 0 && (len(reqBuff) >= 2 || (pieceMask&^liveBit) != 0) {
		for _, e := range all {
			tryEntry(e)
		}
	}
	return bestMock
}

type genericEchoReadySnap struct {
	epoch    uint64
	fromGen  bool
	hasScope bool
	scopeKey genericDynamicScopeKey
}

type genericDynamicEchoState struct {
	mu                            sync.Mutex
	readySnap                     atomic.Pointer[genericEchoReadySnap]
	hasAnyBindings                atomic.Bool
	hasServedBg                   atomic.Bool
	hasWholeConsumedOwn           atomic.Bool
	epoch                         uint64
	epochFromGen                  bool
	parsed                        map[*models.Mock]*preparedGenericPayload
	parsedBySig                   map[genericPrepSigKey]*preparedGenericPayload
	parsedBytes                   int
	noiseCheckers                 map[string]*util.NoiseChecker
	scopes                        map[genericDynamicScopeKey]*genericDynamicScopeBindings
	scopeOrder                    []genericDynamicScopeKey
	amqpUnitUsed                  map[string][]bool
	stagedSnaps                   map[genericStagedSnapKey]*genericStagedSnapshot
	stagedSnapOrder               []genericStagedSnapKey
	stagedSnapInFlight            map[genericStagedSnapKey]*genericStagedBuildCall
	nonExactSnaps                 map[genericNonExactSnapKey]*genericStagedSnapshot
	nonExactSnapOrder             []genericNonExactSnapKey
	nonExactInFlight              map[genericNonExactSnapKey]*genericStagedBuildCall
	nonExactConsumes              atomic.Uint64
	nonExactConsumeInFlight       atomic.Int64
	preparedSelectIDs             map[string]struct{}
	preparedSelectScanned         bool
	preparedSelectGen             uint64
	preparedSelectHasGen          bool
	tdsPreparedSelectHandles      map[tdsConnHandleKey]bool
	tdsPreparedSelectExecDigests  map[[32]byte]struct{}
	tdsPreparedHandleCols         map[tdsConnHandleKey]tdsPreparedHandleColsEntry
	tdsSetUUIDWait                chan struct{}
	tdsSetUUIDOwners              map[[16]byte]uint64
	tdsSetUUIDTruncated           bool
	tdsSetUUIDScanned             bool
	tdsSetUUIDGen                 uint64
	tdsSetUUIDHasGen              bool
	laterPauseMu                  sync.Mutex
	laterPauseBatch               *genericLaterPauseLookupBatch
	tdsWriteUUIDMu                sync.Mutex
	tdsWriteUUIDWait              chan struct{}
	tdsWriteUUIDIdx               map[string][]string
	tdsWriteUUIDScanned           bool
	tdsWriteUUIDGen               uint64
	tdsWriteUUIDHasGen            bool
	pollBucketLast                map[genericPollBucketKey]*models.Mock
	pollBucketDiff                map[genericPollBucketKey]bool
	ownedBucketEmpty              map[genericPollBucketKey]bool
	exactDiskOwnedEmpty           map[string]bool
	inFlightLiveTakes             atomic.Int32
	setNoticed                    bool
	setUnclearNoticed             bool
	setIncompleteNoticed          bool
	setAMQPNoReplyNoticed         bool
	setMQTTNoReplyNoticed         bool
	setLastDoorNoticed            bool
	setSpentBgNoticed             bool
	setPagedBgNoticed             bool
	wholeConsumedOwn              map[string]struct{}
	claimedOutsideWrites          map[any]uint64
	servedNonFittingOutsideWrites map[any]struct{}
	outsideWriteNoticed           map[string]struct{}
	receiptOnlyShapes             map[genericReceiptOnlyShapeKey]bool
	provenWeekdayShapes           map[genericProvenWeekdayShapeKey]*genericProvenWeekdayProof
	recordedWeekdayShapes         map[genericRecordedWeekdayShapeKey]*genericRecordedWeekdayVals
	secondLookSeq                 uint64
	secondLookAnswered            map[any]uint64
	outsideDiskMisses             map[[32]byte]struct{}
	outsideDiskMissGen            uint64
	outsideDiskMissHasGen         bool

	bgLeafMu            sync.Mutex
	writeCodeMu         sync.Mutex
	writeCodeCache      map[string][]string
	crossPublishMu      sync.Mutex
	crossPublishScanned bool
	crossPublishGen     uint64
	crossPublishHasGen  bool
	crossPublishMocks   []*models.Mock
	tdsDynMu            sync.Mutex
	tdsDynIndices       map[sharedTDSDynIndexKey]*sharedTDSDynIndex
	tdsDynOrder         []sharedTDSDynIndexKey
	tdsDynInFlight      map[sharedTDSDynIndexKey]*sharedTDSDynBuildCall
	bgFastMu            sync.Mutex
	bgFastIndices       map[sharedBgFastIndexKey]*sharedBgFastIndex
	bgFastOrder         []sharedBgFastIndexKey
	bgFastInFlight      map[sharedBgFastIndexKey]*sharedBgFastBuildCall
	ruleAMetaMu         sync.Mutex
	ruleAMetaCache      map[sharedRuleAPoolMetaKey]*outsideRuleAPoolMetaCache
	ruleAMetaOrder      []sharedRuleAPoolMetaKey
	ruleAMetaInFlight   map[sharedRuleAPoolMetaKey]*sharedRuleAPoolMetaCall
	markedReadMu        sync.Mutex
	markedReadCache     map[sharedRuleAPoolMetaKey]*sharedMarkedReadPool
	markedReadOrder     []sharedRuleAPoolMetaKey
	markedReadInFlight  map[sharedRuleAPoolMetaKey]*sharedMarkedReadCall
	poolNameMu          sync.Mutex
	poolNameCache       map[sharedRuleAPoolMetaKey]map[string]int
	poolNameOrder       []sharedRuleAPoolMetaKey
	poolNameInFlight    map[sharedRuleAPoolMetaKey]*sharedPoolNameCall
	notOwnedMu          sync.Mutex
	notOwnedCache       map[notOwnedPerTestIndexKey]*notOwnedPerTestIndex
	notOwnedOrder       []notOwnedPerTestIndexKey
	notOwnedInFlight    map[notOwnedPerTestIndexKey]*notOwnedPerTestCall
	clearEntriesMu      sync.Mutex
	clearEntriesCache   map[*models.Mock][]integrations.ClearIDEntry

	ephemeralPrepMu      sync.Mutex
	ephemeralPreps       map[*models.Mock]*outsideWriteEphemeralSlot
	truncatedWriteShapes map[string]struct{}
	truncatedWriteEpoch  uint64
}

type outsideWriteEphemeralSlot struct {
	mock          *models.Mock
	prep          *preparedGenericPayload
	refs          int
	bareAssigned  atomic.Bool
	activeWaiters atomic.Int32
}

func (s *genericDynamicEchoState) putEphemeralPrep(m *models.Mock, prep *preparedGenericPayload) *outsideWriteEphemeralSlot {
	if s == nil || m == nil {
		return &outsideWriteEphemeralSlot{mock: m, prep: prep, refs: 1}
	}
	s.ephemeralPrepMu.Lock()
	if s.ephemeralPreps == nil {
		s.ephemeralPreps = make(map[*models.Mock]*outsideWriteEphemeralSlot, 4)
	}
	slot := s.ephemeralPreps[m]
	if slot == nil {
		slot = &outsideWriteEphemeralSlot{mock: m, prep: prep, refs: 1}
		s.ephemeralPreps[m] = slot
	} else {
		slot.refs++
		if slot.prep == nil && prep != nil {
			slot.prep = prep
		}
	}
	s.ephemeralPrepMu.Unlock()
	return slot
}

func (s *genericDynamicEchoState) clearEphemeralPrep(slot *outsideWriteEphemeralSlot) {
	if s == nil || slot == nil || slot.mock == nil {
		return
	}
	s.ephemeralPrepMu.Lock()
	if cur := s.ephemeralPreps[slot.mock]; cur == slot {
		cur.refs--
		if cur.refs <= 0 {
			delete(s.ephemeralPreps, slot.mock)
		}
	}
	s.ephemeralPrepMu.Unlock()
}

func (s *genericDynamicEchoState) getEphemeralPrep(m *models.Mock) *outsideWriteEphemeralSlot {
	if s == nil || m == nil {
		return nil
	}
	s.ephemeralPrepMu.Lock()
	slot := s.ephemeralPreps[m]
	s.ephemeralPrepMu.Unlock()
	return slot
}

func (s *genericDynamicEchoState) isTruncatedWriteShape(epoch uint64, shape string) bool {
	if s == nil || shape == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.truncatedWriteEpoch != epoch || s.truncatedWriteShapes == nil {
		return false
	}
	_, ok := s.truncatedWriteShapes[shape]
	return ok
}

func (s *genericDynamicEchoState) markTruncatedWriteShape(epoch uint64, shape string) {
	if s == nil || shape == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.truncatedWriteEpoch != epoch {
		s.truncatedWriteEpoch = epoch
		s.truncatedWriteShapes = nil
	}
	if s.truncatedWriteShapes == nil {
		s.truncatedWriteShapes = make(map[string]struct{}, 4)
	}
	if len(s.truncatedWriteShapes) >= 64 {
		return
	}
	s.truncatedWriteShapes[shape] = struct{}{}
}

func (s *genericDynamicEchoState) bgLeafHint(bg []*models.Mock, baseOffset int, echoEpoch uint64, scopeKey genericDynamicScopeKey, hasScope bool) *genericLeafIndexHint {
	if s == nil || !hasScope || len(bg) <= 32 {
		return nil
	}
	first := bg[0]
	last := bg[len(bg)-1]
	n := len(bg)
	return &genericLeafIndexHint{
		baseOffset: baseOffset,
		getIfBuilt: func() *genericBucketLeafIndex {
			s.mu.Lock()
			sameEp := s.epoch == echoEpoch
			sc := s.scopes[scopeKey]
			s.mu.Unlock()
			if !sameEp || sc == nil {
				return nil
			}
			s.bgLeafMu.Lock()
			var idx *genericBucketLeafIndex
			if sc.bgLeafIdx != nil && sc.bgLeafLen == n && sc.bgLeafFirst == first && sc.bgLeafLast == last {
				idx = sc.bgLeafIdx
			}
			s.bgLeafMu.Unlock()
			return idx
		},
		getOrBuild: func(ctx context.Context) *genericBucketLeafIndex {
			for {
				s.mu.Lock()
				sameEp := s.epoch == echoEpoch
				sc := s.scopes[scopeKey]
				s.mu.Unlock()
				if !sameEp || sc == nil {
					return nil
				}
				s.bgLeafMu.Lock()
				if sc.bgLeafIdx != nil && sc.bgLeafLen == n && sc.bgLeafFirst == first && sc.bgLeafLast == last {
					idx := sc.bgLeafIdx
					s.bgLeafMu.Unlock()
					return idx
				}
				if ch := sc.bgLeafBuilding; ch != nil {
					s.bgLeafMu.Unlock()
					if ctx != nil {
						select {
						case <-ch:
						case <-ctx.Done():
							return nil
						}
					} else {
						<-ch
					}
					continue
				}
				ch := make(chan struct{})
				sc.bgLeafBuilding = ch
				s.bgLeafMu.Unlock()
				built, ok := buildGenericBucketLeafIndex(ctx, bg, s, echoEpoch)
				s.mu.Lock()
				stillSame := s.epoch == echoEpoch && s.scopes[scopeKey] == sc
				s.mu.Unlock()
				s.bgLeafMu.Lock()
				var idx *genericBucketLeafIndex
				if stillSame && ok && built != nil {
					sc.bgLeafLen = n
					sc.bgLeafFirst = first
					sc.bgLeafLast = last
					sc.bgLeafIdx = built
					idx = built
				} else if sc.bgLeafIdx != nil && sc.bgLeafLen == n && sc.bgLeafFirst == first && sc.bgLeafLast == last {
					idx = sc.bgLeafIdx
				}
				if sc.bgLeafBuilding == ch {
					sc.bgLeafBuilding = nil
				}
				close(ch)
				s.bgLeafMu.Unlock()
				return idx
			}
		},
	}
}

func (s *genericDynamicEchoState) isSkippedFreeText(scopeKey genericDynamicScopeKey, hasScope bool, mockName string) bool {
	if s == nil || !hasScope || mockName == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := s.scopes[scopeKey]
	if sc == nil || len(sc.skippedFreeText) == 0 {
		return false
	}
	_, ok := sc.skippedFreeText[mockName]
	return ok
}

func (s *genericDynamicEchoState) markSkippedFreeText(scopeKey genericDynamicScopeKey, hasScope bool, mockName string) {
	if s == nil || !hasScope || mockName == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := s.scopes[scopeKey]
	if sc == nil {
		return
	}
	if sc.skippedFreeText == nil {
		sc.skippedFreeText = make(map[string]struct{}, 4)
	}
	if len(sc.skippedFreeText) < 4096 {
		sc.skippedFreeText[mockName] = struct{}{}
	}
}

func (s *genericDynamicEchoState) markWholeOwnConsumed(epoch uint64, name string) {
	if s == nil || name == "" {
		return
	}
	s.mu.Lock()
	if s.epoch == epoch {
		if s.wholeConsumedOwn == nil {
			s.wholeConsumedOwn = make(map[string]struct{}, 16)
		}
		if len(s.wholeConsumedOwn) < 8192 {
			s.wholeConsumedOwn[name] = struct{}{}
			s.hasWholeConsumedOwn.Store(true)
		}
	}
	s.mu.Unlock()
}

func (s *genericDynamicEchoState) isWholeOwnConsumed(epoch uint64, name string) bool {
	if s == nil || name == "" || !s.hasWholeConsumedOwn.Load() {
		return false
	}
	s.mu.Lock()
	_, ok := s.wholeConsumedOwn[name]
	ok = ok && s.epoch == epoch
	s.mu.Unlock()
	return ok
}

func outsideWriteClaimEpoch(db integrations.MockMemDb, fallback uint64) uint64 {
	if ep := outsideNoticeEpoch(db); ep != 0 {
		return ep
	}
	return fallback
}

func (s *genericDynamicEchoState) tryClaimOutsideWrite(epoch uint64, key any) bool {
	if s == nil || key == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claimedOutsideWrites == nil {
		s.claimedOutsideWrites = make(map[any]uint64, 16)
	}
	if prevEp, exists := s.claimedOutsideWrites[key]; exists && prevEp == epoch {
		return false
	}
	if len(s.claimedOutsideWrites) < 8192 {
		s.claimedOutsideWrites[key] = epoch
	}
	return true
}

func (s *genericDynamicEchoState) releaseOutsideWriteClaim(epoch uint64, key any) {
	if s == nil || key == nil {
		return
	}
	s.mu.Lock()
	if s.claimedOutsideWrites != nil {
		if curEp, ok := s.claimedOutsideWrites[key]; ok && curEp == epoch {
			delete(s.claimedOutsideWrites, key)
		}
	}
	s.mu.Unlock()
}

func (s *genericDynamicEchoState) isOutsideWriteClaimed(epoch uint64, key any) bool {
	if s == nil || key == nil {
		return false
	}
	s.mu.Lock()
	curEp, ok := s.claimedOutsideWrites[key]
	s.mu.Unlock()
	return ok && curEp == epoch
}

func (s *genericDynamicEchoState) markOutsideWriteServedNonFitting(key any) {
	if s == nil || key == nil {
		return
	}
	s.mu.Lock()
	if s.servedNonFittingOutsideWrites == nil {
		s.servedNonFittingOutsideWrites = make(map[any]struct{}, 8)
	}
	if len(s.servedNonFittingOutsideWrites) < 8192 {
		s.servedNonFittingOutsideWrites[key] = struct{}{}
	}
	s.mu.Unlock()
}

func (s *genericDynamicEchoState) isOutsideWriteServedNonFitting(key any) bool {
	if s == nil || key == nil {
		return false
	}
	s.mu.Lock()
	_, ok := s.servedNonFittingOutsideWrites[key]
	s.mu.Unlock()
	return ok
}

func (s *genericDynamicEchoState) claimOutsideWriteNotice(epoch uint64, shapeKey string) bool {
	if s == nil || shapeKey == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.epoch != epoch {
		return false
	}
	if s.outsideWriteNoticed == nil {
		s.outsideWriteNoticed = make(map[string]struct{}, 8)
	}
	if _, exists := s.outsideWriteNoticed[shapeKey]; exists {
		return false
	}
	if len(s.outsideWriteNoticed) < 512 {
		s.outsideWriteNoticed[shapeKey] = struct{}{}
	}
	return true
}

func (s *genericDynamicEchoState) secondLookPickExact(epoch uint64, bucket []*models.Mock, match func(*models.Mock) bool) *models.Mock {
	if len(bucket) == 0 {
		return nil
	}
	if s == nil {
		for _, m := range bucket {
			if m != nil && match(m) {
				return m
			}
		}
		return nil
	}
	s.mu.Lock()
	hasAnswered := s.epoch == epoch && len(s.secondLookAnswered) > 0
	var answeredCopy map[any]uint64
	if hasAnswered {
		answeredCopy = make(map[any]uint64, len(s.secondLookAnswered))
		for k, v := range s.secondLookAnswered {
			answeredCopy[k] = v
		}
	}
	s.mu.Unlock()
	if !hasAnswered {
		for _, m := range bucket {
			if m != nil && match(m) {
				return m
			}
		}
		return nil
	}
	var bestAnswered *models.Mock
	var bestSeq uint64
	for _, m := range bucket {
		if m == nil {
			continue
		}
		seq := answeredCopy[genericRefusedKey(m)]
		if seq == 0 {
			if match(m) {
				return m
			}
			continue
		}
		if bestAnswered == nil || seq > bestSeq {
			if match(m) {
				bestAnswered = m
				bestSeq = seq
			}
		}
	}
	return bestAnswered
}

func (s *genericDynamicEchoState) secondLookOrder(epoch uint64, cands []*models.Mock) []*models.Mock {
	if s == nil || len(cands) <= 1 {
		return cands
	}
	s.mu.Lock()
	if s.epoch != epoch || len(s.secondLookAnswered) == 0 {
		s.mu.Unlock()
		return cands
	}
	unanswered := make([]*models.Mock, 0, len(cands))
	type answeredItem struct {
		mock *models.Mock
		seq  uint64
	}
	answered := make([]answeredItem, 0, len(cands))
	for _, m := range cands {
		if m == nil {
			continue
		}
		if seq := s.secondLookAnswered[genericRefusedKey(m)]; seq > 0 {
			answered = append(answered, answeredItem{mock: m, seq: seq})
		} else {
			unanswered = append(unanswered, m)
		}
	}
	s.mu.Unlock()
	if len(answered) == 0 {
		return cands
	}
	// Repeat the most recently answered candidate first once all unanswered
	// recordings in the tier have been served (1, 2, 3, 3).
	slices.SortStableFunc(answered, func(a, b answeredItem) int {
		if a.seq > b.seq {
			return -1
		}
		if a.seq < b.seq {
			return 1
		}
		return 0
	})
	out := make([]*models.Mock, 0, len(unanswered)+len(answered))
	out = append(out, unanswered...)
	for _, a := range answered {
		out = append(out, a.mock)
	}
	return out
}

func (s *genericDynamicEchoState) markSecondLookAnswered(epoch uint64, m *models.Mock) {
	if s == nil || m == nil {
		return
	}
	key := genericRefusedKey(m)
	s.mu.Lock()
	if s.epoch == epoch {
		if s.secondLookAnswered == nil {
			s.secondLookAnswered = make(map[any]uint64, 16)
		}
		if _, exists := s.secondLookAnswered[key]; exists || len(s.secondLookAnswered) < 8192 {
			s.secondLookSeq++
			s.secondLookAnswered[key] = s.secondLookSeq
		}
	}
	s.mu.Unlock()
}

func (s *genericDynamicEchoState) getCrossTestNoReplyPublishes(epoch uint64, root integrations.MockMemDb) []*models.Mock {
	if root == nil {
		return nil
	}
	curGen, hasGen := integrations.RecordedSetGenOf(root)
	if s != nil {
		s.crossPublishMu.Lock()
		if s.crossPublishScanned &&
			((hasGen && s.crossPublishHasGen && s.crossPublishGen == curGen) ||
				(!hasGen && !s.crossPublishHasGen && s.crossPublishGen == epoch)) {
			cached := s.crossPublishMocks
			s.crossPublishMu.Unlock()
			return cached
		}
		s.crossPublishMu.Unlock()
	}
	const maxCrossPublishCache = 512
	var found []*models.Mock
	consider := func(m *models.Mock) bool {
		if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
			return true
		}
		if !isMQTTResponsePingRespOrEmpty(m.Spec.GenericResponses) {
			return true
		}
		raw, okRaw := recordedPayloadsBytes(m.Spec.GenericRequests, maxGenericDynamicValBytes)
		if !okRaw || len(raw) < 5 {
			return true
		}
		isJoined := false
		if u, _, ok := splitMQTTPublishUnits(raw); ok && len(u) >= 2 {
			isJoined = true
		} else if len(m.Spec.GenericResponses) == 0 {
			if u, ok := splitSTOMPSendUnits(raw); ok && len(u) >= 2 {
				isJoined = true
			}
		}
		if isJoined {
			found = append(found, m)
		}
		return len(found) < maxCrossPublishCache
	}
	// Range the recorded set WITHOUT holding crossPublishMu so a concurrent
	// staging holding swapMu -> WhenRestaged -> crossPublishMu cannot deadlock.
	usedWhole := false
	if whole, err := integrations.RangeRecordedSet(root, models.GENERIC, func(_ string, load func() (*models.Mock, error)) bool {
		m, lerr := load()
		if lerr != nil {
			return true
		}
		return consider(m)
	}); err == nil && whole {
		usedWhole = true
	}
	if !usedWhole {
		if whole, err := integrations.RangeAllRecordedSet(root, func(_ string, load func() (*models.Mock, error)) bool {
			m, lerr := load()
			if lerr != nil {
				return true
			}
			return consider(m)
		}); err == nil && whole {
			usedWhole = true
		}
	}
	if !usedWhole {
		if rbr, okRBR := root.(integrations.RecordedBeforeReader); okRBR {
			_ = rbr.RangeRecordedBefore(time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), func(m *models.Mock) bool {
				return consider(m)
			})
		}
	}
	if s != nil {
		afterGen, afterHasGen := integrations.RecordedSetGenOf(root)
		s.crossPublishMu.Lock()
		if afterHasGen == hasGen && (!hasGen || afterGen == curGen) {
			s.crossPublishScanned = true
			s.crossPublishHasGen = hasGen
			if hasGen {
				s.crossPublishGen = curGen
			} else {
				s.crossPublishGen = epoch
			}
			s.crossPublishMocks = found
		}
		s.crossPublishMu.Unlock()
	}
	return found
}

func (s *genericDynamicEchoState) getNoiseChecker(patterns []string) *util.NoiseChecker {
	if len(patterns) == 0 {
		return nil
	}
	if s == nil {
		return util.NewNoiseChecker(patterns)
	}
	var kb strings.Builder
	for _, p := range patterns {
		kb.WriteString(strconv.Itoa(len(p)))
		kb.WriteByte(':')
		kb.WriteString(p)
		kb.WriteByte(';')
	}
	key := kb.String()
	s.mu.Lock()
	if s.noiseCheckers != nil {
		if nc, ok := s.noiseCheckers[key]; ok {
			s.mu.Unlock()
			return nc
		}
	}
	s.mu.Unlock()
	nc := util.NewNoiseChecker(patterns)
	s.mu.Lock()
	if s.noiseCheckers == nil {
		s.noiseCheckers = make(map[string]*util.NoiseChecker, 8)
	}
	if len(s.noiseCheckers) < 64 {
		s.noiseCheckers[key] = nc
	}
	s.mu.Unlock()
	return nc
}

type genericRootUnwrapper interface {
	RootMockMemDb() integrations.MockMemDb
}

func unwrapGenericRootDB(db integrations.MockMemDb) integrations.MockMemDb {
	return unwrapGenericCacheView(db)
}

func genericKeepDB(db integrations.MockMemDb) integrations.MockMemDb {
	if view := unwrapGenericCacheView(db); view != nil {
		return view
	}
	return db
}

func genericDynamicSetEpoch(db integrations.MockMemDb) (uint64, bool, bool) {
	check := func(d integrations.MockMemDb) (uint64, bool, bool) {
		if gen, ok := integrations.RecordedSetGenOf(d); ok && gen != 0 {
			return gen, false, true
		}
		if ep, ok := integrations.StagingEpochOf(d); ok && ep != 0 {
			return ep, false, true
		}
		if call := integrations.MarkCallRound(d); call.Read() {
			if ep := call.Epoch(); ep != 0 {
				return ep, false, true
			}
		}
		if integrations.ExactServing(d) {
			if gen, ok := integrations.StagingGenerationOf(d, models.GENERIC); ok && gen != 0 && integrations.KeptGeneration(gen) {
				return gen, true, true
			}
		}
		return 0, false, false
	}
	if ep, fromGen, ok := check(db); ok {
		return ep, fromGen, true
	}
	if base, unwrapped := unwrapGenericBaseDBWithFlag(db); unwrapped && base != nil {
		return check(base)
	}
	return 0, false, false
}

func genericDynamicScopeKeyOf(db integrations.MockMemDb) (genericDynamicScopeKey, bool) {
	if db == nil {
		return genericDynamicScopeKey{}, false
	}
	stagingEp, hasStg := integrations.StagingEpochOf(db)
	if !hasStg || stagingEp == 0 {
		if call := integrations.MarkCallRound(db); call.Read() {
			stagingEp = call.Epoch()
		}
	}
	if stagingEp == 0 {
		if base, unwrapped := unwrapGenericBaseDBWithFlag(db); unwrapped && base != nil {
			if ep, ok := integrations.StagingEpochOf(base); ok && ep != 0 {
				stagingEp = ep
			}
		}
	}
	scope := integrations.DynamicScopeKeyOf(db)
	if scope == "" {
		if rev, hasRev := integrations.OutsidePoolRevision(db, models.GENERIC); hasRev && rev != 0 && !integrations.KeptGeneration(rev) {
			scope = "view:" + strconv.FormatUint(rev, 10)
		}
	}
	return genericDynamicScopeKey{scope: scope, stagingEpoch: stagingEp}, true
}

func (s *genericDynamicEchoState) dropIfStale(db integrations.MockMemDb, restageEvent bool) bool {
	curEpoch, curFromGen, hasEpoch := genericDynamicSetEpoch(db)
	s.mu.Lock()
	defer s.mu.Unlock()
	// On an actual WhenRestaged callback (e.g. SetScopeMocks -count=2 rerun
	// where RecordedSetGen may stay unchanged), drop per-scope echo bindings so
	// a rerun never inherits stale bindings from a prior run. On the post-arm
	// check (restageEvent == false), drop ONLY if the epoch actually moved so
	// concurrent calls on the same epoch are never wiped.
	if restageEvent {
		s.readySnap.Store(nil)
		s.scopes = nil
		s.scopeOrder = nil
		s.hasAnyBindings.Store(false)
		s.hasServedBg.Store(false)
		s.hasWholeConsumedOwn.Store(false)
		s.amqpUnitUsed = nil
		s.stagedSnaps = nil
		s.stagedSnapOrder = nil
		s.nonExactSnaps = nil
		s.nonExactSnapOrder = nil
		curGen, hasGen := integrations.RecordedSetGenOf(db)
		if !hasGen || !s.preparedSelectHasGen || curGen != s.preparedSelectGen {
			s.preparedSelectIDs = nil
			s.preparedSelectScanned = false
			s.preparedSelectGen = 0
			s.preparedSelectHasGen = false
			s.tdsPreparedSelectHandles = nil
			s.tdsPreparedSelectExecDigests = nil
			s.tdsPreparedHandleCols = nil
		}
		if !hasGen || !s.tdsSetUUIDHasGen || curGen != s.tdsSetUUIDGen {
			s.tdsSetUUIDOwners = nil
			s.tdsSetUUIDTruncated = false
			s.tdsSetUUIDScanned = false
			s.tdsSetUUIDGen = 0
			s.tdsSetUUIDHasGen = false
		}
		s.tdsWriteUUIDMu.Lock()
		if !hasGen || !s.tdsWriteUUIDHasGen || curGen != s.tdsWriteUUIDGen {
			s.tdsWriteUUIDIdx = nil
			s.tdsWriteUUIDScanned = false
			s.tdsWriteUUIDGen = 0
			s.tdsWriteUUIDHasGen = false
		}
		s.tdsWriteUUIDMu.Unlock()
		s.pollBucketLast = nil
		s.pollBucketDiff = nil
		s.ownedBucketEmpty = nil
		s.exactDiskOwnedEmpty = nil
		s.setNoticed = false
		s.setUnclearNoticed = false
		s.setIncompleteNoticed = false
		s.setAMQPNoReplyNoticed = false
		s.setMQTTNoReplyNoticed = false
		s.setLastDoorNoticed = false
		s.setSpentBgNoticed = false
		s.setPagedBgNoticed = false
		s.wholeConsumedOwn = nil
		s.claimedOutsideWrites = nil
		s.receiptOnlyShapes = nil
		s.provenWeekdayShapes = nil
		s.recordedWeekdayShapes = nil
		s.servedNonFittingOutsideWrites = nil
		s.outsideWriteNoticed = nil
		if !hasGen || curGen != s.epoch {
			s.secondLookSeq = 0
			s.secondLookAnswered = nil
		}
		if !hasGen || !s.outsideDiskMissHasGen || curGen != s.outsideDiskMissGen {
			s.outsideDiskMisses = nil
			s.outsideDiskMissGen = 0
			s.outsideDiskMissHasGen = false
		}
		s.writeCodeMu.Lock()
		s.writeCodeCache = nil
		s.writeCodeMu.Unlock()
		s.clearEntriesMu.Lock()
		s.clearEntriesCache = nil
		s.clearEntriesMu.Unlock()
		s.crossPublishMu.Lock()
		if !hasGen || !s.crossPublishHasGen || curGen != s.crossPublishGen {
			s.crossPublishScanned = false
			s.crossPublishGen = 0
			s.crossPublishHasGen = false
			s.crossPublishMocks = nil
		}
		s.crossPublishMu.Unlock()
	}
	if !hasEpoch || curEpoch == 0 || !integrations.KeptGeneration(curEpoch) || (s.epoch != 0 && (curEpoch != s.epoch || curFromGen != s.epochFromGen)) {
		s.epoch = 0
		s.epochFromGen = false
		s.readySnap.Store(nil)
		s.parsed = nil
		s.parsedBySig = nil
		s.parsedBytes = 0
		s.noiseCheckers = nil
		s.scopes = nil
		s.scopeOrder = nil
		s.hasAnyBindings.Store(false)
		s.hasServedBg.Store(false)
		s.hasWholeConsumedOwn.Store(false)
		s.amqpUnitUsed = nil
		s.stagedSnaps = nil
		s.stagedSnapOrder = nil
		s.nonExactSnaps = nil
		s.nonExactSnapOrder = nil
		curGen, hasGen := integrations.RecordedSetGenOf(db)
		if !hasGen || !s.preparedSelectHasGen || curGen != s.preparedSelectGen {
			s.preparedSelectIDs = nil
			s.preparedSelectScanned = false
			s.preparedSelectGen = 0
			s.preparedSelectHasGen = false
			s.tdsPreparedSelectHandles = nil
			s.tdsPreparedSelectExecDigests = nil
			s.tdsPreparedHandleCols = nil
		}
		if !hasGen || !s.tdsSetUUIDHasGen || curGen != s.tdsSetUUIDGen {
			s.tdsSetUUIDOwners = nil
			s.tdsSetUUIDTruncated = false
			s.tdsSetUUIDScanned = false
			s.tdsSetUUIDGen = 0
			s.tdsSetUUIDHasGen = false
		}
		s.tdsWriteUUIDMu.Lock()
		if !hasGen || !s.tdsWriteUUIDHasGen || curGen != s.tdsWriteUUIDGen {
			s.tdsWriteUUIDIdx = nil
			s.tdsWriteUUIDScanned = false
			s.tdsWriteUUIDGen = 0
			s.tdsWriteUUIDHasGen = false
		}
		s.tdsWriteUUIDMu.Unlock()
		s.pollBucketLast = nil
		s.pollBucketDiff = nil
		s.ownedBucketEmpty = nil
		s.exactDiskOwnedEmpty = nil
		s.setNoticed = false
		s.setUnclearNoticed = false
		s.setIncompleteNoticed = false
		s.setAMQPNoReplyNoticed = false
		s.setMQTTNoReplyNoticed = false
		s.setLastDoorNoticed = false
		s.setSpentBgNoticed = false
		s.setPagedBgNoticed = false
		s.wholeConsumedOwn = nil
		s.claimedOutsideWrites = nil
		s.receiptOnlyShapes = nil
		s.provenWeekdayShapes = nil
		s.recordedWeekdayShapes = nil
		s.servedNonFittingOutsideWrites = nil
		s.outsideWriteNoticed = nil
		s.secondLookSeq = 0
		s.secondLookAnswered = nil
		s.writeCodeMu.Lock()
		s.writeCodeCache = nil
		s.writeCodeMu.Unlock()
		s.clearEntriesMu.Lock()
		s.clearEntriesCache = nil
		s.clearEntriesMu.Unlock()
		s.crossPublishMu.Lock()
		s.crossPublishScanned = false
		s.crossPublishGen = 0
		s.crossPublishHasGen = false
		s.crossPublishMocks = nil
		s.crossPublishMu.Unlock()
		s.tdsDynMu.Lock()
		s.tdsDynIndices = nil
		s.tdsDynOrder = nil
		s.tdsDynMu.Unlock()
		s.bgFastMu.Lock()
		s.bgFastIndices = nil
		s.bgFastOrder = nil
		s.bgFastMu.Unlock()
		s.ruleAMetaMu.Lock()
		s.ruleAMetaCache = nil
		s.ruleAMetaOrder = nil
		s.ruleAMetaMu.Unlock()
		s.markedReadMu.Lock()
		s.markedReadCache = nil
		s.markedReadOrder = nil
		s.markedReadMu.Unlock()
		s.poolNameMu.Lock()
		s.poolNameCache = nil
		s.poolNameOrder = nil
		s.poolNameMu.Unlock()
		s.notOwnedMu.Lock()
		s.notOwnedCache = nil
		s.notOwnedOrder = nil
		s.notOwnedMu.Unlock()
		s.clearEntriesMu.Lock()
		s.clearEntriesCache = nil
		s.clearEntriesMu.Unlock()
		return true
	}
	return false
}

func (s *genericDynamicEchoState) armWhenRestaged(db integrations.MockMemDb) {
	target := unwrapGenericRootDB(db)
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(target, genericDynamicEchoSlot{}, func() {
		if !s.dropIfStale(target, true) && !inArm.Load() {
			s.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	s.dropIfStale(target, false)
}

func getGenericDynamicEcho(db integrations.MockMemDb) (*genericDynamicEchoState, uint64, genericDynamicScopeKey, bool) {
	if db == nil {
		return nil, 0, genericDynamicScopeKey{}, false
	}
	if t := reflect.TypeOf(db); t != nil && !t.Comparable() {
		return nil, 0, genericDynamicScopeKey{}, false
	}
	epoch, fromGen, hasEpoch := genericDynamicSetEpoch(db)
	if !hasEpoch || epoch == 0 || !integrations.KeptGeneration(epoch) {
		return nil, 0, genericDynamicScopeKey{}, false
	}
	scopeKey, hasScope := genericDynamicScopeKeyOf(db)
	kept, ok := integrations.Keep(genericKeepDB(db), genericDynamicEchoSlot{}, func() any {
		return &genericDynamicEchoState{}
	})
	if !ok {
		return nil, epoch, scopeKey, false
	}
	st := kept.(*genericDynamicEchoState)
	if snap := st.readySnap.Load(); snap != nil && snap.epoch == epoch && snap.fromGen == fromGen && snap.hasScope == hasScope && (!hasScope || snap.scopeKey == scopeKey) {
		return st, epoch, scopeKey, hasScope
	}
	needArm := false
	st.mu.Lock()
	if st.epoch != 0 && st.epochFromGen == fromGen && epoch < st.epoch {
		st.mu.Unlock()
		return nil, 0, genericDynamicScopeKey{}, false
	}
	if st.parsed == nil || st.epochFromGen != fromGen || epoch > st.epoch {
		st.readySnap.Store(nil)
		st.epoch = epoch
		st.epochFromGen = fromGen
		st.parsed = make(map[*models.Mock]*preparedGenericPayload)
		st.parsedBySig = make(map[genericPrepSigKey]*preparedGenericPayload)
		st.parsedBytes = 0
		st.noiseCheckers = nil
		st.scopes = nil
		st.scopeOrder = nil
		st.hasAnyBindings.Store(false)
		st.hasServedBg.Store(false)
		st.hasWholeConsumedOwn.Store(false)
		st.amqpUnitUsed = nil
		st.stagedSnaps = nil
		st.stagedSnapOrder = nil
		st.nonExactSnaps = nil
		st.nonExactSnapOrder = nil
		curGen, hasGen := integrations.RecordedSetGenOf(db)
		if !hasGen || !st.preparedSelectHasGen || curGen != st.preparedSelectGen {
			st.preparedSelectIDs = nil
			st.preparedSelectScanned = false
			st.preparedSelectGen = 0
			st.preparedSelectHasGen = false
			st.tdsPreparedSelectHandles = nil
			st.tdsPreparedSelectExecDigests = nil
			st.tdsPreparedHandleCols = nil
		}
		if !hasGen || !st.tdsSetUUIDHasGen || curGen != st.tdsSetUUIDGen {
			st.tdsSetUUIDOwners = nil
			st.tdsSetUUIDTruncated = false
			st.tdsSetUUIDScanned = false
			st.tdsSetUUIDGen = 0
			st.tdsSetUUIDHasGen = false
		}
		st.tdsWriteUUIDMu.Lock()
		if !hasGen || !st.tdsWriteUUIDHasGen || curGen != st.tdsWriteUUIDGen {
			st.tdsWriteUUIDIdx = nil
			st.tdsWriteUUIDScanned = false
			st.tdsWriteUUIDGen = 0
			st.tdsWriteUUIDHasGen = false
		}
		st.tdsWriteUUIDMu.Unlock()
		st.setNoticed = false
		st.setUnclearNoticed = false
		st.setIncompleteNoticed = false
		st.setAMQPNoReplyNoticed = false
		st.setMQTTNoReplyNoticed = false
		st.setLastDoorNoticed = false
		st.setSpentBgNoticed = false
		st.setPagedBgNoticed = false
		st.wholeConsumedOwn = nil
		st.claimedOutsideWrites = nil
		st.receiptOnlyShapes = nil
		st.provenWeekdayShapes = nil
		st.recordedWeekdayShapes = nil
		st.servedNonFittingOutsideWrites = nil
		st.outsideWriteNoticed = nil
		st.secondLookSeq = 0
		st.secondLookAnswered = nil
		st.writeCodeMu.Lock()
		st.writeCodeCache = nil
		st.writeCodeMu.Unlock()
		st.crossPublishMu.Lock()
		st.crossPublishScanned = false
		st.crossPublishGen = 0
		st.crossPublishHasGen = false
		st.crossPublishMocks = nil
		st.crossPublishMu.Unlock()
		st.tdsDynMu.Lock()
		st.tdsDynIndices = nil
		st.tdsDynOrder = nil
		st.tdsDynMu.Unlock()
		st.bgFastMu.Lock()
		st.bgFastIndices = nil
		st.bgFastOrder = nil
		st.bgFastMu.Unlock()
		st.ruleAMetaMu.Lock()
		st.ruleAMetaCache = nil
		st.ruleAMetaOrder = nil
		st.ruleAMetaMu.Unlock()
		st.markedReadMu.Lock()
		st.markedReadCache = nil
		st.markedReadOrder = nil
		st.markedReadMu.Unlock()
		st.poolNameMu.Lock()
		st.poolNameCache = nil
		st.poolNameOrder = nil
		st.poolNameMu.Unlock()
		st.notOwnedMu.Lock()
		st.notOwnedCache = nil
		st.notOwnedOrder = nil
		st.notOwnedMu.Unlock()
		st.clearEntriesMu.Lock()
		st.clearEntriesCache = nil
		st.clearEntriesMu.Unlock()
		needArm = true
	}
	if hasScope {
		if st.scopes == nil {
			st.scopes = make(map[genericDynamicScopeKey]*genericDynamicScopeBindings)
		}
		if _, exists := st.scopes[scopeKey]; !exists {
			st.evictOldestScopeLocked()
			st.scopes[scopeKey] = &genericDynamicScopeBindings{
				bound:    make(map[string]string),
				revBound: make(map[string]string),
			}
			st.scopeOrder = append(st.scopeOrder, scopeKey)
		}
	}
	st.readySnap.Store(&genericEchoReadySnap{
		epoch:    epoch,
		fromGen:  fromGen,
		hasScope: hasScope,
		scopeKey: scopeKey,
	})
	st.mu.Unlock()
	if needArm {
		st.armWhenRestaged(db)
	}
	return st, epoch, scopeKey, hasScope
}

func (s *genericDynamicEchoState) lookup(scopeKey genericDynamicScopeKey, hasScope bool, rec string) (string, bool) {
	if s == nil || !hasScope || !s.hasAnyBindings.Load() {
		return "", false
	}
	s.mu.Lock()
	sc := s.scopes[scopeKey]
	if sc == nil {
		s.mu.Unlock()
		return "", false
	}
	v, ok := sc.bound[rec]
	s.mu.Unlock()
	return v, ok
}

func (s *genericDynamicEchoState) lookupReverse(scopeKey genericDynamicScopeKey, hasScope bool, live string) (string, bool) {
	if s == nil || !hasScope || !s.hasAnyBindings.Load() {
		return "", false
	}
	s.mu.Lock()
	sc := s.scopes[scopeKey]
	if sc == nil {
		s.mu.Unlock()
		return "", false
	}
	v, ok := sc.revBound[live]
	s.mu.Unlock()
	return v, ok
}

func (s *genericDynamicEchoState) hasBindings(scopeKey genericDynamicScopeKey, hasScope bool) bool {
	if s == nil || !hasScope || !s.hasAnyBindings.Load() {
		return false
	}
	s.mu.Lock()
	sc := s.scopes[scopeKey]
	has := sc != nil && len(sc.bound) > 0
	s.mu.Unlock()
	return has
}

func (s *genericDynamicEchoState) hasBoundLiveSlot(scopeKey genericDynamicScopeKey, hasScope bool, slots []integrations.ShapeBucketSlot) bool {
	if s == nil || !hasScope || !s.hasAnyBindings.Load() {
		return false
	}
	s.mu.Lock()
	sc := s.scopes[scopeKey]
	if sc == nil || len(sc.revBound) == 0 {
		s.mu.Unlock()
		return false
	}
	for _, sl := range slots {
		if sl.IsNullOrAbsent || sl.Value == "" || sl.Class == integrations.ShapeBucketSlotDate {
			continue
		}
		if _, ok := sc.revBound[sl.Value]; ok {
			s.mu.Unlock()
			return true
		}
		if norm := strings.ToLower(strings.TrimSpace(sl.Value)); norm != sl.Value {
			if _, ok := sc.revBound[norm]; ok {
				s.mu.Unlock()
				return true
			}
		}
	}
	s.mu.Unlock()
	return false
}

func (s *genericDynamicEchoState) hasBoundLiveVal(scopeKey genericDynamicScopeKey, hasScope bool, val string) bool {
	if s == nil || !hasScope || val == "" || !s.hasAnyBindings.Load() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := s.scopes[scopeKey]
	if sc == nil || len(sc.revBound) == 0 {
		return false
	}
	if _, ok := sc.revBound[val]; ok {
		return true
	}
	if norm := strings.ToLower(strings.TrimSpace(val)); norm != val {
		if _, ok := sc.revBound[norm]; ok {
			return true
		}
	}
	return false
}

func genericUnitMockKey(prefix string, m *models.Mock) string {
	if m == nil {
		return prefix
	}
	if m.Name != "" {
		return prefix + "name:" + m.Name
	}
	return prefix + "ptr:" + strconv.FormatUint(uint64(reflect.ValueOf(m).Pointer()), 16)
}

func amqpUnitMapKey(scopeKey genericDynamicScopeKey, hasScope bool, mockKey string, inBg bool) string {
	if inBg || !hasScope {
		return "bg:" + mockKey
	}
	return "own:" + strconv.FormatUint(scopeKey.stagingEpoch, 10) + ":" + scopeKey.scope + "\x00" + mockKey
}

func (s *genericDynamicEchoState) getAMQPUnitUsed(epoch uint64, scopeKey genericDynamicScopeKey, hasScope bool, mockName string, inBg bool, n int) []bool {
	out := make([]bool, n)
	if s == nil || n <= 0 {
		return out
	}
	key := amqpUnitMapKey(scopeKey, hasScope, mockName, inBg)
	s.mu.Lock()
	if (epoch == 0 || s.epoch == epoch) && s.amqpUnitUsed != nil {
		if cur, ok := s.amqpUnitUsed[key]; ok && len(cur) == n {
			copy(out, cur)
		}
	}
	s.mu.Unlock()
	return out
}

func (s *genericDynamicEchoState) claimAMQPUnitsAtomic(epoch uint64, claims []amqpUnitClaim) bool {
	if s == nil || len(claims) == 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch != 0 && s.epoch != epoch {
		return false
	}
	if s.amqpUnitUsed == nil {
		s.amqpUnitUsed = make(map[string][]bool)
	}
	// Verify every requested unit is still unused before marking any of them.
	for _, cl := range claims {
		if cl.unitIdx < 0 || cl.unitIdx >= cl.total {
			return false
		}
		if cur, ok := s.amqpUnitUsed[cl.key]; ok && len(cur) == cl.total && cur[cl.unitIdx] {
			return false
		}
	}
	for _, cl := range claims {
		cur := s.amqpUnitUsed[cl.key]
		if len(cur) != cl.total {
			cur = make([]bool, cl.total)
			s.amqpUnitUsed[cl.key] = cur
		}
		cur[cl.unitIdx] = true
	}
	return true
}

func (s *genericDynamicEchoState) allAMQPUnitsUsed(epoch uint64, scopeKey genericDynamicScopeKey, hasScope bool, mockName string, inBg bool, n int) bool {
	if s == nil || n <= 0 {
		return true
	}
	key := amqpUnitMapKey(scopeKey, hasScope, mockName, inBg)
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch != 0 && s.epoch != epoch {
		return false
	}
	cur, ok := s.amqpUnitUsed[key]
	if !ok || len(cur) != n {
		return false
	}
	for _, u := range cur {
		if !u {
			return false
		}
	}
	return true
}

// liveReferencesBoundValue reports whether any scalar string/number/key inside
// livePrep matches a live value already recorded in sc.revBound. Extracts the
// live call's scalar tokens outside locks and checks membership in O(live
// tokens) under a brief lock — zero map copy and zero O(N) revBound scan.
// For non-UTF8 binary payloads when bindings exist, conservatively returns
// true so early-stop never skips an echo-bound binary candidate (e.g. raw
// 16-byte UUIDs, protobuf varints, or pure-digit ASCII IDs). Tokens are looked
// up directly against a snapshot of revBound as they are produced with NO
// 512-token cap so 5 KB prose payloads never force a false positive.
func (s *genericDynamicEchoState) liveReferencesBoundValue(scopeKey genericDynamicScopeKey, hasScope bool, livePrep *preparedGenericPayload) bool {
	if s == nil || !hasScope || livePrep == nil {
		return false
	}
	s.mu.Lock()
	sc := s.scopes[scopeKey]
	var revSnap map[string]struct{}
	if sc != nil && len(sc.revBound) > 0 {
		revSnap = make(map[string]struct{}, len(sc.revBound))
		for k := range sc.revBound {
			revSnap[k] = struct{}{}
		}
	}
	s.mu.Unlock()
	if len(revSnap) == 0 {
		return false
	}

	found := false
	checkToken := func(sub string) {
		if found || sub == "" {
			return
		}
		if _, ok := revSnap[sub]; ok {
			found = true
		}
	}
	isTokenDelim := func(b byte) bool {
		switch b {
		case '/', ':', ',', ';', '=', '?', '&', '_', '.', '|', ' ', '\t', '\r', '\n',
			'"', '\'', '{', '}', '[', ']', '(', ')', '<', '>':
			return true
		default:
			return false
		}
	}
	checkHyphenParts := func(s string) {
		if found || strings.IndexByte(s, '-') < 0 {
			return
		}
		if len(s) == 36 && s[8] == '-' && s[13] == '-' && s[18] == '-' && s[23] == '-' {
			return
		}
		if len(s) > 256 {
			// Scan hyphen-delimited segments linearly without quadratic blowup.
			start := 0
			for i := 0; i <= len(s) && !found; i++ {
				if i == len(s) || s[i] == '-' {
					if i > start {
						checkToken(s[start:i])
					}
					start = i + 1
				}
			}
			return
		}
		var dashPos [16]int
		nd := 0
		for i := 0; i < len(s); i++ {
			if s[i] == '-' {
				if nd >= len(dashPos) {
					// Fallback linear scan if >16 hyphens in one segment.
					start := 0
					for j := 0; j <= len(s) && !found; j++ {
						if j == len(s) || s[j] == '-' {
							if j > start {
								checkToken(s[start:j])
							}
							start = j + 1
						}
					}
					return
				}
				dashPos[nd] = i
				nd++
			}
		}
		for a := 0; a < nd && !found; a++ {
			p := dashPos[a]
			if p > 0 {
				checkToken(s[:p])
			}
			if p+1 < len(s) {
				checkToken(s[p+1:])
			}
			for b := a + 1; b < nd && !found; b++ {
				if dashPos[b] > p+1 {
					checkToken(s[p+1 : dashPos[b]])
				}
			}
		}
	}
	checkTokenWithSubparts := func(tok string) {
		if found || tok == "" {
			return
		}
		checkToken(tok)
		if found {
			return
		}
		start := 0
		hasDelim := false
		for i := 0; i <= len(tok) && !found; i++ {
			if i == len(tok) || isTokenDelim(tok[i]) {
				if i < len(tok) {
					hasDelim = true
				}
				if i > start && hasDelim {
					sub := tok[start:i]
					if sub != tok {
						checkToken(sub)
						checkHyphenParts(sub)
					}
				}
				start = i + 1
			}
		}
		checkHyphenParts(tok)
	}
	var walkJSON func(v any, depth int) bool
	walkJSON = func(v any, depth int) bool {
		if found {
			return true
		}
		if depth > maxGenericDynamicJSONDepth {
			return false
		}
		switch x := v.(type) {
		case string:
			checkTokenWithSubparts(x)
		case json.Number:
			checkTokenWithSubparts(x.String())
		case float64:
			checkTokenWithSubparts(strconv.FormatFloat(x, 'f', -1, 64))
		case *compiledJSONObj:
			for _, e := range x.scalars {
				checkTokenWithSubparts(e.key)
				if !walkJSON(e.val, depth+1) || found {
					return found
				}
			}
			for _, e := range x.containers {
				checkTokenWithSubparts(e.key)
				if !walkJSON(e.val, depth+1) || found {
					return found
				}
			}
		case map[string]any:
			for k, val := range x {
				checkTokenWithSubparts(k)
				if !walkJSON(val, depth+1) || found {
					return found
				}
			}
		case []any:
			for _, el := range x {
				if !walkJSON(el, depth+1) || found {
					return found
				}
			}
		}
		return true
	}
	var walkPackStream func(v any, depth int) bool
	walkPackStream = func(v any, depth int) bool {
		if found {
			return true
		}
		if depth > maxGenericDynamicJSONDepth {
			return false
		}
		switch x := v.(type) {
		case string:
			checkTokenWithSubparts(x)
		case int64:
			checkTokenWithSubparts(strconv.FormatInt(x, 10))
		case float64:
			checkTokenWithSubparts(strconv.FormatFloat(x, 'g', -1, 64))
		case []byte:
			if isUTF8TextPayload(x) {
				checkTokenWithSubparts(string(x))
			} else if len(x) >= 16 {
				// Raw binary bytes in PackStream could carry a binary UUID.
				return false
			}
		case []any:
			for _, el := range x {
				if !walkPackStream(el, depth+1) || found {
					return found
				}
			}
		case packStreamMap:
			for k, val := range x.entries {
				checkTokenWithSubparts(k)
				if !walkPackStream(val, depth+1) || found {
					return found
				}
			}
		case packStreamStruct:
			for _, f := range x.fields {
				if !walkPackStream(f, depth+1) || found {
					return found
				}
			}
		}
		return true
	}

	if livePrep.isJSON {
		if !walkJSON(livePrep.jsonVal, 0) {
			return true
		}
		return found
	} else if frames, ok := livePrep.getAMQPFrames(); ok {
		inspectAMQPBody := func(bodyIdx int, body []byte) bool {
			if len(body) == 0 {
				return true
			}
			bodyPrep := livePrep.getAMQPBodyPrep(bodyIdx, body, false)
			if bodyPrep.isJSON {
				return walkJSON(bodyPrep.jsonVal, 0)
			}
			if bodyPrep.isUTF8 {
				for _, line := range bodyPrep.getLines() {
					if _, hVal, ok := splitHeaderLine(line.body); ok {
						checkTokenWithSubparts(hVal)
					}
					toks, _ := splitLineTokens(line.body)
					for _, tok := range toks {
						checkTokenWithSubparts(tok)
					}
					if found {
						return true
					}
				}
				return true
			}
			return false
		}
		stripped := stripAMQP091Heartbeats(frames)
		for i := 0; i < len(stripped) && !found; {
			f := stripped[i]
			switch f.frameType {
			case 1:
				if len(f.payload) < 8 || binary.BigEndian.Uint32(f.payload[0:4]) != (60<<16)|40 {
					return true
				}
				s1, next, ok1 := readAMQPShortStr(f.payload, 6)
				if !ok1 {
					return true
				}
				checkTokenWithSubparts(s1)
				s2, _, ok2 := readAMQPShortStr(f.payload, next)
				if !ok2 {
					return true
				}
				checkTokenWithSubparts(s2)
				i++
			case 2:
				if len(f.payload) < 14 || binary.BigEndian.Uint16(f.payload[0:2]) != 60 {
					return true
				}
				if !collectAMQP091PropTokens(f.payload[12:], checkTokenWithSubparts) {
					return true
				}
				body, nextIdx := collectAMQP091Body(stripped, i+1, f.channel)
				if !inspectAMQPBody(i, body) {
					return true
				}
				i = nextIdx
			case 3:
				body, nextIdx := collectAMQP091Body(stripped, i, f.channel)
				if !inspectAMQPBody(i, body) {
					return true
				}
				i = nextIdx
			default:
				return true
			}
		}
		return found
	} else if msgs, ok := livePrep.getBoltMessages(); ok {
		for _, m := range msgs {
			if !walkPackStream(m, 0) {
				return true
			}
			if found {
				return true
			}
		}
		return found
	} else if pkt, ok := parseMQTTPublishPacket(livePrep.raw); ok {
		checkTokenWithSubparts(pkt.topic)
		if found {
			return true
		}
		if len(pkt.payload) > 0 {
			bp := prepareGenericPayload(pkt.payload, true)
			if bp.isJSON {
				if !walkJSON(bp.jsonVal, 0) {
					return true
				}
			} else if bp.isUTF8 {
				for _, line := range bp.getLines() {
					toks, _ := splitLineTokens(line.body)
					for _, tok := range toks {
						checkTokenWithSubparts(tok)
					}
					if found {
						return true
					}
				}
			} else {
				return true
			}
		}
		return found
	} else if sf, ok := parseSTOMPSendFrame(livePrep.raw); ok {
		for _, hdr := range sf.headers {
			checkTokenWithSubparts(hdr.val)
			if found {
				return true
			}
		}
		if len(sf.body) > 0 {
			bp := prepareGenericPayload(sf.body, true)
			if bp.isJSON {
				if !walkJSON(bp.jsonVal, 0) {
					return true
				}
			} else if bp.isUTF8 {
				for _, line := range bp.getLines() {
					toks, _ := splitLineTokens(line.body)
					for _, tok := range toks {
						checkTokenWithSubparts(tok)
					}
					if found {
						return true
					}
				}
			} else {
				return true
			}
		}
		return found
	} else if len(livePrep.raw) >= 8 && (livePrep.raw[0] == 0x01 || livePrep.raw[0] == 0x03) {
		pktType, payload, okP := reassembleTDSPacket(livePrep.raw)
		if !okP {
			return true
		}
		checkTDSSQL := func(sql string) bool {
			toks, okT := tokenizeTDSSQL(sql)
			if !okT {
				return true
			}
			for _, tok := range toks {
				if tok.kind == tdsSQLTokString || tok.kind == tdsSQLTokWord {
					checkTokenWithSubparts(tok.text)
					if found {
						return true
					}
				}
			}
			return false
		}
		if pktType == 0x01 {
			sql, okS := decodeUTF16LEString(skipTDSAllHeaders(payload))
			if !okS || !isPlausibleTDSSQLText(sql) {
				return true
			}
			return checkTDSSQL(sql)
		}
		rpc, okR := parseTDSRPCRequest(payload)
		if !okR {
			return true
		}
		stmtIdx := -1
		switch rpc.procID {
		case 10:
			stmtIdx = 0
		case 11, 13:
			stmtIdx = 2
		}
		for i, p := range rpc.params {
			if p.isNull {
				continue
			}
			if i == stmtIdx {
				if checkTDSSQL(p.val) {
					return true
				}
				continue
			}
			checkTokenWithSubparts(p.val)
			if found {
				return true
			}
			if p.isGUID && len(p.val) == 32 {
				if b, err := hex.DecodeString(p.val); err == nil && len(b) == 16 {
					checkTokenWithSubparts(formatTDSGUID(b))
					if found {
						return true
					}
					checkTokenWithSubparts(formatBigEndianUUID(b))
					if found {
						return true
					}
				}
			}
		}
		return false
	} else if livePrep.isUTF8 {
		for _, line := range livePrep.getLines() {
			if _, hVal, ok := splitHeaderLine(line.body); ok {
				checkTokenWithSubparts(hVal)
			}
			toks, _ := splitLineTokens(line.body)
			for _, tok := range toks {
				checkTokenWithSubparts(tok)
			}
			if found {
				return true
			}
		}
		return found
	} else {
		return true
	}
}

func collectAMQP091PropTokens(props []byte, add func(string)) bool {
	if len(props) < 2 {
		return false
	}
	flags := binary.BigEndian.Uint16(props[:2])
	if flags&0x0003 != 0 {
		return false
	}
	pos := 2
	readShort := func() (string, bool) {
		s, next, ok := readAMQPShortStr(props, pos)
		if !ok {
			return "", false
		}
		pos = next
		return s, true
	}
	if flags&(1<<15) != 0 { // content-type
		if _, ok := readShort(); !ok {
			return false
		}
	}
	if flags&(1<<14) != 0 { // content-encoding
		if _, ok := readShort(); !ok {
			return false
		}
	}
	if flags&(1<<13) != 0 { // headers field-table
		tbl, next, ok := readAMQPLongBytes(props, pos)
		if !ok {
			return false
		}
		pos = next
		parsed, _, ok := parseAMQP091FieldTable(tbl)
		if !ok {
			return false
		}
		for _, fv := range parsed {
			if fv.kind == 'F' || fv.kind == 'A' || fv.kind == 'x' {
				// Nested tables/arrays or raw byte arrays: fail closed to full scan.
				return false
			}
			if s, ok := formatAMQP091ScalarText(fv); ok && s != "" {
				add(s)
			}
		}
	}
	if flags&(1<<12) != 0 { // delivery-mode
		if pos >= len(props) {
			return false
		}
		pos++
	}
	if flags&(1<<11) != 0 { // priority
		if pos >= len(props) {
			return false
		}
		pos++
	}
	if flags&(1<<10) != 0 { // correlation-id
		s, ok := readShort()
		if !ok {
			return false
		}
		add(s)
	}
	if flags&(1<<9) != 0 { // reply-to
		s, ok := readShort()
		if !ok {
			return false
		}
		add(s)
	}
	if flags&(1<<8) != 0 { // expiration
		s, ok := readShort()
		if !ok {
			return false
		}
		add(s)
	}
	if flags&(1<<7) != 0 { // message-id
		s, ok := readShort()
		if !ok {
			return false
		}
		add(s)
	}
	if flags&(1<<6) != 0 { // timestamp
		if pos+8 > len(props) {
			return false
		}
		ts := binary.BigEndian.Uint64(props[pos : pos+8])
		pos += 8
		add(strconv.FormatUint(ts, 10))
	}
	for _, bit := range []uint16{1 << 5, 1 << 4, 1 << 3, 1 << 2} { // type, user-id, app-id, cluster-id
		if flags&bit != 0 {
			s, ok := readShort()
			if !ok {
				return false
			}
			add(s)
		}
	}
	return pos == len(props)
}

func insertLiteralSlot(single map[uint64]genericStagedSlot, multi *map[uint64][]genericStagedSlot, key uint64, s genericStagedSlot) {
	if existing, exists := single[key]; !exists {
		single[key] = s
	} else {
		if *multi == nil {
			*multi = make(map[uint64][]genericStagedSlot, 8)
		}
		if len((*multi)[key]) == 0 {
			(*multi)[key] = append((*multi)[key], existing)
		}
		(*multi)[key] = append((*multi)[key], s)
	}
}

func genericStoreViewKept(db integrations.MockMemDb) bool {
	if db == nil || integrations.MockReplaySession(db) {
		return false
	}
	if rev, ok := integrations.OutsidePoolRevision(db, models.GENERIC); ok && !integrations.KeptGeneration(rev) {
		return false
	}
	return true
}

// getOrBuildStagedSnapshot returns the (scopeKey, StagingGeneration)-cached
// generic snapshot (partitioned into filtered / ownUnf / ownAll / bgUnf + O(1)
// literal and masked indexes) for db, building it ONCE per (scopeKey,
// StagingGeneration) outside locks.
func (s *genericDynamicEchoState) getOrBuildStagedSnapshot(ctx context.Context, db integrations.MockMemDb, scopeKey genericDynamicScopeKey, gen uint64) (*genericStagedSnapshot, error) {
	if s == nil || gen == 0 || !integrations.KeptGeneration(gen) || !genericStoreViewKept(db) {
		return nil, nil
	}
	var neKey genericNonExactSnapKey
	var sKey genericStagedSnapKey
	useNonExactKey := false
	var neCall *genericStagedBuildCall
	var exCall *genericStagedBuildCall
	retry := false
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if retry {
			if freshGen, okG := integrations.StagingGenerationOf(db, models.GENERIC); okG && freshGen != 0 && integrations.KeptGeneration(freshGen) {
				gen = freshGen
			}
		}
		nonExact := !integrations.ExactServing(db)
		useNonExactKey = false
		if nonExact {
			if outRev, hasOutRev := integrations.OutsidePoolRevision(db, models.GENERIC); hasOutRev && outRev != 0 && integrations.KeptGeneration(outRev) {
				neKey = genericNonExactSnapKey{
					scope:  scopeKey,
					outRev: outRev,
					winSig: genericWindowSigOf(db),
				}
				useNonExactKey = true
			}
		}
		sKey = genericStagedSnapKey{scope: scopeKey, gen: gen}
		s.mu.Lock()
		if useNonExactKey {
			if snap, ok := s.nonExactSnaps[neKey]; ok && snap.nonExactGenAllowed(gen, s) {
				s.mu.Unlock()
				return snap, nil
			}
			if inflight := s.nonExactInFlight[neKey]; inflight != nil {
				s.mu.Unlock()
				if ctx != nil {
					select {
					case <-inflight.done:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				} else {
					<-inflight.done
				}
				if inflight.err != nil {
					return nil, inflight.err
				}
				if inflight.snap == nil {
					return nil, nil
				}
				if inflight.snap.nonExactGenAllowed(gen, s) {
					return inflight.snap, nil
				}
				retry = true
				continue
			}
			neCall = &genericStagedBuildCall{done: make(chan struct{})}
			if s.nonExactInFlight == nil {
				s.nonExactInFlight = make(map[genericNonExactSnapKey]*genericStagedBuildCall, 4)
			}
			s.nonExactInFlight[neKey] = neCall
			s.mu.Unlock()
			break
		}
		if s.stagedSnaps != nil {
			if snap, ok := s.stagedSnaps[sKey]; ok {
				s.mu.Unlock()
				return snap, nil
			}
		}
		if inflight := s.stagedSnapInFlight[sKey]; inflight != nil {
			s.mu.Unlock()
			if ctx != nil {
				select {
				case <-inflight.done:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			} else {
				<-inflight.done
			}
			if inflight.err != nil {
				return nil, inflight.err
			}
			if inflight.snap == nil {
				return nil, nil
			}
			if inflight.snap.gen == gen {
				return inflight.snap, nil
			}
			retry = true
			continue
		}
		exCall = &genericStagedBuildCall{done: make(chan struct{})}
		if s.stagedSnapInFlight == nil {
			s.stagedSnapInFlight = make(map[genericStagedSnapKey]*genericStagedBuildCall, 4)
		}
		s.stagedSnapInFlight[sKey] = exCall
		s.mu.Unlock()
		break
	}

	var builtSnap *genericStagedSnapshot
	var builtErr error
	defer func() {
		s.mu.Lock()
		if neCall != nil {
			if s.nonExactInFlight[neKey] == neCall {
				delete(s.nonExactInFlight, neKey)
			}
			neCall.snap = builtSnap
			neCall.err = builtErr
			close(neCall.done)
		}
		if exCall != nil {
			if s.stagedSnapInFlight[sKey] == exCall {
				delete(s.stagedSnapInFlight, sKey)
			}
			exCall.snap = builtSnap
			exCall.err = builtErr
			close(exCall.done)
		}
		s.mu.Unlock()
	}()

	if !integrations.OutsideTestView(db) {
		clearGenericOutsideSnapshot(db)
	}
	baseConsumes := s.nonExactConsumes.Load()
	mocks, err := db.GetSessionMocks() //nolint:staticcheck // built once per (scopeKey, StagingGeneration)
	if err != nil {
		builtErr = err
		return nil, err
	}
	postGen, okPost := integrations.StagingGenerationOf(db, models.GENERIC)

	// Classify and count buckets ONCE per recording so a concurrent
	// InBackground state change between Loop 1 and Loop 2 can never route a
	// mock into a nil single-slot map.
	type classifiedMock struct {
		mock *models.Mock
		kind uint8 // 0=filtered, 1=bg, 2=own
	}
	classified := make([]classifiedMock, 0, len(mocks))
	nFilt, nOwn, nBg := 0, 0, 0
	mockReplay := integrations.MockReplaySession(db)
	inOpenTest := !integrations.OutsideTestView(db)
	svSnap, exactSnap := integrations.SequenceViewOf(db)
	var schedSnap *models.WindowSchedule
	if inOpenTest && exactSnap && svSnap.Test != "" {
		schedSnap = integrations.RecordedWindowScheduleOf(db)
	}
	for _, m := range mocks {
		if m == nil || m.Kind != models.GENERIC {
			continue
		}
		if integrations.InBackground(db, m.Name) ||
			(!m.TestModeInfo.IsFiltered && !mockReplay && inOpenTest &&
				integrations.IsOutsideEveryTestRecording(db, m) &&
				!isGenericOpenTestOwnSessionMock(db, svSnap, exactSnap, schedSnap, m)) {
			nBg++
			classified = append(classified, classifiedMock{mock: m, kind: 1})
		} else if m.TestModeInfo.IsFiltered {
			nFilt++
			classified = append(classified, classifiedMock{mock: m, kind: 0})
		} else {
			nOwn++
			classified = append(classified, classifiedMock{mock: m, kind: 2})
		}
	}
	totalSlots := nFilt + nOwn + nBg
	snap := &genericStagedSnapshot{
		gen:      gen,
		filtered: make([]*models.Mock, 0, nFilt),
		ownUnf:   make([]*models.Mock, 0, nOwn),
		ownAll:   make([]*models.Mock, 0, nFilt+nOwn),
		bgUnf:    make([]*models.Mock, 0, nBg),
		mockSlot: make(map[*models.Mock]int, totalSlots),
		gone:     make([]bool, totalSlots),
	}
	if nFilt > 0 {
		snap.filteredSingle = make(map[uint64]genericStagedSlot, nFilt)
		snap.maskedFilteredByPiece = make(map[uint64][]genericMaskedPieceEntry)
	}
	if nOwn > 0 {
		snap.ownUnfSingle = make(map[uint64]genericStagedSlot, nOwn)
		snap.maskedOwnUnfByPiece = make(map[uint64][]genericMaskedPieceEntry)
	}
	if nBg > 0 {
		snap.bgUnfSingle = make(map[uint64]genericStagedSlot, nBg)
		snap.maskedBgUnfByPiece = make(map[uint64][]genericMaskedPieceEntry)
	}

	nextSlot := 0
	bgMaskedCount := 0
	for _, cm := range classified {
		m := cm.mock
		switch cm.kind {
		case 0:
			slot := nextSlot
			nextSlot++
			snap.mockSlot[m] = slot
			ord := len(snap.filtered)
			snap.filtered = append(snap.filtered, m)
			if k, valid := recordedKey(m); valid {
				insertLiteralSlot(snap.filteredSingle, &snap.filteredMulti, k, genericStagedSlot{mock: m, slot: slot})
			}
			if genericMockHasRequestMask(m) && len(m.Noise) > 0 {
				snap.hasNoiseFiltered = true
				nc := s.getNoiseChecker(m.Noise)
				if !hasRedactedRequestNoiseWithNC(m, nc) {
					snap.hasUnmaskedOwn = true
				}
				indexMaskedMockEntry(m, ord, nc, snap.maskedFilteredByPiece, &snap.maskedFilteredFall, &snap.maskedFilteredAll, &snap.maskedFiltPieceMask)
			} else {
				snap.hasUnmaskedOwn = true
			}
		case 1:
			if hasGenericMorePagesMark(m.Spec.GenericResponses) && isPagedBgLent(db, m) {
				continue
			}
			slot := nextSlot
			nextSlot++
			snap.mockSlot[m] = slot
			ord := len(snap.bgUnf)
			snap.bgUnf = append(snap.bgUnf, m)
			if isTDSLogin7Mock(m) {
				snap.tdsLogin7 = append(snap.tdsLogin7, m)
			} else if isTDSPreloginMock(m) {
				snap.tdsPrelogin = append(snap.tdsPrelogin, m)
			}
			if k, valid := recordedKey(m); valid {
				insertLiteralSlot(snap.bgUnfSingle, &snap.bgUnfMulti, k, genericStagedSlot{mock: m, slot: slot})
			}
			if genericMockHasRequestMask(m) && len(m.Noise) > 0 {
				bgMaskedCount++
				if bgMaskedCount <= 64 {
					snap.hasNoiseBgUnf = true
					nc := s.getNoiseChecker(m.Noise)
					indexMaskedMockEntry(m, ord, nc, snap.maskedBgUnfByPiece, &snap.maskedBgUnfFall, &snap.maskedBgUnfAll, &snap.maskedBgPieceMask)
				} else if snap.hasNoiseBgUnf {
					// Large masked background pools (>64) are served via
					// tryGenericShapeBucketOpenRead's O(1) clear-slot index
					// without compiling/retaining thousands of NoiseCheckers.
					snap.hasNoiseBgUnf = false
					snap.maskedBgUnfByPiece = nil
					snap.maskedBgUnfFall = nil
					snap.maskedBgUnfAll = nil
					snap.maskedBgPieceMask = 0
				}
			}
		default:
			slot := nextSlot
			nextSlot++
			snap.mockSlot[m] = slot
			ord := len(snap.ownUnf)
			snap.ownUnf = append(snap.ownUnf, m)
			if k, valid := recordedKey(m); valid {
				insertLiteralSlot(snap.ownUnfSingle, &snap.ownUnfMulti, k, genericStagedSlot{mock: m, slot: slot})
			}
			if genericMockHasRequestMask(m) && len(m.Noise) > 0 {
				snap.hasNoiseOwnUnf = true
				nc := s.getNoiseChecker(m.Noise)
				if !hasRedactedRequestNoiseWithNC(m, nc) {
					snap.hasUnmaskedOwn = true
				}
				indexMaskedMockEntry(m, ord, nc, snap.maskedOwnUnfByPiece, &snap.maskedOwnUnfFall, &snap.maskedOwnUnfAll, &snap.maskedOwnPieceMask)
			} else {
				snap.hasUnmaskedOwn = true
			}
		}
	}
	snap.ownAll = append(snap.ownAll, snap.filtered...)
	snap.ownAll = append(snap.ownAll, snap.ownUnf...)

	if useNonExactKey {
		postOutRev, okPostOut := integrations.OutsidePoolRevision(db, models.GENERIC)
		postWin := genericWindowSigOf(db)
		if okPost && okPostOut && postOutRev == neKey.outRev && postWin == neKey.winSig && integrations.KeptGeneration(postGen) {
			snap.nonExact = true
			snap.nonExactBaseGen = postGen
			snap.nonExactBaseConsumes = baseConsumes
			snap.nonExactOutRev = postOutRev
			snap.nonExactWinSig = postWin
			s.mu.Lock()
			if s.nonExactSnaps == nil {
				s.nonExactSnaps = make(map[genericNonExactSnapKey]*genericStagedSnapshot, 4)
			}
			if _, exists := s.nonExactSnaps[neKey]; !exists {
				for len(s.nonExactSnaps) >= maxGenericDynamicScopes && len(s.nonExactSnapOrder) > 0 {
					oldest := s.nonExactSnapOrder[0]
					s.nonExactSnapOrder = s.nonExactSnapOrder[1:]
					delete(s.nonExactSnaps, oldest)
				}
				s.nonExactSnapOrder = append(s.nonExactSnapOrder, neKey)
			}
			s.nonExactSnaps[neKey] = snap
			s.mu.Unlock()
		}
	} else if okPost && postGen == gen && integrations.KeptGeneration(postGen) {
		s.mu.Lock()
		if s.stagedSnaps == nil {
			s.stagedSnaps = make(map[genericStagedSnapKey]*genericStagedSnapshot, 4)
		}
		if existing, ok := s.stagedSnaps[sKey]; ok {
			snap = existing
		} else {
			for len(s.stagedSnaps) >= maxGenericDynamicScopes && len(s.stagedSnapOrder) > 0 {
				oldest := s.stagedSnapOrder[0]
				s.stagedSnapOrder = s.stagedSnapOrder[1:]
				delete(s.stagedSnaps, oldest)
			}
			s.stagedSnaps[sKey] = snap
			s.stagedSnapOrder = append(s.stagedSnapOrder, sKey)
		}
		s.mu.Unlock()
	}
	builtSnap = snap
	return snap, nil
}

func (s *genericDynamicEchoState) clearStagedSnaps() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if len(s.stagedSnaps) > 0 {
		s.stagedSnaps = nil
		s.stagedSnapOrder = nil
	}
	if len(s.nonExactSnaps) > 0 {
		s.nonExactSnaps = nil
		s.nonExactSnapOrder = nil
	}
	s.mu.Unlock()
}

func (s *genericDynamicEchoState) invalidateStagedSnapshot(scopeKey genericDynamicScopeKey, gen uint64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.stagedSnaps != nil {
		if gen == 0 {
			s.stagedSnaps = nil
			s.stagedSnapOrder = nil
		} else {
			delete(s.stagedSnaps, genericStagedSnapKey{scope: scopeKey, gen: gen})
		}
	}
	if s.nonExactSnaps != nil {
		if gen == 0 {
			s.nonExactSnaps = nil
			s.nonExactSnapOrder = nil
		} else {
			for k := range s.nonExactSnaps {
				if k.scope == scopeKey {
					delete(s.nonExactSnaps, k)
				}
			}
		}
	}
	s.mu.Unlock()
}

const maxGenericAnsweredOwnLiveEntries = 4096

func hashChunksSHA256(chunks [][]byte) ([32]byte, int) {
	if len(chunks) == 1 {
		return sha256.Sum256(chunks[0]), len(chunks[0])
	}
	h := sha256.New()
	total := 0
	for _, ch := range chunks {
		if len(ch) > 0 {
			_, _ = h.Write(ch)
			total += len(ch)
		}
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, total
}

// consumeOwnAndRecordLive atomically consumes an own mock and files it under
// the SHA-256 digest and byte length of the live request bytes it answered, so
// Door (b) repeat detection matches identical live calls in O(1) bounded memory
// (never recorded bytes of a mock taken by a look-alike) without racing
// concurrent identical live requests.
func consumeOwnAndRecordLive(serving, db integrations.MockMemDb, matched, updated *models.Mock, useOutsidePool, outside bool, reqBuff [][]byte, reqKey uint64) bool {
	if outside || integrations.OutsideTestView(db) {
		if !consumeGenericMock(serving, db, matched, updated, useOutsidePool, false) {
			return false
		}
		if st, epoch, _, _ := getGenericDynamicEcho(db); st != nil && matched != nil && matched.Name != "" {
			st.markWholeOwnConsumed(epoch, matched.Name)
		}
		return true
	}
	st, epoch, scopeKey, hasScope := getGenericDynamicEcho(db)
	if st == nil || !hasScope {
		if !consumeGenericMock(serving, db, matched, updated, useOutsidePool, false) {
			return false
		}
		if st != nil && matched != nil && matched.Name != "" {
			st.markWholeOwnConsumed(epoch, matched.Name)
		}
		return true
	}
	// Hash live request bytes and extract CQL prep ID outside locks so
	// multi-KB payloads never contend on the state mutex. Never hold a parser
	// mutex across consumeGenericMock (MockManager.OnConsume hooks may re-enter).
	digest, total := hashChunksSHA256(reqBuff)
	st.inFlightLiveTakes.Add(1)
	defer st.inFlightLiveTakes.Add(-1)
	if !consumeGenericMock(serving, db, matched, updated, useOutsidePool, false) {
		return false
	}
	if matched != nil && matched.Name != "" {
		st.markWholeOwnConsumed(epoch, matched.Name)
	}
	if total == 0 {
		return true
	}
	var liveMock *models.Mock
	var cqlNormDigest [32]byte
	var cqlNormLen int
	var cqlNormTS []byte
	var cqlAnsweredAt time.Time
	hasCQLNorm := false
	var ldapNormDigest [32]byte
	var ldapNormLen int
	hasLDAPNorm := false
	var boltNormDigest [32]byte
	var boltNormLen int
	hasBoltNorm := false
	var chNormDigest [32]byte
	var chNormLen int
	hasCHNorm := false
	var tdsNormDigest [32]byte
	var tdsNormLen int
	hasTDSNorm := false
	var mcBinNormDigest [32]byte
	var mcBinNormLen int
	hasMCBinNorm := false
	if total <= 4096 {
		liveRawCopy := make([]byte, 0, total)
		for _, c := range reqBuff {
			liveRawCopy = append(liveRawCopy, c...)
		}
		var reqPayload models.Payload
		if isUTF8TextPayload(liveRawCopy) {
			reqPayload = models.Payload{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: models.String, Data: string(liveRawCopy)}},
			}
		} else {
			reqPayload = models.Payload{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: binaryPayload, Data: base64.StdEncoding.EncodeToString(liveRawCopy)}},
			}
		}
		answeredAt := integrations.AppClockNow(db, time.Now())
		liveMock = &models.Mock{
			Name: matched.Name,
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: answeredAt,
				GenericRequests:  []models.Payload{reqPayload},
				GenericResponses: matched.Spec.GenericResponses,
			},
			TestModeInfo: matched.TestModeInfo,
		}
	} else if total <= 64*1024 {
		// Keep only a bounded 32-byte SHA-256 normalized digest (zero body
		// bytes retained) for >4 KiB CQL, LDAP, and Bolt reads so repeated
		// large reads with changing stream/message IDs or bookmarks match.
		liveRaw := joinChunksBounded(reqBuff, total)
		if looksLikeCQLQueryOrExecutePrefix(reqBuff) {
			if norm, tsBytes, ok := normalizeCQLForColdCache(liveRaw); ok && len(norm) > 0 {
				cqlNormDigest = sha256.Sum256(norm)
				cqlNormLen = len(norm)
				if len(tsBytes) == 8 {
					cqlNormTS = append([]byte(nil), tsBytes...)
				}
				cqlAnsweredAt = integrations.AppClockNow(db, time.Now())
				hasCQLNorm = true
			}
		} else if op, okOp := parseLDAPBERRequestOp(liveRaw); okOp && (op == 0x60 || op == 0x63 || op == 0x6e) {
			if norm, okL := normalizeLDAPMessageID(liveRaw); okL && len(norm) > 0 {
				ldapNormDigest = sha256.Sum256(norm)
				ldapNormLen = len(norm)
				hasLDAPNorm = true
			}
		} else if norm, okB := normalizeBoltBookmarksForColdCache(liveRaw); okB && len(norm) > 0 {
			boltNormDigest = sha256.Sum256(norm)
			boltNormLen = len(norm)
			hasBoltNorm = true
		} else if norm, okCH := normalizeClickHouseQueryForColdCache(liveRaw); okCH && len(norm) > 0 {
			chNormDigest = sha256.Sum256(norm)
			chNormLen = len(norm)
			hasCHNorm = true
		} else if norm, okTDS := normalizeTDSForColdCache(liveRaw); okTDS && len(norm) > 0 {
			tdsNormDigest = sha256.Sum256(norm)
			tdsNormLen = len(norm)
			hasTDSNorm = true
		} else if norm, okMC := normalizeMemcachedBinaryReadForColdCache(liveRaw); okMC && len(norm) > 0 {
			mcBinNormDigest = sha256.Sum256(norm)
			mcBinNormLen = len(norm)
			hasMCBinNorm = true
		}
	}
	prepID, hasPrepID := extractCQLPreparedSelectResponseID(reqBuff, matched.Spec.GenericResponses)
	var tdsPrepKey tdsConnHandleKey
	var tdsPrepIsSel, hasTDSPrep bool
	var tdsPrepCols []string
	var hasTDSPrepCols bool
	if firstByte, okB := firstNonEmptyChunkByte(reqBuff); okB && firstByte == 0x03 {
		tdsPrepKey, tdsPrepIsSel, hasTDSPrep = extractTDSPreparedHandleFromMock(matched)
		if hasTDSPrep {
			livePrepRaw := joinChunksPrefix(reqBuff, 64*1024)
			if liveRawCols, okLC := extractTDSPreparedParamCols(livePrepRaw); okLC {
				tdsPrepCols = liveRawCols
				hasTDSPrepCols = true
			} else if recCols, okRC := extractTDSPreparedColsFromMock(matched); okRC {
				tdsPrepCols = recCols
				hasTDSPrepCols = true
			}
		}
	}
	var recKey uint64
	var recDigest [32]byte
	var recTotal int
	hasRecDiff := false
	if rk, okRK := recordedKey(matched); okRK {
		if recRaw, okRec := recordedPayloadsBytes(matched.Spec.GenericRequests, maxGenericDynamicValBytes); okRec && len(recRaw) > 0 {
			rd := sha256.Sum256(recRaw)
			if len(recRaw) != total || rd != digest {
				recKey = rk
				recDigest = rd
				recTotal = len(recRaw)
				hasRecDiff = true
			}
		}
	}
	st.mu.Lock()
	if epoch == 0 || st.epoch == epoch {
		if st.scopes == nil {
			st.scopes = make(map[genericDynamicScopeKey]*genericDynamicScopeBindings)
		}
		sc := st.scopes[scopeKey]
		if sc == nil {
			st.evictOldestScopeLocked()
			sc = &genericDynamicScopeBindings{
				bound:    make(map[string]string),
				revBound: make(map[string]string),
			}
			st.scopes[scopeKey] = sc
			st.scopeOrder = append(st.scopeOrder, scopeKey)
		}
		if sc.answeredOwnCount < maxGenericAnsweredOwnLiveEntries {
			if sc.answeredOwnLive == nil {
				sc.answeredOwnLive = make(map[uint64][]genericAnsweredOwnLive)
			}
			sc.answeredOwnLive[reqKey] = append(sc.answeredOwnLive[reqKey], genericAnsweredOwnLive{
				liveDigest: digest,
				liveLen:    total,
				mock:       matched,
			})
			if hasRecDiff {
				if sc.answeredOwnRecorded == nil {
					sc.answeredOwnRecorded = make(map[uint64][]genericAnsweredOwnLive)
				}
				sc.answeredOwnRecorded[recKey] = append(sc.answeredOwnRecorded[recKey], genericAnsweredOwnLive{
					liveDigest: recDigest,
					liveLen:    recTotal,
					mock:       matched,
				})
			}
			sc.answeredOwnMocks = append(sc.answeredOwnMocks, genericAnsweredOwnEntry{
				mock:            matched,
				liveMock:        liveMock,
				cqlNormDigest:   cqlNormDigest,
				cqlNormLen:      cqlNormLen,
				cqlNormTS:       cqlNormTS,
				cqlAnsweredAt:   cqlAnsweredAt,
				hasCQLNorm:      hasCQLNorm,
				ldapNormDigest:  ldapNormDigest,
				ldapNormLen:     ldapNormLen,
				hasLDAPNorm:     hasLDAPNorm,
				boltNormDigest:  boltNormDigest,
				boltNormLen:     boltNormLen,
				hasBoltNorm:     hasBoltNorm,
				chNormDigest:    chNormDigest,
				chNormLen:       chNormLen,
				hasCHNorm:       hasCHNorm,
				tdsNormDigest:   tdsNormDigest,
				tdsNormLen:      tdsNormLen,
				hasTDSNorm:      hasTDSNorm,
				mcBinNormDigest: mcBinNormDigest,
				mcBinNormLen:    mcBinNormLen,
				hasMCBinNorm:    hasMCBinNorm,
			})
			sc.answeredOwnCount++
		}
		if hasPrepID {
			if st.preparedSelectIDs == nil {
				st.preparedSelectIDs = make(map[string]struct{}, 8)
			}
			if len(st.preparedSelectIDs) < 1024 {
				st.preparedSelectIDs[prepID] = struct{}{}
			}
		}
		if hasTDSPrep {
			if st.tdsPreparedSelectHandles == nil {
				st.tdsPreparedSelectHandles = make(map[tdsConnHandleKey]bool, 8)
			}
			if prev, exists := st.tdsPreparedSelectHandles[tdsPrepKey]; exists {
				st.tdsPreparedSelectHandles[tdsPrepKey] = prev && tdsPrepIsSel
			} else {
				st.tdsPreparedSelectHandles[tdsPrepKey] = tdsPrepIsSel
			}
			if hasTDSPrepCols {
				if st.tdsPreparedHandleCols == nil {
					st.tdsPreparedHandleCols = make(map[tdsConnHandleKey]tdsPreparedHandleColsEntry, 8)
				}
				mergeTDSPreparedColsLocked(st.tdsPreparedHandleCols, tdsPrepKey, tdsPrepCols, true)
			}
		}
	}
	st.mu.Unlock()
	return true
}

func (s *genericDynamicEchoState) answeredOwnMocksSnapshot(scopeKey genericDynamicScopeKey, hasScope bool) []*models.Mock {
	if s == nil || !hasScope {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := s.scopes[scopeKey]
	if sc == nil || len(sc.answeredOwnMocks) == 0 {
		return nil
	}
	out := make([]*models.Mock, 0, len(sc.answeredOwnMocks))
	for _, e := range sc.answeredOwnMocks {
		if e.mock != nil {
			out = append(out, e.mock)
		}
	}
	return out
}

func (s *genericDynamicEchoState) lookupTDSReadUnboundMemo(scopeKey genericDynamicScopeKey, hasScope bool, k tdsReadUnboundKey) (bool, bool) {
	if s == nil || !hasScope {
		return false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := s.scopes[scopeKey]
	if sc == nil || len(sc.tdsReadUnboundMemo) == 0 {
		return false, false
	}
	v, ok := sc.tdsReadUnboundMemo[k]
	return v, ok
}

func (s *genericDynamicEchoState) storeTDSReadUnboundMemo(scopeKey genericDynamicScopeKey, hasScope bool, k tdsReadUnboundKey, v bool) {
	if s == nil || !hasScope {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := s.ensureScopeLocked(scopeKey)
	if sc.tdsReadUnboundMemo == nil {
		sc.tdsReadUnboundMemo = make(map[tdsReadUnboundKey]bool, 32)
	}
	if len(sc.tdsReadUnboundMemo) < 4096 {
		sc.tdsReadUnboundMemo[k] = v
	}
}

func (s *genericDynamicEchoState) getOrBuildTDSOwnSummary(scopeKey genericDynamicScopeKey, hasScope bool, m *models.Mock) *tdsOwnMockSummary {
	if m == nil {
		return &tdsOwnMockSummary{}
	}
	if s != nil && hasScope {
		s.mu.Lock()
		if sc := s.scopes[scopeKey]; sc != nil {
			if sum, ok := sc.tdsOwnMockInfo[m]; ok {
				s.mu.Unlock()
				return sum
			}
		}
		s.mu.Unlock()
	}
	sum := buildTDSOwnMockSummary(m)
	if s != nil && hasScope {
		s.mu.Lock()
		sc := s.ensureScopeLocked(scopeKey)
		if sc.tdsOwnMockInfo == nil {
			sc.tdsOwnMockInfo = make(map[*models.Mock]*tdsOwnMockSummary, 32)
		}
		if len(sc.tdsOwnMockInfo) < 4096 {
			sc.tdsOwnMockInfo[m] = sum
		}
		s.mu.Unlock()
	}
	return sum
}

type tdsConnHandleKey struct {
	connID string
	handle int32
}

type tdsPreparedHandleColsEntry struct {
	cols      []string
	ambiguous bool
	live      bool
}

func tdsStringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func mergeTDSPreparedColsLocked(dst map[tdsConnHandleKey]tdsPreparedHandleColsEntry, key tdsConnHandleKey, cols []string, overwriteLive bool) {
	const maxTDSPreparedColsEntries = 2048
	if prev, exists := dst[key]; exists {
		if overwriteLive {
			dst[key] = tdsPreparedHandleColsEntry{cols: cols, live: true}
			return
		}
		if prev.live {
			return
		}
		if prev.ambiguous || !tdsStringSlicesEqual(prev.cols, cols) {
			dst[key] = tdsPreparedHandleColsEntry{ambiguous: true}
		}
		return
	}
	if len(dst) >= maxTDSPreparedColsEntries {
		return
	}
	dst[key] = tdsPreparedHandleColsEntry{cols: cols, live: overwriteLive}
}

func extractTDSPreparedColsFromMock(m *models.Mock) ([]string, bool) {
	if m == nil || len(m.Spec.GenericRequests) == 0 {
		return nil, false
	}
	recRaw, okRaw := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
	if !okRaw || len(recRaw) < 16 || recRaw[0] != 0x03 {
		return nil, false
	}
	return extractTDSPreparedParamCols(recRaw)
}

func (s *genericDynamicEchoState) lookupTDSPreparedSelect(connID string, handle int32) (bool, bool) {
	if s == nil {
		return false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.tdsPreparedSelectHandles) == 0 {
		return false, false
	}
	if isSel, ok := s.tdsPreparedSelectHandles[tdsConnHandleKey{connID: connID, handle: handle}]; ok {
		return isSel, true
	}
	if connID != "" {
		return false, false
	}
	var found, foundSel bool
	for k, isSel := range s.tdsPreparedSelectHandles {
		if k.handle != handle {
			continue
		}
		if !found {
			found = true
			foundSel = isSel
		} else if foundSel != isSel {
			return false, false
		}
	}
	return foundSel, found
}

func (s *genericDynamicEchoState) lookupTDSPreparedCols(connID string, handle int32) ([]string, bool, bool) {
	if s == nil {
		return nil, false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.tdsPreparedHandleCols) == 0 {
		return nil, false, false
	}
	if entry, ok := s.tdsPreparedHandleCols[tdsConnHandleKey{connID: connID, handle: handle}]; ok {
		return entry.cols, true, entry.ambiguous
	}
	if connID != "" {
		return nil, false, false
	}
	var found bool
	var foundCols []string
	for k, entry := range s.tdsPreparedHandleCols {
		if k.handle != handle {
			continue
		}
		if entry.ambiguous {
			return nil, true, true
		}
		if !found {
			found = true
			foundCols = entry.cols
		} else if !tdsStringSlicesEqual(foundCols, entry.cols) {
			return nil, true, true
		}
	}
	return foundCols, found, false
}

func (s *genericDynamicEchoState) tdsAnyConnHasHandleCols(handle int32, wantCols []string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, entry := range s.tdsPreparedHandleCols {
		if k.handle == handle && !entry.ambiguous && tdsStringSlicesEqual(entry.cols, wantCols) {
			return true
		}
	}
	return false
}

func (s *genericDynamicEchoState) hasOutsideDiskMiss(db integrations.MockMemDb, digest [32]byte) bool {
	if s == nil {
		return false
	}
	curGen, hasGen := integrations.RecordedSetGenOf(db)
	if !hasGen {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.outsideDiskMissHasGen || s.outsideDiskMissGen != curGen {
		s.outsideDiskMisses = nil
		s.outsideDiskMissGen = curGen
		s.outsideDiskMissHasGen = true
		return false
	}
	_, hit := s.outsideDiskMisses[digest]
	return hit
}

func (s *genericDynamicEchoState) noteOutsideDiskMiss(db integrations.MockMemDb, digest [32]byte) {
	if s == nil {
		return
	}
	curGen, hasGen := integrations.RecordedSetGenOf(db)
	if !hasGen {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.outsideDiskMissHasGen || s.outsideDiskMissGen != curGen {
		s.outsideDiskMisses = nil
		s.outsideDiskMissGen = curGen
		s.outsideDiskMissHasGen = true
	}
	if len(s.outsideDiskMisses) >= 1024 {
		return
	}
	if s.outsideDiskMisses == nil {
		s.outsideDiskMisses = make(map[[32]byte]struct{}, 16)
	}
	s.outsideDiskMisses[digest] = struct{}{}
}

func ensureTDSPreparedHandlesScanned(db integrations.MockMemDb, st *genericDynamicEchoState, epoch uint64) {
	if db == nil || st == nil {
		return
	}
	st.mu.Lock()
	scanned := st.preparedSelectScanned
	st.mu.Unlock()
	if !scanned {
		scanPreparedSelectIDsIntoSet(db, st, epoch)
	}
}

func tdsExecuteDigest(raw []byte) ([32]byte, bool) {
	if norm, ok := normalizeTDSBatchReadForColdCache(raw); ok {
		return sha256.Sum256(norm), true
	}
	return [32]byte{}, false
}

func extractTDSPreparedHandleFromMock(m *models.Mock) (key tdsConnHandleKey, isSel bool, ok bool) {
	if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
		return tdsConnHandleKey{}, false, false
	}
	recRaw, okRaw := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
	if !okRaw || len(recRaw) < 16 || recRaw[0] != 0x03 {
		return tdsConnHandleKey{}, false, false
	}
	isPrep, sel := isTDSRPCPreparedSelectSQL(recRaw)
	if !isPrep {
		return tdsConnHandleKey{}, false, false
	}
	handle, okH := parseTDSPreparedHandleFromResponse(m.Spec.GenericResponses)
	if !okH {
		return tdsConnHandleKey{}, false, false
	}
	connID := ""
	if m.Spec.Metadata != nil {
		connID = m.Spec.Metadata["connID"]
	}
	return tdsConnHandleKey{connID: connID, handle: handle}, sel, true
}

func lookupAnsweredOwnLive(db integrations.MockMemDb, reqBuff [][]byte, reqKey uint64) (*models.Mock, bool) {
	if db == nil || len(reqBuff) == 0 || integrations.OutsideTestView(db) {
		return nil, false
	}
	if _, oneView := answeredExchanges(db); !oneView {
		return nil, false
	}
	st, _, scopeKey, hasScope := getGenericDynamicEcho(db)
	if st == nil || !hasScope {
		return nil, false
	}
	// Compute SHA-256 digest outside locks.
	digest, total := hashChunksSHA256(reqBuff)
	findLocked := func() (*models.Mock, bool) {
		sc := st.scopes[scopeKey]
		if sc == nil || len(sc.answeredOwnLive) == 0 {
			return nil, false
		}
		bucket := sc.answeredOwnLive[reqKey]
		for i := len(bucket) - 1; i >= 0; i-- {
			if bucket[i].mock != nil && bucket[i].liveLen == total && bucket[i].liveDigest == digest {
				return bucket[i].mock, true
			}
		}
		return nil, false
	}
	st.mu.Lock()
	if m, ok := findLocked(); ok {
		st.mu.Unlock()
		return m, true
	}
	st.mu.Unlock()
	if st.waitInFlightLiveTakes(50 * time.Millisecond) {
		st.mu.Lock()
		m, ok := findLocked()
		st.mu.Unlock()
		return m, ok
	}
	return nil, false
}

// lookupAnsweredOwnRecorded checks whether an already-answered own recording
// of the open test had recorded request bytes equal to reqBuff (even if a
// different live call consumed that recording first).
func lookupAnsweredOwnRecorded(db integrations.MockMemDb, reqBuff [][]byte, reqKey uint64) (*models.Mock, bool) {
	if db == nil || len(reqBuff) == 0 || integrations.OutsideTestView(db) {
		return nil, false
	}
	if _, oneView := answeredExchanges(db); !oneView {
		return nil, false
	}
	st, _, scopeKey, hasScope := getGenericDynamicEcho(db)
	if st == nil || !hasScope {
		return nil, false
	}
	digest, total := hashChunksSHA256(reqBuff)
	findLocked := func() (*models.Mock, bool) {
		sc := st.scopes[scopeKey]
		if sc == nil || len(sc.answeredOwnRecorded) == 0 {
			return nil, false
		}
		bucket := sc.answeredOwnRecorded[reqKey]
		for i := len(bucket) - 1; i >= 0; i-- {
			if bucket[i].mock != nil && bucket[i].liveLen == total && bucket[i].liveDigest == digest {
				return bucket[i].mock, true
			}
		}
		return nil, false
	}
	st.mu.Lock()
	if m, ok := findLocked(); ok {
		st.mu.Unlock()
		return m, true
	}
	st.mu.Unlock()
	if st.waitInFlightLiveTakes(50 * time.Millisecond) {
		st.mu.Lock()
		m, ok := findLocked()
		st.mu.Unlock()
		return m, ok
	}
	return nil, false
}

func scanPreparedSelectIDsIntoSet(db integrations.MockMemDb, st *genericDynamicEchoState, epoch uint64) {
	if db == nil || st == nil {
		return
	}
	found := make(map[string]struct{})
	tdsHandles := make(map[tdsConnHandleKey]bool)
	tdsHandleCols := make(map[tdsConnHandleKey]tdsPreparedHandleColsEntry)
	type tdsExecRec struct {
		key    tdsConnHandleKey
		digest [32]byte
	}
	var tdsExecs []tdsExecRec
	visitMock := func(m *models.Mock) {
		if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
			return
		}
		if prepID, ok := extractCQLPreparedSelectIDFromMock(m); ok {
			if len(found) < 1024 {
				found[prepID] = struct{}{}
			}
		}
		recRaw, okRaw := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
		if !okRaw || len(recRaw) < 16 || recRaw[0] != 0x03 {
			return
		}
		connID := ""
		if m.Spec.Metadata != nil {
			connID = m.Spec.Metadata["connID"]
		}
		if isPrep, isSel := isTDSRPCPreparedSelectSQL(recRaw); isPrep {
			if handle, okH := parseTDSPreparedHandleFromResponse(m.Spec.GenericResponses); okH {
				k := tdsConnHandleKey{connID: connID, handle: handle}
				if prev, exists := tdsHandles[k]; exists {
					tdsHandles[k] = prev && isSel
				} else {
					tdsHandles[k] = isSel
				}
				if cols, okC := extractTDSPreparedParamCols(recRaw); okC {
					mergeTDSPreparedColsLocked(tdsHandleCols, k, cols, false)
				}
			}
			return
		}
		if handle, okExec := parseTDSExecuteHandleFromRequest(recRaw); okExec {
			if dig, okDig := tdsExecuteDigest(recRaw); okDig {
				tdsExecs = append(tdsExecs, tdsExecRec{
					key:    tdsConnHandleKey{connID: connID, handle: handle},
					digest: dig,
				})
			}
		}
	}
	preGen, preHasGen := integrations.RecordedSetGenOf(db)
	hadLoadErr := false
	whole, err := integrations.RangeRecordedSet(db, models.GENERIC, func(_ string, load func() (*models.Mock, error)) bool {
		m, lerr := load()
		if lerr != nil {
			hadLoadErr = true
			return true
		}
		if m == nil {
			return true
		}
		if m.Kind != models.GENERIC {
			return true
		}
		visitMock(m)
		return true
	})
	if err != nil || !whole {
		hadLoadErr = false
		whole, err = integrations.RangeAllRecordedSet(db, func(_ string, load func() (*models.Mock, error)) bool {
			m, lerr := load()
			if lerr != nil {
				hadLoadErr = true
				return true
			}
			if m == nil {
				return true
			}
			if m.Kind != models.GENERIC {
				return true
			}
			visitMock(m)
			return true
		})
	}
	if err != nil || !whole {
		if sm, serr := db.GetSessionMocks(); serr == nil { //nolint:staticcheck // fallback scan when SetRecordedAll is absent
			for _, m := range sm {
				visitMock(m)
			}
		}
		for _, m := range integrations.SpentBackground(db, models.GENERIC) {
			visitMock(m)
		}
	}
	curGen, hasGen := integrations.RecordedSetGenOf(db)
	st.mu.Lock()
	if epoch == 0 || st.epoch == epoch {
		if len(found) > 0 {
			if st.preparedSelectIDs == nil {
				st.preparedSelectIDs = make(map[string]struct{}, len(found))
			}
			for id := range found {
				if len(st.preparedSelectIDs) < 1024 {
					st.preparedSelectIDs[id] = struct{}{}
				}
			}
		}
		if len(tdsHandles) > 0 {
			if st.tdsPreparedSelectHandles == nil {
				st.tdsPreparedSelectHandles = make(map[tdsConnHandleKey]bool, len(tdsHandles))
			}
			for k, isSel := range tdsHandles {
				if prev, exists := st.tdsPreparedSelectHandles[k]; exists {
					st.tdsPreparedSelectHandles[k] = prev && isSel
				} else {
					st.tdsPreparedSelectHandles[k] = isSel
				}
			}
		}
		if len(tdsHandleCols) > 0 {
			if st.tdsPreparedHandleCols == nil {
				st.tdsPreparedHandleCols = make(map[tdsConnHandleKey]tdsPreparedHandleColsEntry, len(tdsHandleCols))
			}
			for k, entry := range tdsHandleCols {
				if entry.ambiguous {
					if prev, exists := st.tdsPreparedHandleCols[k]; !exists || !prev.live {
						st.tdsPreparedHandleCols[k] = tdsPreparedHandleColsEntry{ambiguous: true}
					}
					continue
				}
				mergeTDSPreparedColsLocked(st.tdsPreparedHandleCols, k, entry.cols, false)
			}
		}
		for _, ex := range tdsExecs {
			if st.tdsPreparedSelectHandles != nil && st.tdsPreparedSelectHandles[ex.key] {
				if st.tdsPreparedSelectExecDigests == nil {
					st.tdsPreparedSelectExecDigests = make(map[[32]byte]struct{}, len(tdsExecs))
				}
				st.tdsPreparedSelectExecDigests[ex.digest] = struct{}{}
			}
		}
		if err == nil && whole && !hadLoadErr && (!preHasGen || (hasGen && curGen == preGen)) {
			st.preparedSelectScanned = true
			if hasGen {
				st.preparedSelectGen = curGen
				st.preparedSelectHasGen = true
			}
		}
	}
	st.mu.Unlock()
}

func firstNonEmptyChunkByte(chunks [][]byte) (byte, bool) {
	for _, ch := range chunks {
		if len(ch) > 0 {
			return ch[0], true
		}
	}
	return 0, false
}

// isGenericReadForRepeat decides whether a repeated equal own call (Door (b))
// may replay lastOwn. For MS-TDS sp_execute (ProcID 12), it judges strictly by
// lastOwn's own recorded (connID, handle) -- scanning the recorded set first if
// the handle is not yet in state -- so a prepare from start-up, another test,
// or before a reopened window is still found, while identical sp_execute bytes
// on two connections (SELECT on conn-1, UPDATE on conn-2) never cross-contaminate.
func isGenericReadForRepeat(db integrations.MockMemDb, lastOwn *models.Mock, reqBuff [][]byte, isReadReq func() bool) bool {
	if db != nil && lastOwn != nil && !integrations.OutsideTestView(db) {
		if firstByte, okB := firstNonEmptyChunkByte(reqBuff); okB && firstByte == 0x03 {
			raw := joinChunksPrefix(reqBuff, 64*1024)
			if handle, okExec := parseTDSExecuteHandleFromRequest(raw); okExec {
				st, epoch, _, _ := getGenericDynamicEcho(db)
				if st == nil {
					return false
				}
				connID := ""
				if lastOwn.Spec.Metadata != nil {
					connID = lastOwn.Spec.Metadata["connID"]
				}
				k := tdsConnHandleKey{connID: connID, handle: handle}
				st.mu.Lock()
				isSel, exists := st.tdsPreparedSelectHandles[k]
				scanned := st.preparedSelectScanned
				st.mu.Unlock()
				if exists {
					return isSel
				}
				if !scanned {
					scanPreparedSelectIDsIntoSet(db, st, epoch)
					st.mu.Lock()
					isSel, exists = st.tdsPreparedSelectHandles[k]
					st.mu.Unlock()
					return exists && isSel
				}
				return false
			}
		}
	}
	return isReadReq()
}

func isKnownPreparedSelectExecute(db integrations.MockMemDb, reqBuff [][]byte) bool {
	if db == nil || len(reqBuff) == 0 || integrations.OutsideTestView(db) {
		return false
	}
	if firstByte, okB := firstNonEmptyChunkByte(reqBuff); okB && firstByte == 0x03 {
		raw := joinChunksPrefix(reqBuff, 64*1024)
		if _, okExec := parseTDSExecuteHandleFromRequest(raw); okExec {
			dig, okDig := tdsExecuteDigest(raw)
			if !okDig {
				return false
			}
			st, epoch, _, _ := getGenericDynamicEcho(db)
			if st == nil {
				return false
			}
			st.mu.Lock()
			_, knownSel := st.tdsPreparedSelectExecDigests[dig]
			scanned := st.preparedSelectScanned
			st.mu.Unlock()
			if knownSel {
				return true
			}
			if !scanned {
				scanPreparedSelectIDsIntoSet(db, st, epoch)
				st.mu.Lock()
				_, knownSel = st.tdsPreparedSelectExecDigests[dig]
				st.mu.Unlock()
				return knownSel
			}
			return false
		}
	}
	bare, v5Framed := looksLikeCQLRequestPrefix(reqBuff, 0x0a)
	if !bare && !v5Framed {
		return false
	}
	raw := joinChunksPrefix(reqBuff, 64*1024)
	if v5Framed {
		if inner, ok := unwrapCassandraV5Frames(raw); ok {
			raw = inner
		} else if !bare {
			return false
		}
	}
	prepID, ok := parseCassandraExecutePrepID(raw)
	if !ok || len(prepID) == 0 {
		return false
	}
	st, epoch, _, _ := getGenericDynamicEcho(db)
	if st == nil {
		return false
	}
	st.mu.Lock()
	_, found := st.preparedSelectIDs[string(prepID)]
	scanned := st.preparedSelectScanned
	st.mu.Unlock()
	if found {
		return true
	}
	if !scanned {
		scanPreparedSelectIDsIntoSet(db, st, epoch)
		st.mu.Lock()
		_, found = st.preparedSelectIDs[string(prepID)]
		st.mu.Unlock()
	}
	return found
}

// findAnsweredOwnDynamicRead searches already-answered own mocks in this test
// scope (latest first), comparing the incoming live call against the LIVE
// request bytes each recording actually answered (not its recorded bytes) so a
// later-day read for date D-1 never collides with a recording of D-1 that
// already answered live call D. Never called for writes.
func looksLikeCQLQueryOrExecutePrefix(reqBuff [][]byte) bool {
	if b, v5 := looksLikeCQLRequestPrefix(reqBuff, 0x0a); b || v5 {
		return true
	}
	b, v5 := looksLikeCQLRequestPrefix(reqBuff, 0x07)
	return b || v5
}

func (st *genericDynamicEchoState) ensureScopeLocked(scopeKey genericDynamicScopeKey) *genericDynamicScopeBindings {
	if st.scopes == nil {
		st.scopes = make(map[genericDynamicScopeKey]*genericDynamicScopeBindings)
	}
	sc := st.scopes[scopeKey]
	if sc == nil {
		st.evictOldestScopeLocked()
		sc = &genericDynamicScopeBindings{
			bound:    make(map[string]string),
			revBound: make(map[string]string),
		}
		st.scopes[scopeKey] = sc
		st.scopeOrder = append(st.scopeOrder, scopeKey)
	}
	return sc
}

func invalidateGenericStagedSnapshotForDB(mockDb integrations.MockMemDb) {
	if mockDb == nil {
		return
	}
	echo, _, snapScopeKey, okE := getGenericDynamicEcho(mockDb)
	if !okE || echo == nil {
		return
	}
	if gen, okG := integrations.StagingGenerationOf(mockDb, models.GENERIC); okG && gen != 0 {
		echo.invalidateStagedSnapshot(snapScopeKey, gen)
	}
}

func isPagedBgLent(db integrations.MockMemDb, m *models.Mock) bool {
	if db == nil || m == nil {
		return false
	}
	st, _, scopeKey, ok := getGenericDynamicEcho(db)
	if !ok || st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	sc := st.scopes[scopeKey]
	if sc == nil || len(sc.lentPagedBg) == 0 {
		return false
	}
	_, lent := sc.lentPagedBg[genericRefusedKey(m)]
	return lent
}

func markPagedBgLent(db integrations.MockMemDb, m *models.Mock) {
	if db == nil || m == nil {
		return
	}
	st, epoch, scopeKey, ok := getGenericDynamicEcho(db)
	if !ok || st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if epoch != 0 && st.epoch != epoch {
		return
	}
	sc := st.ensureScopeLocked(scopeKey)
	if sc.lentPagedBg == nil {
		sc.lentPagedBg = make(map[any]struct{})
	}
	if len(sc.lentPagedBg) < 4096 {
		sc.lentPagedBg[genericRefusedKey(m)] = struct{}{}
	}
}

type genericBgReadReqServedKey struct {
	reqHash uint64
	tdsSum  [32]byte
	hasTDS  bool
}

func genericBgLiteralReadKey(reqHash uint64) genericBgReadReqServedKey {
	return genericBgReadReqServedKey{reqHash: reqHash}
}

func genericBgNormalizedReadKey(reqBuff [][]byte, reqHash uint64) genericBgReadReqServedKey {
	if total := totalBytes(reqBuff); total > 0 && total <= 64*1024 {
		raw := joinChunksBounded(reqBuff, total)
		if tdsNorm, ok := normalizeTDSForColdCache(raw); ok && len(tdsNorm) > 0 {
			return genericBgReadReqServedKey{
				tdsSum: sha256.Sum256(tdsNorm),
				hasTDS: true,
			}
		}
	}
	return genericBgReadReqServedKey{reqHash: reqHash}
}

func wasBgMockOrReadKeyServed(db integrations.MockMemDb, m *models.Mock, readKey genericBgReadReqServedKey) bool {
	if db == nil || m == nil {
		return false
	}
	st, epoch, scopeKey, ok := getGenericDynamicEcho(db)
	if !ok || st == nil || !st.hasServedBg.Load() {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if epoch != 0 && st.epoch != epoch {
		return false
	}
	sc := st.scopes[scopeKey]
	if sc == nil || len(sc.servedBgOnce) == 0 {
		return false
	}
	if _, seen := sc.servedBgOnce[genericRefusedKey(m)]; seen {
		return true
	}
	if readKey.hasTDS || readKey.reqHash != 0 {
		_, seen := sc.servedBgOnce[readKey]
		return seen
	}
	return false
}

func noteBgReadKeyServed(db integrations.MockMemDb, readKey genericBgReadReqServedKey) {
	if db == nil || (!readKey.hasTDS && readKey.reqHash == 0) {
		return
	}
	st, epoch, scopeKey, ok := getGenericDynamicEcho(db)
	if !ok || st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if epoch != 0 && st.epoch != epoch {
		return
	}
	sc := st.ensureScopeLocked(scopeKey)
	if sc.servedBgOnce == nil {
		sc.servedBgOnce = make(map[any]struct{})
	}
	if _, seen := sc.servedBgOnce[readKey]; seen {
		return
	}
	if len(sc.servedBgOnce) < 4096 {
		sc.servedBgOnce[readKey] = struct{}{}
		st.hasServedBg.Store(true)
	}
}

func wasBgMockServed(db integrations.MockMemDb, m *models.Mock) bool {
	if db == nil || m == nil {
		return false
	}
	st, epoch, scopeKey, ok := getGenericDynamicEcho(db)
	if !ok || st == nil || !st.hasServedBg.Load() {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if epoch != 0 && st.epoch != epoch {
		return false
	}
	sc := st.scopes[scopeKey]
	if sc == nil || len(sc.servedBgOnce) == 0 {
		return false
	}
	_, seen := sc.servedBgOnce[genericRefusedKey(m)]
	return seen
}

func noteBgServeAndCheckRepeat(db integrations.MockMemDb, m *models.Mock) bool {
	if db == nil || m == nil {
		return false
	}
	st, epoch, scopeKey, ok := getGenericDynamicEcho(db)
	if !ok || st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if epoch != 0 && st.epoch != epoch {
		return false
	}
	sc := st.ensureScopeLocked(scopeKey)
	if sc.servedBgOnce == nil {
		sc.servedBgOnce = make(map[any]struct{})
	}
	key := genericRefusedKey(m)
	if _, seen := sc.servedBgOnce[key]; seen {
		return true
	}
	if len(sc.servedBgOnce) < 4096 {
		sc.servedBgOnce[key] = struct{}{}
		st.hasServedBg.Store(true)
	}
	return false
}

func shouldMarkBgGoneInSnap(mockDb integrations.MockMemDb, m *models.Mock) bool {
	if m == nil {
		return false
	}
	if hasGenericMorePagesMark(m.Spec.GenericResponses) {
		return true
	}
	sg, ok := mockDb.(integrations.StagingGenerations)
	return !ok || sg.MockSpent(m.Name)
}

func noteGenericBgServed(logger *zap.Logger, mockDb integrations.MockMemDb, m *models.Mock) {
	if m == nil {
		return
	}
	if hasGenericMorePagesMark(m.Spec.GenericResponses) {
		markPagedBgLent(mockDb, m)
		noteGenericPagedBgLoan(logger, mockDb, m.Name)
		return
	}
	if noteBgServeAndCheckRepeat(mockDb, m) {
		noteGenericSpentBgRepeat(logger, mockDb, m.Name)
	}
}

// findNormalizedAnsweredOwnRead checks this test's already-answered own reads
// (latest first) for a normalized-equal live request (AMQP setup, CQL without
// stream ID & verified client timestamp, LDAP without message ID, Bolt without
// bookmarks, ClickHouse read Query/Hello without client metadata) BEFORE
// checking background or cross-test pools.
func findNormalizedAnsweredOwnRead(db integrations.MockMemDb, reqBuff [][]byte, baseOpts dynamicval.Options) (*models.Mock, bool) {
	return findNormalizedAnsweredOwnReadAfter(db, reqBuff, baseOpts, nil)
}

func findNormalizedAnsweredOwnReadAfter(db integrations.MockMemDb, reqBuff [][]byte, baseOpts dynamicval.Options, stopAt *models.Mock) (*models.Mock, bool) {
	if db == nil || len(reqBuff) == 0 || integrations.OutsideTestView(db) || baseOpts.MockReplay || integrations.MockReplaySession(db) {
		return nil, false
	}
	probe, ok := prepareNormalizedLiveReadProbe(reqBuff)
	if !ok || (!probe.hasAMQPNorm && !probe.hasCQLNorm && !probe.hasLDAPNorm && !probe.hasBoltNorm && !probe.hasCHNorm && !probe.hasTDSNorm && !probe.hasMCBinNorm) {
		return nil, false
	}
	st, _, scopeKey, hasScope := getGenericDynamicEcho(db)
	if st == nil || !hasScope {
		return nil, false
	}
	// If another goroutine is mid-consume on an own read, wait briefly so a
	// concurrent normalized read sees its answered entry rather than missing.
	st.waitInFlightLiveTakes(50 * time.Millisecond)
	st.mu.Lock()
	sc := st.scopes[scopeKey]
	var entries []genericAnsweredOwnEntry
	if sc != nil && len(sc.answeredOwnMocks) > 0 {
		entries = make([]genericAnsweredOwnEntry, len(sc.answeredOwnMocks))
		copy(entries, sc.answeredOwnMocks)
	}
	st.mu.Unlock()
	if len(entries) == 0 {
		return nil, false
	}
	var liveCQLDigest [32]byte
	if probe.hasCQLNorm && len(probe.cqlNorm) > 0 {
		liveCQLDigest = sha256.Sum256(probe.cqlNorm)
	}
	var liveLDAPDigest [32]byte
	if probe.hasLDAPNorm && len(probe.ldapNorm) > 0 {
		liveLDAPDigest = sha256.Sum256(probe.ldapNorm)
	}
	var liveBoltDigest [32]byte
	if probe.hasBoltNorm && len(probe.boltNorm) > 0 {
		liveBoltDigest = sha256.Sum256(probe.boltNorm)
	}
	var liveCHDigest [32]byte
	if probe.hasCHNorm && len(probe.chNorm) > 0 {
		liveCHDigest = sha256.Sum256(probe.chNorm)
	}
	var liveTDSDigest [32]byte
	if probe.hasTDSNorm && len(probe.tdsNorm) > 0 {
		liveTDSDigest = sha256.Sum256(probe.tdsNorm)
	}
	var liveMCBinDigest [32]byte
	if probe.hasMCBinNorm && len(probe.mcBinNorm) > 0 {
		liveMCBinDigest = sha256.Sum256(probe.mcBinNorm)
	}
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		m := entry.mock
		if stopAt != nil && m == stopAt {
			break
		}
		if m == nil || models.IsMessageDelivery(m) || hasGenericMorePagesMark(m.Spec.GenericResponses) {
			continue
		}
		if entry.liveMock != nil {
			if recRaw, okRec := recordedPayloadsBytes(entry.liveMock.Spec.GenericRequests, 64*1024); okRec {
				if probe.matchesRaw(recRaw, entry.liveMock.Spec.ReqTimestampMock, baseOpts) {
					return m, true
				}
			}
		} else if entry.hasCQLNorm && probe.hasCQLNorm && entry.cqlNormLen == len(probe.cqlNorm) && entry.cqlNormDigest == liveCQLDigest {
			tsOK := len(entry.cqlNormTS) == len(probe.cqlTS)
			if tsOK && len(entry.cqlNormTS) == 8 && !bytes.Equal(entry.cqlNormTS, probe.cqlTS) {
				tsOpts := baseOpts
				tsOpts.RecordedAt = entry.cqlAnsweredAt
				tsOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
				tsOpts = normalizeGenericClockOpts(tsOpts)
				_, _, tsOK = isBinaryEpochWindowValid(entry.cqlNormTS, probe.cqlTS, true, tsOpts)
			}
			if tsOK {
				return m, true
			}
		} else if entry.hasLDAPNorm && probe.hasLDAPNorm && entry.ldapNormLen == len(probe.ldapNorm) && entry.ldapNormDigest == liveLDAPDigest {
			return m, true
		} else if entry.hasBoltNorm && probe.hasBoltNorm && entry.boltNormLen == len(probe.boltNorm) && entry.boltNormDigest == liveBoltDigest {
			return m, true
		} else if entry.hasCHNorm && probe.hasCHNorm && entry.chNormLen == len(probe.chNorm) && entry.chNormDigest == liveCHDigest {
			return m, true
		} else if entry.hasTDSNorm && probe.hasTDSNorm && entry.tdsNormLen == len(probe.tdsNorm) && entry.tdsNormDigest == liveTDSDigest {
			return m, true
		} else if entry.hasMCBinNorm && probe.hasMCBinNorm && entry.mcBinNormLen == len(probe.mcBinNorm) && entry.mcBinNormDigest == liveMCBinDigest {
			return m, true
		}
	}
	return nil, false
}

func findAnsweredOwnDynamicRead(ctx context.Context, db integrations.MockMemDb, reqBuff [][]byte, baseOpts dynamicval.Options, logger *zap.Logger, allowUnclear bool) (*models.Mock, genericDynamicMatchOutcome, bool) {
	return findAnsweredOwnDynamicReadMode(ctx, db, reqBuff, baseOpts, logger, allowUnclear, false)
}

func findAnsweredOwnDynamicReadMode(ctx context.Context, db integrations.MockMemDb, reqBuff [][]byte, baseOpts dynamicval.Options, logger *zap.Logger, allowUnclear bool, allowUnboundRepeat bool) (*models.Mock, genericDynamicMatchOutcome, bool) {
	if db == nil || len(reqBuff) == 0 || integrations.OutsideTestView(db) || baseOpts.MockReplay || integrations.MockReplaySession(db) {
		return nil, genericDynamicMatchOutcome{}, false
	}
	st, echoEpoch, scopeKey, hasScope := getGenericDynamicEcho(db)
	if st == nil || !hasScope {
		return nil, genericDynamicMatchOutcome{}, false
	}
	tryOnce := func() (*models.Mock, genericDynamicMatchOutcome, bool) {
		st.mu.Lock()
		sc := st.scopes[scopeKey]
		var orig []*models.Mock
		var liveCands []*models.Mock
		var largeCQLEntries []genericAnsweredOwnEntry
		if sc != nil && len(sc.answeredOwnMocks) > 0 {
			seen := make(map[*models.Mock]struct{}, len(sc.answeredOwnMocks))
			for i := len(sc.answeredOwnMocks) - 1; i >= 0; i-- {
				entry := sc.answeredOwnMocks[i]
				m := entry.mock
				if m == nil || models.IsMessageDelivery(m) || (allowUnclear && hasGenericMorePagesMark(m.Spec.GenericResponses)) {
					continue
				}
				if _, dup := seen[m]; dup {
					continue
				}
				seen[m] = struct{}{}
				if entry.liveMock != nil {
					orig = append(orig, m)
					liveCands = append(liveCands, entry.liveMock)
				} else if entry.hasCQLNorm || entry.hasLDAPNorm || entry.hasBoltNorm || entry.hasCHNorm {
					largeCQLEntries = append(largeCQLEntries, entry)
				}
			}
		}
		st.mu.Unlock()
		if len(largeCQLEntries) > 0 {
			if total := totalBytes(reqBuff); total > 4096 && total <= 64*1024 {
				liveRaw := joinChunksBounded(reqBuff, total)
				if looksLikeCQLQueryOrExecutePrefix(reqBuff) {
					if liveNorm, liveTS, ok := normalizeCQLForColdCache(liveRaw); ok && len(liveNorm) > 0 {
						liveDigest := sha256.Sum256(liveNorm)
						for _, entry := range largeCQLEntries {
							if !entry.hasCQLNorm || entry.cqlNormLen != len(liveNorm) || entry.cqlNormDigest != liveDigest {
								continue
							}
							tsOK := len(entry.cqlNormTS) == len(liveTS)
							if tsOK && len(entry.cqlNormTS) == 8 && !bytes.Equal(entry.cqlNormTS, liveTS) {
								tsOpts := baseOpts
								tsOpts.RecordedAt = entry.cqlAnsweredAt
								tsOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
								tsOpts = normalizeGenericClockOpts(tsOpts)
								_, _, tsOK = isBinaryEpochWindowValid(entry.cqlNormTS, liveTS, true, tsOpts)
							}
							if tsOK {
								return entry.mock, genericDynamicMatchOutcome{index: 0}, true
							}
						}
					}
				} else if op, okOp := parseLDAPBERRequestOp(liveRaw); okOp && (op == 0x60 || op == 0x63 || op == 0x6e) {
					if liveNorm, okL := normalizeLDAPMessageID(liveRaw); okL && len(liveNorm) > 0 {
						liveDigest := sha256.Sum256(liveNorm)
						for _, entry := range largeCQLEntries {
							if entry.hasLDAPNorm && entry.ldapNormLen == len(liveNorm) && entry.ldapNormDigest == liveDigest {
								return entry.mock, genericDynamicMatchOutcome{index: 0}, true
							}
						}
					}
				} else if liveNorm, okB := normalizeBoltBookmarksForColdCache(liveRaw); okB && len(liveNorm) > 0 {
					liveDigest := sha256.Sum256(liveNorm)
					for _, entry := range largeCQLEntries {
						if entry.hasBoltNorm && entry.boltNormLen == len(liveNorm) && entry.boltNormDigest == liveDigest {
							return entry.mock, genericDynamicMatchOutcome{index: 0, softBoltBookmarks: true}, true
						}
					}
				} else if liveNorm, okCH := normalizeClickHouseQueryForColdCache(liveRaw); okCH && len(liveNorm) > 0 {
					liveDigest := sha256.Sum256(liveNorm)
					for _, entry := range largeCQLEntries {
						if entry.hasCHNorm && entry.chNormLen == len(liveNorm) && entry.chNormDigest == liveDigest {
							return entry.mock, genericDynamicMatchOutcome{index: 0, softCHClientMeta: true}, true
						}
					}
				}
			}
		}
		if len(liveCands) == 0 {
			return nil, genericDynamicMatchOutcome{}, false
		}
		out := findDynamicValMatchOutcomeInternalMode(ctx, liveCands, reqBuff, db, baseOpts, logger, true, allowUnclear, false, false, nil, nil, nil, true)
		if out.index == -1 {
			origOut := findDynamicValMatchOutcomeInternalMode(ctx, orig, reqBuff, db, baseOpts, logger, true, allowUnclear, false, false, nil, nil, nil, true)
			if origOut.index != -1 && (allowUnclear || (!origOut.unclear && !origOut.softDateUnclear)) {
				out = origOut
			}
		}
		if out.index == -1 && allowUnboundRepeat {
			// When every own recording of the open test was already consumed
			// and echo-bound to earlier fresh UUIDs, repeat the earliest own
			// recording whose differences from the live call are strictly
			// app-made (fresh UUID / same-clock-distance date), never known
			// recorded outside IDs or unclear mismatches (which fall through
			// to bgUnf).
			if idx, repeatOut, okRepeat := findRepeatAnsweredOwnAppMinted(ctx, orig, reqBuff, db, st, echoEpoch, scopeKey, baseOpts); okRepeat {
				return orig[idx], repeatOut, true
			}
		}
		if out.index == -1 {
			return nil, genericDynamicMatchOutcome{}, false
		}
		return orig[out.index], out, true
	}
	if m, out, ok := tryOnce(); ok {
		return m, out, true
	}
	if st.waitInFlightLiveTakes(50 * time.Millisecond) {
		return tryOnce()
	}
	return nil, genericDynamicMatchOutcome{}, false
}

func findRepeatAnsweredOwnAppMinted(
	ctx context.Context,
	orig []*models.Mock,
	reqBuff [][]byte,
	db integrations.MockMemDb,
	st *genericDynamicEchoState,
	echoEpoch uint64,
	scopeKey genericDynamicScopeKey,
	baseOpts dynamicval.Options,
) (int, genericDynamicMatchOutcome, bool) {
	if st == nil || len(orig) == 0 || len(reqBuff) == 0 {
		return -1, genericDynamicMatchOutcome{}, false
	}
	total := totalBytes(reqBuff)
	if total <= 0 || total > maxGenericDynamicValBytes {
		return -1, genericDynamicMatchOutcome{}, false
	}
	liveBytes := joinChunksBounded(reqBuff, total)
	livePrep := getOrPrepareLivePayload(ctx, liveBytes)
	if livePrep == nil {
		return -1, genericDynamicMatchOutcome{}, false
	}
	totalWork := 0
	// orig is newest-first; walk backwards so the earliest own recording
	// repeats first (matching 3.13.23 order).
	for i := len(orig) - 1; i >= 0; i-- {
		m := orig[i]
		if m == nil || genericMockHasRequestMask(m) {
			continue
		}
		recPrep := st.getOrPrepareCandidate(m, echoEpoch)
		if recPrep == nil {
			continue
		}
		opts := baseOpts
		opts.RecordedAt = m.Spec.ReqTimestampMock
		opts.ClockZonePin = baseOpts.ClockZonePin.Clone()
		// Never install tdsReadAllow on already-spent own SQL Server recordings
		// so a brand-new unbound UUID never repeats a used own row (unused own
		// recordings keep tdsReadAllow intact).
		res := matchGenericDynamicPreparedWithLookupsMode(ctx, recPrep, livePrep, opts, nil, scopeKey, false, true, nil, nil, nil, &totalWork, false)
		if res.aborted {
			return -1, genericDynamicMatchOutcome{}, false
		}
		if !res.matched {
			continue
		}
		if res.anyUnclear && !res.softDateUnclear {
			continue
		}
		baseOpts.ClockZonePin.CommitFrom(opts.ClockZonePin)
		return i, genericDynamicMatchOutcome{
			index:           i,
			bindings:        res.bindings,
			echoEpoch:       echoEpoch,
			scopeKey:        scopeKey,
			hasScope:        true,
			unclear:         res.softDateUnclear,
			softDateUnclear: res.softDateUnclear,
			exactLiteral:    res.exactLiteral,
			hasSameDistDate: res.sameDistDateCount > 0,
		}, true
	}
	return -1, genericDynamicMatchOutcome{}, false
}

func recordGenericDynamicBindings(db integrations.MockMemDb, out genericDynamicMatchOutcome) {
	if len(out.bindings) == 0 {
		return
	}
	echo, _, scopeKey, hasScope := getGenericDynamicEcho(db)
	if echo == nil {
		return
	}
	if out.hasScope {
		scopeKey = out.scopeKey
		hasScope = true
	}
	if !hasScope {
		return
	}
	echo.recordBindings(out.echoEpoch, scopeKey, out.bindings)
}

func (s *genericDynamicEchoState) recordBindings(epoch uint64, scopeKey genericDynamicScopeKey, bindings []genericDynamicBinding) {
	if s == nil || len(bindings) == 0 {
		return
	}
	s.mu.Lock()
	if epoch != 0 && s.epoch != epoch {
		s.mu.Unlock()
		return
	}
	if s.scopes == nil {
		s.scopes = make(map[genericDynamicScopeKey]*genericDynamicScopeBindings)
	}
	sc := s.scopes[scopeKey]
	if sc == nil {
		s.evictOldestScopeLocked()
		sc = &genericDynamicScopeBindings{
			bound:    make(map[string]string),
			revBound: make(map[string]string),
		}
		s.scopes[scopeKey] = sc
		s.scopeOrder = append(s.scopeOrder, scopeKey)
	}
	for _, b := range bindings {
		if b.rec != "" && b.live != "" {
			if _, exists := sc.bound[b.rec]; !exists && len(sc.bound) < maxGenericDynamicEchoEntries {
				if _, revExists := sc.revBound[b.live]; !revExists {
					sc.bound[b.rec] = b.live
					sc.revBound[b.live] = b.rec
					s.hasAnyBindings.Store(true)
				}
			}
		}
	}
	s.mu.Unlock()
}

func (s *genericDynamicEchoState) evictOldestScopeLocked() {
	for len(s.scopes) >= maxGenericDynamicScopes && len(s.scopeOrder) > 0 {
		oldest := s.scopeOrder[0]
		s.scopeOrder = s.scopeOrder[1:]
		delete(s.scopes, oldest)
		s.readySnap.Store(nil)
	}
}

func (s *genericDynamicEchoState) boundCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	n := 0
	for _, sc := range s.scopes {
		n += len(sc.bound)
	}
	s.mu.Unlock()
	return n
}

func (s *genericDynamicEchoState) parsedCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	n := len(s.parsed)
	s.mu.Unlock()
	return n
}

func (s *genericDynamicEchoState) getOrPrepareCandidate(mock *models.Mock, epoch uint64) *preparedGenericPayload {
	if mock == nil {
		return nil
	}
	var connID string
	if mock.Spec.Metadata != nil {
		connID = mock.Spec.Metadata["connID"]
	}
	rSig, hasSig := genericSingleReqSig(mock)
	var sigKey genericPrepSigKey
	if hasSig {
		sigKey = genericPrepSigKey{sig: rSig, connID: connID}
	}
	if s != nil {
		s.mu.Lock()
		if s.parsed != nil && (epoch == 0 || s.epoch == epoch) {
			if cached, ok := s.parsed[mock]; ok {
				s.mu.Unlock()
				return cached
			}
			if hasSig && s.parsedBySig != nil {
				if cached, ok := s.parsedBySig[sigKey]; ok {
					s.mu.Unlock()
					return cached
				}
			}
		}
		s.mu.Unlock()
	}
	recBytes, ok := recordedPayloadsBytes(mock.Spec.GenericRequests, maxGenericDynamicValBytes)
	if !ok || len(recBytes) == 0 {
		return nil
	}
	prep := prepareGenericPayload(recBytes, false)
	prep.tdsConnID = connID
	if s != nil {
		s.mu.Lock()
		if s.parsed != nil && (epoch == 0 || s.epoch == epoch) {
			if hasSig && s.parsedBySig != nil {
				if cached, exists := s.parsedBySig[sigKey]; exists {
					s.mu.Unlock()
					return cached
				}
				if len(s.parsedBySig) < maxGenericDynamicParsedEntries &&
					s.parsedBytes+prep.approxBytes <= maxGenericDynamicParsedBytes {
					prep.owner = s
					s.parsedBySig[sigKey] = prep
					s.parsedBytes += prep.approxBytes
					if len(s.parsed) < maxGenericDynamicParsedEntries {
						s.parsed[mock] = prep
					}
				}
			} else if _, exists := s.parsed[mock]; !exists &&
				len(s.parsed) < maxGenericDynamicParsedEntries &&
				s.parsedBytes+prep.approxBytes <= maxGenericDynamicParsedBytes {
				prep.owner = s
				s.parsed[mock] = prep
				s.parsedBytes += prep.approxBytes
			}
		}
		s.mu.Unlock()
	}
	return prep
}

func noteGenericDynamicIndexIncomplete(logger *zap.Logger, db integrations.MockMemDb, opts dynamicval.Options) {
	if logger == nil || (!opts.IndexIncomplete && len(opts.SkippedBodies) == 0) {
		return
	}
	st, _, scopeKey, hasScope := getGenericDynamicEcho(db)
	first := st == nil || !hasScope
	if st != nil && hasScope {
		st.mu.Lock()
		if strings.HasPrefix(scopeKey.scope, "exact:") {
			if !st.setIncompleteNoticed {
				st.setIncompleteNoticed = true
				first = true
			}
		} else if sc := st.scopes[scopeKey]; sc != nil && !sc.incompleteNoticed {
			sc.incompleteNoticed = true
			first = true
		}
		st.mu.Unlock()
	}
	if !first {
		return
	}
	logger.Info("generic: dynamic-value origin index incomplete or skipped bodies (one notice per test set; failing closed on app-minted matches)",
		zap.Bool("index_incomplete", opts.IndexIncomplete),
		zap.Strings("skipped_bodies", opts.SkippedBodies))
}

func noteGenericDynamicValServe(logger *zap.Logger, db integrations.MockMemDb, mockName string, out genericDynamicMatchOutcome) {
	if out.unclear {
		field := out.unclearField
		if field == "" {
			field = "payload"
		}
		integrations.RecordUncertainAnswer(db, models.UncertainAnswerNotice{
			Protocol: "generic",
			Kind:     integrations.UncertainKindChangedValue,
			MockName: mockName,
			Field:    field,
			Reason:   integrations.UncertainReasonChangingValue,
		})
	}
	if logger == nil {
		return
	}
	st, _, scopeKey, hasScope := getGenericDynamicEcho(db)
	if out.hasScope {
		scopeKey = out.scopeKey
		hasScope = true
	}
	if out.unclear {
		first := st == nil || !hasScope
		if st != nil && hasScope {
			st.mu.Lock()
			if strings.HasPrefix(scopeKey.scope, "exact:") {
				if !st.setUnclearNoticed {
					st.setUnclearNoticed = true
					first = true
				}
			} else if sc := st.scopes[scopeKey]; sc != nil && !sc.unclearNoticed {
				sc.unclearNoticed = true
				first = true
			}
			st.mu.Unlock()
		}
		field := out.unclearField
		if field == "" {
			field = "payload"
		}
		reason := out.unclearReason
		if reason == "" {
			reason = "unclear_changing_value"
		}
		if first {
			logger.Info("generic: served unclear changing value (one notice per test set; further matches logged at debug)",
				zap.String("mock", mockName),
				zap.String("field", field),
				zap.String("reason", reason),
				zap.Bool("look_alike_recorded_order", out.lookAlike))
			return
		}
		logger.Debug("generic: served unclear changing value",
			zap.String("mock", mockName),
			zap.String("field", field),
			zap.String("reason", reason),
			zap.Bool("look_alike_recorded_order", out.lookAlike))
		return
	}

	first := st == nil || !hasScope
	if st != nil && hasScope {
		st.mu.Lock()
		if strings.HasPrefix(scopeKey.scope, "exact:") {
			if !st.setNoticed {
				st.setNoticed = true
				first = true
			}
		} else if sc := st.scopes[scopeKey]; sc != nil && !sc.noticed {
			sc.noticed = true
			first = true
		}
		st.mu.Unlock()
	}
	if first {
		logger.Info("generic: matched call using dynamic value rules (one notice per test set; further matches logged at debug)",
			zap.String("mock", mockName),
			zap.Bool("look_alike_recorded_order", out.lookAlike))
		return
	}
	logger.Debug("generic: matched call using dynamic value rules",
		zap.String("mock", mockName),
		zap.Bool("look_alike_recorded_order", out.lookAlike))
}

type genericDynamicFit struct {
	idx                       int
	mock                      *models.Mock
	recPrep                   *preparedGenericPayload
	recPrefix                 []byte
	recTotal                  int
	recordedAt                time.Time
	bindings                  []genericDynamicBinding
	usedDyn                   bool
	usedExistingBinding       bool
	echoConflict              bool
	usedArrayReorder          bool
	usedUnorderedList         bool
	usedDynamicKeyRename      bool
	nonDateAppMadeInt         bool
	nonDateAppMadeStrHashes   []uint64
	nonDateAppMadeOverflow    bool
	unclearLeafHashes         []uint64
	unclearLeafOverflow       bool
	mostlyDiffLeafHashes      []uint64
	mostlyDiffLeafOverflow    bool
	isJSON                    bool
	anyUnclear                bool
	softDateUnclear           bool
	softBoltBookmarks         bool
	softCHClientMeta          bool
	exactLiteral              bool
	unclearCount              int
	mostlyDiffTextCount       int
	sameTemplateDiffDateCount int
	sameDistDateCount         int
	missedSameClockDist       bool
	dateZoneRank              uint8
	diffBareDateCount         int
	inboundKnownDateCount     int
	missedInboundDate         bool
	equalLeafCount            int
	alreadyServed             bool
	unclearField              string
	unclearReason             string
	opaqueBinaryDiff          bool
	provenWrite               bool
	knownBinaryProtocol       bool
	openTestWithSchedule      bool
	cassExecDiff              bool
	markedOnly                bool
	r4Verdict                 dynamicval.Verdict
	framedTextDiff            bool
	oversizedBinary           bool
	wholeBinaryMasked         bool
	idMatchScore              int
	clockZonePin              *dynamicval.ClockZonePin
}

func (f genericDynamicFit) isOpaqueBinaryDiff() bool {
	return f.opaqueBinaryDiff || f.unclearReason == "binary_frame_diff"
}

func (f genericDynamicFit) isCassandraExecuteDiff() bool {
	return !f.isOpaqueBinaryDiff() && (f.cassExecDiff || f.unclearReason == "cassandra_execute_diff")
}

func (f genericDynamicFit) isFramedTextDiff() bool {
	return !f.isOpaqueBinaryDiff() && !f.isCassandraExecuteDiff() && (f.framedTextDiff || f.unclearReason == "binary_framed_text")
}

const minBinaryFrameDiffSim = 0.4
const minFilteredBinaryFrameDiffSim = 0.9

func isKnownGenericBinaryProtocol(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	if hasAMQP091FramePrefix(raw) || startsWithMQTTPublishPrefix(raw, len(raw)) || startsWithSTOMPSendFrame(raw) {
		return true
	}
	if len(raw) >= 8 && (raw[0] == 0x01 || raw[0] == 0x03 || raw[0] == 0x07 || raw[0] == 0x10 || raw[0] == 0x12) {
		if _, _, ok := reassembleTDSPacket(raw); ok {
			return true
		}
	}
	cql := raw
	if inner, ok := unwrapCassandraV5Frames(raw); ok {
		cql = inner
	}
	if _, ok := parseCassandraRequestOpcode(cql); ok {
		return true
	}
	if _, ok := parseLDAPBERRequestOp(raw); ok {
		return true
	}
	if len(raw) >= 24 && raw[0] == 0x80 {
		return true
	}
	if msgs, ok := parseBoltPackStreamMessages(raw); ok && len(msgs) > 0 {
		return true
	}
	return detectBinaryObjectMagic(raw) >= 0
}

func binaryFitSimilarity(f genericDynamicFit, liveBytes []byte, liveStream byteStream, req *sentRequest, reqBuffs [][]byte, minSim float64, scratch *[]byte, old *[][][]byte) float64 {
	if f.mock != nil && len(f.mock.Spec.GenericRequests) > 0 && len(f.mock.Noise) > 0 && len(reqBuffs) > 0 {
		recorded := f.mock.Spec.GenericRequests
		nc := util.NewNoiseChecker(f.mock.Noise)
		if *scratch == nil {
			*scratch = make([]byte, streamScratchSize)
		}
		sim, noisy := bytesSimilarityWithThreshold(recorded, nc, req, minSim, *scratch)
		if noisy {
			if pieces := similarPieceSpans(recorded, reqBuffs, old); pieces != nil {
				if s := pieceSimilaritySpans(recorded, nc, pieces, *scratch); s > sim {
					sim = s
				}
			}
			return sim
		}
	}
	recBytes := f.recPrefix
	if f.recPrep != nil && len(f.recPrep.raw) > 0 {
		recBytes = f.recPrep.raw
	}
	if len(recBytes) == 0 {
		return 0
	}
	return exactJaccardStreams(
		len(recBytes),
		chunksByteStream([][]byte{recBytes}),
		len(liveBytes),
		liveStream,
		minSim,
	)
}

func pickMostSimilarBinaryFitWithFloor(cands []genericDynamicFit, liveBytes []byte, reqBuffs [][]byte, minSim float64) (genericDynamicFit, bool) {
	if len(cands) == 0 {
		return genericDynamicFit{}, false
	}
	if len(liveBytes) == 0 {
		return cands[0], true
	}
	if len(cands) == 1 && minSim < 0 {
		return cands[0], true
	}
	liveStream := chunksByteStream([][]byte{liveBytes})
	req := newSentRequest(reqBuffs)
	var scratch []byte
	var old [][][]byte
	bestIdx := -1
	bestSim := minSim
	bestID := -1
	bestLenDiff := math.MaxInt
	liveTotal := totalBytes(reqBuffs)
	if liveTotal == 0 {
		liveTotal = len(liveBytes)
	}
	for i, f := range cands {
		if (f.recPrep == nil || len(f.recPrep.raw) == 0) && len(f.recPrefix) == 0 && (f.mock == nil || len(f.mock.Spec.GenericRequests) == 0) {
			continue
		}
		sim := binaryFitSimilarity(f, liveBytes, liveStream, req, reqBuffs, bestSim-1e-9, &scratch, &old)
		lenDiff := 0
		if f.recTotal > 0 {
			lenDiff = f.recTotal - liveTotal
			if lenDiff < 0 {
				lenDiff = -lenDiff
			}
		}
		if sim > bestSim+1e-9 {
			bestSim = sim
			bestIdx = i
			bestID = f.idMatchScore
			bestLenDiff = lenDiff
		} else if bestIdx != -1 && sim >= bestSim-1e-9 && sim >= minSim {
			if f.idMatchScore > bestID || (f.idMatchScore == bestID && f.oversizedBinary && lenDiff < bestLenDiff) {
				bestIdx = i
				bestID = f.idMatchScore
				bestLenDiff = lenDiff
			}
		}
	}
	if bestIdx == -1 {
		if minSim < 0 {
			return cands[0], true
		}
		return genericDynamicFit{}, false
	}
	return cands[bestIdx], true
}

func pickTieredGenericDynamicFit(cands []genericDynamicFit, liveBytes []byte, reqBuffs [][]byte) (genericDynamicFit, bool) {
	var normalFits, framedFits, binFits, oversizedFits, wholeMaskedFits []genericDynamicFit
	for _, f := range cands {
		switch {
		case f.wholeBinaryMasked:
			wholeMaskedFits = append(wholeMaskedFits, f)
		case f.oversizedBinary:
			oversizedFits = append(oversizedFits, f)
		case f.isOpaqueBinaryDiff():
			binFits = append(binFits, f)
		case f.isCassandraExecuteDiff() || f.isFramedTextDiff():
			framedFits = append(framedFits, f)
		default:
			normalFits = append(normalFits, f)
		}
	}
	// Tier 1: normal structured fits:
	// 1. fewer unclear leaves (dates fitting via equal or SameClockDistance
	// are NOT unclear),
	// 2. fewer mostly-different-text unclear leaves,
	// 3. more same-template-with-different-embedded-dates matches,
	// 4. more inbound-known date/time matches (live date stood in this test's
	// own request -> equal recording wins),
	// 5. more non-date equal leaves (fitting dates do NOT count as equal leaves),
	// 6. earliest unserved recording (!alreadyServed before alreadyServed),
	// then highest protocol tie-back ID match score, then recorded order.
	if len(normalFits) > 0 {
		best := normalFits[0]
		for _, f := range normalFits[1:] {
			better := false
			switch {
			case f.unclearCount != best.unclearCount:
				better = f.unclearCount < best.unclearCount
			case f.mostlyDiffTextCount != best.mostlyDiffTextCount:
				better = f.mostlyDiffTextCount < best.mostlyDiffTextCount
			case f.sameTemplateDiffDateCount != best.sameTemplateDiffDateCount:
				better = f.sameTemplateDiffDateCount > best.sameTemplateDiffDateCount
			case f.inboundKnownDateCount != best.inboundKnownDateCount:
				better = f.inboundKnownDateCount > best.inboundKnownDateCount
			case f.missedSameClockDist != best.missedSameClockDist:
				better = !f.missedSameClockDist
			case f.dateZoneRank != best.dateZoneRank:
				better = f.dateZoneRank < best.dateZoneRank
			case f.equalLeafCount != best.equalLeafCount:
				better = f.equalLeafCount > best.equalLeafCount
			case f.alreadyServed != best.alreadyServed:
				better = !f.alreadyServed
			case f.idMatchScore != best.idMatchScore:
				better = f.idMatchScore > best.idMatchScore
			}
			if better {
				best = f
			}
		}
		return best, true
	}
	// Tier 2: Cassandra EXECUTE & Cassandra v5 / binary_framed_text fits ranked
	// by similarity with no floor (so parallel v5 queries pick each its own row).
	if len(framedFits) > 0 {
		if best, ok := pickMostSimilarBinaryFitWithFloor(framedFits, liveBytes, reqBuffs, -1.0); ok {
			return best, true
		}
	}
	// Tier 3: opaque binary frame diffs ranked by v3.13.23 similarity:
	// own filtered non-write recordings require v3.13.23's 0.9 floor so unknown
	// binary calls do not steal an open test's own recording; unfiltered and
	// proven-write binary calls keep the 0.4 floor.
	if len(binFits) > 0 {
		var highFloorFits, lowFloorFits []genericDynamicFit
		for _, bf := range binFits {
			if bf.openTestWithSchedule && !bf.provenWrite && !bf.knownBinaryProtocol &&
				bf.unclearReason == "binary_frame_diff" && bf.mock != nil && bf.mock.TestModeInfo.IsFiltered {
				highFloorFits = append(highFloorFits, bf)
			} else {
				lowFloorFits = append(lowFloorFits, bf)
			}
		}
		if len(highFloorFits) > 0 {
			if best, ok := pickMostSimilarBinaryFitWithFloor(highFloorFits, liveBytes, reqBuffs, minFilteredBinaryFrameDiffSim); ok {
				return best, true
			}
		}
		if len(lowFloorFits) > 0 {
			if best, ok := pickMostSimilarBinaryFitWithFloor(lowFloorFits, liveBytes, reqBuffs, minBinaryFrameDiffSim); ok {
				return best, true
			}
		}
	}
	// Tier 4: oversized >2 MiB binary fits always rank AFTER every normal
	// fit, ordered by prefix similarity and closest length.
	if len(oversizedFits) > 0 {
		if best, ok := pickMostSimilarBinaryFitWithFloor(oversizedFits, liveBytes, reqBuffs, -1.0); ok {
			return best, true
		}
	}
	// Tier 5: whole-masked binary recordings rank dead last.
	if len(wholeMaskedFits) > 0 {
		return wholeMaskedFits[0], true
	}
	return genericDynamicFit{}, false
}

// preferEarliestSameRecordedPayload ensures the 10s same-clock-distance
// boundary orders nothing between unused recordings carrying the exact same
// recorded payload bytes: among earlier unused candidates in the same
// noise/binding/conflict class with identical recorded bytes, recorded order
// wins. On the app-fit paths, a promoted candidate may come from unclearFits
// even when allowUnclear is false because its recorded payload bytes are
// identical to the app-fit winner and differed only by crossing the 10s
// clock-distance boundary; when reject is non-nil (e.g. BorrowedByChangedCall),
// it is asked once for the chosen candidate rather than inside the scan loop.
func preferEarliestSameRecordedPayload(
	winner genericDynamicFit,
	reject func(genericDynamicFit) bool,
	lists ...[]genericDynamicFit,
) genericDynamicFit {
	if winner.alreadyServed || winner.exactLiteral || winner.recPrep == nil || len(winner.recPrep.raw) == 0 || winner.sameDistDateCount == 0 {
		return winner
	}
	var winnerNoise []string
	if winner.mock != nil && genericMockHasRequestMask(winner.mock) {
		winnerNoise = winner.mock.Noise
	}
	minIdx := 0
	for {
		best := winner
		for _, list := range lists {
			for _, c := range list {
				if c.idx < minIdx || c.idx >= winner.idx || c.alreadyServed {
					continue
				}
				if winner.diffBareDateCount > 0 && !isSameCalendarDayUTC(c.recordedAt, winner.recordedAt) {
					continue
				}
				if c.echoConflict != winner.echoConflict ||
					c.usedExistingBinding != winner.usedExistingBinding ||
					c.wholeBinaryMasked != winner.wholeBinaryMasked ||
					c.oversizedBinary != winner.oversizedBinary ||
					c.usedArrayReorder != winner.usedArrayReorder {
					continue
				}
				var cNoise []string
				if c.mock != nil && genericMockHasRequestMask(c.mock) {
					cNoise = c.mock.Noise
				}
				if !slices.Equal(cNoise, winnerNoise) {
					continue
				}
				if c.recPrep == nil || !bytes.Equal(c.recPrep.raw, winner.recPrep.raw) {
					continue
				}
				if c.idx < best.idx {
					best = c
				}
			}
		}
		if best.idx == winner.idx {
			return winner
		}
		if reject != nil && reject(best) {
			minIdx = best.idx + 1
			continue
		}
		if !winner.anyUnclear {
			best.sameDistDateCount = winner.sameDistDateCount
			best.softDateUnclear = winner.softDateUnclear
			best.softBoltBookmarks = winner.softBoltBookmarks
			best.softCHClientMeta = winner.softCHClientMeta
			best.unclearField = winner.unclearField
			best.unclearReason = winner.unclearReason
			best.clockZonePin = winner.clockZonePin
		}
		return best
	}
}

func pickBestGenericDynamicFit(fits []genericDynamicFit, liveBytes []byte, reqBuffs [][]byte) (genericDynamicFit, bool) {
	if len(fits) == 0 {
		return genericDynamicFit{}, false
	}
	if len(fits) == 1 && !fits[0].isOpaqueBinaryDiff() {
		return fits[0], true
	}
	var bound, okFits, conflict []genericDynamicFit
	for _, f := range fits {
		switch {
		case f.usedExistingBinding && !f.echoConflict:
			bound = append(bound, f)
		case !f.echoConflict:
			okFits = append(okFits, f)
		default:
			conflict = append(conflict, f)
		}
	}
	if len(bound) > 0 {
		if best, ok := pickTieredGenericDynamicFit(bound, liveBytes, reqBuffs); ok {
			return best, true
		}
	}
	if len(okFits) > 0 {
		if best, ok := pickTieredGenericDynamicFit(okFits, liveBytes, reqBuffs); ok {
			return best, true
		}
	}
	if len(conflict) > 0 {
		return pickTieredGenericDynamicFit(conflict, liveBytes, reqBuffs)
	}
	return genericDynamicFit{}, false
}

// findDynamicValMatchOutcomeWithOpts searches tcsMocks under exact matching for
// a matching recording (or recorded-order look-alike recordings differing only
// in app-minted, unclear, or reordered places) using baseOpts built ONCE at
// call arrival and decoding liveBytes at most ONCE.
func findDynamicValMatchOutcomeWithOpts(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, db integrations.MockMemDb, baseOpts dynamicval.Options, logger *zap.Logger) genericDynamicMatchOutcome {
	return findDynamicValMatchOutcomeInternalWithHintsServedBucket(ctx, tcsMocks, reqBuffs, db, baseOpts, logger, true, true, false, false, nil, nil, nil)
}

func findDynamicValMatchOutcomeWithOptsClosedOwn(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, db integrations.MockMemDb, baseOpts dynamicval.Options, logger *zap.Logger) genericDynamicMatchOutcome {
	return findDynamicValMatchOutcomeInternalWithHintsServedBucket(ctx, tcsMocks, reqBuffs, db, baseOpts, logger, true, true, false, true, nil, nil, nil)
}

func findDynamicValMatchOutcomeWithOptsServed(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, db integrations.MockMemDb, baseOpts dynamicval.Options, logger *zap.Logger, allowOutside bool, servedFn func(*models.Mock) bool) genericDynamicMatchOutcome {
	return findDynamicValMatchOutcomeInternalWithHintsServedBucket(ctx, tcsMocks, reqBuffs, db, baseOpts, logger, !allowOutside, true, false, allowOutside, nil, servedFn, nil)
}

func findDynamicValMatchOutcomeWithOptsSkippingBucket(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, db integrations.MockMemDb, baseOpts dynamicval.Options, logger *zap.Logger, allMasked bool, skipFn func(*models.Mock) bool, bucketHint *genericLeafIndexHint) genericDynamicMatchOutcome {
	return findDynamicValMatchOutcomeInternalWithHintsServedBucket(ctx, tcsMocks, reqBuffs, db, baseOpts, logger, true, true, allMasked, false, skipFn, nil, bucketHint)
}

func findDynamicValMatchOutcomeWithOptsSkippingServedBucket(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, db integrations.MockMemDb, baseOpts dynamicval.Options, logger *zap.Logger, allMasked bool, skipFn func(*models.Mock) bool, servedFn func(*models.Mock) bool, bucketHint *genericLeafIndexHint) genericDynamicMatchOutcome {
	return findDynamicValMatchOutcomeInternalWithHintsServedBucket(ctx, tcsMocks, reqBuffs, db, baseOpts, logger, true, true, allMasked, false, skipFn, servedFn, bucketHint)
}

func findDynamicValMatchOutcomeInternal(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, db integrations.MockMemDb, baseOpts dynamicval.Options, logger *zap.Logger, useEcho, allowUnclear bool) genericDynamicMatchOutcome {
	return findDynamicValMatchOutcomeInternalWithHintsServedBucket(ctx, tcsMocks, reqBuffs, db, baseOpts, logger, useEcho, allowUnclear, false, false, nil, nil, nil)
}

var (
	genericCountCandidateVisitsForTest atomic.Bool
	genericCandidateVisitsForTest      atomic.Int64
)

func noteGenericCandidateVisitForTest() {
	if genericCountCandidateVisitsForTest.Load() {
		genericCandidateVisitsForTest.Add(1)
	}
}

func resetGenericCandidateVisitsForTest(enable bool) {
	genericCountCandidateVisitsForTest.Store(enable)
	genericCandidateVisitsForTest.Store(0)
}

func findDynamicValMatchOutcomeInternalSkipping(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, db integrations.MockMemDb, baseOpts dynamicval.Options, logger *zap.Logger, useEcho, allowUnclear bool, skipFn func(*models.Mock) bool) genericDynamicMatchOutcome {
	return findDynamicValMatchOutcomeInternalWithHintsServedBucket(ctx, tcsMocks, reqBuffs, db, baseOpts, logger, useEcho, allowUnclear, false, false, skipFn, nil, nil)
}

func findDynamicValMatchOutcomeInternalWithHintsServedBucket(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, db integrations.MockMemDb, baseOpts dynamicval.Options, logger *zap.Logger, useEcho, allowUnclear, allMasked, allowOutside bool, skipFn func(*models.Mock) bool, servedFn func(*models.Mock) bool, bucketHint *genericLeafIndexHint) genericDynamicMatchOutcome {
	return findDynamicValMatchOutcomeInternalMode(ctx, tcsMocks, reqBuffs, db, baseOpts, logger, useEcho, allowUnclear, allMasked, allowOutside, skipFn, servedFn, bucketHint, false)
}

func findDynamicValMatchOutcomeInternalMode(ctx context.Context, tcsMocks []*models.Mock, reqBuffs [][]byte, db integrations.MockMemDb, baseOpts dynamicval.Options, logger *zap.Logger, useEcho, allowUnclear, allMasked, allowOutside bool, skipFn func(*models.Mock) bool, servedFn func(*models.Mock) bool, bucketHint *genericLeafIndexHint, disableTDSUnboundRead bool) genericDynamicMatchOutcome {
	none := genericDynamicMatchOutcome{index: -1}
	if ctx != nil && ctx.Err() != nil {
		return none
	}
	if len(tcsMocks) == 0 || len(reqBuffs) == 0 || (!allowOutside && integrations.OutsideTestView(db)) {
		return none
	}
	if baseOpts.AppZone == nil {
		baseOpts.AppZone = integrations.AppZoneOf(ctx)
	}
	total := totalBytes(reqBuffs)
	if total == 0 {
		return none
	}
	var isWriteComputed, isWriteVal bool
	isWriteReq := func() bool {
		if !isWriteComputed {
			isWriteVal = !isGenericReadRequestWithDB(db, reqBuffs)
			isWriteComputed = true
		}
		return isWriteVal
	}
	echo, echoEpoch, scopeKey, hasScope := getGenericDynamicEcho(db)
	if useEcho && (baseOpts.IndexIncomplete || len(baseOpts.SkippedBodies) > 0) {
		noteGenericDynamicIndexIncomplete(logger, db, baseOpts)
	}

	matchEcho, matchHasScope := echo, hasScope
	if !useEcho {
		matchEcho, matchHasScope = nil, false
	}
	scopeHasBindings := useEcho && matchEcho.hasBindings(scopeKey, matchHasScope)

	var liveBytes []byte
	var livePrep *preparedGenericPayload
	var livePrefix []byte
	var liveOversizedPrep *preparedOversizedPrefix
	liveOversized := total > maxGenericDynamicValBytes
	if liveOversized {
		livePrefix = joinChunksPrefix(reqBuffs, oversizedPrefixBytes)
		// Parse the live 64 KiB prefix ONCE per call and reuse across all candidates.
		liveOversizedPrep = prepareOversizedPrefix(livePrefix, total)
	} else {
		liveBytes = joinChunksBounded(reqBuffs, total)
		livePrep = getOrPrepareLivePayload(ctx, liveBytes)
	}
	if echo != nil && db != nil && livePrep != nil && len(livePrep.raw) >= 16 && livePrep.raw[0] == 0x03 {
		if _, okExec := parseTDSExecuteHandleFromRequest(livePrep.raw); okExec {
			ensureTDSPreparedHandlesScanned(db, echo, echoEpoch)
		}
	}
	liveHasBoundRef := scopeHasBindings && matchEcho.liveReferencesBoundValue(scopeKey, matchHasScope, livePrep)
	liveRawForID := liveBytes
	if len(liveRawForID) == 0 {
		liveRawForID = livePrefix
	}
	liveHasTieID := false
	liveMaxTieID := 0
	if len(liveRawForID) >= 7 {
		if _, hasCh, _, hasTag, cid := extractAMQP091TieBreakIDs(liveRawForID); hasCh || hasTag || cid != "" {
			liveHasTieID = true
			if hasCh {
				liveMaxTieID += 4
			}
			if cid != "" {
				liveMaxTieID += 2
			}
			if hasTag {
				liveMaxTieID += 2
			}
		} else if _, ok := extractCassandraStreamID(liveRawForID); ok {
			liveHasTieID = true
			liveMaxTieID = 4
		} else if _, ok := extractLDAPMessageID(liveRawForID); ok {
			liveHasTieID = true
			liveMaxTieID = 4
		}
	}

	var orderedAppFits []genericDynamicFit
	var reorderedAppFits []genericDynamicFit
	var unclearFits []genericDynamicFit
	totalWork := 0
	largeCandSet := len(tcsMocks) > 32
	liveHasClockDate := livePrep != nil && reqBytesContainDateCandidate(livePrep.raw)

	var snapIdx *genericBucketLeafIndex
	var liveSignals liveLeafIndexSignals
	leafIdxLoaded := false
	leafIdxAttempted := false
	scannedCount := 0
	scannedOutOfOrder := false
	var visited []bool

	initLeafIdx := func(buildNow bool) {
		if leafIdxLoaded || !largeCandSet || bucketHint == nil || liveOversized || livePrep == nil {
			return
		}
		if !buildNow {
			if bucketHint.getIfBuilt != nil {
				snapIdx = bucketHint.getIfBuilt()
			}
		} else if !leafIdxAttempted {
			leafIdxAttempted = true
			if bucketHint.getOrBuild != nil {
				snapIdx = bucketHint.getOrBuild(ctx)
			}
		}
		if snapIdx != nil {
			leafIdxLoaded = true
			liveSignals = extractLiveLeafIndexSignals(livePrep, snapIdx, bucketHint.baseOffset, len(tcsMocks), baseOpts)
		}
	}
	initLeafIdx(false)

	canStopOrdered := func(first genericDynamicFit) bool {
		dateSafeEarlyStop := first.exactLiteral ||
			(first.dateZoneRank == dynamicval.DateZoneRankKnownZone &&
				(!liveHasClockDate ||
					(!first.missedInboundDate && !first.missedSameClockDist &&
						(!isSameCalendarDayUTC(first.recordedAt, baseOpts.Now) || first.diffBareDateCount == 0))))
		return !first.alreadyServed && dateSafeEarlyStop &&
			!first.echoConflict && !first.isOpaqueBinaryDiff() && !first.isCassandraExecuteDiff() && !first.isFramedTextDiff() &&
			(!liveHasBoundRef || first.usedExistingBinding) &&
			(!liveHasTieID || first.idMatchScore >= liveMaxTieID)
	}

	var writeRandomCodeLookup func(fieldName, liveVal string, opts dynamicval.Options) bool
	if livePrep != nil && !liveOversized {
		writeRandomCodeLookup = newGenericWriteRandomCodeLookup(db, tcsMocks, echo, echoEpoch, livePrep)
	}

	liveIsHandshake := isGenericOutsideHandshakeOrLogin(liveBytes)
	workLimitHit := false
	useRefuseSigDedup := !outsideRuleABypassFastPathForTest.Load() && len(tcsMocks) >= 16 && !liveOversized
	inTestForGuard := !integrations.OutsideTestView(db)
	beforeFirstForGuard := !inTestForGuard && genericBeforeFirstTest(db)
	svForGuard, exactForGuard := integrations.SequenceViewOf(db)
	var schedForGuard *models.WindowSchedule
	if inTestForGuard && exactForGuard && svForGuard.Test != "" {
		schedForGuard = integrations.RecordedWindowScheduleOf(db)
	}
	canDedupGuardRefusal := func(mk *models.Mock) bool {
		if mk == nil || isWriteReq() || beforeFirstForGuard {
			return false
		}
		if !inTestForGuard {
			return true
		}
		if servedFn == nil || integrations.OwnedByOpenTest(db, mk) {
			return false
		}
		if integrations.InBackground(db, mk.Name) {
			return true
		}
		return !mockInOpenTestWindowWithSched(svForGuard, exactForGuard, schedForGuard, mk)
	}
	type dynRefuseSigKey struct {
		sig       genericReqPayloadSig
		recBucket int64
	}
	var seenRefusedSig map[dynRefuseSigKey]struct{}
	var seenClockRefusedSig map[dynRefuseSigKey]struct{}
	var seenGuardRefusedSig map[dynRefuseSigKey]struct{}
	var tdsMarkedBlockedChecked bool
	var tdsMarkedBlocked bool
	var tdsHookRecLookup func(val string) bool
	if hasPayloadHook() && livePrep != nil && livePrep.isTDSPacket() {
		tdsHookRecLookup = newTDSHookRecordedLookup(ctx, db, tcsMocks)
	}
	if useRefuseSigDedup {
		seenRefusedSig = make(map[dynRefuseSigKey]struct{}, 16)
	}
	var openOwnRule5 *integrations.LearnedMarkRule5Lookup
	evalCand := func(idx int, mock *models.Mock, allowOrderedStop, allowUnclearStop bool) (stop bool, aborted bool) {
		if ctx != nil && ctx.Err() != nil {
			return false, true
		}
		if mock == nil || len(mock.Spec.GenericRequests) == 0 {
			return false, false
		}
		if skipFn != nil && skipFn(mock) {
			return false, false
		}
		if totalWork > genericDynamicTotalNodesLimit {
			workLimitHit = true
			return true, false
		}
		noteGenericCandidateVisitForTest()
		var refuseKey dynRefuseSigKey
		var clockRefuseKey dynRefuseSigKey
		hasRefuseKey := false
		if useRefuseSigDedup && !genericMockHasRequestMask(mock) {
			if sig, okSig := genericSingleReqSig(mock); okSig {
				var recBucket, recSec int64
				if !mock.Spec.ReqTimestampMock.IsZero() {
					recSec = mock.Spec.ReqTimestampMock.UTC().Unix()
					if liveHasClockDate {
						recBucket = recSec
					} else {
						recBucket = recSec / 86400
					}
				}
				refuseKey = dynRefuseSigKey{sig: sig, recBucket: recBucket}
				clockRefuseKey = dynRefuseSigKey{sig: sig, recBucket: recSec}
				hasRefuseKey = true
				if _, refused := seenRefusedSig[refuseKey]; refused {
					return false, false
				}
				if len(seenClockRefusedSig) > 0 {
					if _, refused := seenClockRefusedSig[clockRefuseKey]; refused {
						return false, false
					}
				}
				if len(seenGuardRefusedSig) > 0 {
					if _, refused := seenGuardRefusedSig[refuseKey]; refused && canDedupGuardRefusal(mock) {
						return false, false
					}
				}
			}
		}
		scannedCount++

		var recPrep *preparedGenericPayload
		candLivePrep := livePrep
		var candNoise *util.NoiseChecker
		strippedWholePiece := false
		usedInlineMasked := false
		wholeMaskedFallback := false
		wholeBinMasked := false
		var mockNC *util.NoiseChecker
		hasRedactedNoise := false
		if genericMockHasRequestMask(mock) && len(mock.Noise) > 0 {
			mockNC = echo.getNoiseChecker(mock.Noise)
			hasRedactedNoise = hasRedactedRequestNoiseWithNC(mock, mockNC)
		}
		if !liveOversized && !hasRedactedNoise {
			recPrep = echo.getOrPrepareCandidate(mock, echoEpoch)
		}
		if liveOversized || (recPrep == nil && !hasRedactedNoise && recordedPayloadsExceedsLimit(mock.Spec.GenericRequests, maxGenericDynamicValBytes)) {
			var recPrefix []byte
			var recTotal int
			var decOK bool
			if recPrep != nil && len(recPrep.raw) > 0 {
				recPrefix = recPrep.raw
				if len(recPrefix) > oversizedPrefixBytes {
					recPrefix = recPrefix[:oversizedPrefixBytes]
				}
				recTotal = len(recPrep.raw)
				decOK = true
			} else {
				recPrefix, recTotal, decOK = recordedPayloadsPrefix(mock.Spec.GenericRequests, oversizedPrefixBytes)
			}
			if decOK {
				recPrefix = trimIncompleteUTF8Tail(recPrefix, recTotal)
			}
			if !decOK {
				if !allowOutside && !genericAllowChangedValue(db, mock, dynamicval.VerdictUnclear, dynamicval.KindNone, false, isWriteReq()) {
					return false, false
				}
				unclearFits = append(unclearFits, genericDynamicFit{
					idx:             idx,
					mock:            mock,
					recordedAt:      mock.Spec.ReqTimestampMock,
					usedDyn:         true,
					anyUnclear:      true,
					unclearField:    "payload",
					unclearReason:   "decode_unclear",
					oversizedBinary: true,
					r4Verdict:       dynamicval.VerdictUnclear,
				})
				return false, false
			}
			if liveOversizedPrep == nil {
				lp := liveBytes
				if len(lp) > oversizedPrefixBytes {
					lp = lp[:oversizedPrefixBytes]
				}
				liveOversizedPrep = prepareOversizedPrefix(lp, total)
			}
			opts := baseOpts
			opts.RecordedAt = mock.Spec.ReqTimestampMock
			opts.ClockZonePin = baseOpts.ClockZonePin.Clone()
			ovSess := newDynamicMatchSession(ctx, opts, matchEcho, scopeKey, matchHasScope)
			v := matchOversizedPayloadsWithLive(ovSess, recPrefix, recTotal, liveOversizedPrep)
			if ovSess.aborted {
				return false, true
			}
			totalWork += *ovSess.budget + 1
			if v.isRefused() {
				return false, false
			}
			isOversizedBin := !liveOversizedPrep.isText || !isUTF8TextPayload(recPrefix)
			idScore := 0
			if liveHasTieID {
				idScore = fitIDMatchScore(recPrefix, liveRawForID)
			}
			ovUnclearCount := ovSess.unclearCount
			if ovUnclearCount < 1 {
				ovUnclearCount = 1
			}
			if !allowOutside && !liveIsHandshake && genericExactMatching(db) && !genericAllowChangedValue(db, mock, dynamicval.VerdictUnclear, dynamicval.KindNone, false, isWriteReq()) {
				return false, false
			}
			unclearFits = append(unclearFits, genericDynamicFit{
				idx:             idx,
				mock:            mock,
				recPrep:         recPrep,
				recPrefix:       recPrefix,
				recTotal:        recTotal,
				recordedAt:      mock.Spec.ReqTimestampMock,
				bindings:        ovSess.bindings,
				usedDyn:         true,
				echoConflict:    ovSess.echoConflict,
				anyUnclear:      true,
				unclearCount:    ovUnclearCount,
				unclearField:    "payload",
				unclearReason:   "size_limit_exceeded",
				oversizedBinary: isOversizedBin,
				idMatchScore:    idScore,
				clockZonePin:    opts.ClockZonePin,
				r4Verdict:       dynamicval.VerdictUnclear,
			})
			return false, false
		}

		var learnedMarks map[string][]string
		if len(mock.Spec.ReqBodyNoise) > 0 {
			learnedMarks = genericLearnedMarksOf(mock)
		}
		if (len(mock.Spec.ReqBodyNoise) > 0 || len(mock.Noise) > 0) &&
			!genericLearnedMarkAllowsCandidate(ctx, db, reqBuffs, liveRawForID, mock, tcsMocks, baseOpts) {
			return false, false
		}
		if hasRedactedNoise {
			if genericMarkedRowBlockedByRecordedElsewhere(ctx, db, mock, reqBuffs, liveRawForID, baseOpts) {
				return false, false
			}
			nc := mockNC
			wholeBinMasked = hasWholeMaskedBinaryPiece(mock.Spec.GenericRequests, nc)
			// When joining the recorded pieces yields valid JSON on both sides,
			// evaluate the full JSON with inline noise fallback instead of
			// excising a marked piece so marked fields rank identically to
			// unmarked ones.
			joinedPrep := echo.getOrPrepareCandidate(mock, echoEpoch)
			if joinedPrep != nil && joinedPrep.isJSON && (joinedPrep.jsonKind == 1 || joinedPrep.jsonKind == 2) &&
				livePrep != nil && livePrep.isJSON && (livePrep.jsonKind == 1 || livePrep.jsonKind == 2) {
				recPrep = joinedPrep
				candNoise = nc
				usedInlineMasked = true
			} else if recUnmasked, liveUnmasked, hasWholeMasked, ok := stripMaskedPiecesForDynamicValWithNC(mock, nc, reqBuffs, liveBytes); ok {
				recPrep = prepareGenericPayload(recUnmasked, false)
				candLivePrep = prepareGenericPayload(liveUnmasked, true)
				candNoise = nc
				strippedWholePiece = true
			} else if wholeBinMasked {
				unclearFits = append(unclearFits, genericDynamicFit{
					idx:               idx,
					mock:              mock,
					recordedAt:        mock.Spec.ReqTimestampMock,
					usedDyn:           true,
					anyUnclear:        true,
					unclearField:      "masked_binary",
					unclearReason:     "whole_masked_binary",
					wholeBinaryMasked: true,
				})
				return false, false
			} else if hasWholeMasked {
				if !newSentRequest(reqBuffs).isRecordedMasked(mock.Spec.GenericRequests, nc) {
					return false, false
				}
				if joinedPrep != nil && livePrep != nil && joinedPrep.isUTF8 && livePrep.isUTF8 {
					recPrep = joinedPrep
					candNoise = nc
					usedInlineMasked = true
					wholeMaskedFallback = true
				} else {
					unclearFits = append(unclearFits, genericDynamicFit{
						idx:           idx,
						mock:          mock,
						recordedAt:    mock.Spec.ReqTimestampMock,
						usedDyn:       true,
						anyUnclear:    true,
						unclearCount:  1,
						unclearField:  "masked_piece",
						unclearReason: "masked_variable_length",
					})
					return false, false
				}
			} else {
				recPrep = joinedPrep
				if recPrep == nil || livePrep == nil {
					return false, false
				}
				candNoise = nc
				usedInlineMasked = true
			}
		}
		if recPrep == nil || len(recPrep.raw) == 0 {
			return false, false
		}
		if candNoise == nil && mockNC != nil && genericMockHasRequestMask(mock) && (recPrep.isTDSPacket() || (len(recPrep.raw) >= 8 && recPrep.raw[0] == 0x10)) {
			blocked := false
			if !genericExactOutsideBytesMatch(recPrep.raw, candLivePrep.raw) {
				if !tdsMarkedBlockedChecked {
					tdsMarkedBlockedChecked = true
					tdsMarkedBlocked = genericMarkedRowBlockedByRecordedElsewhere(ctx, db, mock, reqBuffs, candLivePrep.raw, baseOpts)
				}
				blocked = tdsMarkedBlocked
			}
			if !blocked {
				candNoise = mockNC
			}
		}
		if candLivePrep.isJSON && recPrep.isJSON {
			if candLivePrep.jsonKind != recPrep.jsonKind {
				totalWork++
				if wholeMaskedFallback && newSentRequest(reqBuffs).isRecordedMasked(mock.Spec.GenericRequests, mockNC) {
					unclearFits = append(unclearFits, genericDynamicFit{
						idx:           idx,
						mock:          mock,
						recordedAt:    mock.Spec.ReqTimestampMock,
						usedDyn:       true,
						anyUnclear:    true,
						unclearCount:  1,
						unclearField:  "masked_piece",
						unclearReason: "masked_variable_length",
					})
				}
				return false, false
			}
			if candLivePrep.jsonLen != recPrep.jsonLen {
				bothDateArr := candLivePrep.jsonKind == 2 &&
					(candLivePrep.jsonLen == 5 || candLivePrep.jsonLen == 6 || candLivePrep.jsonLen == 7) &&
					(recPrep.jsonLen == 5 || recPrep.jsonLen == 6 || recPrep.jsonLen == 7)
				if !bothDateArr {
					totalWork++
					if wholeMaskedFallback && newSentRequest(reqBuffs).isRecordedMasked(mock.Spec.GenericRequests, mockNC) {
						unclearFits = append(unclearFits, genericDynamicFit{
							idx:           idx,
							mock:          mock,
							recordedAt:    mock.Spec.ReqTimestampMock,
							usedDyn:       true,
							anyUnclear:    true,
							unclearCount:  1,
							unclearField:  "masked_piece",
							unclearReason: "masked_variable_length",
						})
					}
					return false, false
				}
			}
		}
		opts := baseOpts
		opts.RecordedAt = mock.Spec.ReqTimestampMock
		opts.ClockZonePin = baseOpts.ClockZonePin.Clone()
		var tdsReadAllow func(recVal, liveVal string, isGUID bool) bool
		if !disableTDSUnboundRead && candLivePrep != nil && len(candLivePrep.raw) >= 8 && (candLivePrep.raw[0] == 0x01 || candLivePrep.raw[0] == 0x03) {
			tdsReadAllow = newTDSReadUnboundIDChecker(db, mock, tcsMocks, echo, echoEpoch, scopeKey, matchHasScope, opts)
		}
		outsideRec := allowOutside || servedFn != nil
		isOpenOwn := !outsideRec && !integrations.IsOutsideTest(db) && !integrations.OutsideTestView(db) && isGenericOpenTestOwnedMock(db, mock)
		isPIIMasked := mock != nil && mock.Spec.Metadata["keployPII"] != ""
		piiFields := ""
		if isPIIMasked {
			piiFields = mock.Spec.Metadata["keployPIIFields"]
		}
		res := matchGenericDynamicPreparedWithLookupsModePIIHookOpenOwn(ctx, recPrep, candLivePrep, opts, matchEcho, scopeKey, matchHasScope, true, candNoise, writeRandomCodeLookup, tdsReadAllow, isPIIMasked, piiFields, tdsHookRecLookup, &totalWork, outsideRec, isOpenOwn, learnedMarks)
		if res.aborted {
			return false, true
		}
		// Outside-to-inside clock mismatch guard: when an outside/background
		// recording is considered for an in-test live call (!allowOutside &&
		// servedFn != nil), veto any clock-distance mismatch via the shared
		// dynamicval.OutsideToInsideClockMismatch guard (preserving 5m capture
		// lag and grid-rounded timestamps while vetoing wrong-day/wrong-hour
		// outside recordings).
		if !allowOutside && servedFn != nil && res.matched {
			if genericOutsideToInsideClockMismatch(recPrep, candLivePrep, mock.Spec.ReqTimestampMock, opts.Now, opts) {
				if hasRefuseKey && !res.echoConflict && !workLimitHit && !wholeMaskedFallback && tdsReadAllow == nil {
					if seenClockRefusedSig == nil {
						seenClockRefusedSig = make(map[dynRefuseSigKey]struct{}, 16)
					}
					seenClockRefusedSig[clockRefuseKey] = struct{}{}
				}
				return false, false
			}
		}
		if !res.matched {
			if wholeMaskedFallback && newSentRequest(reqBuffs).isRecordedMasked(mock.Spec.GenericRequests, mockNC) {
				unclearFits = append(unclearFits, genericDynamicFit{
					idx:           idx,
					mock:          mock,
					recordedAt:    mock.Spec.ReqTimestampMock,
					usedDyn:       true,
					anyUnclear:    true,
					unclearCount:  1,
					unclearField:  "masked_piece",
					unclearReason: "masked_variable_length",
				})
			} else if hasRefuseKey && !res.echoConflict && !workLimitHit && !wholeMaskedFallback && tdsReadAllow == nil {
				seenRefusedSig[refuseKey] = struct{}{}
			}
			return false, false
		}
		anyUnclear := res.anyUnclear || strippedWholePiece
		unclearField := res.unclearField
		unclearReason := res.unclearReason
		if wholeBinMasked {
			unclearField = "masked_binary"
			unclearReason = "whole_masked_binary"
		} else if strippedWholePiece && unclearReason == "" {
			unclearField = "masked_piece"
			unclearReason = "masked_and_dynamic"
		}
		idScore := 0
		if liveHasTieID {
			idScore = fitIDMatchScore(recPrep.raw, liveRawForID)
		}
		fitUnclearCount := res.unclearCount
		if strippedWholePiece {
			fitUnclearCount++
		}
		markedOnly := false
		r4Verdict := dynamicval.VerdictAppMinted
		r4Kind := dynamicval.KindTimestamp
		hasUnmarkedAppMade := res.nonTimestampAppMadeInt || len(res.nonDateAppMadeStrHashes) > 0 ||
			res.nonDateAppMadeOverflow || res.usedDynamicKeyRename
		if !res.exactLiteral && anyUnclear && !hasUnmarkedAppMade {
			markedOnly = ((strippedWholePiece || wholeBinMasked || wholeMaskedFallback) && !res.anyUnclear) ||
				(res.unclearCount > 0 && res.maskedInlineCount == res.unclearCount)
		}
		if !liveIsHandshake && !isWriteReq() && anyUnclear && !res.exactLiteral && !markedOnly &&
			!res.softDateUnclear && !res.softBoltBookmarks && !res.softCHClientMeta &&
			genericReadMockEchoesUnclearRecToken(mock, res.unclearRecTokens) {
			return false, false
		}
		if !liveIsHandshake && isGenericOutsideWriteRequest(db, reqBuffs) && !res.exactLiteral && !markedOnly &&
			(integrations.InBackground(db, mock.Name) || genericOutsideMockBelongsToNoTest(db, mock)) {
			enforceAdmit := !isGenericOutsideBrokerProtocolWrite(liveRawForID) &&
				!isGenericOutsideHandshakeOrLogin(liveRawForID)
			if genericOutsideWriteRefusesCandidate(enforceAdmit, false, genericMockIsBareReceipt(mock), mock, res) {
				return false, false
			}
		}
		if !res.exactLiteral {
			if anyUnclear {
				r4Verdict = dynamicval.VerdictUnclear
				r4Kind = dynamicval.KindNone
				if res.unclearCount > 0 && res.echoAppMadeCount > 0 && res.echoAppMadeCount+res.maskedInlineCount == res.unclearCount {
					r4Verdict = dynamicval.VerdictAppMinted
					r4Kind = dynamicval.KindUUID
				}
			} else if res.nonTimestampAppMadeInt || len(res.nonDateAppMadeStrHashes) > 0 || res.nonDateAppMadeOverflow || res.usedDynamicKeyRename {
				r4Kind = dynamicval.KindUUID
			}
			if !liveIsHandshake && genericExactMatching(db) && !genericAllowChangedValue(db, mock, r4Verdict, r4Kind, markedOnly, isWriteReq()) {
				if hasRefuseKey && !res.echoConflict && !workLimitHit && !wholeMaskedFallback && tdsReadAllow == nil && canDedupGuardRefusal(mock) {
					if seenGuardRefusedSig == nil {
						seenGuardRefusedSig = make(map[dynRefuseSigKey]struct{}, 16)
					}
					seenGuardRefusedSig[refuseKey] = struct{}{}
				}
				return false, false
			}
			if isOpenOwn && !liveIsHandshake && genericExactMatching(db) && (anyUnclear || len(res.openOwnUnclearDiffs) > 0) {
				if genericOpenOwnRule5Refuses(db, mock, liveBytes, res.openOwnUnclearDiffs, tcsMocks, &openOwnRule5) {
					return false, false
				}
			}
		}
		fit := genericDynamicFit{
			idx:                       idx,
			mock:                      mock,
			recPrep:                   recPrep,
			recTotal:                  len(recPrep.raw),
			recordedAt:                mock.Spec.ReqTimestampMock,
			bindings:                  res.bindings,
			usedDyn:                   res.usedDyn,
			usedExistingBinding:       res.usedExistingBinding,
			echoConflict:              res.echoConflict,
			usedArrayReorder:          res.usedArrayReorder,
			usedUnorderedList:         res.usedUnorderedList,
			usedDynamicKeyRename:      res.usedDynamicKeyRename,
			nonDateAppMadeInt:         res.nonDateAppMadeInt,
			nonDateAppMadeStrHashes:   res.nonDateAppMadeStrHashes,
			nonDateAppMadeOverflow:    res.nonDateAppMadeOverflow,
			unclearLeafHashes:         res.unclearLeafHashes,
			unclearLeafOverflow:       res.unclearLeafOverflow || strippedWholePiece || usedInlineMasked,
			mostlyDiffLeafHashes:      res.mostlyDiffLeafHashes,
			mostlyDiffLeafOverflow:    res.mostlyDiffLeafOverflow || strippedWholePiece || usedInlineMasked,
			isJSON:                    res.isJSON,
			anyUnclear:                anyUnclear,
			softDateUnclear:           res.softDateUnclear,
			softBoltBookmarks:         res.softBoltBookmarks,
			softCHClientMeta:          res.softCHClientMeta,
			exactLiteral:              res.exactLiteral,
			unclearCount:              fitUnclearCount,
			mostlyDiffTextCount:       res.mostlyDiffTextCount,
			sameTemplateDiffDateCount: res.sameTemplateDiffDateCount,
			sameDistDateCount:         res.sameDistDateCount,
			missedSameClockDist:       res.missedSameClockDist,
			dateZoneRank:              res.dateZoneRank,
			diffBareDateCount:         res.diffBareDateCount,
			inboundKnownDateCount:     res.inboundKnownDateCount,
			missedInboundDate:         res.missedInboundDate,
			equalLeafCount:            res.equalLeafCount,
			alreadyServed:             servedFn != nil && servedFn(mock),
			unclearField:              unclearField,
			unclearReason:             unclearReason,
			opaqueBinaryDiff:          res.opaqueBinaryDiff,
			provenWrite:               res.provenWrite,
			knownBinaryProtocol:       liveIsHandshake || isKnownGenericBinaryProtocol(candLivePrep.raw),
			openTestWithSchedule:      inTestForGuard && schedForGuard != nil,
			cassExecDiff:              res.cassExecDiff,
			framedTextDiff:            res.framedTextDiff,
			clockZonePin:              opts.ClockZonePin,
			wholeBinaryMasked:         wholeBinMasked,
			idMatchScore:              idScore,
			markedOnly:                markedOnly,
			r4Verdict:                 r4Verdict,
		}
		if anyUnclear {
			unclearFits = append(unclearFits, fit)
		} else if res.usedArrayReorder {
			reorderedAppFits = append(reorderedAppFits, fit)
		} else {
			orderedAppFits = append(orderedAppFits, fit)
		}
		if largeCandSet && allowOrderedStop && len(orderedAppFits) >= 1 && canStopOrdered(orderedAppFits[0]) {
			return true, false
		}
		if largeCandSet && allowUnclearStop && allowUnclear && len(orderedAppFits) == 0 && len(reorderedAppFits) == 0 && len(unclearFits) >= 1 {
			firstSkippedFreeText := useEcho && matchEcho != nil && matchHasScope &&
				unclearFits[0].unclearReason == "free_text_body" &&
				unclearFits[0].mock != nil &&
				matchEcho.isSkippedFreeText(scopeKey, matchHasScope, unclearFits[0].mock.Name)
			if !firstSkippedFreeText && isTier1UnclearFitProvablyUnbeatable(unclearFits[0], snapIdx, liveSignals, liveHasClockDate, liveHasBoundRef, liveHasTieID, liveMaxTieID, baseOpts.Now) {
				return true, false
			}
		}
		return false, false
	}

	runPrioritized := func() (stopped bool, aborted bool) {
		if !leafIdxLoaded || len(liveSignals.prioritizedIndices) == 0 {
			return false, false
		}
		if visited == nil {
			visited = make([]bool, len(tcsMocks))
		}
		scannedOutOfOrder = true
		for _, pIdx := range liveSignals.prioritizedIndices {
			if pIdx < 0 || pIdx >= len(tcsMocks) || visited[pIdx] {
				continue
			}
			visited[pIdx] = true
			stop, ab := evalCand(pIdx, tcsMocks[pIdx], liveSignals.prioritizedSafe, false)
			if ab {
				return false, true
			}
			if stop {
				return true, false
			}
		}
		return false, false
	}

	stoppedEarly := false
	if sbeHandled, sbeIdxs := tryGenericShapeBucketDynamicPreFilter(ctx, db, tcsMocks, reqBuffs, liveBytes, livePrep, baseOpts, allowOutside, scopeHasBindings, servedFn); sbeHandled {
		if len(sbeIdxs) == 0 {
			none.shapeBucketNeverRecorded = true
			return none
		}
		scannedOutOfOrder = true
		for _, idx := range sbeIdxs {
			if idx < 0 || idx >= len(tcsMocks) {
				continue
			}
			stop, ab := evalCand(idx, tcsMocks[idx], false, false)
			if ab {
				return none
			}
			if stop {
				break
			}
		}
		if len(orderedAppFits) == 0 && len(reorderedAppFits) == 0 && len(unclearFits) == 0 {
			none.shapeBucketNeverRecorded = true
			return none
		}
		stoppedEarly = true
	}
	if !stoppedEarly && servedFn != nil && !isWriteReq() && !outsideRuleABypassFastPathForTest.Load() && !liveOversized && livePrep != nil && len(tcsMocks) >= 16 && livePrep.isTDSPacket() && echo != nil {
		if liveTDS := livePrep.getTDS(); liveTDS != nil {
			if liveShape, okShape := tdsDynShapeKeyOf(liveTDS); okShape {
				if tdsIdx := echo.getOrBuildSharedTDSDynIndex(ctx, db, echoEpoch, tcsMocks, allowOutside); tdsIdx != nil {
					scannedOutOfOrder = true
					evalIdx := func(idx int) (stop bool, aborted bool) {
						if visited != nil && visited[idx] {
							return false, false
						}
						return evalCand(idx, tcsMocks[idx], false, false)
					}
					for _, idx := range tdsIdx.otherIndices {
						stop, ab := evalIdx(idx)
						if ab {
							return none
						}
						if stop {
							stoppedEarly = true
							break
						}
					}
					if !stoppedEarly {
						if bucket := tdsIdx.buckets[liveShape]; bucket != nil {
							evalGroup := func(g *sharedTDSDynGroup) (evaluated bool, matchedAny bool, stop bool, aborted bool) {
								if len(g.indices) == 1 || liveTDS.hasDateOrEpoch || g.hasDateOrEpoch {
									before := len(orderedAppFits) + len(reorderedAppFits) + len(unclearFits)
									for _, idx := range g.indices {
										if visited != nil && visited[idx] {
											continue
										}
										m := tcsMocks[idx]
										if m == nil || len(m.Spec.GenericRequests) == 0 || (skipFn != nil && skipFn(m)) {
											continue
										}
										evaluated = true
										s, ab := evalCand(idx, m, false, false)
										if ab {
											return evaluated, false, false, true
										}
										if s {
											return evaluated, len(orderedAppFits)+len(reorderedAppFits)+len(unclearFits) > before, true, false
										}
									}
									return evaluated, len(orderedAppFits)+len(reorderedAppFits)+len(unclearFits) > before, false, false
								}
								for pos, idx := range g.indices {
									if visited != nil && visited[idx] {
										continue
									}
									m := tcsMocks[idx]
									if m == nil || len(m.Spec.GenericRequests) == 0 || (skipFn != nil && skipFn(m)) {
										continue
									}
									before := len(orderedAppFits) + len(reorderedAppFits) + len(unclearFits)
									s, ab := evalCand(idx, m, false, false)
									if ab {
										return true, false, false, true
									}
									if s {
										return true, len(orderedAppFits)+len(reorderedAppFits)+len(unclearFits) > before, true, false
									}
									if len(orderedAppFits)+len(reorderedAppFits)+len(unclearFits) == before && !workLimitHit {
										return true, false, false, false
									}
									for _, remIdx := range g.indices[pos+1:] {
										s2, ab2 := evalIdx(remIdx)
										if ab2 {
											return true, true, false, true
										}
										if s2 {
											return true, true, true, false
										}
									}
									return true, true, false, false
								}
								return false, false, false, false
							}

							canPlainFast := bucket.singleSelectExactOK &&
								len(bucket.groups) > 16 &&
								liveTDS.pktType == 0x03 && liveTDS.rpcOK && len(liveTDS.rpc.params) == 3 &&
								liveTDS.stmtSQL == bucket.singleSelectExactSQL &&
								!liveTDS.rpc.params[2].isNull &&
								!liveTDS.hasDateOrEpoch &&
								!scopeHasBindings &&
								baseOpts.IsInboundPair == nil &&
								isPlainPositiveInt7(liveTDS.rpc.params[2].val) &&
								(baseOpts.IsKnownValue == nil || !baseOpts.IsKnownValue(liveTDS.rpc.params[2].val))

							if canPlainFast {
								liveVal := liveTDS.rpc.params[2].val
								doneGroup := make(map[int]struct{}, len(bucket.exactByParamVal[liveVal])+len(bucket.nonPlainGroupIdxs))
								for _, gIdx := range bucket.exactByParamVal[liveVal] {
									doneGroup[gIdx] = struct{}{}
									_, _, s, ab := evalGroup(bucket.groups[gIdx])
									if ab {
										return none
									}
									if s {
										stoppedEarly = true
										break
									}
								}
								if !stoppedEarly {
									for _, gIdx := range bucket.nonPlainGroupIdxs {
										if _, seen := doneGroup[gIdx]; seen {
											continue
										}
										doneGroup[gIdx] = struct{}{}
										_, _, s, ab := evalGroup(bucket.groups[gIdx])
										if ab {
											return none
										}
										if s {
											stoppedEarly = true
											break
										}
									}
								}
								if !stoppedEarly {
									for _, ck := range bucket.plainPosIntClassOrder {
										gIdxs := bucket.plainPosIntClasses[ck]
										for _, gIdx := range gIdxs {
											if _, seen := doneGroup[gIdx]; seen {
												continue
											}
											g := bucket.groups[gIdx]
											evald, matched, s, ab := evalGroup(g)
											if ab {
												return none
											}
											if s {
												stoppedEarly = true
												break
											}
											if evald && !matched && !workLimitHit &&
												(baseOpts.IsKnownValue == nil || !baseOpts.IsKnownValue(g.paramVal)) {
												break
											}
										}
										if stoppedEarly {
											break
										}
									}
								}
							} else {
								for _, g := range bucket.groups {
									_, _, s, ab := evalGroup(g)
									if ab {
										return none
									}
									if s {
										break
									}
								}
							}
						}
					}
					stoppedEarly = true
				}
			}
		}
	}
	if !stoppedEarly && leafIdxLoaded && len(liveSignals.prioritizedIndices) > 0 {
		stop, ab := runPrioritized()
		if ab {
			return none
		}
		stoppedEarly = stop
	}

	if !stoppedEarly {
		for idx, mock := range tcsMocks {
			if visited != nil && visited[idx] {
				continue
			}
			if visited != nil {
				visited[idx] = true
			}
			stop, ab := evalCand(idx, mock, !scannedOutOfOrder, !scannedOutOfOrder)
			if ab {
				return none
			}
			if stop {
				break
			}
			if largeCandSet && !leafIdxLoaded && !leafIdxAttempted && len(orderedAppFits) == 0 && scannedCount >= genericLeafIndexLazyScanThreshold {
				initLeafIdx(true)
				if ctx != nil && ctx.Err() != nil {
					return none
				}
				if leafIdxLoaded {
					firstSkippedFreeText := useEcho && matchEcho != nil && matchHasScope &&
						len(unclearFits) >= 1 &&
						unclearFits[0].unclearReason == "free_text_body" &&
						unclearFits[0].mock != nil &&
						matchEcho.isSkippedFreeText(scopeKey, matchHasScope, unclearFits[0].mock.Name)
					if !scannedOutOfOrder && allowUnclear && len(orderedAppFits) == 0 && len(reorderedAppFits) == 0 && len(unclearFits) >= 1 &&
						!firstSkippedFreeText &&
						isTier1UnclearFitProvablyUnbeatable(unclearFits[0], snapIdx, liveSignals, liveHasClockDate, liveHasBoundRef, liveHasTieID, liveMaxTieID, baseOpts.Now) {
						break
					}
					if len(liveSignals.prioritizedIndices) > 0 {
						if visited == nil {
							visited = make([]bool, len(tcsMocks))
							for j := 0; j <= idx; j++ {
								visited[j] = true
							}
						}
						pStop, pAb := runPrioritized()
						if pAb {
							return none
						}
						if pStop {
							break
						}
					}
				}
			}
		}
	}

	if workLimitHit {
		// Fail closed on incomplete dynamic scan: never fabricate a match on an
		// unexamined recording or serve a partial-prefix winner. Still honor an
		// exact byte-for-byte equal recording anywhere in tcsMocks (O(N), zero
		// dynamic node work) so equal calls never regress past the limit.
		if len(liveBytes) > 0 {
			for idx, mock := range tcsMocks {
				if mock == nil || len(mock.Spec.GenericRequests) == 0 {
					continue
				}
				if skipFn != nil && skipFn(mock) {
					continue
				}
				if mockRequestBytesEqual(mock.Spec.GenericRequests, liveBytes) {
					return genericDynamicMatchOutcome{
						index:        idx,
						echoEpoch:    echoEpoch,
						scopeKey:     scopeKey,
						hasScope:     hasScope,
						exactLiteral: true,
					}
				}
			}
		}
		return genericDynamicMatchOutcome{
			index:         -1,
			unclearReason: "work_limit_exceeded",
		}
	}

	if scannedOutOfOrder {
		sortByIdx := func(s []genericDynamicFit) {
			if len(s) > 1 {
				slices.SortFunc(s, func(a, b genericDynamicFit) int {
					return a.idx - b.idx
				})
			}
		}
		sortByIdx(orderedAppFits)
		sortByIdx(reorderedAppFits)
		sortByIdx(unclearFits)
	}

	// Exact-array-order fits always outrank unordered-array fits so an
	// unordered-array recording can never steal an exact-array-order match.
	pickAppFits := orderedAppFits
	if len(pickAppFits) == 0 {
		pickAppFits = reorderedAppFits
	}
	rejectBorrowedAppPromotion := func(c genericDynamicFit) bool {
		return !allowOutside && c.anyUnclear && !c.exactLiteral && !c.markedOnly && c.mock != nil &&
			integrations.BorrowedByChangedCall(db, c.mock.Name, c.r4Verdict)
	}
	if len(pickAppFits) == 1 {
		f := preferEarliestSameRecordedPayload(pickAppFits[0], rejectBorrowedAppPromotion, pickAppFits, unclearFits)
		baseOpts.ClockZonePin.CommitFrom(f.clockZonePin)
		return genericDynamicMatchOutcome{
			index:             f.idx,
			bindings:          f.bindings,
			echoEpoch:         echoEpoch,
			scopeKey:          scopeKey,
			hasScope:          hasScope,
			unclear:           f.softDateUnclear || f.softBoltBookmarks || f.softCHClientMeta,
			softDateUnclear:   f.softDateUnclear,
			softBoltBookmarks: f.softBoltBookmarks,
			softCHClientMeta:  f.softCHClientMeta,
			exactLiteral:      f.exactLiteral,
			hasSameDistDate:   f.sameDistDateCount > 0,
			unclearField:      f.unclearField,
			unclearReason:     f.unclearReason,
		}
	}
	rankLiveBytes := liveBytes
	if len(rankLiveBytes) == 0 {
		rankLiveBytes = livePrefix
	}
	if len(pickAppFits) > 1 {
		// List rule & look-alike rule: multiple unused recordings matching the
		// live call only via exact bytes, reordered lists/keys, or proven
		// app-made values are served in recorded order (with any already-bound
		// test pair winning over recorded order) and one notice per set --
		// without pairwise comparison between recordings.
		f, ok := pickBestGenericDynamicFit(pickAppFits, rankLiveBytes, reqBuffs)
		if !ok {
			return none
		}
		f = preferEarliestSameRecordedPayload(f, rejectBorrowedAppPromotion, pickAppFits, unclearFits)
		baseOpts.ClockZonePin.CommitFrom(f.clockZonePin)
		return genericDynamicMatchOutcome{
			index:             f.idx,
			bindings:          f.bindings,
			echoEpoch:         echoEpoch,
			scopeKey:          scopeKey,
			hasScope:          hasScope,
			unclear:           f.softDateUnclear || f.softBoltBookmarks || f.softCHClientMeta,
			softDateUnclear:   f.softDateUnclear,
			softBoltBookmarks: f.softBoltBookmarks,
			softCHClientMeta:  f.softCHClientMeta,
			exactLiteral:      f.exactLiteral,
			hasSameDistDate:   f.sameDistDateCount > 0,
			unclearField:      f.unclearField,
			unclearReason:     f.unclearReason,
			lookAlike:         true,
		}
	}
	if !allowUnclear {
		return none
	}
	if len(unclearFits) >= 1 {
		// If an earlier call on this same topic/destination was refused while
		// walking a free-text sequence, skip the passed-over recording(s) for
		// unclear free-text positional fallback so subsequent calls stay aligned
		// instead of shifting by one.
		candUnclear := unclearFits
		if useEcho && matchEcho != nil && matchHasScope {
			var filtered []genericDynamicFit
			for _, uf := range unclearFits {
				if uf.unclearReason == "free_text_body" && uf.mock != nil && matchEcho.isSkippedFreeText(scopeKey, matchHasScope, uf.mock.Name) {
					continue
				}
				filtered = append(filtered, uf)
			}
			if len(filtered) > 0 {
				candUnclear = filtered
			}
		}
		// Look-alike rule: one or more unused recordings differing only at
		// app-made, unclear, or reordered places are served in recorded order
		// (with any already-bound pair winning over recorded order, structured
		// fits winning over cassandra_execute_diff and opaque
		// binary_frame_diff, cassandra_execute_diff ranked by similarity with
		// no floor, and opaque binary_frame_diff ranked by v3.13.23 binary
		// similarity with the 0.4 floor) and one Info notice per set.
		var f genericDynamicFit
		var ok bool
		for len(candUnclear) > 0 {
			f, ok = pickBestGenericDynamicFit(candUnclear, rankLiveBytes, reqBuffs)
			if !ok {
				return none
			}
			f = preferEarliestSameRecordedPayload(f, nil, candUnclear)
			// Ask once for the winning unclear candidate (never inside the scan
			// loop): skip recordings assigned to another active test and try
			// the next best candidate.
			if !allowOutside && !f.exactLiteral && !f.markedOnly && f.mock != nil &&
				integrations.BorrowedByChangedCall(db, f.mock.Name, f.r4Verdict) {
				next := make([]genericDynamicFit, 0, len(candUnclear)-1)
				for _, uf := range candUnclear {
					if uf.idx == f.idx {
						continue
					}
					if !uf.exactLiteral && !uf.markedOnly && uf.mock != nil &&
						integrations.BorrowedByChangedCall(db, uf.mock.Name, uf.r4Verdict) {
						continue
					}
					next = append(next, uf)
				}
				candUnclear = next
				ok = false
				continue
			}
			break
		}
		if !ok {
			return none
		}
		baseOpts.ClockZonePin.CommitFrom(f.clockZonePin)
		return genericDynamicMatchOutcome{
			index:         f.idx,
			bindings:      f.bindings,
			echoEpoch:     echoEpoch,
			scopeKey:      scopeKey,
			hasScope:      hasScope,
			unclear:       true,
			exactLiteral:  f.exactLiteral,
			unclearField:  f.unclearField,
			unclearReason: f.unclearReason,
			lookAlike:     len(candUnclear) > 1,
		}
	}
	return none
}

func joinChunksBounded(chunks [][]byte, total int) []byte {
	if len(chunks) == 1 {
		return chunks[0]
	}
	out := make([]byte, 0, total)
	for _, ch := range chunks {
		out = append(out, ch...)
	}
	return out
}

func joinChunksPrefix(chunks [][]byte, maxBytes int) []byte {
	out := make([]byte, 0, min(maxBytes, totalBytes(chunks)))
	for _, ch := range chunks {
		remain := maxBytes - len(out)
		if remain <= 0 {
			break
		}
		if len(ch) > remain {
			out = append(out, ch[:remain]...)
			break
		}
		out = append(out, ch...)
	}
	return out
}

func recordedPayloadsExceedsLimit(recorded []models.Payload, limit int) bool {
	total := 0
	for _, p := range recorded {
		if len(p.Message) != 1 {
			return false
		}
		msg := p.Message[0]
		switch msg.Type {
		case models.String:
			total += len(msg.Data)
			if total > limit {
				return true
			}
		case binaryPayload:
			if exceedsBase64DecodedLimit(msg.Data, limit-total) {
				return true
			}
			// Estimate decoded length conservatively without decoding.
			nonWS := len(msg.Data)
			if strings.ContainsAny(msg.Data, " \t\r\n") {
				nonWS = 0
				for i := 0; i < len(msg.Data); i++ {
					switch msg.Data[i] {
					case ' ', '\t', '\r', '\n':
						continue
					}
					nonWS++
				}
			}
			total += (nonWS / 4) * 3
			if total > limit {
				return true
			}
		default:
			return false
		}
	}
	return false
}

func decodeBase64Prefix(data string, maxBytes int) ([]byte, int, bool) {
	if maxBytes <= 0 {
		return nil, 0, true
	}
	// Collect up to ((maxBytes+2)/3)*4 non-whitespace base64 characters so we
	// decode ONLY the bounded prefix without allocating multi-MiB buffers.
	needEnc := ((maxBytes + 2) / 3) * 4
	clean := make([]byte, 0, min(needEnc, len(data)))
	totalNonWS := 0
	for i := 0; i < len(data); i++ {
		c := data[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			continue
		}
		totalNonWS++
		if len(clean) < needEnc {
			clean = append(clean, c)
		}
	}
	// Trim to multiple of 4 unless we consumed the entire input.
	if totalNonWS > len(clean) {
		clean = clean[:(len(clean)/4)*4]
	}
	if len(clean) == 0 {
		return nil, 0, true
	}
	dec, err := base64.StdEncoding.DecodeString(string(clean))
	if err != nil {
		dec, err = base64.RawStdEncoding.DecodeString(string(clean))
		if err != nil {
			return nil, 0, false
		}
	}
	if len(dec) > maxBytes {
		dec = dec[:maxBytes]
	}
	approxTotal := (totalNonWS / 4) * 3
	if approxTotal < len(dec) {
		approxTotal = len(dec)
	}
	return dec, approxTotal, true
}

func recordedPayloadsPrefix(recorded []models.Payload, maxBytes int) ([]byte, int, bool) {
	var out []byte
	totalEst := 0
	for _, p := range recorded {
		if len(p.Message) != 1 {
			return nil, 0, false
		}
		msg := p.Message[0]
		switch msg.Type {
		case models.String:
			totalEst += len(msg.Data)
			if len(out) < maxBytes {
				take := min(maxBytes-len(out), len(msg.Data))
				out = append(out, msg.Data[:take]...)
			}
		case binaryPayload:
			remain := maxBytes - len(out)
			if remain > 0 {
				dec, est, ok := decodeBase64Prefix(msg.Data, remain)
				if !ok {
					return nil, 0, false
				}
				out = append(out, dec...)
				totalEst += est
			} else {
				totalEst += (len(msg.Data) / 4) * 3
			}
		default:
			return nil, 0, false
		}
	}
	return out, totalEst, true
}

func parseLeadingJSONScalars(prefix []byte) (map[string]any, bool) {
	trim := bytes.TrimSpace(prefix)
	if len(trim) == 0 || trim[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trim))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, false
	}
	out := make(map[string]any, 16)
	for len(out) < 64 {
		ktok, err := dec.Token()
		if err != nil {
			break
		}
		if d, ok := ktok.(json.Delim); ok && d == '}' {
			break
		}
		key, ok := ktok.(string)
		if !ok {
			break
		}
		vtok, err := dec.Token()
		if err != nil {
			break
		}
		if _, isDelim := vtok.(json.Delim); isDelim {
			// Skip shallow nested containers up to prefix boundary.
			depth := 1
			for depth > 0 {
				nt, err := dec.Token()
				if err != nil {
					return out, true
				}
				if nd, ok := nt.(json.Delim); ok {
					if nd == '{' || nd == '[' {
						depth++
					} else {
						depth--
					}
				}
			}
			continue
		}
		out[key] = vtok
	}
	return out, true
}

type preparedOversizedPrefix struct {
	raw        []byte
	total      int
	amqpFrames []amqp091Frame
	isUTF8     bool
	isText     bool
	trim       []byte
	looksJSON  bool
	jsonScalar map[string]any
	jsonOK     bool
	lines      []textLinePart
	linesDone  bool
	cassOp     byte
	isCass     bool
	ldapOp     byte
	isLDAP     bool
	binObj     int
}

// trimIncompleteUTF8Tail drops up to 3 trailing bytes of a multi-byte UTF-8
// character split at a prefix cut boundary (when total > len(b)) so a truncated
// UTF-8 document is never misclassified as binary.
func trimIncompleteUTF8Tail(b []byte, total int) []byte {
	if total <= len(b) || len(b) == 0 {
		return b
	}
	for drop := 0; drop < 3 && len(b) > 0; drop++ {
		r, size := utf8.DecodeLastRune(b)
		if r != utf8.RuneError || size != 1 {
			break
		}
		last := b[len(b)-1]
		if last < 0x80 {
			break
		}
		b = b[:len(b)-1]
		if last >= 0xc0 {
			break
		}
	}
	return b
}

func prepareOversizedPrefix(prefix []byte, total int) *preparedOversizedPrefix {
	prefix = trimIncompleteUTF8Tail(prefix, total)
	p := &preparedOversizedPrefix{
		raw:        prefix,
		total:      total,
		amqpFrames: stripAMQP091Heartbeats(parseLeadingAMQP091Frames(prefix)),
		isUTF8:     utf8.Valid(prefix),
		isText:     isUTF8TextPayload(prefix),
		binObj:     detectBinaryObjectMagic(prefix),
	}
	if op, ok := parseCassandraPrefixOpcode(prefix); ok {
		p.cassOp, p.isCass = op, true
	}
	if op, ok := parseLDAPBERRequestOp(prefix); ok {
		p.ldapOp, p.isLDAP = op, true
	}
	if p.isText {
		p.trim = bytes.TrimSpace(prefix)
		p.looksJSON = len(p.trim) > 0 && (p.trim[0] == '{' || p.trim[0] == '[')
		if len(p.trim) > 0 && p.trim[0] == '{' {
			p.jsonScalar, p.jsonOK = parseLeadingJSONScalars(p.trim)
		}
	}
	return p
}

func (p *preparedOversizedPrefix) getLines() []textLinePart {
	if !p.linesDone {
		p.linesDone = true
		p.lines = splitLinesPreserveEOL(string(p.raw))
		if p.total > len(p.raw) && len(p.lines) > 0 {
			p.lines = p.lines[:len(p.lines)-1]
		}
	}
	return p.lines
}

func parseCassandraPrefixOpcode(prefix []byte) (byte, bool) {
	if len(prefix) < 9 {
		return 0, false
	}
	if inner, ok := unwrapCassandraV5Frames(prefix); ok {
		prefix = inner
	}
	ver := prefix[0]
	if ver < 0x03 || ver > 0x05 || prefix[1]&^0x0f != 0 {
		return 0, false
	}
	op := prefix[4]
	switch op {
	case 0x01, 0x05, 0x07, 0x09, 0x0a, 0x0b, 0x0d, 0x0f:
		return op, true
	default:
		return 0, false
	}
}

// matchOversizedPayloads compares bounded prefixes of payloads exceeding
// maxGenericDynamicValBytes. Any proven closed-list difference found BEFORE
// the limit refuses; otherwise returns verdictUnclear naming
// "size_limit_exceeded".
func matchOversizedPayloads(sess *dynamicMatchSession, recPrefix, livePrefix []byte, recTotal, liveTotal int) genericMatchVerdict {
	return matchOversizedPayloadsWithLive(sess, recPrefix, recTotal, prepareOversizedPrefix(livePrefix, liveTotal))
}

func matchOversizedPayloadsWithLive(sess *dynamicMatchSession, recPrefix []byte, recTotal int, livePrep *preparedOversizedPrefix) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	// Check leading complete AMQP 0-9-1 frames inside the prefix (refuse
	// AMQP vs non-AMQP; strip heartbeats; ignore channel number).
	rFrames := stripAMQP091Heartbeats(parseLeadingAMQP091Frames(recPrefix))
	lFrames := livePrep.amqpFrames
	if (len(rFrames) > 0) != (len(lFrames) > 0) {
		return refuseGeneric(reasonCommand, "amqp_frame_type")
	}
	if len(rFrames) > 0 && len(lFrames) > 0 {
		n := min(len(rFrames), len(lFrames))
		for i := 0; i < n; i++ {
			rf, lf := rFrames[i], lFrames[i]
			if rf.frameType != lf.frameType {
				return refuseGeneric(reasonCommand, "amqp_frame_type")
			}
			switch rf.frameType {
			case 1:
				if v := matchAMQP091Method(sess, rf.payload, lf.payload); v.isRefused() {
					return v
				}
			case 2:
				if len(rf.payload) >= 14 && len(lf.payload) >= 14 {
					rClass := binary.BigEndian.Uint16(rf.payload[0:2])
					lClass := binary.BigEndian.Uint16(lf.payload[0:2])
					if rClass != lClass {
						return refuseGeneric(reasonCommand, "amqp_content_class")
					}
					if rClass == 60 {
						if v := matchAMQP091BasicProperties(sess, rf.payload[12:], lf.payload[12:]); v.isRefused() {
							return v
						}
					}
				}
			}
		}
		return sess.markUnclear("payload", "size_limit_exceeded")
	}

	recPrefix = trimIncompleteUTF8Tail(recPrefix, recTotal)
	rIsText := isUTF8TextPayload(recPrefix)
	lIsText := livePrep.isText
	// Refuse text vs binary on oversized payloads (unless both carry the
	// same binary container magic such as an ASCII vs binary-stream PDF).
	rObj := detectBinaryObjectMagic(recPrefix)
	if rIsText != lIsText {
		if rObj >= 0 && rObj == livePrep.binObj {
			return sess.markUnclear("payload", "size_limit_exceeded")
		}
		return refuseGeneric(reasonCommand, "text_vs_binary")
	}
	if rIsText && lIsText {
		rTrim := bytes.TrimSpace(recPrefix)
		rLooksJSON := len(rTrim) > 0 && (rTrim[0] == '{' || rTrim[0] == '[')
		if rLooksJSON != livePrep.looksJSON {
			return refuseGeneric(reasonKeyMismatch, "payload")
		}
		if len(rTrim) > 0 && rTrim[0] == '{' && len(livePrep.trim) > 0 && livePrep.trim[0] == '{' {
			rScalars, rOK := parseLeadingJSONScalars(rTrim)
			if rOK && livePrep.jsonOK {
				keys := make([]string, 0, len(rScalars))
				for k := range rScalars {
					if _, exists := livePrep.jsonScalar[k]; exists {
						keys = append(keys, k)
					}
				}
				slices.Sort(keys)
				for _, k := range keys {
					if v := matchJSONNodes(sess, k, rScalars[k], livePrep.jsonScalar[k], 0); v.isRefused() {
						return v
					}
					if sess.aborted {
						return genericMatchVerdict{}
					}
				}
			}
			return sess.markUnclear("payload", "size_limit_exceeded")
		}
		// Non-JSON UTF-8 text: compare complete leading lines inside the prefix.
		rLines := splitLinesPreserveEOL(string(recPrefix))
		if recTotal > len(recPrefix) && len(rLines) > 0 {
			rLines = rLines[:len(rLines)-1]
		}
		lLines := livePrep.getLines()
		nLines := min(len(rLines), len(lLines))
		if nLines > maxGenericDynamicLineCount {
			nLines = maxGenericDynamicLineCount
		}
		for i := 0; i < nLines; i++ {
			if rLines[i].body == lLines[i].body {
				continue
			}
			if v := matchStructuredLine(sess, rLines[i].body, lLines[i].body, i == 0); v.isRefused() {
				return v
			}
			if sess.aborted {
				return genericMatchVerdict{}
			}
		}
		return sess.markUnclear("payload", "size_limit_exceeded")
	}

	// Binary protocol/opcode mismatches refuse before returning size_limit_exceeded.
	if (rObj >= 0 || livePrep.binObj >= 0) && rObj != livePrep.binObj {
		return refuseGeneric(reasonCommand, "binary_object_type")
	}
	if rOp, rCass := parseCassandraPrefixOpcode(recPrefix); rCass || livePrep.isCass {
		if rCass && livePrep.isCass && rOp != livePrep.cassOp {
			return refuseGeneric(reasonCommand, "cassandra_opcode")
		}
	}
	if rLDAPOp, rLDAP := parseLDAPBERRequestOp(recPrefix); rLDAP || livePrep.isLDAP {
		if rLDAP != livePrep.isLDAP {
			return refuseGeneric(reasonCommand, "ldap_frame_type")
		}
		if rLDAPOp != livePrep.ldapOp {
			return refuseGeneric(reasonCommand, "ldap_opcode")
		}
	}
	// Memcached binary protocol opcode mismatch (magic 0x80).
	if len(recPrefix) >= 24 && len(livePrep.raw) >= 24 && recPrefix[0] == 0x80 && livePrep.raw[0] == 0x80 && recPrefix[1] != livePrep.raw[1] {
		return refuseGeneric(reasonCommand, "memcached_opcode")
	}
	// TDS / SQL Server packet type byte mismatch when both are valid TDS headers
	// (packet types 0x01 SQLBatch, 0x03 RPC, 0x07 BulkLoad, 0x0e TransMgr, 0x12 PreLogin).
	if len(recPrefix) >= 8 && len(livePrep.raw) >= 8 {
		rTdsLen := int(binary.BigEndian.Uint16(recPrefix[2:4]))
		lTdsLen := int(binary.BigEndian.Uint16(livePrep.raw[2:4]))
		isTDSType := func(b byte) bool {
			return b == 0x01 || b == 0x03 || b == 0x07 || b == 0x0e || b == 0x10 || b == 0x12
		}
		if isTDSType(recPrefix[0]) && isTDSType(livePrep.raw[0]) &&
			rTdsLen >= 8 && rTdsLen <= 32768 && lTdsLen >= 8 && lTdsLen <= 32768 &&
			recPrefix[0] != livePrep.raw[0] && (recPrefix[1]&^0x0f) == 0 && (livePrep.raw[1]&^0x0f) == 0 {
			return refuseGeneric(reasonCommand, "binary_opcode")
		}
	}
	return sess.markUnclear("payload", "size_limit_exceeded")
}

// judgeMockRefusedByClosedList is the last-door judge wrapper: runs
// (mock, reqBuff) through judgeGenericPair (obeying the closed refusal list)
// ctx and work limits) and returns true ONLY when the closed list gives a
// refusal reason against that recording.
func judgeMockRefusedByClosedList(ctx context.Context, mockDb integrations.MockMemDb, mock *models.Mock, ownMocks []*models.Mock, reqBuff [][]byte, baseOpts dynamicval.Options) bool {
	if mock == nil || len(mock.Spec.GenericRequests) == 0 || len(reqBuff) == 0 {
		return true
	}
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if integrations.MockReplaySession(mockDb) && integrations.ExactServing(mockDb) {
		return true
	}
	echo, echoEpoch, scopeKey, hasScope := getGenericDynamicEcho(mockDb)
	opts := baseOpts
	opts.RecordedAt = mock.Spec.ReqTimestampMock
	total := totalBytes(reqBuff)
	var nc *util.NoiseChecker
	if genericMockHasRequestMask(mock) && len(mock.Noise) > 0 {
		nc = util.NewNoiseChecker(mock.Noise)
		if hasWholeMaskedBinaryPiece(mock.Spec.GenericRequests, nc) {
			return false
		}
		allNoisy := len(mock.Spec.GenericRequests) > 0
		for _, p := range mock.Spec.GenericRequests {
			if len(p.Message) != 1 || !nc.IsNoisy(p.Message[0].Data) {
				allNoisy = false
				break
			}
		}
		if allNoisy {
			return !newSentRequest(reqBuff).isRecordedMasked(mock.Spec.GenericRequests, nc)
		}
		if total <= maxGenericDynamicValBytes {
			liveBytes := joinChunksBounded(reqBuff, total)
			if recUnmasked, liveUnmasked, _, ok := stripMaskedPiecesForDynamicVal(mock, reqBuff, liveBytes); ok {
				return judgeGenericPairWithScopeAndDB(ctx, mockDb, mock, ownMocks, recUnmasked, liveUnmasked, opts, echo, echoEpoch, scopeKey, hasScope, nc).isRefused()
			}
			if newSentRequest(reqBuff).isRecordedMasked(mock.Spec.GenericRequests, nc) {
				return false
			}
		}
	}
	if total > maxGenericDynamicValBytes || recordedPayloadsExceedsLimit(mock.Spec.GenericRequests, maxGenericDynamicValBytes) {
		recPrefix, recTotal, decOK := recordedPayloadsPrefix(mock.Spec.GenericRequests, oversizedPrefixBytes)
		if !decOK {
			return true
		}
		livePrefix := joinChunksPrefix(reqBuff, oversizedPrefixBytes)
		sess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
		return matchOversizedPayloads(sess, recPrefix, livePrefix, recTotal, total).isRefused()
	}
	recRaw, ok := recordedPayloadsBytes(mock.Spec.GenericRequests, maxGenericDynamicValBytes)
	if !ok {
		return true
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	return judgeGenericPairWithScopeAndDB(ctx, mockDb, mock, ownMocks, recRaw, liveRaw, opts, echo, echoEpoch, scopeKey, hasScope, nc).isRefused()
}

// judgeGenericPair judges a recorded/live raw byte pair through the closed-list
// generic verdict engine. Returns verdictSame, verdictAppMade, verdictUnclear,
// or verdictDifferent(reason, place).
func judgeGenericPair(ctx context.Context, recRaw, liveRaw []byte, opts dynamicval.Options) genericMatchVerdict {
	return judgeGenericPairWithScopeAndDB(ctx, nil, nil, nil, recRaw, liveRaw, opts, nil, 0, genericDynamicScopeKey{}, false, nil)
}

func judgeGenericPairWithScopeAndDB(ctx context.Context, db integrations.MockMemDb, candMock *models.Mock, ownMocks []*models.Mock, recRaw, liveRaw []byte, opts dynamicval.Options, echo *genericDynamicEchoState, echoEpoch uint64, scopeKey genericDynamicScopeKey, hasScope bool, nc *util.NoiseChecker) genericMatchVerdict {
	if ctx != nil && ctx.Err() != nil {
		return genericMatchVerdict{}
	}
	if bytes.Equal(recRaw, liveRaw) {
		return sameVerdict()
	}
	if len(recRaw) > maxGenericDynamicValBytes || len(liveRaw) > maxGenericDynamicValBytes {
		rp := recRaw
		if len(rp) > oversizedPrefixBytes {
			rp = rp[:oversizedPrefixBytes]
		}
		lp := liveRaw
		if len(lp) > oversizedPrefixBytes {
			lp = lp[:oversizedPrefixBytes]
		}
		sess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
		return matchOversizedPayloads(sess, rp, lp, len(recRaw), len(liveRaw))
	}
	recPrep := prepareGenericPayload(recRaw, false)
	livePrep := getOrPrepareLivePayload(ctx, liveRaw)
	var writeLookup func(fieldName, liveVal string, opts dynamicval.Options) bool
	if db != nil && livePrep != nil {
		writeLookup = newGenericWriteRandomCodeLookup(db, nil, echo, echoEpoch, livePrep)
	}
	var tdsReadAllow func(recVal, liveVal string, isGUID bool) bool
	if livePrep != nil && len(livePrep.raw) >= 8 && (livePrep.raw[0] == 0x01 || livePrep.raw[0] == 0x03) {
		tdsReadAllow = newTDSReadUnboundIDChecker(db, candMock, ownMocks, echo, echoEpoch, scopeKey, hasScope, opts)
	}
	isPIIMasked := candMock != nil && candMock.Spec.Metadata["keployPII"] != ""
	piiFields := ""
	if isPIIMasked {
		piiFields = candMock.Spec.Metadata["keployPIIFields"]
	}
	var tdsHookRecLookup func(val string) bool
	if hasPayloadHook() && livePrep != nil && livePrep.isTDSPacket() {
		tdsHookRecLookup = newTDSHookRecordedLookup(ctx, db, ownMocks)
	}
	isOpenOwn := db != nil && candMock != nil && !integrations.IsOutsideTest(db) && !integrations.OutsideTestView(db) && isGenericOpenTestOwnedMock(db, candMock)
	var learnedMarks map[string][]string
	if candMock != nil && len(candMock.Spec.ReqBodyNoise) > 0 {
		learnedMarks = genericLearnedMarksOf(candMock)
	}
	res := matchGenericDynamicPreparedWithLookupsModePIIHookOpenOwn(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, true, nc, writeLookup, tdsReadAllow, isPIIMasked, piiFields, tdsHookRecLookup, nil, false, isOpenOwn, learnedMarks)
	return res.verdict
}

func recordedPayloadsBytes(recorded []models.Payload, limit int) ([]byte, bool) {
	var out []byte
	for _, p := range recorded {
		if len(p.Message) != 1 {
			return nil, false
		}
		msg := p.Message[0]
		switch msg.Type {
		case models.String:
			if len(out)+len(msg.Data) > limit {
				return nil, false
			}
			out = append(out, msg.Data...)
		case binaryPayload:
			if exceedsBase64DecodedLimit(msg.Data, limit-len(out)) {
				return nil, false
			}
			dec, err := util.DecodeBase64(msg.Data)
			if err != nil || len(out)+len(dec) > limit {
				return nil, false
			}
			out = append(out, dec...)
		default:
			return nil, false
		}
	}
	return out, true
}

// exceedsBase64DecodedLimit reports whether base64-encoded data would decode to
// more than remain bytes without allocating or decoding large binary mocks.
func exceedsBase64DecodedLimit(data string, remain int) bool {
	if remain < 0 {
		return true
	}
	maxEnc := ((remain / 3) + 1) * 4
	if len(data) <= maxEnc {
		return false
	}
	if !strings.ContainsAny(data, " \t\r\n") {
		return true
	}
	nonWS := 0
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case ' ', '\t', '\r', '\n':
			continue
		}
		nonWS++
		if nonWS > maxEnc {
			return true
		}
	}
	return false
}

type dynamicMatchResult struct {
	matched                   bool
	aborted                   bool
	verdict                   genericMatchVerdict
	bindings                  []genericDynamicBinding
	usedDyn                   bool
	usedExistingBinding       bool
	echoConflict              bool
	usedArrayReorder          bool
	usedUnorderedList         bool
	usedDynamicKeyRename      bool
	nonDateAppMadeInt         bool
	nonTimestampAppMadeInt    bool
	nonDateAppMadeStrHashes   []uint64
	nonDateAppMadeOverflow    bool
	unclearLeafHashes         []uint64
	unclearLeafOverflow       bool
	mostlyDiffLeafHashes      []uint64
	mostlyDiffLeafOverflow    bool
	isJSON                    bool
	anyUnclear                bool
	softDateUnclear           bool
	softBoltBookmarks         bool
	softCHClientMeta          bool
	exactLiteral              bool
	unclearCount              int
	maskedInlineCount         int
	echoAppMadeCount          int
	dynCount                  int
	mostlyDiffTextCount       int
	sameTemplateDiffDateCount int
	sameDistDateCount         int
	missedSameClockDist       bool
	dateZoneRank              uint8
	diffBareDateCount         int
	inboundKnownDateCount     int
	missedInboundDate         bool
	equalLeafCount            int
	unclearField              string
	unclearReason             string
	opaqueBinaryDiff          bool
	provenWrite               bool
	usedUnnamedPlainNumber    bool
	bareReceiptWriteRefused   bool
	unclearRecTokens          []string
	unclearLiveTokens         []string
	cassExecDiff              bool
	framedTextDiff            bool
	hookValueMatched          bool
	hookValueMismatched       bool
	openOwnUnclearDiffs       []genericOpenOwnDiff
}

type genericOpenOwnDiff struct {
	field   string
	recVal  string
	liveVal string
}

type dynamicMatchSession struct {
	ctx                       context.Context
	opts                      dynamicval.Options
	hookValueMatched          bool
	hookValueMismatched       bool
	echo                      *genericDynamicEchoState
	scopeKey                  genericDynamicScopeKey
	hasScope                  bool
	local                     map[string]string
	localRev                  map[string]string
	bindings                  []genericDynamicBinding
	usedDyn                   bool
	usedExistingBinding       bool
	echoConflict              bool
	aborted                   bool
	dynCount                  int
	anyUnclear                bool
	softDateUnclear           bool
	softBoltBookmarks         bool
	softCHClientMeta          bool
	unclearCount              int
	maskedInlineCount         int
	echoAppMadeCount          int
	mostlyDiffTextCount       int
	sameTemplateDiffDateCount int
	sameDistDateCount         int
	missedSameClockDist       bool
	dateZoneRank              uint8
	diffBareDateCount         int
	inboundKnownDateCount     int
	missedInboundDate         bool
	equalLeafCount            int
	usedArrayReorder          bool
	usedUnorderedList         bool
	usedDynamicKeyRename      bool
	nonDateAppMadeInt         bool
	nonTimestampAppMadeInt    bool
	nonDateAppMadeStrHashes   []uint64
	nonDateAppMadeOverflow    bool
	unclearLeafHashes         []uint64
	unclearLeafOverflow       bool
	mostlyDiffLeafHashes      []uint64
	mostlyDiffLeafOverflow    bool
	allowUnorderedArrays      bool
	unclearField              string
	unclearReason             string
	opaqueBinaryDiff          bool
	provenWrite               bool
	usedUnnamedPlainNumber    bool
	bareReceiptWriteRefused   bool
	unclearRecTokens          []string
	unclearLiveTokens         []string
	cassExecDiff              bool
	framedTextDiff            bool
	budget                    *int
	embeddedJSONDepth         int
	inJSONArray               bool
	noiseChecker              *util.NoiseChecker
	strictWriteCommand        bool
	tdsReadCommand            bool
	isPIIMaskedMock           bool
	piiMaskedFields           string
	hookRecordedLookup        func(val string) bool
	tdsRecConnID              string
	tdsEcho                   *genericDynamicEchoState
	tdsAllowUnboundReadID     func(recVal, liveVal string, isGUID bool) bool
	appMadeInfo               *genericShapeAppMadeInfo
	writeRandomCodeLookup     func(fieldName, liveVal string, opts dynamicval.Options) bool
	tableContext              string
	recCallDate               time.Time
	liveCallDate              time.Time
	hasCallDate               bool
	outsideRecording          bool
	inOpenTestOwn             bool
	learnedMarks              map[string][]string
	openOwnUnclearDiffs       []genericOpenOwnDiff
}

func (s *dynamicMatchSession) isLearnedMarkedField(fieldName, recVal string) bool {
	if s == nil || len(s.learnedMarks) == 0 {
		return false
	}
	checkName := func(name string) bool {
		if name == "" {
			return false
		}
		if _, ok := s.learnedMarks[name]; ok {
			return true
		}
		if _, ok := s.learnedMarks["body."+name]; ok {
			return true
		}
		if _, ok := s.learnedMarks["kv."+name]; ok {
			return true
		}
		if _, ok := s.learnedMarks["tds.param."+name]; ok {
			return true
		}
		if _, ok := s.learnedMarks["tds.param.@"+name]; ok {
			return true
		}
		if dot := strings.LastIndexByte(name, '.'); dot >= 0 && dot+1 < len(name) {
			if _, ok := s.learnedMarks[name[dot+1:]]; ok {
				return true
			}
		}
		return false
	}
	if fieldName != "" {
		if checkName(fieldName) {
			return true
		}
		if lf := strings.ToLower(fieldName); lf != fieldName && checkName(lf) {
			return true
		}
	}
	if recVal != "" {
		for _, vals := range s.learnedMarks {
			for _, v := range vals {
				if v != "" && v == recVal {
					return true
				}
			}
		}
	}
	return false
}

func (s *dynamicMatchSession) noteOpenOwnUnclearDiff(fieldName, recVal, liveVal string) {
	if s == nil || !s.inOpenTestOwn || recVal == liveVal || len(s.openOwnUnclearDiffs) >= 64 {
		return
	}
	s.openOwnUnclearDiffs = append(s.openOwnUnclearDiffs, genericOpenOwnDiff{
		field:   fieldName,
		recVal:  recVal,
		liveVal: liveVal,
	})
}

func normalizeGenericClockOpts(opts dynamicval.Options) dynamicval.Options {
	if !opts.RecordedAt.IsZero() && opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	return opts
}

func sameCrossZoneClock(fieldName, recVal, liveVal string, opts dynamicval.Options) bool {
	if opts.MockReplay || opts.RecordedAt.IsZero() || recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if isKnownDateForClockOrder(fieldName, liveVal, opts) || isKnownDateForClockOrder(fieldName, recVal, opts) {
		return false
	}
	if opts.IsKnownDate != nil && (opts.IsKnownDate(liveVal) || opts.IsKnownDate(recVal)) {
		return false
	}
	if opts.WasAnsweredBefore != nil && (opts.WasAnsweredBefore(liveVal, opts.RecordedAt) || opts.WasAnsweredBefore(recVal, opts.RecordedAt)) {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	if dynamicval.SameClockDistanceAcrossZones(recVal, opts.RecordedAt, liveVal, now) {
		return true
	}
	if fieldName != "" && len(recVal) <= 2 && len(liveVal) <= 2 && isAllASCIIDigits(recVal) && isAllASCIIDigits(liveVal) {
		if dynamicval.SameClockDistanceAcrossZones(fieldName+"="+recVal, opts.RecordedAt, fieldName+"="+liveVal, now) {
			return true
		}
	}
	return false
}

func genericOutsideToInsideClockMismatch(recPrep, livePrep *preparedGenericPayload, recAt, now time.Time, opts dynamicval.Options) bool {
	if recPrep == nil || livePrep == nil || recAt.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	rRaw := recPrep.raw
	lRaw := livePrep.raw
	if rPkt, okR := parseMQTTPublishPacket(stripMQTTPingReqEdges(rRaw)); okR {
		if lPkt, okL := parseMQTTPublishPacket(stripMQTTPingReqEdges(lRaw)); okL {
			if rPkt.topic != lPkt.topic && dynamicval.OutsideToInsideClockMismatchWithOptions(rPkt.topic, recAt, lPkt.topic, now, opts) {
				return true
			}
			if len(rPkt.payload) > 0 && len(lPkt.payload) > 0 && utf8.Valid(rPkt.payload) && utf8.Valid(lPkt.payload) {
				return dynamicval.OutsideToInsideClockMismatchWithOptions(string(rPkt.payload), recAt, string(lPkt.payload), now, opts)
			}
			return false
		}
	}
	if rStomp, okR := parseSTOMPSendFrame(rRaw); okR {
		if lStomp, okL := parseSTOMPSendFrame(lRaw); okL {
			if rStomp.destination != lStomp.destination && dynamicval.OutsideToInsideClockMismatchWithOptions(rStomp.destination, recAt, lStomp.destination, now, opts) {
				return true
			}
			if len(rStomp.body) > 0 && len(lStomp.body) > 0 && utf8.Valid(rStomp.body) && utf8.Valid(lStomp.body) {
				return dynamicval.OutsideToInsideClockMismatchWithOptions(string(rStomp.body), recAt, string(lStomp.body), now, opts)
			}
			return false
		}
	}
	if len(rRaw) > 0 && len(lRaw) > 0 && utf8.Valid(rRaw) && utf8.Valid(lRaw) {
		return dynamicval.OutsideToInsideClockMismatchWithOptions(string(rRaw), recAt, string(lRaw), now, opts)
	}
	return false
}

func newDynamicMatchSession(ctx context.Context, opts dynamicval.Options, echo *genericDynamicEchoState, scopeKey genericDynamicScopeKey, hasScope bool) *dynamicMatchSession {
	used := 0
	return &dynamicMatchSession{
		ctx:                  ctx,
		opts:                 normalizeGenericClockOpts(opts),
		echo:                 echo,
		scopeKey:             scopeKey,
		hasScope:             hasScope,
		allowUnorderedArrays: true,
		budget:               &used,
	}
}

func (s *dynamicMatchSession) clone() *dynamicMatchSession {
	return &dynamicMatchSession{
		ctx:                       s.ctx,
		opts:                      s.opts,
		echo:                      s.echo,
		scopeKey:                  s.scopeKey,
		hasScope:                  s.hasScope,
		local:                     cloneStringMap(s.local),
		localRev:                  cloneStringMap(s.localRev),
		bindings:                  append([]genericDynamicBinding(nil), s.bindings...),
		usedDyn:                   s.usedDyn,
		usedExistingBinding:       s.usedExistingBinding,
		echoConflict:              s.echoConflict,
		aborted:                   s.aborted,
		dynCount:                  s.dynCount,
		anyUnclear:                s.anyUnclear,
		softDateUnclear:           s.softDateUnclear,
		softBoltBookmarks:         s.softBoltBookmarks,
		softCHClientMeta:          s.softCHClientMeta,
		unclearCount:              s.unclearCount,
		maskedInlineCount:         s.maskedInlineCount,
		echoAppMadeCount:          s.echoAppMadeCount,
		mostlyDiffTextCount:       s.mostlyDiffTextCount,
		sameTemplateDiffDateCount: s.sameTemplateDiffDateCount,
		sameDistDateCount:         s.sameDistDateCount,
		missedSameClockDist:       s.missedSameClockDist,
		dateZoneRank:              s.dateZoneRank,
		diffBareDateCount:         s.diffBareDateCount,
		inboundKnownDateCount:     s.inboundKnownDateCount,
		missedInboundDate:         s.missedInboundDate,
		equalLeafCount:            s.equalLeafCount,
		usedArrayReorder:          s.usedArrayReorder,
		usedUnorderedList:         s.usedUnorderedList,
		usedDynamicKeyRename:      s.usedDynamicKeyRename,
		nonDateAppMadeInt:         s.nonDateAppMadeInt,
		nonTimestampAppMadeInt:    s.nonTimestampAppMadeInt,
		nonDateAppMadeStrHashes:   append([]uint64(nil), s.nonDateAppMadeStrHashes...),
		nonDateAppMadeOverflow:    s.nonDateAppMadeOverflow,
		unclearLeafHashes:         append([]uint64(nil), s.unclearLeafHashes...),
		unclearLeafOverflow:       s.unclearLeafOverflow,
		mostlyDiffLeafHashes:      append([]uint64(nil), s.mostlyDiffLeafHashes...),
		mostlyDiffLeafOverflow:    s.mostlyDiffLeafOverflow,
		allowUnorderedArrays:      s.allowUnorderedArrays,
		unclearField:              s.unclearField,
		unclearReason:             s.unclearReason,
		opaqueBinaryDiff:          s.opaqueBinaryDiff,
		provenWrite:               s.provenWrite,
		usedUnnamedPlainNumber:    s.usedUnnamedPlainNumber,
		bareReceiptWriteRefused:   s.bareReceiptWriteRefused,
		unclearRecTokens:          append([]string(nil), s.unclearRecTokens...),
		unclearLiveTokens:         append([]string(nil), s.unclearLiveTokens...),
		cassExecDiff:              s.cassExecDiff,
		framedTextDiff:            s.framedTextDiff,
		budget:                    s.budget,
		embeddedJSONDepth:         s.embeddedJSONDepth,
		inJSONArray:               s.inJSONArray,
		noiseChecker:              s.noiseChecker,
		strictWriteCommand:        s.strictWriteCommand,
		tdsReadCommand:            s.tdsReadCommand,
		tdsRecConnID:              s.tdsRecConnID,
		tdsEcho:                   s.tdsEcho,
		tdsAllowUnboundReadID:     s.tdsAllowUnboundReadID,
		appMadeInfo:               s.appMadeInfo,
		writeRandomCodeLookup:     s.writeRandomCodeLookup,
		tableContext:              s.tableContext,
		recCallDate:               s.recCallDate,
		liveCallDate:              s.liveCallDate,
		hasCallDate:               s.hasCallDate,
		outsideRecording:          s.outsideRecording,
	}
}

// extractGenericWriteTableContext extracts a leading table/collection token
// from a plain-text write command (e.g. "shedlock" from
// "WRITE shedlock job1 lock_until=... locked_at=... locked_by=...") so
// bare-receipt admission receives table-qualified column names.
func extractGenericWriteTableContext(raw []byte) string {
	line := strings.TrimSpace(string(raw))
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = strings.TrimSpace(line[:nl])
	}
	f := strings.Fields(line)
	if len(f) < 3 {
		return ""
	}
	switch strings.ToUpper(f[0]) {
	case "WRITE", "UPDATE", "INSERT", "PUT", "UPSERT", "RENEW", "LOCK", "SET", "ACQUIRE":
	default:
		return ""
	}
	idx := 1
	if strings.EqualFold(f[0], "INSERT") && strings.EqualFold(f[1], "INTO") {
		if len(f) < 4 {
			return ""
		}
		idx = 2
	}
	tbl := strings.Trim(f[idx], "\"'`[]")
	if tbl == "" || len(tbl) > 64 || strings.ContainsAny(tbl, "=(),; ") {
		return ""
	}
	return strings.ToLower(tbl)
}

func (s *dynamicMatchSession) adopt(other *dynamicMatchSession) {
	s.local = other.local
	s.localRev = other.localRev
	s.bindings = other.bindings
	s.usedDyn = other.usedDyn
	s.usedExistingBinding = other.usedExistingBinding
	s.echoConflict = other.echoConflict
	s.aborted = s.aborted || other.aborted
	s.dynCount = other.dynCount
	s.anyUnclear = other.anyUnclear
	s.softDateUnclear = other.softDateUnclear
	s.softBoltBookmarks = other.softBoltBookmarks
	s.softCHClientMeta = other.softCHClientMeta
	s.unclearCount = other.unclearCount
	s.maskedInlineCount = other.maskedInlineCount
	s.echoAppMadeCount = other.echoAppMadeCount
	s.mostlyDiffTextCount = other.mostlyDiffTextCount
	s.sameTemplateDiffDateCount = other.sameTemplateDiffDateCount
	s.sameDistDateCount = other.sameDistDateCount
	s.missedSameClockDist = other.missedSameClockDist
	s.dateZoneRank = other.dateZoneRank
	s.diffBareDateCount = other.diffBareDateCount
	s.inboundKnownDateCount = other.inboundKnownDateCount
	s.missedInboundDate = other.missedInboundDate
	s.equalLeafCount = other.equalLeafCount
	s.usedArrayReorder = other.usedArrayReorder
	s.usedUnorderedList = other.usedUnorderedList
	s.usedDynamicKeyRename = other.usedDynamicKeyRename
	s.nonDateAppMadeInt = other.nonDateAppMadeInt
	s.nonTimestampAppMadeInt = other.nonTimestampAppMadeInt
	s.nonDateAppMadeStrHashes = other.nonDateAppMadeStrHashes
	s.nonDateAppMadeOverflow = other.nonDateAppMadeOverflow
	s.unclearLeafHashes = other.unclearLeafHashes
	s.unclearLeafOverflow = other.unclearLeafOverflow
	s.mostlyDiffLeafHashes = other.mostlyDiffLeafHashes
	s.mostlyDiffLeafOverflow = other.mostlyDiffLeafOverflow
	s.unclearField = other.unclearField
	s.unclearReason = other.unclearReason
	s.opaqueBinaryDiff = other.opaqueBinaryDiff
	s.usedUnnamedPlainNumber = other.usedUnnamedPlainNumber
	s.bareReceiptWriteRefused = other.bareReceiptWriteRefused
	s.unclearRecTokens = other.unclearRecTokens
	s.unclearLiveTokens = other.unclearLiveTokens
	s.cassExecDiff = other.cassExecDiff
	s.framedTextDiff = other.framedTextDiff
}

func (s *dynamicMatchSession) canceled() bool {
	if s.aborted {
		return true
	}
	if s.ctx != nil && s.ctx.Err() != nil {
		s.aborted = true
		return true
	}
	return false
}

func (s *dynamicMatchSession) budgetExceeded() bool {
	return s.budget != nil && *s.budget > maxGenericDynamicJSONNodes
}

func (s *dynamicMatchSession) consumeNode() bool {
	if s.budget == nil {
		n := 1
		s.budget = &n
		return true
	}
	*s.budget++
	return *s.budget <= maxGenericDynamicJSONNodes
}

func (s *dynamicMatchSession) noteNonDateAppMade(liveVal string) {
	if liveVal == "" || s.nonDateAppMadeOverflow {
		return
	}
	if len(s.nonDateAppMadeStrHashes) >= 16 {
		s.nonDateAppMadeOverflow = true
		return
	}
	s.nonDateAppMadeStrHashes = append(s.nonDateAppMadeStrHashes, hashLeafString64(liveVal))
}

func (s *dynamicMatchSession) noteClockDateZoneRank(recVal, liveVal string) {
	if r := dynamicval.ClockDateZoneRank(recVal, liveVal, s.opts); r > s.dateZoneRank {
		s.dateZoneRank = r
	}
}

const (
	genericReasonMostlyDifferentText   = "mostly different text"
	genericReasonSameTemplateDiffDates = "same template with different embedded dates"
)

func parseGenericTimestampForClockDist(s string) (time.Time, bool) {
	n := len(s)
	if n < 10 || n > 40 {
		return time.Time{}, false
	}
	if isAllASCIIDigits(s) {
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return time.Time{}, false
		}
		switch n {
		case 10:
			if v >= 946684800 && v <= 4102444800 {
				return time.Unix(v, 0).UTC(), true
			}
		case 13:
			if v >= 946684800000 && v <= 4102444800000 {
				return time.UnixMilli(v).UTC(), true
			}
		case 16:
			if v >= 946684800000000 && v <= 4102444800000000 {
				return time.UnixMicro(v).UTC(), true
			}
		}
		return time.Time{}, false
	}
	if n < 19 {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func isMidnightTimestamp(t time.Time) bool {
	return t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0
}

// sameExactClockDistance reports whether recVal and liveVal stand at the same
// distance from opts.RecordedAt and replay Now: within DefaultOffsetTolerance
// (10s) for non-midnight timestamps with time-of-day (distinguishing e.g. -1h
// from 0s while keeping <=10s polling jitter tied), and via
// dynamicval.SameClockDistance for calendar dates, periods, and midnight dates.
func sameExactClockDistance(recVal, liveVal string, opts dynamicval.Options) bool {
	if opts.MockReplay {
		return false
	}
	if !opts.RecordedAt.IsZero() {
		if rt, ok1 := parseGenericTimestampForClockDist(recVal); ok1 {
			if lt, ok2 := parseGenericTimestampForClockDist(liveVal); ok2 {
				if !isMidnightTimestamp(rt) || !isMidnightTimestamp(lt) {
					now := opts.Now
					if now.IsZero() {
						now = time.Now()
					}
					diff := lt.Sub(now) - rt.Sub(opts.RecordedAt)
					if diff < 0 {
						diff = -diff
					}
					if diff <= dynamicval.DefaultOffsetTolerance {
						return true
					}
					return sameCrossZoneClock(opts.FieldName, recVal, liveVal, opts)
				}
			}
		}
	}
	if dynamicval.SameClockDistance(recVal, liveVal, opts) {
		return true
	}
	return sameCrossZoneClock(opts.FieldName, recVal, liveVal, opts)
}

func (s *dynamicMatchSession) markUnclearLeaf(field, reason, liveVal string) genericMatchVerdict {
	v := s.markUnclearCore(field, reason)
	if liveVal == "" || s.unclearLeafOverflow {
		s.unclearLeafOverflow = true
		if reason == genericReasonMostlyDifferentText {
			s.mostlyDiffLeafOverflow = true
		}
		return v
	}
	h := hashLeafString64(liveVal)
	if len(s.unclearLeafHashes) >= 16 {
		s.unclearLeafOverflow = true
	} else {
		s.unclearLeafHashes = append(s.unclearLeafHashes, h)
	}
	if reason == genericReasonMostlyDifferentText {
		if s.mostlyDiffLeafOverflow || len(s.mostlyDiffLeafHashes) >= 16 {
			s.mostlyDiffLeafOverflow = true
		} else {
			s.mostlyDiffLeafHashes = append(s.mostlyDiffLeafHashes, h)
		}
	}
	return v
}

func (s *dynamicMatchSession) markUnclear(field, reason string) genericMatchVerdict {
	s.unclearLeafOverflow = true
	if reason == genericReasonMostlyDifferentText {
		s.mostlyDiffLeafOverflow = true
	}
	return s.markUnclearCore(field, reason)
}

func (s *dynamicMatchSession) markUnclearCore(field, reason string) genericMatchVerdict {
	if s.opts.MockReplay {
		if field == "" {
			field = "payload"
		}
		return refuseGeneric(reasonDynamicVal, field)
	}
	s.usedDyn = true
	s.anyUnclear = true
	s.unclearCount++
	switch reason {
	case "binary_frame_diff":
		s.opaqueBinaryDiff = true
		s.bareReceiptWriteRefused = true
	case "binary_framed_text":
		s.framedTextDiff = true
		s.bareReceiptWriteRefused = true
	case "token_count_unclear", "unnamed_number_unclear", "token_limit_exceeded",
		"depth_limit_exceeded", "work_limit_exceeded",
		"quote_mismatch_unclear", "binary_object_diff":
		s.bareReceiptWriteRefused = true
	case genericReasonMostlyDifferentText:
		s.mostlyDiffTextCount++
	case genericReasonSameTemplateDiffDates:
		s.sameTemplateDiffDateCount++
	}
	if s.unclearReason == "" {
		if field == "" {
			field = "payload"
		}
		if reason == "" {
			reason = "unclear_changing_value"
		}
		s.unclearField = field
		s.unclearReason = reason
	}
	return unclearVerdict(field)
}

func (s *dynamicMatchSession) bindLocal(recVal, liveVal string, persist bool) {
	if s.local == nil {
		s.local = make(map[string]string, 4)
		s.localRev = make(map[string]string, 4)
	}
	s.local[recVal] = liveVal
	s.localRev[liveVal] = recVal
	if persist {
		s.bindings = append(s.bindings, genericDynamicBinding{rec: recVal, live: liveVal})
	}
}

type bindingCheckStatus uint8

const (
	bindingNone bindingCheckStatus = iota
	bindingMatched
	bindingConflict
)

func (s *dynamicMatchSession) checkExistingBinding(recVal, liveVal string) bindingCheckStatus {
	if prev, exists := s.local[recVal]; exists {
		if prev == liveVal {
			s.usedDyn = true
			s.dynCount++
			return bindingMatched
		}
		return bindingConflict
	}
	if prevRec, exists := s.localRev[liveVal]; exists && prevRec != recVal {
		return bindingConflict
	}
	if prev, exists := s.echo.lookup(s.scopeKey, s.hasScope, recVal); exists {
		if prev == liveVal {
			if s.local != nil {
				s.local[recVal] = liveVal
				s.localRev[liveVal] = recVal
			}
			s.usedDyn = true
			s.usedExistingBinding = true
			s.dynCount++
			return bindingMatched
		}
		return bindingConflict
	}
	if prevRec, exists := s.echo.lookupReverse(s.scopeKey, s.hasScope, liveVal); exists && prevRec != recVal {
		return bindingConflict
	}
	return bindingNone
}

// tryProvenDynamicValue attempts a strictly proven VerdictAppMinted match
// (never returning a refusal and never marking unclear) for probe paths that
// will fall back to structural or full dynamicval matching if false.
func (s *dynamicMatchSession) tryProvenDynamicValue(fieldName, recVal, liveVal string) bool {
	if recVal == liveVal {
		return true
	}
	if recVal == "" || liveVal == "" {
		return false
	}
	switch s.checkExistingBinding(recVal, liveVal) {
	case bindingMatched:
		return true
	case bindingConflict:
		return false
	}
	verdict, kind, _ := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, s.opts)
	if verdict != dynamicval.VerdictAppMinted {
		return false
	}
	if s.tdsReadCommand && isTDSReadUUIDPair(kind, recVal, liveVal) && !s.allowTDSReadUnboundUUIDForField(fieldName, recVal, liveVal, false) {
		return false
	}
	s.noteBareReceiptScalarDiff(fieldName, recVal, liveVal)
	s.usedDyn = true
	s.dynCount++
	if kind == dynamicval.KindTimestamp {
		s.noteClockDateZoneRank(recVal, liveVal)
		if sameExactClockDistance(recVal, liveVal, s.opts) {
			s.sameDistDateCount++
		} else {
			s.missedSameClockDist = true
		}
		if isBareCalendarDate(liveVal) {
			s.diffBareDateCount++
		}
		if isAllASCIIDigits(liveVal) {
			s.nonDateAppMadeInt = true
		}
		if isKnownDateForClockOrder(fieldName, liveVal, s.opts) {
			s.missedInboundDate = true
		}
	} else if kind != dynamicval.KindMeasured {
		s.bindLocal(recVal, liveVal, true)
		s.noteNonDateAppMade(liveVal)
		if isAllASCIIDigits(liveVal) {
			s.nonDateAppMadeInt = true
			s.nonTimestampAppMadeInt = true
		}
	}
	s.noteBareReceiptScalarDiff(fieldName, recVal, liveVal)
	return true
}

func isSameCalendarDayUTC(recAt, now time.Time) bool {
	if recAt.IsZero() {
		return true
	}
	if now.IsZero() {
		now = time.Now()
	}
	sameDay := func(a, b time.Time) bool {
		return a.Year() == b.Year() && a.Month() == b.Month() && a.Day() == b.Day()
	}
	if sameDay(recAt.UTC(), now.UTC()) {
		return true
	}
	if loc := now.Location(); loc != nil && loc != time.UTC && sameDay(recAt.In(loc), now.In(loc)) {
		return true
	}
	if loc := recAt.Location(); loc != nil && loc != time.UTC && sameDay(recAt.In(loc), now.In(loc)) {
		return true
	}
	return false
}

func isKnownDateForClockOrder(fieldName, val string, opts dynamicval.Options) bool {
	if opts.IsKnownValue != nil && opts.IsKnownValue(val) {
		return true
	}
	if opts.IsInboundFieldValue != nil && opts.IsInboundFieldValue(fieldName, val) {
		return true
	}
	// Version 3 Step 2: compare timestamps as an INSTANT across common
	// RFC3339 / SQL spellings when checking the open test's inbound request.
	if opts.IsKnownValue != nil && len(val) >= 19 {
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02 15:04:05Z07:00",
			"2006-01-02 15:04:05-07",
			"2006-01-02 15:04:05+00",
			"2006-01-02 15:04:05",
		} {
			if t, err := time.Parse(layout, val); err == nil {
				u := t.UTC()
				if opts.IsKnownValue(u.Format(time.RFC3339)) ||
					opts.IsKnownValue(u.Format(time.RFC3339Nano)) ||
					opts.IsKnownValue(u.Format("2006-01-02 15:04:05+00")) ||
					opts.IsKnownValue(u.Format("2006-01-02 15:04:05Z07:00")) {
					return true
				}
				break
			}
		}
	}
	return false
}

func isBareCalendarDate(s string) bool {
	n := len(s)
	if n != 7 && n != 8 && n != 10 {
		return false
	}
	return isDateOrTimeLeaf(s)
}

func isDateOrTimeLeaf(s string) bool {
	n := len(s)
	if n < 7 || n > 40 {
		return false
	}
	// ISO date / datetime: YYYY-MM-DD, YYYY/MM/DD, YYYY.MM.DD, YYYY-MM-DDTHH:MM...
	if n >= 10 &&
		s[0] >= '1' && s[0] <= '2' &&
		s[1] >= '0' && s[1] <= '9' &&
		s[2] >= '0' && s[2] <= '9' &&
		s[3] >= '0' && s[3] <= '9' &&
		(s[4] == '-' || s[4] == '/' || s[4] == '.') &&
		s[7] == s[4] &&
		s[5] >= '0' && s[5] <= '1' && s[6] >= '0' && s[6] <= '9' &&
		s[8] >= '0' && s[8] <= '3' && s[9] >= '0' && s[9] <= '9' {
		return true
	}
	// Compact YYYYMMDD (8 digits starting with 19..21).
	if n == 8 && ((s[0] == '2' && s[1] == '0') || (s[0] == '1' && s[1] == '9')) {
		allD := true
		for i := 2; i < 8; i++ {
			if s[i] < '0' || s[i] > '9' {
				allD = false
				break
			}
		}
		if allD {
			return true
		}
	}
	// US/EU slash or dash date: MM/DD/YYYY or DD/MM/YYYY.
	if n == 10 && (s[2] == '/' || s[2] == '-') && s[5] == s[2] &&
		s[6] >= '1' && s[6] <= '2' && s[7] >= '0' && s[7] <= '9' &&
		s[8] >= '0' && s[8] <= '9' && s[9] >= '0' && s[9] <= '9' {
		return true
	}
	// Calendar month YYYY-MM.
	if n == 7 && (s[4] == '-' || s[4] == '/') &&
		((s[0] == '2' && s[1] == '0') || (s[0] == '1' && s[1] == '9')) &&
		s[5] >= '0' && s[5] <= '1' && s[6] >= '0' && s[6] <= '9' {
		return true
	}
	return false
}

func reqBytesContainDateCandidate(raw []byte) bool {
	if len(raw) < 7 || len(raw) > maxGenericDynamicValBytes {
		return false
	}
	isDigit := func(b byte) bool { return b >= '0' && b <= '9' }
	for i := 0; i+6 < len(raw); i++ {
		c := raw[i]
		if (c == '2' && raw[i+1] == '0') || (c == '1' && raw[i+1] == '9') {
			if isDigit(raw[i+2]) && isDigit(raw[i+3]) {
				sep := raw[i+4]
				if (sep == '-' || sep == '/' || sep == '.') &&
					raw[i+5] >= '0' && raw[i+5] <= '1' && isDigit(raw[i+6]) {
					// YYYY-MM-DD / YYYY/MM/DD / YYYY.MM.DD
					if i+9 < len(raw) && raw[i+7] == sep &&
						raw[i+8] >= '0' && raw[i+8] <= '3' && isDigit(raw[i+9]) {
						return true
					}
					// Bounded YYYY-MM (not flanked by digits)
					if (i == 0 || !isDigit(raw[i-1])) && (i+7 == len(raw) || !isDigit(raw[i+7])) {
						mm := (raw[i+5]-'0')*10 + (raw[i+6] - '0')
						if mm >= 1 && mm <= 12 {
							return true
						}
					}
				}
				// Bounded compact YYYYMMDD (not flanked by digits)
				if i+7 < len(raw) && (i == 0 || !isDigit(raw[i-1])) && (i+8 == len(raw) || !isDigit(raw[i+8])) &&
					raw[i+4] >= '0' && raw[i+4] <= '1' && isDigit(raw[i+5]) &&
					raw[i+6] >= '0' && raw[i+6] <= '3' && isDigit(raw[i+7]) {
					mm := (raw[i+4]-'0')*10 + (raw[i+5] - '0')
					dd := (raw[i+6]-'0')*10 + (raw[i+7] - '0')
					if mm >= 1 && mm <= 12 && dd >= 1 && dd <= 31 {
						return true
					}
				}
			}
		}
		if i+9 < len(raw) && (raw[i+2] == '/' || raw[i+2] == '-') && raw[i+5] == raw[i+2] &&
			((raw[i+6] == '2' && raw[i+7] == '0') || (raw[i+6] == '1' && raw[i+7] == '9')) &&
			isDigit(raw[i+8]) && isDigit(raw[i+9]) {
			return true
		}
		// English month-name calendar forms (e.g. "Dec 23, 2026", "December 23, 2026",
		// "23 Dec 2026") handled by dynamicval.ParseExtraDateForm.
		if i+2 < len(raw) && isASCIIAlphaByte(c) && (i == 0 || !isASCIIAlphaByte(raw[i-1])) && hasMonthNamePrefixAt(raw, i) {
			lo := i - 16
			if lo < 0 {
				lo = 0
			}
			hi := i + 24
			if hi > len(raw) {
				hi = len(raw)
			}
			for j := lo; j+3 < hi; j++ {
				if ((raw[j] == '2' && raw[j+1] == '0') || (raw[j] == '1' && raw[j+1] == '9')) &&
					isDigit(raw[j+2]) && isDigit(raw[j+3]) &&
					(j == 0 || !isDigit(raw[j-1])) && (j+4 == len(raw) || !isDigit(raw[j+4])) {
					return true
				}
			}
		}
	}
	return false
}

func isASCIIAlphaByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func hasMonthNamePrefixAt(raw []byte, i int) bool {
	if i+2 >= len(raw) {
		return false
	}
	b0, b1, b2 := asciiLowerByte(raw[i]), asciiLowerByte(raw[i+1]), asciiLowerByte(raw[i+2])
	switch b0 {
	case 'j':
		return (b1 == 'a' && b2 == 'n') || (b1 == 'u' && (b2 == 'n' || b2 == 'l'))
	case 'f':
		return b1 == 'e' && b2 == 'b'
	case 'm':
		return (b1 == 'a' && (b2 == 'r' || b2 == 'y'))
	case 'a':
		return (b1 == 'p' && b2 == 'r') || (b1 == 'u' && b2 == 'g')
	case 's':
		return b1 == 'e' && b2 == 'p'
	case 'o':
		return b1 == 'c' && b2 == 't'
	case 'n':
		return b1 == 'o' && b2 == 'v'
	case 'd':
		return b1 == 'e' && b2 == 'c'
	default:
		return false
	}
}

func reqBuffContainsDateCandidate(reqBuff [][]byte) bool {
	for _, ch := range reqBuff {
		if reqBytesContainDateCandidate(ch) {
			return true
		}
	}
	if len(reqBuff) > 1 {
		total := totalBytes(reqBuff)
		if total >= 10 && total <= 64*1024 {
			return reqBytesContainDateCandidate(joinChunksBounded(reqBuff, total))
		}
	}
	return false
}

func deferLiteralExactForClockShift(matched *models.Mock, reqBuff [][]byte, now time.Time) bool {
	if matched == nil || matched.Spec.ReqTimestampMock.IsZero() {
		return false
	}
	if isSameCalendarDayUTC(matched.Spec.ReqTimestampMock, now) {
		return false
	}
	return reqBuffContainsDateCandidate(reqBuff)
}

func poolHasClockShiftedDate(cands []*models.Mock, reqBuff [][]byte, now time.Time) bool {
	if len(cands) == 0 || !reqBuffContainsDateCandidate(reqBuff) {
		return false
	}
	for _, m := range cands {
		if m != nil && !m.Spec.ReqTimestampMock.IsZero() && !isSameCalendarDayUTC(m.Spec.ReqTimestampMock, now) {
			return true
		}
	}
	return false
}

func noteEqualBinaryRun(sess *dynamicMatchSession, data []byte) {
	if len(data) == 0 {
		return
	}
	s := string(data)
	if looksLikeJSONContainer(data) && json.Valid(data) {
		if prep := prepareGenericPayload(data, false); prep != nil && prep.isJSON {
			_ = matchJSONNodes(sess, "", prep.jsonVal, prep.jsonVal, 0)
			return
		}
	}
	if bytes.Contains(data, []byte{'\n'}) {
		prep := prepareGenericPayload(data, false)
		_ = matchStructuredLinesPreparedWithMode(sess, prep.getLines(), prep.getLines(), true)
		return
	}
	if reqBytesContainDateCandidate(data) {
		toks, _ := splitLineTokens(s)
		if len(toks) > 0 {
			for ti, tok := range toks {
				sess.noteEqualLeaf(inferFieldHint(toks, ti), tok)
			}
			return
		}
	}
	sess.noteEqualLeaf("", s)
}

func (s *dynamicMatchSession) noteEqualLeaf(fieldName, val string) {
	if val != "" && (strings.HasPrefix(val, "/") || hasHTTPURLSchemeStr(val)) && reqBytesContainDateCandidate([]byte(val)) {
		pathPart, queryPart, hasQ := strings.Cut(val, "?")
		if hasHTTPURLSchemeStr(val) {
			if u, err := url.Parse(val); err == nil {
				pathPart = u.EscapedPath()
				queryPart = u.RawQuery
				hasQ = queryPart != ""
			}
		}
		for _, seg := range strings.Split(pathPart, "/") {
			if seg != "" {
				s.noteEqualScalarLeaf(fieldName, seg)
			}
		}
		if hasQ && queryPart != "" {
			if q, err := url.ParseQuery(queryPart); err == nil {
				for k, vs := range q {
					for _, v := range vs {
						s.noteEqualScalarLeaf(k, v)
					}
				}
			}
		}
		return
	}
	if eq := strings.IndexByte(val, '='); eq > 0 && eq+1 < len(val) && !isDateOrTimeLeaf(val) {
		rhs := val[eq+1:]
		if len(rhs) >= 2 && (rhs[0] == '"' || rhs[0] == '\'') && rhs[len(rhs)-1] == rhs[0] {
			rhs = rhs[1 : len(rhs)-1]
		}
		if reqBytesContainDateCandidate([]byte(rhs)) {
			s.noteEqualScalarLeaf(val[:eq], rhs)
			return
		}
	}
	// Colon-prefixed compound keys carrying a date/timestamp (e.g.
	// "rates:2026-12-20", "event:2026-12-23T10:12:00Z"): count non-date parts
	// in equalLeafCount while keeping fitting date parts out of equalLeafCount.
	if val != "" && !isDateOrTimeLeaf(val) && reqBytesContainDateCandidate([]byte(val)) {
		if pre, ts, ok := splitColonISOTimestamp(val); ok {
			if pre != "" {
				s.noteEqualScalarLeaf(fieldName, pre)
			}
			s.noteEqualScalarLeaf(fieldName, ts)
			return
		}
		if strings.IndexByte(val, ':') > 0 && !strings.Contains(val, "://") && !strings.ContainsAny(val, " \t\r\n") {
			parts := strings.Split(val, ":")
			for _, p := range parts {
				if p != "" {
					s.noteEqualScalarLeaf(fieldName, p)
				}
			}
			return
		}
	}
	s.noteEqualScalarLeaf(fieldName, val)
}

func (s *dynamicMatchSession) noteEqualScalarLeaf(fieldName, val string) {
	if val != "" && isDateOrTimeLeaf(val) {
		// Version 3 Step 2 & Step 3: fitting dates/times do NOT count as equal
		// leaves (only an inbound-known date/time earns a Step 2 credit). On a
		// same-day replay, an exact equal bare calendar date (no time-of-day)
		// still counts as an equal leaf so a 4h UTC±14 midnight-straddle
		// neighbour never overtakes the equal day (row SameDay_100DifferentDays).
		if isKnownDateForClockOrder(fieldName, val, s.opts) {
			s.inboundKnownDateCount++
		}
		now := s.opts.Now
		if now.IsZero() {
			now = time.Now().UTC()
		}
		if isSameCalendarDayUTC(s.opts.RecordedAt, now) && isBareCalendarDate(val) {
			s.equalLeafCount++
			s.sameDistDateCount++
		} else if !s.opts.RecordedAt.IsZero() && !isBareCalendarDate(val) {
			d := now.Sub(s.opts.RecordedAt)
			if d >= -dynamicval.DefaultOffsetTolerance && d <= dynamicval.DefaultOffsetTolerance {
				s.sameDistDateCount++
			}
		}
		return
	}
	s.equalLeafCount++
}

func (s *dynamicMatchSession) noteUnclearRecToken(recVal, liveVal string) {
	t := strings.TrimSpace(recVal)
	l := strings.TrimSpace(liveVal)
	if len(t) < 4 || len(t) > 128 || len(s.unclearRecTokens) >= 16 {
		return
	}
	for i, existing := range s.unclearRecTokens {
		if existing == t && i < len(s.unclearLiveTokens) && s.unclearLiveTokens[i] == l {
			return
		}
	}
	s.unclearRecTokens = append(s.unclearRecTokens, t)
	s.unclearLiveTokens = append(s.unclearLiveTokens, l)
}

func genericReadMockEchoesUnclearRecToken(m *models.Mock, tokens []string) bool {
	if m == nil || len(tokens) == 0 || len(m.Spec.GenericResponses) == 0 {
		return false
	}
	const maxRespInspect = 64 * 1024
	var respBuf []byte
	for _, p := range m.Spec.GenericResponses {
		for _, msg := range p.Message {
			if len(respBuf) >= maxRespInspect {
				break
			}
			var chunk []byte
			if msg.Type == "binary" || msg.Type == "base64" {
				if b, err := base64.StdEncoding.DecodeString(msg.Data); err == nil {
					chunk = b
				} else {
					chunk = []byte(msg.Data)
				}
			} else {
				chunk = []byte(msg.Data)
			}
			rem := maxRespInspect - len(respBuf)
			if len(chunk) > rem {
				chunk = chunk[:rem]
			}
			respBuf = append(respBuf, chunk...)
		}
	}
	if len(respBuf) == 0 {
		return false
	}
	for _, tok := range tokens {
		if len(tok) >= 4 && bytes.Contains(respBuf, []byte(tok)) {
			return true
		}
	}
	return false
}

func (s *dynamicMatchSession) bareReceiptScalarAdmitted(fieldName, recVal, liveVal string) bool {
	if recVal == liveVal {
		return true
	}
	if s.noiseChecker != nil && s.noiseChecker.IsNoisy(recVal) {
		return true
	}
	if recVal != "" && liveVal != "" && s.checkExistingBinding(recVal, liveVal) == bindingMatched {
		return true
	}
	// Unwrap matching symmetric outer SQL syntax punctuation (e.g. ('<uuid>'),
	// N'<val>') without stripping prefixes like "req-" or "order-".
	for len(recVal) >= 2 && len(liveVal) >= 2 {
		r0, r1 := recVal[0], recVal[len(recVal)-1]
		l0, l1 := liveVal[0], liveVal[len(liveVal)-1]
		if len(recVal) >= 3 && len(liveVal) >= 3 &&
			(r0 == 'N' || r0 == 'n') && recVal[1] == '\'' && r1 == '\'' &&
			(l0 == 'N' || l0 == 'n') && liveVal[1] == '\'' && l1 == '\'' {
			recVal = recVal[2 : len(recVal)-1]
			liveVal = liveVal[2 : len(liveVal)-1]
			continue
		}
		if (r0 == '(' && r1 == ')' && l0 == '(' && l1 == ')') ||
			(r0 == '\'' && r1 == '\'' && l0 == '\'' && l1 == '\'') ||
			(r0 == '"' && r1 == '"' && l0 == '"' && l1 == '"') {
			recVal = recVal[1 : len(recVal)-1]
			liveVal = liveVal[1 : len(liveVal)-1]
			continue
		}
		break
	}
	opts := s.opts
	qualField := fieldName
	if s.tableContext != "" && qualField != "" && !strings.ContainsAny(qualField, "./:") {
		qualField = s.tableContext + "." + qualField
	}
	opts.FieldName = qualField
	return dynamicval.AdmitBareReceiptWriteDiffWithOptions(qualField, recVal, liveVal, opts)
}

func (s *dynamicMatchSession) noteBareReceiptScalarDiff(fieldName, recVal, liveVal string) bool {
	if s.bareReceiptScalarAdmitted(fieldName, recVal, liveVal) {
		return true
	}
	s.bareReceiptWriteRefused = true
	return false
}

func (s *dynamicMatchSession) matchDynamicValue(fieldName, recVal, liveVal string) genericMatchVerdict {
	if recVal == liveVal {
		if s.outsideRecording && !s.inJSONArray && isTDSWeekdayFieldName(fieldName) && (!s.opts.Now.IsZero() || s.hasCallDate) {
			recFitted := (s.hasCallDate && tdsWeekdayPairFitsDates("", time.Time{}, recVal, s.recCallDate, time.UTC)) ||
				(!s.opts.RecordedAt.IsZero() && tdsWeekdayPairFitsDates("", time.Time{}, recVal, s.opts.RecordedAt, s.opts.AppZone))
			liveFitted := (s.hasCallDate && tdsWeekdayPairFitsDates("", time.Time{}, liveVal, s.liveCallDate, time.UTC)) ||
				(!s.opts.Now.IsZero() && tdsWeekdayPairFitsDates("", time.Time{}, liveVal, s.opts.Now, s.opts.AppZone))
			if recFitted && !liveFitted {
				return refuseGeneric(reasonDynamicVal, fieldName)
			}
		}
		s.noteEqualLeaf(fieldName, liveVal)
		return sameVerdict()
	}
	// Every leaf — including empty text — reaches dynamicval with fieldName.
	// its real fieldName; never refuse before consulting the shared judge.
	// Skip echo-binding lookup/storage for empty strings.
	if recVal != "" && liveVal != "" {
		switch s.checkExistingBinding(recVal, liveVal) {
		case bindingMatched:
			return appMadeVerdict()
		case bindingConflict:
			// A known echo pair is ONLY an ordering preference, never a hard
			// refusal. Still refuse if dynamicval itself says Different, or if
			// an MS-TDS read queries an unbound non-timestamp UUID/token.
			verdict, kind, _ := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, s.opts)
			if verdict == dynamicval.VerdictDifferent {
				return refuseGeneric(reasonDynamicVal, fieldName)
			}
			if s.tdsReadCommand && isTDSReadUUIDPair(kind, recVal, liveVal) {
				if s.isTDSInboundPairMatch(recVal, liveVal, false) {
					s.usedDyn = true
					s.dynCount++
					s.bindLocal(recVal, liveVal, true)
					s.noteNonDateAppMade(liveVal)
					return appMadeVerdict()
				}
				if s.noiseChecker != nil && s.noiseChecker.IsNoisy(recVal) {
					s.maskedInlineCount++
					return s.markUnclear(fieldName, "masked_inline_value")
				}
				return refuseGeneric(reasonTDSReadUnboundID, fieldName)
			}
			s.echoConflict = true
			s.dynCount++
			if verdict == dynamicval.VerdictAppMinted {
				s.echoAppMadeCount++
			}
			return s.markUnclear(fieldName, "echo_conflict")
		}
	}
	if !s.inJSONArray && isTDSWeekdayFieldName(fieldName) && (!s.opts.Now.IsZero() || s.hasCallDate) {
		fits := (s.hasCallDate && tdsWeekdayPairFitsDates(recVal, s.recCallDate, liveVal, s.liveCallDate, time.UTC)) ||
			tdsWeekdayPairFitsDates(recVal, s.opts.RecordedAt, liveVal, s.opts.Now, s.opts.AppZone)
		if !fits {
			return refuseGeneric(reasonDynamicVal, fieldName)
		}
	}
	verdict, kind, reason := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, s.opts)
	recJSONOuter := looksLikeJSONContainerStr(recVal) && len(recVal) <= maxGenericDynamicValBytes && json.Valid([]byte(recVal))
	liveJSONOuter := looksLikeJSONContainerStr(liveVal) && len(liveVal) <= maxGenericDynamicValBytes && json.Valid([]byte(liveVal))
	if !recJSONOuter || !liveJSONOuter {
		s.noteBareReceiptScalarDiff(fieldName, recVal, liveVal)
	}
	switch verdict {
	case dynamicval.VerdictAppMinted:
		if s.tdsReadCommand && isTDSReadUUIDPair(kind, recVal, liveVal) && !s.allowTDSReadUnboundUUIDForField(fieldName, recVal, liveVal, false) {
			if s.noiseChecker != nil && s.noiseChecker.IsNoisy(recVal) {
				s.maskedInlineCount++
				return s.markUnclear(fieldName, "masked_inline_value")
			}
			return refuseGeneric(reasonTDSReadUnboundID, fieldName)
		}
		s.usedDyn = true
		s.dynCount++
		if kind == dynamicval.KindTimestamp {
			s.noteClockDateZoneRank(recVal, liveVal)
			if sameExactClockDistance(recVal, liveVal, s.opts) {
				s.sameDistDateCount++
			} else {
				s.missedSameClockDist = true
			}
			if isBareCalendarDate(liveVal) {
				s.diffBareDateCount++
			}
			if isAllASCIIDigits(liveVal) {
				s.nonDateAppMadeInt = true
			}
			if isKnownDateForClockOrder(fieldName, liveVal, s.opts) {
				s.missedInboundDate = true
			}
		}
		// Timestamps advance continuously on the live clock and must not be pinned
		// in per-run echo bindings (two calls recorded in the same second can
		// legitimately replay across a 1-second boundary).
		if kind != dynamicval.KindTimestamp && kind != dynamicval.KindMeasured && recVal != "" && liveVal != "" {
			s.bindLocal(recVal, liveVal, true)
			s.noteNonDateAppMade(liveVal)
			if isAllASCIIDigits(liveVal) {
				s.nonDateAppMadeInt = true
				s.nonTimestampAppMadeInt = true
			}
		}
		return appMadeVerdict()
	case dynamicval.VerdictUnclear:
		// Calendar/time leaves accepted by dynamicval.SameClockDistance or
		// SameClockDistanceAcrossZones do NOT count as unclear leaves, while
		// retaining unclear notice metadata for noteGenericDynamicValServe.
		if dynamicval.SameClockDistance(recVal, liveVal, s.opts) || sameCrossZoneClock(fieldName, recVal, liveVal, s.opts) {
			s.usedDyn = true
			s.dynCount++
			s.noteClockDateZoneRank(recVal, liveVal)
			if sameExactClockDistance(recVal, liveVal, s.opts) || sameCrossZoneClock(fieldName, recVal, liveVal, s.opts) {
				s.sameDistDateCount++
			} else {
				s.missedSameClockDist = true
			}
			if isBareCalendarDate(liveVal) {
				s.diffBareDateCount++
			}
			s.softDateUnclear = true
			if isKnownDateForClockOrder(fieldName, liveVal, s.opts) {
				s.missedInboundDate = true
			}
			if s.unclearReason == "" {
				if fieldName == "" {
					s.unclearField = "payload"
				} else {
					s.unclearField = fieldName
				}
				if reason == "" {
					s.unclearReason = "unclear_changing_value"
				} else {
					s.unclearReason = reason
				}
			}
			return appMadeVerdict()
		}
		// Measured runtime values (e.g. duration_ms, latency) do NOT count as
		// unclear leaves or non-date IDs so list-bearing calls that differ
		// only in a measured field stay admitted (never refused as unclear).
		if kind == dynamicval.KindMeasured {
			s.usedDyn = true
			s.dynCount++
			if s.unclearReason == "" {
				if fieldName == "" {
					s.unclearField = "payload"
				} else {
					s.unclearField = fieldName
				}
				if reason == "" {
					s.unclearReason = "measured_runtime_value"
				} else {
					s.unclearReason = reason
				}
			}
			return appMadeVerdict()
		}
		// Structure rule: JSON container vs plain text refuses; JSON container
		// on both sides is compared structurally via matchJSONBytes (depth <= 2)
		// so inner dynamic values serve while changed business fields refuse.
		recIsJSON := looksLikeJSONContainerStr(recVal) && len(recVal) <= maxGenericDynamicValBytes && json.Valid([]byte(recVal))
		liveIsJSON := looksLikeJSONContainerStr(liveVal) && len(liveVal) <= maxGenericDynamicValBytes && json.Valid([]byte(liveVal))
		if recIsJSON != liveIsJSON {
			return refuseGeneric(reasonKeyMismatch, fieldName)
		}
		if recIsJSON && s.embeddedJSONDepth < 2 {
			sub := s.clone()
			sub.embeddedJSONDepth = s.embeddedJSONDepth + 1
			v := matchJSONBytes(sub, []byte(recVal), []byte(liveVal))
			if sub.aborted {
				s.aborted = true
				return genericMatchVerdict{}
			}
			if v.isRefused() {
				return v
			}
			s.adopt(sub)
			if sub.maskedInlineCount > 0 && sub.unclearCount == sub.maskedInlineCount {
				return unclearVerdict(s.unclearField)
			}
			return s.markUnclear(fieldName, reason)
		}
		if (s.noiseChecker != nil && s.noiseChecker.IsNoisy(recVal)) || s.isPIIMaskedField(fieldName) {
			s.maskedInlineCount++
			return s.markUnclear(fieldName, "masked_inline_value")
		}
		if s.isLearnedMarkedField(fieldName, recVal) {
			s.noteOpenOwnUnclearDiff(fieldName, recVal, liveVal)
			return s.markUnclear(fieldName, "learned_mark_field")
		}
		if s.tdsReadCommand {
			isUUID := isTDSReadUUIDPair(kind, recVal, liveVal)
			if !isUUID && reason == "origin index is incomplete" {
				probeOpts := s.opts
				probeOpts.IndexIncomplete = false
				if _, pk, _ := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, probeOpts); isTDSReadUUIDPair(pk, recVal, liveVal) {
					isUUID = true
				}
			}
			if isUUID {
				if s.allowTDSReadUnboundUUIDForField(fieldName, recVal, liveVal, false) {
					s.usedDyn = true
					s.dynCount++
					s.bindLocal(recVal, liveVal, true)
					s.noteNonDateAppMade(liveVal)
					return appMadeVerdict()
				}
				return refuseGeneric(reasonTDSReadUnboundID, fieldName)
			}
		}
		if s.strictWriteCommand && !isGenericDistinctMultiWordProse(recVal, liveVal) {
			allowOpenLongPlainNum := s.inOpenTestOwn && isAllASCIIDigits(recVal) && isAllASCIIDigits(liveVal) && len(recVal) >= 5 && len(liveVal) >= 5
			if !allowOpenLongPlainNum {
				isUnknownCode := reason == "unrecognized changing value"
				if !isUnknownCode && reason == "origin index is incomplete" {
					probeOpts := s.opts
					probeOpts.IndexIncomplete = false
					pv, _, pr := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, probeOpts)
					isUnknownCode = pv == dynamicval.VerdictUnclear && pr == "unrecognized changing value"
				}
				if isUnknownCode && isStrictWriteRefusableValue(recVal, liveVal) {
					if (s.noiseChecker != nil && s.noiseChecker.IsNoisy(recVal)) || s.isPIIMaskedField(fieldName) {
						s.maskedInlineCount++
						return s.markUnclear(fieldName, "masked_inline_value")
					}
					if s.writeRandomCodeLookup != nil && s.writeRandomCodeLookup(fieldName, liveVal, s.opts) {
						s.dynCount++
						return s.markUnclearLeaf(fieldName, "random_code_column", liveVal)
					}
					if s.tableContext != "" && !s.tdsReadCommand && s.bareReceiptScalarAdmitted(fieldName, recVal, liveVal) {
						s.dynCount++
						s.noteUnclearRecToken(recVal, liveVal)
						return s.markUnclearLeaf(fieldName, "bare_receipt_admitted", liveVal)
					}
					v := refuseGeneric(reasonDynamicVal, fieldName)
					v.fromUnclearWrite = true
					return v
				}
			}
		}
		s.dynCount++
		s.noteClockDateZoneRank(recVal, liveVal)
		s.noteUnclearRecToken(recVal, liveVal)
		s.noteOpenOwnUnclearDiff(fieldName, recVal, liveVal)
		// Never bind VerdictUnclear values in local echo maps.
		return s.markUnclearLeaf(fieldName, reason, liveVal)
	default:
		if sameCrossZoneClock(fieldName, recVal, liveVal, s.opts) {
			s.usedDyn = true
			s.dynCount++
			s.noteClockDateZoneRank(recVal, liveVal)
			s.sameDistDateCount++
			if isBareCalendarDate(liveVal) {
				s.diffBareDateCount++
			}
			s.softDateUnclear = true
			if s.unclearReason == "" {
				if fieldName == "" {
					s.unclearField = "payload"
				} else {
					s.unclearField = fieldName
				}
				s.unclearReason = "cross_zone_clock"
			}
			return appMadeVerdict()
		}
		if (s.noiseChecker != nil && s.noiseChecker.IsNoisy(recVal)) || s.isPIIMaskedField(fieldName) {
			s.maskedInlineCount++
			return s.markUnclear(fieldName, "masked_inline_value")
		}
		if s.isLearnedMarkedField(fieldName, recVal) {
			s.noteOpenOwnUnclearDiff(fieldName, recVal, liveVal)
			return s.markUnclear(fieldName, "learned_mark_field")
		}
		if s.inOpenTestOwn && s.strictWriteCommand && isAllASCIIDigits(recVal) && isAllASCIIDigits(liveVal) && len(recVal) >= 5 && len(liveVal) >= 5 {
			s.dynCount++
			s.noteUnclearRecToken(recVal, liveVal)
			s.noteOpenOwnUnclearDiff(fieldName, recVal, liveVal)
			return s.markUnclearLeaf(fieldName, "open_own_plain_number", liveVal)
		}
		if s.strictWriteCommand && s.writeRandomCodeLookup != nil && s.writeRandomCodeLookup(fieldName, liveVal, s.opts) {
			s.dynCount++
			return s.markUnclearLeaf(fieldName, "random_code_column", liveVal)
		}
		if s.tableContext != "" && !s.tdsReadCommand && s.bareReceiptScalarAdmitted(fieldName, recVal, liveVal) {
			s.dynCount++
			s.noteUnclearRecToken(recVal, liveVal)
			return s.markUnclearLeaf(fieldName, "bare_receipt_admitted", liveVal)
		}
		return refuseGeneric(reasonDynamicVal, fieldName)
	}
}

func makeDynamicMatchResult(sess *dynamicMatchSession, v genericMatchVerdict, isJSON bool) dynamicMatchResult {
	if sess.aborted {
		return dynamicMatchResult{aborted: true}
	}
	if v.isRefused() {
		return dynamicMatchResult{
			verdict:                 v,
			usedUnnamedPlainNumber:  sess.usedUnnamedPlainNumber,
			bareReceiptWriteRefused: sess.bareReceiptWriteRefused,
		}
	}
	if v.kind == verdictSame && (sess.anyUnclear || sess.usedDyn) {
		if sess.anyUnclear {
			v = unclearVerdict(sess.unclearField)
		} else {
			v = appMadeVerdict()
		}
	} else if v.kind == verdictAppMade && sess.anyUnclear {
		v = unclearVerdict(sess.unclearField)
	}
	return dynamicMatchResult{
		matched:                   true,
		verdict:                   v,
		bindings:                  sess.bindings,
		usedDyn:                   sess.usedDyn,
		usedExistingBinding:       sess.usedExistingBinding,
		echoConflict:              sess.echoConflict,
		usedArrayReorder:          sess.usedArrayReorder,
		usedUnorderedList:         sess.usedUnorderedList,
		usedDynamicKeyRename:      sess.usedDynamicKeyRename,
		nonDateAppMadeInt:         sess.nonDateAppMadeInt,
		nonTimestampAppMadeInt:    sess.nonTimestampAppMadeInt,
		nonDateAppMadeStrHashes:   sess.nonDateAppMadeStrHashes,
		nonDateAppMadeOverflow:    sess.nonDateAppMadeOverflow,
		unclearLeafHashes:         sess.unclearLeafHashes,
		unclearLeafOverflow:       sess.unclearLeafOverflow,
		mostlyDiffLeafHashes:      sess.mostlyDiffLeafHashes,
		mostlyDiffLeafOverflow:    sess.mostlyDiffLeafOverflow,
		isJSON:                    isJSON,
		anyUnclear:                sess.anyUnclear,
		softDateUnclear:           sess.softDateUnclear,
		softBoltBookmarks:         sess.softBoltBookmarks,
		softCHClientMeta:          sess.softCHClientMeta,
		unclearCount:              sess.unclearCount,
		maskedInlineCount:         sess.maskedInlineCount,
		echoAppMadeCount:          sess.echoAppMadeCount,
		dynCount:                  sess.dynCount,
		mostlyDiffTextCount:       sess.mostlyDiffTextCount,
		sameTemplateDiffDateCount: sess.sameTemplateDiffDateCount,
		sameDistDateCount:         sess.sameDistDateCount,
		missedSameClockDist:       sess.missedSameClockDist,
		dateZoneRank:              sess.dateZoneRank,
		diffBareDateCount:         sess.diffBareDateCount,
		inboundKnownDateCount:     sess.inboundKnownDateCount,
		missedInboundDate:         sess.missedInboundDate,
		equalLeafCount:            sess.equalLeafCount,
		unclearField:              sess.unclearField,
		unclearReason:             sess.unclearReason,
		opaqueBinaryDiff:          sess.opaqueBinaryDiff,
		provenWrite:               sess.provenWrite,
		usedUnnamedPlainNumber:    sess.usedUnnamedPlainNumber,
		bareReceiptWriteRefused:   sess.bareReceiptWriteRefused,
		unclearRecTokens:          sess.unclearRecTokens,
		unclearLiveTokens:         sess.unclearLiveTokens,
		cassExecDiff:              sess.cassExecDiff,
		framedTextDiff:            sess.framedTextDiff,
		hookValueMatched:          sess.hookValueMatched,
		hookValueMismatched:       sess.hookValueMismatched,
		openOwnUnclearDiffs:       sess.openOwnUnclearDiffs,
	}
}

func matchGenericDynamicPreparedWithArraysNoise(ctx context.Context, recPrep, livePrep *preparedGenericPayload, opts dynamicval.Options, echo *genericDynamicEchoState, scopeKey genericDynamicScopeKey, hasScope bool, allowUnorderedArrays bool, noiseChecker *util.NoiseChecker, totalWork *int) dynamicMatchResult {
	return matchGenericDynamicPreparedWithWriteLookup(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, allowUnorderedArrays, noiseChecker, nil, totalWork)
}

func matchGenericDynamicPreparedWithWriteLookup(ctx context.Context, recPrep, livePrep *preparedGenericPayload, opts dynamicval.Options, echo *genericDynamicEchoState, scopeKey genericDynamicScopeKey, hasScope bool, allowUnorderedArrays bool, noiseChecker *util.NoiseChecker, writeRandomCodeLookup func(fieldName, liveVal string, opts dynamicval.Options) bool, totalWork *int) dynamicMatchResult {
	return matchGenericDynamicPreparedWithLookups(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, allowUnorderedArrays, noiseChecker, writeRandomCodeLookup, nil, totalWork)
}

func matchGenericDynamicPreparedWithLookups(ctx context.Context, recPrep, livePrep *preparedGenericPayload, opts dynamicval.Options, echo *genericDynamicEchoState, scopeKey genericDynamicScopeKey, hasScope bool, allowUnorderedArrays bool, noiseChecker *util.NoiseChecker, writeRandomCodeLookup func(fieldName, liveVal string, opts dynamicval.Options) bool, tdsAllowUnboundReadID func(recVal, liveVal string, isGUID bool) bool, totalWork *int) dynamicMatchResult {
	return matchGenericDynamicPreparedWithLookupsMode(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, allowUnorderedArrays, noiseChecker, writeRandomCodeLookup, tdsAllowUnboundReadID, totalWork, true)
}

func matchGenericDynamicPreparedWithLookupsMode(ctx context.Context, recPrep, livePrep *preparedGenericPayload, opts dynamicval.Options, echo *genericDynamicEchoState, scopeKey genericDynamicScopeKey, hasScope bool, allowUnorderedArrays bool, noiseChecker *util.NoiseChecker, writeRandomCodeLookup func(fieldName, liveVal string, opts dynamicval.Options) bool, tdsAllowUnboundReadID func(recVal, liveVal string, isGUID bool) bool, totalWork *int, outsideRecording bool) dynamicMatchResult {
	return matchGenericDynamicPreparedWithLookupsModePII(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, allowUnorderedArrays, noiseChecker, writeRandomCodeLookup, tdsAllowUnboundReadID, false, "", totalWork, outsideRecording)
}

func matchGenericDynamicPreparedWithLookupsModePII(ctx context.Context, recPrep, livePrep *preparedGenericPayload, opts dynamicval.Options, echo *genericDynamicEchoState, scopeKey genericDynamicScopeKey, hasScope bool, allowUnorderedArrays bool, noiseChecker *util.NoiseChecker, writeRandomCodeLookup func(fieldName, liveVal string, opts dynamicval.Options) bool, tdsAllowUnboundReadID func(recVal, liveVal string, isGUID bool) bool, isPIIMasked bool, piiFields string, totalWork *int, outsideRecording bool) dynamicMatchResult {
	return matchGenericDynamicPreparedWithLookupsModePIIHook(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, allowUnorderedArrays, noiseChecker, writeRandomCodeLookup, tdsAllowUnboundReadID, isPIIMasked, piiFields, nil, totalWork, outsideRecording)
}

func (s *dynamicMatchSession) isHookValueRecorded(hookVal, liveVal string) bool {
	if s == nil {
		return false
	}
	hv := unquoteTDSSQLString(hookVal)
	lv := unquoteTDSSQLString(liveVal)
	if s.opts.IsKnownRecordedValue != nil {
		if (hv != "" && s.opts.IsKnownRecordedValue(hv)) || (lv != "" && s.opts.IsKnownRecordedValue(lv)) {
			return true
		}
	}
	if s.hookRecordedLookup != nil {
		if (hv != "" && s.hookRecordedLookup(hv)) || (lv != "" && s.hookRecordedLookup(lv)) {
			return true
		}
	}
	return false
}

func matchGenericDynamicPreparedWithLookupsModePIIHook(ctx context.Context, recPrep, livePrep *preparedGenericPayload, opts dynamicval.Options, echo *genericDynamicEchoState, scopeKey genericDynamicScopeKey, hasScope bool, allowUnorderedArrays bool, noiseChecker *util.NoiseChecker, writeRandomCodeLookup func(fieldName, liveVal string, opts dynamicval.Options) bool, tdsAllowUnboundReadID func(recVal, liveVal string, isGUID bool) bool, isPIIMasked bool, piiFields string, hookRecordedLookup func(val string) bool, totalWork *int, outsideRecording bool) dynamicMatchResult {
	return matchGenericDynamicPreparedWithLookupsModePIIHookOpenOwn(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, allowUnorderedArrays, noiseChecker, writeRandomCodeLookup, tdsAllowUnboundReadID, isPIIMasked, piiFields, hookRecordedLookup, totalWork, outsideRecording, false, nil)
}

func matchGenericDynamicPreparedWithLookupsModePIIHookOpenOwn(ctx context.Context, recPrep, livePrep *preparedGenericPayload, opts dynamicval.Options, echo *genericDynamicEchoState, scopeKey genericDynamicScopeKey, hasScope bool, allowUnorderedArrays bool, noiseChecker *util.NoiseChecker, writeRandomCodeLookup func(fieldName, liveVal string, opts dynamicval.Options) bool, tdsAllowUnboundReadID func(recVal, liveVal string, isGUID bool) bool, isPIIMasked bool, piiFields string, hookRecordedLookup func(val string) bool, totalWork *int, outsideRecording bool, inOpenTestOwn bool, learnedMarks map[string][]string) dynamicMatchResult {
	if ctx != nil && ctx.Err() != nil {
		return dynamicMatchResult{aborted: true}
	}
	if recPrep == nil || livePrep == nil {
		return dynamicMatchResult{}
	}
	isExactBytes := bytes.Equal(recPrep.raw, livePrep.raw)
	if isExactBytes && !reqBytesContainDateCandidate(livePrep.raw) {
		return dynamicMatchResult{matched: true, exactLiteral: true, verdict: sameVerdict(), equalLeafCount: 1}
	}
	if isExactBytes && (!recPrep.isUTF8 || !livePrep.isUTF8) {
		// Binary wire payload that is byte-for-byte identical and contains a
		// calendar date (deferred from Pass 1): score equal leaves with the
		// exact same protocol scorer used for non-equal candidates so AMQP,
		// Bolt, and raw binary frames never inflate equalLeafCount or emit
		// binary_frame_diff.
		sess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
		if frames, ok := livePrep.getAMQPFrames(); ok {
			for i := 0; i < len(frames); {
				if frames[i].frameType == 3 {
					bodyIdx := i
					var body []byte
					body, i = collectAMQP091Body(frames, i, frames[i].channel)
					_ = matchAMQP091BodyWithPrep(sess, livePrep, livePrep, bodyIdx, bodyIdx, body, body)
					continue
				}
				i++
			}
		} else if msgs, ok := livePrep.getBoltMessages(); ok {
			for _, m := range msgs {
				_ = matchPackStreamValues(sess, "bolt_message", m, m, 0)
			}
		} else if pkt, ok := parseMQTTPublishPacket(livePrep.raw); ok {
			sess.noteEqualLeaf("mqtt_topic", pkt.topic)
			if len(pkt.payload) > 0 {
				pp := prepareGenericPayload(pkt.payload, true)
				if pp.isJSON {
					_ = matchJSONNodes(sess, "mqtt_payload", pp.jsonVal, pp.jsonVal, 0)
				} else if pp.isUTF8 {
					sess.noteEqualLeaf("mqtt_payload", string(pp.raw))
				}
			}
		} else if sf, ok := parseSTOMPSendFrame(livePrep.raw); ok {
			for _, hdr := range sf.headers {
				sess.noteEqualLeaf(hdr.name, hdr.val)
			}
			if len(sf.body) > 0 {
				pp := prepareGenericPayload(sf.body, true)
				if pp.isJSON {
					_ = matchJSONNodes(sess, "stomp_body", pp.jsonVal, pp.jsonVal, 0)
				} else if pp.isUTF8 {
					sess.noteEqualLeaf("stomp_body", string(pp.raw))
				}
			}
		} else if noteTDSExactEqualLeaves(sess, livePrep.raw) {
		} else {
			runs := extractBinaryTextRuns(livePrep.raw)
			for _, r := range runs {
				noteEqualBinaryRun(sess, r.data)
			}
		}
		res := makeDynamicMatchResult(sess, sameVerdict(), false)
		res.exactLiteral = true
		return res
	}
	if recPrep.isUTF8 && livePrep.isUTF8 {
		sess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
		sess.outsideRecording = outsideRecording
		sess.inOpenTestOwn = inOpenTestOwn
		sess.learnedMarks = learnedMarks
		sess.allowUnorderedArrays = allowUnorderedArrays
		sess.noiseChecker = noiseChecker
		sess.isPIIMaskedMock = isPIIMasked
		sess.piiMaskedFields = piiFields
		sess.provenWrite = isGenericProvenWriteRaw(recPrep.raw, len(recPrep.raw)) && isGenericProvenWriteRaw(livePrep.raw, len(livePrep.raw))
		sess.tableContext = extractGenericWriteTableContext(livePrep.raw)
		sess.recCallDate, sess.liveCallDate, sess.hasCallDate = extractPlainTextCalendarDates(strings.Fields(string(recPrep.raw)), strings.Fields(string(livePrep.raw)))
		defer func() {
			if totalWork != nil && sess.budget != nil {
				*totalWork += *sess.budget + 1
			}
		}()

		if recPrep.isJSON && livePrep.isJSON {
			v := matchJSONNodes(sess, "", recPrep.jsonVal, livePrep.jsonVal, 0)
			res := makeDynamicMatchResult(sess, v, true)
			res.exactLiteral = isExactBytes
			return res
		}
		if recPrep.isJSON != livePrep.isJSON {
			return dynamicMatchResult{verdict: refuseGeneric(reasonKeyMismatch, "payload")}
		}

		v := matchStructuredLinesPrepared(sess, recPrep.getLines(), livePrep.getLines())
		if !sess.aborted && !v.isRefused() {
			res := makeDynamicMatchResult(sess, v, false)
			res.exactLiteral = isExactBytes
			return res
		}
		if !sess.aborted && !sess.opts.MockReplay && matchBinaryObjectPayload(recPrep.raw, livePrep.raw, true) {
			uv := sess.markUnclear("binary_body", "binary_object_diff")
			return makeDynamicMatchResult(sess, uv, false)
		}
		// Never fall through to binary UUID matching for valid UTF-8 text:
		// ASCII '@'-'O' at byte 6 plus UTF-8 continuation bytes at byte 8
		// would otherwise mimic RFC 4122 UUID v4 version/variant bits.
		return makeDynamicMatchResult(sess, v, false)
	}

	if recPrep.isUTF8 != livePrep.isUTF8 {
		// One payload is pure UTF-8 text and the other is a binary wire frame:
		// allow only when both carry the same binary container magic (e.g. an
		// ASCII-only PDF vs a binary-stream PDF); otherwise refuse cleanly so
		// text mocks never steal binary frames or vice versa.
		binSess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
		binSess.allowUnorderedArrays = allowUnorderedArrays
		binSess.noiseChecker = noiseChecker
		defer func() {
			if totalWork != nil && binSess.budget != nil {
				*totalWork += *binSess.budget + 1
			}
		}()
		if handled, v := matchBinaryObjectWithPrefix(binSess, recPrep.raw, livePrep.raw); handled {
			return makeDynamicMatchResult(binSess, v, false)
		}
		if !binSess.opts.MockReplay && matchBinaryObjectPayload(recPrep.raw, livePrep.raw, false) {
			uv := binSess.markUnclear("binary_body", "binary_object_diff")
			return makeDynamicMatchResult(binSess, uv, false)
		}
		return dynamicMatchResult{verdict: refuseGeneric(reasonKeyMismatch, "payload")}
	}

	// Binary wire frames: check 16-byte binary UUIDs, AMQP 0-9-1 frames,
	// Cassandra native opcodes, binary container types, 8-byte/varint binary
	// timestamps, printable text/JSON runs (equal or variable length), and
	// binary object containers (PDF/ZIP/PNG/JPEG/GZIP).
	binSess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
	binSess.outsideRecording = outsideRecording
	binSess.inOpenTestOwn = inOpenTestOwn
	binSess.learnedMarks = learnedMarks
	binSess.allowUnorderedArrays = allowUnorderedArrays
	binSess.noiseChecker = noiseChecker
	binSess.provenWrite = isGenericProvenWriteRaw(recPrep.raw, len(recPrep.raw)) && isGenericProvenWriteRaw(livePrep.raw, len(livePrep.raw))
	binSess.tdsRecConnID = recPrep.tdsConnID
	if echo != nil {
		binSess.tdsEcho = echo
	} else if recPrep != nil {
		binSess.tdsEcho = recPrep.owner
	}
	binSess.writeRandomCodeLookup = writeRandomCodeLookup
	binSess.tdsAllowUnboundReadID = tdsAllowUnboundReadID
	binSess.isPIIMaskedMock = isPIIMasked
	binSess.piiMaskedFields = piiFields
	binSess.hookRecordedLookup = hookRecordedLookup
	defer func() {
		if totalWork != nil && binSess.budget != nil {
			*totalWork += *binSess.budget + 1
		}
	}()
	// Check AMQP 0-9-1 and Neo4j Bolt PackStream frames BEFORE 16-byte binary
	// UUID windows so a changed accented word/number or PackStream Date 'D'
	// (0x44) + empty map (0xa0) is never misread as a UUID v4 window.
	if handled, v := matchAMQP091FramesWithPrep(binSess, recPrep, livePrep); handled {
		return makeDynamicMatchResult(binSess, v, false)
	}
	if hasAMQP091FramePrefix(recPrep.raw) != hasAMQP091FramePrefix(livePrep.raw) {
		return dynamicMatchResult{verdict: refuseGeneric(reasonCommand, "amqp_frame_type")}
	}
	if handled, v := matchBoltPackStreamMessageWithPrep(binSess, recPrep, livePrep); handled {
		return makeDynamicMatchResult(binSess, v, false)
	}
	if handled, v := matchMQTTPublishPayloadsWithPrep(binSess, recPrep, livePrep); handled {
		return makeDynamicMatchResult(binSess, v, false)
	}
	if handled, v := matchMQTTConnectPayloads(binSess, recPrep.raw, livePrep.raw); handled {
		return makeDynamicMatchResult(binSess, v, false)
	}
	if handled, v := matchSTOMPSendPayloadsWithPrep(binSess, recPrep, livePrep); handled {
		return makeDynamicMatchResult(binSess, v, false)
	}
	if handled, v := matchSTOMPConnectPayloads(binSess, recPrep.raw, livePrep.raw); handled {
		return makeDynamicMatchResult(binSess, v, false)
	}
	if ti := livePrep.getTDS(); ti != nil {
		if ti.batchSQLOK && ti.batchSQL != "" {
			binSess.tableContext = extractGenericWriteTableContext([]byte(ti.batchSQL))
		} else if ti.rpcOK && ti.stmtIdx >= 0 && ti.stmtIdx < len(ti.rpc.params) {
			binSess.tableContext = extractGenericWriteTableContext([]byte(ti.rpc.params[ti.stmtIdx].val))
		}
	}
	if handled, v := matchTDSPacketsWithPrep(binSess, recPrep, livePrep); handled {
		return makeDynamicMatchResult(binSess, v, false)
	}
	// Cassandra v5 segment unwrap + CQL STARTUP unordered string map + CQL opcode check.
	rCQLRaw, rIsV5 := unwrapCassandraV5Frames(recPrep.raw)
	lCQLRaw, lIsV5 := unwrapCassandraV5Frames(livePrep.raw)
	if !rIsV5 {
		rCQLRaw = recPrep.raw
	}
	if !lIsV5 {
		lCQLRaw = livePrep.raw
	}
	if rOp, rCass := parseCassandraRequestOpcode(rCQLRaw); rCass {
		if lOp, lCass := parseCassandraRequestOpcode(lCQLRaw); lCass && rOp != lOp {
			return dynamicMatchResult{verdict: refuseGeneric(reasonCommand, "cassandra_opcode")}
		}
	}
	if handled, v := matchCQLStartupMap(binSess, rCQLRaw, lCQLRaw); handled {
		return makeDynamicMatchResult(binSess, v, false)
	}
	if rLDAPOp, rLDAP := parseLDAPBERRequestOp(recPrep.raw); rLDAP || func() bool { _, ok := parseLDAPBERRequestOp(livePrep.raw); return ok }() {
		lLDAPOp, lLDAP := parseLDAPBERRequestOp(livePrep.raw)
		if rLDAP != lLDAP {
			return dynamicMatchResult{verdict: refuseGeneric(reasonCommand, "ldap_frame_type")}
		}
		if rLDAPOp != lLDAPOp {
			return dynamicMatchResult{verdict: refuseGeneric(reasonCommand, "ldap_opcode")}
		}
		if rLDAPOp == 0x60 {
			if handled, v := matchLDAPBindPayloads(binSess, recPrep.raw, livePrep.raw); handled {
				return makeDynamicMatchResult(binSess, v, false)
			}
		}
	}
	if rObj, lObj := detectBinaryObjectMagic(recPrep.raw), detectBinaryObjectMagic(livePrep.raw); (rObj >= 0 || lObj >= 0) && rObj != lObj {
		return dynamicMatchResult{verdict: refuseGeneric(reasonCommand, "binary_object_type")}
	}
	rTSRaw, lTSRaw := rCQLRaw, lCQLRaw
	if rOp, rCass := parseCassandraRequestOpcode(rCQLRaw); rCass {
		if lOp, lCass := parseCassandraRequestOpcode(lCQLRaw); lCass &&
			rOp == lOp && len(rCQLRaw) == len(lCQLRaw) &&
			rCQLRaw[0] == lCQLRaw[0] && rCQLRaw[1] == lCQLRaw[1] &&
			(rCQLRaw[2] != lCQLRaw[2] || rCQLRaw[3] != lCQLRaw[3]) {
			// CQL stream ID ([2:4]) is connection-local framing; normalize it
			// before checking whether the remaining body differs solely in a
			// fresh 8-byte driver timestamp.
			lCopy := make([]byte, len(lCQLRaw))
			copy(lCopy, lCQLRaw)
			lCopy[2], lCopy[3] = rCQLRaw[2], rCQLRaw[3]
			if bytes.Equal(rCQLRaw, lCopy) {
				for _, r := range extractBinaryTextRuns(lCQLRaw) {
					noteEqualBinaryRun(binSess, r.data)
				}
				return makeDynamicMatchResult(binSess, appMadeVerdict(), false)
			}
			lTSRaw = lCopy
		}
	}
	if handled, v := matchBinaryTimestampSegments(binSess, rTSRaw, lTSRaw); handled {
		if !v.isRefused() {
			for _, r := range extractBinaryTextRuns(lTSRaw) {
				if r.end <= len(rTSRaw) && bytes.Equal(rTSRaw[r.start:r.end], lTSRaw[r.start:r.end]) {
					noteEqualBinaryRun(binSess, r.data)
				}
			}
		}
		return makeDynamicMatchResult(binSess, v, false)
	}
	// Run binary UUID detection after protocol opcode/magic checks and binary
	// epoch timestamp matching so an 8-byte CQL v5 timestamp + 4-byte CRC can
	// never be swallowed by a sliding 16-byte UUID window when byte 4 of the
	// microsecond epoch lands in 0x80..0xBF.
	if handled, v := matchBinaryUUIDSegments(binSess, rTSRaw, lTSRaw); handled {
		if !v.isRefused() {
			for _, r := range extractBinaryTextRuns(lTSRaw) {
				if r.end <= len(rTSRaw) && bytes.Equal(rTSRaw[r.start:r.end], lTSRaw[r.start:r.end]) {
					noteEqualBinaryRun(binSess, r.data)
				}
			}
		}
		return makeDynamicMatchResult(binSess, v, false)
	}
	rExecID, rExec := parseCassandraExecutePrepID(rCQLRaw)
	lExecID, lExec := parseCassandraExecutePrepID(lCQLRaw)
	sameCassExec := rExec && lExec && bytes.Equal(rExecID, lExecID)
	if handled, v := matchBinaryFramedTextRuns(binSess, rCQLRaw, lCQLRaw); handled {
		if !v.isRefused() && sameCassExec && binSess.anyUnclear {
			binSess.opaqueBinaryDiff = false
			binSess.cassExecDiff = true
			if binSess.unclearReason == "binary_frame_diff" {
				binSess.unclearField = "cassandra_execute"
				binSess.unclearReason = "cassandra_execute_diff"
			}
		} else if !v.isRefused() && (rIsV5 || lIsV5) && binSess.anyUnclear {
			// Cassandra v5 frames with differing stream IDs / CRCs / binary
			// parameters rank by similarity with no floor so parallel queries
			// return each its own row.
			binSess.opaqueBinaryDiff = false
			binSess.framedTextDiff = true
		}
		return makeDynamicMatchResult(binSess, v, false)
	}
	if !binSess.opts.MockReplay && matchBinaryObjectPayload(recPrep.raw, livePrep.raw, false) {
		uv := binSess.markUnclear("binary_body", "binary_object_diff")
		return makeDynamicMatchResult(binSess, uv, false)
	}
	if sameCassExec {
		binSess.cassExecDiff = true
		uv := binSess.markUnclear("cassandra_execute", "cassandra_execute_diff")
		return makeDynamicMatchResult(binSess, uv, false)
	}
	uv := binSess.markUnclear("binary_frame", "binary_frame_diff")
	return makeDynamicMatchResult(binSess, uv, false)
}

func hasAMQP091FramePrefix(raw []byte) bool {
	if len(raw) < 8 || len(raw) > maxGenericDynamicValBytes {
		return false
	}
	ft := raw[0]
	if ft != 1 && ft != 2 && ft != 3 && ft != 8 {
		return false
	}
	sz := binary.BigEndian.Uint32(raw[3:7])
	if uint64(sz)+8 > uint64(len(raw)) {
		return false
	}
	return raw[7+int(sz)] == 0xce
}

func parseCassandraRequestOpcode(raw []byte) (byte, bool) {
	if len(raw) < 9 {
		return 0, false
	}
	ver := raw[0]
	if ver < 0x03 || ver > 0x05 {
		return 0, false
	}
	if raw[1]&^0x0f != 0 {
		return 0, false
	}
	op := raw[4]
	switch op {
	case 0x01, 0x05, 0x07, 0x09, 0x0a, 0x0b, 0x0d, 0x0f:
	default:
		return 0, false
	}
	bodyLen := binary.BigEndian.Uint32(raw[5:9])
	if uint64(bodyLen)+9 != uint64(len(raw)) {
		return 0, false
	}
	return op, true
}

// parseCassandraExecutePrepID extracts the prepared statement ID from a
// structurally valid Cassandra native v3..v5 EXECUTE (0x0a) frame.
func parseCassandraExecutePrepID(raw []byte) ([]byte, bool) {
	op, ok := parseCassandraRequestOpcode(raw)
	if !ok || op != 0x0a || len(raw) < 12 {
		return nil, false
	}
	prepLen := int(binary.BigEndian.Uint16(raw[9:11]))
	if prepLen == 0 || prepLen > 64 || 11+prepLen > len(raw) {
		return nil, false
	}
	return raw[11 : 11+prepLen], true
}

func parseBERLength(raw []byte, pos int) (int, int, bool) {
	if pos >= len(raw) {
		return 0, 0, false
	}
	b := raw[pos]
	if b < 0x80 {
		return int(b), pos + 1, true
	}
	nBytes := int(b & 0x7f)
	if nBytes == 0 || nBytes > 4 || pos+1+nBytes > len(raw) {
		return 0, 0, false
	}
	length := 0
	for i := 0; i < nBytes; i++ {
		length = (length << 8) | int(raw[pos+1+i])
	}
	if length < 0x80 {
		return 0, 0, false
	}
	return length, pos + 1 + nBytes, true
}

// parseLDAPBERRequestOp validates an RFC 4511 LDAPv3 BER request envelope
// (SEQUENCE { messageID INTEGER, protocolOp CHOICE, controls OPTIONAL }) and
// returns the application request tag and true when raw is an LDAP request.
func parseLDAPBERRequestOp(raw []byte) (byte, bool) {
	if len(raw) < 7 || raw[0] != 0x30 {
		return 0, false
	}
	seqLen, pos, ok := parseBERLength(raw, 1)
	if !ok || seqLen < 5 {
		return 0, false
	}
	seqEnd := pos + seqLen
	// Integer messageID (tag 0x02, length 1..4, non-negative).
	if pos >= len(raw) || raw[pos] != 0x02 {
		return 0, false
	}
	idLen, idStart, ok := parseBERLength(raw, pos+1)
	if !ok || idLen < 1 || idLen > 4 || idStart+idLen >= len(raw) {
		return 0, false
	}
	if raw[idStart]&0x80 != 0 {
		return 0, false
	}
	opPos := idStart + idLen
	if opPos >= len(raw) {
		return 0, false
	}
	op := raw[opPos]
	switch op {
	case 0x42, // UnbindRequest
		0x4a, // DelRequest
		0x50, // AbandonRequest
		0x60, // BindRequest
		0x63, // SearchRequest
		0x66, // ModifyRequest
		0x68, // AddRequest
		0x6c, // ModifyDNRequest
		0x6e, // CompareRequest
		0x77: // ExtendedRequest
	default:
		return 0, false
	}
	opLen, opBodyStart, ok := parseBERLength(raw, opPos+1)
	if !ok {
		return 0, false
	}
	opEnd := opBodyStart + opLen
	if seqEnd == len(raw) {
		if opEnd == seqEnd {
			return op, true
		}
		if opEnd < seqEnd && raw[opEnd] == 0xa0 {
			ctrlLen, ctrlStart, ok := parseBERLength(raw, opEnd+1)
			if ok && ctrlStart+ctrlLen == seqEnd {
				return op, true
			}
		}
		return 0, false
	}
	// Accept self-consistent BER envelope headers whose declared sequence end
	// matches opEnd on short partial frames or at the 64 KiB read-inspection cut.
	if opEnd == seqEnd && opBodyStart < len(raw) && seqEnd > len(raw) && (seqEnd <= len(raw)+16 || len(raw) >= 65536) {
		return op, true
	}
	return 0, false
}

func detectBinaryObjectMagic(raw []byte) int {
	for idx, spec := range genericBinaryObjectSpecs {
		pos := bytes.Index(raw, spec.magic)
		if pos < 0 || len(raw)-pos < spec.minBody {
			continue
		}
		if spec.isPDF {
			if pos > 0 && raw[pos-1] != '\n' {
				continue
			}
			if isUTF8TextPayload(raw) && !bytes.HasSuffix(bytes.TrimSpace(raw), []byte("%%EOF")) {
				continue
			}
		}
		return idx
	}
	return -1
}

const minGenericBinaryTextRunBytes = 8

type amqp091Frame struct {
	frameType byte
	channel   uint16
	payload   []byte
}

func parseAMQP091Frames(b []byte) ([]amqp091Frame, bool) {
	if len(b) < 8 || len(b) > maxGenericDynamicValBytes {
		return nil, false
	}
	var frames []amqp091Frame
	pos := 0
	for pos < len(b) {
		if len(b)-pos < 8 {
			return nil, false
		}
		ft := b[pos]
		if ft != 1 && ft != 2 && ft != 3 && ft != 8 {
			return nil, false
		}
		ch := binary.BigEndian.Uint16(b[pos+1 : pos+3])
		szU32 := binary.BigEndian.Uint32(b[pos+3 : pos+7])
		if szU32 > uint32(len(b)-pos-8) {
			return nil, false
		}
		sz := int(szU32)
		if ft == 8 && sz != 0 {
			return nil, false
		}
		if b[pos+7+sz] != 0xce {
			return nil, false
		}
		frames = append(frames, amqp091Frame{
			frameType: ft,
			channel:   ch,
			payload:   b[pos+7 : pos+7+sz],
		})
		pos += 8 + sz
	}
	return frames, len(frames) > 0
}

// parseLeadingAMQP091Frames parses any complete leading AMQP 0-9-1 frames from
// a bounded prefix of an oversized payload (> 2 MiB) so method/property diffs
// before the oversized body still refuse cleanly.
func parseLeadingAMQP091Frames(b []byte) []amqp091Frame {
	var frames []amqp091Frame
	pos := 0
	for len(b)-pos >= 8 {
		ft := b[pos]
		if ft != 1 && ft != 2 && ft != 3 && ft != 8 {
			return nil
		}
		ch := binary.BigEndian.Uint16(b[pos+1 : pos+3])
		szU32 := binary.BigEndian.Uint32(b[pos+3 : pos+7])
		if szU32 > uint32(len(b)-pos-8) {
			break
		}
		sz := int(szU32)
		if ft == 8 && sz != 0 {
			return nil
		}
		if b[pos+7+sz] != 0xce {
			return nil
		}
		frames = append(frames, amqp091Frame{
			frameType: ft,
			channel:   ch,
			payload:   b[pos+7 : pos+7+sz],
		})
		pos += 8 + sz
	}
	return frames
}

func readAMQPShortStr(b []byte, pos int) (string, int, bool) {
	if pos >= len(b) {
		return "", pos, false
	}
	n := int(b[pos])
	pos++
	if pos+n > len(b) {
		return "", pos, false
	}
	return string(b[pos : pos+n]), pos + n, true
}

func readAMQPLongBytes(b []byte, pos int) ([]byte, int, bool) {
	if pos+4 > len(b) {
		return nil, pos, false
	}
	nU32 := binary.BigEndian.Uint32(b[pos : pos+4])
	pos += 4
	if nU32 > uint32(len(b)-pos) {
		return nil, pos, false
	}
	n := int(nU32)
	return b[pos : pos+n], pos + n, true
}

type amqp091FieldVal struct {
	kind byte
	raw  []byte
}

func readAMQP091FieldVal(b []byte, pos int) (amqp091FieldVal, int, bool) {
	if pos >= len(b) {
		return amqp091FieldVal{}, pos, false
	}
	kind := b[pos]
	pos++
	var raw []byte
	var ok bool
	switch kind {
	case 'S', 'F', 'x', 'A':
		raw, pos, ok = readAMQPLongBytes(b, pos)
		if !ok {
			return amqp091FieldVal{}, pos, false
		}
	case 't', 'b', 'B':
		if pos+1 > len(b) {
			return amqp091FieldVal{}, pos, false
		}
		raw = b[pos : pos+1]
		pos++
	case 's', 'u', 'U':
		if pos+2 > len(b) {
			return amqp091FieldVal{}, pos, false
		}
		raw = b[pos : pos+2]
		pos += 2
	case 'I', 'i', 'f':
		if pos+4 > len(b) {
			return amqp091FieldVal{}, pos, false
		}
		raw = b[pos : pos+4]
		pos += 4
	case 'D':
		if pos+5 > len(b) {
			return amqp091FieldVal{}, pos, false
		}
		raw = b[pos : pos+5]
		pos += 5
	case 'l', 'L', 'T', 'd':
		if pos+8 > len(b) {
			return amqp091FieldVal{}, pos, false
		}
		raw = b[pos : pos+8]
		pos += 8
	case 'V':
		raw = nil
	default:
		return amqp091FieldVal{}, pos, false
	}
	return amqp091FieldVal{kind: kind, raw: raw}, pos, true
}

func parseAMQP091FieldTable(b []byte) (map[string]amqp091FieldVal, []string, bool) {
	out := make(map[string]amqp091FieldVal)
	var order []string
	pos := 0
	for pos < len(b) {
		key, nextPos, ok := readAMQPShortStr(b, pos)
		if !ok || nextPos >= len(b) {
			return nil, nil, false
		}
		if _, dup := out[key]; dup {
			return nil, nil, false
		}
		val, valEnd, ok := readAMQP091FieldVal(b, nextPos)
		if !ok {
			return nil, nil, false
		}
		out[key] = val
		order = append(order, key)
		pos = valEnd
	}
	return out, order, pos == len(b)
}

func parseAMQP091FieldArray(b []byte) ([]amqp091FieldVal, bool) {
	var out []amqp091FieldVal
	pos := 0
	for pos < len(b) {
		val, nextPos, ok := readAMQP091FieldVal(b, pos)
		if !ok {
			return nil, false
		}
		out = append(out, val)
		pos = nextPos
	}
	return out, pos == len(b)
}

func formatAMQP091NumericVal(v amqp091FieldVal) (string, bool) {
	switch v.kind {
	case 'b':
		return strconv.FormatInt(int64(int8(v.raw[0])), 10), true
	case 'B':
		return strconv.FormatUint(uint64(v.raw[0]), 10), true
	case 's':
		return strconv.FormatInt(int64(int16(binary.BigEndian.Uint16(v.raw))), 10), true
	case 'u', 'U':
		return strconv.FormatUint(uint64(binary.BigEndian.Uint16(v.raw)), 10), true
	case 'I':
		return strconv.FormatInt(int64(int32(binary.BigEndian.Uint32(v.raw))), 10), true
	case 'i':
		return strconv.FormatUint(uint64(binary.BigEndian.Uint32(v.raw)), 10), true
	case 'l':
		return strconv.FormatInt(int64(binary.BigEndian.Uint64(v.raw)), 10), true
	case 'L', 'T':
		return strconv.FormatUint(binary.BigEndian.Uint64(v.raw), 10), true
	case 'f':
		f := math.Float32frombits(binary.BigEndian.Uint32(v.raw))
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return "", false
		}
		return strconv.FormatFloat(float64(f), 'f', -1, 32), true
	case 'd':
		f := math.Float64frombits(binary.BigEndian.Uint64(v.raw))
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "", false
		}
		if math.Abs(f) > 1e18 {
			return strconv.FormatFloat(f, 'g', -1, 64), true
		}
		return strconv.FormatFloat(f, 'f', -1, 64), true
	case 'D':
		scale := v.raw[0]
		unscaled := int32(binary.BigEndian.Uint32(v.raw[1:5]))
		neg := unscaled < 0
		var u uint64
		if neg {
			u = uint64(-int64(unscaled))
		} else {
			u = uint64(unscaled)
		}
		digits := strconv.FormatUint(u, 10)
		var out string
		if scale == 0 {
			out = digits
		} else if int(scale) >= len(digits) {
			out = "0." + strings.Repeat("0", int(scale)-len(digits)) + digits
		} else {
			cut := len(digits) - int(scale)
			out = digits[:cut] + "." + digits[cut:]
		}
		if neg {
			out = "-" + out
		}
		return out, true
	default:
		return "", false
	}
}

func formatAMQP091ScalarText(v amqp091FieldVal) (string, bool) {
	if num, ok := formatAMQP091NumericVal(v); ok {
		return num, true
	}
	switch v.kind {
	case 'S':
		return string(v.raw), true
	case 't':
		if len(v.raw) > 0 && v.raw[0] != 0 {
			return "true", true
		}
		return "false", true
	case 'V':
		return "null", true
	default:
		return "", false
	}
}

func matchAMQP091FieldVal(sess *dynamicMatchSession, key string, rv, lv amqp091FieldVal, depth int) genericMatchVerdict {
	if rv.kind != lv.kind {
		// Differing numeric wire kinds (e.g. int32 'I' vs int64 'l') reach
		// dynamicval as plain numbers with the real field name; cross-category
		// wire type mismatches (e.g. int32 'I' vs string 'S') refuse cleanly.
		if rNum, rOK := formatAMQP091NumericVal(rv); rOK {
			if lNum, lOK := formatAMQP091NumericVal(lv); lOK {
				if rNum == lNum {
					return sameVerdict()
				}
				return sess.matchDynamicValue(key, rNum, lNum)
			}
		}
		return refuseGeneric(reasonKeyMismatch, key)
	}
	if bytes.Equal(rv.raw, lv.raw) {
		return sameVerdict()
	}
	switch rv.kind {
	case 'S':
		return matchTokenOrSegmented(sess, key, string(rv.raw), string(lv.raw))
	case 't':
		rBool := "false"
		if rv.raw[0] != 0 {
			rBool = "true"
		}
		lBool := "false"
		if lv.raw[0] != 0 {
			lBool = "true"
		}
		return sess.matchDynamicValue(key, rBool, lBool)
	case 'b', 'B', 's', 'u', 'U', 'I', 'i', 'l', 'L', 'T', 'f', 'd', 'D':
		rNum, rOK := formatAMQP091NumericVal(rv)
		lNum, lOK := formatAMQP091NumericVal(lv)
		if !rOK || !lOK {
			return sess.markUnclear(key, "amqp_float_nan_inf")
		}
		return sess.matchDynamicValue(key, rNum, lNum)
	case 'x':
		if handled, v := matchBinaryUUIDSegments(sess, rv.raw, lv.raw); handled {
			return v
		}
		if handled, v := matchBinaryTimestampSegments(sess, rv.raw, lv.raw); handled {
			return v
		}
		return sess.markUnclear(key, "amqp_byte_array_diff")
	case 'F':
		return matchAMQP091FieldTable(sess, rv.raw, lv.raw, depth+1)
	case 'A':
		return matchAMQP091FieldArray(sess, key, rv.raw, lv.raw, depth+1)
	case 'V':
		return sameVerdict()
	default:
		return sess.markUnclear(key, "amqp_unknown_field_type")
	}
}

func matchAMQP091FieldArray(sess *dynamicMatchSession, key string, rArr, lArr []byte, depth int) genericMatchVerdict {
	if bytes.Equal(rArr, lArr) {
		return sameVerdict()
	}
	if depth > 4 {
		return sess.markUnclear(key, "depth_limit_exceeded")
	}
	if !sess.consumeNode() {
		return sess.markUnclear(key, "work_limit_exceeded")
	}
	rVals, rOK := parseAMQP091FieldArray(rArr)
	lVals, lOK := parseAMQP091FieldArray(lArr)
	if !rOK || !lOK {
		return sess.markUnclear(key, "amqp_parse_unclear")
	}
	if len(rVals) != len(lVals) {
		return refuseGeneric(reasonItemCount, key)
	}
	for i := range rVals {
		if !sess.consumeNode() {
			return sess.markUnclear(key, "work_limit_exceeded")
		}
		if v := matchAMQP091FieldVal(sess, key, rVals[i], lVals[i], depth); v.isRefused() {
			return v
		}
		if sess.aborted {
			return genericMatchVerdict{}
		}
	}
	return appMadeVerdict()
}

func matchAMQP091FieldTable(sess *dynamicMatchSession, rTbl, lTbl []byte, depth int) genericMatchVerdict {
	if bytes.Equal(rTbl, lTbl) {
		return sameVerdict()
	}
	if depth > 4 {
		return sess.markUnclear("amqp_headers", "depth_limit_exceeded")
	}
	if !sess.consumeNode() {
		return sess.markUnclear("amqp_headers", "work_limit_exceeded")
	}
	rMap, rOrder, rOK := parseAMQP091FieldTable(rTbl)
	lMap, lOrder, lOK := parseAMQP091FieldTable(lTbl)
	if !rOK || !lOK {
		return sess.markUnclear("amqp_headers", "amqp_parse_unclear")
	}
	if len(rMap) != len(lMap) {
		return refuseGeneric(reasonKeyMismatch, "amqp_headers")
	}
	keys := make([]string, 0, len(rMap))
	for k := range rMap {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !sess.consumeNode() {
			return sess.markUnclear(k, "work_limit_exceeded")
		}
		rv := rMap[k]
		lv, exists := lMap[k]
		if !exists {
			return refuseGeneric(reasonKeyMismatch, k)
		}
		if v := matchAMQP091FieldVal(sess, k, rv, lv, depth); v.isRefused() {
			return v
		}
		if sess.aborted {
			return genericMatchVerdict{}
		}
	}
	if !slices.Equal(rOrder, lOrder) {
		sess.usedArrayReorder = true
	}
	return appMadeVerdict()
}

func matchAMQP091BasicProperties(sess *dynamicMatchSession, rProps, lProps []byte) genericMatchVerdict {
	if len(rProps) < 2 || len(lProps) < 2 {
		return sess.markUnclear("amqp_properties", "amqp_parse_unclear")
	}
	rFlags := binary.BigEndian.Uint16(rProps[:2])
	lFlags := binary.BigEndian.Uint16(lProps[:2])
	if rFlags != lFlags {
		const meaningMask uint16 = (1 << 15) | (1 << 14) | (1 << 12) | (1 << 11) | (1 << 4)
		if (rFlags^lFlags)&meaningMask != 0 {
			return refuseGeneric(reasonMeaningHeader, "amqp_properties")
		}
		return refuseGeneric(reasonKeyMismatch, "amqp_properties")
	}
	if bytes.Equal(rProps, lProps) {
		return sameVerdict()
	}
	// Continuation flag (bit 0) or reserved bit 1: unparsed extension -> Unclear.
	if rFlags&0x0003 != 0 {
		return sess.markUnclear("amqp_properties", "amqp_parse_unclear")
	}
	rPos, lPos := 2, 2
	matchMeaningShort := func(fieldName string) genericMatchVerdict {
		rs, rNext, rOK := readAMQPShortStr(rProps, rPos)
		ls, lNext, lOK := readAMQPShortStr(lProps, lPos)
		if !rOK || !lOK {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		if rs != ls {
			return refuseGeneric(reasonMeaningHeader, fieldName)
		}
		return sameVerdict()
	}
	matchDynamicShort := func(fieldName string) genericMatchVerdict {
		rs, rNext, rOK := readAMQPShortStr(rProps, rPos)
		ls, lNext, lOK := readAMQPShortStr(lProps, lPos)
		if !rOK || !lOK {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		if rs == ls {
			sess.equalLeafCount++
			return sameVerdict()
		}
		return matchTokenOrSegmented(sess, fieldName, rs, ls)
	}
	matchMeaningOctet := func(fieldName string) genericMatchVerdict {
		if rPos >= len(rProps) || lPos >= len(lProps) {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rb, lb := rProps[rPos], lProps[lPos]
		rPos++
		lPos++
		if rb != lb {
			return refuseGeneric(reasonMeaningHeader, fieldName)
		}
		return sameVerdict()
	}

	// AMQP 0-9-1 Basic properties in exact wire bit order (bits 15 down to 2).
	if rFlags&(1<<15) != 0 { // content-type
		if v := matchMeaningShort("content_type"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<14) != 0 { // content-encoding
		if v := matchMeaningShort("content_encoding"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<13) != 0 { // headers (field-table)
		rTbl, rNext, rOK := readAMQPLongBytes(rProps, rPos)
		lTbl, lNext, lOK := readAMQPLongBytes(lProps, lPos)
		if !rOK || !lOK {
			return sess.markUnclear("amqp_headers", "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		if v := matchAMQP091FieldTable(sess, rTbl, lTbl, 0); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<12) != 0 { // delivery-mode
		if v := matchMeaningOctet("delivery_mode"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<11) != 0 { // priority
		if v := matchMeaningOctet("priority"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<10) != 0 { // correlation-id
		if v := matchDynamicShort("correlation_id"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<9) != 0 { // reply-to
		if v := matchDynamicShort("reply_to"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<8) != 0 { // expiration
		if v := matchDynamicShort("expiration"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<7) != 0 { // message-id
		if v := matchDynamicShort("message_id"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<6) != 0 { // timestamp (8-byte BE uint64 epoch seconds)
		if rPos+8 > len(rProps) || lPos+8 > len(lProps) {
			return sess.markUnclear("timestamp", "amqp_parse_unclear")
		}
		rTS := binary.BigEndian.Uint64(rProps[rPos : rPos+8])
		lTS := binary.BigEndian.Uint64(lProps[lPos : lPos+8])
		rPos += 8
		lPos += 8
		if rTS != lTS {
			if v := sess.matchDynamicValue("timestamp", strconv.FormatUint(rTS, 10), strconv.FormatUint(lTS, 10)); v.isRefused() {
				return v
			}
		}
	}
	if rFlags&(1<<5) != 0 { // type
		if v := matchDynamicShort("type"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<4) != 0 { // user-id (login name, soft-matched like sasl_response)
		rs, rNext, rOK := readAMQPShortStr(rProps, rPos)
		ls, lNext, lOK := readAMQPShortStr(lProps, lPos)
		if !rOK || !lOK {
			return sess.markUnclear("user_id", "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		if rs == ls {
			if ls != "" {
				sess.noteEqualLeaf("user_id", ls)
			}
		} else {
			sess.markUnclear("user_id", "amqp_user_id")
		}
	}
	if rFlags&(1<<3) != 0 { // app-id
		if v := matchDynamicShort("app_id"); v.isRefused() {
			return v
		}
	}
	if rFlags&(1<<2) != 0 { // cluster-id
		if v := matchDynamicShort("cluster_id"); v.isRefused() {
			return v
		}
	}
	if rPos != len(rProps) || lPos != len(lProps) {
		return sess.markUnclear("amqp_properties", "amqp_parse_unclear")
	}
	return appMadeVerdict()
}

func matchAMQP091Method(sess *dynamicMatchSession, rPay, lPay []byte) genericMatchVerdict {
	if bytes.Equal(rPay, lPay) {
		return sameVerdict()
	}
	if len(rPay) < 4 || len(lPay) < 4 {
		return sess.markUnclear("amqp_method", "amqp_parse_unclear")
	}
	rClass := binary.BigEndian.Uint16(rPay[0:2])
	rMethod := binary.BigEndian.Uint16(rPay[2:4])
	lClass := binary.BigEndian.Uint16(lPay[0:2])
	lMethod := binary.BigEndian.Uint16(lPay[2:4])
	if rClass != lClass || rMethod != lMethod {
		return refuseGeneric(reasonCommand, "amqp_method")
	}
	rPos, lPos := 4, 4

	readReserved2 := func() bool {
		if rPos+2 > len(rPay) || lPos+2 > len(lPay) {
			return false
		}
		rPos += 2
		lPos += 2
		return true
	}
	matchShortField := func(fieldName string) genericMatchVerdict {
		rs, rNext, rOK := readAMQPShortStr(rPay, rPos)
		ls, lNext, lOK := readAMQPShortStr(lPay, lPos)
		if !rOK || !lOK {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		if rs == ls {
			sess.equalLeafCount++
			return sameVerdict()
		}
		return matchTokenOrSegmented(sess, fieldName, rs, ls)
	}
	matchExactShortField := func(fieldName string) genericMatchVerdict {
		rs, rNext, rOK := readAMQPShortStr(rPay, rPos)
		ls, lNext, lOK := readAMQPShortStr(lPay, lPos)
		if !rOK || !lOK {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		if rs != ls {
			return refuseGeneric(reasonMeaningHeader, fieldName)
		}
		return sameVerdict()
	}
	matchFlagsOctet := func(fieldName string) genericMatchVerdict {
		if rPos >= len(rPay) || lPos >= len(lPay) {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rb, lb := rPay[rPos], lPay[lPos]
		rPos++
		lPos++
		if rb != lb {
			return refuseGeneric(reasonMeaningHeader, fieldName)
		}
		return sameVerdict()
	}
	matchArgsTable := func(fieldName string) genericMatchVerdict {
		rTbl, rNext, rOK := readAMQPLongBytes(rPay, rPos)
		lTbl, lNext, lOK := readAMQPLongBytes(lPay, lPos)
		if !rOK || !lOK {
			return sess.markUnclear(fieldName, "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		return matchAMQP091FieldTable(sess, rTbl, lTbl, 0)
	}

	switch (uint32(rClass) << 16) | uint32(rMethod) {
	case (10 << 16) | 11: // connection.start-ok
		if v := matchArgsTable("client_properties"); v.isRefused() {
			return v
		}
		if v := matchExactShortField("mechanism"); v.isRefused() {
			return v
		}
		rResp, rNext, rOK := readAMQPLongBytes(rPay, rPos)
		lResp, lNext, lOK := readAMQPLongBytes(lPay, lPos)
		if !rOK || !lOK {
			return sess.markUnclear("sasl_response", "amqp_parse_unclear")
		}
		rPos, lPos = rNext, lNext
		if bytes.Equal(rResp, lResp) {
			sess.equalLeafCount++
		} else {
			if isAMQPSASLSecretFromOpenTestRequest(sess, lResp) {
				return refuseGeneric(reasonDynamicVal, "sasl_response")
			}
			sess.markUnclear("sasl_response", "amqp_sasl_credentials")
		}
		if v := matchShortField("locale"); v.isRefused() {
			return v
		}
		if rPos != len(rPay) || lPos != len(lPay) {
			return sess.markUnclear("connection_start_ok", "amqp_parse_unclear")
		}
		return appMadeVerdict()

	case (60 << 16) | 40: // basic.publish
		if !readReserved2() {
			return sess.markUnclear("basic_publish", "amqp_parse_unclear")
		}
		if !bytes.Equal(rPay[4:6], lPay[4:6]) {
			return sess.markUnclear("basic_publish", "amqp_reserved_diff")
		}
		if v := matchShortField("exchange"); v.isRefused() {
			return v
		}
		if v := matchShortField("routing_key"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("basic_publish_flags"); v.isRefused() {
			return v
		}
		if rPos != len(rPay) || lPos != len(lPay) {
			return sess.markUnclear("basic_publish", "amqp_parse_unclear")
		}
		return appMadeVerdict()

	case (50 << 16) | 10: // queue.declare
		if !readReserved2() {
			return sess.markUnclear("queue_declare", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("queue_declare_flags"); v.isRefused() {
			return v
		}
		if v := matchArgsTable("queue_declare_args"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	case (50 << 16) | 20: // queue.bind
		if !readReserved2() {
			return sess.markUnclear("queue_bind", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchShortField("exchange"); v.isRefused() {
			return v
		}
		if v := matchShortField("routing_key"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("queue_bind_flags"); v.isRefused() {
			return v
		}
		if v := matchArgsTable("queue_bind_args"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	case (50 << 16) | 50: // queue.unbind
		if !readReserved2() {
			return sess.markUnclear("queue_unbind", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchShortField("exchange"); v.isRefused() {
			return v
		}
		if v := matchShortField("routing_key"); v.isRefused() {
			return v
		}
		if v := matchArgsTable("queue_unbind_args"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	case (50 << 16) | 30: // queue.purge
		if !readReserved2() {
			return sess.markUnclear("queue_purge", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("queue_purge_flags"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	case (50 << 16) | 40: // queue.delete
		if !readReserved2() {
			return sess.markUnclear("queue_delete", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("queue_delete_flags"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	case (60 << 16) | 20: // basic.consume
		if !readReserved2() {
			return sess.markUnclear("basic_consume", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchShortField("consumer_tag"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("basic_consume_flags"); v.isRefused() {
			return v
		}
		if v := matchArgsTable("basic_consume_args"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	case (10 << 16) | 40: // connection.open
		if v := matchShortField("virtual_host"); v.isRefused() {
			return v
		}
		// reserved-1 (deprecated shortstr) + reserved-2 (deprecated 1-byte bit)
		if _, rNext, rOK := readAMQPShortStr(rPay, rPos); rOK {
			if _, lNext, lOK := readAMQPShortStr(lPay, lPos); lOK {
				rPos, lPos = rNext, lNext
				if rPos < len(rPay) && lPos < len(lPay) {
					rPos++
					lPos++
				}
			}
		}
		if rPos != len(rPay) || lPos != len(lPay) {
			return sess.markUnclear("connection_open", "amqp_parse_unclear")
		}
		if sess.anyUnclear {
			return unclearVerdict(sess.unclearField)
		}
		return appMadeVerdict()

	case (40 << 16) | 10: // exchange.declare
		if !readReserved2() {
			return sess.markUnclear("exchange_declare", "amqp_parse_unclear")
		}
		if v := matchShortField("exchange"); v.isRefused() {
			return v
		}
		if v := matchShortField("exchange_type"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("exchange_declare_flags"); v.isRefused() {
			return v
		}
		if v := matchArgsTable("exchange_declare_args"); v.isRefused() {
			return v
		}
		if rPos != len(rPay) || lPos != len(lPay) {
			return sess.markUnclear("exchange_declare", "amqp_parse_unclear")
		}
		if sess.anyUnclear {
			return unclearVerdict(sess.unclearField)
		}
		return appMadeVerdict()

	case (60 << 16) | 70: // basic.get
		if !readReserved2() {
			return sess.markUnclear("basic_get", "amqp_parse_unclear")
		}
		if v := matchShortField("queue"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("basic_get_flags"); v.isRefused() {
			return v
		}
		if rPos != len(rPay) || lPos != len(lPay) {
			return sess.markUnclear("basic_get", "amqp_parse_unclear")
		}
		if sess.anyUnclear {
			return unclearVerdict(sess.unclearField)
		}
		return appMadeVerdict()

	case (60 << 16) | 30: // basic.cancel
		if v := matchShortField("consumer_tag"); v.isRefused() {
			return v
		}
		if v := matchFlagsOctet("basic_cancel_flags"); v.isRefused() {
			return v
		}
		return appMadeVerdict()

	default:
		// Same AMQP class+method with differing args we do not parse -> Unclear.
		return sess.markUnclear("amqp_method", "amqp_method_args")
	}
}

func collectAMQP091Body(frames []amqp091Frame, start int, channel uint16) ([]byte, int) {
	end := start
	total := 0
	for end < len(frames) && frames[end].frameType == 3 && frames[end].channel == channel {
		total += len(frames[end].payload)
		end++
	}
	if end == start {
		return nil, start
	}
	if end == start+1 {
		return frames[start].payload, end
	}
	out := make([]byte, 0, total)
	for i := start; i < end; i++ {
		out = append(out, frames[i].payload...)
	}
	return out, end
}

func matchAMQP091BodyWithPrep(sess *dynamicMatchSession, recOwner, liveOwner *preparedGenericPayload, recIdx, liveIdx int, recBody, liveBody []byte) genericMatchVerdict {
	if bytes.Equal(recBody, liveBody) {
		if len(liveBody) == 0 || len(liveBody) > maxGenericDynamicValBytes || !reqBytesContainDateCandidate(liveBody) {
			return sameVerdict()
		}
		var livePrep *preparedGenericPayload
		if liveOwner != nil && liveIdx >= 0 {
			livePrep = liveOwner.getAMQPBodyPrep(liveIdx, liveBody, false)
		} else {
			livePrep = prepareGenericPayload(liveBody, false)
		}
		if livePrep.isUTF8 {
			if livePrep.isJSON {
				_ = matchJSONNodes(sess, "", livePrep.jsonVal, livePrep.jsonVal, 0)
			} else if !bytes.ContainsAny(liveBody, " \t\r\n") {
				sess.noteEqualLeaf("body", string(liveBody))
			} else {
				_ = matchStructuredLinesPrepared(sess, livePrep.getLines(), livePrep.getLines())
			}
		} else {
			for _, r := range extractBinaryTextRuns(liveBody) {
				noteEqualBinaryRun(sess, r.data)
			}
		}
		return sameVerdict()
	}
	if len(recBody) > maxGenericDynamicValBytes || len(liveBody) > maxGenericDynamicValBytes {
		rp := recBody
		if len(rp) > oversizedPrefixBytes {
			rp = rp[:oversizedPrefixBytes]
		}
		lp := liveBody
		if len(lp) > oversizedPrefixBytes {
			lp = lp[:oversizedPrefixBytes]
		}
		return matchOversizedPayloads(sess, rp, lp, len(recBody), len(liveBody))
	}
	// Decode recorded AMQP body once per run and live AMQP body once per call
	// via the owning preparedGenericPayload cache.
	var recPrep, livePrep *preparedGenericPayload
	if recOwner != nil && recIdx >= 0 {
		recPrep = recOwner.getAMQPBodyPrep(recIdx, recBody, false)
	} else {
		recPrep = prepareGenericPayload(recBody, false)
	}
	if liveOwner != nil && liveIdx >= 0 {
		livePrep = liveOwner.getAMQPBodyPrep(liveIdx, liveBody, false)
	} else {
		livePrep = prepareGenericPayload(liveBody, false)
	}
	if recPrep.isUTF8 && livePrep.isUTF8 {
		if recPrep.isJSON && livePrep.isJSON {
			return matchJSONNodes(sess, "", recPrep.jsonVal, livePrep.jsonVal, 0)
		}
		if recPrep.isJSON != livePrep.isJSON {
			return refuseGeneric(reasonKeyMismatch, "amqp_body")
		}
		// Single-word / bare-token plain-text body (e.g. bare job UUID,
		// bare OTP/TTL number, or single status word): judge via
		// matchTokenOrSegmented so bare UUIDs and unknown bare numbers serve
		// while changed static words and known numbers refuse via dynamicval.
		if !bytes.ContainsAny(recBody, " \t\r\n") && !bytes.ContainsAny(liveBody, " \t\r\n") {
			v := matchTokenOrSegmented(sess, "body", string(recBody), string(liveBody))
			if v.isRefused() && isUnnamedPlainNumberAllowed(sess, string(recBody), string(liveBody)) {
				sess.usedUnnamedPlainNumber = true
				return sess.markUnclear("body", "unnamed_number_unclear")
			}
			return v
		}
		v := matchStructuredLinesPrepared(sess, recPrep.getLines(), livePrep.getLines())
		if !v.isRefused() || sess.aborted {
			return v
		}
		if !sess.opts.MockReplay && matchBinaryObjectPayload(recBody, liveBody, true) {
			return sess.markUnclear("binary_body", "binary_object_diff")
		}
		return v
	}
	if handled, v := matchBinaryUUIDSegments(sess, recBody, liveBody); handled {
		return v
	}
	if handled, v := matchBinaryTimestampSegments(sess, recBody, liveBody); handled {
		return v
	}
	if handled, v := matchBinaryFramedTextRuns(sess, recBody, liveBody); handled {
		if !v.isRefused() && (sess.opaqueBinaryDiff || sess.unclearReason == "binary_frame_diff") {
			sess.opaqueBinaryDiff = false
			if sess.unclearReason == "binary_frame_diff" {
				sess.unclearField = "amqp_body"
				sess.unclearReason = "binary_amqp_body"
			}
		}
		return v
	}
	if !sess.opts.MockReplay && matchBinaryObjectPayload(recBody, liveBody, false) {
		return sess.markUnclear("binary_body", "binary_object_diff")
	}
	// Binary AMQP body (e.g. protobuf/msgpack without text runs): treat
	// differing opaque binary bytes as Unclear so they serve with one notice.
	return sess.markUnclear("amqp_body", "binary_amqp_body")
}

// matchAMQP091Frames parses and compares AMQP 0-9-1 wire frame sequences
// (method, content header, content body, heartbeat ending in 0xCE). Type-8
// heartbeats are skipped on both sides, and channel numbers are
// order-only rather than a refusal reason. Frame types, method class+id,
// and meaning properties (content-type, content-encoding, delivery-mode,
// priority) refuse via refuseGeneric; dynamic method names, user-id, headers,
// properties, and bodies are judged via dynamicval without falling through to
// raw binary text runs.
func matchAMQP091Frames(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	return matchAMQP091FramesWithPrep(sess, &preparedGenericPayload{raw: recRaw}, &preparedGenericPayload{raw: liveRaw})
}

func matchAMQP091FramesWithPrep(sess *dynamicMatchSession, recPrep, livePrep *preparedGenericPayload) (bool, genericMatchVerdict) {
	recFramesRaw, rOK := recPrep.getAMQPFrames()
	if !rOK {
		return false, genericMatchVerdict{}
	}
	liveFramesRaw, lOK := livePrep.getAMQPFrames()
	if !lOK {
		// Recorded payload is valid AMQP 0-9-1; walk live frames to detect an
		// invalid AMQP frame type byte (e.g. 0x04) carrying the 0xCE frame
		// terminator so corrupted frame types refuse as reasonCommand rather
		// than falling through to binary text runs.
		liveRaw := livePrep.raw
		pos := 0
		for len(liveRaw)-pos >= 8 {
			ft := liveRaw[pos]
			szU32 := binary.BigEndian.Uint32(liveRaw[pos+3 : pos+7])
			if szU32 > uint32(len(liveRaw)-pos-8) {
				break
			}
			sz := int(szU32)
			if liveRaw[pos+7+sz] != 0xce {
				break
			}
			if ft != 1 && ft != 2 && ft != 3 && ft != 8 {
				return true, refuseGeneric(reasonCommand, "amqp_frame_type")
			}
			pos += 8 + sz
		}
		return false, genericMatchVerdict{}
	}
	// Ignore AMQP type-8 heartbeat frames on both sides.
	recFrames := stripAMQP091Heartbeats(recFramesRaw)
	liveFrames := stripAMQP091Heartbeats(liveFramesRaw)
	if len(recFrames) == 0 && len(liveFrames) == 0 {
		return true, sameVerdict()
	}
	probe := sess.clone()
	ri, li := 0, 0
	for ri < len(recFrames) && li < len(liveFrames) {
		if probe.canceled() {
			sess.aborted = true
			return true, genericMatchVerdict{}
		}
		if !probe.consumeNode() {
			uv := probe.markUnclear("amqp_frames", "work_limit_exceeded")
			sess.adopt(probe)
			return true, uv
		}
		rf, lf := recFrames[ri], liveFrames[li]
		if rf.frameType != lf.frameType {
			return true, refuseGeneric(reasonCommand, "amqp_frame_type")
		}
		// AMQP channel number is order-only (cached connection pool channels
		// legitimately change channel numbers between runs) and is rewritten
		// into the served answer; never refuse on rf.channel != lf.channel.
		switch rf.frameType {
		case 1: // Method
			if v := matchAMQP091Method(probe, rf.payload, lf.payload); v.isRefused() {
				return true, v
			}
			ri++
			li++
		case 2: // Content Header (+ following Type-3 Content Body frames)
			if len(rf.payload) < 14 || len(lf.payload) < 14 {
				uv := probe.markUnclear("amqp_header", "amqp_parse_unclear")
				sess.adopt(probe)
				return true, uv
			}
			rClassID := binary.BigEndian.Uint16(rf.payload[0:2])
			lClassID := binary.BigEndian.Uint16(lf.payload[0:2])
			rWeight := binary.BigEndian.Uint16(rf.payload[2:4])
			lWeight := binary.BigEndian.Uint16(lf.payload[2:4])
			if rClassID != lClassID {
				return true, refuseGeneric(reasonCommand, "amqp_content_class")
			}
			if rWeight != 0 || lWeight != 0 {
				uv := probe.markUnclear("amqp_header", "amqp_parse_unclear")
				sess.adopt(probe)
				return true, uv
			}
			rBodySize := binary.BigEndian.Uint64(rf.payload[4:12])
			lBodySize := binary.BigEndian.Uint64(lf.payload[4:12])
			rBodyIdx, lBodyIdx := ri, li
			ri++
			li++
			var recBody, liveBody []byte
			recBody, ri = collectAMQP091Body(recFrames, ri, rf.channel)
			liveBody, li = collectAMQP091Body(liveFrames, li, lf.channel)
			if uint64(len(recBody)) != rBodySize || uint64(len(liveBody)) != lBodySize {
				uv := probe.markUnclear("amqp_body", "amqp_parse_unclear")
				sess.adopt(probe)
				return true, uv
			}
			if rClassID == 60 {
				if v := matchAMQP091BasicProperties(probe, rf.payload[12:], lf.payload[12:]); v.isRefused() {
					return true, v
				}
			} else if !bytes.Equal(rf.payload[12:], lf.payload[12:]) {
				probe.markUnclear("amqp_properties", "amqp_non_basic_props")
			}
			if v := matchAMQP091BodyWithPrep(probe, recPrep, livePrep, rBodyIdx, lBodyIdx, recBody, liveBody); v.isRefused() {
				return true, v
			}
		case 3: // Standalone Content Body sequence
			rBodyIdx, lBodyIdx := ri, li
			var recBody, liveBody []byte
			recBody, ri = collectAMQP091Body(recFrames, ri, rf.channel)
			liveBody, li = collectAMQP091Body(liveFrames, li, lf.channel)
			if v := matchAMQP091BodyWithPrep(probe, recPrep, livePrep, rBodyIdx, lBodyIdx, recBody, liveBody); v.isRefused() {
				return true, v
			}
		default:
			uv := probe.markUnclear("amqp_frame", "amqp_unknown_frame")
			sess.adopt(probe)
			return true, uv
		}
		if probe.aborted {
			sess.aborted = true
			return true, genericMatchVerdict{}
		}
	}
	if ri != len(recFrames) || li != len(liveFrames) {
		return true, refuseGeneric(reasonItemCount, "amqp_frames")
	}
	if !probe.usedDyn && !probe.anyUnclear {
		probe.usedArrayReorder = true
	}
	sess.adopt(probe)
	if probe.anyUnclear {
		return true, unclearVerdict(probe.unclearField)
	}
	return true, appMadeVerdict()
}

func nextPrintableTextStep(b []byte, i int) (int, bool) {
	c := b[i]
	if c < utf8.RuneSelf {
		if (c >= 0x20 && c <= 0x7e) || c == '\t' || c == '\r' || c == '\n' {
			return 1, true
		}
		return 1, false
	}
	r, size := utf8.DecodeRune(b[i:])
	if r == utf8.RuneError || size <= 1 || !unicode.IsPrint(r) {
		return 1, false
	}
	return size, true
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

type binaryTextRun struct {
	start int
	end   int
	data  []byte
}

func isMeaningfulBinaryTextRun(run []byte) bool {
	if len(run) < 4 {
		return false
	}
	letters := 0
	hasJSON := false
	allWord := true
	for _, c := range run {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			letters++
		} else if c == '{' || c == '}' || c == '[' || c == ']' || c == '"' || c == ':' {
			hasJSON = true
			allWord = false
		} else if (c < '0' || c > '9') && c != '_' && c != '-' && c != '.' && c != '/' {
			allWord = false
		}
	}
	if len(run) >= minGenericBinaryTextRunBytes {
		return letters >= 2 || hasJSON
	}
	return allWord && letters >= 3
}

func isAllASCIILetters(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

func extractBinaryTextRuns(raw []byte) []binaryTextRun {
	var runs []binaryTextRun
	n := len(raw)
	i := 0
	for i < n {
		_, ok := nextPrintableTextStep(raw, i)
		if !ok {
			i++
			continue
		}
		end := i
		for end < n {
			step, p := nextPrintableTextStep(raw, end)
			if !p {
				break
			}
			end += step
		}
		seg := raw[i:end]
		if isMeaningfulBinaryTextRun(seg) || (len(seg) == 3 && i > 0 && raw[i-1] == 3 && isAllASCIILetters(seg)) {
			runs = append(runs, binaryTextRun{start: i, end: end, data: seg})
		}
		i = end
	}
	return runs
}

func isEpochBand64(v uint64) (string, bool) {
	// 2000-01-01 to 2100-01-01 in seconds, milliseconds, or microseconds.
	// Note: top 12 bits are always 0 (v <= 4.1e15 < 2^52), so printable ASCII
	// words can never masquerade as 8-byte epoch timestamps.
	if v >= 946684800 && v <= 4102444800 {
		return strconv.FormatUint(v, 10), true
	}
	if v >= 946684800000 && v <= 4102444800000 {
		return strconv.FormatUint(v, 10), true
	}
	if v >= 946684800000000 && v <= 4102444800000000 {
		// Convert microseconds to 13-digit milliseconds for dynamicval.MatchTimestamp.
		return strconv.FormatUint(v/1000, 10), true
	}
	return "", false
}

// matchBinaryEpochSpans checks whether every differing byte between equal-length
// recRaw and liveRaw is contained in 1..4 8-byte (s/ms/us BE/LE) or 4-byte
// (s BE/LE) epoch timestamps accepted by dynamicval.
func matchBinaryEpochSpans(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	n := len(recRaw)
	if n != len(liveRaw) || n < 4 {
		return false, genericMatchVerdict{}
	}
	probe := sess.clone()
	pos := 0
	matchedSlots := 0
	for pos < n {
		if recRaw[pos] == liveRaw[pos] {
			pos++
			continue
		}
		if matchedSlots >= maxGenericBinaryUUIDSlots {
			return false, genericMatchVerdict{}
		}
		firstDiff := pos
		// Find extent of consecutive differing bytes within an 8-byte window.
		lastDiff := firstDiff
		for k := firstDiff + 1; k < n && k < firstDiff+8; k++ {
			if recRaw[k] != liveRaw[k] {
				lastDiff = k
			}
		}
		found := false
		// Try 8-byte BE and LE windows covering [firstDiff, lastDiff].
		if n >= 8 {
			lo := lastDiff - 7
			if lo < 0 {
				lo = 0
			}
			hi := firstDiff
			if hi > n-8 {
				hi = n - 8
			}
			for w := lo; w <= hi && !found; w++ {
				if rs, ls, ok := isBinaryEpochWindowValid(recRaw[w:w+8], liveRaw[w:w+8], true, probe.opts); ok {
					if probe.tryProvenDynamicValue("", rs, ls) {
						pos = w + 8
						matchedSlots++
						found = true
						break
					}
				}
				if rs, ls, ok := isBinaryEpochWindowValid(recRaw[w:w+8], liveRaw[w:w+8], false, probe.opts); ok {
					if probe.tryProvenDynamicValue("", rs, ls) {
						pos = w + 8
						matchedSlots++
						found = true
						break
					}
				}
			}
		}
		if !found {
			return false, genericMatchVerdict{}
		}
	}
	if matchedSlots == 0 {
		return false, genericMatchVerdict{}
	}
	sess.adopt(probe)
	if probe.anyUnclear {
		return true, unclearVerdict(probe.unclearField)
	}
	return true, appMadeVerdict()
}

func parseProtobufTimestampMsg(b []byte) (secs uint64, ok bool) {
	pos := 0
	hasSecs := false
	for pos < len(b) {
		tag, tn := binary.Uvarint(b[pos:])
		if tn <= 0 {
			return 0, false
		}
		pos += tn
		if tag&0x07 != 0 {
			return 0, false
		}
		val, vn := binary.Uvarint(b[pos:])
		if vn <= 0 {
			return 0, false
		}
		pos += vn
		switch tag >> 3 {
		case 1:
			if _, valid := isEpochBand64(val); !valid {
				return 0, false
			}
			secs = val
			hasSecs = true
		case 2:
			if val >= 1000000000 {
				return 0, false
			}
		default:
			return 0, false
		}
	}
	return secs, hasSecs && pos == len(b)
}

// hasMatchingProtobufTag reports whether recRaw[:rValPos] and liveRaw[:lValPos]
// immediately end with the same valid 1-byte (field 1..15) or 2-byte
// (field 16..2047) protobuf field tag carrying wantWireType.
func hasMatchingProtobufTag(recRaw, liveRaw []byte, rValPos, lValPos, minR, minL int, wantWireType byte) bool {
	if rValPos-1 < minR || lValPos-1 < minL {
		return false
	}
	b := recRaw[rValPos-1]
	if b != liveRaw[lValPos-1] || (b&0x80) != 0 {
		return false
	}
	if (b>>3) >= 1 && (b&0x07) == wantWireType {
		return true
	}
	if b != 0 && rValPos-2 >= minR && lValPos-2 >= minL &&
		(recRaw[rValPos-2]&0x80) != 0 && recRaw[rValPos-2] == liveRaw[lValPos-2] &&
		(recRaw[rValPos-2]&0x07) == wantWireType {
		return true
	}
	return false
}

// matchProtobufVarintTimestamps checks whether recRaw and liveRaw (equal or
// different length) differ ONLY in 1..4 protobuf varint epoch timestamps or
// google.protobuf.Timestamp length-delimited submessages.
func matchProtobufVarintTimestamps(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	if len(recRaw) < 2 || len(liveRaw) < 2 {
		return false, genericMatchVerdict{}
	}
	probe := sess.clone()
	ri, li := 0, 0
	lastMatchR, lastMatchL := 0, 0
	matched := 0
	for ri < len(recRaw) && li < len(liveRaw) {
		if recRaw[ri] == liveRaw[li] {
			ri++
			li++
			continue
		}
		if matched >= maxGenericBinaryUUIDSlots {
			return false, genericMatchVerdict{}
		}
		// Case 1: nested google.protobuf.Timestamp submessage. Handles BOTH
		// variable-length submessages (diff at length varint, back == 0) AND
		// equal-length submessages (length byte matched earlier; backtrack
		// <= 24 bytes to the preceding wire-type-2 tag+length).
		maxBack := min(24, min(ri-lastMatchR, li-lastMatchL))
		matchedTS := false
		for back := 0; back <= maxBack; back++ {
			rLenPos := ri - back
			lLenPos := li - back
			if rLenPos-1 < lastMatchR || lLenPos-1 < lastMatchL {
				break
			}
			if !hasMatchingProtobufTag(recRaw, liveRaw, rLenPos, lLenPos, lastMatchR, lastMatchL, 2) {
				continue
			}
			rLen, rLN := binary.Uvarint(recRaw[rLenPos:])
			lLen, lLN := binary.Uvarint(liveRaw[lLenPos:])
			if rLN <= 0 || lLN <= 0 || rLen < 2 || rLen > 24 || lLen < 2 || lLen > 24 {
				continue
			}
			rEnd := rLenPos + rLN + int(rLen)
			lEnd := lLenPos + lLN + int(lLen)
			if rEnd > len(recRaw) || lEnd > len(liveRaw) || ri >= rEnd || li >= lEnd {
				continue
			}
			rSec, rOK := parseProtobufTimestampMsg(recRaw[rLenPos+rLN : rEnd])
			lSec, lOK := parseProtobufTimestampMsg(liveRaw[lLenPos+lLN : lEnd])
			if !rOK || !lOK {
				continue
			}
			if rSec != lSec {
				if v := probe.matchDynamicValue("timestamp", strconv.FormatUint(rSec, 10), strconv.FormatUint(lSec, 10)); v.isRefused() {
					return false, genericMatchVerdict{}
				}
			} else {
				// Equal seconds with differing field 2 (nanos) may also match a
				// non-timestamp two-int submessage (e.g. {id, qty}); emit an
				// UNCLEAR notice rather than silent AppMade.
				probe.markUnclear("timestamp", "protobuf_timestamp_nanos")
			}
			ri = rEnd
			li = lEnd
			lastMatchR = ri
			lastMatchL = li
			matched++
			matchedTS = true
			break
		}
		if matchedTS {
			continue
		}
		// Case 2: direct varint epoch timestamp (wire-type-0 tag precedes varint).
		rStart, lStart := ri, li
		for rStart > lastMatchR && (recRaw[rStart-1]&0x80) != 0 && ri-rStart < 9 {
			rStart--
		}
		for lStart > lastMatchL && (liveRaw[lStart-1]&0x80) != 0 && li-lStart < 9 {
			lStart--
		}
		if !hasMatchingProtobufTag(recRaw, liveRaw, rStart, lStart, lastMatchR, lastMatchL, 0) {
			return false, genericMatchVerdict{}
		}
		rVal, rN := binary.Uvarint(recRaw[rStart:])
		lVal, lN := binary.Uvarint(liveRaw[lStart:])
		if rN <= 0 || lN <= 0 {
			return false, genericMatchVerdict{}
		}
		rs, rOK := isEpochBand64(rVal)
		ls, lOK := isEpochBand64(lVal)
		if !rOK || !lOK {
			return false, genericMatchVerdict{}
		}
		if rs != ls {
			if v := probe.matchDynamicValue("timestamp", rs, ls); v.isRefused() {
				return false, genericMatchVerdict{}
			}
		} else {
			probe.usedDyn = true
			probe.dynCount++
		}
		ri = rStart + rN
		li = lStart + lN
		lastMatchR = ri
		lastMatchL = li
		matched++
	}
	if ri != len(recRaw) || li != len(liveRaw) || matched == 0 {
		return false, genericMatchVerdict{}
	}
	sess.adopt(probe)
	if probe.anyUnclear {
		return true, unclearVerdict(probe.unclearField)
	}
	return true, appMadeVerdict()
}

func matchBinaryTimestampSegments(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	if handled, v := matchBinaryEpochSpans(sess, recRaw, liveRaw); handled {
		return true, v
	}
	if handled, v := matchProtobufVarintTimestamps(sess, recRaw, liveRaw); handled {
		return true, v
	}
	return false, genericMatchVerdict{}
}

const maxAmbiguousBinaryEpochClockDist = 2 * time.Hour

// epochBand64WithUnit classifies an 8-byte unsigned Unix epoch timestamp into
// its unit band (1=s, 2=ms, 3=us) and returns the full-precision decimal
// string natively parsed by dynamicval.MatchTimestamp.
func epochBand64WithUnit(v uint64) (string, int, bool) {
	if v >= 946684800 && v <= 4102444800 {
		return strconv.FormatUint(v, 10), 1, true
	}
	if v >= 946684800000 && v <= 4102444800000 {
		return strconv.FormatUint(v, 10), 2, true
	}
	if v >= 946684800000000 && v <= 4102444800000000 {
		return strconv.FormatUint(v, 10), 3, true
	}
	return "", 0, false
}

func epochBand64Time(v uint64, unit int) time.Time {
	switch unit {
	case 1:
		return time.Unix(int64(v), 0).UTC()
	case 2:
		return time.UnixMilli(int64(v)).UTC()
	case 3:
		return time.UnixMicro(int64(v)).UTC()
	default:
		return time.Time{}
	}
}

func isAllPrintableUTF8(b []byte) bool {
	if len(b) == 0 || !utf8.Valid(b) {
		return false
	}
	for i := 0; i < len(b); {
		r, sz := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && sz == 1 {
			return false
		}
		if !unicode.IsPrint(r) {
			return false
		}
		i += sz
	}
	return true
}

// isReadableUTF8TextWindow reports whether b[start:start+length] lies inside
// readable printable UTF-8 text, allowing multi-byte UTF-8 runes that
// straddle the 16-byte window boundary so accented words/JSON fields like
// `{"quantité":5}` or `Fermé`/`Livré` are never misread as 16-byte binary UUIDs.
func isReadableUTF8TextWindow(b []byte, start, length int) bool {
	if start < 0 || length <= 0 || start+length > len(b) {
		return false
	}
	lo := start
	for back := 0; back < 3 && lo > 0 && (b[lo]&0xc0) == 0x80; back++ {
		lo--
	}
	hi := start + length
	for fwd := 0; fwd < 3 && hi < len(b) && (b[hi]&0xc0) == 0x80; fwd++ {
		hi++
	}
	slice := b[lo:hi]
	if !utf8.Valid(slice) {
		return false
	}
	for i := 0; i < len(slice); {
		r, sz := utf8.DecodeRune(slice[i:])
		if r == utf8.RuneError && sz == 1 {
			return false
		}
		if !unicode.IsPrint(r) && r != '\t' && r != '\r' && r != '\n' {
			return false
		}
		i += sz
	}
	return true
}

// isInsidePrintableUTF8Run reports whether byte offset pos in b lies inside a
// contiguous printable UTF-8 text run of at least 6 bytes, so a binary
// header right before UTF-8 text cannot shift a 16-byte UUID window over a
// changed text digit/letter like `{"número":7}` or `{"año":2026}`.
func isInsidePrintableUTF8Run(b []byte, pos int) bool {
	if pos < 0 || pos >= len(b) {
		return false
	}
	// Back up to rune start if pos lands on a UTF-8 continuation byte.
	cur := pos
	for back := 0; back < 3 && cur > 0 && (b[cur]&0xc0) == 0x80; back++ {
		cur--
	}
	r, sz := utf8.DecodeRune(b[cur:])
	if r == utf8.RuneError && sz == 1 || (!unicode.IsPrint(r) && r != '\t' && r != '\r' && r != '\n') {
		return false
	}
	lo := cur
	for lo > 0 && cur-lo < 16 {
		prev := lo - 1
		for back := 0; back < 3 && prev > 0 && (b[prev]&0xc0) == 0x80; back++ {
			prev--
		}
		pr, psz := utf8.DecodeRune(b[prev:lo])
		if prev+psz != lo || (pr == utf8.RuneError && psz == 1) || (!unicode.IsPrint(pr) && pr != '\t' && pr != '\r' && pr != '\n') {
			break
		}
		lo = prev
	}
	hi := cur + sz
	for hi < len(b) && hi-cur < 16 {
		nr, nsz := utf8.DecodeRune(b[hi:])
		if (nr == utf8.RuneError && nsz == 1) || (!unicode.IsPrint(nr) && nr != '\t' && nr != '\r' && nr != '\n') {
			break
		}
		hi += nsz
	}
	return hi-lo >= 6
}

// isBinaryEpochWindowValid validates a differing 8-byte binary Unix epoch pair
// (BE or LE) with dynamicval.MatchTimestamp using an empty FieldName (keeping
// strict short-replay guards). When either side's payload bytes are all
// printable ASCII (e.g. a 0x00 0x06 length prefix + 6-byte word or code such
// as "FAILED" vs "PAUSED", "FAILED" vs "P12345", or "EU-100" vs "US-100"),
// each side must also lie within 2 hours of its own clock so past business
// values inside the 400-day window are never treated as timestamps.
func isBinaryEpochWindowValid(recBytes, liveBytes []byte, bigEndian bool, opts dynamicval.Options) (string, string, bool) {
	if opts.MockReplay {
		return "", "", false
	}
	var rb, lb uint64
	if bigEndian {
		rb = binary.BigEndian.Uint64(recBytes)
		lb = binary.BigEndian.Uint64(liveBytes)
	} else {
		rb = binary.LittleEndian.Uint64(recBytes)
		lb = binary.LittleEndian.Uint64(liveBytes)
	}
	if rb == lb || rb < 946684800 || rb > 4102444800000000 || lb < 946684800 || lb > 4102444800000000 {
		return "", "", false
	}
	rs, ru, ok1 := epochBand64WithUnit(rb)
	if !ok1 {
		return "", "", false
	}
	ls, lu, ok2 := epochBand64WithUnit(lb)
	if !ok2 || ru != lu {
		return "", "", false
	}
	var rText, lText []byte
	switch ru {
	case 1:
		if bigEndian {
			rText, lText = recBytes[4:8], liveBytes[4:8]
		} else {
			rText, lText = recBytes[0:4], liveBytes[0:4]
		}
	default:
		if bigEndian {
			rText, lText = recBytes[2:8], liveBytes[2:8]
		} else {
			rText, lText = recBytes[0:6], liveBytes[0:6]
		}
	}
	// Apply the 2-hour clock-distance guard whenever either side's payload
	// bytes are valid printable UTF-8 (including 6-byte accented words such as
	// Payée/Reçue, Fermé/Livré, Niños/Señor, Verão, Schön), not ASCII alone.
	if isAllPrintableUTF8(rText) || isAllPrintableUTF8(lText) {
		if opts.RecordedAt.IsZero() {
			return "", "", false
		}
		now := opts.Now
		if now.IsZero() {
			now = time.Now().UTC()
		}
		rd := epochBand64Time(rb, ru).Sub(opts.RecordedAt)
		ld := epochBand64Time(lb, lu).Sub(now)
		if rd < -maxAmbiguousBinaryEpochClockDist || rd > maxAmbiguousBinaryEpochClockDist ||
			ld < -maxAmbiguousBinaryEpochClockDist || ld > maxAmbiguousBinaryEpochClockDist {
			return "", "", false
		}
	}
	checkOpts := opts
	checkOpts.FieldName = ""
	if !dynamicval.MatchTimestamp(rs, ls, checkOpts) {
		return "", "", false
	}
	return rs, ls, true
}

// dropPairedEpochPhantomRuns removes short (<= 6 byte) ASCII runs that fall
// wholly inside a differing paired 8-byte binary Unix epoch timestamp validated
// by isBinaryEpochWindowValid (e.g. a Cassandra microsecond timestamp whose
// middle bytes fall in printable ASCII during certain hours of the day).
// Running this unconditionally prevents both run-count mismatches and false
// text-run comparisons when one or both sides contain accidental ASCII
// timestamp bytes.
// isBinaryEpochPhantomPair reports whether recBytes and liveBytes are an
// aligned 8-byte binary Unix epoch pair of the same unit whose values lie
// within ±maxAmbiguousBinaryEpochClockDist of RecordedAt and Now. Unlike
// isBinaryEpochWindowValid, it does not require the strict 10-second offset
// match so binary timestamps with a wider offset difference are dropped as
// phantom ASCII runs (and judged Unclear on the binary gap) rather than
// falsely refused as plain words.
func isBinaryEpochPhantomPair(recBytes, liveBytes []byte, bigEndian bool, opts dynamicval.Options) bool {
	if _, _, ok := isBinaryEpochWindowValid(recBytes, liveBytes, bigEndian, opts); ok {
		return true
	}
	if opts.RecordedAt.IsZero() {
		return false
	}
	var rb, lb uint64
	if bigEndian {
		rb = binary.BigEndian.Uint64(recBytes)
		lb = binary.BigEndian.Uint64(liveBytes)
	} else {
		rb = binary.LittleEndian.Uint64(recBytes)
		lb = binary.LittleEndian.Uint64(liveBytes)
	}
	if rb == lb || rb < 946684800 || rb > 4102444800000000 || lb < 946684800 || lb > 4102444800000000 {
		return false
	}
	_, ru, ok1 := epochBand64WithUnit(rb)
	_, lu, ok2 := epochBand64WithUnit(lb)
	if !ok1 || !ok2 || ru != lu {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rd := epochBand64Time(rb, ru).Sub(opts.RecordedAt)
	ld := epochBand64Time(lb, lu).Sub(now)
	return rd >= -maxAmbiguousBinaryEpochClockDist && rd <= maxAmbiguousBinaryEpochClockDist &&
		ld >= -maxAmbiguousBinaryEpochClockDist && ld <= maxAmbiguousBinaryEpochClockDist
}

func dropPairedEpochPhantomRuns(sess *dynamicMatchSession, recRaw, liveRaw []byte, recRuns, liveRuns []binaryTextRun) ([]binaryTextRun, []binaryTextRun) {
	if len(recRaw) < 8 || len(liveRaw) < 8 {
		return recRuns, liveRuns
	}
	isEpochPairAt := func(recOff, liveOff int) bool {
		if recOff < 0 || recOff+8 > len(recRaw) || liveOff < 0 || liveOff+8 > len(liveRaw) {
			return false
		}
		if isBinaryEpochPhantomPair(recRaw[recOff:recOff+8], liveRaw[liveOff:liveOff+8], true, sess.opts) {
			return true
		}
		return isBinaryEpochPhantomPair(recRaw[recOff:recOff+8], liveRaw[liveOff:liveOff+8], false, sess.opts)
	}
	isPhantom := func(r binaryTextRun, srcLen int, isRec bool) bool {
		// Top 12 bits of any 2000..2100 8-byte BE/LE epoch timestamp are zero,
		// so an accidental printable-ASCII run inside one cannot exceed 6 bytes.
		if r.end-r.start > 6 {
			return false
		}
		minOff := r.end - 8
		if minOff < 0 {
			minOff = 0
		}
		maxOff := r.start
		if maxOff+8 > srcLen {
			maxOff = srcLen - 8
		}
		delta := len(liveRaw) - len(recRaw)
		for off := minOff; off <= maxOff; off++ {
			if isRec {
				if isEpochPairAt(off, off) || (delta != 0 && isEpochPairAt(off, off+delta)) {
					return true
				}
			} else {
				if isEpochPairAt(off, off) || (delta != 0 && isEpochPairAt(off-delta, off)) {
					return true
				}
			}
		}
		return false
	}
	var filtRec []binaryTextRun
	for _, r := range recRuns {
		if !isPhantom(r, len(recRaw), true) {
			filtRec = append(filtRec, r)
		}
	}
	var filtLive []binaryTextRun
	for _, r := range liveRuns {
		if !isPhantom(r, len(liveRaw), false) {
			filtLive = append(filtLive, r)
		}
	}
	return filtRec, filtLive
}

// matchBinaryFramedTextRuns matches two non-UTF-8 binary frames (equal or
// different length, e.g. Cassandra QUERY, MQTT QoS 1 with variable-length JSON,
// protobuf with string/JSON fields, LDAP filters) by aligning their meaningful
// printable text runs. Any changed plain word or JSON field inside a text run
// refuses via dynamicval; if all text runs match, changed non-printable binary
// bytes (including 8-byte timestamps and length varints) serve as app-made or
// verdictUnclear with one notice.
func matchBinaryFramedTextRuns(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	if len(recRaw) < 4 || len(liveRaw) < 4 || len(recRaw) > maxGenericDynamicValBytes || len(liveRaw) > maxGenericDynamicValBytes {
		return false, genericMatchVerdict{}
	}
	// ClickHouse Native TCP Hello & Query packets: compare DB/user, SQL,
	// settings, quota key, and parameters strictly while treating client
	// metadata (OS user, host, client name/version, local port, query ID,
	// max_execution_time) as soft notice-bearing metadata.
	if handled, v := matchClickHouseNativeHelloPayload(sess, recRaw, liveRaw); handled {
		return true, v
	}
	if handled, v := matchClickHouseNativeQueryPayload(sess, recRaw, liveRaw); handled {
		return true, v
	}
	// Go protobuf wire-encoded map<string,string> sequences (unordered keys).
	if handled, v := matchProtobufStringMapPayload(sess, recRaw, liveRaw); handled {
		return true, v
	}
	// If both carry the same binary object magic (PDF/ZIP/PNG/JPEG/GZIP), let
	// matchBinaryObjectWithPrefix handle framing prefix + object body cleanly.
	if handled, v := matchBinaryObjectWithPrefix(sess, recRaw, liveRaw); handled {
		return true, v
	}
	recRuns := extractBinaryTextRuns(recRaw)
	liveRuns := extractBinaryTextRuns(liveRaw)
	if len(recRuns) == 0 || len(liveRuns) == 0 {
		return false, genericMatchVerdict{}
	}
	recRuns, liveRuns = dropPairedEpochPhantomRuns(sess, recRaw, liveRaw, recRuns, liveRuns)
	if len(recRuns) == 0 || len(liveRuns) == 0 {
		return false, genericMatchVerdict{}
	}
	if len(recRuns) != len(liveRuns) {
		if splitRec, splitLive, okSplit := tryAlignMergedBinaryTextRuns(recRaw, liveRaw, recRuns, liveRuns); okSplit {
			recRuns, liveRuns = splitRec, splitLive
			// Remember that a binary gap became printable and joined two runs.
			probe := sess.clone()
			for idx := range recRuns {
				if probe.canceled() {
					sess.aborted = true
					return true, genericMatchVerdict{}
				}
				if bytes.Equal(recRuns[idx].data, liveRuns[idx].data) {
					noteEqualBinaryRun(probe, recRuns[idx].data)
					continue
				}
				if v := matchBinaryTextRun(probe, recRuns[idx].data, liveRuns[idx].data); v.isRefused() {
					return true, v
				}
				if probe.aborted {
					sess.aborted = true
					return true, genericMatchVerdict{}
				}
			}
			_ = probe.markUnclear("binary_edge_bytes", "binary_framed_text")
			sess.adopt(probe)
			return true, unclearVerdict(probe.unclearField)
		}
		return true, sess.markUnclear("binary_text_runs", "binary_frame_diff")
	}

	probe := sess.clone()
	runsChanged := false
	for idx := range recRuns {
		if probe.canceled() {
			sess.aborted = true
			return true, genericMatchVerdict{}
		}
		if bytes.Equal(recRuns[idx].data, liveRuns[idx].data) {
			noteEqualBinaryRun(probe, recRuns[idx].data)
			continue
		}
		runsChanged = true
		if v := matchBinaryTextRun(probe, recRuns[idx].data, liveRuns[idx].data); v.isRefused() {
			// If a changing binary byte directly before or after plain text
			// (packet id, sequence counter, CRC32) bled into the text run, strip
			// only the conserved edge bytes touching a changed non-text gap and
			// re-judge as Unclear (never Different).
			prevRecEnd, prevLiveEnd := 0, 0
			if idx > 0 {
				prevRecEnd = recRuns[idx-1].end
				prevLiveEnd = liveRuns[idx-1].end
			}
			nextRecStart, nextLiveStart := len(recRaw), len(liveRaw)
			if idx+1 < len(recRuns) {
				nextRecStart = recRuns[idx+1].start
				nextLiveStart = liveRuns[idx+1].start
			}
			prevRecGap := recRaw[prevRecEnd:recRuns[idx].start]
			prevLiveGap := liveRaw[prevLiveEnd:liveRuns[idx].start]
			nextRecGap := recRaw[recRuns[idx].end:nextRecStart]
			nextLiveGap := liveRaw[liveRuns[idx].end:nextLiveStart]
			if tryStripAdjacentChangedBinaryEdge(probe, recRuns[idx].data, liveRuns[idx].data, prevRecGap, prevLiveGap, nextRecGap, nextLiveGap) {
				continue
			}
			// Check whether text runs are a reordered map/multiset (e.g. Go
			// protobuf map<string,string> written in random iteration order).
			if uHandled, uv := matchUnorderedBinaryTextRuns(sess, recRuns, liveRuns); uHandled {
				return true, uv
			}
			return true, v
		}
		if probe.aborted {
			sess.aborted = true
			return true, genericMatchVerdict{}
		}
	}

	// Check whether every non-run binary gap outside the text runs is
	// identical (even when text runs themselves have different lengths, e.g.
	// NUL-terminated STOMP 1.2 frames whose only binary byte is trailing 0x00).
	nonRunEqual := true
	rOff, lOff := 0, 0
	for idx := range recRuns {
		if !bytes.Equal(recRaw[rOff:recRuns[idx].start], liveRaw[lOff:liveRuns[idx].start]) {
			nonRunEqual = false
			break
		}
		rOff = recRuns[idx].end
		lOff = liveRuns[idx].end
	}
	if nonRunEqual && !bytes.Equal(recRaw[rOff:], liveRaw[lOff:]) {
		nonRunEqual = false
	}

	if nonRunEqual {
		if !runsChanged {
			return false, genericMatchVerdict{}
		}
		sess.adopt(probe)
		if probe.anyUnclear {
			return true, unclearVerdict(probe.unclearField)
		}
		return true, appMadeVerdict()
	}

	// Non-run binary bytes differ (e.g. Cassandra 8-byte us timestamp, MQTT
	// remaining-length varint, protobuf field length/varint). First check if
	// every non-run binary gap of equal length is a valid epoch timestamp.
	allBinaryGapsTimestamp := len(recRaw) == len(liveRaw)
	if allBinaryGapsTimestamp {
		rOff := 0
		for idx := range recRuns {
			if recRuns[idx].start != liveRuns[idx].start || recRuns[idx].end != liveRuns[idx].end {
				allBinaryGapsTimestamp = false
				break
			}
			rGap := recRaw[rOff:recRuns[idx].start]
			lGap := liveRaw[rOff:liveRuns[idx].start]
			if !bytes.Equal(rGap, lGap) {
				if ok, _ := matchBinaryEpochSpans(probe, rGap, lGap); !ok {
					allBinaryGapsTimestamp = false
					break
				}
			}
			rOff = recRuns[idx].end
		}
		if allBinaryGapsTimestamp {
			rGap := recRaw[rOff:]
			lGap := liveRaw[rOff:]
			if !bytes.Equal(rGap, lGap) {
				if ok, _ := matchBinaryEpochSpans(probe, rGap, lGap); !ok {
					allBinaryGapsTimestamp = false
				}
			}
		}
	}
	if allBinaryGapsTimestamp && !probe.anyUnclear {
		sess.adopt(probe)
		return true, appMadeVerdict()
	}
	// Changed non-printable binary bytes (or variable-length binary framing)
	// with matching text runs -> verdictUnclear (served, 1 notice). When the
	// matched text runs cover at least half of both frames (e.g. MQTT QoS 1
	// variable-length JSON, protobuf string frames), mark as structured
	// binary_framed_text; when mostly opaque binary bytes differ (e.g. a short
	// header followed by a 4 KiB random body), mark as binary_frame_diff so
	// Point 23's v3.13.23 similarity ranking and 0.4 floor apply.
	recRunBytes, liveRunBytes := 0, 0
	for idx := range recRuns {
		recRunBytes += len(recRuns[idx].data)
		liveRunBytes += len(liveRuns[idx].data)
	}
	reason := "binary_frame_diff"
	if probe.framedTextDiff || (recRunBytes*2 >= len(recRaw) && liveRunBytes*2 >= len(liveRaw)) {
		reason = "binary_framed_text"
	}
	uv := probe.markUnclear("binary_bytes", reason)
	sess.adopt(probe)
	return true, uv
}

func extractFramedJSONFromRun(run []byte) ([]byte, bool) {
	const maxPad = 8
	n := len(run)
	if n < 2 {
		return nil, false
	}
	startLimit := min(maxPad, n-2)
	for start := 0; start <= startLimit; start++ {
		if run[start] != '{' && run[start] != '[' {
			continue
		}
		wantClose := byte('}')
		if run[start] == '[' {
			wantClose = ']'
		}
		endLimit := n - 1 - maxPad
		if endLimit < start+1 {
			endLimit = start + 1
		}
		for i := n - 1; i >= endLimit; i-- {
			if run[i] != wantClose {
				continue
			}
			sub := run[start : i+1]
			if json.Valid(sub) {
				return sub, true
			}
		}
	}
	return nil, false
}

// extractPrefixedJSONFromRun splits a printable binary run consisting of an
// arbitrary-length ASCII/UTF-8 prefix (such as a topic or routing key) glued
// directly onto a valid JSON container ending at the run boundary.
func extractPrefixedJSONFromRun(run []byte) (prefix, js []byte, ok bool) {
	if len(run) < 3 {
		return nil, nil, false
	}
	last := run[len(run)-1]
	var openCh byte
	switch last {
	case '}':
		openCh = '{'
	case ']':
		openCh = '['
	default:
		return nil, nil, false
	}
	idx := bytes.IndexByte(run, openCh)
	if idx <= 0 || idx >= len(run)-1 {
		return nil, nil, false
	}
	sub := run[idx:]
	if !json.Valid(sub) {
		return nil, nil, false
	}
	return run[:idx], sub, true
}

type mqttPublishPacket struct {
	qos     byte
	retain  bool
	topic   string
	pktID   uint16
	payload []byte
}

// parseMQTTPublishPacket parses a single complete MQTT 3.1.1 PUBLISH packet
// (fixed header 0x30..0x3f, canonical 1..4-byte remaining length varint,
// UTF-8 topic name, optional 2-byte QoS>0 packet identifier, and payload).
func parseMQTTPublishPacket(raw []byte) (mqttPublishPacket, bool) {
	if len(raw) < 5 || (raw[0]&0xf0) != 0x30 {
		return mqttPublishPacket{}, false
	}
	qos := (raw[0] >> 1) & 0x03
	if qos > 2 {
		return mqttPublishPacket{}, false
	}
	retain := (raw[0] & 0x01) != 0
	remLen := 0
	mult := 1
	pos := 1
	for {
		if pos >= len(raw) || pos > 4 {
			return mqttPublishPacket{}, false
		}
		b := raw[pos]
		pos++
		remLen += int(b&0x7f) * mult
		if (b & 0x80) == 0 {
			break
		}
		mult *= 128
	}
	if remLen < 3 || pos+remLen != len(raw) {
		return mqttPublishPacket{}, false
	}
	topicLen := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
	pos += 2
	if topicLen < 1 || pos+topicLen > len(raw) {
		return mqttPublishPacket{}, false
	}
	topicBytes := raw[pos : pos+topicLen]
	if !utf8.Valid(topicBytes) {
		return mqttPublishPacket{}, false
	}
	for _, c := range topicBytes {
		if c < 0x20 || c == 0x7f {
			return mqttPublishPacket{}, false
		}
	}
	pos += topicLen
	var pktID uint16
	if qos > 0 {
		if pos+2 > len(raw) {
			return mqttPublishPacket{}, false
		}
		pktID = binary.BigEndian.Uint16(raw[pos : pos+2])
		pos += 2
	}
	return mqttPublishPacket{
		qos:     qos,
		retain:  retain,
		topic:   string(topicBytes),
		pktID:   pktID,
		payload: raw[pos:],
	}, true
}

// decodeMQTTPublishSpan decodes the leading MQTT PUBLISH packet header at
// raw[0:] and returns the total byte length of that single PUBLISH packet
// (header + remaining length) if it is a valid single MQTT PUBLISH packet.
func decodeMQTTPublishSpan(raw []byte) (int, bool) {
	if len(raw) < 5 || (raw[0]&0xf0) != 0x30 {
		return 0, false
	}
	if ((raw[0] >> 1) & 0x03) > 2 {
		return 0, false
	}
	remLen := 0
	mult := 1
	pos := 1
	for {
		if pos >= len(raw) || pos > 4 {
			return 0, false
		}
		b := raw[pos]
		pos++
		remLen += int(b&0x7f) * mult
		if (b & 0x80) == 0 {
			break
		}
		mult *= 128
	}
	span := pos + remLen
	if remLen < 3 || span > len(raw) {
		return 0, false
	}
	if _, ok := parseMQTTPublishPacket(raw[:span]); !ok {
		return 0, false
	}
	return span, true
}

// stripTrailingMQTTPingReq removes one or more trailing MQTT PINGREQ frames
// (0xC0 0x00) coalesced strictly AFTER a complete leading MQTT PUBLISH packet
// in the same TCP write, without ever stripping bytes inside a PUBLISH payload.
func stripTrailingMQTTPingReq(raw []byte) []byte {
	span, ok := decodeMQTTPublishSpan(raw)
	if !ok || span >= len(raw) {
		return raw
	}
	tail := raw[span:]
	for len(tail) >= 2 && tail[len(tail)-2] == 0xc0 && tail[len(tail)-1] == 0x00 {
		tail = tail[:len(tail)-2]
	}
	if len(tail) == 0 {
		return raw[:span]
	}
	return raw
}

// startsWithMQTTPublishPacket reports whether raw begins with a valid MQTT
// PUBLISH packet (used to detect coalesced [P1, P2,...] frames so they defer
// cleanly to the multi-publish splitter instead of refusing on packet type).
func startsWithMQTTPublishPacket(raw []byte) bool {
	_, ok := decodeMQTTPublishSpan(raw)
	return ok
}

func startsWithSTOMPSendFrame(raw []byte) bool {
	for len(raw) > 0 && (raw[0] == '\n' || raw[0] == '\r') {
		raw = raw[1:]
	}
	return bytes.HasPrefix(raw, []byte("SEND\n")) || bytes.HasPrefix(raw, []byte("SEND\r\n"))
}

func isAllASCIILetterStr(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

func isSimpleCodeChars(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' && c != ':' {
			return false
		}
	}
	return true
}

func isPrefixPlusShortDigits(s string) bool {
	if len(s) < 3 || len(s) > 32 {
		return false
	}
	sepIdx := strings.LastIndexAny(s, "-_:")
	if sepIdx <= 0 || sepIdx >= len(s)-1 {
		return false
	}
	prefix := s[:sepIdx]
	suffix := s[sepIdx+1:]
	if len(suffix) == 0 || len(suffix) > 6 || !isAllASCIIDigits(suffix) {
		return false
	}
	hasAlpha := false
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasAlpha = true
		} else if (c < '0' || c > '9') && c != '-' && c != '_' && c != ':' {
			return false
		}
	}
	return hasAlpha
}

// isStrictWriteRefusableValue reports whether two unrecognized changing values
// inside a strict MQTT PUBLISH or STOMP SEND write are plain words, plain
// numbers, or short business codes that must be refused, rather than opaque
// random IDs/tokens (nanoid, cuid, hex8, base36, prefixed random IDs, K8s pod
// names, epoch-ms order IDs, base64/JWT blobs, reset-link HTML/URLs, or
// comma-separated ID permutations).
func parseGenericDatedOrderPrefix(s string) (prefix string, ok bool) {
	if len(s) < 12 || len(s) > 40 {
		return "", false
	}
	firstSep := strings.IndexAny(s, "-_:")
	if firstSep <= 0 || firstSep > 12 {
		return "", false
	}
	pref := s[:firstSep]
	for i := 0; i < len(pref); i++ {
		c := pref[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return "", false
		}
	}
	rest := s[firstSep+1:]
	if len(rest) < 10 {
		return "", false
	}
	// Match YYYYMMDD followed by separator and 1..10 digits (e.g. ORD-20261229-1001).
	datePart := rest[:8]
	if !isAllASCIIDigits(datePart) {
		return "", false
	}
	yr := int(datePart[0]-'0')*1000 + int(datePart[1]-'0')*100 + int(datePart[2]-'0')*10 + int(datePart[3]-'0')
	mo := int(datePart[4]-'0')*10 + int(datePart[5]-'0')
	dy := int(datePart[6]-'0')*10 + int(datePart[7]-'0')
	if yr < 2000 || yr > 2100 || mo < 1 || mo > 12 || dy < 1 || dy > 31 {
		return "", false
	}
	sep := rest[8]
	if sep != '-' && sep != '_' && sep != ':' {
		return "", false
	}
	seq := rest[9:]
	if len(seq) == 0 || len(seq) > 10 || !isAllASCIIDigits(seq) {
		return "", false
	}
	return strings.ToLower(pref), true
}

func isGenericDatedOrderValue(s string) bool {
	_, ok := parseGenericDatedOrderPrefix(s)
	return ok
}

func isGenericDatedOrderPair(recVal, liveVal string) bool {
	rp, okR := parseGenericDatedOrderPrefix(recVal)
	if !okR {
		return false
	}
	lp, okL := parseGenericDatedOrderPrefix(liveVal)
	return okL && rp == lp
}

func isStrictWriteRefusableValue(recVal, liveVal string) bool {
	if recVal == "" || liveVal == "" {
		return true
	}
	if isGenericDatedOrderPair(recVal, liveVal) {
		return false
	}
	if strings.Contains(recVal, ",") && strings.Contains(liveVal, ",") {
		rp := strings.Split(recVal, ",")
		lp := strings.Split(liveVal, ",")
		if len(rp) == len(lp) && len(rp) >= 2 {
			counts := make(map[string]int, len(rp))
			for _, p := range rp {
				counts[strings.TrimSpace(p)]++
			}
			same := true
			for _, p := range lp {
				k := strings.TrimSpace(p)
				if counts[k] == 0 {
					same = false
					break
				}
				counts[k]--
			}
			if same {
				return false
			}
		}
	}
	if isPlainNumericWord(recVal) && isPlainNumericWord(liveVal) {
		return true
	}
	if isAllASCIILetterStr(recVal) && isAllASCIILetterStr(liveVal) {
		return true
	}
	if len(recVal) <= 6 && len(liveVal) <= 6 && isSimpleCodeChars(recVal) && isSimpleCodeChars(liveVal) {
		return true
	}
	if isPrefixPlusShortDigits(recVal) && isPrefixPlusShortDigits(liveVal) {
		return true
	}
	return false
}

func extractStrictWriteTarget(raw []byte) (protoKind uint8, targetKey string, ok bool) {
	if pkt, pok := parseMQTTPublishPacket(stripTrailingMQTTPingReq(raw)); pok {
		return 1, pkt.topic, true
	}
	if sf, sok := parseSTOMPSendFrame(raw); sok {
		return 2, sf.destination, true
	}
	return 0, "", false
}

func isStrictWriteFreeTextMock(raw []byte, protoKind uint8, targetKey string) bool {
	var body []byte
	if protoKind == 1 {
		pkt, ok := parseMQTTPublishPacket(stripTrailingMQTTPingReq(raw))
		if !ok || pkt.topic != targetKey {
			return false
		}
		body = pkt.payload
	} else {
		sf, ok := parseSTOMPSendFrame(raw)
		if !ok || sf.destination != targetKey {
			return false
		}
		body = sf.body
	}
	if len(body) == 0 || !utf8.Valid(body) {
		return false
	}
	if isGenericFreeTextPayload(body) {
		return true
	}
	_, _, _, okHdr := splitHeaderPrefixedFreeText(body)
	return okHdr
}

func advanceSkippedFreeTextCursor(tcsMocks []*models.Mock, echo *genericDynamicEchoState, echoEpoch uint64, scopeKey genericDynamicScopeKey, hasScope bool, livePrep *preparedGenericPayload, skipFn func(*models.Mock) bool) {
	protoKind, targetKey, ok := extractStrictWriteTarget(livePrep.raw)
	if !ok || !isStrictWriteFreeTextMock(livePrep.raw, protoKind, targetKey) {
		return
	}
	var firstName string
	freeTextCount := 0
	for _, m := range tcsMocks {
		if m == nil || len(m.Spec.GenericRequests) == 0 {
			continue
		}
		if skipFn != nil && skipFn(m) {
			continue
		}
		if echo.isSkippedFreeText(scopeKey, hasScope, m.Name) {
			continue
		}
		rp := echo.getOrPrepareCandidate(m, echoEpoch)
		if rp == nil || len(rp.raw) == 0 {
			continue
		}
		if !isStrictWriteFreeTextMock(rp.raw, protoKind, targetKey) {
			continue
		}
		if firstName == "" {
			firstName = m.Name
		}
		freeTextCount++
		if freeTextCount >= 2 {
			echo.markSkippedFreeText(scopeKey, hasScope, firstName)
			return
		}
	}
}

func isGenericDistinctMultiWordProse(recVal, liveVal string) bool {
	if !hasAtLeastThreeWords(recVal) || !hasAtLeastThreeWords(liveVal) {
		return false
	}
	rToks := strings.Fields(recVal)
	lToks := strings.Fields(liveVal)
	if len(rToks) == len(lToks) {
		eq := 0
		for i := range rToks {
			if rToks[i] == lToks[i] {
				eq++
			}
		}
		if eq*2 >= len(rToks) {
			return false
		}
	}
	return true
}

func splitHeaderPrefixedFreeText(b []byte) (headers []textLinePart, sep string, body []byte, ok bool) {
	if len(b) < 20 {
		return nil, "", nil, false
	}
	lines := splitLinesPreserveEOL(string(b))
	if len(lines) < 3 {
		return nil, "", nil, false
	}
	off := 0
	for i, ln := range lines {
		lineBytes := len(ln.body) + len(ln.eol)
		trim := strings.TrimSpace(ln.body)
		if i > 0 && (trim == "" || trim == "---") {
			bodyStart := off + lineBytes
			if bodyStart >= len(b) {
				return nil, "", nil, false
			}
			rest := b[bodyStart:]
			if !hasAtLeastThreeWords(string(bytes.TrimSpace(rest))) {
				return nil, "", nil, false
			}
			return lines[:i], trim, rest, true
		}
		if _, _, isHdr := splitHeaderLine(ln.body); !isHdr {
			return nil, "", nil, false
		}
		off += lineBytes
	}
	return nil, "", nil, false
}

func hasAtLeastThreeWords(s string) bool {
	if len(s) < 16 {
		return false
	}
	words := 0
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		isWS := c == ' ' || c == '\t' || c == '\n' || c == '\r'
		if isWS {
			inWord = false
		} else if !inWord {
			inWord = true
			words++
			if words >= 3 {
				return true
			}
		}
	}
	return false
}

func isGenericFreeTextPayload(b []byte) bool {
	if len(b) < 16 {
		return false
	}
	s := string(b)
	firstLine := s
	if nl := strings.IndexAny(s, "\r\n"); nl >= 0 {
		firstLine = s[:nl]
	}
	if _, _, isHdr := splitHeaderLine(firstLine); isHdr {
		return false
	}
	if !hasAtLeastThreeWords(s) {
		return false
	}
	if !bytes.ContainsAny(b, "\r\n") && !strings.ContainsAny(s, ".,;!?") {
		fields := strings.Fields(s)
		if len(fields) >= 2 && isKnownOrUpperCommandVerb(fields[0]) && allPlainCommandArgTokens(fields[1:]) {
			return false
		}
	}
	return true
}

// isLoginSecretFromOpenTestRequest reports whether a changed login secret or
// password stands in the open test's own inbound request (e.g. a user signing
// in with a different password) rather than coming from the environment / CI
// configuration. When it stands in the open test's inbound request, a changed
// password stays refused; otherwise it is served with one notice.
func isLoginSecretFromOpenTestRequest(sess *dynamicMatchSession, liveSecret string) bool {
	if sess == nil || liveSecret == "" || sess.opts.IsInboundFieldValue == nil {
		return false
	}
	for _, field := range []string{
		"password", "passcode", "credentials", "secret", "passwd", "pwd",
		"pass", "new_password", "user_password", "pin", "bind_dn",
	} {
		if sess.opts.IsInboundFieldValue(field, liveSecret) {
			return true
		}
	}
	return false
}

// isAMQPSASLSecretFromOpenTestRequest checks whether an AMQP SASL response
// password (PLAIN \x00user\x00pass or raw UTF-8 response) stands in the open
// test's own inbound request.
func isAMQPSASLSecretFromOpenTestRequest(sess *dynamicMatchSession, resp []byte) bool {
	if sess == nil || len(resp) == 0 {
		return false
	}
	if parts := bytes.Split(resp, []byte{0x00}); len(parts) >= 3 {
		pass := parts[len(parts)-1]
		if len(pass) > 0 && utf8.Valid(pass) && isLoginSecretFromOpenTestRequest(sess, string(pass)) {
			return true
		}
	}
	if utf8.Valid(resp) && isLoginSecretFromOpenTestRequest(sess, string(resp)) {
		return true
	}
	return false
}

type ldapBindRequest struct {
	version  int
	dn       string
	authKind byte
	secret   []byte
	controls []byte
}

func parseLDAPBindRequest(raw []byte) (ldapBindRequest, bool) {
	if len(raw) < 10 || raw[0] != 0x30 {
		return ldapBindRequest{}, false
	}
	seqLen, pos, ok := parseBERLength(raw, 1)
	if !ok || pos+seqLen != len(raw) {
		return ldapBindRequest{}, false
	}
	if pos >= len(raw) || raw[pos] != 0x02 {
		return ldapBindRequest{}, false
	}
	idLen, idStart, ok := parseBERLength(raw, pos+1)
	if !ok || idLen < 1 || idLen > 4 || idStart+idLen >= len(raw) || raw[idStart]&0x80 != 0 {
		return ldapBindRequest{}, false
	}
	opPos := idStart + idLen
	if opPos >= len(raw) || raw[opPos] != 0x60 {
		return ldapBindRequest{}, false
	}
	opLen, p, ok := parseBERLength(raw, opPos+1)
	if !ok || p+opLen > len(raw) {
		return ldapBindRequest{}, false
	}
	opEnd := p + opLen
	controls := raw[opEnd:]

	// BindRequest version: INTEGER (0x02)
	if p >= opEnd || raw[p] != 0x02 {
		return ldapBindRequest{}, false
	}
	vLen, vStart, ok := parseBERLength(raw, p+1)
	if !ok || vLen != 1 || vStart+vLen > opEnd {
		return ldapBindRequest{}, false
	}
	ver := int(raw[vStart])
	if ver < 1 || ver > 3 {
		return ldapBindRequest{}, false
	}
	p = vStart + vLen

	// BindRequest name (LDAPDN): OCTET STRING (0x04)
	if p >= opEnd || raw[p] != 0x04 {
		return ldapBindRequest{}, false
	}
	dnLen, dnStart, ok := parseBERLength(raw, p+1)
	if !ok || dnStart+dnLen > opEnd || !utf8.Valid(raw[dnStart:dnStart+dnLen]) {
		return ldapBindRequest{}, false
	}
	dn := string(raw[dnStart : dnStart+dnLen])
	p = dnStart + dnLen

	// AuthenticationChoice: simple [0] (0x80) or sasl [3] (0xa3)
	if p >= opEnd {
		return ldapBindRequest{}, false
	}
	authKind := raw[p]
	if authKind != 0x80 && authKind != 0xa3 {
		return ldapBindRequest{}, false
	}
	aLen, aStart, ok := parseBERLength(raw, p+1)
	if !ok || aStart+aLen != opEnd {
		return ldapBindRequest{}, false
	}
	return ldapBindRequest{
		version:  ver,
		dn:       dn,
		authKind: authKind,
		secret:   raw[aStart:opEnd],
		controls: controls,
	}, true
}

func extractLDAPSASLCreds(sasl []byte) []byte {
	if len(sasl) < 2 || sasl[0] != 0x04 {
		return sasl
	}
	mLen, mStart, ok := parseBERLength(sasl, 1)
	if !ok || mStart+mLen > len(sasl) {
		return sasl
	}
	p := mStart + mLen
	if p >= len(sasl) || sasl[p] != 0x04 {
		return nil
	}
	cLen, cStart, ok := parseBERLength(sasl, p+1)
	if !ok || cStart+cLen != len(sasl) {
		return sasl
	}
	return sasl[cStart : cStart+cLen]
}

func matchLDAPBindPayloads(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	recB, okR := parseLDAPBindRequest(recRaw)
	liveB, okL := parseLDAPBindRequest(liveRaw)
	if !okR || !okL {
		return false, genericMatchVerdict{}
	}
	if recB.version != liveB.version || recB.authKind != liveB.authKind {
		return true, refuseGeneric(reasonMeaningHeader, "ldap_bind_auth")
	}
	if !bytes.Equal(recB.controls, liveB.controls) {
		sess.markUnclear("ldap_controls", "ldap_bind_controls")
	}
	if recB.dn == liveB.dn {
		if liveB.dn != "" {
			sess.noteEqualLeaf("ldap_bind_dn", liveB.dn)
		}
	} else {
		if isLoginSecretFromOpenTestRequest(sess, liveB.dn) {
			return true, refuseGeneric(reasonDynamicVal, "ldap_bind_dn")
		}
		sess.markUnclear("ldap_bind_dn", "ldap_bind_auth")
	}
	if bytes.Equal(recB.secret, liveB.secret) {
		if len(liveB.secret) > 0 {
			if utf8.Valid(liveB.secret) {
				sess.noteEqualLeaf("ldap_bind_password", string(liveB.secret))
			} else {
				sess.equalLeafCount++
			}
		}
	} else {
		liveCred := liveB.secret
		if liveB.authKind == 0xa3 {
			liveCred = extractLDAPSASLCreds(liveB.secret)
		}
		if len(liveCred) > 0 && utf8.Valid(liveCred) && isLoginSecretFromOpenTestRequest(sess, string(liveCred)) {
			return true, refuseGeneric(reasonDynamicVal, "ldap_bind_password")
		}
		sess.markUnclear("ldap_bind_password", "ldap_bind_auth")
	}
	if sess.anyUnclear {
		return true, unclearVerdict(sess.unclearField)
	}
	if sess.usedDyn {
		return true, appMadeVerdict()
	}
	return true, sameVerdict()
}

type stompConnectFrame struct {
	headers []stompHeaderPair
}

func parseSTOMPConnectFrame(raw []byte) (stompConnectFrame, bool) {
	for len(raw) > 0 && (raw[0] == '\n' || raw[0] == '\r') {
		raw = raw[1:]
	}
	var rest []byte
	switch {
	case bytes.HasPrefix(raw, []byte("CONNECT\n")):
		rest = raw[8:]
	case bytes.HasPrefix(raw, []byte("CONNECT\r\n")):
		rest = raw[9:]
	case bytes.HasPrefix(raw, []byte("STOMP\n")):
		rest = raw[6:]
	case bytes.HasPrefix(raw, []byte("STOMP\r\n")):
		rest = raw[7:]
	default:
		return stompConnectFrame{}, false
	}
	hdrBytes, afterSep, sepOK := splitSTOMPHeaderBody(rest)
	if !sepOK {
		return stompConnectFrame{}, false
	}
	var hdrs []stompHeaderPair
	for len(hdrBytes) > 0 {
		var line []byte
		if nl := bytes.IndexByte(hdrBytes, '\n'); nl >= 0 {
			line = hdrBytes[:nl]
			hdrBytes = hdrBytes[nl+1:]
		} else {
			line = hdrBytes
			hdrBytes = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			continue
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			return stompConnectFrame{}, false
		}
		hdrs = append(hdrs, stompHeaderPair{
			name: string(line[:colon]),
			val:  string(line[colon+1:]),
		})
	}
	nul := bytes.IndexByte(afterSep, 0x00)
	if nul != 0 {
		return stompConnectFrame{}, false
	}
	for _, b := range afterSep[1:] {
		if b != '\n' && b != '\r' {
			return stompConnectFrame{}, false
		}
	}
	return stompConnectFrame{headers: hdrs}, true
}

func isSTOMPConnectSoftHeader(name string) bool {
	return strings.EqualFold(name, "login") || strings.EqualFold(name, "passcode") || strings.EqualFold(name, "host")
}

func matchSTOMPConnectPayloads(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	recF, okR := parseSTOMPConnectFrame(recRaw)
	liveF, okL := parseSTOMPConnectFrame(liveRaw)
	if !okR && !okL {
		return false, genericMatchVerdict{}
	}
	if okR != okL {
		return true, refuseGeneric(reasonCommand, "stomp_connect")
	}
	usedLive := make([]bool, len(liveF.headers))
	for _, rh := range recF.headers {
		matchIdx := -1
		for j, lh := range liveF.headers {
			if !usedLive[j] && strings.EqualFold(rh.name, lh.name) {
				matchIdx = j
				break
			}
		}
		if matchIdx < 0 {
			if isSTOMPConnectSoftHeader(rh.name) {
				sess.markUnclear(rh.name, "stomp_connect_auth")
				continue
			}
			return true, refuseGeneric(reasonKeyMismatch, rh.name)
		}
		usedLive[matchIdx] = true
		lh := liveF.headers[matchIdx]
		if rh.val == lh.val {
			sess.noteEqualLeaf(rh.name, lh.val)
			continue
		}
		if isSTOMPConnectSoftHeader(rh.name) {
			if strings.EqualFold(rh.name, "passcode") && isLoginSecretFromOpenTestRequest(sess, lh.val) {
				return true, refuseGeneric(reasonDynamicVal, "passcode")
			}
			sess.markUnclear(rh.name, "stomp_connect_auth")
			continue
		}
		if strings.EqualFold(rh.name, "receipt") {
			sess.usedDyn = true
			sess.dynCount++
			continue
		}
		if v := matchTokenOrSegmented(sess, rh.name, rh.val, lh.val); v.isRefused() || sess.aborted {
			return true, v
		}
	}
	for j, lh := range liveF.headers {
		if usedLive[j] {
			continue
		}
		if isSTOMPConnectSoftHeader(lh.name) {
			if strings.EqualFold(lh.name, "passcode") && isLoginSecretFromOpenTestRequest(sess, lh.val) {
				return true, refuseGeneric(reasonDynamicVal, "passcode")
			}
			sess.markUnclear(lh.name, "stomp_connect_auth")
			continue
		}
		return true, refuseGeneric(reasonKeyMismatch, lh.name)
	}
	if sess.anyUnclear {
		return true, unclearVerdict(sess.unclearField)
	}
	if sess.usedDyn {
		return true, appMadeVerdict()
	}
	return true, sameVerdict()
}

type mqttConnectPacket struct {
	protoName   string
	protoLevel  byte
	flags       byte
	keepAlive   uint16
	props       []byte
	clientID    string
	hasWill     bool
	willProps   []byte
	willTopic   string
	willPayload []byte
	hasUser     bool
	username    string
	hasPass     bool
	password    []byte
}

func readMQTTVarint(b []byte, pos int) (int, int, bool) {
	remLen, mult := 0, 1
	for i := 0; i < 4; i++ {
		if pos >= len(b) {
			return 0, pos, false
		}
		enc := b[pos]
		pos++
		remLen += int(enc&0x7f) * mult
		if enc&0x80 == 0 {
			return remLen, pos, true
		}
		mult *= 128
	}
	return 0, pos, false
}

func readMQTTBinString(b []byte, pos int) ([]byte, int, bool) {
	if len(b)-pos < 2 {
		return nil, pos, false
	}
	n := int(binary.BigEndian.Uint16(b[pos : pos+2]))
	pos += 2
	if len(b)-pos < n {
		return nil, pos, false
	}
	return b[pos : pos+n], pos + n, true
}

func parseMQTTConnectPacket(raw []byte) (mqttConnectPacket, bool) {
	if len(raw) < 12 || raw[0] != 0x10 {
		return mqttConnectPacket{}, false
	}
	remLen, pos, ok := readMQTTVarint(raw, 1)
	if !ok || pos+remLen != len(raw) {
		return mqttConnectPacket{}, false
	}
	protoBytes, pos, ok := readMQTTBinString(raw, pos)
	if !ok {
		return mqttConnectPacket{}, false
	}
	protoName := string(protoBytes)
	if protoName != "MQTT" && protoName != "MQIsdp" {
		return mqttConnectPacket{}, false
	}
	if len(raw)-pos < 4 {
		return mqttConnectPacket{}, false
	}
	protoLevel := raw[pos]
	if protoLevel != 3 && protoLevel != 4 && protoLevel != 5 {
		return mqttConnectPacket{}, false
	}
	flags := raw[pos+1]
	if flags&0x01 != 0 {
		return mqttConnectPacket{}, false
	}
	keepAlive := binary.BigEndian.Uint16(raw[pos+2 : pos+4])
	pos += 4

	var props []byte
	if protoLevel == 5 {
		propLen, next, okP := readMQTTVarint(raw, pos)
		if !okP || len(raw)-next < propLen {
			return mqttConnectPacket{}, false
		}
		props = raw[next : next+propLen]
		pos = next + propLen
	}

	cidBytes, pos, ok := readMQTTBinString(raw, pos)
	if !ok || !utf8.Valid(cidBytes) {
		return mqttConnectPacket{}, false
	}
	out := mqttConnectPacket{
		protoName:  protoName,
		protoLevel: protoLevel,
		flags:      flags,
		keepAlive:  keepAlive,
		props:      props,
		clientID:   string(cidBytes),
		hasWill:    flags&0x04 != 0,
		hasUser:    flags&0x80 != 0,
		hasPass:    flags&0x40 != 0,
	}
	if out.hasWill {
		if protoLevel == 5 {
			wPropLen, next, okW := readMQTTVarint(raw, pos)
			if !okW || len(raw)-next < wPropLen {
				return mqttConnectPacket{}, false
			}
			out.willProps = raw[next : next+wPropLen]
			pos = next + wPropLen
		}
		wtBytes, next, okT := readMQTTBinString(raw, pos)
		if !okT || !utf8.Valid(wtBytes) {
			return mqttConnectPacket{}, false
		}
		out.willTopic = string(wtBytes)
		pos = next
		wpBytes, next, okP := readMQTTBinString(raw, pos)
		if !okP {
			return mqttConnectPacket{}, false
		}
		out.willPayload = wpBytes
		pos = next
	}
	if out.hasUser {
		uBytes, next, okU := readMQTTBinString(raw, pos)
		if !okU || !utf8.Valid(uBytes) {
			return mqttConnectPacket{}, false
		}
		out.username = string(uBytes)
		pos = next
	}
	if out.hasPass {
		pBytes, next, okP := readMQTTBinString(raw, pos)
		if !okP {
			return mqttConnectPacket{}, false
		}
		out.password = pBytes
		pos = next
	}
	if pos != len(raw) {
		return mqttConnectPacket{}, false
	}
	return out, true
}

func matchMQTTConnectPayloads(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	recC, okR := parseMQTTConnectPacket(recRaw)
	liveC, okL := parseMQTTConnectPacket(liveRaw)
	if !okR && !okL {
		return false, genericMatchVerdict{}
	}
	if okR != okL {
		return true, refuseGeneric(reasonCommand, "mqtt_connect")
	}
	if recC.protoName != liveC.protoName || recC.protoLevel != liveC.protoLevel {
		return true, refuseGeneric(reasonCommand, "mqtt_protocol")
	}
	if (recC.flags & 0x3f) != (liveC.flags & 0x3f) {
		return true, refuseGeneric(reasonMeaningHeader, "mqtt_connect_flags")
	}
	if recC.keepAlive == liveC.keepAlive {
		sess.equalLeafCount++
	} else {
		sess.markUnclear("keep_alive", "mqtt_connect_auth")
	}
	if bytes.Equal(recC.props, liveC.props) {
		if len(recC.props) > 0 {
			sess.equalLeafCount++
		}
	} else {
		sess.markUnclear("mqtt_properties", "mqtt_connect_auth")
	}
	if recC.hasWill {
		if !bytes.Equal(recC.willProps, liveC.willProps) {
			sess.markUnclear("will_properties", "mqtt_connect_auth")
		}
		if recC.willTopic == liveC.willTopic {
			if liveC.willTopic != "" {
				sess.noteEqualLeaf("will_topic", liveC.willTopic)
			}
		} else if v := matchTokenOrSegmented(sess, "will_topic", recC.willTopic, liveC.willTopic); v.isRefused() || sess.aborted {
			return true, v
		}
		if bytes.Equal(recC.willPayload, liveC.willPayload) {
			if len(liveC.willPayload) > 0 {
				sess.equalLeafCount++
			}
		} else if utf8.Valid(recC.willPayload) && utf8.Valid(liveC.willPayload) {
			if v := matchTokenOrSegmented(sess, "will_payload", string(recC.willPayload), string(liveC.willPayload)); v.isRefused() || sess.aborted {
				return true, v
			}
		} else {
			sess.markUnclear("will_payload", "binary_frame_diff")
		}
	}
	if recC.clientID == liveC.clientID {
		if liveC.clientID != "" {
			sess.noteEqualLeaf("client_id", liveC.clientID)
		}
	} else {
		sess.markUnclear("client_id", "mqtt_connect_auth")
	}
	if recC.hasUser && liveC.hasUser && recC.username == liveC.username {
		if liveC.username != "" {
			sess.noteEqualLeaf("username", liveC.username)
		}
	} else if recC.hasUser || liveC.hasUser {
		sess.markUnclear("username", "mqtt_connect_auth")
	}
	if recC.hasPass && liveC.hasPass && bytes.Equal(recC.password, liveC.password) {
		if len(liveC.password) > 0 {
			if utf8.Valid(liveC.password) {
				sess.noteEqualLeaf("password", string(liveC.password))
			} else {
				sess.equalLeafCount++
			}
		}
	} else if recC.hasPass || liveC.hasPass {
		if liveC.hasPass && len(liveC.password) > 0 && utf8.Valid(liveC.password) && isLoginSecretFromOpenTestRequest(sess, string(liveC.password)) {
			return true, refuseGeneric(reasonDynamicVal, "password")
		}
		sess.markUnclear("password", "mqtt_connect_auth")
	}
	if sess.anyUnclear {
		return true, unclearVerdict(sess.unclearField)
	}
	if sess.usedDyn {
		return true, appMadeVerdict()
	}
	return true, sameVerdict()
}

type stompHeaderPair struct {
	name string
	val  string
}

type stompSendFrame struct {
	destination string
	headers     []stompHeaderPair
	body        []byte
}

func parseSTOMPSendFrame(raw []byte) (stompSendFrame, bool) {
	for len(raw) > 0 && (raw[0] == '\n' || raw[0] == '\r') {
		raw = raw[1:]
	}
	var rest []byte
	switch {
	case bytes.HasPrefix(raw, []byte("SEND\n")):
		rest = raw[5:]
	case bytes.HasPrefix(raw, []byte("SEND\r\n")):
		rest = raw[6:]
	default:
		return stompSendFrame{}, false
	}
	// STOMP 1.2 frame ends with NUL (0x00) optionally followed by EOLs.
	// Reject coalesced multi-frame writes ([S1, S2]) by splitting at the first
	// frame boundary (content-length when present, else first NUL).
	hdrBytes, afterSep, sepOK := splitSTOMPHeaderBody(rest)
	if !sepOK {
		return stompSendFrame{}, false
	}
	var hdrs []stompHeaderPair
	dest := ""
	contentLen := -1
	for len(hdrBytes) > 0 {
		var line []byte
		if nl := bytes.IndexByte(hdrBytes, '\n'); nl >= 0 {
			line = hdrBytes[:nl]
			hdrBytes = hdrBytes[nl+1:]
		} else {
			line = hdrBytes
			hdrBytes = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			continue
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			return stompSendFrame{}, false
		}
		name := string(line[:colon])
		val := string(line[colon+1:])
		if strings.EqualFold(name, "content-length") && isPlainNumericWord(strings.TrimSpace(val)) {
			if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n >= 0 {
				contentLen = n
			}
			continue
		}
		if strings.EqualFold(name, "destination") && dest == "" {
			dest = val
		}
		hdrs = append(hdrs, stompHeaderPair{name: name, val: val})
	}
	var bodyBytes []byte
	var tail []byte
	if contentLen >= 0 {
		if contentLen >= len(afterSep) || afterSep[contentLen] != 0x00 {
			return stompSendFrame{}, false
		}
		bodyBytes = afterSep[:contentLen]
		tail = afterSep[contentLen+1:]
	} else {
		nul := bytes.IndexByte(afterSep, 0x00)
		if nul < 0 {
			return stompSendFrame{}, false
		}
		bodyBytes = afterSep[:nul]
		tail = afterSep[nul+1:]
	}
	for _, b := range tail {
		if b != '\n' && b != '\r' {
			return stompSendFrame{}, false
		}
	}
	return stompSendFrame{
		destination: dest,
		headers:     hdrs,
		body:        bodyBytes,
	}, true
}

func splitSTOMPHeaderBody(b []byte) (hdr, body []byte, ok bool) {
	if len(b) > 0 && b[0] == '\n' {
		return nil, b[1:], true
	}
	if len(b) > 1 && b[0] == '\r' && b[1] == '\n' {
		return nil, b[2:], true
	}
	iLF := bytes.Index(b, []byte("\n\n"))
	iCRLF := bytes.Index(b, []byte("\r\n\r\n"))
	switch {
	case iLF >= 0 && (iCRLF < 0 || iLF < iCRLF):
		return b[:iLF], b[iLF+2:], true
	case iCRLF >= 0:
		return b[:iCRLF], b[iCRLF+4:], true
	default:
		return nil, nil, false
	}
}

func matchGenericFreeTextBody(sess *dynamicMatchSession, fieldName, recStr, liveStr string) genericMatchVerdict {
	if !isGenericDistinctMultiWordProse(recStr, liveStr) {
		rToks := strings.Fields(recStr)
		lToks := strings.Fields(liveStr)
		if len(rToks) == len(lToks) && len(rToks) > 0 {
			for i := range rToks {
				if rToks[i] == lToks[i] {
					sess.noteEqualLeaf(fieldName, rToks[i])
					continue
				}
				hint := inferFieldHint(rToks, i)
				if hint == "" {
					hint = fieldName
				}
				if v := matchTokenOrSegmented(sess, hint, rToks[i], lToks[i]); v.isRefused() || sess.aborted {
					return v
				}
			}
			if sess.anyUnclear {
				return unclearVerdict(sess.unclearField)
			}
			if sess.usedDyn {
				return appMadeVerdict()
			}
			return sameVerdict()
		}
		return sess.matchDynamicValue(fieldName, recStr, liveStr)
	}
	if sess.opts.IsKnownValue != nil && (sess.opts.IsKnownValue(recStr) || sess.opts.IsKnownValue(liveStr)) {
		return sess.matchDynamicValue(fieldName, recStr, liveStr)
	}
	if sess.opts.IsKnownRecordedValue != nil && sess.opts.IsKnownRecordedValue(liveStr) {
		return sess.matchDynamicValue(fieldName, recStr, liveStr)
	}
	if hasDifferingKnownProseToken(recStr, liveStr, sess.opts) {
		if sess.noiseChecker != nil && sess.noiseChecker.IsNoisy(recStr) {
			sess.maskedInlineCount++
			return sess.markUnclear(fieldName, "masked_inline_value")
		}
		return refuseGeneric(reasonDynamicVal, fieldName)
	}
	v := sess.matchDynamicValue(fieldName, recStr, liveStr)
	if !v.isRefused() {
		if v.kind == verdictUnclear && (sess.unclearReason == "" || sess.unclearReason == "unrecognized changing value" || sess.unclearReason == "origin index is incomplete" || sess.unclearReason == genericReasonMostlyDifferentText) {
			sess.unclearReason = "free_text_body"
		}
		return v
	}
	sess.dynCount++
	return sess.markUnclearLeaf(fieldName, "free_text_body", liveStr)
}

func hasDifferingKnownProseToken(recStr, liveStr string, opts dynamicval.Options) bool {
	if opts.IsKnownValue == nil && opts.IsKnownRecordedValue == nil {
		return false
	}
	if opts.IsInboundPairMatch(recStr, liveStr) {
		return false
	}
	const trimCut = ".,;:!?()[]{}\"'<>"
	isStructuredKnownToken := func(tok string) bool {
		if len(tok) < 3 {
			return false
		}
		// Calendar dates/timestamps are never known values; short plain numbers
		// (e.g. HTTP status codes, percentages, counts) are not structured IDs.
		if isDateOrTimeLeaf(tok) || dateTimeShapeOf(tok) != dtShapeNone {
			return false
		}
		if isPlainNumericWord(tok) && len(tok) < 6 {
			return false
		}
		for i := 0; i < len(tok); i++ {
			c := tok[i]
			if c == '@' || (c >= '0' && c <= '9') {
				return true
			}
		}
		return false
	}
	recSet := make(map[string]struct{}, 32)
	for _, raw := range strings.Fields(recStr) {
		if tok := strings.Trim(raw, trimCut); tok != "" {
			recSet[tok] = struct{}{}
		}
	}
	liveSet := make(map[string]struct{}, 32)
	for _, raw := range strings.Fields(liveStr) {
		tok := strings.Trim(raw, trimCut)
		if tok == "" {
			continue
		}
		liveSet[tok] = struct{}{}
		if _, inRec := recSet[tok]; inRec {
			continue
		}
		if !isStructuredKnownToken(tok) {
			continue
		}
		if (opts.IsKnownValue != nil && opts.IsKnownValue(tok)) ||
			(opts.IsKnownRecordedValue != nil && opts.IsKnownRecordedValue(tok)) {
			return true
		}
	}
	if opts.IsKnownValue != nil {
		for tok := range recSet {
			if _, inLive := liveSet[tok]; !inLive && isStructuredKnownToken(tok) && opts.IsKnownValue(tok) {
				return true
			}
		}
	}
	return false
}

func matchSTOMPSendPayloadsWithPrep(sess *dynamicMatchSession, recPrep, livePrep *preparedGenericPayload) (bool, genericMatchVerdict) {
	if recPrep == nil || livePrep == nil {
		return false, genericMatchVerdict{}
	}
	recF, recBodyPrep, okR := recPrep.getSTOMPBody(false)
	liveF, liveBodyPrep, okL := livePrep.getSTOMPBody(true)
	if !okR && !okL {
		if startsWithSTOMPSendFrame(recPrep.raw) || startsWithSTOMPSendFrame(livePrep.raw) {
			if rUnits, okUR := splitSTOMPSendUnits(recPrep.raw); okUR {
				if lUnits, okUL := splitSTOMPSendUnits(livePrep.raw); okUL && len(rUnits) == len(lUnits) && len(rUnits) >= 2 {
					sess.strictWriteCommand = true
					for i := range rUnits {
						handled, v := matchSTOMPSendPayloadsWithPrep(sess, prepareGenericPayload(rUnits[i], false), prepareGenericPayload(lUnits[i], true))
						if sess.aborted || !handled || v.isRefused() {
							if v.isRefused() || sess.aborted {
								return true, v
							}
							return true, refuseGeneric(reasonCommand, "stomp_joined_unit")
						}
					}
					if sess.anyUnclear {
						return true, unclearVerdict(sess.unclearField)
					}
					if sess.usedDyn {
						return true, appMadeVerdict()
					}
					return true, sameVerdict()
				}
			}
			return true, refuseGeneric(reasonCommand, "stomp_joined_defer")
		}
		return false, genericMatchVerdict{}
	}
	if okR != okL {
		if startsWithSTOMPSendFrame(recPrep.raw) && startsWithSTOMPSendFrame(livePrep.raw) {
			return true, refuseGeneric(reasonCommand, "stomp_joined_defer")
		}
		return true, refuseGeneric(reasonCommand, "stomp_frame_type")
	}
	sess.strictWriteCommand = true
	if len(recF.headers) != len(liveF.headers) {
		return true, refuseGeneric(reasonKeyMismatch, "stomp_headers")
	}
	usedLiveHdr := make([]bool, len(liveF.headers))
	for _, rh := range recF.headers {
		matchIdx := -1
		for j, lh := range liveF.headers {
			if !usedLiveHdr[j] && strings.EqualFold(rh.name, lh.name) {
				matchIdx = j
				break
			}
		}
		if matchIdx < 0 {
			return true, refuseGeneric(reasonKeyMismatch, rh.name)
		}
		usedLiveHdr[matchIdx] = true
		lh := liveF.headers[matchIdx]
		if rh.val == lh.val {
			sess.noteEqualLeaf(rh.name, lh.val)
			continue
		}
		if strings.EqualFold(rh.name, "receipt") {
			sess.usedDyn = true
			sess.dynCount++
			continue
		}
		if v := matchTokenOrSegmented(sess, rh.name, rh.val, lh.val); v.isRefused() || sess.aborted {
			return true, v
		}
	}
	if bytes.Equal(recF.body, liveF.body) {
		if len(liveF.body) > 0 {
			if !reqBytesContainDateCandidate(liveF.body) {
				sess.equalLeafCount++
			} else {
				pp := liveBodyPrep
				if pp == nil {
					pp = prepareGenericPayload(liveF.body, true)
				}
				if pp.isJSON {
					_ = matchJSONNodes(sess, "stomp_body", pp.jsonVal, pp.jsonVal, 0)
				} else if pp.isUTF8 {
					sess.noteEqualLeaf("stomp_body", string(pp.raw))
				}
			}
		}
		if sess.anyUnclear {
			return true, unclearVerdict(sess.unclearField)
		}
		if sess.usedDyn {
			return true, appMadeVerdict()
		}
		return true, sameVerdict()
	}
	if len(recF.body) == 0 || len(liveF.body) == 0 {
		return true, refuseGeneric(reasonKeyMismatch, "stomp_body")
	}
	rp := recBodyPrep
	if rp == nil {
		rp = prepareGenericPayload(recF.body, false)
	}
	lp := liveBodyPrep
	if lp == nil {
		lp = prepareGenericPayload(liveF.body, true)
	}
	if rp.isJSON && lp.isJSON {
		return true, matchJSONNodes(sess, "stomp_body", rp.jsonVal, lp.jsonVal, 0)
	}
	if rp.isJSON != lp.isJSON {
		return true, refuseGeneric(reasonKeyMismatch, "stomp_body")
	}
	if rp.isUTF8 && lp.isUTF8 {
		if isGenericFreeTextPayload(rp.raw) && isGenericFreeTextPayload(lp.raw) {
			return true, matchGenericFreeTextBody(sess, "stomp_body", string(rp.raw), string(lp.raw))
		}
		if rHdrs, rSep, rBody, okR := splitHeaderPrefixedFreeText(rp.raw); okR {
			if lHdrs, lSep, lBody, okL := splitHeaderPrefixedFreeText(lp.raw); okL && rSep == lSep {
				if v := matchStructuredLinesPrepared(sess, rHdrs, lHdrs); v.isRefused() || sess.aborted {
					return true, v
				}
				if bytes.Equal(rBody, lBody) {
					sess.noteEqualLeaf("stomp_body", string(lBody))
					if sess.anyUnclear {
						return true, unclearVerdict(sess.unclearField)
					}
					if sess.usedDyn {
						return true, appMadeVerdict()
					}
					return true, sameVerdict()
				}
				return true, matchGenericFreeTextBody(sess, "stomp_body", string(rBody), string(lBody))
			}
		}
		if !bytes.ContainsAny(rp.raw, " \t\r\n") && !bytes.ContainsAny(lp.raw, " \t\r\n") {
			return true, matchTokenOrSegmented(sess, "stomp_body", string(rp.raw), string(lp.raw))
		}
		return true, matchStructuredLinesPreparedWithMode(sess, rp.getLines(), lp.getLines(), true)
	}
	if rp.isUTF8 != lp.isUTF8 {
		return true, refuseGeneric(reasonCommand, "text_vs_binary")
	}
	if handled, v := matchBinaryFramedTextRuns(sess, rp.raw, lp.raw); handled {
		return true, v
	}
	return true, sess.markUnclear("stomp_body", "binary_frame_diff")
}

func newGenericWriteRandomCodeLookup(db integrations.MockMemDb, tcsMocks []*models.Mock, echo *genericDynamicEchoState, echoEpoch uint64, livePrep *preparedGenericPayload) func(fieldName, liveVal string, opts dynamicval.Options) bool {
	if livePrep == nil {
		return nil
	}
	protoKind, targetKey, ok := extractStrictWriteTarget(livePrep.raw)
	if !ok {
		return nil
	}
	localCache := make(map[string][]string, 4)
	const maxCollectMocks = 256
	collectFieldVals := func(fieldName string) []string {
		if vals, ok := localCache[fieldName]; ok {
			return vals
		}
		cacheKey := strconv.Itoa(int(protoKind)) + "\x00" + targetKey + "\x00" + fieldName
		if echo != nil {
			echo.mu.Lock()
			if echo.epoch == echoEpoch {
				echo.writeCodeMu.Lock()
				vals, ok := echo.writeCodeCache[cacheKey]
				echo.writeCodeMu.Unlock()
				if ok {
					echo.mu.Unlock()
					localCache[fieldName] = vals
					return vals
				}
			}
			echo.mu.Unlock()
		}
		vals := make([]string, 0, 16)
		seenPtrs := make(map[*models.Mock]struct{}, 32)
		seenNames := make(map[string]struct{}, 32)
		seen := 0
		visitMock := func(m *models.Mock) bool {
			if seen >= maxCollectMocks {
				return false
			}
			if m == nil || len(m.Spec.GenericRequests) == 0 {
				return true
			}
			if _, dup := seenPtrs[m]; dup {
				return true
			}
			seenPtrs[m] = struct{}{}
			if m.Name != "" {
				if _, dup := seenNames[m.Name]; dup {
					return true
				}
				seenNames[m.Name] = struct{}{}
			}
			rp := echo.getOrPrepareCandidate(m, echoEpoch)
			if rp == nil || len(rp.raw) == 0 {
				return true
			}
			var body []byte
			if protoKind == 1 {
				pkt, ok := parseMQTTPublishPacket(stripTrailingMQTTPingReq(rp.raw))
				if !ok || pkt.topic != targetKey {
					return true
				}
				body = pkt.payload
			} else {
				sf, ok := parseSTOMPSendFrame(rp.raw)
				if !ok || sf.destination != targetKey {
					return true
				}
				body = sf.body
			}
			seen++
			if len(body) == 0 {
				return true
			}
			if fieldName == "mqtt_payload" || fieldName == "stomp_body" {
				if utf8.Valid(body) && !bytes.ContainsAny(body, " \t\r\n") {
					vals = append(vals, string(body))
				}
				return true
			}
			bp := prepareGenericPayload(body, false)
			if bp != nil && bp.isJSON {
				if sv, ok := findCompiledJSONScalarByKey(bp.jsonVal, fieldName, 0); ok {
					vals = append(vals, sv)
				}
			}
			return true
		}
		for _, m := range tcsMocks {
			if !visitMock(m) {
				break
			}
		}
		if seen < maxCollectMocks && db != nil {
			if st, err := db.GetStartupMocksByKind(models.GENERIC); err == nil {
				for _, m := range st {
					if !visitMock(m) {
						break
					}
				}
			}
		}
		if seen < maxCollectMocks && db != nil {
			if rbr, okRBR := unwrapGenericRootDB(db).(integrations.RecordedBeforeReader); okRBR {
				scanned := 0
				_ = rbr.RangeRecordedBefore(time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), func(m *models.Mock) bool {
					if m == nil || m.Kind != models.GENERIC {
						return true
					}
					scanned++
					if scanned > maxCollectMocks*4 {
						return false
					}
					return visitMock(m)
				})
			}
		}
		if echo != nil {
			echo.mu.Lock()
			if echo.epoch == echoEpoch {
				echo.writeCodeMu.Lock()
				if echo.writeCodeCache == nil {
					echo.writeCodeCache = make(map[string][]string, 16)
				}
				if len(echo.writeCodeCache) < 1024 {
					echo.writeCodeCache[cacheKey] = vals
				}
				echo.writeCodeMu.Unlock()
			}
			echo.mu.Unlock()
		}
		localCache[fieldName] = vals
		return vals
	}
	return func(fieldName, liveVal string, opts dynamicval.Options) bool {
		recVals := collectFieldVals(fieldName)
		if len(recVals) < dynamicval.MinRandomCodeColumnRecordings {
			return false
		}
		fOpts := opts
		fOpts.FieldName = fieldName
		v, _ := dynamicval.MatchRandomCodeColumnVerdict(true, recVals, liveVal, fOpts)
		if v == dynamicval.VerdictUnclear {
			return true
		}
		// Constant-prefix random codes (e.g. "ORD-8F3K2A", "ord_a3f90c12"):
		// verify Rule 1 on the full unstripped values first so known inbound
		// or recorded values can never bypass refusal via prefix stripping.
		if (fOpts.IsKnownValue != nil && fOpts.IsKnownValue(liveVal)) ||
			(fOpts.IsKnownRecordedValue != nil && fOpts.IsKnownRecordedValue(liveVal)) ||
			(fOpts.IsInboundFieldValue != nil && fOpts.IsInboundFieldValue(fieldName, liveVal)) {
			return false
		}
		if sepIdx := strings.IndexAny(liveVal, "-_:"); sepIdx > 0 && sepIdx+1 < len(liveVal) {
			prefix := liveVal[:sepIdx+1]
			stripped := make([]string, 0, len(recVals))
			for _, rv := range recVals {
				if fOpts.IsKnownValue != nil && fOpts.IsKnownValue(rv) {
					continue
				}
				if rest, has := strings.CutPrefix(rv, prefix); has && len(rest) > 0 {
					stripped = append(stripped, rest)
				}
			}
			if len(stripped) >= dynamicval.MinRandomCodeColumnRecordings {
				sv, _ := dynamicval.MatchRandomCodeColumnVerdict(true, stripped, liveVal[len(prefix):], fOpts)
				return sv == dynamicval.VerdictUnclear
			}
		}
		return false
	}
}

func findCompiledJSONScalarByKey(node any, key string, depth int) (string, bool) {
	if depth > 4 || node == nil {
		return "", false
	}
	if dot := strings.LastIndexByte(key, '.'); dot >= 0 && dot+1 < len(key) {
		key = key[dot+1:]
	}
	switch n := node.(type) {
	case *compiledJSONObj:
		if v, exists := n.byKey[key]; exists {
			if s, ok := jsonScalarToString(v); ok {
				return s, true
			}
		}
		for _, c := range n.containers {
			if s, ok := findCompiledJSONScalarByKey(c.val, key, depth+1); ok {
				return s, true
			}
		}
	case []any:
		if len(n) == 1 {
			return findCompiledJSONScalarByKey(n[0], key, depth+1)
		}
	}
	return "", false
}

func isWhoOrBusinessPathSeg(seg string) bool {
	switch strings.ToLower(strings.TrimSpace(seg)) {
	case "tenant", "tenants", "org", "orgs", "organization", "organizations",
		"account", "accounts", "workspace", "workspaces", "namespace", "namespaces",
		"user", "users", "customer", "customers", "team", "teams",
		"env", "environment", "region", "project", "projects",
		"company", "owner", "role", "roles", "status", "state", "tier", "plan":
		return true
	}
	return false
}

// isStrictTopicClientIDChange reports whether recSeg -> liveSeg is a generated
// client/worker ID suffix change (e.g. python-mqtt-583 -> python-mqtt-912 or
// client-a1b2c3d4 -> client-f9e8d7c6) sharing the same >=3-letter prefix under
// a non-WHO parent segment, never matching short/tenant changes like t1 -> t2
// or tenants/acme-1 -> tenants/beta-2.
func isStrictTopicClientIDChange(prevSeg, recSeg, liveSeg string) bool {
	if isWhoOrBusinessPathSeg(prevSeg) {
		return false
	}
	rSep := strings.LastIndexAny(recSeg, "-_")
	lSep := strings.LastIndexAny(liveSeg, "-_")
	if rSep < 3 || rSep != lSep || recSeg[:rSep+1] != liveSeg[:lSep+1] {
		return false
	}
	prefix := recSeg[:rSep]
	if isWhoOrBusinessPathSeg(prefix) {
		return false
	}
	for _, tok := range strings.FieldsFunc(prefix, func(r rune) bool { return r == '-' || r == '_' }) {
		if isWhoOrBusinessPathSeg(tok) {
			return false
		}
	}
	letters := 0
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			letters++
		}
	}
	if letters < 3 {
		return false
	}
	rSuf := recSeg[rSep+1:]
	lSuf := liveSeg[lSep+1:]
	if len(rSuf) == 0 || len(lSuf) == 0 || rSuf == lSuf {
		return false
	}
	isRandSuf := func(s string) bool {
		if len(s) >= 2 && isAllASCIIDigits(s) {
			return true
		}
		if len(s) >= 4 {
			hasDigit := false
			for i := 0; i < len(s); i++ {
				c := s[i]
				if c >= '0' && c <= '9' {
					hasDigit = true
				} else if (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
					return false
				}
			}
			return hasDigit
		}
		return false
	}
	return isRandSuf(rSuf) && isRandSuf(lSuf)
}

func stripMQTTPingReqEdges(raw []byte) []byte {
	for len(raw) >= 2 && raw[0] == 0xc0 && raw[1] == 0x00 {
		raw = raw[2:]
	}
	return stripTrailingMQTTPingReq(raw)
}

func matchMQTTPublishPayloadsWithPrep(sess *dynamicMatchSession, recPrep, livePrep *preparedGenericPayload) (bool, genericMatchVerdict) {
	if recPrep == nil || livePrep == nil {
		return false, genericMatchVerdict{}
	}
	rRaw := stripMQTTPingReqEdges(recPrep.raw)
	lRaw := stripMQTTPingReqEdges(livePrep.raw)
	recPkt, recBodyPrep, okR := recPrep.getMQTTPayload(false)
	livePkt, liveBodyPrep, okL := livePrep.getMQTTPayload(true)
	if !okR && !okL {
		if startsWithMQTTPublishPacket(rRaw) || startsWithMQTTPublishPacket(lRaw) {
			if rUnits, _, okUR := splitMQTTPublishUnits(rRaw); okUR {
				if lUnits, _, okUL := splitMQTTPublishUnits(lRaw); okUL && len(rUnits) == len(lUnits) && len(rUnits) >= 2 {
					sess.strictWriteCommand = true
					for i := range rUnits {
						handled, v := matchMQTTPublishPayloadsWithPrep(sess, prepareGenericPayload(rUnits[i], false), prepareGenericPayload(lUnits[i], true))
						if sess.aborted || !handled || v.isRefused() {
							if v.isRefused() || sess.aborted {
								return true, v
							}
							return true, refuseGeneric(reasonCommand, "mqtt_joined_unit")
						}
					}
					if sess.anyUnclear {
						return true, unclearVerdict(sess.unclearField)
					}
					if sess.usedDyn {
						return true, appMadeVerdict()
					}
					return true, sameVerdict()
				}
			}
			return true, refuseGeneric(reasonCommand, "mqtt_joined_defer")
		}
		return false, genericMatchVerdict{}
	}
	if okR != okL {
		if startsWithMQTTPublishPacket(rRaw) && startsWithMQTTPublishPacket(lRaw) {
			return true, refuseGeneric(reasonCommand, "mqtt_joined_defer")
		}
		return true, refuseGeneric(reasonCommand, "mqtt_packet_type")
	}
	if recPkt.qos != livePkt.qos || recPkt.retain != livePkt.retain {
		return true, refuseGeneric(reasonCommand, "mqtt_flags")
	}
	sess.strictWriteCommand = true
	if recPkt.topic == livePkt.topic {
		sess.noteEqualLeaf("mqtt_topic", livePkt.topic)
	} else {
		rSegs := strings.Split(recPkt.topic, "/")
		lSegs := strings.Split(livePkt.topic, "/")
		if len(rSegs) >= 2 && len(rSegs) == len(lSegs) {
			for i := range rSegs {
				if rSegs[i] == lSegs[i] {
					sess.noteEqualLeaf("mqtt_topic", rSegs[i])
					continue
				}
				v := matchTokenOrSegmented(sess, "mqtt_topic", rSegs[i], lSegs[i])
				if sess.aborted {
					return true, v
				}
				if v.isRefused() {
					prevSeg := ""
					if i > 0 {
						prevSeg = rSegs[i-1]
					}
					if v.fromUnclearWrite && isStrictTopicClientIDChange(prevSeg, rSegs[i], lSegs[i]) {
						// Random numbered client IDs in an MQTT topic segment
						// (e.g. clients/python-mqtt-583/orders) are unclear
						// rather than closed-list business-word refusals.
						sess.dynCount++
						_ = sess.markUnclearLeaf("mqtt_topic", "unrecognized changing value", lSegs[i])
						continue
					}
					return true, v
				}
			}
		} else if v := matchTokenOrSegmented(sess, "mqtt_topic", recPkt.topic, livePkt.topic); v.isRefused() || sess.aborted {
			return true, v
		}
	}
	if recPkt.qos > 0 && recPkt.pktID != livePkt.pktID {
		sess.usedDyn = true
		sess.dynCount++
	}
	if bytes.Equal(recPkt.payload, livePkt.payload) {
		if len(livePkt.payload) > 0 {
			if !reqBytesContainDateCandidate(livePkt.payload) {
				sess.equalLeafCount++
			} else {
				pp := liveBodyPrep
				if pp == nil {
					pp = prepareGenericPayload(livePkt.payload, true)
				}
				if pp.isJSON {
					_ = matchJSONNodes(sess, "mqtt_payload", pp.jsonVal, pp.jsonVal, 0)
				} else if pp.isUTF8 {
					sess.noteEqualLeaf("mqtt_payload", string(pp.raw))
				}
			}
		}
		if sess.anyUnclear {
			return true, unclearVerdict(sess.unclearField)
		}
		if sess.usedDyn {
			return true, appMadeVerdict()
		}
		return true, sameVerdict()
	}
	if len(recPkt.payload) == 0 || len(livePkt.payload) == 0 {
		return true, refuseGeneric(reasonKeyMismatch, "mqtt_payload")
	}
	rp := recBodyPrep
	if rp == nil {
		rp = prepareGenericPayload(recPkt.payload, false)
	}
	lp := liveBodyPrep
	if lp == nil {
		lp = prepareGenericPayload(livePkt.payload, true)
	}
	if rp.isJSON && lp.isJSON {
		return true, matchJSONNodes(sess, "mqtt_payload", rp.jsonVal, lp.jsonVal, 0)
	}
	if rp.isJSON != lp.isJSON {
		return true, refuseGeneric(reasonKeyMismatch, "mqtt_payload")
	}
	if rp.isUTF8 && lp.isUTF8 {
		if isGenericFreeTextPayload(rp.raw) && isGenericFreeTextPayload(lp.raw) {
			return true, matchGenericFreeTextBody(sess, "mqtt_payload", string(rp.raw), string(lp.raw))
		}
		if rHdrs, rSep, rBody, okR := splitHeaderPrefixedFreeText(rp.raw); okR {
			if lHdrs, lSep, lBody, okL := splitHeaderPrefixedFreeText(lp.raw); okL && rSep == lSep {
				if v := matchStructuredLinesPrepared(sess, rHdrs, lHdrs); v.isRefused() || sess.aborted {
					return true, v
				}
				if bytes.Equal(rBody, lBody) {
					sess.noteEqualLeaf("mqtt_payload", string(lBody))
					if sess.anyUnclear {
						return true, unclearVerdict(sess.unclearField)
					}
					if sess.usedDyn {
						return true, appMadeVerdict()
					}
					return true, sameVerdict()
				}
				return true, matchGenericFreeTextBody(sess, "mqtt_payload", string(rBody), string(lBody))
			}
		}
		if !bytes.ContainsAny(rp.raw, " \t\r\n") && !bytes.ContainsAny(lp.raw, " \t\r\n") {
			return true, matchTokenOrSegmented(sess, "mqtt_payload", string(rp.raw), string(lp.raw))
		}
		return true, matchStructuredLinesPrepared(sess, rp.getLines(), lp.getLines())
	}
	if rp.isUTF8 != lp.isUTF8 {
		return true, refuseGeneric(reasonCommand, "text_vs_binary")
	}
	if handled, v := matchBinaryFramedTextRuns(sess, rp.raw, lp.raw); handled {
		return true, v
	}
	return true, sess.markUnclear("mqtt_payload", "binary_frame_diff")
}

// tryAlignMergedBinaryTextRuns handles the case where a small 1..4 byte binary
// gap between two adjacent printable runs on one side (e.g. MQTT packet ID
// 0x1201 between topic and payload) becomes wholly printable on the other side
// (e.g. 0x6b31 "k1"), merging the two runs into one and changing len(runs) by 1.
// It splits the merged run at the exact conserved gap boundary so both sides'
// runs are still judged strictly.
func tryAlignMergedBinaryTextRuns(recRaw, liveRaw []byte, recRuns, liveRuns []binaryTextRun) ([]binaryTextRun, []binaryTextRun, bool) {
	splitOne := func(shorter, longer []binaryTextRun, longerRaw []byte) ([]binaryTextRun, bool) {
		if len(longer) != len(shorter)+1 {
			return nil, false
		}
		// Find the single index where shorter[i] spans longer[i] + gap + longer[i+1].
		for i := 0; i < len(shorter); i++ {
			a, b := longer[i], longer[i+1]
			gapLen := b.start - a.end
			if gapLen < 1 || gapLen > 4 {
				continue
			}
			merged := shorter[i]
			// Allow slight length variation in the second run (e.g. JSON payload
			// with dynamic value) while requiring conserved prefix/gap geometry.
			if len(merged.data) <= len(a.data)+gapLen {
				continue
			}
			if !bytes.Equal(merged.data[:len(a.data)], a.data) {
				// Also check when b is exact suffix and a varies.
				if len(merged.data) <= len(b.data)+gapLen || !bytes.Equal(merged.data[len(merged.data)-len(b.data):], b.data) {
					continue
				}
				leftEnd := len(merged.data) - len(b.data) - gapLen
				if leftEnd < 1 {
					continue
				}
				if bytes.Equal(longerRaw[a.end:b.start], merged.data[leftEnd:leftEnd+gapLen]) {
					continue
				}
				leftHalf := merged.data[:leftEnd]
				if !bytes.Equal(leftHalf, a.data) && (!looksLikeJSONContainer(leftHalf) || !looksLikeJSONContainer(a.data)) {
					continue
				}
				out := make([]binaryTextRun, 0, len(longer))
				out = append(out, shorter[:i]...)
				out = append(out,
					binaryTextRun{start: merged.start, end: merged.start + leftEnd, data: leftHalf},
					binaryTextRun{start: merged.end - len(b.data), end: merged.end, data: merged.data[len(merged.data)-len(b.data):]},
				)
				out = append(out, shorter[i+1:]...)
				return out, true
			}
			rightStart := len(a.data) + gapLen
			if rightStart >= len(merged.data) {
				continue
			}
			// Verify the non-text gap bytes on the longer side actually differ
			// from the printable gap bytes on the merged side.
			if bytes.Equal(longerRaw[a.end:b.start], merged.data[len(a.data):rightStart]) {
				continue
			}
			// Require genuine run-merge evidence: the right half must either
			// match b.data literally OR both sides must be JSON containers
			// (e.g. MQTT printable packet ID joining topic + JSON payload).
			// Otherwise two unrelated runs (like protobuf "alpha1\nbeta" vs
			// "alpha1" + "order-paid" + "extra-run1") stay on the general
			// run-count-drift unclear path.
			rightHalf := merged.data[rightStart:]
			if !bytes.Equal(rightHalf, b.data) && (!looksLikeJSONContainer(rightHalf) || !looksLikeJSONContainer(b.data)) {
				continue
			}
			out := make([]binaryTextRun, 0, len(longer))
			out = append(out, shorter[:i]...)
			out = append(out,
				binaryTextRun{start: merged.start, end: merged.start + len(a.data), data: merged.data[:len(a.data)]},
				binaryTextRun{start: merged.start + rightStart, end: merged.end, data: merged.data[rightStart:]},
			)
			out = append(out, shorter[i+1:]...)
			return out, true
		}
		return nil, false
	}
	if len(recRuns) == len(liveRuns)+1 {
		if splitLive, ok := splitOne(liveRuns, recRuns, recRaw); ok {
			return recRuns, splitLive, true
		}
	} else if len(liveRuns) == len(recRuns)+1 {
		if splitRec, ok := splitOne(recRuns, liveRuns, liveRaw); ok {
			return splitRec, liveRuns, true
		}
	}
	return nil, nil, false
}

// tryStripAdjacentChangedBinaryEdge strips up to 4 conserved printable edge
// bytes touching a changed non-text binary gap (packet id, 4-byte counter,
// CRC32) when the raw run was refused, re-judges the inner core, and marks
// the run Unclear (never Different) when the core matches.
func tryStripAdjacentChangedBinaryEdge(sess *dynamicMatchSession, recRun, liveRun, prevRecGap, prevLiveGap, nextRecGap, nextLiveGap []byte) bool {
	leftChanged := (len(prevRecGap) > 0 || len(prevLiveGap) > 0) && !bytes.Equal(prevRecGap, prevLiveGap)
	rightChanged := (len(nextRecGap) > 0 || len(nextLiveGap) > 0) && !bytes.Equal(nextRecGap, nextLiveGap)
	if !leftChanged && !rightChanged {
		return false
	}
	const maxEdge = 4
	maxL := 0
	if leftChanged {
		maxL = maxEdge
	}
	maxR := 0
	if rightChanged {
		maxR = maxEdge
	}
	for lRec := 0; lRec <= maxL; lRec++ {
		for lLive := 0; lLive <= maxL; lLive++ {
			if leftChanged && len(prevRecGap)+lRec != len(prevLiveGap)+lLive {
				continue
			}
			for rRec := 0; rRec <= maxR; rRec++ {
				for rLive := 0; rLive <= maxR; rLive++ {
					if lRec == 0 && lLive == 0 && rRec == 0 && rLive == 0 {
						continue
					}
					// Only strip when at least one edge strips a DIFFERENT number
					// of bytes on rec vs live, proving a non-text binary gap byte
					// entered printable ASCII on one side and stayed non-printable
					// on the other. Equal-count strips would accept GETORDER vs
					// SETORDER or paid vs void next to a changed counter.
					if lRec == lLive && rRec == rLive {
						continue
					}
					if rightChanged && len(nextRecGap)+rRec != len(nextLiveGap)+rLive {
						continue
					}
					if lRec+rRec >= len(recRun)-1 || lLive+rLive >= len(liveRun)-1 {
						continue
					}
					rCore := recRun[lRec : len(recRun)-rRec]
					lCore := liveRun[lLive : len(liveRun)-rLive]
					if bytes.Equal(rCore, lCore) {
						noteEqualBinaryRun(sess, lCore)
						_ = sess.markUnclear("binary_edge_bytes", "binary_framed_text")
						return true
					}
					if len(rCore) >= 3 && len(lCore) >= 3 {
						sub := sess.clone()
						if v := matchBinaryTextRun(sub, rCore, lCore); !v.isRefused() && !sub.aborted {
							sess.adopt(sub)
							_ = sess.markUnclear("binary_edge_bytes", "binary_framed_text")
							return true
						}
					}
				}
			}
		}
	}
	return false
}

func matchBinaryTextRun(sess *dynamicMatchSession, recRun, liveRun []byte) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	if !sess.consumeNode() {
		return sess.markUnclear("binary_text_run", "work_limit_exceeded")
	}
	// Strip a printable 1-byte protobuf/framing length prefix stuck onto the
	// first word (e.g. 0x4c 'L' + "Order..." vs 0x4d 'M' + "Order...") when
	// the leading byte tracks the exact run-length difference.
	if len(recRun) > 2 && len(liveRun) > 2 && recRun[0] != liveRun[0] &&
		recRun[1] == liveRun[1] &&
		int(recRun[0]) >= 32 && int(recRun[0]) <= len(recRun)-1 &&
		int(liveRun[0]) >= 32 && int(liveRun[0]) <= len(liveRun)-1 &&
		int(recRun[0])-int(liveRun[0]) == len(recRun)-len(liveRun) {
		recRun = recRun[1:]
		liveRun = liveRun[1:]
	}
	recPrep := prepareGenericPayload(recRun, false)
	livePrep := prepareGenericPayload(liveRun, false)
	if recPrep.isJSON && livePrep.isJSON {
		return matchJSONNodes(sess, "", recPrep.jsonVal, livePrep.jsonVal, 0)
	}
	if rJSON, rOK := extractFramedJSONFromRun(recRun); rOK {
		if lJSON, lOK := extractFramedJSONFromRun(liveRun); lOK {
			rSub := prepareGenericPayload(rJSON, false)
			lSub := prepareGenericPayload(lJSON, false)
			if rSub.isJSON && lSub.isJSON {
				return matchJSONNodes(sess, "", rSub.jsonVal, lSub.jsonVal, 0)
			}
		}
	}
	if rPre, rJSON, rOK := extractPrefixedJSONFromRun(recRun); rOK {
		if lPre, lJSON, lOK := extractPrefixedJSONFromRun(liveRun); lOK {
			rSub := prepareGenericPayload(rJSON, false)
			lSub := prepareGenericPayload(lJSON, false)
			if rSub.isJSON && lSub.isJSON {
				if !bytes.Equal(rPre, lPre) {
					if v := matchBinaryTextRun(sess, rPre, lPre); v.isRefused() {
						return v
					}
					if sess.aborted {
						return genericMatchVerdict{}
					}
				} else if len(rPre) > 0 {
					noteEqualBinaryRun(sess, rPre)
				}
				return matchJSONNodes(sess, "", rSub.jsonVal, lSub.jsonVal, 0)
			}
		}
	}
	// Single-token printable run (e.g. LDAP filter "(whenChanged>=20261223100500.0Z)",
	// Spring connection name "rabbitConnectionFactory#4e7095ac:0", semicolon
	// key=value list "OP=GET_CFG;ROLE=timezone;...", or plain word "paid" vs
	// "void"): judge via matchSingleStructuredToken so semicolon key=value
	// fields remain own structural units while unclear runs serve with notice.
	if !bytes.ContainsAny(recRun, " \t\r\n") && !bytes.ContainsAny(liveRun, " \t\r\n") {
		rs, ls := string(recRun), string(liveRun)
		if len(rs) > 1 && len(ls) > 1 && rs[0] == ls[0] && !isASCIIAlphaNum(rs[0]) && rs[0] != '(' && rs[0] != '/' {
			if v := matchSingleStructuredToken(sess, "", rs[1:], ls[1:], false); !v.isRefused() {
				return v
			}
		}
		return matchSingleStructuredToken(sess, "", rs, ls, false)
	}
	return matchStructuredLinesPreparedWithMode(sess, recPrep.getLines(), livePrep.getLines(), true)
}

// matchBinaryUUIDSegments matches two equal-length binary payloads whose ONLY
// differing bytes are 1..maxGenericBinaryUUIDSlots 16-byte RFC 4122 UUIDs.
// Random/time UUIDs (v1/v4/v6/v7) and deterministic v3/v5 UUIDs are delegated
// to dynamicval (refusing known carried-over UUIDs via reasonDynamicVal;
// non-known v3/v5 UUIDs serve as verdictUnclear with one notice).
func matchBinaryUUIDSegments(sess *dynamicMatchSession, recBytes, liveBytes []byte) (bool, genericMatchVerdict) {
	if len(recBytes) != len(liveBytes) || len(recBytes) < 16 {
		return false, genericMatchVerdict{}
	}
	probe := sess.clone()
	handled, v := matchBinaryUUIDAt(probe, recBytes, liveBytes, 0, 0, maxGenericBinaryUUIDSlots)
	if !handled {
		return false, genericMatchVerdict{}
	}
	if !v.isRefused() {
		sess.adopt(probe)
	}
	return true, v
}

func matchBinaryUUIDAt(sess *dynamicMatchSession, recBytes, liveBytes []byte, pos, minStart, slotsLeft int) (bool, genericMatchVerdict) {
	n := len(recBytes)
	for pos < n && recBytes[pos] == liveBytes[pos] {
		pos++
	}
	if pos == n {
		if slotsLeft < maxGenericBinaryUUIDSlots {
			if sess.anyUnclear {
				return true, unclearVerdict(sess.unclearField)
			}
			return true, appMadeVerdict()
		}
		return false, genericMatchVerdict{}
	}
	if slotsLeft == 0 {
		return false, genericMatchVerdict{}
	}
	firstDiff := pos
	winLo := firstDiff - 15
	if winLo < minStart {
		winLo = minStart
	}
	winHi := firstDiff
	if winHi > n-16 {
		winHi = n - 16
	}
	if isInsidePrintableUTF8Run(recBytes, firstDiff) || isInsidePrintableUTF8Run(liveBytes, firstDiff) {
		return false, genericMatchVerdict{}
	}
	var sawRefusal genericMatchVerdict
	for w := winLo; w <= winHi; w++ {
		// Never treat a 16-byte window inside readable UTF-8 text as a
		// binary RFC 4122 UUID (accented UTF-8 continuation bytes mimic v4/v5
		// version and variant bits).
		if isReadableUTF8TextWindow(recBytes, w, 16) || isReadableUTF8TextWindow(liveBytes, w, 16) {
			continue
		}
		rSlice := recBytes[w : w+16]
		lSlice := liveBytes[w : w+16]
		if isDeterministicBinaryUUID16(rSlice) && isDeterministicBinaryUUID16(lSlice) {
			probe := sess.clone()
			v := probe.matchDynamicValue("uuid", formatUUID16(rSlice), formatUUID16(lSlice))
			if v.isRefused() {
				if bytes.Equal(recBytes[w+16:], liveBytes[w+16:]) {
					sawRefusal = v
				}
				continue
			}
			if !probe.anyUnclear {
				probe.markUnclear("binary_uuid", "deterministic_uuid")
			}
			if ok, tailV := matchBinaryUUIDAt(probe, recBytes, liveBytes, w+16, w+16, slotsLeft-1); ok {
				if !tailV.isRefused() {
					sess.adopt(probe)
					return true, tailV
				}
				sawRefusal = tailV
			}
			continue
		}
		if !isDynamicBinaryUUID16(rSlice) || !isDynamicBinaryUUID16(lSlice) {
			continue
		}
		probe := sess.clone()
		v := probe.matchDynamicValue("uuid", formatUUID16(rSlice), formatUUID16(lSlice))
		if v.isRefused() {
			if bytes.Equal(recBytes[w+16:], liveBytes[w+16:]) {
				sawRefusal = v
			}
			continue
		}
		if ok, tailV := matchBinaryUUIDAt(probe, recBytes, liveBytes, w+16, w+16, slotsLeft-1); ok {
			if !tailV.isRefused() {
				sess.adopt(probe)
				return true, tailV
			}
			sawRefusal = tailV
		}
	}
	if sawRefusal.isRefused() {
		return true, sawRefusal
	}
	return false, genericMatchVerdict{}
}

func isDeterministicBinaryUUID16(b []byte) bool {
	if len(b) != 16 {
		return false
	}
	ver := b[6] >> 4
	if ver != 3 && ver != 5 {
		return false
	}
	if (b[8] & 0xc0) != 0x80 {
		return false
	}
	var seen [256]bool
	distinct := 0
	for _, c := range b {
		if !seen[c] {
			seen[c] = true
			distinct++
		}
	}
	return distinct >= 6
}

func isDynamicBinaryUUID16(b []byte) bool {
	if len(b) != 16 {
		return false
	}
	ver := b[6] >> 4
	// Allow random/time UUID versions only (v1, v4, v6, v7); reject v3/v5
	// deterministic hash UUIDs and non-UUID binary data.
	if ver != 1 && ver != 4 && ver != 6 && ver != 7 {
		return false
	}
	// RFC 4122 variant bits 10xxxxxx.
	if (b[8] & 0xc0) != 0x80 {
		return false
	}
	var seen [256]bool
	distinct := 0
	for _, c := range b {
		if !seen[c] {
			seen[c] = true
			distinct++
		}
	}
	return distinct >= 6
}

func formatUUID16(b []byte) string {
	var buf [36]byte
	hex.Encode(buf[0:8], b[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], b[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], b[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], b[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], b[10:16])
	return string(buf[:])
}

func normalizeJSONNumberForDynamicVal(s string) (string, bool) {
	if !strings.ContainsAny(s, "eE") {
		return s, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return s, false
	}
	// Expand scientific-notation float64 values ONLY inside the two discrete
	// float64-exact Unix epoch bands (10-digit sec and 13-digit ms, 2000..2100)
	// so plain business floats in 14..19-digit gaps never become snowflakes.
	inSecBand := f >= 946684800 && f <= 4102444800
	inMsBand := f >= 946684800000 && f <= 4102444800000
	if !inSecBand && !inMsBand {
		return s, false
	}
	return strconv.FormatFloat(f, 'f', -1, 64), true
}

func looksLikeJSONContainer(b []byte) bool {
	if len(b) < 2 {
		return false
	}
	return (b[0] == '{' && b[len(b)-1] == '}') || (b[0] == '[' && b[len(b)-1] == ']')
}

func decodeJSONUseNumber(raw []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	return val, true
}

func matchJSONBytes(sess *dynamicMatchSession, recRaw, liveRaw []byte) genericMatchVerdict {
	recVal, ok1 := decodeJSONUseNumber(recRaw)
	liveVal, ok2 := decodeJSONUseNumber(liveRaw)
	if !ok1 || !ok2 {
		return sess.markUnclear("json", "json_parse_unclear")
	}
	recCompiled, _ := compileJSONValue(recVal)
	liveCompiled, _ := compileJSONValue(liveVal)
	return matchJSONNodes(sess, "", recCompiled, liveCompiled, 0)
}

func singularArrayFieldName(fieldName string) string {
	if len(fieldName) > 2 && (fieldName[len(fieldName)-1] == 's' || fieldName[len(fieldName)-1] == 'S') &&
		!dynamicval.IsOpaqueTokenFieldName(fieldName) && !dynamicval.IsCredentialFieldName(fieldName) {
		cand := fieldName[:len(fieldName)-1]
		if dynamicval.IsOpaqueTokenFieldName(cand) || dynamicval.IsCredentialFieldName(cand) {
			return cand
		}
	}
	return fieldName
}

func jsonScalarToString(v any) (string, bool) {
	switch tv := v.(type) {
	case nil:
		return "null", true
	case bool:
		if tv {
			return "true", true
		}
		return "false", true
	case string:
		return tv, true
	case json.Number:
		return tv.String(), true
	default:
		return "", false
	}
}

func matchJSONNodes(sess *dynamicMatchSession, fieldName string, recVal, liveVal any, depth int) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	if depth > maxGenericDynamicJSONDepth {
		return sess.markUnclear(fieldName, "depth_limit_exceeded")
	}
	if !sess.consumeNode() {
		return sess.markUnclear(fieldName, "work_limit_exceeded")
	}

	switch rv := recVal.(type) {
	case nil:
		if liveVal == nil {
			sess.equalLeafCount++
			return sameVerdict()
		}
		// Scalar leaves always reach dynamicval with fieldName.
		if ls, ok := jsonScalarToString(liveVal); ok {
			return sess.matchDynamicValue(fieldName, "null", ls)
		}
		return refuseGeneric(reasonKeyMismatch, fieldName)
	case bool:
		if lv, ok := liveVal.(bool); ok && rv == lv {
			sess.equalLeafCount++
			return sameVerdict()
		}
		if ls, ok := jsonScalarToString(liveVal); ok {
			rs := "false"
			if rv {
				rs = "true"
			}
			return sess.matchDynamicValue(fieldName, rs, ls)
		}
		return refuseGeneric(reasonKeyMismatch, fieldName)
	case string:
		lv, ok := liveVal.(string)
		if !ok {
			if ls, isScalar := jsonScalarToString(liveVal); isScalar {
				return sess.matchDynamicValue(fieldName, rv, ls)
			}
			return refuseGeneric(reasonKeyMismatch, fieldName)
		}
		if rv == lv {
			sess.noteEqualLeaf(fieldName, rv)
			return sameVerdict()
		}
		if handled, v := sess.matchInlineMaskedHeaderValue(fieldName, rv, lv); handled {
			return v
		}
		if fieldName != "" && (dynamicval.IsCredentialHeader(fieldName) || strings.EqualFold(fieldName, "cookie") || dynamicval.IsCorrelationHeader(fieldName)) {
			if _, ok := dynamicval.MatchHeader(fieldName, rv, lv, sess.opts); ok {
				sess.usedDyn = true
				sess.dynCount++
				sess.noteBareReceiptScalarDiff(fieldName, rv, lv)
				return appMadeVerdict()
			}
			return sess.matchDynamicValue(fieldName, rv, lv)
		}
		return matchTokenOrSegmented(sess, fieldName, rv, lv)
	case json.Number:
		rs := rv.String()
		lv, ok := liveVal.(json.Number)
		if !ok {
			if ls, isScalar := jsonScalarToString(liveVal); isScalar {
				return sess.matchDynamicValue(fieldName, rs, ls)
			}
			return refuseGeneric(reasonKeyMismatch, fieldName)
		}
		ls := lv.String()
		if rs == ls {
			sess.equalLeafCount++
			return sameVerdict()
		}
		if (isAllASCIIDigits(rs) || isAllASCIIDigits(ls) || jsonNumberIsPlainEpoch(lv)) &&
			!dynamicval.IsMeasuredEqualValue(fieldName, ls) {
			sess.nonDateAppMadeInt = true
		}
		if strings.ContainsAny(rs, "eE") || strings.ContainsAny(ls, "eE") {
			rNorm, rSci := normalizeJSONNumberForDynamicVal(rs)
			lNorm, lSci := normalizeJSONNumberForDynamicVal(ls)
			if rSci && lSci && rNorm != lNorm {
				return sess.matchDynamicValue(fieldName, rNorm, lNorm)
			}
			return sess.matchDynamicValue(fieldName, rs, ls)
		}
		// Delegate all JSON numbers (int, float, decimal, processId) to
		// dynamicval with the real fieldName.
		return sess.matchDynamicValue(fieldName, rs, ls)
	case []any:
		lv, ok := liveVal.([]any)
		if !ok {
			return refuseGeneric(reasonItemCount, fieldName)
		}
		if rISO, lISO, okDateArr := formatJSONDateNumberArrayPair(rv, lv); okDateArr {
			if rISO == lISO {
				sess.noteEqualLeaf(fieldName, rISO)
				return sameVerdict()
			}
			return sess.matchDynamicValue(fieldName, rISO, lISO)
		}
		if len(rv) != len(lv) {
			return refuseGeneric(reasonItemCount, fieldName)
		}
		if len(rv) == 0 {
			return sameVerdict()
		}
		elemField := singularArrayFieldName(fieldName)
		prevInArray := sess.inJSONArray
		sess.inJSONArray = true
		defer func() { sess.inJSONArray = prevInArray }()
		if len(rv) == 1 {
			return matchJSONNodes(sess, elemField, rv[0], lv[0], depth+1)
		}
		ordered := sess.clone()
		orderedOK := true
		var orderedVerdict genericMatchVerdict
		var unmatchedIdx []int
		checkAllOrdered := len(rv) > maxGenericDynamicArrayOrder
		for i := range rv {
			if checkAllOrdered {
				prevBindLen := len(ordered.bindings)
				prevUsedDyn := ordered.usedDyn
				prevUsedEx := ordered.usedExistingBinding
				prevEchoConf := ordered.echoConflict
				prevDynCount := ordered.dynCount
				prevAnyUnclear := ordered.anyUnclear
				prevSoftDateUnclear := ordered.softDateUnclear
				prevSoftBoltBM := ordered.softBoltBookmarks
				prevUnclearCount := ordered.unclearCount
				prevSameDist := ordered.sameDistDateCount
				prevDiffBareDate := ordered.diffBareDateCount
				prevInboundDate := ordered.inboundKnownDateCount
				prevMissedInboundDate := ordered.missedInboundDate
				prevEqualLeaf := ordered.equalLeafCount
				prevReorder := ordered.usedArrayReorder
				prevUnclearField := ordered.unclearField
				prevUnclearReason := ordered.unclearReason
				prevOpaqueBin := ordered.opaqueBinaryDiff
				prevBareReceiptRefused := ordered.bareReceiptWriteRefused
				prevUnclearRecToksLen := len(ordered.unclearRecTokens)
				prevCassExec := ordered.cassExecDiff
				prevFramedText := ordered.framedTextDiff
				v := matchJSONNodes(ordered, elemField, rv[i], lv[i], depth+1)
				if ordered.aborted {
					sess.aborted = true
					return genericMatchVerdict{}
				}
				if v.isRefused() {
					// Roll back any bindings/flags added by earlier keys inside this
					// refusing item (O(1) rollback, zero per-item map cloning).
					for _, b := range ordered.bindings[prevBindLen:] {
						delete(ordered.local, b.rec)
						delete(ordered.localRev, b.live)
					}
					ordered.bindings = ordered.bindings[:prevBindLen]
					ordered.usedDyn = prevUsedDyn
					ordered.usedExistingBinding = prevUsedEx
					ordered.echoConflict = prevEchoConf
					ordered.dynCount = prevDynCount
					ordered.anyUnclear = prevAnyUnclear
					ordered.softDateUnclear = prevSoftDateUnclear
					ordered.softBoltBookmarks = prevSoftBoltBM
					ordered.unclearCount = prevUnclearCount
					ordered.sameDistDateCount = prevSameDist
					ordered.diffBareDateCount = prevDiffBareDate
					ordered.inboundKnownDateCount = prevInboundDate
					ordered.missedInboundDate = prevMissedInboundDate
					ordered.equalLeafCount = prevEqualLeaf
					ordered.usedArrayReorder = prevReorder
					ordered.unclearField = prevUnclearField
					ordered.unclearReason = prevUnclearReason
					ordered.opaqueBinaryDiff = prevOpaqueBin
					ordered.bareReceiptWriteRefused = prevBareReceiptRefused
					ordered.unclearRecTokens = ordered.unclearRecTokens[:prevUnclearRecToksLen]
					if len(ordered.unclearLiveTokens) > prevUnclearRecToksLen {
						ordered.unclearLiveTokens = ordered.unclearLiveTokens[:prevUnclearRecToksLen]
					}
					ordered.cassExecDiff = prevCassExec
					ordered.framedTextDiff = prevFramedText
					if orderedOK {
						orderedOK = false
						orderedVerdict = v
					}
					unmatchedIdx = append(unmatchedIdx, i)
					if len(unmatchedIdx) > maxGenericDynamicArrayOrder {
						break
					}
					continue
				}
				continue
			}
			v := matchJSONNodes(ordered, elemField, rv[i], lv[i], depth+1)
			if ordered.aborted {
				sess.aborted = true
				return genericMatchVerdict{}
			}
			if v.isRefused() {
				if orderedOK {
					orderedOK = false
					orderedVerdict = v
				}
				break
			}
		}
		if orderedOK && ordered.unclearCount == sess.unclearCount {
			sess.adopt(ordered)
			return appMadeVerdict()
		}
		// For lists larger than the unordered bipartite cap (>64 items):
		// - Exactly 1 positionally refused item cannot be a reorder -> refuse.
		// - 2..64 positionally refused items may be a partial swap (e.g.
		// [0..97, 99, 98]) OR real changes -> run unordered bipartite
		// matching on ONLY the unmatched subset so partial swaps serve and
		// changed amounts refuse accurately.
		// - >64 unmatched items fall through to full matchUnorderedJSONArray.
		if !orderedOK && checkAllOrdered && sess.allowUnorderedArrays {
			if len(unmatchedIdx) == 1 {
				return orderedVerdict
			}
			if len(unmatchedIdx) >= 2 && len(unmatchedIdx) <= maxGenericDynamicArrayOrder {
				subRec := make([]any, len(unmatchedIdx))
				subLive := make([]any, len(unmatchedIdx))
				for k, idx := range unmatchedIdx {
					subRec[k] = rv[idx]
					subLive[k] = lv[idx]
				}
				uv := matchUnorderedJSONArray(ordered, elemField, subRec, subLive, depth+1)
				if ordered.aborted {
					sess.aborted = true
					return genericMatchVerdict{}
				}
				if uv.isRefused() {
					return uv
				}
				sess.adopt(ordered)
				return uv
			}
		}
		if sess.allowUnorderedArrays {
			unord := sess.clone()
			uv := matchUnorderedJSONArray(unord, elemField, rv, lv, depth+1)
			if unord.aborted {
				sess.aborted = true
				return genericMatchVerdict{}
			}
			if uv.isRefused() {
				return uv
			}
			// When an in-order match already succeeded (with an unclear item)
			// and unordered search only fell back to unclear (e.g. >64 items,
			// work budget, or depth limit), preserve ordered and its element
			// echo bindings instead of adopting the limit fallback.
			if orderedOK && unord.unclearCount >= ordered.unclearCount {
				sess.adopt(ordered)
				if ordered.anyUnclear {
					return unclearVerdict(ordered.unclearField)
				}
				return appMadeVerdict()
			}
			sess.adopt(unord)
			return uv
		}
		if orderedOK {
			sess.adopt(ordered)
			if ordered.anyUnclear {
				return unclearVerdict(ordered.unclearField)
			}
			return appMadeVerdict()
		}
		return orderedVerdict
	case *compiledJSONObj:
		lv, ok := liveVal.(*compiledJSONObj)
		if !ok {
			return refuseGeneric(reasonKeyMismatch, fieldName)
		}
		if len(rv.byKey) != len(lv.byKey) {
			return refuseGeneric(reasonKeyMismatch, fieldName)
		}
		// Visit shared keys in pre-sorted deterministic order (scalars first,
		// containers second) so scalar diffs refuse before deep containers or
		// large arrays and echo bindings establish before sub-objects.
		var recOnly []string
		for _, e := range rv.scalars {
			if lChild, exists := lv.byKey[e.key]; exists {
				if v := matchJSONNodes(sess, e.key, e.val, lChild, depth+1); v.isRefused() {
					return v
				}
				if sess.aborted {
					return genericMatchVerdict{}
				}
			} else {
				recOnly = append(recOnly, e.key)
			}
		}
		for _, e := range rv.containers {
			if lChild, exists := lv.byKey[e.key]; exists {
				if v := matchJSONNodes(sess, e.key, e.val, lChild, depth+1); v.isRefused() {
					return v
				}
				if sess.aborted {
					return genericMatchVerdict{}
				}
			} else {
				recOnly = append(recOnly, e.key)
			}
		}
		if len(recOnly) == 0 {
			return appMadeVerdict()
		}
		liveOnly := make([]string, 0, len(recOnly))
		for _, e := range lv.scalars {
			if _, exists := rv.byKey[e.key]; !exists {
				liveOnly = append(liveOnly, e.key)
			}
		}
		for _, e := range lv.containers {
			if _, exists := rv.byKey[e.key]; !exists {
				liveOnly = append(liveOnly, e.key)
			}
		}
		if len(recOnly) != len(liveOnly) {
			return refuseGeneric(reasonKeyMismatch, fieldName)
		}
		return matchDynamicObjectKeys(sess, rv.byKey, lv.byKey, recOnly, liveOnly, depth)
	default:
		return sess.markUnclear(fieldName, "json_unknown_type")
	}
}

type genericBipartiteOutcome struct {
	matched        bool
	rememberedHits int
	anyUnclear     bool
	dynDiffs       int
	lIdx           int
}

type genericBipartiteEdge struct {
	lIdx int
	out  genericBipartiteOutcome
}

type bipartiteStatus uint8

const (
	bipartiteMatched bipartiteStatus = iota
	bipartiteNoMatch
	bipartiteBudget
	bipartiteCanceled
)

func bipartiteEdgeBetter(a, b genericBipartiteOutcome) bool {
	if a.rememberedHits != b.rememberedHits {
		return a.rememberedHits > b.rememberedHits
	}
	if a.anyUnclear != b.anyUnclear {
		return !a.anyUnclear
	}
	return a.dynDiffs < b.dynDiffs
}

// matchBipartiteOutcomes computes a complete 1-to-1 matching between nR
// recorded and nL live elements (nR == nL). Stage 1 prefers proven (non-unclear)
// pairs first; if Stage 1 locking leaves remaining items without partners, it
// falls back to a single-stage augmenting-path search over all edges (ordered
// proven-first) so proven-first locking can never deadlock a valid matching.
// Distinguishes bipartiteNoMatch (real mismatch) from bipartiteBudget (limit
// reached -> verdictUnclear) and bipartiteCanceled (ctx canceled -> abort).
func matchBipartiteOutcomes(
	nR, nL int,
	pairFn func(ri, lj int) genericBipartiteOutcome,
	canceled func() bool,
	budgetExceeded func() bool,
) ([]genericBipartiteOutcome, bool, bipartiteStatus) {
	if nR != nL || nR <= 0 {
		return nil, false, bipartiteNoMatch
	}
	provenAdj := make([][]genericBipartiteEdge, nR)
	allAdj := make([][]genericBipartiteEdge, nR)
	liveHasEdge := make([]bool, nL)
	pairChecks := 0
	sortEdges := func(edges []genericBipartiteEdge) {
		for a := 1; a < len(edges); a++ {
			cur := edges[a]
			b := a - 1
			for b >= 0 && bipartiteEdgeBetter(cur.out, edges[b].out) {
				edges[b+1] = edges[b]
				b--
			}
			edges[b+1] = cur
		}
	}
	for ri := 0; ri < nR; ri++ {
		if canceled != nil && canceled() {
			return nil, false, bipartiteCanceled
		}
		if budgetExceeded != nil && budgetExceeded() {
			return nil, false, bipartiteBudget
		}
		for lj := 0; lj < nL; lj++ {
			pairChecks++
			if pairChecks > maxBipartitePairChecks || (budgetExceeded != nil && budgetExceeded()) {
				return nil, false, bipartiteBudget
			}
			if canceled != nil && canceled() {
				return nil, false, bipartiteCanceled
			}
			sub := pairFn(ri, lj)
			if budgetExceeded != nil && budgetExceeded() {
				return nil, false, bipartiteBudget
			}
			if !sub.matched {
				continue
			}
			sub.lIdx = lj
			edge := genericBipartiteEdge{lIdx: lj, out: sub}
			allAdj[ri] = append(allAdj[ri], edge)
			if !sub.anyUnclear {
				provenAdj[ri] = append(provenAdj[ri], edge)
			}
			liveHasEdge[lj] = true
		}
		if len(allAdj[ri]) == 0 {
			return nil, false, bipartiteNoMatch
		}
		sortEdges(provenAdj[ri])
		sortEdges(allAdj[ri])
	}
	for lj := 0; lj < nL; lj++ {
		if !liveHasEdge[lj] {
			return nil, false, bipartiteNoMatch
		}
	}
	if canceled != nil && canceled() {
		return nil, false, bipartiteCanceled
	}

	dfsSteps := 0
	runMaxMatching := func(adj [][]genericBipartiteEdge, size int) ([]genericBipartiteOutcome, []int, []bool, bipartiteStatus) {
		matchL := make([]int, size)
		for b := range matchL {
			matchL[b] = -1
		}
		matchedR := make([]bool, size)
		edgesOut := make([]genericBipartiteOutcome, size)
		for a := 0; a < size; a++ {
			for _, e := range adj[a] {
				if matchL[e.lIdx] < 0 {
					matchL[e.lIdx] = a
					matchedR[a] = true
					edgesOut[a] = e.out
					break
				}
			}
		}
		visited := make([]int, size)
		visitGen := 0
		failStatus := bipartiteNoMatch
		var dfs func(a int) bool
		dfs = func(a int) bool {
			if canceled != nil && canceled() {
				failStatus = bipartiteCanceled
				return false
			}
			for _, e := range adj[a] {
				dfsSteps++
				if canceled != nil && canceled() {
					failStatus = bipartiteCanceled
					return false
				}
				if dfsSteps > maxBipartiteDFSSteps || (budgetExceeded != nil && budgetExceeded()) {
					failStatus = bipartiteBudget
					return false
				}
				if visited[e.lIdx] == visitGen {
					continue
				}
				visited[e.lIdx] = visitGen
				if matchL[e.lIdx] < 0 || dfs(matchL[e.lIdx]) {
					matchL[e.lIdx] = a
					edgesOut[a] = e.out
					return true
				}
				if failStatus != bipartiteNoMatch {
					return false
				}
			}
			return false
		}
		for a := 0; a < size; a++ {
			if matchedR[a] || len(adj[a]) == 0 {
				continue
			}
			visitGen++
			if dfs(a) {
				matchedR[a] = true
			} else if failStatus != bipartiteNoMatch {
				return nil, nil, nil, failStatus
			}
		}
		return edgesOut, matchL, matchedR, bipartiteMatched
	}

	// Stage 1: maximum-cardinality matching using only proven (non-unclear) pairs.
	matchEdge, provenMatchL, provenMatchedR, st1 := runMaxMatching(provenAdj, nR)
	if st1 != bipartiteMatched {
		return nil, false, st1
	}

	var remR, remL []int
	remLPos := make([]int, nL)
	for lj := 0; lj < nL; lj++ {
		if provenMatchL[lj] < 0 {
			remLPos[lj] = len(remL)
			remL = append(remL, lj)
		} else {
			remLPos[lj] = -1
		}
	}
	ambiguous := false
	for ri := 0; ri < nR; ri++ {
		if provenMatchedR[ri] {
			if len(provenAdj[ri]) > 1 {
				ambiguous = true
			}
		} else {
			remR = append(remR, ri)
		}
	}
	if len(remR) == 0 {
		return matchEdge, ambiguous, bipartiteMatched
	}

	// Stage 2: match remaining elements on remR x remL.
	stage2OK := len(remR) == len(remL)
	if stage2OK {
		k := len(remR)
		remAdj := make([][]genericBipartiteEdge, k)
		remLiveHasEdge := make([]bool, k)
		for a, ri := range remR {
			for _, e := range allAdj[ri] {
				b := remLPos[e.lIdx]
				if b < 0 {
					continue
				}
				remAdj[a] = append(remAdj[a], genericBipartiteEdge{lIdx: b, out: e.out})
				remLiveHasEdge[b] = true
			}
			if len(remAdj[a]) == 0 {
				stage2OK = false
				break
			}
			if len(remAdj[a]) > 1 {
				ambiguous = true
			}
		}
		if stage2OK {
			for b := 0; b < k; b++ {
				if !remLiveHasEdge[b] {
					stage2OK = false
					break
				}
			}
		}
		if stage2OK {
			remMatchEdge, _, remMatchedR, st2 := runMaxMatching(remAdj, k)
			if st2 == bipartiteCanceled || st2 == bipartiteBudget {
				return nil, false, st2
			}
			for a := 0; a < k; a++ {
				if !remMatchedR[a] {
					stage2OK = false
					break
				}
			}
			if stage2OK {
				for a, ri := range remR {
					matchEdge[ri] = remMatchEdge[a]
				}
				return matchEdge, ambiguous, bipartiteMatched
			}
		}
	}

	// Fallback: minimum-unclear (maximum-proven) complete bipartite matching
	// over allAdj via successive shortest augmenting paths (proven edge cost=0,
	// unclear edge cost=1). Accepted ONLY if the total number of proven edges
	// equals provenCount (so Stage 1 tie-breaking deadlocks are resolved, while
	// a proven pair like UUID-to-UUID is never broken into two unclear
	// word-to-UUID pairs to bypass a VerdictDifferent word mismatch).
	provenCount := nR - len(remR)
	if provenCount == 0 {
		// No proven edges existed at all; single-stage allAdj matching suffices.
		allEdges, _, allMatchedR, stAll := runMaxMatching(allAdj, nR)
		if stAll != bipartiteMatched {
			return nil, false, stAll
		}
		ambAll := false
		for ri := 0; ri < nR; ri++ {
			if !allMatchedR[ri] {
				return nil, false, bipartiteNoMatch
			}
			if len(allAdj[ri]) > 1 {
				ambAll = true
			}
		}
		return allEdges, ambAll, bipartiteMatched
	}
	// Successive shortest augmenting path (Bellman-Ford over bipartite graph of
	// size nR <= 64) to find a complete matching maximizing proven edges.
	const infCost = 1 << 28
	mR := make([]int, nR)
	mL := make([]int, nL)
	mEdge := make([]genericBipartiteOutcome, nR)
	for i := range mR {
		mR[i] = -1
		mL[i] = -1
	}
	edgeLookup := func(ri, lj int) (genericBipartiteOutcome, bool) {
		for _, e := range allAdj[ri] {
			if e.lIdx == lj {
				return e.out, true
			}
		}
		return genericBipartiteOutcome{}, false
	}
	edgeCost := func(o genericBipartiteOutcome) int {
		if o.anyUnclear {
			return 1
		}
		return 0
	}
	for aug := 0; aug < nR; aug++ {
		if canceled != nil && canceled() {
			return nil, false, bipartiteCanceled
		}
		// Nodes: 0..nR-1 are left (rec), nR..2*nR-1 are right (live).
		dist := make([]int, 2*nR)
		prevNode := make([]int, 2*nR)
		for i := range dist {
			dist[i] = infCost
			prevNode[i] = -1
		}
		for ri := 0; ri < nR; ri++ {
			if mR[ri] < 0 {
				dist[ri] = 0
			}
		}
		for iter := 0; iter < 2*nR; iter++ {
			updated := false
			for ri := 0; ri < nR; ri++ {
				if dist[ri] == infCost {
					continue
				}
				for _, e := range allAdj[ri] {
					dfsSteps++
					if dfsSteps > maxBipartiteDFSSteps || (budgetExceeded != nil && budgetExceeded()) {
						return nil, false, bipartiteBudget
					}
					if mR[ri] == e.lIdx {
						continue
					}
					c := edgeCost(e.out)
					if dist[ri]+c < dist[nR+e.lIdx] {
						dist[nR+e.lIdx] = dist[ri] + c
						prevNode[nR+e.lIdx] = ri
						updated = true
					}
				}
			}
			for lj := 0; lj < nL; lj++ {
				if mL[lj] < 0 || dist[nR+lj] == infCost {
					continue
				}
				ri := mL[lj]
				c := -edgeCost(mEdge[ri])
				if dist[nR+lj]+c < dist[ri] {
					dist[ri] = dist[nR+lj] + c
					prevNode[ri] = nR + lj
					updated = true
				}
			}
			if !updated {
				break
			}
		}
		bestL, bestD := -1, infCost
		for lj := 0; lj < nL; lj++ {
			if mL[lj] < 0 && dist[nR+lj] < bestD {
				bestD = dist[nR+lj]
				bestL = lj
			}
		}
		if bestL < 0 {
			return nil, false, bipartiteNoMatch
		}
		cur := nR + bestL
		for cur >= 0 {
			p := prevNode[cur]
			if p < 0 {
				break
			}
			if cur >= nR {
				ri, lj := p, cur-nR
				out, _ := edgeLookup(ri, lj)
				mR[ri] = lj
				mL[lj] = ri
				mEdge[ri] = out
			}
			cur = p
		}
	}
	gotProven := 0
	ambAll := false
	for ri := 0; ri < nR; ri++ {
		if mR[ri] < 0 {
			return nil, false, bipartiteNoMatch
		}
		if !mEdge[ri].anyUnclear {
			gotProven++
		}
		if len(allAdj[ri]) > 1 {
			ambAll = true
		}
	}
	if gotProven < provenCount {
		return nil, false, bipartiteNoMatch
	}
	return mEdge, ambAll, bipartiteMatched
}

// matchUnorderedJSONArray matches two JSON arrays whose elements appear in a
// different order, including when elements ALSO carry newly minted dynamic
// values (UUIDs, timestamps, tokens) in the same call. Exact-value elements are
// paired first in O(N) via canonicalJSONNodeKey, then each remaining pair is
// compared once (with canonical-key deduplication) and matched via proven-first
// matchBipartiteOutcomes. Budget/depth/64-item exhaustion returns verdictUnclear
// naming the limit; only proven mismatches refuse.
func matchUnorderedJSONArray(sess *dynamicMatchSession, fieldName string, rv, lv []any, depth int) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	if depth > maxGenericDynamicJSONDepth {
		return sess.markUnclear(fieldName, "depth_limit_exceeded")
	}
	n := len(rv)
	recMatched := make([]bool, n)
	liveUsed := make([]bool, n)
	recCanons := make([]string, n)
	liveCanons := make([]string, n)
	reordered := false

	// Pass 1: pair exact-value equal elements in O(N) without size cap so large
	// reordered static arrays (e.g. >64 items) match cleanly without notice.
	liveByCanon := make(map[string][]int, n)
	for j := 0; j < n; j++ {
		k := canonicalJSONNodeKey(lv[j])
		liveCanons[j] = k
		liveByCanon[k] = append(liveByCanon[k], j)
	}
	for i := 0; i < n; i++ {
		k := canonicalJSONNodeKey(rv[i])
		recCanons[i] = k
		if js := liveByCanon[k]; len(js) > 0 {
			j := js[0]
			liveByCanon[k] = js[1:]
			recMatched[i] = true
			liveUsed[j] = true
			if i != j {
				reordered = true
			}
		}
	}

	var remRec, remLive []int
	for i := 0; i < n; i++ {
		if !recMatched[i] {
			remRec = append(remRec, i)
		}
		if !liveUsed[i] {
			remLive = append(remLive, i)
		}
	}
	m := len(remRec)
	if m == 0 {
		if reordered {
			sess.usedArrayReorder = true
		}
		return appMadeVerdict()
	}
	if m != len(remLive) {
		return refuseGeneric(reasonItemCount, fieldName)
	}
	if m == 1 {
		work := sess.clone()
		v := matchJSONNodes(work, fieldName, rv[remRec[0]], lv[remLive[0]], depth)
		if work.aborted {
			sess.aborted = true
			return genericMatchVerdict{}
		}
		if v.isRefused() {
			return v
		}
		if reordered || remRec[0] != remLive[0] {
			work.usedArrayReorder = true
		}
		sess.adopt(work)
		return v
	}
	if m > maxGenericDynamicArrayOrder {
		return sess.markUnclear(fieldName, "array_order_limit_exceeded")
	}

	work := sess.clone()
	canceled := func() bool {
		return work.canceled()
	}
	budgetExceeded := func() bool {
		return work.budgetExceeded()
	}
	type canonPair struct{ r, l string }
	memo := make(map[canonPair]genericBipartiteOutcome, m*m)
	var firstRefusal genericMatchVerdict
	matchEdges, ambiguous, status := matchBipartiteOutcomes(m, m, func(u, v int) genericBipartiteOutcome {
		cp := canonPair{r: recCanons[remRec[u]], l: liveCanons[remLive[v]]}
		if cached, ok := memo[cp]; ok {
			return cached
		}
		probe := work.clone()
		prevDyn := probe.dynCount
		prevUnclearCount := probe.unclearCount
		prevExisting := probe.usedExistingBinding
		ver := matchJSONNodes(probe, fieldName, rv[remRec[u]], lv[remLive[v]], depth)
		if probe.aborted {
			work.aborted = true
			return genericBipartiteOutcome{}
		}
		if ver.isRefused() {
			if !firstRefusal.isRefused() {
				firstRefusal = ver
			}
			memo[cp] = genericBipartiteOutcome{}
			return genericBipartiteOutcome{}
		}
		remHits := 0
		if probe.usedExistingBinding && !prevExisting {
			remHits = 1
		}
		out := genericBipartiteOutcome{
			matched:        true,
			rememberedHits: remHits,
			anyUnclear:     probe.unclearCount > prevUnclearCount,
			dynDiffs:       probe.dynCount - prevDyn,
		}
		memo[cp] = out
		return out
	}, canceled, budgetExceeded)
	switch status {
	case bipartiteCanceled:
		sess.aborted = true
		return genericMatchVerdict{}
	case bipartiteBudget:
		return sess.markUnclear(fieldName, "work_limit_exceeded")
	case bipartiteNoMatch:
		if firstRefusal.isRefused() {
			return firstRefusal
		}
		return refuseGeneric(reasonDynamicVal, fieldName)
	}

	// Re-apply matched pairs in recorded order onto work. If any element had >1
	// indistinguishable partner, avoid persisting ambiguous element bindings.
	beforeBindingsLen := len(work.bindings)
	applyMatched := func(target *dynamicMatchSession, order []int) genericMatchVerdict {
		for u := 0; u < m; u++ {
			v := matchJSONNodes(target, fieldName, rv[remRec[u]], lv[remLive[order[u]]], depth)
			if target.aborted {
				return genericMatchVerdict{}
			}
			if v.isRefused() {
				return v
			}
		}
		if target.anyUnclear {
			return unclearVerdict(target.unclearField)
		}
		return appMadeVerdict()
	}
	order := make([]int, m)
	for u := 0; u < m; u++ {
		order[u] = matchEdges[u].lIdx
	}
	vRes := applyMatched(work, order)
	if work.aborted {
		sess.aborted = true
		return genericMatchVerdict{}
	}
	if (vRes.isRefused() || work.echoConflict) && m == 2 {
		// When 2 elements share a cross-element dynamic UUID (e.g. linked list
		// [{id:u1,next:u2},{id:u2,next:u3}]), check the sole alternate pairing
		// so consistent cross-element echo bindings are preserved in O(1).
		alt := sess.clone()
		altOrder := []int{1 - order[0], 1 - order[1]}
		altV := applyMatched(alt, altOrder)
		if !alt.aborted && !altV.isRefused() && !alt.echoConflict {
			work = alt
			order = altOrder
			vRes = altV
			ambiguous = false
		}
	}
	if vRes.isRefused() {
		return vRes
	}
	for u := 0; u < m; u++ {
		if remRec[u] != remLive[order[u]] {
			reordered = true
			break
		}
	}
	if ambiguous {
		work.bindings = work.bindings[:beforeBindingsLen]
		work.usedArrayReorder = true
		work.usedUnorderedList = true
	} else if reordered {
		work.usedArrayReorder = true
		work.usedUnorderedList = true
	}
	sess.adopt(work)
	return vRes
}

func matchDynamicObjectKeys(sess *dynamicMatchSession, rv, lv map[string]any, recOnly, liveOnly []string, depth int) genericMatchVerdict {
	sess.usedDynamicKeyRename = true
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	if depth > maxGenericDynamicJSONDepth {
		return sess.markUnclear("object_keys", "depth_limit_exceeded")
	}
	if len(recOnly) == 1 {
		rk, lk := recOnly[0], liveOnly[0]
		if kv := matchTokenOrSegmented(sess, "", rk, lk); kv.isRefused() {
			return refuseGeneric(reasonKeyMismatch, rk)
		}
		return matchJSONNodes(sess, rk, rv[rk], lv[lk], depth+1)
	}
	slices.Sort(recOnly)
	slices.Sort(liveOnly)
	m := len(recOnly)
	if m != len(liveOnly) {
		return refuseGeneric(reasonKeyMismatch, "object_keys")
	}
	if m > maxGenericDynamicArrayOrder {
		return sess.markUnclear("object_keys", "array_order_limit_exceeded")
	}

	work := sess.clone()
	canceled := func() bool {
		return work.canceled()
	}
	budgetExceeded := func() bool {
		return work.budgetExceeded()
	}
	var firstRefusal genericMatchVerdict
	matchEdges, ambiguous, status := matchBipartiteOutcomes(m, m, func(u, v int) genericBipartiteOutcome {
		rk, lk := recOnly[u], liveOnly[v]
		probe := work.clone()
		if !probe.consumeNode() {
			return genericBipartiteOutcome{}
		}
		prevDyn := probe.dynCount
		prevUnclearCount := probe.unclearCount
		prevExisting := probe.usedExistingBinding
		kv := matchTokenOrSegmented(probe, "", rk, lk)
		if kv.isRefused() {
			if !firstRefusal.isRefused() {
				firstRefusal = refuseGeneric(reasonKeyMismatch, rk)
			}
			return genericBipartiteOutcome{}
		}
		vv := matchJSONNodes(probe, rk, rv[rk], lv[lk], depth+1)
		if probe.aborted {
			work.aborted = true
			return genericBipartiteOutcome{}
		}
		if vv.isRefused() {
			if !firstRefusal.isRefused() {
				firstRefusal = vv
			}
			return genericBipartiteOutcome{}
		}
		remHits := 0
		if probe.usedExistingBinding && !prevExisting {
			remHits = 1
		}
		return genericBipartiteOutcome{
			matched:        true,
			rememberedHits: remHits,
			anyUnclear:     probe.unclearCount > prevUnclearCount,
			dynDiffs:       probe.dynCount - prevDyn,
		}
	}, canceled, budgetExceeded)
	switch status {
	case bipartiteCanceled:
		sess.aborted = true
		return genericMatchVerdict{}
	case bipartiteBudget:
		return sess.markUnclear("object_keys", "work_limit_exceeded")
	case bipartiteNoMatch:
		if firstRefusal.isRefused() {
			return firstRefusal
		}
		return refuseGeneric(reasonKeyMismatch, "object_keys")
	}
	beforeBindingsLen := len(work.bindings)
	for u := 0; u < m; u++ {
		rk, lk := recOnly[u], liveOnly[matchEdges[u].lIdx]
		if kv := matchTokenOrSegmented(work, "", rk, lk); kv.isRefused() {
			return refuseGeneric(reasonKeyMismatch, rk)
		}
		if vv := matchJSONNodes(work, rk, rv[rk], lv[lk], depth+1); vv.isRefused() {
			return vv
		}
		if work.aborted {
			sess.aborted = true
			return genericMatchVerdict{}
		}
	}
	if ambiguous {
		work.bindings = work.bindings[:beforeBindingsLen]
		work.usedArrayReorder = true
	}
	sess.adopt(work)
	if work.anyUnclear {
		return unclearVerdict(work.unclearField)
	}
	return appMadeVerdict()
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

type textLinePart struct {
	body string
	eol  string
}

func splitLinesPreserveEOL(s string) []textLinePart {
	var parts []textLinePart
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			eol := "\n"
			end := i
			if i > start && s[i-1] == '\r' {
				eol = "\r\n"
				end = i - 1
			}
			parts = append(parts, textLinePart{body: s[start:end], eol: eol})
			start = i + 1
		}
	}
	if start < len(s) || len(parts) == 0 {
		parts = append(parts, textLinePart{body: s[start:], eol: ""})
	}
	return parts
}

func isPlainCommandVerb(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	hasAlpha := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasAlpha = true
		} else if c != '_' && c != '-' {
			return false
		}
	}
	return hasAlpha && s[0] != '_' && s[0] != '-'
}

func isRefusedCommandPair(rWord, lWord string, opts dynamicval.Options) bool {
	if rWord == lWord || !isPlainCommandVerb(rWord) || !isPlainCommandVerb(lWord) {
		return false
	}
	v, _, _ := dynamicval.MatchFieldValueVerdict("", rWord, lWord, opts)
	return v == dynamicval.VerdictDifferent
}

func looksLikeTimeOfDayToken(s string) bool {
	// Matches HH:MM, H:MM, HH:MM:SS, H:MM:SS, and optional.frac.
	n := len(s)
	if n < 4 || n > 18 {
		return false
	}
	c1 := strings.IndexByte(s, ':')
	if c1 != 1 && c1 != 2 {
		return false
	}
	for i := 0; i < c1; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	if c1+2 >= n || s[c1+1] < '0' || s[c1+1] > '5' || s[c1+2] < '0' || s[c1+2] > '9' {
		return false
	}
	rest := s[c1+3:]
	if len(rest) == 0 {
		return true
	}
	if rest[0] != ':' || len(rest) < 3 || rest[1] < '0' || rest[1] > '5' || rest[2] < '0' || rest[2] > '9' {
		return false
	}
	frac := rest[3:]
	if len(frac) == 0 {
		return true
	}
	if frac[0] != '.' || len(frac) < 2 {
		return false
	}
	for i := 1; i < len(frac); i++ {
		if frac[i] < '0' || frac[i] > '9' {
			return false
		}
	}
	return true
}

func isMeridiemToken(s string) bool {
	return strings.EqualFold(s, "AM") || strings.EqualFold(s, "PM")
}

func isTimezoneWordToken(s string) bool {
	switch strings.ToUpper(s) {
	case "Z", "UTC", "GMT", "IST",
		"EST", "EDT", "CST", "CDT", "MST", "MDT", "PST", "PDT",
		"AST", "ADT", "AKST", "AKDT", "HST", "NST", "NDT",
		"WET", "WEST", "CET", "CEST", "EET", "EEST", "BST", "MSK", "TRT",
		"JST", "KST", "SGT", "HKT", "PHT", "ICT", "WIB", "WITA", "WIT",
		"PKT", "GST", "IDT", "SAST", "CAT", "EAT", "WAT",
		"AEST", "AEDT", "ACST", "ACDT", "AWST", "NZST", "NZDT",
		"BRT", "BRST", "ART", "CLT", "CLST", "COT", "PET", "VET":
		return true
	default:
		return false
	}
}

func isMeridiemOrTimezonePair(rTok, lTok string) bool {
	return (isMeridiemToken(rTok) && isMeridiemToken(lTok)) ||
		(isTimezoneWordToken(rTok) && isTimezoneWordToken(lTok))
}

func allNonEmptyLinesAreJSON(lines []textLinePart) bool {
	found := false
	for _, l := range lines {
		t := bytes.TrimSpace([]byte(l.body))
		if len(t) == 0 {
			continue
		}
		if !looksLikeJSONContainer(t) || !json.Valid(t) {
			return false
		}
		found = true
	}
	return found
}

func matchStructuredLinesPrepared(sess *dynamicMatchSession, recLines, liveLines []textLinePart) genericMatchVerdict {
	return matchStructuredLinesPreparedWithMode(sess, recLines, liveLines, false)
}

func isRESPLines(lines []textLinePart) bool {
	if len(lines) < 3 {
		return false
	}
	if lines[0].eol != "\r\n" || lines[1].eol != "\r\n" {
		return false
	}
	l0, l1, l2 := lines[0].body, lines[1].body, lines[2].body
	if len(l0) < 2 || l0[0] != '*' || !isAllASCIIDigits(l0[1:]) {
		return false
	}
	if !isRESPBulkLengthLine(l1) {
		return false
	}
	cmdLen, err := strconv.Atoi(l1[1:])
	return err == nil && cmdLen > 0 && cmdLen <= 32 && len(l2) == cmdLen
}

func isRESPBulkLengthLine(s string) bool {
	return len(s) >= 2 && s[0] == '$' && isAllASCIIDigits(s[1:])
}

// parseRESPLineStructure walks single or pipelined RESP array requests split
// into textLineParts, returning the lower-cased command verbs, a mask of exact
// bulk-string $<len> header line positions (never matching value lines such as
// "$19.99" or "$19"), and field-name hints for HSET/HMSET/HSETNX hash values.
func parseRESPLineStructure(lines []textLinePart) (cmds []string, lenMask []bool, fieldHints map[int]string, ok bool) {
	lenMask = make([]bool, len(lines))
	i := 0
	for i < len(lines) {
		if lines[i].eol != "\r\n" {
			return nil, nil, nil, false
		}
		hdr := lines[i].body
		if len(hdr) < 2 || hdr[0] != '*' || !isAllASCIIDigits(hdr[1:]) {
			return nil, nil, nil, false
		}
		argc, err := strconv.Atoi(hdr[1:])
		if err != nil || argc < 1 || argc > 4096 {
			return nil, nil, nil, false
		}
		i++
		cmd := ""
		lastHashField := ""
		for k := 0; k < argc; k++ {
			if i >= len(lines) || lines[i].eol != "\r\n" || !isRESPBulkLengthLine(lines[i].body) {
				return nil, nil, nil, false
			}
			lenMask[i] = true
			argLen, err := strconv.Atoi(lines[i].body[1:])
			if err != nil || argLen < 0 {
				return nil, nil, nil, false
			}
			i++
			valStartLine := i
			rem := argLen
			for {
				if i >= len(lines) {
					return nil, nil, nil, false
				}
				bodyLen := len(lines[i].body)
				if rem == bodyLen {
					if lines[i].eol != "\r\n" {
						return nil, nil, nil, false
					}
					i++
					break
				}
				if rem < bodyLen || len(lines[i].eol) == 0 {
					return nil, nil, nil, false
				}
				rem -= bodyLen + len(lines[i].eol)
				i++
			}
			singleLine := i == valStartLine+1
			if k == 0 {
				if !singleLine {
					return nil, nil, nil, false
				}
				cmd = strings.ToLower(lines[valStartLine].body)
			} else if (cmd == "hset" || cmd == "hmset" || cmd == "hsetnx") && k >= 2 && singleLine {
				if k%2 == 0 {
					lastHashField = lines[valStartLine].body
				} else if lastHashField != "" {
					if fieldHints == nil {
						fieldHints = make(map[int]string, 4)
					}
					fieldHints[valStartLine] = lastHashField
				}
			}
		}
		cmds = append(cmds, cmd)
	}
	return cmds, lenMask, fieldHints, len(cmds) > 0 && i == len(lines)
}

func isUnnamedPlainNumberAllowed(sess *dynamicMatchSession, rTok, lTok string) bool {
	if sess == nil || !sess.provenWrite {
		return false
	}
	if !isTDSSQLNumericLiteral(rTok) || !isTDSSQLNumericLiteral(lTok) {
		return false
	}
	isKnownNum := (sess.opts.IsKnownValue != nil && (sess.opts.IsKnownValue(rTok) || sess.opts.IsKnownValue(lTok))) ||
		(sess.opts.IsKnownRecordedValue != nil && sess.opts.IsKnownRecordedValue(lTok)) ||
		(sess.opts.SeenClear != nil && sess.opts.SeenClear(lTok))
	return !isKnownNum
}

func matchStructuredLinesPreparedWithMode(sess *dynamicMatchSession, recLines, liveLines []textLinePart, inBinaryRun bool) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	if len(recLines) == 0 && len(liveLines) == 0 {
		return sameVerdict()
	}
	var recRESPCmds, liveRESPCmds []string
	var recRESPLenMask, liveRESPLenMask []bool
	var liveRESPFieldHints map[int]string
	isRESP := false
	if !inBinaryRun && isRESPLines(recLines) && isRESPLines(liveLines) {
		var okR, okL bool
		recRESPCmds, recRESPLenMask, _, okR = parseRESPLineStructure(recLines)
		liveRESPCmds, liveRESPLenMask, liveRESPFieldHints, okL = parseRESPLineStructure(liveLines)
		isRESP = okR && okL
	}
	if isRESP {
		if len(recRESPCmds) != len(liveRESPCmds) {
			return refuseGeneric(reasonCommand, "resp_command")
		}
		for ci := range recRESPCmds {
			if recRESPCmds[ci] != liveRESPCmds[ci] {
				return refuseGeneric(reasonCommand, "resp_command")
			}
		}
	}
	if len(recLines) != len(liveLines) {
		if len(recLines) > 0 && len(liveLines) > 0 {
			rToks, _ := splitLineTokens(recLines[0].body)
			lToks, _ := splitLineTokens(liveLines[0].body)
			if !inBinaryRun && len(rToks) > 0 && len(lToks) > 0 &&
				isRefusedCommandPair(rToks[0], lToks[0], sess.opts) {
				return refuseGeneric(reasonCommand, "line_0_command")
			}
			if allNonEmptyLinesAreJSON(recLines) && allNonEmptyLinesAreJSON(liveLines) {
				return refuseGeneric(reasonItemCount, "ndjson_lines")
			}
		}
		return sess.markUnclear("lines", "line_count_unclear")
	}
	limit := len(recLines)
	hitLimit := false
	if limit > maxGenericDynamicLineCount {
		limit = maxGenericDynamicLineCount
		hitLimit = true
	}
	for i := 0; i < limit; i++ {
		if sess.canceled() {
			return genericMatchVerdict{}
		}
		if recLines[i].eol != liveLines[i].eol {
			sess.markUnclear("lines", "line_eol_unclear")
		}
		rl, ll := recLines[i].body, liveLines[i].body
		if rl == ll {
			if inBinaryRun && isContentLengthHeaderLine(rl) {
				continue
			}
			if reqBytesContainDateCandidate([]byte(rl)) {
				toks, _ := splitLineTokens(rl)
				for ti, tok := range toks {
					sess.noteEqualLeaf(inferFieldHint(toks, ti), tok)
				}
			} else {
				sess.equalLeafCount++
			}
			continue
		}
		// In RESP requests, differing bulk-string length header lines
		// ($187 -> $186) are byte counts, not currency amounts; skip without
		// marking Unclear so the value line at i+1 carries the true verdict.
		if isRESP && i < len(recRESPLenMask) && i < len(liveRESPLenMask) && recRESPLenMask[i] && liveRESPLenMask[i] {
			continue
		}
		lineHint := ""
		if liveRESPFieldHints != nil {
			lineHint = liveRESPFieldHints[i]
		}
		if v := matchStructuredLineWithHint(sess, rl, ll, i == 0, inBinaryRun, lineHint); v.isRefused() {
			return v
		}
		if sess.aborted {
			return genericMatchVerdict{}
		}
	}
	if hitLimit {
		return sess.markUnclear("lines", "line_limit_exceeded")
	}
	if sess.anyUnclear {
		return unclearVerdict(sess.unclearField)
	}
	return appMadeVerdict()
}

func matchStructuredLine(sess *dynamicMatchSession, rl, ll string, isFirstLine bool) genericMatchVerdict {
	return matchStructuredLineWithHint(sess, rl, ll, isFirstLine, false, "")
}

func matchStructuredLineWithHint(sess *dynamicMatchSession, rl, ll string, isFirstLine, inBinaryRun bool, lineHint string) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	rt := bytes.TrimSpace([]byte(rl))
	lt := bytes.TrimSpace([]byte(ll))
	if looksLikeJSONContainer(rt) && looksLikeJSONContainer(lt) && json.Valid(rt) && json.Valid(lt) {
		return matchJSONBytes(sess, rt, lt)
	}

	if inBinaryRun && isContentLengthHeaderLine(rl) && isContentLengthHeaderLine(ll) {
		sess.usedDyn = true
		sess.dynCount++
		return appMadeVerdict()
	}

	// Header-style "Name: Value" lines (e.g. text RPC / wire headers).
	if rName, rVal, rOK := splitHeaderLine(rl); rOK {
		if lName, lVal, lOK := splitHeaderLine(ll); lOK {
			if rName != lName {
				return refuseGeneric(reasonKeyMismatch, rName)
			}
			if handled, v := sess.matchInlineMaskedHeaderValue(rName, rVal, lVal); handled {
				return v
			}
			if strings.EqualFold(rName, "content-length") && isPlainNumericWord(rVal) && isPlainNumericWord(lVal) {
				return sess.markUnclear(rName, "content_length_unclear")
			}
			if dynamicval.IsCredentialHeader(rName) || strings.EqualFold(rName, "cookie") || dynamicval.IsCorrelationHeader(rName) {
				if kind, ok := dynamicval.MatchHeader(rName, rVal, lVal, sess.opts); ok {
					sess.usedDyn = true
					sess.dynCount++
					sess.noteBareReceiptScalarDiff(rName, rVal, lVal)
					if kind != dynamicval.KindTimestamp && dynamicval.IsCorrelationHeader(rName) {
						switch sess.checkExistingBinding(rVal, lVal) {
						case bindingMatched:
							return appMadeVerdict()
						case bindingConflict:
							sess.echoConflict = true
							return sess.markUnclear(rName, "echo_conflict")
						}
						sess.bindLocal(rVal, lVal, true)
					}
					return appMadeVerdict()
				}
				return sess.matchDynamicValue(rName, rVal, lVal)
			}
			if looksLikeJSONContainer([]byte(rVal)) && looksLikeJSONContainer([]byte(lVal)) &&
				json.Valid([]byte(rVal)) && json.Valid([]byte(lVal)) {
				return matchJSONBytes(sess, []byte(rVal), []byte(lVal))
			}
			return matchTokenOrSegmented(sess, rName, rVal, lVal)
		}
	}

	rToks, rSeps := splitLineTokens(rl)
	lToks, lSeps := splitLineTokens(ll)
	if len(rToks) == 0 || len(lToks) == 0 {
		if len(rToks) == 0 && len(lToks) == 0 {
			return sess.markUnclear("line", "spacing_unclear")
		}
		return sess.markUnclear("line", "token_count_unclear")
	}
	if !inBinaryRun && isRefusedCommandPair(rToks[0], lToks[0], sess.opts) {
		return refuseGeneric(reasonCommand, "command")
	}
	if inBinaryRun && !strings.EqualFold(rToks[0], lToks[0]) && isQueryCommandVerb(rToks[0]) && isQueryCommandVerb(lToks[0]) {
		return refuseGeneric(reasonCommand, "command")
	}
	if len(rToks) != len(lToks) {
		// Refuse another token count when the first word is the same plain
		// command verb and every argument token is a plain command word/value;
		// keep Unclear for free text / prose.
		if !inBinaryRun && rToks[0] == lToks[0] &&
			isKnownOrUpperCommandVerb(rToks[0]) &&
			allPlainCommandArgTokens(rToks[1:]) &&
			allPlainCommandArgTokens(lToks[1:]) {
			return refuseGeneric(reasonItemCount, "line_tokens")
		}
		return sess.markUnclear("line", "token_count_unclear")
	}
	if len(rSeps) != len(lSeps) {
		sess.markUnclear("line", "spacing_unclear")
	} else {
		for i := range rSeps {
			if rSeps[i] != lSeps[i] {
				sess.markUnclear("line", "spacing_unclear")
				break
			}
		}
	}
	limit := len(rToks)
	hitLimit := false
	if limit > maxGenericDynamicTokCount {
		limit = maxGenericDynamicTokCount
		hitLimit = true
	}
	for i := 0; i < limit; i++ {
		if sess.canceled() {
			return genericMatchVerdict{}
		}
		rTok, lTok := rToks[i], lToks[i]
		if rTok == lTok {
			sess.noteEqualLeaf(inferFieldHint(rToks, i), rTok)
			continue
		}
		if i == 0 {
			if v := matchSingleStructuredToken(sess, lineHint, rTok, lTok, isFirstLine && !inBinaryRun); v.isRefused() {
				if lineHint == "" && isUnnamedPlainNumberAllowed(sess, rTok, lTok) {
					sess.usedUnnamedPlainNumber = true
					sess.markUnclear("number", "unnamed_number_unclear")
					continue
				}
				return v
			}
			continue
		}
		hint := inferFieldHint(rToks, i)
		if v := matchSingleStructuredToken(sess, hint, rTok, lTok, false); v.isRefused() {
			prevIsTime := i > 0 && looksLikeTimeOfDayToken(rToks[i-1]) && looksLikeTimeOfDayToken(lToks[i-1])
			prevIsTimeMeridiem := i > 1 && looksLikeTimeOfDayToken(rToks[i-2]) && looksLikeTimeOfDayToken(lToks[i-2]) &&
				(strings.EqualFold(rToks[i-1], "am") || strings.EqualFold(rToks[i-1], "pm")) &&
				(strings.EqualFold(lToks[i-1], "am") || strings.EqualFold(lToks[i-1], "pm"))
			if (prevIsTime || prevIsTimeMeridiem) && isMeridiemOrTimezonePair(rTok, lTok) {
				sess.markUnclear("time_zone", "time_meridiem_or_zone")
				continue
			}
			if i > 0 && isEnglishMonthNameToken(rToks[i-1]) && isEnglishMonthNameToken(lToks[i-1]) &&
				isCalendarDayOfMonthToken(rTok) && isCalendarDayOfMonthToken(lTok) {
				sess.markUnclear("day", "month_day_unclear")
				continue
			}
			if hint == "" && isUnnamedPlainNumberAllowed(sess, rTok, lTok) {
				sess.usedUnnamedPlainNumber = true
				sess.markUnclear("number", "unnamed_number_unclear")
				continue
			}
			return v
		}
	}
	if hitLimit {
		return sess.markUnclear("tokens", "token_limit_exceeded")
	}
	if sess.anyUnclear {
		return unclearVerdict(sess.unclearField)
	}
	return appMadeVerdict()
}

func isEnglishMonthNameToken(tok string) bool {
	switch strings.ToLower(strings.TrimSpace(tok)) {
	case "jan", "january", "feb", "february", "mar", "march",
		"apr", "april", "may", "jun", "june", "jul", "july",
		"aug", "august", "sep", "sept", "september", "oct", "october",
		"nov", "november", "dec", "december":
		return true
	}
	return false
}

func isCalendarDayOfMonthToken(tok string) bool {
	if len(tok) == 0 || len(tok) > 2 {
		return false
	}
	n := 0
	for i := 0; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return false
		}
		n = n*10 + int(tok[i]-'0')
	}
	return n >= 1 && n <= 31
}

func isContentLengthHeaderLine(line string) bool {
	colon := strings.IndexByte(line, ':')
	if colon <= 0 {
		return false
	}
	if !strings.EqualFold(line[:colon], "content-length") {
		return false
	}
	val := strings.TrimSpace(line[colon+1:])
	return isPlainNumericWord(val)
}

func splitHeaderLine(line string) (name, val string, ok bool) {
	idx := strings.Index(line, ": ")
	if idx <= 0 {
		return "", "", false
	}
	name = line[:idx]
	for i := 0; i < len(name); i++ {
		c := name[i]
		isValid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !isValid {
			return "", "", false
		}
	}
	return name, line[idx+2:], true
}

func splitLineTokens(line string) (tokens []string, seps []string) {
	i := 0
	n := len(line)
	for i < n {
		sepStart := i
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		seps = append(seps, line[sepStart:i])
		if i >= n {
			break
		}
		tokStart := i
		quote := byte(0)
		if line[i] == '\'' || line[i] == '"' {
			quote = line[i]
			i++
			for i < n && line[i] != quote {
				if line[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				i++
			}
			if i < n {
				i++
			}
		} else if line[i] == '{' || line[i] == '[' {
			depth := 0
			inStr := false
			for i < n {
				ch := line[i]
				if inStr {
					if ch == '\\' && i+1 < n {
						i += 2
						continue
					}
					if ch == '"' {
						inStr = false
					}
				} else {
					switch ch {
					case '"':
						inStr = true
					case '{', '[':
						depth++
					case '}', ']':
						depth--
						if depth == 0 {
							i++
							goto tokDone
						}
					}
				}
				i++
			}
		} else {
			for i < n && line[i] != ' ' && line[i] != '\t' {
				i++
			}
		}
	tokDone:
		tokens = append(tokens, line[tokStart:i])
	}
	return tokens, seps
}

func inferFieldHint(toks []string, idx int) string {
	if idx <= 0 {
		return ""
	}
	if toks[idx-1] == "=" && idx >= 2 {
		col := strings.Trim(toks[idx-2], "`\"'(),")
		if dot := strings.LastIndexByte(col, '.'); dot >= 0 && dot+1 < len(col) {
			col = strings.Trim(col[dot+1:], "`\"'(),")
		}
		if isPlainIdentifierWord(col) {
			return strings.ToLower(col)
		}
	}
	prev := strings.ToLower(strings.TrimRight(toks[idx-1], ":="))
	switch prev {
	case "limit", "offset":
		return prev
	case "auth", "bearer":
		return "token"
	case "sess", "session", "sessions":
		return "session_id"
	case "expirations":
		return "expiration"
	case "token", "nonce", "id", "request_id", "trace_id", "timestamp", "ts", "time", "key":
		return prev
	}
	return ""
}

func isPlainIdentifierWord(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func isPlainNumericWord(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	i := 0
	if s[0] == '-' || s[0] == '+' {
		i = 1
		if i >= len(s) {
			return false
		}
	}
	digits := 0
	dots := 0
	for ; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if c == '.' && dots == 0 {
			dots++
		} else {
			return false
		}
	}
	return digits > 0
}

func matchSingleStructuredToken(sess *dynamicMatchSession, hint, rTok, lTok string, posZero bool) genericMatchVerdict {
	if rTok == lTok {
		return sameVerdict()
	}
	if looksLikeJSONContainer([]byte(rTok)) && looksLikeJSONContainer([]byte(lTok)) &&
		json.Valid([]byte(rTok)) && json.Valid([]byte(lTok)) {
		return matchJSONBytes(sess, []byte(rTok), []byte(lTok))
	}
	// Semicolon-delimited key=value fields (e.g. "item=book;qty=1"): each
	// key=value entry is an own structural field whose value refusal stays
	// refused, while differing trailing/extra piece counts stay guarded by
	// whole-value dynamicval.
	if (strings.IndexByte(rTok, ';') >= 0 || strings.IndexByte(lTok, ';') >= 0) &&
		strings.IndexByte(rTok, '=') > 0 && strings.IndexByte(lTok, '=') > 0 {
		rParts := strings.Split(rTok, ";")
		lParts := strings.Split(lTok, ";")
		n := min(len(rParts), len(lParts))
		probe := sess.clone()
		for i := 0; i < n; i++ {
			if rParts[i] == lParts[i] {
				if eq := strings.IndexByte(rParts[i], '='); eq > 0 {
					probe.noteEqualLeaf(rParts[i][:eq], rParts[i][eq+1:])
				} else {
					probe.noteEqualLeaf(hint, rParts[i])
				}
				continue
			}
			if rEq := strings.IndexByte(rParts[i], '='); rEq > 0 {
				if lEq := strings.IndexByte(lParts[i], '='); lEq == rEq && rParts[i][:rEq] == lParts[i][:lEq] {
					if v := matchSingleStructuredToken(probe, rParts[i][:rEq], rParts[i], lParts[i], false); v.isRefused() {
						return v
					}
					continue
				}
			}
			if v := matchSingleStructuredToken(probe, hint, rParts[i], lParts[i], false); v.isRefused() {
				return guardCutPieceVerdict(sess, hint, rTok, lTok, v)
			}
		}
		if len(rParts) != len(lParts) {
			return guardCutPieceVerdict(sess, hint, rTok, lTok, refuseGeneric(reasonItemCount, hint))
		}
		sess.adopt(probe)
		if probe.anyUnclear {
			return unclearVerdict(probe.unclearField)
		}
		return appMadeVerdict()
	}
	// SMTP angle-bracketed addresses — handle both prefixed ("TO:<addr>",
	// "FROM:<addr>") and bare ("<addr>") forms as own structural units,
	// stripping '<' and '>' before judging so dynamicval sees the plain email
	// address and refuses alice@example.com vs bob@example.com.
	if rColon := strings.IndexByte(rTok, ':'); rColon > 0 {
		if lColon := strings.IndexByte(lTok, ':'); lColon == rColon && strings.EqualFold(rTok[:rColon], lTok[:lColon]) {
			rRest, lRest := rTok[rColon+1:], lTok[lColon+1:]
			if rAddr, lAddr, ok := stripMatchingAngleBrackets(rRest, lRest); ok {
				return matchTokenOrSegmented(sess, hint, rAddr, lAddr)
			}
		}
	}
	if rAddr, lAddr, ok := stripMatchingAngleBrackets(rTok, lTok); ok {
		return matchTokenOrSegmented(sess, hint, rAddr, lAddr)
	}
	// Structured key=value token (own unit, allowed at any position including 0).
	// Skip URLs and slash-prefixed paths (e.g. "/fixed/2026-12-26?req=<uuid>")
	// so matchURLOrPathStructured parses path segments and query parameters cleanly.
	if !strings.HasPrefix(rTok, "/") && !hasHTTPURLSchemeStr(rTok) {
		if rEq := strings.IndexByte(rTok, '='); rEq > 0 {
			if lEq := strings.IndexByte(lTok, '='); lEq == rEq && rTok[:rEq] == lTok[:lEq] {
				field := rTok[:rEq]
				if handled, v := sess.matchInlineMaskedValue(field, rTok, lTok); handled {
					return v
				}
				rv, lv := rTok[rEq+1:], lTok[lEq+1:]
				if looksLikeJSONContainer([]byte(rv)) && looksLikeJSONContainer([]byte(lv)) &&
					json.Valid([]byte(rv)) && json.Valid([]byte(lv)) {
					return matchJSONBytes(sess, []byte(rv), []byte(lv))
				}
				rvUnq, lvUnq, ok := stripMatchingQuotes(rv, lv)
				if !ok {
					return sess.markUnclear(field, "quote_mismatch_unclear")
				}
				return matchTokenOrSegmented(sess, field, rvUnq, lvUnq)
			}
		}
	}
	if posZero {
		if isRefusedCommandPair(rTok, lTok, sess.opts) {
			return refuseGeneric(reasonCommand, "command")
		}
		// Non-command position-0 token (e.g. log timestamp "2026-12-23T10:00:00Z"
		// or weekday/month): judge via matchTokenOrSegmented rather than refusing.
		return matchTokenOrSegmented(sess, hint, rTok, lTok)
	}
	if handled, v := sess.matchInlineMaskedValue(hint, rTok, lTok); handled {
		return v
	}
	rvUnq, lvUnq, ok := stripMatchingQuotes(rTok, lTok)
	if !ok {
		return sess.markUnclear(hint, "quote_mismatch_unclear")
	}
	return matchTokenOrSegmented(sess, hint, rvUnq, lvUnq)
}

func (s *dynamicMatchSession) matchInlineMaskedValue(fieldName, rv, lv string) (bool, genericMatchVerdict) {
	if s.noiseChecker == nil || !s.noiseChecker.IsNoisy(rv) {
		return false, genericMatchVerdict{}
	}
	if rv == lv {
		s.noteEqualLeaf(fieldName, rv)
		return true, sameVerdict()
	}
	if len(lv) == 0 {
		return true, refuseGeneric(reasonDynamicVal, fieldName)
	}
	if fieldName != "" && (dynamicval.IsCredentialHeader(fieldName) || strings.EqualFold(fieldName, "cookie") || dynamicval.IsCorrelationHeader(fieldName)) {
		s.maskedInlineCount++
		return true, s.markUnclear(fieldName, "masked_inline_value")
	}
	// A noise mark only decides whether a recording MAY fit; evaluate the
	// field as if unmarked first so fewer unclear leaves, known values, same
	// clock distance, and equal leaves rank identically to unmarked fields.
	// Only a refusal is downgraded to unclear.
	prevUnclear := s.unclearCount
	prevBareRefused := s.bareReceiptWriteRefused
	prevUnclearTokens := len(s.unclearRecTokens)
	probe := s.clone()
	probe.noiseChecker = nil
	v := matchTokenOrSegmented(probe, fieldName, rv, lv)
	if probe.aborted {
		s.aborted = true
		return true, genericMatchVerdict{}
	}
	probe.bareReceiptWriteRefused = prevBareRefused
	if !v.isRefused() {
		s.adopt(probe)
		if len(s.unclearRecTokens) > prevUnclearTokens {
			s.unclearRecTokens = s.unclearRecTokens[:prevUnclearTokens]
		}
		if len(s.unclearLiveTokens) > prevUnclearTokens {
			s.unclearLiveTokens = s.unclearLiveTokens[:prevUnclearTokens]
		}
		if delta := s.unclearCount - prevUnclear; delta > 0 {
			s.maskedInlineCount += delta
		}
		return true, v
	}
	s.maskedInlineCount++
	return true, s.markUnclear(fieldName, "masked_inline_value")
}

func (s *dynamicMatchSession) matchInlineMaskedHeaderValue(fieldName, rv, lv string) (bool, genericMatchVerdict) {
	if handled, v := s.matchInlineMaskedValue(fieldName, rv, lv); handled {
		return true, v
	}
	if s.noiseChecker == nil {
		return false, genericMatchVerdict{}
	}
	if rScheme, rRest, ok1 := strings.Cut(rv, " "); ok1 && rScheme != "" && rRest != "" {
		if lScheme, lRest, ok2 := strings.Cut(lv, " "); ok2 && strings.EqualFold(rScheme, lScheme) {
			if handled, v := s.matchInlineMaskedValue(fieldName, rRest, lRest); handled {
				return true, v
			}
		}
	}
	return false, genericMatchVerdict{}
}

// isKnownOrUpperCommandVerb reports whether s is a recognized text-protocol
// command verb (memcached, Redis, NATS, SMTP, STOMP, generic RPC) or an
// ALL-UPPERCASE ASCII command verb (len >= 2), distinguishing structured
// protocol commands from free-text prose for token-count refusal.
func isKnownOrUpperCommandVerb(s string) bool {
	if !isPlainCommandVerb(s) {
		return false
	}
	if len(s) >= 2 {
		allUpper := true
		for i := 0; i < len(s); i++ {
			c := s[i]
			if (c < 'A' || c > 'Z') && c != '_' && c != '-' {
				allUpper = false
				break
			}
		}
		if allUpper {
			return true
		}
	}
	switch strings.ToLower(s) {
	case "get", "gets", "gat", "gats", "mget", "set", "add", "replace",
		"append", "prepend", "cas", "delete", "del", "incr", "decr", "touch",
		"stats", "version", "pub", "sub", "unsub", "hpub", "msg", "hmsg",
		"connect", "info", "ping", "pong", "auth", "select",
		"hget", "hset", "hmget", "hmset", "hdel", "hgetall",
		"lpush", "rpush", "lpop", "rpop", "lrange", "llen",
		"sadd", "srem", "smembers", "sismember", "zadd", "zrem", "zrange",
		"expire", "ttl", "pttl", "exists", "keys", "scan",
		"publish", "subscribe", "unsubscribe",
		"helo", "ehlo", "mail", "rcpt", "data", "vrfy", "expn", "quit", "noop", "rset",
		"send", "ack", "nack", "begin", "commit", "abort",
		"fetch", "read", "write", "put", "post", "head", "list", "count",
		"search", "find", "query", "exec", "eval", "call":
		return true
	}
	return false
}

// allPlainCommandArgTokens reports whether every argument token is a plain
// protocol word/key/number (no quoted multi-word strings or prose punctuation)
// so command token-count diffs refuse while keeping free text Unclear.
func allPlainCommandArgTokens(toks []string) bool {
	for _, t := range toks {
		if len(t) == 0 || len(t) > 128 {
			return false
		}
		if t[0] == '"' || t[0] == '\'' || t[0] == '{' || t[0] == '[' {
			return false
		}
		last := t[len(t)-1]
		if last == '.' || last == ',' || last == '!' || last == '?' || last == ';' {
			return false
		}
		for i := 0; i < len(t); i++ {
			c := t[i]
			if c <= 0x20 || c == 0x7f || c == ',' || c == '!' || c == '?' {
				return false
			}
		}
	}
	return true
}

func stripMatchingAngleBrackets(a, b string) (string, string, bool) {
	if len(a) >= 3 && len(b) >= 3 && a[0] == '<' && a[len(a)-1] == '>' && b[0] == '<' && b[len(b)-1] == '>' {
		return a[1 : len(a)-1], b[1 : len(b)-1], true
	}
	return "", "", false
}

func stripMatchingQuotes(a, b string) (string, string, bool) {
	if len(a) >= 2 && (a[0] == '\'' || a[0] == '"') && a[len(a)-1] == a[0] {
		if len(b) < 2 || b[0] != a[0] || b[len(b)-1] != a[0] {
			return "", "", false
		}
		return a[1 : len(a)-1], b[1 : len(b)-1], true
	}
	if len(b) >= 2 && (b[0] == '\'' || b[0] == '"') && b[len(b)-1] == b[0] {
		return "", "", false
	}
	return a, b, true
}

// dateTimeShape classifies common date/time string formats so they are
// NEVER split on ':', '/', '-', or '.' into plain numbers before dynamicval.
type dateTimeShape uint8

const (
	dtShapeNone      dateTimeShape = iota
	dtShapeHM                      // HH:MM
	dtShapeHMS                     // HH:MM:SS[.frac][tz]
	dtShapeYMD_Dash                // YYYY-MM-DD
	dtShapeYMD_Slash               // YYYY/MM/DD[ HH:MM[:SS...]]
	dtShapeDMY_Slash               // DD/MM/YYYY or MM/DD/YYYY[ HH:MM[:SS...]]
	dtShapeYMD_Dot                 // YYYY.MM.DD[ HH:MM[:SS...]]
	dtShapeDMY_Dash                // DD-MM-YYYY or MM-DD-YYYY[ HH:MM[:SS...]]
	dtShapeYMD_HM                  // YYYY-MM-DD[T ]HH:MM
	dtShapeYMD_HMS                 // YYYY-MM-DD[T ]HH:MM:SS[.frac][tz]
	dtShapeLDAP                    // YYYYMMDDHHMMSS[.0]Z
)

func isTwoDigitRange(s string, lo, hi int) bool {
	if len(s) != 2 || s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' {
		return false
	}
	v := int(s[0]-'0')*10 + int(s[1]-'0')
	return v >= lo && v <= hi
}

func isFourDigitYear(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := 0; i < 4; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	return y >= 1900 && y <= 2199
}

func isTimeHM(s string) bool {
	return len(s) == 5 && s[2] == ':' && isTwoDigitRange(s[0:2], 0, 23) && isTwoDigitRange(s[3:5], 0, 59)
}

func isTimeHMSWithOptFracTZ(s string) bool {
	if len(s) < 8 || s[2] != ':' || s[5] != ':' {
		return false
	}
	if !isTwoDigitRange(s[0:2], 0, 23) || !isTwoDigitRange(s[3:5], 0, 59) || !isTwoDigitRange(s[6:8], 0, 60) {
		return false
	}
	pos := 8
	if pos < len(s) && s[pos] == '.' {
		pos++
		start := pos
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			pos++
		}
		if pos == start || pos-start > 9 {
			return false
		}
	}
	if pos == len(s) {
		return true
	}
	switch s[pos] {
	case 'Z', 'z':
		return pos+1 == len(s)
	case '+', '-':
		rest := s[pos+1:]
		switch len(rest) {
		case 2, 4:
			return isAllASCIIDigits(rest)
		case 5:
			return rest[2] == ':' && isAllASCIIDigits(rest[:2]) && isAllASCIIDigits(rest[3:])
		}
	}
	return false
}

func dateTimeShapeOf(s string) dateTimeShape {
	if len(s) < 5 || len(s) > 40 {
		return dtShapeNone
	}
	if isTimeHM(s) {
		return dtShapeHM
	}
	if isTimeHMSWithOptFracTZ(s) {
		return dtShapeHMS
	}
	// LDAP GeneralizedTime: YYYYMMDDHHMMSSZ or YYYYMMDDHHMMSS.0Z
	if (len(s) == 15 || len(s) == 17) && (s[len(s)-1] == 'Z' || s[len(s)-1] == 'z') && isAllASCIIDigits(s[:14]) && isFourDigitYear(s[:4]) {
		if len(s) == 15 || (s[14] == '.' && s[15] >= '0' && s[15] <= '9') {
			return dtShapeLDAP
		}
	}
	if len(s) >= 10 {
		datePart := s[:10]
		rest := ""
		hasTime := false
		if len(s) > 10 {
			if s[10] != ' ' && s[10] != 'T' {
				return dtShapeNone
			}
			rest = s[11:]
			hasTime = true
		}
		if datePart[4] == '-' && datePart[7] == '-' && isFourDigitYear(datePart[:4]) &&
			isTwoDigitRange(datePart[5:7], 1, 12) && isTwoDigitRange(datePart[8:10], 1, 31) {
			if !hasTime {
				return dtShapeYMD_Dash
			}
			if isTimeHM(rest) {
				return dtShapeYMD_HM
			}
			if isTimeHMSWithOptFracTZ(rest) {
				return dtShapeYMD_HMS
			}
			return dtShapeNone
		}
		if datePart[4] == '/' && datePart[7] == '/' && isFourDigitYear(datePart[:4]) &&
			isTwoDigitRange(datePart[5:7], 1, 12) && isTwoDigitRange(datePart[8:10], 1, 31) {
			if !hasTime || isTimeHM(rest) || isTimeHMSWithOptFracTZ(rest) {
				return dtShapeYMD_Slash
			}
			return dtShapeNone
		}
		if datePart[2] == '/' && datePart[5] == '/' && isFourDigitYear(datePart[6:10]) &&
			isTwoDigitRange(datePart[0:2], 1, 31) && isTwoDigitRange(datePart[3:5], 1, 31) {
			if !hasTime || isTimeHM(rest) || isTimeHMSWithOptFracTZ(rest) {
				return dtShapeDMY_Slash
			}
			return dtShapeNone
		}
		if datePart[4] == '.' && datePart[7] == '.' && isFourDigitYear(datePart[:4]) &&
			isTwoDigitRange(datePart[5:7], 1, 12) && isTwoDigitRange(datePart[8:10], 1, 31) {
			if !hasTime || isTimeHM(rest) || isTimeHMSWithOptFracTZ(rest) {
				return dtShapeYMD_Dot
			}
			return dtShapeNone
		}
		if datePart[2] == '-' && datePart[5] == '-' && isFourDigitYear(datePart[6:10]) &&
			isTwoDigitRange(datePart[0:2], 1, 31) && isTwoDigitRange(datePart[3:5], 1, 31) {
			if !hasTime || isTimeHM(rest) || isTimeHMSWithOptFracTZ(rest) {
				return dtShapeDMY_Dash
			}
			return dtShapeNone
		}
	}
	return dtShapeNone
}

func isDateOrTimeShapePair(a, b string) bool {
	sa := dateTimeShapeOf(a)
	if sa != dtShapeNone && sa == dateTimeShapeOf(b) {
		return true
	}
	if _, _, okA := dynamicval.ParseExtraDateForm(a); okA {
		if _, _, okB := dynamicval.ParseExtraDateForm(b); okB {
			return true
		}
	}
	return false
}

// guardCutPieceVerdict ensures a cut piece (substrings split on ':', ';',
// or shared prefix/suffix) NEVER refuses when dynamicval on the WHOLE value
// returns VerdictUnclear (or VerdictAppMinted).
func guardCutPieceVerdict(sess *dynamicMatchSession, fieldName, wholeRec, wholeLive string, cutV genericMatchVerdict) genericMatchVerdict {
	if !cutV.isRefused() || sess.aborted {
		return cutV
	}
	wholeVerdict, wholeKind, wholeReason := dynamicval.MatchFieldValueVerdict(fieldName, wholeRec, wholeLive, sess.opts)
	switch wholeVerdict {
	case dynamicval.VerdictAppMinted:
		if sess.tdsReadCommand && isTDSReadUUIDPair(wholeKind, wholeRec, wholeLive) && !sess.allowTDSReadUnboundUUIDForField(fieldName, wholeRec, wholeLive, false) {
			if sess.noiseChecker != nil && sess.noiseChecker.IsNoisy(wholeRec) {
				sess.maskedInlineCount++
				return sess.markUnclear(fieldName, "masked_inline_value")
			}
			return refuseGeneric(reasonTDSReadUnboundID, fieldName)
		}
		sess.usedDyn = true
		sess.dynCount++
		if wholeKind == dynamicval.KindTimestamp {
			sess.noteClockDateZoneRank(wholeRec, wholeLive)
			if sameExactClockDistance(wholeRec, wholeLive, sess.opts) {
				sess.sameDistDateCount++
			} else {
				sess.missedSameClockDist = true
			}
			if isBareCalendarDate(wholeLive) {
				sess.diffBareDateCount++
			}
			if isKnownDateForClockOrder(fieldName, wholeLive, sess.opts) {
				sess.missedInboundDate = true
			}
		}
		if wholeKind != dynamicval.KindTimestamp {
			sess.bindLocal(wholeRec, wholeLive, true)
		}
		sess.noteBareReceiptScalarDiff(fieldName, wholeRec, wholeLive)
		return appMadeVerdict()
	case dynamicval.VerdictUnclear:
		if dynamicval.SameClockDistance(wholeRec, wholeLive, sess.opts) || sameCrossZoneClock(fieldName, wholeRec, wholeLive, sess.opts) {
			sess.usedDyn = true
			sess.dynCount++
			sess.noteClockDateZoneRank(wholeRec, wholeLive)
			if sameExactClockDistance(wholeRec, wholeLive, sess.opts) || sameCrossZoneClock(fieldName, wholeRec, wholeLive, sess.opts) {
				sess.sameDistDateCount++
			} else {
				sess.missedSameClockDist = true
			}
			if isBareCalendarDate(wholeLive) {
				sess.diffBareDateCount++
			}
			sess.softDateUnclear = true
			if isKnownDateForClockOrder(fieldName, wholeLive, sess.opts) {
				sess.missedInboundDate = true
			}
			if sess.unclearReason == "" {
				if fieldName == "" {
					sess.unclearField = "payload"
				} else {
					sess.unclearField = fieldName
				}
				if wholeReason == "" {
					sess.unclearReason = "unclear_changing_value"
				} else {
					sess.unclearReason = wholeReason
				}
			}
			return appMadeVerdict()
		}
		if sess.strictWriteCommand && cutV.reason == reasonDynamicVal && !cutV.fromUnclearWrite {
			allowOpenLongPlainNum := sess.inOpenTestOwn && isAllASCIIDigits(wholeRec) && isAllASCIIDigits(wholeLive) && len(wholeRec) >= 5 && len(wholeLive) >= 5
			if !allowOpenLongPlainNum {
				isUnknown := wholeReason == "unrecognized changing value"
				if !isUnknown && wholeReason == "origin index is incomplete" {
					probeOpts := sess.opts
					probeOpts.IndexIncomplete = false
					pv, _, pr := dynamicval.MatchFieldValueVerdict(fieldName, wholeRec, wholeLive, probeOpts)
					isUnknown = pv == dynamicval.VerdictUnclear && pr == "unrecognized changing value"
				}
				if isUnknown && (fieldName == "mqtt_topic" || strings.Contains(wholeRec, "/") || isStrictWriteRefusableValue(wholeRec, wholeLive)) {
					if sess.writeRandomCodeLookup != nil && sess.writeRandomCodeLookup(fieldName, wholeLive, sess.opts) {
						sess.dynCount++
						return sess.markUnclearLeaf(fieldName, "random_code_column", wholeLive)
					}
					if sess.tableContext != "" && !sess.tdsReadCommand && sess.bareReceiptScalarAdmitted(fieldName, wholeRec, wholeLive) {
						sess.dynCount++
						sess.noteUnclearRecToken(wholeRec, wholeLive)
						return sess.markUnclearLeaf(fieldName, "bare_receipt_admitted", wholeLive)
					}
					return cutV
				}
			}
		}
		sess.noteUnclearRecToken(wholeRec, wholeLive)
		sess.noteOpenOwnUnclearDiff(fieldName, wholeRec, wholeLive)
		return sess.markUnclear(fieldName, wholeReason)
	default:
		if sameCrossZoneClock(fieldName, wholeRec, wholeLive, sess.opts) {
			sess.usedDyn = true
			sess.dynCount++
			sess.noteClockDateZoneRank(wholeRec, wholeLive)
			sess.sameDistDateCount++
			if isBareCalendarDate(wholeLive) {
				sess.diffBareDateCount++
			}
			sess.softDateUnclear = true
			if sess.unclearReason == "" {
				if fieldName == "" {
					sess.unclearField = "payload"
				} else {
					sess.unclearField = fieldName
				}
				sess.unclearReason = "cross_zone_clock"
			}
			return appMadeVerdict()
		}
		if sess.tableContext != "" && !sess.tdsReadCommand && sess.bareReceiptScalarAdmitted(fieldName, wholeRec, wholeLive) {
			sess.dynCount++
			sess.noteUnclearRecToken(wholeRec, wholeLive)
			return sess.markUnclearLeaf(fieldName, "bare_receipt_admitted", wholeLive)
		}
		return cutV
	}
}

// matchTokenOrSegmented compares rv against lv directly via dynamicval, or when
// they share a constant delimiter-bounded prefix/suffix (e.g. "session:<uuid>",
// "/orders/<uuid>/status", "tok:<random>") extracts echo pairs and app-made
// segments while keeping whole date/time shapes unsplit and ensuring cut pieces
// never refuse when dynamicval calls the whole value Unclear.
func matchTokenOrSegmented(sess *dynamicMatchSession, fieldName, rv, lv string) genericMatchVerdict {
	if rv == lv {
		sess.noteEqualLeaf(fieldName, rv)
		return sameVerdict()
	}
	if handled, v := sess.matchInlineMaskedValue(fieldName, rv, lv); handled {
		return v
	}
	// Structure rule: JSON container vs plain text MUST refuse before any
	// ';' or ':' splitting; JSON on both sides is compared structurally.
	recIsJSON := looksLikeJSONContainerStr(rv) && len(rv) <= maxGenericDynamicValBytes && json.Valid([]byte(rv))
	liveIsJSON := looksLikeJSONContainerStr(lv) && len(lv) <= maxGenericDynamicValBytes && json.Valid([]byte(lv))
	if recIsJSON != liveIsJSON {
		return refuseGeneric(reasonKeyMismatch, fieldName)
	}
	if recIsJSON && liveIsJSON {
		return sess.matchDynamicValue(fieldName, rv, lv)
	}
	// Before ANY split, if both sides share a date or time shape, pass the
	// WHOLE value to dynamicval once and use that verdict.
	if isDateOrTimeShapePair(rv, lv) {
		return sess.matchDynamicValue(fieldName, rv, lv)
	}
	// Own structural units: URLs and slash-delimited paths/queries.
	if handled, v := matchURLOrPathStructured(sess, fieldName, rv, lv); handled {
		if !v.isRefused() && rv != lv {
			sess.noteBareReceiptScalarDiff(fieldName, rv, lv)
		}
		return v
	}
	// Check the whole token against the bare-receipt positive admit list BEFORE
	// any ';', ':', or shared-prefix peeling so wrapped tokens like "sess:<uuid>"
	// and prefixed codes like "order-N" are judged whole, while an admitted
	// lock-owner token (e.g. "worker-1 -> worker-2") is not flipped by cut-piece
	// sub-matching.
	priorBareRefused := sess.bareReceiptWriteRefused
	if sess.noteBareReceiptScalarDiff(fieldName, rv, lv) && !priorBareRefused {
		defer func() {
			sess.bareReceiptWriteRefused = false
		}()
	}
	// Cut pieces below (';', ':', shared prefix/suffix) are used to find echo
	// pairs and app-made parts, and guarded by guardCutPieceVerdict.
	if strings.IndexByte(rv, ';') >= 0 || strings.IndexByte(lv, ';') >= 0 {
		rParts := strings.Split(rv, ";")
		lParts := strings.Split(lv, ";")
		if len(rParts) != len(lParts) {
			return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonItemCount, fieldName))
		}
		probe := sess.clone()
		for i := range rParts {
			if rParts[i] == lParts[i] {
				probe.noteEqualLeaf(fieldName, rParts[i])
				continue
			}
			if v := matchSingleStructuredToken(probe, fieldName, rParts[i], lParts[i], false); v.isRefused() {
				return guardCutPieceVerdict(sess, fieldName, rv, lv, v)
			}
		}
		sess.adopt(probe)
		if probe.anyUnclear {
			return unclearVerdict(probe.unclearField)
		}
		return appMadeVerdict()
	}
	// Colon-prefixed ISO timestamps (e.g. "event:2026-12-23T10:12:00Z").
	if rPre, rTS, rok := splitColonISOTimestamp(rv); rok {
		if lPre, lTS, lok := splitColonISOTimestamp(lv); lok {
			probe := sess.clone()
			if rPre != lPre {
				if pv := matchTokenOrSegmented(probe, fieldName, rPre, lPre); pv.isRefused() {
					return guardCutPieceVerdict(sess, fieldName, rv, lv, pv)
				}
			} else if rPre != "" {
				probe.noteEqualLeaf(fieldName, rPre)
			}
			if tv := probe.matchDynamicValue(fieldName, rTS, lTS); tv.isRefused() {
				return guardCutPieceVerdict(sess, fieldName, rv, lv, tv)
			}
			sess.adopt(probe)
			if probe.anyUnclear {
				return unclearVerdict(probe.unclearField)
			}
			return appMadeVerdict()
		}
		return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, fieldName))
	}
	if _, _, lok := splitColonISOTimestamp(lv); lok {
		return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, fieldName))
	}
	// Colon-delimited compound keys (non-URL, non-ISO timestamp).
	if (strings.IndexByte(rv, ':') > 0 || strings.IndexByte(lv, ':') > 0) &&
		!strings.Contains(rv, "://") && !strings.Contains(lv, "://") &&
		!isISOTimestampPrefix(rv) && !isISOTimestampPrefix(lv) &&
		!strings.ContainsAny(rv, " \t\r\n") && !strings.ContainsAny(lv, " \t\r\n") {
		rParts := strings.Split(rv, ":")
		lParts := strings.Split(lv, ":")
		if len(rParts) != len(lParts) {
			return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonItemCount, fieldName))
		}
		if len(rParts) > 1 {
			probe := sess.clone()
			for i := range rParts {
				if rParts[i] == lParts[i] {
					if rParts[i] != "" {
						probe.noteEqualLeaf(fieldName, rParts[i])
					}
					continue
				}
				segField := fieldName
				if (segField == "" || isGenericContainerFieldName(segField)) && i > 0 {
					if hint := extractPrefixFieldHint(rParts[i-1] + ":"); hint != "" {
						segField = hint
					}
				}
				switch probe.checkExistingBinding(rParts[i], lParts[i]) {
				case bindingMatched:
					continue
				case bindingConflict:
					verdict, _, _ := dynamicval.MatchFieldValueVerdict(segField, rParts[i], lParts[i], probe.opts)
					if verdict == dynamicval.VerdictDifferent {
						return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, segField))
					}
					probe.echoConflict = true
					probe.markUnclear(segField, "echo_conflict")
					continue
				}
				if probe.tryProvenDynamicValue(segField, rParts[i], lParts[i]) ||
					matchRoundedMinuteBucket(probe, segField, rParts[i], lParts[i]) {
					continue
				}
				if matched, refused := matchDelimitedNameDateOrMinuteSuffixStatus(probe, segField, rParts[i], lParts[i]); matched {
					continue
				} else if refused {
					return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, segField))
				}
				if sv := probe.matchDynamicValue(segField, rParts[i], lParts[i]); sv.isRefused() {
					return guardCutPieceVerdict(sess, fieldName, rv, lv, sv)
				}
			}
			sess.adopt(probe)
			if probe.anyUnclear {
				return unclearVerdict(probe.unclearField)
			}
			return appMadeVerdict()
		}
	}
	// Peel any shared delimited prefix/suffix to find echo pairs and app-made
	// parts (guarded so a cut piece never refuses a whole Unclear value).
	if !isBareStandardBase64Binary(rv) || !isBareStandardBase64Binary(lv) {
		if prefix, rMid, lMid, _, ok := splitSharedDelimitedCore(rv, lv); ok {
			segField := fieldName
			if segField == "" || isGenericContainerFieldName(segField) {
				if hint := extractPrefixFieldHint(prefix); hint != "" {
					segField = hint
				}
			}
			probe := sess.clone()
			switch probe.checkExistingBinding(rMid, lMid) {
			case bindingMatched:
				sess.adopt(probe)
				return appMadeVerdict()
			case bindingConflict:
				verdict, _, _ := dynamicval.MatchFieldValueVerdict(segField, rMid, lMid, probe.opts)
				if verdict != dynamicval.VerdictDifferent {
					probe.echoConflict = true
					uv := probe.markUnclear(segField, "echo_conflict")
					sess.adopt(probe)
					return uv
				}
				return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, segField))
			}
			if probe.tryProvenDynamicValue(segField, rMid, lMid) ||
				matchRoundedMinuteBucket(probe, segField, rMid, lMid) {
				sess.adopt(probe)
				return appMadeVerdict()
			}
			if matched, refused := matchDelimitedNameDateOrMinuteSuffixStatus(probe, segField, rMid, lMid); matched {
				sess.adopt(probe)
				if probe.anyUnclear {
					return unclearVerdict(probe.unclearField)
				}
				return appMadeVerdict()
			} else if refused {
				return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, segField))
			}
			if probe.tryProvenDynamicValue(fieldName, rv, lv) {
				sess.adopt(probe)
				return appMadeVerdict()
			}
			if sv := probe.matchDynamicValue(segField, rMid, lMid); !sv.isRefused() {
				sess.adopt(probe)
				return sv
			} else {
				return guardCutPieceVerdict(sess, fieldName, rv, lv, sv)
			}
		}
	}
	if sess.tryProvenDynamicValue(fieldName, rv, lv) {
		return appMadeVerdict()
	}
	if matched, refused := matchDelimitedNameDateOrMinuteSuffixStatus(sess, fieldName, rv, lv); matched {
		if sess.anyUnclear {
			return unclearVerdict(sess.unclearField)
		}
		return appMadeVerdict()
	} else if refused {
		return guardCutPieceVerdict(sess, fieldName, rv, lv, refuseGeneric(reasonDynamicVal, fieldName))
	}
	return sess.matchDynamicValue(fieldName, rv, lv)
}

func isGenericContainerFieldName(fieldName string) bool {
	switch strings.ToLower(fieldName) {
	case "key", "name", "k":
		return true
	}
	return false
}

func looksLikeJSONContainerStr(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 2 {
		return false
	}
	return (trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}') ||
		(trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']')
}

func canonicalJSONNodeKey(v any) string {
	switch x := v.(type) {
	case nil:
		return "N"
	case bool:
		if x {
			return "B1"
		}
		return "B0"
	case json.Number:
		return "D:" + x.String()
	case string:
		return "S:" + strconv.Itoa(len(x)) + ":" + x
	case []any:
		var b strings.Builder
		b.WriteByte('[')
		for i, el := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(canonicalJSONNodeKey(el))
		}
		b.WriteByte(']')
		return b.String()
	case *compiledJSONObj:
		var b strings.Builder
		b.WriteByte('{')
		first := true
		for _, e := range x.scalars {
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.WriteString(strconv.Itoa(len(e.key)))
			b.WriteByte(':')
			b.WriteString(e.key)
			b.WriteByte('=')
			b.WriteString(canonicalJSONNodeKey(e.val))
		}
		for _, e := range x.containers {
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.WriteString(strconv.Itoa(len(e.key)))
			b.WriteByte(':')
			b.WriteString(e.key)
			b.WriteByte('=')
			b.WriteString(canonicalJSONNodeKey(e.val))
		}
		b.WriteByte('}')
		return b.String()
	default:
		return "?"
	}
}

func isCompactOrISODate(s string) bool {
	if len(s) == 8 {
		for i := 0; i < 8; i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
		return s[0] == '2' && s[1] == '0'
	}
	if len(s) == 10 && s[4] == '-' && s[7] == '-' {
		for _, idx := range []int{0, 1, 2, 3, 5, 6, 8, 9} {
			if s[idx] < '0' || s[idx] > '9' {
				return false
			}
		}
		return s[0] == '2' && s[1] == '0'
	}
	return false
}

func parseUnixMinuteBucket(s string) (int64, bool) {
	if len(s) != 8 {
		return 0, false
	}
	for i := 0; i < 8; i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 20000000 || v > 40000000 {
		return 0, false
	}
	return v, true
}

func matchRoundedMinuteBucket(sess *dynamicMatchSession, fieldName, rMid, lMid string) bool {
	if rMid == lMid {
		return false
	}
	if sess.opts.IndexIncomplete || sess.opts.RecordedAt.IsZero() {
		return false
	}
	rMin, ok1 := parseUnixMinuteBucket(rMid)
	lMin, ok2 := parseUnixMinuteBucket(lMid)
	if !ok1 || !ok2 {
		return false
	}
	if sess.opts.IsKnownValue != nil && (sess.opts.IsKnownValue(rMid) || sess.opts.IsKnownValue(lMid)) {
		return false
	}
	if sess.opts.WasAnsweredBefore != nil && sess.opts.WasAnsweredBefore(rMid, sess.opts.RecordedAt) {
		return false
	}
	rSec := strconv.FormatInt(rMin*60, 10)
	lSec := strconv.FormatInt(lMin*60, 10)
	opts := sess.opts
	opts.FieldName = fieldName
	if !dynamicval.MatchTimestamp(rSec, lSec, opts) {
		return false
	}
	sess.usedDyn = true
	sess.dynCount++
	return true
}

func startsLikeNameOrPath(s string) bool {
	if len(s) == 0 {
		return false
	}
	c := s[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '/'
}

func splitDelimitedCalendarSuffix(s string) (prefix, suf string, ok bool) {
	if !startsLikeNameOrPath(s) {
		return "", "", false
	}
	for _, sufLen := range []int{10, 8, 7, 6, 4} {
		if len(s) <= sufLen+1 {
			continue
		}
		i := len(s) - sufLen
		if !isNamePartDelim(s[i-1]) {
			continue
		}
		cand := s[i:]
		if _, _, dOK := parseCalendarDateToken(cand); dOK {
			return s[:i], cand, true
		}
		if _, _, _, ymOK := parseYearMonthToken(cand); ymOK {
			return s[:i], cand, true
		}
		if _, yOK := parsePlainYearToken(cand); yOK {
			return s[:i], cand, true
		}
	}
	return "", "", false
}

func isCanonicalUUID36(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func containsURLOrQuerySyntax(s string) bool {
	return strings.Contains(s, "://") || strings.ContainsAny(s, "?&=# \t\r\n")
}

func hasHTTPURLSchemeStr(s string) bool {
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

func hasURLQueryKeyFold(q url.Values, lowerKey string) bool {
	for k := range q {
		if strings.EqualFold(k, lowerKey) {
			return true
		}
	}
	return false
}

func isPresignedURLQuery(q url.Values) bool {
	if hasURLQueryKeyFold(q, "x-amz-signature") && (hasURLQueryKeyFold(q, "x-amz-credential") || hasURLQueryKeyFold(q, "x-amz-date")) {
		return true
	}
	if hasURLQueryKeyFold(q, "x-goog-signature") && (hasURLQueryKeyFold(q, "x-goog-credential") || hasURLQueryKeyFold(q, "x-goog-date")) {
		return true
	}
	return hasURLQueryKeyFold(q, "sig") && (hasURLQueryKeyFold(q, "se") || hasURLQueryKeyFold(q, "st") || hasURLQueryKeyFold(q, "sv") || hasURLQueryKeyFold(q, "sp"))
}

func isRotatingPresignedQueryKey(key string) bool {
	switch strings.ToLower(key) {
	case "x-amz-signature", "x-amz-credential", "x-amz-date", "x-amz-security-token",
		"x-goog-signature", "x-goog-credential", "x-goog-date", "x-goog-security-token",
		"sig", "se", "st", "sv", "sp", "signature", "expires", "token":
		return true
	}
	return false
}

func matchURLOrPathStructured(sess *dynamicMatchSession, fieldName, rv, lv string) (bool, genericMatchVerdict) {
	rHTTP, lHTTP := hasHTTPURLSchemeStr(rv), hasHTTPURLSchemeStr(lv)
	if rHTTP != lHTTP {
		return true, refuseGeneric(reasonPathShape, fieldName)
	}
	if rHTTP && lHTTP {
		// Run proven dynamicval URL matching (AWS SigV4, GCS V4, Azure SAS,
		// and multi-param dynamic query URLs) before structural fallback.
		if sess.tryProvenDynamicValue(fieldName, rv, lv) {
			return true, appMadeVerdict()
		}
		u1, err1 := url.Parse(rv)
		u2, err2 := url.Parse(lv)
		if err1 != nil || err2 != nil {
			return true, sess.markUnclear(fieldName, "url_parse_error")
		}
		if !strings.EqualFold(u1.Scheme, u2.Scheme) ||
			u1.Opaque != u2.Opaque ||
			u1.ForceQuery != u2.ForceQuery {
			return true, refuseGeneric(reasonPathShape, fieldName)
		}
		q1, qErr1 := url.ParseQuery(u1.RawQuery)
		q2, qErr2 := url.ParseQuery(u2.RawQuery)
		probe := sess.clone()
		if (u1.User == nil) != (u2.User == nil) || (u1.User != nil && u1.User.String() != u2.User.String()) {
			var ru, lu string
			if u1.User != nil {
				ru = u1.User.String()
			}
			if u2.User != nil {
				lu = u2.User.String()
			}
			if v := matchTokenOrSegmented(probe, fieldName, ru, lu); v.isRefused() {
				return true, v
			}
		}
		if u1.Fragment != u2.Fragment {
			if v := matchTokenOrSegmented(probe, fieldName, u1.Fragment, u2.Fragment); v.isRefused() {
				return true, v
			}
		}
		if u1.Host != u2.Host {
			if u1.Hostname() != u2.Hostname() {
				if v := probe.matchDynamicValue(fieldName, u1.Hostname(), u2.Hostname()); v.isRefused() {
					return true, v
				}
			}
			if u1.Port() != u2.Port() {
				// Callback URL with random local/ephemeral port -> Unclear (never refuse).
				probe.markUnclear(fieldName, "url_port_unclear")
			}
		}
		rEscPath, lEscPath := u1.EscapedPath(), u2.EscapedPath()
		if rEscPath != lEscPath {
			if v := matchSlashPathSegments(probe, fieldName, rEscPath, lEscPath); v.isRefused() {
				return true, v
			}
		} else if rEscPath != "" {
			for _, seg := range strings.Split(rEscPath, "/") {
				if seg != "" {
					probe.noteEqualLeaf(fieldName, seg)
				}
			}
		}
		if u1.RawQuery != u2.RawQuery {
			if qErr1 != nil || qErr2 != nil {
				uv := probe.markUnclear(fieldName, "query_parse_error")
				sess.adopt(probe)
				return true, uv
			}
			if isPresignedURLQuery(q1) || isPresignedURLQuery(q2) {
				if len(q1) != len(q2) {
					return true, refuseGeneric(reasonKeyMismatch, fieldName)
				}
				keys := make([]string, 0, len(q1))
				for k := range q1 {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				for _, k := range keys {
					rvList := q1[k]
					lvList, exists := q2[k]
					if !exists {
						return true, refuseGeneric(reasonKeyMismatch, k)
					}
					if len(rvList) != len(lvList) {
						return true, refuseGeneric(reasonItemCount, k)
					}
					for i := range rvList {
						if rvList[i] == lvList[i] {
							probe.noteEqualLeaf(k, rvList[i])
							continue
						}
						if isRotatingPresignedQueryKey(k) {
							if v := probe.matchDynamicValue(k, rvList[i], lvList[i]); v.isRefused() {
								return true, v
							}
						} else {
							if v := matchTokenOrSegmented(probe, k, rvList[i], lvList[i]); v.isRefused() {
								return true, v
							}
						}
					}
				}
				sess.adopt(probe)
				if probe.anyUnclear {
					return true, unclearVerdict(probe.unclearField)
				}
				return true, appMadeVerdict()
			}
			if v := matchParsedQueryValues(probe, q1, q2); v.isRefused() {
				return true, v
			}
		} else if u1.RawQuery != "" && reqBytesContainDateCandidate([]byte(u1.RawQuery)) {
			if qErr1 == nil {
				for k, vs := range q1 {
					for _, val := range vs {
						probe.noteEqualLeaf(k, val)
					}
				}
			}
		}
		sess.adopt(probe)
		if probe.anyUnclear {
			return true, unclearVerdict(probe.unclearField)
		}
		return true, appMadeVerdict()
	}

	// Relative slash-prefixed path or path?query (including single-segment
	// paths like AMQP vhost "/prod" vs "/staging" and multi-segment paths like
	// "/tenants/<uuid1>/jobs/<uuid2>?attempt=1"). Skip bare standard base64
	// binary blobs (such as JPEG "/9j/...") so they reach VerdictUnclear.
	if len(rv) > 1 && len(lv) > 1 && strings.HasPrefix(rv, "/") && strings.HasPrefix(lv, "/") &&
		!strings.ContainsAny(rv, " \t\r\n") && !strings.ContainsAny(lv, " \t\r\n") {
		if isBareStandardBase64Binary(rv) && isBareStandardBase64Binary(lv) {
			return false, genericMatchVerdict{}
		}
		rPath, rQuery, rHasQ := strings.Cut(rv, "?")
		lPath, lQuery, lHasQ := strings.Cut(lv, "?")
		if rHasQ != lHasQ {
			return true, refuseGeneric(reasonPathShape, fieldName)
		}
		probe := sess.clone()
		if rPath != lPath {
			if v := matchSlashPathSegments(probe, fieldName, rPath, lPath); v.isRefused() {
				return true, v
			}
		} else if rPath != "" {
			for _, seg := range strings.Split(rPath, "/") {
				if seg != "" {
					probe.noteEqualLeaf(fieldName, seg)
				}
			}
		}
		if rHasQ && rQuery != lQuery {
			q1, err1 := url.ParseQuery(rQuery)
			q2, err2 := url.ParseQuery(lQuery)
			if err1 != nil || err2 != nil {
				uv := probe.markUnclear(fieldName, "query_parse_error")
				sess.adopt(probe)
				return true, uv
			}
			if v := matchParsedQueryValues(probe, q1, q2); v.isRefused() {
				return true, v
			}
		} else if rHasQ && rQuery != "" && reqBytesContainDateCandidate([]byte(rQuery)) {
			if q1, err1 := url.ParseQuery(rQuery); err1 == nil {
				for k, vs := range q1 {
					for _, val := range vs {
						probe.noteEqualLeaf(k, val)
					}
				}
			}
		}
		sess.adopt(probe)
		if probe.anyUnclear {
			return true, unclearVerdict(probe.unclearField)
		}
		return true, appMadeVerdict()
	}

	return false, genericMatchVerdict{}
}

func isBareStandardBase64Binary(s string) bool {
	if len(s) < 32 || s[0] != '/' {
		return false
	}
	if strings.IndexByte(s, '?') >= 0 || strings.IndexByte(s, ':') >= 0 {
		return false
	}
	hasPad := strings.HasSuffix(s, "=")
	if (hasPad && len(s)%4 != 0) || len(s)%4 == 1 {
		return false
	}
	var hasUpper, hasLower, hasDigit, hasPlus bool
	slashCount := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
			hasDigit = true
		case c == '+':
			hasPlus = true
		case c == '/':
			slashCount++
		case c == '=':
			if i < len(s)-2 || (i == len(s)-2 && s[len(s)-1] != '=') {
				return false
			}
		default:
			return false
		}
	}
	var dec []byte
	var err error
	if hasPad || len(s)%4 == 0 {
		dec, err = base64.StdEncoding.DecodeString(s)
	} else {
		dec, err = base64.RawStdEncoding.DecodeString(s)
	}
	if err != nil || len(dec) < 24 {
		return false
	}
	// JPEG standard base64 always starts with "/9j/" (0xFF 0xD8 0xFF).
	if bytes.HasPrefix(dec, []byte{0xff, 0xd8, 0xff}) {
		return true
	}
	if !hasUpper || !hasLower || !hasDigit || (!hasPlus && !hasPad) {
		return false
	}
	if slashCount*10 > len(s) {
		return false
	}
	nonPrint := 0
	for _, b := range dec {
		if (b < 0x20 && b != '\t' && b != '\r' && b != '\n') || b >= 0x7f {
			nonPrint++
		}
	}
	return nonPrint*4 >= len(dec)
}

func isPathDateYearSeg(s string) bool {
	y, ok := parsePlainYearToken(s)
	return ok && y >= 1970 && y <= 2100
}

func isPathDateMonthSeg(s string) bool {
	if len(s) != 2 || s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' {
		return false
	}
	m := int(s[0]-'0')*10 + int(s[1]-'0')
	return m >= 1 && m <= 12
}

func isPathDateDaySeg(s string) bool {
	if len(s) != 2 || s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' {
		return false
	}
	d := int(s[0]-'0')*10 + int(s[1]-'0')
	return d >= 1 && d <= 31
}

func matchSlashPathSegments(sess *dynamicMatchSession, fieldName, rPath, lPath string) genericMatchVerdict {
	rSegs := strings.Split(rPath, "/")
	lSegs := strings.Split(lPath, "/")
	if len(rSegs) != len(lSegs) {
		return refuseGeneric(reasonPathShape, fieldName)
	}
	for i := 0; i < len(rSegs); i++ {
		if i+2 < len(rSegs) &&
			isPathDateYearSeg(rSegs[i]) && isPathDateMonthSeg(rSegs[i+1]) && isPathDateDaySeg(rSegs[i+2]) &&
			isPathDateYearSeg(lSegs[i]) && isPathDateMonthSeg(lSegs[i+1]) && isPathDateDaySeg(lSegs[i+2]) {
			if rSegs[i] != lSegs[i] || rSegs[i+1] != lSegs[i+1] || rSegs[i+2] != lSegs[i+2] {
				rDate := rSegs[i] + "-" + rSegs[i+1] + "-" + rSegs[i+2]
				lDate := lSegs[i] + "-" + lSegs[i+1] + "-" + lSegs[i+2]
				if v := matchCalendarDatePair(sess, fieldName, rDate, lDate); v.isRefused() {
					return v
				}
				i += 2
				continue
			}
		}
		if i+1 < len(rSegs) &&
			isPathDateYearSeg(rSegs[i]) && isPathDateMonthSeg(rSegs[i+1]) &&
			isPathDateYearSeg(lSegs[i]) && isPathDateMonthSeg(lSegs[i+1]) {
			if rSegs[i] != lSegs[i] || rSegs[i+1] != lSegs[i+1] {
				rYM := rSegs[i] + "-" + rSegs[i+1]
				lYM := lSegs[i] + "-" + lSegs[i+1]
				if !matchYearOrYearMonthSuffix(sess, fieldName, rYM, lYM) {
					return refuseGeneric(reasonDynamicVal, fieldName)
				}
				i++
				continue
			}
		}
		if rSegs[i] == lSegs[i] {
			if rSegs[i] != "" {
				sess.noteEqualLeaf(fieldName, rSegs[i])
			}
			continue
		}
		segField := fieldName
		if (segField == "" || isGenericContainerFieldName(segField) || strings.EqualFold(segField, "url") || strings.EqualFold(segField, "path")) && i > 0 {
			if hint := extractPrefixFieldHint(rSegs[i-1] + "/"); hint != "" {
				segField = hint
			}
		}
		if v := matchTokenOrSegmented(sess, segField, rSegs[i], lSegs[i]); v.isRefused() {
			prevSeg := ""
			if i > 0 {
				prevSeg = rSegs[i-1]
			}
			if v.fromUnclearWrite && !sess.aborted && isStrictTopicClientIDChange(prevSeg, rSegs[i], lSegs[i]) {
				sess.dynCount++
				_ = sess.markUnclearLeaf(segField, "unrecognized changing value", lSegs[i])
				continue
			}
			return v
		}
	}
	if sess.anyUnclear {
		return unclearVerdict(sess.unclearField)
	}
	return appMadeVerdict()
}

func matchParsedQueryValues(sess *dynamicMatchSession, q1, q2 url.Values) genericMatchVerdict {
	if len(q1) != len(q2) {
		return refuseGeneric(reasonKeyMismatch, "query")
	}
	keys := make([]string, 0, len(q1))
	for k := range q1 {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		rvList := q1[k]
		lvList, exists := q2[k]
		if !exists {
			return refuseGeneric(reasonKeyMismatch, k)
		}
		if len(rvList) != len(lvList) {
			return refuseGeneric(reasonItemCount, k)
		}
		for i := range rvList {
			if rvList[i] == lvList[i] {
				sess.noteEqualLeaf(k, rvList[i])
				continue
			}
			if v := matchTokenOrSegmented(sess, k, rvList[i], lvList[i]); v.isRefused() {
				return v
			}
		}
	}
	if sess.anyUnclear {
		return unclearVerdict(sess.unclearField)
	}
	return appMadeVerdict()
}

func splitDelimitedCalendarOrNumericSuffix(s string) (prefix, suf string, isCal bool, ok bool) {
	if !startsLikeNameOrPath(s) || isCanonicalUUID36(s) || containsURLOrQuerySyntax(s) {
		return "", "", false, false
	}
	if pre, cal, calOK := splitDelimitedCalendarSuffix(s); calOK {
		return pre, cal, true, true
	}
	// Trailing plain ASCII digits after a name delimiter (e.g. "tenant_17",
	// "batch_12345", "shard-3").
	end := len(s)
	start := end
	for start > 0 && s[start-1] >= '0' && s[start-1] <= '9' {
		start--
	}
	if start < end && start >= 2 && isNamePartDelim(s[start-1]) {
		return s[:start], s[start:], false, true
	}
	return "", "", false, false
}

// matchDelimitedNameDateOrMinuteSuffixStatus handles app-made date,
// year-month, year, or minute suffixes in underscored, hyphenated, or dotted
// names (e.g. "events_20261223", "events_2026_11" -> "events_2026_12",
// "events_2026" -> "events_2027", "rl_user1_29967240"). It refuses ONLY when
// dynamicval itself classifies the differing name prefixes as VerdictDifferent;
// all other non-matches return (false, false) so dynamicval remains the sole
// value refusal judge.
func matchDelimitedNameDateOrMinuteSuffixStatus(sess *dynamicMatchSession, fieldName, rv, lv string) (matched, refused bool) {
	if !startsLikeNameOrPath(rv) || !startsLikeNameOrPath(lv) {
		return false, false
	}
	if isCanonicalUUID36(rv) || isCanonicalUUID36(lv) {
		return false, false
	}
	if containsURLOrQuerySyntax(rv) || containsURLOrQuerySyntax(lv) {
		return false, false
	}
	if rPre, rSuf, rCal, rok := splitDelimitedCalendarOrNumericSuffix(rv); rok {
		if lPre, lSuf, lCal, lok := splitDelimitedCalendarOrNumericSuffix(lv); lok {
			if rPre != lPre {
				rBase, lBase := rPre[:len(rPre)-1], lPre[:len(lPre)-1]
				if rBase == lBase {
					return false, false
				}
				preVerdict, _, _ := dynamicval.MatchFieldValueVerdict(fieldName, rBase, lBase, sess.opts)
				if preVerdict == dynamicval.VerdictDifferent {
					return false, true
				}
				if preVerdict == dynamicval.VerdictAppMinted && rPre[len(rPre)-1] == lPre[len(lPre)-1] && (rCal || lCal) {
					probe := sess.clone()
					if !probe.tryProvenDynamicValue(fieldName, rBase, lBase) {
						return false, false
					}
					if rSuf == lSuf {
						sess.adopt(probe)
						return true, false
					}
					if isCalendarDateToken(rSuf) && isCalendarDateToken(lSuf) {
						if !matchCalendarDatePair(probe, fieldName, rSuf, lSuf).isRefused() {
							sess.adopt(probe)
							return true, false
						}
						return false, false
					}
					if matchYearOrYearMonthSuffix(probe, fieldName, rSuf, lSuf) {
						sess.adopt(probe)
						return true, false
					}
					return false, false
				}
				return false, false
			}
			if rCal || lCal {
				if isCalendarDateToken(rSuf) && isCalendarDateToken(lSuf) {
					if !matchCalendarDatePair(sess, fieldName, rSuf, lSuf).isRefused() {
						return true, false
					}
					return false, false
				}
				if matchYearOrYearMonthSuffix(sess, fieldName, rSuf, lSuf) {
					return true, false
				}
				return false, false
			}
		}
	}
	minLen := len(rv)
	if len(lv) < minLen {
		minLen = len(lv)
	}
	cp := 0
	for cp < minLen && rv[cp] == lv[cp] {
		cp++
	}
	for i := cp; i >= 1; i-- {
		if !isNamePartDelim(rv[i-1]) {
			continue
		}
		rSuf, lSuf := rv[i:], lv[i:]
		if isCalendarDateToken(rSuf) && isCalendarDateToken(lSuf) {
			if !matchCalendarDatePair(sess, fieldName, rSuf, lSuf).isRefused() {
				return true, false
			}
		}
		if matchYearOrYearMonthSuffix(sess, fieldName, rSuf, lSuf) {
			return true, false
		}
		if matchRoundedMinuteBucket(sess, fieldName, rSuf, lSuf) {
			return true, false
		}
	}
	return false, false
}

func isAllASCIIDigits(s string) bool {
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

func parseYearMonthToken(s string) (year, month int, sep byte, ok bool) {
	switch len(s) {
	case 6:
		for i := 0; i < 6; i++ {
			if s[i] < '0' || s[i] > '9' {
				return 0, 0, 0, false
			}
		}
		y, _ := strconv.Atoi(s[:4])
		m, _ := strconv.Atoi(s[4:6])
		if y < 1970 || y > 2100 || m < 1 || m > 12 {
			return 0, 0, 0, false
		}
		return y, m, 0, true
	case 7:
		if s[4] != '_' && s[4] != '-' && s[4] != '.' {
			return 0, 0, 0, false
		}
		for _, idx := range []int{0, 1, 2, 3, 5, 6} {
			if s[idx] < '0' || s[idx] > '9' {
				return 0, 0, 0, false
			}
		}
		y, _ := strconv.Atoi(s[:4])
		m, _ := strconv.Atoi(s[5:7])
		if y < 1970 || y > 2100 || m < 1 || m > 12 {
			return 0, 0, 0, false
		}
		return y, m, s[4], true
	default:
		return 0, 0, 0, false
	}
}

func parsePlainYearToken(s string) (int, bool) {
	if len(s) != 4 {
		return 0, false
	}
	for i := 0; i < 4; i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	y, _ := strconv.Atoi(s)
	if y < 1970 || y > 2100 {
		return 0, false
	}
	return y, true
}

func matchesClockYearMonth(t time.Time, year, month int) bool {
	u := t.UTC()
	if u.Year() == year && int(u.Month()) == month {
		return true
	}
	l := t.In(time.Local)
	return l.Year() == year && int(l.Month()) == month
}

func matchesClockYear(t time.Time, year int) bool {
	return t.UTC().Year() == year || t.In(time.Local).Year() == year
}

func parseCalendarDateToken(s string) (time.Time, byte, bool) {
	switch len(s) {
	case 8:
		if !isAllASCIIDigits(s) || s[0] != '2' || s[1] != '0' {
			return time.Time{}, 0, false
		}
		t, err := time.Parse("20060102", s)
		if err != nil {
			return time.Time{}, 0, false
		}
		return t, 0, true
	case 10:
		if (s[4] == '-' && s[7] == '-') || (s[4] == '.' && s[7] == '.') {
			sep := s[4]
			iso := s
			if sep == '.' {
				iso = s[:4] + "-" + s[5:7] + "-" + s[8:10]
			}
			t, err := time.Parse("2006-01-02", iso)
			if err != nil {
				return time.Time{}, 0, false
			}
			return t, sep, true
		}
	}
	return time.Time{}, 0, false
}

func isCalendarDateToken(s string) bool {
	_, _, ok := parseCalendarDateToken(s)
	return ok
}

func formatJSONDateNumberArray(arr []any) (string, bool) {
	n := len(arr)
	if n != 3 && n != 5 && n != 6 && n != 7 {
		return "", false
	}
	var vals [7]int
	for i := 0; i < n; i++ {
		num, ok := arr[i].(json.Number)
		if !ok {
			return "", false
		}
		v, err := strconv.Atoi(num.String())
		if err != nil {
			return "", false
		}
		vals[i] = v
	}
	yr, mo, dy := vals[0], vals[1], vals[2]
	if yr < 1970 || yr > 2100 || mo < 1 || mo > 12 || dy < 1 || dy > 31 {
		return "", false
	}
	if n == 3 {
		t := time.Date(yr, time.Month(mo), dy, 0, 0, 0, 0, time.UTC)
		if t.Year() != yr || int(t.Month()) != mo || t.Day() != dy {
			return "", false
		}
		return t.Format("2006-01-02"), true
	}
	hr, mn, sc := vals[3], vals[4], vals[5]
	if hr < 0 || hr > 23 || mn < 0 || mn > 59 || sc < 0 || sc > 59 {
		return "", false
	}
	ns := 0
	if n == 7 {
		if vals[6] < 0 || vals[6] > 999999999 {
			return "", false
		}
		ns = vals[6]
	}
	t := time.Date(yr, time.Month(mo), dy, hr, mn, sc, ns, time.UTC)
	if t.Year() != yr || int(t.Month()) != mo || t.Day() != dy {
		return "", false
	}
	return t.Format(time.RFC3339), true
}

func formatJSONDateNumberArrayPair(rv, lv []any) (string, string, bool) {
	if (len(rv) == 3) != (len(lv) == 3) {
		return "", "", false
	}
	rISO, rOK := formatJSONDateNumberArray(rv)
	if !rOK {
		return "", "", false
	}
	lISO, lOK := formatJSONDateNumberArray(lv)
	if !lOK {
		return "", "", false
	}
	return rISO, lISO, true
}

func matchCalendarDatePair(sess *dynamicMatchSession, fieldName, rDateStr, lDateStr string) genericMatchVerdict {
	rt, rSep, rok := parseCalendarDateToken(rDateStr)
	lt, lSep, lok := parseCalendarDateToken(lDateStr)
	if !rok || !lok || rSep != lSep {
		return refuseGeneric(reasonDynamicVal, fieldName)
	}
	return sess.matchDynamicValue(fieldName, rt.Format("2006-01-02"), lt.Format("2006-01-02"))
}

func formatYearMonthISO(y, m int) string {
	var buf [7]byte
	buf[0] = byte('0' + (y/1000)%10)
	buf[1] = byte('0' + (y/100)%10)
	buf[2] = byte('0' + (y/10)%10)
	buf[3] = byte('0' + y%10)
	buf[4] = '-'
	buf[5] = byte('0' + (m/10)%10)
	buf[6] = byte('0' + m%10)
	return string(buf[:])
}

func matchYearOrYearMonthSuffix(sess *dynamicMatchSession, fieldName, rSuf, lSuf string) bool {
	if rSuf == lSuf {
		return false
	}
	ry, rm, rSep, rYM := parseYearMonthToken(rSuf)
	ly, lm, lSep, lYM := parseYearMonthToken(lSuf)
	if rYM && lYM && rSep == lSep {
		now := sess.opts.Now
		if now.IsZero() {
			now = time.Now()
		}
		if !sess.opts.IndexIncomplete && !sess.opts.RecordedAt.IsZero() &&
			(sess.opts.IsKnownValue == nil || (!sess.opts.IsKnownValue(rSuf) && !sess.opts.IsKnownValue(lSuf))) &&
			(sess.opts.WasAnsweredBefore == nil || !sess.opts.WasAnsweredBefore(rSuf, sess.opts.RecordedAt)) &&
			matchesClockYearMonth(sess.opts.RecordedAt, ry, rm) && matchesClockYearMonth(now, ly, lm) {
			sess.usedDyn = true
			sess.dynCount++
			return true
		}
		return !sess.matchDynamicValue(fieldName, formatYearMonthISO(ry, rm), formatYearMonthISO(ly, lm)).isRefused()
	}
	rYear, rYOK := parsePlainYearToken(rSuf)
	lYear, lYOK := parsePlainYearToken(lSuf)
	if rYOK && lYOK {
		now := sess.opts.Now
		if now.IsZero() {
			now = time.Now()
		}
		if !sess.opts.IndexIncomplete && !sess.opts.RecordedAt.IsZero() &&
			(sess.opts.IsKnownValue == nil || (!sess.opts.IsKnownValue(rSuf) && !sess.opts.IsKnownValue(lSuf))) &&
			(sess.opts.WasAnsweredBefore == nil || !sess.opts.WasAnsweredBefore(rSuf, sess.opts.RecordedAt)) &&
			matchesClockYear(sess.opts.RecordedAt, rYear) && matchesClockYear(now, lYear) {
			sess.usedDyn = true
			sess.dynCount++
			return true
		}
	}
	return false
}

// matchBinaryObjectWithPrefix handles binary payloads that share a recognizable
// binary container magic (PDF, ZIP, PNG, JPEG, GZIP). If their framing prefix
// before the magic is equal, the differing object body is verdictUnclear; if
// their framing prefix differs (e.g. "UPLOAD report.pdf\n" vs "UPLOAD other.pdf\n"),
// the framing prefix is judged structurally so a changed filename/command refuses.
func matchBinaryObjectWithPrefix(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	if len(recRaw) == 0 || len(liveRaw) == 0 {
		return false, genericMatchVerdict{}
	}
	for _, spec := range genericBinaryObjectSpecs {
		ri := bytes.Index(recRaw, spec.magic)
		if ri < 0 {
			continue
		}
		li := bytes.Index(liveRaw, spec.magic)
		if li < 0 {
			continue
		}
		if len(recRaw)-ri < spec.minBody || len(liveRaw)-li < spec.minBody {
			continue
		}
		if spec.isPDF {
			if (ri > 0 && recRaw[ri-1] != '\n') || (li > 0 && liveRaw[li-1] != '\n') {
				continue
			}
			if (isUTF8TextPayload(recRaw) && !bytes.HasSuffix(bytes.TrimSpace(recRaw), []byte("%%EOF"))) ||
				(isUTF8TextPayload(liveRaw) && !bytes.HasSuffix(bytes.TrimSpace(liveRaw), []byte("%%EOF"))) {
				continue
			}
		}
		if (ri == 0) != (li == 0) {
			return true, refuseGeneric(reasonCommand, "binary_prefix")
		}
		rPre, lPre := recRaw[:ri], liveRaw[:li]
		if bytes.Equal(rPre, lPre) {
			return true, sess.markUnclear("binary_body", "binary_object_diff")
		}
		if utf8.Valid(rPre) && utf8.Valid(lPre) {
			rPrep := prepareGenericPayload(rPre, false)
			lPrep := prepareGenericPayload(lPre, false)
			if v := matchStructuredLinesPrepared(sess, rPrep.getLines(), lPrep.getLines()); v.isRefused() {
				return true, v
			}
			return true, sess.markUnclear("binary_body", "binary_object_diff")
		}
		return true, sess.markUnclear("binary_prefix", "binary_prefix_diff")
	}
	return false, genericMatchVerdict{}
}

type genericBinaryObjectSpec struct {
	magic   []byte
	minBody int
	isPDF   bool
}

var genericBinaryObjectSpecs = []genericBinaryObjectSpec{
	{magic: []byte("%PDF-"), minBody: 12, isPDF: true},
	{magic: []byte("PK\x03\x04"), minBody: 22},
	{magic: []byte("\x89PNG\r\n\x1a\n"), minBody: 24},
	{magic: []byte("\xff\xd8\xff"), minBody: 16},
	{magic: []byte("\x1f\x8b\x08"), minBody: 18},
}

// matchBinaryObjectPayload reports whether recRaw and liveRaw carry the same
// recognizable binary object container (PDF, ZIP, PNG, JPEG, GZIP) either from
// byte 0 or immediately after an identical framing prefix. Differing bytes
// inside the object body are treated as VerdictUnclear (served in recorded
// order with one Info notice per set), while differing framing prefixes,
// trailing text metadata, mismatched container formats, and short opaque binary
// RPC frames stay refused.
func matchBinaryObjectPayload(recRaw, liveRaw []byte, bothUTF8 bool) bool {
	if len(recRaw) == 0 || len(liveRaw) == 0 {
		return false
	}
	for _, spec := range genericBinaryObjectSpecs {
		if bothUTF8 && !spec.isPDF {
			continue
		}
		ri := bytes.Index(recRaw, spec.magic)
		if ri < 0 {
			continue
		}
		li := bytes.Index(liveRaw, spec.magic)
		if li != ri {
			continue
		}
		if len(recRaw)-ri < spec.minBody || len(liveRaw)-li < spec.minBody {
			continue
		}
		if bothUTF8 {
			if ri > 0 && recRaw[ri-1] != '\n' {
				continue
			}
			if !bytes.HasSuffix(bytes.TrimSpace(recRaw), []byte("%%EOF")) ||
				!bytes.HasSuffix(bytes.TrimSpace(liveRaw), []byte("%%EOF")) {
				continue
			}
		}
		if bytes.Equal(recRaw[:ri], liveRaw[:li]) {
			return true
		}
	}
	return false
}

func decodeGenericPayloadPiece(p models.Payload, limit int) ([]byte, bool) {
	if len(p.Message) != 1 {
		return nil, false
	}
	msg := p.Message[0]
	switch msg.Type {
	case models.String:
		if len(msg.Data) > limit {
			return nil, false
		}
		return []byte(msg.Data), true
	case binaryPayload:
		if exceedsBase64DecodedLimit(msg.Data, limit) {
			return nil, false
		}
		dec, err := util.DecodeBase64(msg.Data)
		if err != nil || len(dec) > limit {
			return nil, false
		}
		return dec, true
	default:
		return nil, false
	}
}

// stripMaskedPiecesForDynamicVal validates every obfuscator-masked piece in
// mock.Spec.GenericRequests (by byte length and text character-class/separator
// shape) and returns the remaining unmasked recorded and live bytes so a
// recording combining a masked secret with an app-made or UNCLEAR field is
// judged on its unmasked content instead of refused outright.
func stripMaskedPiecesForDynamicVal(mock *models.Mock, reqBuffs [][]byte, liveBytes []byte) (recUnmasked, liveUnmasked []byte, hasWholeMasked, ok bool) {
	if mock == nil || len(mock.Noise) == 0 || len(mock.Spec.GenericRequests) == 0 {
		return nil, nil, false, false
	}
	return stripMaskedPiecesForDynamicValWithNC(mock, util.NewNoiseChecker(mock.Noise), reqBuffs, liveBytes)
}

func stripMaskedPiecesForDynamicValWithNC(mock *models.Mock, nc *util.NoiseChecker, reqBuffs [][]byte, liveBytes []byte) (recUnmasked, liveUnmasked []byte, hasWholeMasked, ok bool) {
	if mock == nil || nc == nil || len(mock.Spec.GenericRequests) == 0 {
		return nil, nil, false, false
	}
	recs := mock.Spec.GenericRequests
	noisy := make([]bool, len(recs))
	noisyCount := 0
	for i, p := range recs {
		if len(p.Message) != 1 {
			return nil, nil, false, false
		}
		if nc.IsNoisy(p.Message[0].Data) {
			noisy[i] = true
			noisyCount++
		}
	}
	if noisyCount == 0 {
		return nil, nil, false, false
	}
	if noisyCount == len(recs) {
		return nil, nil, true, false
	}

	if len(reqBuffs) == len(recs) {
		alignedOK := true
		skippedMasked := false
		var recOut, liveOut []byte
		for i, p := range recs {
			if noisy[i] {
				if !maskedPieceChunksMatch(p, [][]byte{reqBuffs[i]}) {
					alignedOK = false
					break
				}
				skippedMasked = true
				continue
			}
			b, decOK := decodeGenericPayloadPiece(p, maxGenericDynamicValBytes-len(recOut))
			if !decOK {
				alignedOK = false
				break
			}
			if skippedMasked && len(recOut) > 0 {
				// Preserve a line boundary across an excised masked piece so
				// non-adjacent text pieces (e.g. "HELLO v1" + "GET balance")
				// are never glued into one synthetic token ("v1GET").
				recOut = append(recOut, '\n')
				liveOut = append(liveOut, '\n')
			}
			skippedMasked = false
			recOut = append(recOut, b...)
			liveOut = append(liveOut, reqBuffs[i]...)
		}
		if alignedOK && len(recOut) > 0 && len(liveOut) > 0 {
			return recOut, liveOut, true, true
		}
	}

	lead := 0
	for lead < len(recs) && noisy[lead] {
		lead++
	}
	trail := len(recs)
	for trail > lead && noisy[trail-1] {
		trail--
	}
	for i := lead; i < trail; i++ {
		if noisy[i] {
			return nil, nil, true, false
		}
	}
	var recOut []byte
	for i := lead; i < trail; i++ {
		b, decOK := decodeGenericPayloadPiece(recs[i], maxGenericDynamicValBytes-len(recOut))
		if !decOK {
			return nil, nil, true, false
		}
		recOut = append(recOut, b...)
	}
	if len(recOut) == 0 {
		return nil, nil, true, false
	}
	// Never slice a valid JSON document in half as a coalesced non-JSON
	// prefix/suffix masked exchange (e.g. "GET /zk/tag " + masked tail must
	// not strip the last N bytes of an unrelated JSON payload).
	if recOut[0] != '{' && recOut[0] != '[' {
		trimLive := bytes.TrimSpace(liveBytes)
		if looksLikeJSONContainer(trimLive) && json.Valid(trimLive) {
			return nil, nil, true, false
		}
	}
	lo, hi := 0, len(liveBytes)
	fixedOK := true
	for i := 0; i < lead; i++ {
		n := recordedPieceLen(recs[i])
		if n < 0 || lo+n > hi || !maskedPieceChunksMatch(recs[i], [][]byte{liveBytes[lo : lo+n]}) {
			fixedOK = false
			break
		}
		lo += n
	}
	if fixedOK {
		for i := len(recs) - 1; i >= trail; i-- {
			n := recordedPieceLen(recs[i])
			if n < 0 || hi-n < lo || !maskedPieceChunksMatch(recs[i], [][]byte{liveBytes[hi-n : hi]}) {
				fixedOK = false
				break
			}
			hi -= n
		}
	}
	if fixedOK && lo < hi {
		trimRec := bytes.TrimSpace(recOut)
		if looksLikeJSONContainer(trimRec) && json.Valid(trimRec) {
			if !json.Valid(bytes.TrimSpace(liveBytes[lo:hi])) {
				fixedOK = false
			}
		}
		if fixedOK && trail < len(recs) {
			if lastCh := recOut[len(recOut)-1]; lastCh == ' ' || lastCh == '\t' || lastCh == '\n' {
				if liveBytes[hi-1] != lastCh {
					fixedOK = false
				}
			}
		}
		if fixedOK && lead > 0 {
			if firstCh := recOut[0]; firstCh == ' ' || firstCh == '\t' || firstCh == '\n' {
				if liveBytes[lo] != firstCh {
					fixedOK = false
				}
			}
		}
	}
	if fixedOK && lo < hi {
		return recOut, liveBytes[lo:hi], true, true
	}
	// Variable-length coalesced leading masked piece before a JSON/object
	// payload (e.g. shorter or longer masked key/login prepended to JSON body).
	if lead == 1 && trail == len(recs) && (recOut[0] == '{' || recOut[0] == '[') {
		if splitIdx := bytes.IndexByte(liveBytes, recOut[0]); splitIdx > 0 &&
			maskedPieceChunksMatch(recs[0], [][]byte{liveBytes[:splitIdx]}) {
			return recOut, liveBytes[splitIdx:], true, true
		}
	}
	// Variable-length coalesced trailing masked piece after a dynamic unmasked
	// prefix (e.g. JSON body or whitespace-delimited command followed by a
	// shorter or longer masked key/token).
	if lead == 0 && trail == len(recs)-1 {
		lastRec := recs[len(recs)-1]
		if (recOut[0] == '{' && recOut[len(recOut)-1] == '}') || (recOut[0] == '[' && recOut[len(recOut)-1] == ']') {
			if closeIdx := bytes.LastIndexByte(liveBytes, recOut[len(recOut)-1]); closeIdx >= 0 && closeIdx+1 < len(liveBytes) &&
				json.Valid(bytes.TrimSpace(liveBytes[:closeIdx+1])) &&
				maskedPieceChunksMatch(lastRec, [][]byte{liveBytes[closeIdx+1:]}) {
				return recOut, liveBytes[:closeIdx+1], true, true
			}
		} else if len(lastRec.Message) == 1 && lastRec.Message[0].Type == models.String && !hasASCIIWhitespace(lastRec.Message[0].Data) {
			if lastCh := recOut[len(recOut)-1]; lastCh == ' ' || lastCh == '\t' || lastCh == '\n' {
				if splitIdx := bytes.LastIndexByte(liveBytes, lastCh); splitIdx >= 0 && splitIdx+1 < len(liveBytes) &&
					maskedPieceChunksMatch(lastRec, [][]byte{liveBytes[splitIdx+1:]}) {
					return recOut, liveBytes[:splitIdx+1], true, true
				}
			}
		}
	}
	return nil, nil, true, false
}

func isNamePartDelim(b byte) bool {
	switch b {
	case '_', '-', '.', ':', '/':
		return true
	}
	return false
}

func isISOTimestampPrefix(s string) bool {
	return len(s) >= 19 && (s[10] == 'T' || s[10] == ' ') && isCompactOrISODate(s[:10])
}

func isStrictISOTimestamp(s string) bool {
	if !isISOTimestampPrefix(s) {
		return false
	}
	if s[13] != ':' || s[16] != ':' {
		return false
	}
	for _, idx := range []int{11, 12, 14, 15, 17, 18} {
		if s[idx] < '0' || s[idx] > '9' {
			return false
		}
	}
	pos := 19
	if pos < len(s) && s[pos] == '.' {
		pos++
		fracStart := pos
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			pos++
		}
		if pos == fracStart || pos-fracStart > 9 {
			return false
		}
	}
	if pos == len(s) {
		return true
	}
	switch s[pos] {
	case 'Z', 'z':
		return pos+1 == len(s)
	case '+', '-':
		rest := s[pos+1:]
		switch len(rest) {
		case 2, 4:
			return isAllASCIIDigits(rest)
		case 5:
			return rest[2] == ':' && isAllASCIIDigits(rest[:2]) && isAllASCIIDigits(rest[3:])
		default:
			return false
		}
	default:
		return false
	}
}

func splitColonISOTimestamp(s string) (prefix, ts string, ok bool) {
	for i := 1; i+20 <= len(s); i++ {
		if s[i] == ':' && isStrictISOTimestamp(s[i+1:]) {
			return s[:i], s[i+1:], true
		}
	}
	return "", "", false
}

func isSegmentDelim(b byte) bool {
	switch b {
	case ':', '/', '=', '|', ';', ',', '?', '&':
		return true
	}
	return false
}

func splitSharedDelimitedCore(a, b string) (prefix, aMid, bMid, suffix string, ok bool) {
	minLen := len(a)
	if len(b) < minLen {
		minLen = len(b)
	}
	// Find longest common prefix ending at a delimiter.
	p := 0
	for p < minLen && a[p] == b[p] {
		p++
	}
	for p > 0 && !isSegmentDelim(a[p-1]) {
		p--
	}
	// Find longest common suffix starting at a delimiter.
	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}
	for s > 0 && !isSegmentDelim(a[len(a)-s]) {
		s--
	}
	if p == 0 && s == 0 {
		return "", "", "", "", false
	}
	aMid = a[p : len(a)-s]
	bMid = b[p : len(b)-s]
	if aMid == "" || bMid == "" {
		return "", "", "", "", false
	}
	// Reject if the differing core itself spans multiple delimiter-separated
	// fields (except RFC3339/ISO timestamps containing ':' or tokens containing '=').
	if strings.IndexByte(aMid, '/') >= 0 || strings.IndexByte(bMid, '/') >= 0 ||
		strings.IndexByte(aMid, '|') >= 0 || strings.IndexByte(bMid, '|') >= 0 ||
		strings.IndexByte(aMid, '&') >= 0 || strings.IndexByte(bMid, '&') >= 0 {
		return "", "", "", "", false
	}
	if (strings.IndexByte(aMid, ':') >= 0 || strings.IndexByte(bMid, ':') >= 0) &&
		(!isISOTimestampPrefix(aMid) || !isISOTimestampPrefix(bMid)) {
		return "", "", "", "", false
	}
	return a[:p], aMid, bMid, a[len(a)-s:], true
}

func extractPrefixFieldHint(prefix string) string {
	trimmed := strings.TrimRight(prefix, ":/=|;,?& ")
	if trimmed == "" {
		return ""
	}
	lastDelim := strings.LastIndexAny(trimmed, ":/=|;,?& ")
	if lastDelim >= 0 {
		trimmed = trimmed[lastDelim+1:]
	}
	switch strings.ToLower(trimmed) {
	case "sess", "session", "sessions":
		return "session_id"
	case "expirations":
		return "expiration"
	}
	return trimmed
}

func hasRedactedRequestNoiseWithNC(mock *models.Mock, nc *util.NoiseChecker) bool {
	if mock == nil || nc == nil {
		return false
	}
	for _, p := range mock.Spec.GenericRequests {
		for _, msg := range p.Message {
			if nc.IsNoisy(msg.Data) || nc.IsNoisyWithin(msg.Data) {
				return true
			}
		}
	}
	return false
}
