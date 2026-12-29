package generic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	maxSharedOutsideReadIndices = 8
	maxSharedTDSDynIndices      = 8
)

var (
	sharedOutsideReadIndexBuilds atomic.Int64
	sharedTDSDynIndexBuilds      atomic.Int64
)

type genericPrepSigKey struct {
	sig    genericReqPayloadSig
	connID string
}

// preparedTDSInfo caches decoded MS-TDS 0x01 (SQL_BATCH) and 0x03 (RPC)
// packet structure on preparedGenericPayload so repeated comparisons across
// concurrent callers never re-parse UTF-16LE TDS RPC frames or re-tokenize
// the same SQL statement.
type preparedTDSInfo struct {
	ok              bool
	pktType         byte
	payload         []byte
	batchSQL        string
	batchSQLOK      bool
	batchToks       []tdsSQLTok
	batchToksOK     bool
	batchHasSel     bool
	batchHasWrite   bool
	batchIsExec     bool
	batchInnerOK    bool
	batchInnerSel   bool
	batchInnerWrite bool

	rpc            tdsRPCRequest
	rpcOK          bool
	stmtIdx        int
	declIdx        int
	boundStartIdx  int
	declParamNames []string
	declNorm       string
	stmtSQL        string
	stmtSQLShape   string
	stmtToks       []tdsSQLTok
	stmtToksOK     bool
	paramCols      map[string]string
	inParamGroups  [][]string
	stmtHasSel     bool
	stmtHasWrite   bool

	hasDateOrEpoch bool
	hasGUIDOrUUID  bool
}

func (p *preparedGenericPayload) isTDSPacket() bool {
	return p != nil && len(p.raw) >= 8 && (p.raw[0] == 0x01 || p.raw[0] == 0x03)
}

func (p *preparedGenericPayload) getTDS() *preparedTDSInfo {
	if p == nil {
		return nil
	}
	p.tdsOnce.Do(func() {
		p.tdsInfo = buildPreparedTDSInfo(p.raw)
	})
	return p.tdsInfo
}

func (p *preparedGenericPayload) getHookedTDS() ([]byte, *preparedTDSInfo, bool) {
	if p == nil || len(p.raw) < 8 || (p.raw[0] != 0x01 && p.raw[0] != 0x03 && p.raw[0] != 0x10) {
		return nil, nil, false
	}
	p.hookTDSOnce.Do(func() {
		out, ok := applyGenericPayloadHook(p.raw)
		if !ok {
			return
		}
		p.hookTDSRaw = out
		p.hookTDSOK = true
		if out[0] == 0x01 || out[0] == 0x03 {
			p.hookTDSInfo = buildPreparedTDSInfo(out)
		}
	})
	return p.hookTDSRaw, p.hookTDSInfo, p.hookTDSOK
}

func isTDSValueDateOrEpochCandidate(s string) bool {
	if len(s) == 0 {
		return false
	}
	if reqBytesContainDateCandidate([]byte(s)) {
		return true
	}
	if len(s) >= 8 && isPlainNumericWord(s) {
		return true
	}
	hasDigit := false
	hasColon := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else if c == ':' {
			hasColon = true
		}
	}
	return hasDigit && hasColon && len(s) >= 5
}

func isJSONContainerString(s string) bool {
	tv := strings.TrimSpace(s)
	return len(tv) >= 2 && ((tv[0] == '{' && tv[len(tv)-1] == '}') || (tv[0] == '[' && tv[len(tv)-1] == ']'))
}

func isJSONEpochNumberString(s string) bool {
	if len(s) < 10 || len(s) > 26 {
		return false
	}
	intPart := s
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		intPart = s[:dot]
		frac := s[dot+1:]
		if len(frac) == 0 {
			return false
		}
		for i := 0; i < len(frac); i++ {
			if frac[i] < '0' || frac[i] > '9' {
				return false
			}
		}
	}
	switch len(intPart) {
	case 10, 13, 16, 19:
	default:
		return false
	}
	if intPart[0] < '1' || intPart[0] > '9' {
		return false
	}
	for i := 1; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return false
		}
	}
	return true
}

func hasJSONClockTimeToken(s string) bool {
	if len(s) < 8 || len(s) > 64 {
		return false
	}
	isDig := func(b byte) bool { return b >= '0' && b <= '9' }
	for i := 0; i+7 < len(s); i++ {
		if isDig(s[i]) && isDig(s[i+1]) && s[i+2] == ':' &&
			isDig(s[i+3]) && isDig(s[i+4]) && s[i+5] == ':' &&
			isDig(s[i+6]) && isDig(s[i+7]) {
			return true
		}
	}
	return false
}

func isShortSlashDateString(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 6 || len(s) > 10 {
		return false
	}
	var sep byte
	if strings.IndexByte(s, '/') >= 0 {
		sep = '/'
	} else if strings.IndexByte(s, '-') >= 0 {
		sep = '-'
	} else {
		return false
	}
	p1 := strings.IndexByte(s, sep)
	if p1 <= 0 {
		return false
	}
	rest := s[p1+1:]
	p2 := strings.IndexByte(rest, sep)
	if p2 <= 0 || p2 >= len(rest)-1 {
		return false
	}
	a, b, c := s[:p1], rest[:p2], rest[p2+1:]
	if strings.IndexByte(c, sep) >= 0 {
		return false
	}
	allDigits := func(x string) bool {
		if len(x) == 0 {
			return false
		}
		for i := 0; i < len(x); i++ {
			if x[i] < '0' || x[i] > '9' {
				return false
			}
		}
		return true
	}
	if !allDigits(a) || !allDigits(b) || !allDigits(c) {
		return false
	}
	// M/D/YYYY, D/M/YYYY, M/D/YY, or YYYY/M/D.
	return (len(a) <= 2 && len(b) <= 2 && (len(c) == 2 || len(c) == 4)) ||
		(len(a) == 4 && len(b) <= 2 && len(c) <= 2)
}

func jsonValueHasDateOrEpoch(fieldName string, v any, depth int, nodes *int) bool {
	*nodes++
	if depth > 32 || *nodes > 2048 {
		// Bounded depth/node limit reached: fail safe and let the full matcher decide.
		return true
	}
	switch tv := v.(type) {
	case map[string]any:
		for k, elem := range tv {
			if jsonValueHasDateOrEpoch(k, elem, depth+1, nodes) {
				return true
			}
		}
		return false
	case []any:
		if _, isDateArr := formatJSONDateNumberArray(tv); isDateArr {
			return true
		}
		for _, elem := range tv {
			if jsonValueHasDateOrEpoch(fieldName, elem, depth+1, nodes) {
				return true
			}
		}
		return false
	case string:
		if _, ok := dynamicval.ClassifyTimestampShape(fieldName, tv); ok {
			return true
		}
		if isJSONEpochNumberString(tv) || hasJSONClockTimeToken(tv) || isShortSlashDateString(tv) {
			return true
		}
		if isJSONContainerString(tv) {
			if reqBytesContainDateCandidate([]byte(tv)) {
				return true
			}
			if nested, ok := decodeJSONUseNumber([]byte(tv)); ok {
				return jsonValueHasDateOrEpoch(fieldName, nested, depth+1, nodes)
			}
			return true
		}
		return false
	case json.Number:
		ns := tv.String()
		if _, ok := dynamicval.ClassifyTimestampShape(fieldName, ns); ok {
			return true
		}
		return isJSONEpochNumberString(ns)
	default:
		return false
	}
}

func canonicalJSONNumberString(ns string) string {
	f, err := strconv.ParseFloat(ns, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return ns
	}
	if f == 0 {
		return "0"
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func hashCanonicalJSONValue(v any, depth int, nodes *int) ([32]byte, bool) {
	*nodes++
	if depth > 32 || *nodes > 2048 {
		return [32]byte{}, false
	}
	h := sha256.New()
	var lenBuf [8]byte
	switch tv := v.(type) {
	case nil:
		_, _ = h.Write([]byte{'N'})
	case bool:
		if tv {
			_, _ = h.Write([]byte{'B', '1'})
		} else {
			_, _ = h.Write([]byte{'B', '0'})
		}
	case string:
		_, _ = h.Write([]byte{'S'})
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(tv)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(tv))
	case json.Number:
		norm := canonicalJSONNumberString(tv.String())
		_, _ = h.Write([]byte{'D'})
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(norm)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(norm))
	case map[string]any:
		keys := make([]string, 0, len(tv))
		for k := range tv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		_, _ = h.Write([]byte{'M'})
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(keys)))
		_, _ = h.Write(lenBuf[:])
		for _, k := range keys {
			binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(k)))
			_, _ = h.Write(lenBuf[:])
			_, _ = h.Write([]byte(k))
			ch, ok := hashCanonicalJSONValue(tv[k], depth+1, nodes)
			if !ok {
				return [32]byte{}, false
			}
			_, _ = h.Write(ch[:])
		}
	case []any:
		childHashes := make([][32]byte, len(tv))
		for i, elem := range tv {
			ch, ok := hashCanonicalJSONValue(elem, depth+1, nodes)
			if !ok {
				return [32]byte{}, false
			}
			childHashes[i] = ch
		}
		sort.Slice(childHashes, func(i, j int) bool {
			return bytes.Compare(childHashes[i][:], childHashes[j][:]) < 0
		})
		_, _ = h.Write([]byte{'A'})
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(childHashes)))
		_, _ = h.Write(lenBuf[:])
		for i := range childHashes {
			_, _ = h.Write(childHashes[i][:])
		}
	default:
		return [32]byte{}, false
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, true
}

// inspectJSONContainer parses a JSON object/array parameter once to check
// whether any leaf, nested JSON string, or date-number array carries a
// calendar date, timestamp, clock time, or Unix epoch (using the dynamic
// matcher's own rules), and returns a 32-byte SHA-256 canonical digest that
// is invariant to object key order, array element order at every level, and
// numeric formatting (e.g. 1 vs 1.0) without retaining a second text copy.
func inspectJSONContainer(s string) (hasDateOrEpoch bool, canonDigest [32]byte, validCanon bool) {
	if len(s) == 0 {
		return false, [32]byte{}, false
	}
	decoded, ok := decodeJSONUseNumber([]byte(s))
	if !ok {
		// Fail safe on malformed JSON so we never fast-refuse it.
		return true, [32]byte{}, false
	}
	if reqBytesContainDateCandidate([]byte(s)) {
		return true, [32]byte{}, false
	}
	dateNodes := 0
	if jsonValueHasDateOrEpoch("", decoded, 0, &dateNodes) {
		return true, [32]byte{}, false
	}
	hashNodes := 0
	digest, okHash := hashCanonicalJSONValue(decoded, 0, &hashNodes)
	if !okHash {
		// Exceeded depth/node budget: fail safe and let the full matcher decide.
		return true, [32]byte{}, false
	}
	return false, digest, true
}

func isTDSValueUUIDCandidate(s string) bool {
	if len(s) < 32 {
		return false
	}
	return isCanonicalUUID36(s) || dynamicval.IsUUID(s) || dynamicval.IsUUIDNoDash(s)
}

func isPlainPositiveInt7(s string) bool {
	if len(s) < 1 || len(s) > 7 {
		return false
	}
	if s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// normalizeTDSSQLShapeKey collapses ASCII digit runs in a SQL statement to '#'
// so date-suffixed table names (e.g. events_2026_11_30 vs events_2026_12_27)
// land in the same shape bucket while distinct SQL statements stay isolated.
func normalizeTDSSQLShapeKey(sql string) string {
	if sql == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(sql))
	inDigits := false
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if c >= '0' && c <= '9' {
			if !inDigits {
				b.WriteByte('#')
				inDigits = true
			}
			continue
		}
		inDigits = false
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

func buildPreparedTDSInfo(raw []byte) *preparedTDSInfo {
	info := &preparedTDSInfo{
		stmtIdx: -1,
		declIdx: -1,
	}
	if len(raw) < 8 || (raw[0] != 0x01 && raw[0] != 0x03) {
		return info
	}
	pktType, payload, ok := reassembleTDSPacket(raw)
	if !ok {
		return info
	}
	info.ok = true
	info.pktType = pktType
	info.payload = payload

	if pktType == 0x01 {
		sql, okS := decodeUTF16LEString(skipTDSAllHeaders(payload))
		if !okS || !isPlausibleTDSSQLText(sql) {
			return info
		}
		info.batchSQL = sql
		info.batchSQLOK = true
		info.hasDateOrEpoch = reqBytesContainDateCandidate([]byte(sql))
		if innerSQL, okInner := extractTDSExecSpExecuteSQLInnerSQL(sql); okInner {
			info.batchInnerOK = true
			info.batchInnerSel, info.batchInnerWrite = tdsSQLTextHasSelectAndNoWrites(innerSQL)
		} else {
			info.batchHasSel, info.batchHasWrite = tdsSQLTextHasSelectAndNoWrites(sql)
			if toks, okT := tokenizeTDSSQL(sql); okT {
				info.batchToks = toks
				info.batchToksOK = true
				if len(toks) > 0 && toks[0].kind == tdsSQLTokWord &&
					(strings.EqualFold(toks[0].text, "EXEC") || strings.EqualFold(toks[0].text, "EXECUTE")) {
					info.batchIsExec = true
				}
			}
		}
		if !info.batchToksOK {
			if toks, okT := tokenizeTDSSQL(sql); okT {
				info.batchToks = toks
				info.batchToksOK = true
			}
		}
		return info
	}

	rpc, okR := parseTDSRPCRequest(payload)
	if !okR {
		return info
	}
	info.rpc = rpc
	info.rpcOK = true
	switch rpc.procID {
	case 10:
		if len(rpc.params) >= 1 {
			info.stmtIdx = 0
		}
		if len(rpc.params) >= 2 {
			info.declIdx = 1
		}
		info.boundStartIdx = 2
	case 11, 13:
		if len(rpc.params) >= 2 {
			info.declIdx = 1
		}
		if len(rpc.params) >= 3 {
			info.stmtIdx = 2
		}
		info.boundStartIdx = 3
	}
	if info.declIdx >= 0 && info.declIdx < len(rpc.params) && !rpc.params[info.declIdx].isNull {
		declVal := rpc.params[info.declIdx].val
		info.declParamNames = parseTDSParamDeclNames(declVal)
		info.declNorm = normalizeTDSParamDeclSizes(declVal)
	}
	if info.stmtIdx >= 0 && info.stmtIdx < len(rpc.params) && !rpc.params[info.stmtIdx].isNull {
		stmtSQL := rpc.params[info.stmtIdx].val
		info.stmtSQL = stmtSQL
		info.stmtSQLShape = normalizeTDSSQLShapeKey(stmtSQL)
		if reqBytesContainDateCandidate([]byte(stmtSQL)) {
			info.hasDateOrEpoch = true
		}
		if toks, okTok := tokenizeTDSSQL(stmtSQL); okTok {
			info.stmtToks = toks
			info.stmtToksOK = true
			info.paramCols, _ = extractTDSSQLParamColumnMap(toks)
			info.inParamGroups = extractTDSSQLInParamGroups(toks)
		}
		if rpc.procID != 11 {
			info.stmtHasSel, info.stmtHasWrite = tdsSQLTextHasSelectAndNoWrites(stmtSQL)
		}
	}
	for i, p := range rpc.params {
		if i == info.stmtIdx || i == info.declIdx || p.isNull {
			continue
		}
		if p.isGUID || isTDSValueUUIDCandidate(p.val) {
			info.hasGUIDOrUUID = true
		}
		if isTDSValueDateOrEpochCandidate(p.val) {
			info.hasDateOrEpoch = true
		}
	}
	return info
}

// --- Shared Singleflight Outside Read Index (matchOpenTestOutsideChangedRead) ---

type sharedOutsideReadScanSlot struct{}

type sharedOutsideReadIndexKey struct {
	epoch     uint64
	hasRev    bool
	rev       uint64
	stageGen  uint64
	curPause  int
	hasSched  bool
	spentLen  int
	spentLast *models.Mock
	bgLen     int
	bgFirst   *models.Mock
	bgMid     *models.Mock
	bgLast    *models.Mock
	ownLen    int
	ownFirst  *models.Mock
	ownMid    *models.Mock
	ownLast   *models.Mock
}

type sharedOutsideReadGroupKey struct {
	sig          genericReqPayloadSig
	respSig      genericReqPayloadSig
	hasRespSig   bool
	isFiltered   bool
	isConfigType bool
}

type sharedOutsideReadGroup struct {
	rep              *models.Mock
	recRaw           []byte
	recSlots         []outsideReadFilterSlot
	mocks            []*models.Mock
	canonAnswerBytes []byte
	hasDistinctRecAt bool
	hasDateOrEpoch   bool
}

type sharedOutsideReadBucket struct {
	presentGroups          []*sharedOutsideReadGroup
	allGroups              []*sharedOutsideReadGroup
	exactByRawDigest       map[[32]byte]struct{}
	slotKeys               []string
	consistentSlotKeys     bool
	slotDistinctVals       []map[string]struct{}
	slotJSONCanonDigests   []map[[32]byte]struct{}
	slotAnyUUID            []bool
	slotAnyDateOrEpoch     []bool
	slotAnyJSONDateOrEpoch []bool
	slotAnyMeasured        []bool
	slotAllPlainInt        []bool
	slotPlainIntRepByLen   []map[int]string
	anyNoisy               bool
	anyErrOrNoResp         bool
	distinctNonErrResps    int
	firstRespDigest        [32]byte
	allSameTargets         bool
	commonTargets          []string
	sameAnswerAllOK        bool
}

type sharedOutsideReadIndex struct {
	candidates   []*models.Mock
	poolMeta     *outsideRuleAPoolMetaCache
	candEntryIdx map[*models.Mock]int
	buckets      map[outsideRuleAPoolBucketKey]*sharedOutsideReadBucket
	unindexed    []*models.Mock
	presentUnidx []*models.Mock
}

type sharedOutsideReadBuildCall struct {
	done chan struct{}
	idx  *sharedOutsideReadIndex
}

type sharedOutsideReadCache struct {
	mu       sync.Mutex
	armed    bool
	epoch    uint64
	hasRev   bool
	rev      uint64
	curPause int
	indices  map[sharedOutsideReadIndexKey]*sharedOutsideReadIndex
	order    []sharedOutsideReadIndexKey
	inFlight map[sharedOutsideReadIndexKey]*sharedOutsideReadBuildCall
}

func (c *sharedOutsideReadCache) dropAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.armed = false
	c.epoch = 0
	c.hasRev = false
	c.rev = 0
	c.curPause = -1
	c.indices = nil
	c.order = nil
	c.mu.Unlock()
}

func (c *sharedOutsideReadCache) armWhenRestaged(root integrations.MockMemDb) {
	integrations.WhenRestaged(root, sharedOutsideReadScanSlot{}, func() {
		c.dropAll()
	})
}

func sliceEdges(list []*models.Mock) (n int, first, mid, last *models.Mock) {
	n = len(list)
	if n == 0 {
		return 0, nil, nil, nil
	}
	return n, list[0], list[n/2], list[n-1]
}

func makeSharedOutsideReadIndexKey(
	root integrations.MockMemDb,
	mockDb integrations.MockMemDb,
	bgUnf []*models.Mock,
	ownUnf []*models.Mock,
	curPause int,
	hasSched bool,
) sharedOutsideReadIndexKey {
	ep := outsideNoticeEpoch(root)
	rev, hasRev := integrations.OutsidePoolRevision(root, models.GENERIC)
	stageGen, _ := integrations.StagingGenerationOf(mockDb, models.GENERIC)
	spentBg := integrations.SpentBackground(mockDb, models.GENERIC)
	var spentLast *models.Mock
	if len(spentBg) > 0 {
		spentLast = spentBg[len(spentBg)-1]
	}
	bgLen, bgFirst, bgMid, bgLast := sliceEdges(bgUnf)
	ownLen, ownFirst, ownMid, ownLast := sliceEdges(ownUnf)
	return sharedOutsideReadIndexKey{
		epoch:     ep,
		hasRev:    hasRev,
		rev:       rev,
		stageGen:  stageGen,
		curPause:  curPause,
		hasSched:  hasSched,
		spentLen:  len(spentBg),
		spentLast: spentLast,
		bgLen:     bgLen,
		bgFirst:   bgFirst,
		bgMid:     bgMid,
		bgLast:    bgLast,
		ownLen:    ownLen,
		ownFirst:  ownFirst,
		ownMid:    ownMid,
		ownLast:   ownLast,
	}
}

func getOrBuildSharedOutsideReadIndex(
	ctx context.Context,
	root integrations.MockMemDb,
	mockDb integrations.MockMemDb,
	bgUnf []*models.Mock,
	ownUnf []*models.Mock,
	curPause int,
	sched *models.WindowSchedule,
	hasSched bool,
) *sharedOutsideReadIndex {
	if root == nil || mockDb == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	kept, ok := integrations.Keep(root, sharedOutsideReadScanSlot{}, func() any {
		return &sharedOutsideReadCache{curPause: -1}
	})
	if !ok {
		return buildSharedOutsideReadIndex(ctx, mockDb, bgUnf, ownUnf, curPause, sched, hasSched)
	}
	c := kept.(*sharedOutsideReadCache)
	key := makeSharedOutsideReadIndexKey(root, mockDb, bgUnf, ownUnf, curPause, hasSched)
	if key.epoch == 0 && (!key.hasRev || key.rev == 0) {
		return buildSharedOutsideReadIndex(ctx, mockDb, bgUnf, ownUnf, curPause, sched, hasSched)
	}

	c.mu.Lock()
	if (c.epoch != 0 && key.epoch != c.epoch) ||
		(c.hasRev && key.hasRev && key.rev != c.rev) ||
		(c.curPause != -1 && key.curPause != c.curPause) {
		c.indices = nil
		c.order = nil
	}
	if c.epoch == 0 {
		c.epoch = key.epoch
	}
	if key.hasRev {
		c.hasRev = true
		c.rev = key.rev
	}
	c.curPause = key.curPause
	if c.indices != nil {
		if cached, hit := c.indices[key]; hit {
			c.mu.Unlock()
			return cached
		}
	}
	if c.inFlight != nil {
		if call, running := c.inFlight[key]; running {
			c.mu.Unlock()
			if ctx != nil {
				select {
				case <-call.done:
					if call.idx != nil || ctx.Err() != nil {
						return call.idx
					}
					return buildSharedOutsideReadIndex(ctx, mockDb, bgUnf, ownUnf, curPause, sched, hasSched)
				case <-ctx.Done():
					return nil
				}
			}
			<-call.done
			if call.idx != nil {
				return call.idx
			}
			return buildSharedOutsideReadIndex(ctx, mockDb, bgUnf, ownUnf, curPause, sched, hasSched)
		}
	}
	call := &sharedOutsideReadBuildCall{done: make(chan struct{})}
	if c.inFlight == nil {
		c.inFlight = make(map[sharedOutsideReadIndexKey]*sharedOutsideReadBuildCall)
	}
	c.inFlight[key] = call
	needArm := !c.armed
	if needArm {
		c.armed = true
	}
	c.mu.Unlock()

	if needArm {
		c.armWhenRestaged(root)
	}

	idx := buildSharedOutsideReadIndex(ctx, mockDb, bgUnf, ownUnf, curPause, sched, hasSched)

	// "Nothing found" is NEVER shared: never cache nil, cancelled, or empty builds.
	save := idx != nil && (ctx == nil || ctx.Err() == nil) && (len(idx.buckets) > 0 || len(idx.unindexed) > 0)
	postKey := makeSharedOutsideReadIndexKey(root, mockDb, bgUnf, ownUnf, curPause, hasSched)
	sameGen := postKey.epoch == key.epoch && postKey.hasRev == key.hasRev && postKey.rev == key.rev && postKey.curPause == key.curPause

	c.mu.Lock()
	call.idx = idx
	if save && sameGen && c.armed && c.epoch == key.epoch && (!key.hasRev || c.rev == key.rev) && c.curPause == key.curPause {
		if c.indices == nil {
			c.indices = make(map[sharedOutsideReadIndexKey]*sharedOutsideReadIndex)
		}
		if _, exists := c.indices[key]; !exists {
			for len(c.order) >= maxSharedOutsideReadIndices && len(c.order) > 0 {
				evict := c.order[0]
				c.order = c.order[1:]
				delete(c.indices, evict)
			}
			c.order = append(c.order, key)
		}
		c.indices[key] = idx
	}
	delete(c.inFlight, key)
	close(call.done)
	c.mu.Unlock()
	return idx
}

func isMockInPresentPause(m *models.Mock, curPause int, sched *models.WindowSchedule, hasSched bool) bool {
	if !hasSched || sched == nil || curPause < 0 || m == nil {
		return false
	}
	if pIdx, okP := integrations.RecordingPauseIndex(sched, m); okP && pIdx == curPause {
		return true
	}
	if curPause < sched.Len() {
		win := sched.Window(curPause)
		at := models.PlaceOf(m)
		if !win.Start.IsZero() && !win.End.IsZero() && !at.Before(win.Start) && !at.After(win.End) {
			return true
		}
	}
	return false
}

func buildSharedOutsideReadIndex(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	bgUnf []*models.Mock,
	ownUnf []*models.Mock,
	curPause int,
	sched *models.WindowSchedule,
	hasSched bool,
) *sharedOutsideReadIndex {
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	candidates := collectOpenTestOutsideReadCandidates(mockDb, bgUnf, ownUnf)
	if len(candidates) == 0 {
		return nil
	}
	sharedOutsideReadIndexBuilds.Add(1)

	poolMeta := getOutsideRuleAPoolMeta(candidates, nil)
	candEntryIdx := make(map[*models.Mock]int, len(candidates))
	buckets := make(map[outsideRuleAPoolBucketKey]*sharedOutsideReadBucket, 8)
	type bucketBuilder struct {
		b          *sharedOutsideReadBucket
		allByKey   map[sharedOutsideReadGroupKey]*sharedOutsideReadGroup
		presByKey  map[sharedOutsideReadGroupKey]*sharedOutsideReadGroup
		seenRawSig map[genericReqPayloadSig][32]byte
	}
	builders := make(map[outsideRuleAPoolBucketKey]*bucketBuilder, 8)
	var unindexed []*models.Mock
	var presentUnidx []*models.Mock

	entryCursor := 0
	for i, m := range candidates {
		if i&255 == 0 && ctx != nil && ctx.Err() != nil {
			return nil
		}
		mRaw, okR := mockRecordedRawBounded(m)
		if !okR {
			unindexed = append(unindexed, m)
			if isMockInPresentPause(m, curPause, sched, hasSched) {
				presentUnidx = append(presentUnidx, m)
			}
			continue
		}
		if entryCursor >= len(poolMeta.entries) {
			unindexed = append(unindexed, m)
			if isMockInPresentPause(m, curPause, sched, hasSched) {
				presentUnidx = append(presentUnidx, m)
			}
			continue
		}
		eIdx := entryCursor
		entryCursor++
		candEntryIdx[m] = eIdx
		e := &poolMeta.entries[eIdx]
		inPresent := isMockInPresentPause(m, curPause, sched, hasSched)

		if !e.hasTgt || e.tmplNumMasked == "" || len(e.slots) == 0 {
			unindexed = append(unindexed, m)
			if inPresent {
				presentUnidx = append(presentUnidx, m)
			}
			continue
		}

		bKey := outsideRuleAPoolBucketKey{
			kind:      e.target.kind,
			verb:      e.target.verb,
			tmpl:      e.tmplNumMasked,
			slotCount: len(e.slots),
		}
		bb := builders[bKey]
		if bb == nil {
			slotKeys := make([]string, len(e.slots))
			distinctVals := make([]map[string]struct{}, len(e.slots))
			allPlainInt := make([]bool, len(e.slots))
			plainIntRepByLen := make([]map[int]string, len(e.slots))
			for si, sl := range e.slots {
				slotKeys[si] = sl.key
				distinctVals[si] = make(map[string]struct{}, 4)
				allPlainInt[si] = true
				plainIntRepByLen[si] = make(map[int]string, 4)
			}
			b := &sharedOutsideReadBucket{
				exactByRawDigest:       make(map[[32]byte]struct{}, 8),
				slotKeys:               slotKeys,
				consistentSlotKeys:     true,
				slotDistinctVals:       distinctVals,
				slotJSONCanonDigests:   make([]map[[32]byte]struct{}, len(e.slots)),
				slotAnyUUID:            make([]bool, len(e.slots)),
				slotAnyDateOrEpoch:     make([]bool, len(e.slots)),
				slotAnyJSONDateOrEpoch: make([]bool, len(e.slots)),
				slotAnyMeasured:        make([]bool, len(e.slots)),
				slotAllPlainInt:        allPlainInt,
				slotPlainIntRepByLen:   plainIntRepByLen,
				allSameTargets:         true,
				commonTargets:          e.target.targets,
			}
			bb = &bucketBuilder{
				b:          b,
				allByKey:   make(map[sharedOutsideReadGroupKey]*sharedOutsideReadGroup, 8),
				presByKey:  make(map[sharedOutsideReadGroupKey]*sharedOutsideReadGroup, 8),
				seenRawSig: make(map[genericReqPayloadSig][32]byte, 8),
			}
			builders[bKey] = bb
			buckets[bKey] = b
		}
		b := bb.b
		if genericMockHasRequestMask(m) {
			b.anyNoisy = true
		}
		if b.allSameTargets && !tdsStringSlicesEqual(b.commonTargets, e.target.targets) {
			b.allSameTargets = false
		}
		if b.consistentSlotKeys {
			for si, sl := range e.slots {
				if sl.key != b.slotKeys[si] {
					b.consistentSlotKeys = false
					break
				}
			}
		}
		for si, sl := range e.slots {
			if _, seenVal := b.slotDistinctVals[si][sl.val]; !seenVal {
				b.slotDistinctVals[si][sl.val] = struct{}{}
				if isTDSValueUUIDCandidate(sl.val) {
					b.slotAnyUUID[si] = true
				}
				if isTDSValueDateOrEpochCandidate(sl.val) {
					b.slotAnyDateOrEpoch[si] = true
				}
				if isJSONContainerString(sl.val) {
					hasDate, canonDigest, validCanon := inspectJSONContainer(sl.val)
					if hasDate {
						b.slotAnyJSONDateOrEpoch[si] = true
					}
					if validCanon {
						if b.slotJSONCanonDigests[si] == nil {
							b.slotJSONCanonDigests[si] = make(map[[32]byte]struct{}, 4)
						}
						b.slotJSONCanonDigests[si][canonDigest] = struct{}{}
					}
				}
				if dynamicval.IsMeasuredEqualValue(sl.field, sl.val) {
					b.slotAnyMeasured[si] = true
				}
				if b.slotAllPlainInt[si] {
					if !isPlainNumericWord(sl.val) {
						b.slotAllPlainInt[si] = false
					} else if _, hasLen := b.slotPlainIntRepByLen[si][len(sl.val)]; !hasLen {
						b.slotPlainIntRepByLen[si][len(sl.val)] = sl.val
					}
				}
			}
		}
		if !e.hasRespDigest || e.isErrResp || e.isTDSErrResp {
			b.anyErrOrNoResp = true
		} else {
			if b.distinctNonErrResps == 0 {
				b.firstRespDigest = e.respDigest
				b.distinctNonErrResps = 1
			} else if b.distinctNonErrResps == 1 && e.respDigest != b.firstRespDigest {
				b.distinctNonErrResps = 2
			}
		}

		rSig, okSig := genericSingleReqSig(m)
		if okSig {
			if _, seenD := bb.seenRawSig[rSig]; !seenD {
				d := sha256.Sum256(mRaw)
				bb.seenRawSig[rSig] = d
				b.exactByRawDigest[d] = struct{}{}
			}
		} else {
			b.exactByRawDigest[sha256.Sum256(mRaw)] = struct{}{}
		}

		slotHasDate := false
		for _, sl := range e.slots {
			if isTDSValueDateOrEpochCandidate(sl.val) {
				slotHasDate = true
				break
			}
		}

		respSig, okRespSig := genericSingleRespSig(m)
		addToGroups := func(groupMap map[sharedOutsideReadGroupKey]*sharedOutsideReadGroup, list *[]*sharedOutsideReadGroup) {
			if okSig && !genericMockHasRequestMask(m) {
				gk := sharedOutsideReadGroupKey{
					sig:          rSig,
					respSig:      respSig,
					hasRespSig:   okRespSig,
					isFiltered:   m.TestModeInfo.IsFiltered,
					isConfigType: m.Spec.Metadata["type"] == "config",
				}
				if g, exists := groupMap[gk]; exists {
					if !g.rep.Spec.ReqTimestampMock.Equal(m.Spec.ReqTimestampMock) {
						g.hasDistinctRecAt = true
					}
					g.mocks = append(g.mocks, m)
					return
				}
				g := &sharedOutsideReadGroup{
					rep:              m,
					recRaw:           mRaw,
					recSlots:         e.slots,
					mocks:            []*models.Mock{m},
					canonAnswerBytes: genericCanonicalAnswerBytesForPause(m),
					hasDateOrEpoch:   slotHasDate,
				}
				groupMap[gk] = g
				*list = append(*list, g)
				return
			}
			g := &sharedOutsideReadGroup{
				rep:              m,
				recRaw:           mRaw,
				recSlots:         e.slots,
				mocks:            []*models.Mock{m},
				canonAnswerBytes: genericCanonicalAnswerBytesForPause(m),
				hasDateOrEpoch:   slotHasDate,
			}
			*list = append(*list, g)
		}

		addToGroups(bb.allByKey, &b.allGroups)
		if inPresent {
			addToGroups(bb.presByKey, &b.presentGroups)
		}
	}

	for _, b := range buckets {
		b.sameAnswerAllOK = !b.anyErrOrNoResp && b.distinctNonErrResps == 1
		for _, g := range b.allGroups {
			if len(g.mocks) > 1 {
				sort.SliceStable(g.mocks, func(i, j int) bool {
					return earlierRecordedGeneric(g.mocks[i], g.mocks[j])
				})
			}
		}
		for _, g := range b.presentGroups {
			if len(g.mocks) > 1 {
				sort.SliceStable(g.mocks, func(i, j int) bool {
					return earlierRecordedGeneric(g.mocks[i], g.mocks[j])
				})
			}
		}
	}

	return &sharedOutsideReadIndex{
		candidates:   candidates,
		poolMeta:     poolMeta,
		candEntryIdx: candEntryIdx,
		buckets:      buckets,
		unindexed:    unindexed,
		presentUnidx: presentUnidx,
	}
}

// sharedOutsideReadBucketCanFastRefuse reports whether every candidate in
// bucket is provably refused by outsideRuleAViolatesReadFilterOnlyOneGuardWithMode
// for liveRaw/liveSlots without iterating all distinct recorded groups.
func sharedOutsideReadBucketCanFastRefuse(
	b *sharedOutsideReadBucket,
	liveRaw []byte,
	liveT outsideTarget,
	liveSlots []outsideReadFilterSlot,
	baseOpts dynamicval.Options,
) bool {
	refused, _ := sharedOutsideReadBucketCanFastRefuseKind(b, liveRaw, liveT, liveSlots, baseOpts)
	return refused
}

func sharedOutsideReadBucketCanFastRefuseKind(
	b *sharedOutsideReadBucket,
	liveRaw []byte,
	liveT outsideTarget,
	liveSlots []outsideReadFilterSlot,
	baseOpts dynamicval.Options,
) (refused bool, jsonContainerRefused bool) {
	if b == nil || b.anyNoisy || !b.consistentSlotKeys || !b.allSameTargets || b.sameAnswerAllOK {
		return false, false
	}
	if len(liveSlots) != len(b.slotKeys) || len(liveSlots) == 0 {
		return false, false
	}
	if !outsideTargetsMatch(b.commonTargets, liveT.targets, liveT.kind, baseOpts) {
		return false, false
	}
	if _, exactHit := b.exactByRawDigest[sha256.Sum256(liveRaw)]; exactHit {
		return false, false
	}
	for i, sl := range liveSlots {
		if sl.key != b.slotKeys[i] {
			return false, false
		}
	}
	for i, sl := range liveSlots {
		if len(b.slotDistinctVals[i]) <= 1 {
			continue
		}
		if _, recorded := b.slotDistinctVals[i][sl.val]; recorded {
			continue
		}
		// openTestTDSOutsideReadAllowed never allows a non-equal JSON object/array
		// parameter in a non-noisy recording. Signal jsonContainerRefused (which
		// also skips the subsequent dynamic scan) ONLY when neither the live nor
		// any recorded JSON in this slot holds a calendar date/timestamp or epoch,
		// so a moved timestamp inside a JSON parameter still reaches the field-by-field
		// dynamic matcher while undated JSON lists refuse in O(1).
		if strings.HasPrefix(sl.key, "tds_") && !isTDSWeekdayFieldName(sl.field) {
			if isJSONContainerString(sl.val) {
				liveHasDate, liveDigest, liveValidCanon := inspectJSONContainer(sl.val)
				if liveValidCanon && i < len(b.slotJSONCanonDigests) {
					if _, matchedCanon := b.slotJSONCanonDigests[i][liveDigest]; matchedCanon {
						continue
					}
				}
				hasDateOrEpoch := liveHasDate ||
					(i < len(b.slotAnyJSONDateOrEpoch) && b.slotAnyJSONDateOrEpoch[i])
				return true, !hasDateOrEpoch
			}
		}
		if b.slotAnyUUID[i] || b.slotAnyDateOrEpoch[i] || (i < len(b.slotAnyMeasured) && b.slotAnyMeasured[i]) {
			continue
		}
		if isTDSValueUUIDCandidate(sl.val) || isTDSValueDateOrEpochCandidate(sl.val) {
			continue
		}
		if dynamicval.IsMeasuredEqualValue(sl.field, sl.val) {
			continue
		}
		// Never call a value DIFFERENT without asking the shared judge:
		// for small distinct sets check every recorded value; for large
		// plain-integer sets (e.g. 6,000+ differing IDs) where every recorded
		// value was already proven non-measured at bucket build time, check
		// one representative per digit length.
		allDifferent := true
		if len(b.slotDistinctVals[i]) <= 16 {
			for rv := range b.slotDistinctVals[i] {
				if dynamicval.IsMeasuredEqualValue(sl.field, rv) {
					allDifferent = false
					break
				}
				v, _, _ := dynamicval.MatchFieldValueVerdict(sl.field, rv, sl.val, baseOpts)
				if v != dynamicval.VerdictDifferent {
					allDifferent = false
					break
				}
			}
		} else if i < len(b.slotAllPlainInt) && b.slotAllPlainInt[i] &&
			i < len(b.slotPlainIntRepByLen) && len(b.slotPlainIntRepByLen[i]) > 0 &&
			isPlainNumericWord(sl.val) {
			for _, rv := range b.slotPlainIntRepByLen[i] {
				v, _, _ := dynamicval.MatchFieldValueVerdict(sl.field, rv, sl.val, baseOpts)
				if v != dynamicval.VerdictDifferent {
					allDifferent = false
					break
				}
			}
		} else {
			allDifferent = false
		}
		if allDifferent {
			return true, false
		}
	}
	return false, false
}

// --- Shared Singleflight TDS Dynamic Scan Index (findDynamicValMatchOutcomeInternal) ---

type sharedTDSDynIndexKey struct {
	epoch        uint64
	hasRev       bool
	rev          uint64
	stageGen     uint64
	n            int
	first        *models.Mock
	mid          *models.Mock
	last         *models.Mock
	allowOutside bool
}

type sharedTDSDynShapeKey struct {
	pktType       byte
	procID        uint16
	paramCount    int
	paramDeclNorm string
	sqlShapeKey   string
	batchTokCount int
}

type sharedTDSDynGroupKey struct {
	sig        genericReqPayloadSig
	connID     string
	isFiltered bool
	isOutside  bool
	isInBg     bool
}

type sharedTDSDynGroup struct {
	indices        []int
	hasDateOrEpoch bool
	paramVal       string
	isFiltered     bool
	isOutside      bool
	isInBg         bool
}

type sharedTDSDynPlainClassKey struct {
	digitLen   int
	isFiltered bool
	isOutside  bool
	isInBg     bool
}

type sharedTDSDynBucket struct {
	groups                []*sharedTDSDynGroup
	singleSelectExactSQL  string
	singleSelectExactOK   bool
	exactByParamVal       map[string][]int
	nonPlainGroupIdxs     []int
	plainPosIntClasses    map[sharedTDSDynPlainClassKey][]int
	plainPosIntClassOrder []sharedTDSDynPlainClassKey
}

type sharedTDSDynIndex struct {
	buckets      map[sharedTDSDynShapeKey]*sharedTDSDynBucket
	otherIndices []int
}

type sharedTDSDynBuildCall struct {
	done chan struct{}
	idx  *sharedTDSDynIndex
}

func tdsDynShapeKeyOf(info *preparedTDSInfo) (sharedTDSDynShapeKey, bool) {
	if info == nil || !info.ok {
		return sharedTDSDynShapeKey{}, false
	}
	if info.pktType == 0x01 {
		if !info.batchSQLOK || !info.batchToksOK || len(info.batchToks) == 0 {
			return sharedTDSDynShapeKey{}, false
		}
		return sharedTDSDynShapeKey{
			pktType:       0x01,
			batchTokCount: len(info.batchToks),
		}, true
	}
	if info.pktType == 0x03 && info.rpcOK && info.rpc.procID == 10 && info.stmtSQL != "" {
		return sharedTDSDynShapeKey{
			pktType:       0x03,
			procID:        10,
			paramCount:    len(info.rpc.params),
			paramDeclNorm: info.declNorm,
			sqlShapeKey:   info.stmtSQLShape,
		}, true
	}
	return sharedTDSDynShapeKey{}, false
}

func (s *genericDynamicEchoState) getOrBuildSharedTDSDynIndex(
	ctx context.Context,
	db integrations.MockMemDb,
	echoEpoch uint64,
	tcsMocks []*models.Mock,
	allowOutside bool,
) *sharedTDSDynIndex {
	if s == nil || len(tcsMocks) < 16 || (ctx != nil && ctx.Err() != nil) {
		return nil
	}
	rev, hasRev := uint64(0), false
	stageGen := uint64(0)
	if db != nil {
		rev, hasRev = integrations.OutsidePoolRevision(db, models.GENERIC)
		stageGen, _ = integrations.StagingGenerationOf(db, models.GENERIC)
	}
	n, first, mid, last := sliceEdges(tcsMocks)
	key := sharedTDSDynIndexKey{
		epoch:        echoEpoch,
		hasRev:       hasRev,
		rev:          rev,
		stageGen:     stageGen,
		n:            n,
		first:        first,
		mid:          mid,
		last:         last,
		allowOutside: allowOutside,
	}

	s.tdsDynMu.Lock()
	if s.tdsDynIndices != nil {
		if cached, hit := s.tdsDynIndices[key]; hit {
			s.tdsDynMu.Unlock()
			return cached
		}
	}
	if s.tdsDynInFlight != nil {
		if call, running := s.tdsDynInFlight[key]; running {
			s.tdsDynMu.Unlock()
			if ctx != nil {
				select {
				case <-call.done:
					if call.idx != nil || ctx.Err() != nil {
						return call.idx
					}
					return s.buildSharedTDSDynIndex(ctx, db, echoEpoch, tcsMocks)
				case <-ctx.Done():
					return nil
				}
			}
			<-call.done
			if call.idx != nil {
				return call.idx
			}
			return s.buildSharedTDSDynIndex(ctx, db, echoEpoch, tcsMocks)
		}
	}
	call := &sharedTDSDynBuildCall{done: make(chan struct{})}
	if s.tdsDynInFlight == nil {
		s.tdsDynInFlight = make(map[sharedTDSDynIndexKey]*sharedTDSDynBuildCall)
	}
	s.tdsDynInFlight[key] = call
	s.tdsDynMu.Unlock()

	idx := s.buildSharedTDSDynIndex(ctx, db, echoEpoch, tcsMocks)

	// "Nothing found" is NEVER shared: never store nil, cancelled, or empty builds.
	save := idx != nil && (ctx == nil || ctx.Err() == nil) && (len(idx.buckets) > 0 || len(idx.otherIndices) > 0)
	s.mu.Lock()
	sameEpoch := s.epoch == echoEpoch
	s.mu.Unlock()

	s.tdsDynMu.Lock()
	call.idx = idx
	if save && sameEpoch {
		if s.tdsDynIndices == nil {
			s.tdsDynIndices = make(map[sharedTDSDynIndexKey]*sharedTDSDynIndex)
		}
		if _, exists := s.tdsDynIndices[key]; !exists {
			for len(s.tdsDynOrder) >= maxSharedTDSDynIndices && len(s.tdsDynOrder) > 0 {
				evict := s.tdsDynOrder[0]
				s.tdsDynOrder = s.tdsDynOrder[1:]
				delete(s.tdsDynIndices, evict)
			}
			s.tdsDynOrder = append(s.tdsDynOrder, key)
		}
		s.tdsDynIndices[key] = idx
	}
	delete(s.tdsDynInFlight, key)
	close(call.done)
	s.tdsDynMu.Unlock()
	return idx
}

func (s *genericDynamicEchoState) buildSharedTDSDynIndex(
	ctx context.Context,
	db integrations.MockMemDb,
	echoEpoch uint64,
	tcsMocks []*models.Mock,
) *sharedTDSDynIndex {
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	sharedTDSDynIndexBuilds.Add(1)
	idx := &sharedTDSDynIndex{
		buckets: make(map[sharedTDSDynShapeKey]*sharedTDSDynBucket, 8),
	}
	groupMaps := make(map[sharedTDSDynShapeKey]map[sharedTDSDynGroupKey]*sharedTDSDynGroup, 8)
	var isOutsideFlag func(*models.Mock) bool
	var isInBgFlag func(*models.Mock) bool
	if db != nil {
		isOutsideFlag = func(m *models.Mock) bool { return integrations.IsOutsideEveryTestRecording(db, m) }
		isInBgFlag = func(m *models.Mock) bool { return integrations.InBackground(db, m.Name) }
	}

	for i, m := range tcsMocks {
		if i&255 == 0 && ctx != nil && ctx.Err() != nil {
			return nil
		}
		if m == nil || len(m.Spec.GenericRequests) == 0 {
			continue
		}
		if genericMockHasRequestMask(m) {
			idx.otherIndices = append(idx.otherIndices, i)
			continue
		}
		prep := s.getOrPrepareCandidate(m, echoEpoch)
		if prep == nil || !prep.isTDSPacket() {
			idx.otherIndices = append(idx.otherIndices, i)
			continue
		}
		tInfo := prep.getTDS()
		sKey, okKey := tdsDynShapeKeyOf(tInfo)
		if !okKey {
			idx.otherIndices = append(idx.otherIndices, i)
			continue
		}
		b := idx.buckets[sKey]
		if b == nil {
			b = &sharedTDSDynBucket{}
			if tInfo.pktType == 0x03 && tInfo.rpcOK && tInfo.rpc.procID == 10 &&
				len(tInfo.rpc.params) == 3 && tInfo.stmtHasSel && !tInfo.stmtHasWrite &&
				len(tInfo.inParamGroups) == 0 && tInfo.stmtSQL != "" {
				b.singleSelectExactSQL = tInfo.stmtSQL
				b.singleSelectExactOK = true
			}
			idx.buckets[sKey] = b
			groupMaps[sKey] = make(map[sharedTDSDynGroupKey]*sharedTDSDynGroup, 8)
		} else if b.singleSelectExactOK && tInfo.stmtSQL != b.singleSelectExactSQL {
			b.singleSelectExactOK = false
		}

		isOut := isOutsideFlag != nil && isOutsideFlag(m)
		isBg := isInBgFlag != nil && isInBgFlag(m)
		if rSig, okSig := genericSingleReqSig(m); okSig {
			gk := sharedTDSDynGroupKey{
				sig:        rSig,
				connID:     prep.tdsConnID,
				isFiltered: m.TestModeInfo.IsFiltered,
				isOutside:  isOut,
				isInBg:     isBg,
			}
			if g, exists := groupMaps[sKey][gk]; exists {
				g.indices = append(g.indices, i)
				continue
			}
			paramVal := ""
			if tInfo.pktType == 0x03 && tInfo.rpcOK && len(tInfo.rpc.params) == 3 && !tInfo.rpc.params[2].isNull {
				paramVal = tInfo.rpc.params[2].val
			}
			g := &sharedTDSDynGroup{
				indices:        []int{i},
				hasDateOrEpoch: tInfo.hasDateOrEpoch,
				paramVal:       paramVal,
				isFiltered:     m.TestModeInfo.IsFiltered,
				isOutside:      isOut,
				isInBg:         isBg,
			}
			groupMaps[sKey][gk] = g
			b.groups = append(b.groups, g)
		} else {
			g := &sharedTDSDynGroup{
				indices:        []int{i},
				hasDateOrEpoch: tInfo.hasDateOrEpoch,
				isFiltered:     m.TestModeInfo.IsFiltered,
				isOutside:      isOut,
				isInBg:         isBg,
			}
			b.groups = append(b.groups, g)
		}
	}

	for _, b := range idx.buckets {
		if !b.singleSelectExactOK || len(b.groups) <= 16 {
			continue
		}
		b.exactByParamVal = make(map[string][]int, len(b.groups))
		b.plainPosIntClasses = make(map[sharedTDSDynPlainClassKey][]int, 8)
		for gIdx, g := range b.groups {
			if g.paramVal != "" {
				b.exactByParamVal[g.paramVal] = append(b.exactByParamVal[g.paramVal], gIdx)
			}
			if !g.hasDateOrEpoch && isPlainPositiveInt7(g.paramVal) {
				ck := sharedTDSDynPlainClassKey{
					digitLen:   len(g.paramVal),
					isFiltered: g.isFiltered,
					isOutside:  g.isOutside,
					isInBg:     g.isInBg,
				}
				if _, exists := b.plainPosIntClasses[ck]; !exists {
					b.plainPosIntClassOrder = append(b.plainPosIntClassOrder, ck)
				}
				b.plainPosIntClasses[ck] = append(b.plainPosIntClasses[ck], gIdx)
			} else {
				b.nonPlainGroupIdxs = append(b.nonPlainGroupIdxs, gIdx)
			}
		}
	}
	return idx
}

func resetSharedReadScanCountersForTest() {
	sharedOutsideReadIndexBuilds.Store(0)
	sharedTDSDynIndexBuilds.Store(0)
}

// --- Shared Singleflight Background Fast Index (exact, TDS-norm, last-door) ---

const maxSharedBgFastIndices = 8

type sharedBgFastIndexKey struct {
	epoch       uint64
	hasRev      bool
	rev         uint64
	stageGen    uint64
	outsideView bool
	exactMode   bool
	n           int
	first       *models.Mock
	mid         *models.Mock
	last        *models.Mock
}

type sharedBgFastIndex struct {
	exactByRawDigest      map[[32]byte][]int
	exactFallbackIdxs     []int
	tdsNormByDigest       map[[32]byte][]int
	tdsNormFallbackIdxs   []int
	hasAnyNoise           bool
	noisyCount            int
	lastDoorReadEligible  []*models.Mock
	lastDoorWriteEligible []*models.Mock
}

type sharedBgFastBuildCall struct {
	done chan struct{}
	idx  *sharedBgFastIndex
}

func (s *genericDynamicEchoState) getOrBuildSharedBgFastIndex(
	ctx context.Context,
	db integrations.MockMemDb,
	echoEpoch uint64,
	cands []*models.Mock,
) *sharedBgFastIndex {
	if s == nil || db == nil || len(cands) < 16 || (ctx != nil && ctx.Err() != nil) {
		return nil
	}
	rev, hasRev := integrations.OutsidePoolRevision(db, models.GENERIC)
	stageGen, _ := integrations.StagingGenerationOf(db, models.GENERIC)
	n, first, mid, last := sliceEdges(cands)
	key := sharedBgFastIndexKey{
		epoch:       echoEpoch,
		hasRev:      hasRev,
		rev:         rev,
		stageGen:    stageGen,
		outsideView: integrations.OutsideTestView(db),
		exactMode:   genericExactMatching(db),
		n:           n,
		first:       first,
		mid:         mid,
		last:        last,
	}
	s.bgFastMu.Lock()
	if s.bgFastIndices != nil {
		if cached, hit := s.bgFastIndices[key]; hit {
			s.bgFastMu.Unlock()
			return cached
		}
	}
	if s.bgFastInFlight != nil {
		if call, running := s.bgFastInFlight[key]; running {
			s.bgFastMu.Unlock()
			if ctx != nil {
				select {
				case <-call.done:
					if call.idx != nil || ctx.Err() != nil {
						return call.idx
					}
					return buildSharedBgFastIndex(ctx, db, cands)
				case <-ctx.Done():
					return nil
				}
			}
			<-call.done
			if call.idx != nil {
				return call.idx
			}
			return buildSharedBgFastIndex(ctx, db, cands)
		}
	}
	call := &sharedBgFastBuildCall{done: make(chan struct{})}
	if s.bgFastInFlight == nil {
		s.bgFastInFlight = make(map[sharedBgFastIndexKey]*sharedBgFastBuildCall)
	}
	s.bgFastInFlight[key] = call
	s.bgFastMu.Unlock()

	idx := buildSharedBgFastIndex(ctx, db, cands)

	// "Nothing found" is NEVER shared: never cache nil or cancelled builds.
	save := idx != nil && (ctx == nil || ctx.Err() == nil) && len(cands) > 0
	s.mu.Lock()
	sameEpoch := s.epoch == echoEpoch
	s.mu.Unlock()

	s.bgFastMu.Lock()
	call.idx = idx
	if save && sameEpoch {
		if s.bgFastIndices == nil {
			s.bgFastIndices = make(map[sharedBgFastIndexKey]*sharedBgFastIndex)
		}
		if _, exists := s.bgFastIndices[key]; !exists {
			for len(s.bgFastOrder) >= maxSharedBgFastIndices && len(s.bgFastOrder) > 0 {
				evict := s.bgFastOrder[0]
				s.bgFastOrder = s.bgFastOrder[1:]
				delete(s.bgFastIndices, evict)
			}
			s.bgFastOrder = append(s.bgFastOrder, key)
		}
		s.bgFastIndices[key] = idx
	}
	delete(s.bgFastInFlight, key)
	close(call.done)
	s.bgFastMu.Unlock()
	return idx
}

func buildSharedBgFastIndex(
	ctx context.Context,
	db integrations.MockMemDb,
	cands []*models.Mock,
) *sharedBgFastIndex {
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	idx := &sharedBgFastIndex{
		exactByRawDigest: make(map[[32]byte][]int, 32),
		tdsNormByDigest:  make(map[[32]byte][]int, 32),
	}
	type sigParsed struct {
		okRaw     bool
		rawDigest [32]byte
		okTDSNorm bool
		tdsDigest [32]byte
	}
	sigMemo := make(map[genericReqPayloadSig]sigParsed, 32)
	exactMode := genericExactMatching(db)

	for i, m := range cands {
		if i&255 == 0 && ctx != nil && ctx.Err() != nil {
			return nil
		}
		if m == nil {
			continue
		}
		hasNoise := genericMockHasRequestMask(m)
		if hasNoise {
			idx.hasAnyNoise = true
			idx.noisyCount++
		}

		if len(m.Spec.GenericRequests) > 0 {
			rSig, okSig := genericSingleReqSig(m)
			var sp sigParsed
			if okSig {
				if cached, hit := sigMemo[rSig]; hit {
					sp = cached
				} else {
					if recRaw, okR := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024); okR {
						sp.okRaw = true
						sp.rawDigest = sha256.Sum256(recRaw)
						if norm, okT := normalizeTDSForColdCache(recRaw); okT {
							sp.okTDSNorm = true
							sp.tdsDigest = sha256.Sum256(norm)
						}
					}
					sigMemo[rSig] = sp
				}
			} else if recRaw, okR := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024); okR {
				sp.okRaw = true
				sp.rawDigest = sha256.Sum256(recRaw)
				if !hasNoise {
					if norm, okT := normalizeTDSForColdCache(recRaw); okT {
						sp.okTDSNorm = true
						sp.tdsDigest = sha256.Sum256(norm)
					}
				}
			}
			if sp.okRaw {
				idx.exactByRawDigest[sp.rawDigest] = append(idx.exactByRawDigest[sp.rawDigest], i)
			} else {
				idx.exactFallbackIdxs = append(idx.exactFallbackIdxs, i)
			}
			if !hasNoise && !models.IsMessageDelivery(m) && len(m.Spec.GenericResponses) > 0 {
				if sp.okTDSNorm {
					idx.tdsNormByDigest[sp.tdsDigest] = append(idx.tdsNormByDigest[sp.tdsDigest], i)
				} else if !sp.okRaw {
					idx.tdsNormFallbackIdxs = append(idx.tdsNormFallbackIdxs, i)
				}
			}
		}

		// Pre-filter Last-Door eligibility for non-exact/non-handshake calls:
		// any noisy mock stays eligible so masked matching still runs; unmarked
		// mocks stay eligible only if BorrowedByChangedCall and
		// genericAllowChangedValue(VerdictUnclear) permit them.
		if hasNoise || !exactMode {
			idx.lastDoorReadEligible = append(idx.lastDoorReadEligible, m)
			idx.lastDoorWriteEligible = append(idx.lastDoorWriteEligible, m)
			continue
		}
		if integrations.BorrowedByChangedCall(db, m.Name, dynamicval.VerdictUnclear) {
			continue
		}
		if genericAllowChangedValue(db, m, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
			idx.lastDoorReadEligible = append(idx.lastDoorReadEligible, m)
		}
		if genericAllowChangedValue(db, m, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
			idx.lastDoorWriteEligible = append(idx.lastDoorWriteEligible, m)
		}
	}
	return idx
}

func findBgExactMatchFast(
	ctx context.Context,
	db integrations.MockMemDb,
	cands []*models.Mock,
	reqBuffs [][]byte,
) (int, bool) {
	if outsideRuleABypassFastPathForTest.Load() || len(cands) < 16 || db == nil {
		return findExactMatchOutcome(cands, reqBuffs, true)
	}
	total := totalBytes(reqBuffs)
	if total == 0 || total > 64*1024 {
		return findExactMatchOutcome(cands, reqBuffs, true)
	}
	echo, echoEp, _, _ := getGenericDynamicEcho(db)
	if echo == nil {
		return findExactMatchOutcome(cands, reqBuffs, true)
	}
	idx := echo.getOrBuildSharedBgFastIndex(ctx, db, echoEp, cands)
	if idx == nil || (idx.hasAnyNoise && idx.noisyCount == len(cands)) {
		return findExactMatchOutcome(cands, reqBuffs, true)
	}
	liveRaw := joinChunksBounded(reqBuffs, total)
	digest := sha256.Sum256(liveRaw)
	req := newSentRequest(reqBuffs)
	bestIdx := -1
	for _, i := range idx.exactByRawDigest[digest] {
		if req.isRecorded(cands[i].Spec.GenericRequests, nil, true) {
			bestIdx = i
			break
		}
	}
	for _, i := range idx.exactFallbackIdxs {
		if bestIdx != -1 && i >= bestIdx {
			break
		}
		if req.isRecorded(cands[i].Spec.GenericRequests, nil, true) {
			bestIdx = i
			break
		}
	}
	return bestIdx, false
}

// --- Shared Singleflight Rule A Pool Meta Cache (outsideRuleASecondLook) ---

type sharedRuleAPoolMetaKey struct {
	epoch    uint64
	hasRev   bool
	rev      uint64
	stageGen uint64
	n        int
	first    *models.Mock
	mid      *models.Mock
	last     *models.Mock
}

type sharedRuleAPoolMetaCall struct {
	done chan struct{}
	meta *outsideRuleAPoolMetaCache
}

func (s *genericDynamicEchoState) getOrBuildSharedRuleAPoolMeta(
	ctx context.Context,
	db integrations.MockMemDb,
	echoEpoch uint64,
	allCands []*models.Mock,
) *outsideRuleAPoolMetaCache {
	if s == nil || db == nil || len(allCands) < 16 || (ctx != nil && ctx.Err() != nil) {
		return nil
	}
	rev, hasRev := integrations.OutsidePoolRevision(db, models.GENERIC)
	stageGen, _ := integrations.StagingGenerationOf(db, models.GENERIC)
	n, first, mid, last := sliceEdges(allCands)
	key := sharedRuleAPoolMetaKey{
		epoch:    echoEpoch,
		hasRev:   hasRev,
		rev:      rev,
		stageGen: stageGen,
		n:        n,
		first:    first,
		mid:      mid,
		last:     last,
	}
	s.ruleAMetaMu.Lock()
	if s.ruleAMetaCache != nil {
		if cached, hit := s.ruleAMetaCache[key]; hit {
			s.ruleAMetaMu.Unlock()
			return cached
		}
	}
	if s.ruleAMetaInFlight != nil {
		if call, running := s.ruleAMetaInFlight[key]; running {
			s.ruleAMetaMu.Unlock()
			if ctx != nil {
				select {
				case <-call.done:
					if call.meta != nil || ctx.Err() != nil {
						return call.meta
					}
					return getOutsideRuleAPoolMeta(allCands, nil)
				case <-ctx.Done():
					return nil
				}
			}
			<-call.done
			if call.meta != nil {
				return call.meta
			}
			return getOutsideRuleAPoolMeta(allCands, nil)
		}
	}
	call := &sharedRuleAPoolMetaCall{done: make(chan struct{})}
	if s.ruleAMetaInFlight == nil {
		s.ruleAMetaInFlight = make(map[sharedRuleAPoolMetaKey]*sharedRuleAPoolMetaCall)
	}
	s.ruleAMetaInFlight[key] = call
	s.ruleAMetaMu.Unlock()

	meta := getOutsideRuleAPoolMeta(allCands, nil)
	save := meta != nil && len(meta.entries) > 0 && (ctx == nil || ctx.Err() == nil)
	s.mu.Lock()
	sameEpoch := s.epoch == echoEpoch
	s.mu.Unlock()

	s.ruleAMetaMu.Lock()
	call.meta = meta
	if save && sameEpoch {
		if s.ruleAMetaCache == nil {
			s.ruleAMetaCache = make(map[sharedRuleAPoolMetaKey]*outsideRuleAPoolMetaCache)
		}
		if _, exists := s.ruleAMetaCache[key]; !exists {
			for len(s.ruleAMetaOrder) >= maxSharedBgFastIndices && len(s.ruleAMetaOrder) > 0 {
				evict := s.ruleAMetaOrder[0]
				s.ruleAMetaOrder = s.ruleAMetaOrder[1:]
				delete(s.ruleAMetaCache, evict)
			}
			s.ruleAMetaOrder = append(s.ruleAMetaOrder, key)
		}
		s.ruleAMetaCache[key] = meta
	}
	delete(s.ruleAMetaInFlight, key)
	close(call.done)
	s.ruleAMetaMu.Unlock()
	return meta
}
