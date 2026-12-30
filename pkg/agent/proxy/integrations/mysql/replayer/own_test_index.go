package replayer

import (
	"context"
	"crypto/sha256"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

const mysqlOwnTestIndexMinMocks = 32

type mysqlPlainDateKey struct {
	slot int
	day  string
}

type mysqlPlainDateEntry struct {
	m   *models.Mock
	pos int
}

type mysqlLongTextEntry struct {
	m   *models.Mock
	pos int
}

type mysqlSlotValKey struct {
	slot int
	sum  [32]byte
}

type mysqlOwnShapeBucket struct {
	mocks                        []*models.Mock
	cursor                       int
	noiseCheckers                map[string]*util.NoiseChecker
	fnames                       sqlFieldNames
	fnamesReady                  bool
	authMultiDone                bool
	multiUser                    bool
	multiDB                      bool
	minRankByAuth                map[mysqlBucketAuthKey]int
	connChecked                  bool
	singleConn                   bool
	connID                       string
	longTextBuilt                bool
	longTextIdx                  map[mysqlLongTextKey][]mysqlLongTextEntry
	plainDateBuilt               bool
	plainDateIdx                 map[mysqlPlainDateKey][]mysqlPlainDateEntry
	slotValBuilt                 bool
	slotValMaxPos                map[mysqlSlotValKey]int
	slotValRawMaxPos             map[mysqlSlotValKey]int
	slotValUnhashableMaxPos      map[int]int
	slotValFirst                 map[int]string
	slotValMulti                 map[int]bool
	hasReqBodyNoise              bool
	reordSlotValBuilt            bool
	reordSlotValMaxPos           map[mysqlSlotValKey]int
	reordSlotValRawMaxPos        map[mysqlSlotValKey]int
	reordSlotValUnhashableMaxPos map[int]int
	reordPosByMock               map[*models.Mock]int
}

func extractMockMySQLPlainDates(m *models.Mock) []mysqlPlainDateKey {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return nil
	}
	req := m.Spec.MySQLRequests[0]
	if req.Header == nil {
		return nil
	}
	var out []mysqlPlainDateKey
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || qp.Query == "" {
			return nil
		}
		shape := extractQueryShape(sqlStatementIdentity(qp.Query))
		if shape == nil || !shape.ok {
			return nil
		}
		for k, lit := range shape.literals {
			if d, ok := parseMySQLCalendarDate(lit); ok {
				out = append(out, mysqlPlainDateKey{slot: k, day: d.Format("2006-01-02")})
			}
		}
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return nil
		}
		for k, p := range ep.Parameters {
			if s, ok := rawMySQLParamScalarText(p.Value); ok {
				if d, dOK := parseMySQLCalendarDate(s); dOK {
					out = append(out, mysqlPlainDateKey{slot: k, day: d.Format("2006-01-02")})
				}
			}
		}
	}
	return out
}

func extractLiveMySQLPlainDates(req mysql.Request, liveSQL string, liveStatementParams int) []mysqlPlainDateKey {
	if req.Header == nil {
		return nil
	}
	var out []mysqlPlainDateKey
	switch req.Header.Type {
	case comQuery:
		shape := extractQueryShape(liveSQL)
		if shape == nil || !shape.ok {
			return nil
		}
		for k, lit := range shape.literals {
			if d, ok := parseMySQLCalendarDate(lit); ok {
				out = append(out, mysqlPlainDateKey{slot: k, day: d.Format("2006-01-02")})
			}
		}
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return nil
		}
		for k, p := range executeOwnParameters(ep, liveStatementParams) {
			if s, ok := rawMySQLParamScalarText(p.Value); ok {
				if d, dOK := parseMySQLCalendarDate(s); dOK {
					out = append(out, mysqlPlainDateKey{slot: k, day: d.Format("2006-01-02")})
				}
			}
		}
	}
	return out
}

// plainDateExactCandsLocked returns mocks in this bucket at pos >= startIdx
// that have an exact plain calendar date equal to any entry in liveDates,
// sorted in ascending recorded order. Built lazily only when the open test's
// own inbound request names a live date (liveReqDateSlots > 0) so exact-date
// promotion stays O(1) even in large buckets while preserving recorded order
// starting at startIdx.
func (b *mysqlOwnShapeBucket) plainDateExactCandsLocked(liveDates []mysqlPlainDateKey, startIdx int) []mysqlPlainDateEntry {
	if len(liveDates) == 0 || len(b.mocks) == 0 {
		return nil
	}
	if !b.plainDateBuilt {
		b.plainDateBuilt = true
		for pos, m := range b.mocks {
			for _, dk := range extractMockMySQLPlainDates(m) {
				if b.plainDateIdx == nil {
					b.plainDateIdx = make(map[mysqlPlainDateKey][]mysqlPlainDateEntry, len(b.mocks))
				}
				b.plainDateIdx[dk] = append(b.plainDateIdx[dk], mysqlPlainDateEntry{m: m, pos: pos})
			}
		}
	}
	if len(b.plainDateIdx) == 0 {
		return nil
	}
	var cands []mysqlPlainDateEntry
	for _, lk := range liveDates {
		list := b.plainDateIdx[lk]
		if len(list) == 0 || (len(b.mocks) > 8 && len(list)*2 >= len(b.mocks)) {
			continue
		}
		lo := sort.Search(len(list), func(i int) bool { return list[i].pos >= startIdx })
		for i := lo; i < len(list); i++ {
			cands = append(cands, list[i])
		}
	}
	if len(cands) > 1 && len(liveDates) > 1 {
		sort.Slice(cands, func(i, j int) bool { return cands[i].pos < cands[j].pos })
	}
	return cands
}

// longTextCandsLocked returns recorded mocks in this bucket that share an equal
// >=64-byte string/blob literal or parameter with liveKeys, lazily indexing the
// bucket once on the first long-text call. When multiple slots qualify, it
// picks the liveKey with the smallest non-empty bucket (the most discriminating
// long-text column) so lookup stays O(1) even at 2,000+ recordings.
func (b *mysqlOwnShapeBucket) longTextCandsLocked(liveKeys []mysqlLongTextKey) []mysqlLongTextEntry {
	if len(liveKeys) == 0 || len(b.mocks) == 0 {
		return nil
	}
	if !b.longTextBuilt {
		b.longTextBuilt = true
		for pos, m := range b.mocks {
			for _, k := range extractMockMySQLLongTextKeys(m) {
				if b.longTextIdx == nil {
					b.longTextIdx = make(map[mysqlLongTextKey][]mysqlLongTextEntry, len(b.mocks))
				}
				b.longTextIdx[k] = append(b.longTextIdx[k], mysqlLongTextEntry{m: m, pos: pos})
			}
		}
	}
	if len(b.longTextIdx) == 0 {
		return nil
	}
	var best []mysqlLongTextEntry
	for _, k := range liveKeys {
		list := b.longTextIdx[k]
		if len(list) == 0 {
			continue
		}
		if best == nil || len(list) < len(best) {
			best = list
			if len(best) == 1 {
				break
			}
		}
	}
	if best == nil || (len(b.mocks) > 8 && len(best)*2 >= len(b.mocks)) {
		return nil
	}
	return best
}

const (
	mysqlSlotNullSentinel = "\x00keploy_mysql_null\x00"
	mysqlSlotBytesPrefix  = "\x00keploy_mysql_bytes:"
)

func mysqlSHA256String(s string) [32]byte {
	h := sha256.New()
	writeSHA256String(h, s)
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func mysqlSlotValueHash(s string) ([32]byte, bool) {
	inner := s
	isBytes := strings.HasPrefix(s, mysqlSlotBytesPrefix)
	if isBytes {
		inner = strings.TrimPrefix(s, mysqlSlotBytesPrefix)
	}
	if mysqlLooksLikeJSONContainerText(inner) {
		if len(inner) > maxJSONParamBytes {
			return [32]byte{}, false
		}
		parsed, ok := decodeStrictJSONContainer(inner)
		if !ok {
			return mysqlSHA256String(s), true
		}
		nodes := 0
		canon, ok := canonicalOrderFreeJSONKeyBounded(parsed, 0, &nodes)
		if !ok {
			return [32]byte{}, false
		}
		if isBytes {
			h := sha256.New()
			writeSHA256String(h, mysqlSlotBytesPrefix)
			writeSHA256String(h, canon)
			var sum [32]byte
			h.Sum(sum[:0])
			return sum, true
		}
		return mysqlSHA256String(canon), true
	}
	return mysqlSHA256String(s), true
}

func extractMySQLMockSlotScalars(m *models.Mock, reqType string, wantCount int) ([]string, bool) {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return nil, false
	}
	switch reqType {
	case comQuery:
		var expQ *mysql.QueryPacket
		for j := range m.Spec.MySQLRequests {
			if qp, ok := m.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				expQ = qp
				break
			}
		}
		if expQ == nil {
			return nil, false
		}
		shape := extractQueryShape(sqlStatementIdentity(expQ.Query))
		if shape == nil || !shape.ok || (wantCount >= 0 && len(shape.literals) != wantCount) {
			return nil, false
		}
		return shape.literals, true
	case comStmtExecute:
		var expE *mysql.StmtExecutePacket
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expE = ep
				break
			}
		}
		if expE == nil {
			return nil, false
		}
		params := expE.Parameters
		if wantCount >= 0 {
			if len(params) < wantCount {
				return nil, false
			}
			params = params[:wantCount]
		}
		out := make([]string, len(params))
		for k, p := range params {
			if p.Value == nil {
				out[k] = mysqlSlotNullSentinel
				continue
			}
			if raw, isBytes := p.Value.([]byte); isBytes {
				out[k] = mysqlSlotBytesPrefix + string(raw)
				continue
			}
			s, ok := rawMySQLParamScalarText(p.Value)
			if !ok {
				return nil, false
			}
			out[k] = s
		}
		return out, true
	}
	return nil, false
}

func extractMySQLLiveSlotScalars(req mysql.Request, liveSQL string, liveStatementParams int) ([]string, bool) {
	if req.Header == nil {
		return nil, false
	}
	switch req.Header.Type {
	case comQuery:
		shape := extractQueryShape(liveSQL)
		if shape == nil || !shape.ok {
			return nil, false
		}
		return shape.literals, true
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return nil, false
		}
		params := executeOwnParameters(ep, liveStatementParams)
		out := make([]string, len(params))
		for k, p := range params {
			if p.Value == nil {
				out[k] = mysqlSlotNullSentinel
				continue
			}
			if raw, isBytes := p.Value.([]byte); isBytes {
				out[k] = mysqlSlotBytesPrefix + string(raw)
				continue
			}
			s, ok := rawMySQLParamScalarText(p.Value)
			if !ok {
				return nil, false
			}
			out[k] = s
		}
		return out, true
	}
	return nil, false
}

func mysqlLooksLikeJSONContainerText(s string) bool {
	s = strings.TrimSpace(s)
	return len(s) >= 2 && ((s[0] == '{' && s[len(s)-1] == '}') || (s[0] == '[' && s[len(s)-1] == ']'))
}

// noLaterExactForDifferingSlotsLocked reports whether every slot where recMock
// differs from req either already matches at strict clock distance (so no later
// recording can beat it on unclear leaves or non-date equal leaves) or carries
// a live scalar value that does not appear in that slot in any later recording
// of this bucket. Built lazily on the first VerdictUnclear fit so inserts with
// noLaterExactForDifferingSlotsLocked reports whether no unconsumed recording
// in the bucket beyond maxAllowedPos carries an exact match for any differing
// non-date scalar slot between recMock and req, so unique-fit matching for
// unclear IDs (Snowflake, uuid.hex, cuid, duration_ms) stop at first fit in O(1)
// even with a complete origin index.
func (b *mysqlOwnShapeBucket) noLaterExactForDifferingSlotsLocked(
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	recMock *models.Mock,
	pos int,
	startIdx int,
	baseOpts dynamicval.Options,
	isWriteCmd bool,
) bool {
	if req.Header == nil || recMock == nil || pos < 0 {
		return false
	}
	maxAllowedPos := pos
	if pos > startIdx {
		// Promoted candidate beyond startIdx: require no unconsumed recording
		// anywhere in b.mocks[startIdx:] to hold the differing live value.
		maxAllowedPos = startIdx - 1
	} else if pos+1 >= len(b.mocks) {
		return true
	}
	liveVals, ok := extractMySQLLiveSlotScalars(req, liveSQL, liveStatementParams)
	if !ok || len(liveVals) == 0 {
		return false
	}
	recVals, ok := extractMySQLMockSlotScalars(recMock, req.Header.Type, len(liveVals))
	if !ok || len(recVals) != len(liveVals) {
		return false
	}
	if !b.slotValBuilt {
		b.slotValBuilt = true
		b.slotValMaxPos = make(map[mysqlSlotValKey]int, len(b.mocks)*len(liveVals))
		b.slotValRawMaxPos = make(map[mysqlSlotValKey]int, len(b.mocks)*len(liveVals))
		b.slotValFirst = make(map[int]string, len(liveVals))
		b.slotValMulti = make(map[int]bool, len(liveVals))
		for p, m := range b.mocks {
			vals, mOK := extractMySQLMockSlotScalars(m, req.Header.Type, len(liveVals))
			if !mOK {
				continue
			}
			for k, v := range vals {
				if first, hasFirst := b.slotValFirst[k]; !hasFirst {
					b.slotValFirst[k] = v
				} else if first != v {
					b.slotValMulti[k] = true
				}
				rawSum := mysqlSHA256String(v)
				b.slotValRawMaxPos[mysqlSlotValKey{slot: k, sum: rawSum}] = p
				inner := strings.TrimPrefix(v, mysqlSlotBytesPrefix)
				if !mysqlLooksLikeJSONContainerText(inner) {
					b.slotValMaxPos[mysqlSlotValKey{slot: k, sum: rawSum}] = p
				} else if sum, hOK := mysqlSlotValueHash(v); hOK {
					b.slotValMaxPos[mysqlSlotValKey{slot: k, sum: sum}] = p
				} else {
					if b.slotValUnhashableMaxPos == nil {
						b.slotValUnhashableMaxPos = make(map[int]int, 2)
					}
					b.slotValUnhashableMaxPos[k] = p
				}
			}
		}
	}
	cOpts := baseOpts
	cOpts.RecordedAt = recMock.Spec.ReqTimestampMock
	cOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
	for k := range liveVals {
		if recVals[k] == liveVals[k] {
			continue
		}
		if mysqlValueLooksLikeClockDateOrTime(liveVals[k]) {
			if !mysqlNearClockExactDistance(recVals[k], liveVals[k], cOpts) && b.slotValMulti[k] {
				return false
			}
			continue
		}
		if isWriteCmd {
			liveClean := unquoteSQLLiteral(strings.TrimPrefix(liveVals[k], mysqlSlotBytesPrefix))
			if !mysqlLooksLikeJSONContainerText(liveClean) && dynamicval.IsMeasuredEqualValue("", liveClean) {
				recClean := unquoteSQLLiteral(strings.TrimPrefix(recVals[k], mysqlSlotBytesPrefix))
				if !mysqlLooksLikeJSONContainerText(recClean) {
					if _, knd, _ := dynamicval.MatchFieldValueVerdict("", recClean, liveClean, cOpts); knd == dynamicval.KindMeasured {
						continue
					}
				}
			}
		}
		if b.slotValUnhashableMaxPos != nil {
			if uMax, exists := b.slotValUnhashableMaxPos[k]; exists && uMax > maxAllowedPos {
				return false
			}
		}
		sum, hOK := mysqlSlotValueHash(liveVals[k])
		if !hOK {
			return false
		}
		if mysqlLooksLikeJSONContainerText(strings.TrimPrefix(liveVals[k], mysqlSlotBytesPrefix)) &&
			mysqlLooksLikeJSONContainerText(strings.TrimPrefix(recVals[k], mysqlSlotBytesPrefix)) {
			if recSum, rOK := mysqlSlotValueHash(recVals[k]); rOK && recSum == sum {
				if rawMax, exists := b.slotValRawMaxPos[mysqlSlotValKey{slot: k, sum: mysqlSHA256String(liveVals[k])}]; exists && rawMax > maxAllowedPos {
					return false
				}
				continue
			}
		}
		if maxPos, exists := b.slotValMaxPos[mysqlSlotValKey{slot: k, sum: sum}]; exists && maxPos > maxAllowedPos {
			return false
		}
	}
	return true
}

func extractReorderedMockCanonScalars(m *models.Mock, reqType string) ([]string, bool) {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return nil, false
	}
	switch reqType {
	case comQuery:
		var expQ *mysql.QueryPacket
		for j := range m.Spec.MySQLRequests {
			if qp, ok := m.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				expQ = qp
				break
			}
		}
		if expQ == nil {
			return nil, false
		}
		rc, ok := canonicalizeReorderedWriteSQL(sqlStatementIdentity(expQ.Query))
		if !ok || len(rc.literals) == 0 {
			return nil, false
		}
		return rc.literals, true
	case comStmtExecute:
		var expE *mysql.StmtExecutePacket
		var recSQL string
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expE = ep
				recSQL = m.Spec.MySQLRequests[j].StoredQuery()
				break
			}
		}
		if expE == nil || recSQL == "" {
			return nil, false
		}
		rc, ok := canonicalizeReorderedWriteSQL(sqlStatementIdentity(recSQL))
		if !ok || len(rc.paramPerm) == 0 || len(expE.Parameters) < len(rc.paramPerm) {
			return nil, false
		}
		out := make([]string, len(rc.paramPerm))
		for k, idx := range rc.paramPerm {
			if idx < 0 || idx >= len(expE.Parameters) {
				return nil, false
			}
			if expE.Parameters[idx].Value == nil {
				out[k] = mysqlSlotNullSentinel
				continue
			}
			if raw, isBytes := expE.Parameters[idx].Value.([]byte); isBytes {
				out[k] = mysqlSlotBytesPrefix + string(raw)
				continue
			}
			s, sOK := rawMySQLParamScalarText(expE.Parameters[idx].Value)
			if !sOK {
				return nil, false
			}
			out[k] = s
		}
		return out, true
	}
	return nil, false
}

func extractReorderedLiveCanonScalars(req mysql.Request, liveCanon canonicalWriteSQL) ([]string, bool) {
	if req.Header == nil {
		return nil, false
	}
	switch req.Header.Type {
	case comQuery:
		if len(liveCanon.literals) == 0 {
			return nil, false
		}
		return liveCanon.literals, true
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil || len(liveCanon.paramPerm) == 0 {
			return nil, false
		}
		params := executeOwnParameters(ep, -1)
		if len(params) < len(liveCanon.paramPerm) {
			return nil, false
		}
		out := make([]string, len(liveCanon.paramPerm))
		for k, idx := range liveCanon.paramPerm {
			if idx < 0 || idx >= len(params) {
				return nil, false
			}
			if params[idx].Value == nil {
				out[k] = mysqlSlotNullSentinel
				continue
			}
			if raw, isBytes := params[idx].Value.([]byte); isBytes {
				out[k] = mysqlSlotBytesPrefix + string(raw)
				continue
			}
			s, sOK := rawMySQLParamScalarText(params[idx].Value)
			if !sOK {
				return nil, false
			}
			out[k] = s
		}
		return out, true
	}
	return nil, false
}

func (b *mysqlOwnShapeBucket) noLaterExactReorderedLocked(
	req mysql.Request,
	liveCanon canonicalWriteSQL,
	recMock *models.Mock,
	baseOpts dynamicval.Options,
) bool {
	if req.Header == nil || recMock == nil {
		return false
	}
	if len(b.mocks) <= 1 {
		return true
	}
	liveVals, ok := extractReorderedLiveCanonScalars(req, liveCanon)
	if !ok || len(liveVals) == 0 {
		return false
	}
	recVals, ok := extractReorderedMockCanonScalars(recMock, req.Header.Type)
	if !ok || len(recVals) != len(liveVals) {
		return false
	}
	if !b.reordSlotValBuilt {
		b.reordSlotValBuilt = true
		b.reordSlotValMaxPos = make(map[mysqlSlotValKey]int, len(b.mocks)*len(liveVals))
		b.reordSlotValRawMaxPos = make(map[mysqlSlotValKey]int, len(b.mocks)*len(liveVals))
		b.reordPosByMock = make(map[*models.Mock]int, len(b.mocks))
		for p, m := range b.mocks {
			b.reordPosByMock[m] = p
			vals, mOK := extractReorderedMockCanonScalars(m, req.Header.Type)
			if !mOK || len(vals) != len(liveVals) {
				continue
			}
			for k, v := range vals {
				b.reordSlotValRawMaxPos[mysqlSlotValKey{slot: k, sum: sha256.Sum256([]byte(v))}] = p
				if sum, hOK := mysqlSlotValueHash(v); hOK {
					b.reordSlotValMaxPos[mysqlSlotValKey{slot: k, sum: sum}] = p
				} else {
					if b.reordSlotValUnhashableMaxPos == nil {
						b.reordSlotValUnhashableMaxPos = make(map[int]int, 2)
					}
					b.reordSlotValUnhashableMaxPos[k] = p
				}
			}
		}
	}
	pos, hasPos := b.reordPosByMock[recMock]
	if !hasPos {
		return false
	}
	if pos+1 >= len(b.mocks) {
		return true
	}
	cOpts := baseOpts
	cOpts.RecordedAt = recMock.Spec.ReqTimestampMock
	cOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
	for k := range liveVals {
		if recVals[k] == liveVals[k] {
			continue
		}
		if mysqlValueLooksLikeClockDateOrTime(liveVals[k]) {
			if !mysqlNearClockStrictDistance(recVals[k], liveVals[k], cOpts) {
				return false
			}
			continue
		}
		if b.reordSlotValUnhashableMaxPos != nil {
			if uMax, exists := b.reordSlotValUnhashableMaxPos[k]; exists && uMax > pos {
				return false
			}
		}
		sum, hOK := mysqlSlotValueHash(liveVals[k])
		if !hOK {
			return false
		}
		if recSum, rOK := mysqlSlotValueHash(recVals[k]); rOK && recSum == sum {
			if rawMax, exists := b.reordSlotValRawMaxPos[mysqlSlotValKey{slot: k, sum: sha256.Sum256([]byte(liveVals[k]))}]; exists && rawMax > pos {
				return false
			}
			continue
		}
		if maxPos, exists := b.reordSlotValMaxPos[mysqlSlotValKey{slot: k, sum: sum}]; exists && maxPos > pos {
			return false
		}
	}
	return true
}

func (b *mysqlOwnShapeBucket) allOnConnLocked(wantConnID string) bool {
	if wantConnID == "" {
		return false
	}
	if !b.connChecked {
		b.connChecked = true
		if len(b.mocks) > 0 {
			first := b.mocks[0].Spec.Metadata["connID"]
			if first != "" {
				same := true
				for _, m := range b.mocks[1:] {
					if m.Spec.Metadata["connID"] != first {
						same = false
						break
					}
				}
				if same {
					b.singleConn = true
					b.connID = first
				}
			}
		}
	}
	return b.singleConn && b.connID == wantConnID
}

type mysqlBucketAuthKey struct {
	db   string
	user string
}

type mysqlOwnTestIndex struct {
	mu                    sync.Mutex
	totalOwn              int
	exactByRecKey         map[[32]byte][]*models.Mock
	exactAuthMulti        map[[32]byte]mysqlExactBucketAuth
	queryByMasked         map[string]*mysqlOwnShapeBucket
	execByStmt            map[string]*mysqlOwnShapeBucket
	reorderedQueryBuilt   bool
	reorderedQueryByCanon map[string][]*mysqlOwnShapeBucket
	reorderedQueryExact   map[string][]*models.Mock
	reorderedExecBuilt    bool
	reorderedExecByCanon  map[string][]*mysqlOwnShapeBucket
	reorderedExecExact    map[string][]*models.Mock
	consumed              map[string]struct{}
	strictEngine          *mocknoise.Engine
	recJSONCache          *mysqlRecJSONCache
	multiCmdMocks         []*models.Mock
	hasUnnamedExec        bool
	hasPrep               bool
	hasClose              bool
}

type mysqlExactBucketAuth struct {
	multiUser bool
	multiDB   bool
}

func (idx *mysqlOwnTestIndex) markConsumed(mockName string) {
	if idx == nil || mockName == "" {
		return
	}
	idx.mu.Lock()
	if idx.consumed == nil {
		idx.consumed = make(map[string]struct{})
	}
	idx.consumed[mockName] = struct{}{}
	idx.mu.Unlock()
}

func (idx *mysqlOwnTestIndex) isConsumedLocked(m *models.Mock, refused map[*models.Mock]struct{}) bool {
	if m == nil {
		return true
	}
	if _, no := refused[m]; no {
		return true
	}
	if m.Name != "" {
		if _, gone := idx.consumed[m.Name]; gone {
			return true
		}
	}
	return false
}

func (b *mysqlOwnShapeBucket) noiseCheckerLocked(noise []string) *util.NoiseChecker {
	if len(noise) == 0 {
		return nil
	}
	key := strings.Join(noise, "\x00")
	if b.noiseCheckers == nil {
		b.noiseCheckers = make(map[string]*util.NoiseChecker, 2)
	}
	if nc, ok := b.noiseCheckers[key]; ok {
		return nc
	}
	nc := util.NewNoiseChecker(noise)
	b.noiseCheckers[key] = nc
	return nc
}

func (b *mysqlOwnShapeBucket) fieldNamesLocked(sqlText string) sqlFieldNames {
	if !b.fnamesReady {
		b.fnames = extractSQLValueFieldNames(sqlText)
		b.fnamesReady = true
	}
	return b.fnames
}

func (b *mysqlOwnShapeBucket) authInfoLocked(mockDb integrations.MockMemDb, decodeCtx *wire.DecodeContext) (minRank int, multiUser, multiDB bool) {
	if decodeCtx == nil {
		return 0, false, false
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveDB == "" && liveUser == "" {
		return 0, false, false
	}
	if !b.authMultiDone {
		var firstUser, firstDB string
		for _, m := range b.mocks {
			recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, true)
			if recUser != "" {
				if firstUser == "" {
					firstUser = recUser
				} else if recUser != firstUser {
					b.multiUser = true
				}
			}
			if recDB != "" {
				if firstDB == "" {
					firstDB = recDB
				} else if recDB != firstDB {
					b.multiDB = true
				}
			}
			if b.multiUser && b.multiDB {
				break
			}
		}
		b.authMultiDone = true
	}
	key := mysqlBucketAuthKey{db: liveDB, user: liveUser}
	if mr, ok := b.minRankByAuth[key]; ok {
		return mr, b.multiUser, b.multiDB
	}
	minRank = 8
	for _, m := range b.mocks {
		if r := mysqlOwnAuthRankWithMulti(mockDb, m, decodeCtx, b.multiUser, b.multiDB); r < minRank {
			minRank = r
			if minRank == 0 {
				break
			}
		}
	}
	if len(b.mocks) == 0 {
		minRank = 0
	}
	if b.minRankByAuth == nil {
		b.minRankByAuth = make(map[mysqlBucketAuthKey]int, 4)
	}
	if len(b.minRankByAuth) < 32 {
		b.minRankByAuth[key] = minRank
	}
	return minRank, b.multiUser, b.multiDB
}

func buildMySQLOwnTestIndex(ownMocks []*models.Mock) *mysqlOwnTestIndex {
	idx := &mysqlOwnTestIndex{
		totalOwn:       len(ownMocks),
		exactByRecKey:  make(map[[32]byte][]*models.Mock, len(ownMocks)),
		exactAuthMulti: make(map[[32]byte]mysqlExactBucketAuth),
		queryByMasked:  make(map[string]*mysqlOwnShapeBucket),
		execByStmt:     make(map[string]*mysqlOwnShapeBucket),
		consumed:       make(map[string]struct{}),
		strictEngine:   mocknoise.New(mysqlNoiseAdapter{}, false, true),
		recJSONCache:   newMySQLRecJSONCache(),
	}
	for _, m := range ownMocks {
		if m == nil || m.Kind != models.MySQL {
			continue
		}
		for i := range m.Spec.MySQLRequests {
			if h := m.Spec.MySQLRequests[i].Header; h != nil {
				switch h.Type {
				case "COM_STMT_PREPARE":
					idx.hasPrep = true
				case "COM_STMT_CLOSE":
					idx.hasClose = true
				}
			}
		}
		if len(m.Spec.MySQLResponses) == 0 {
			continue
		}
		if len(m.Spec.MySQLRequests) != 1 {
			idx.multiCmdMocks = append(idx.multiCmdMocks, m)
			continue
		}
		if rk, ok := mysqlRecordedCallKey(m); ok {
			idx.exactByRecKey[rk] = append(idx.exactByRecKey[rk], m)
		}
		req := m.Spec.MySQLRequests[0]
		if req.Header == nil {
			continue
		}
		switch req.Header.Type {
		case comQuery:
			if qp, ok := req.Message.(*mysql.QueryPacket); ok && qp != nil {
				if id := sqlStatementIdentity(qp.Query); id != "" {
					mk := maskSQLLiterals(id)
					b := idx.queryByMasked[mk]
					if b == nil {
						b = &mysqlOwnShapeBucket{}
						idx.queryByMasked[mk] = b
					}
					b.mocks = append(b.mocks, m)
					if len(m.Spec.ReqBodyNoise) > 0 {
						b.hasReqBodyNoise = true
					}
				}
			}
		case comStmtExecute:
			if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				recQ := req.StoredQuery()
				if recQ == "" {
					idx.hasUnnamedExec = true
					continue
				}
				if id := sqlStatementIdentity(recQ); id != "" {
					sk := foldKey(id)
					b := idx.execByStmt[sk]
					if b == nil {
						b = &mysqlOwnShapeBucket{}
						idx.execByStmt[sk] = b
					}
					b.mocks = append(b.mocks, m)
					if len(m.Spec.ReqBodyNoise) > 0 {
						b.hasReqBodyNoise = true
					}
				}
			}
		}
	}
	return idx
}

// hasMySQLOwnTestIndex reports in O(1) (without touching the mock store)
// whether the active open test already built an own-test index. Keeping index
// construction lazy ensures exact sequential hits read only 1 mock per command
// via PerTestRanger while drifted/masked/noise batches pay O(N) once on call 0
// and O(1) on calls 1..N-1.
func hasMySQLOwnTestIndex(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	testKey, ok := activeMaskedPairTestKey(mockDb)
	if !ok {
		return false
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return false
	}
	st.mu.Lock()
	ready := st.activeKey == testKey && st.ownIdxBuilt && st.ownIdx != nil
	st.mu.Unlock()
	return ready
}

// warmMySQLOwnTestIndex builds the per-test own-mock index once after a
// non-trivial (drifted, masked, noise-rule, or deep) own-test match so
// subsequent commands in the same test run in O(1).
func warmMySQLOwnTestIndex(mockDb integrations.MockMemDb) {
	_ = getOrBuildMySQLOwnTestIndex(mockDb)
}

func getOrBuildMySQLOwnTestIndex(mockDb integrations.MockMemDb) *mysqlOwnTestIndex {
	if mockDb == nil {
		return nil
	}
	testKey, ok := activeMaskedPairTestKey(mockDb)
	if !ok {
		return nil
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return nil
	}
	st.mu.Lock()
	if st.activeKey == testKey {
		if st.ownIdxBuilt {
			idx := st.ownIdx
			st.mu.Unlock()
			return idx
		}
	}
	st.mu.Unlock()

	var ownMocks []*models.Mock
	if integrations.ExactServing(mockDb) {
		if sr, okSR := mockDb.(integrations.SharedReads); okSR {
			if owned, okOwn := sr.OwnedUnanswered(); okOwn {
				ownMocks = owned
			}
		}
	}
	if ownMocks == nil {
		var err error
		ownMocks, err = mockDb.GetPerTestMocksInWindow()
		if err != nil {
			return nil
		}
		if integrations.ExactServing(mockDb) {
			filtered := make([]*models.Mock, 0, len(ownMocks))
			for _, m := range ownMocks {
				if m != nil && integrations.OwnedByOpenTest(mockDb, m) {
					filtered = append(filtered, m)
				}
			}
			ownMocks = filtered
		}
	}
	var built *mysqlOwnTestIndex
	if len(ownMocks) >= mysqlOwnTestIndexMinMocks {
		built = buildMySQLOwnTestIndex(ownMocks)
	}

	var armRestage bool
	st.mu.Lock()
	var stale bool
	armRestage, stale = st.resetIfTestChangedLocked(testKey)
	var res *mysqlOwnTestIndex
	if !stale {
		if !st.ownIdxBuilt {
			st.ownIdx = built
			st.ownIdxBuilt = true
		}
		res = st.ownIdx
	}
	st.mu.Unlock()
	if armRestage {
		integrations.WhenRestaged(mockDb, mysqlLiveAnsweredSlot{}, func() {
			st.clear()
		})
		if curKey, curOK := activeMaskedPairTestKey(mockDb); !curOK || curKey != testKey {
			st.clearIf(testKey)
		}
	}
	return res
}

func markMySQLOwnTestIndexConsumed(mockDb integrations.MockMemDb, mockName string) {
	if mockDb == nil || mockName == "" {
		return
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return
	}
	st.mu.Lock()
	idx := st.ownIdx
	st.mu.Unlock()
	if idx != nil {
		idx.markConsumed(mockName)
	}
}

func sessionHasExactCandidate(keyReader integrations.SessionKeyReader, req mysql.Request, liveStatement, liveExecIdentity, execParamKey, execFallbackKey string) bool {
	if keyReader == nil {
		return true
	}
	found := false
	switch req.Header.Type {
	case comQuery:
		if liveStatement == "" {
			return true
		}
		if err := keyReader.RangeSessionMocksWithKey(queryIndex, queryIndexKey(liveStatement), func(*models.Mock) bool {
			found = true
			return false
		}); err != nil {
			return true
		}
		return found
	case comStmtExecute:
		if liveExecIdentity == "" {
			return true
		}
		unnamed := false
		if err := keyReader.RangeSessionMocksWithKey(unnamedExecIndex, keyExecuteUnnamed, func(*models.Mock) bool {
			unnamed = true
			return false
		}); err != nil || unnamed {
			return true
		}
		if execParamKey != "" {
			if err := keyReader.RangeSessionMocksWithKey(executeParamIndex, execParamKey, func(*models.Mock) bool {
				found = true
				return false
			}); err != nil {
				return true
			}
			if found {
				return true
			}
			hasSkip := false
			if err := keyReader.RangeSessionMocksWithKey(executeParamIndex, executeParamSkipKey(foldKey(liveExecIdentity)), func(*models.Mock) bool {
				hasSkip = true
				return false
			}); err != nil || hasSkip {
				return true
			}
			return false
		}
		if execFallbackKey != "" {
			if err := keyReader.RangeSessionMocksWithKey(executeIndex, execFallbackKey, func(*models.Mock) bool {
				found = true
				return false
			}); err != nil {
				return true
			}
			return found
		}
		if err := keyReader.RangeSessionMocksWithKey(executeIndex, keyExecute+foldKey(liveExecIdentity), func(*models.Mock) bool {
			found = true
			return false
		}); err != nil {
			return true
		}
		return found
	}
	return true
}

// executeParamsMatchExact confirms that an exact-fingerprint COM_STMT_EXECUTE
// candidate matches req on typesSentByBoth and paramValueEqual, preventing
// numeric cross-type collisions while allowing int <-> float64 equivalence.
func executeParamsMatchExact(m *models.Mock, req mysql.Request, liveStatementParams int) bool {
	if req.Header == nil || req.Header.Type != comStmtExecute {
		return true
	}
	if m == nil || len(m.Spec.MySQLRequests) != 1 {
		return false
	}
	expMsg, ok1 := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
	actMsg, ok2 := req.Message.(*mysql.StmtExecutePacket)
	if !ok1 || !ok2 || expMsg == nil || actMsg == nil {
		return false
	}
	expParams := expMsg.Parameters[:recordedAttributesFrom(expMsg, actMsg, true, liveStatementParams)]
	actParams := executeOwnParameters(actMsg, liveStatementParams)
	if len(expParams) != len(actParams) {
		return false
	}
	typesSent := typesSentByBoth(expMsg, actMsg)
	for i := range expParams {
		ep, ap := expParams[i], actParams[i]
		if typesSent && (ep.Type != ap.Type || ep.Name != ap.Name || ep.Unsigned != ap.Unsigned) {
			return false
		}
		if !paramValueEqual(ep.Value, ap.Value, nil) {
			return false
		}
	}
	return true
}

func liveMaskedValuesForCheck(req mysql.Request, liveSQL string, liveStatementParams int) []string {
	switch req.Header.Type {
	case comQuery:
		lits, ok := readSQLLiterals(liveSQL)
		if !ok || len(lits.parsed) == 0 {
			if liveSQL != "" {
				return []string{liveSQL}
			}
			return nil
		}
		return lits.parsed
	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return nil
		}
		params := executeOwnParameters(ep, liveStatementParams)
		vals := make([]string, 0, len(params))
		for _, p := range params {
			if s, sOK := maskedParamToString(p.Value); sOK && s != "" {
				vals = append(vals, s)
			}
		}
		return vals
	}
	return nil
}

type mysqlFastPathResult struct {
	matched    bool
	exact      bool
	usedMask   bool
	mock       *models.Mock
	resp       *mysql.Response
	repeatResp *mysql.Response
}

func tryMySQLOwnTestIndexFastPath(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	keyReader integrations.SessionKeyReader,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	gate *strictGate,
	liveQueryState *liveQuery,
	liveExec liveExecStatement,
	liveStatementParams int,
	liveStatement string,
	liveStmtQuery string,
	execParamKey string,
	execFallbackKey string,
	userBodyNoise map[string][]string,
	noiseEngine *mocknoise.Engine,
	txAgrees func(*models.Mock) bool,
	isAhead func(*models.Mock) bool,
	refused map[*models.Mock]struct{},
	bound *models.Mock,
) mysqlFastPathResult {
	if integrations.MockReplaySession(mockDb) {
		return mysqlFastPathResult{}
	}
	idx := getOrBuildMySQLOwnTestIndex(mockDb)
	if idx == nil {
		return mysqlFastPathResult{}
	}
	if req.Header.Type == comStmtExecute && (idx.hasUnnamedExec || liveExec.identity == "") {
		return mysqlFastPathResult{}
	}
	if req.Header.Type == comQuery {
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || readsLegacy(qp) || readsQueryAttributes(qp.Query) {
			return mysqlFastPathResult{}
		}
		if !liveQueryState.ready {
			liveQueryState.fill(qp.Query)
		}
		if liveQueryState.identity == "" {
			return mysqlFastPathResult{}
		}
	} else if readsQueryAttributes(liveStmtQuery) {
		return mysqlFastPathResult{}
	}

	// If remembered dynamic table-name pairs exist in this test, let the full
	// walk handle table-pair affinity cleanly.
	if tableMem := getMySQLTablePairMemory(mockDb); tableMem != nil && tableMem.HasAny() {
		return mysqlFastPathResult{}
	}

	// Classify any multi-command mocks in the owned set (O(#multi-cmd mocks),
	// 0 in normal sets); if any is a non-config multi-command mock, let the
	// full walk evaluate it.
	for _, bm := range idx.multiCmdMocks {
		if !skippedAtCommandPhase(bm) {
			return mysqlFastPathResult{}
		}
	}

	// Step 1: O(1) exact own match by recorded fingerprint.
	// Compute multiUser/multiDB ONLY over this exact key's bucket (cached)
	// and stop immediately at the first rank-0 hit.
	liveRecKey, liveRecKeyOK := mysqlCommandKey(req, decodeCtx, "", "")
	if liveRecKeyOK {
		var bestExact *models.Mock
		bestRank := 18
		hasTxMismatchExact := false
		liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
		idx.mu.Lock()
		cands := idx.exactByRecKey[liveRecKey]
		var multiUser, multiDB bool
		if len(cands) > 1 && (liveDB != "" || liveUser != "") {
			ea, cached := idx.exactAuthMulti[liveRecKey]
			if !cached {
				var firstUser, firstDB string
				for _, cm := range cands {
					rDB, rUser := mysqlRecordedDBAndUserWithConn(mockDb, cm, true)
					if rUser != "" {
						if firstUser == "" {
							firstUser = rUser
						} else if rUser != firstUser {
							ea.multiUser = true
						}
					}
					if rDB != "" {
						if firstDB == "" {
							firstDB = rDB
						} else if rDB != firstDB {
							ea.multiDB = true
						}
					}
					if ea.multiUser && ea.multiDB {
						break
					}
				}
				idx.exactAuthMulti[liveRecKey] = ea
			}
			multiUser, multiDB = ea.multiUser, ea.multiDB
		}
		if bound != nil {
			boundConn := bound.Spec.Metadata["connID"]
			for _, m := range cands {
				if m != nil && m.Spec.Metadata["connID"] != boundConn {
					idx.mu.Unlock()
					return mysqlFastPathResult{}
				}
			}
		}
		hasOffBoundExact := false
		for _, m := range cands {
			if idx.isConsumedLocked(m, refused) {
				continue
			}
			if bound != nil && !onBound(bound, m) {
				if !isAhead(m) && (req.Header.Type != comStmtExecute || executeParamsMatchExact(m, req, liveStatementParams)) {
					hasOffBoundExact = true
				}
				continue
			}
			if isAhead(m) {
				continue
			}
			if req.Header.Type == comStmtExecute && !executeParamsMatchExact(m, req, liveStatementParams) {
				continue
			}
			if !txAgrees(m) {
				hasTxMismatchExact = true
				continue
			}
			bgCheckSQL := liveStatement
			if req.Header.Type == comStmtExecute {
				bgCheckSQL = liveStmtQuery
			}
			if f, _, _ := mysqlOwnAuthRefusalDiffForCall(mockDb, m, decodeCtx, &req, bgCheckSQL); f != "" {
				continue
			}
			if mysqlForeignUserShadowLedgerApplies(mockDb, m, decodeCtx) && isMySQLForeignUserServed(mockDb, liveUser, m.Name) {
				continue
			}
			if mysqlNonTxWriteBlocksInTxOwn(ctx, mockDb, gate, decodeCtx, req, bgCheckSQL, liveStatementParams, m) {
				continue
			}
			r := mysqlOwnAuthRankWithMulti(mockDb, m, decodeCtx, multiUser, multiDB)
			if m.TestModeInfo.Concurrent {
				r += 9
			}
			if r == 0 {
				bestExact = m
				break
			}
			if r < bestRank {
				bestExact = m
				bestRank = r
			}
		}
		idx.mu.Unlock()
		if bestExact == nil && (hasTxMismatchExact || hasOffBoundExact) {
			// Tx-bound priority: an unused exact own recording (even with
			// different tx state or earlier than bound) still beats any
			// excused look-alike; defer to the full walk.
			return mysqlFastPathResult{}
		}
		// Step 1b: for a READ, if the only unused own exact match
		// belongs to ANOTHER known login or database and this live login/DB
		// already received an own answer from a DIFFERENT known login/DB (or from
		// Unknown when two known logins/DBs exist for this call), return the own
		// repeat BEFORE serving another login's recording.
		if bestExact != nil {
			if mysqlOwnAuthIsOtherKnown(mockDb, bestExact, decodeCtx) && !mysqlCommandIsWrite(req, decodeCtx) {
				if entry, seen := lookupMySQLLiveAnsweredEntry(ctx, mockDb, req, decodeCtx); seen && entry.resp != nil {
					candDB, _ := mysqlRecordedDBAndUserWithConn(mockDb, bestExact, false)
					diffDB := liveDB != "" && candDB != "" && candDB != liveDB && ((entry.recDB != "" && entry.recDB != candDB) || (entry.recDB == "" && multiDB))
					if diffDB {
						return mysqlFastPathResult{matched: true, repeatResp: entry.resp}
					}
				}
			}
			if !gate.allows(bestExact) || mysqlForeignUserShadowLedgerApplies(mockDb, bestExact, decodeCtx) {
				return mysqlFastPathResult{}
			}
			return mysqlFastPathResult{
				matched: true,
				exact:   true,
				mock:    bestExact,
				resp:    &bestExact.Spec.MySQLResponses[0],
			}
		}
	}

	// Step 2 (Door a-paired & Door b): O(1) live repeat / paired unused own twin.
	// When this statement shape has unused own noise-admitted recordings,
	// recordings (ReqBodyNoise / userBodyNoise), defer the spent-repeat answer
	// until after unused own noise-admitted recordings have been checked.
	writeRepeatRefused := false
	var deferredRepeatResp *mysql.Response
	if entry, seen := lookupMySQLLiveAnsweredEntry(ctx, mockDb, req, decodeCtx); seen && entry.resp != nil {
		if entry.hasRec {
			hasTxMismatchPaired := false
			hasOffBoundPaired := false
			idx.mu.Lock()
			raw := idx.exactByRecKey[entry.recKey]
			var unused []*models.Mock
			for _, m := range raw {
				if idx.isConsumedLocked(m, refused) || isAhead(m) {
					continue
				}
				if bound != nil {
					if m.Spec.Metadata["connID"] != bound.Spec.Metadata["connID"] {
						idx.mu.Unlock()
						return mysqlFastPathResult{}
					}
					if !onBound(bound, m) {
						hasOffBoundPaired = true
						continue
					}
				}
				if !txAgrees(m) {
					hasTxMismatchPaired = true
					continue
				}
				unused = append(unused, m)
			}
			idx.mu.Unlock()
			if len(unused) > 0 {
				if paired := findPairedUnusedOwnMock(mockDb, orderMySQLCandsByOwnAuth(mockDb, unused, decodeCtx), nil, entry); paired != nil {
					skipOutOfWinPaired := false
					if winStart, winEnd, hasWin := mysqlActiveRecordedWindow(mockDb); hasWin && !mysqlMockInRecordedWindow(paired, winStart, winEnd) {
						idx.mu.Lock()
						var bInWin *mysqlOwnShapeBucket
						switch req.Header.Type {
						case comQuery:
							if liveStatement != "" {
								bInWin = idx.queryByMasked[maskSQLLiterals(liveStatement)]
							}
						case comStmtExecute:
							if liveExec.identity != "" {
								bInWin = idx.execByStmt[foldKey(liveExec.identity)]
							}
						}
						if bInWin != nil {
							for _, bm := range bInWin.mocks {
								if bm == nil || idx.isConsumedLocked(bm, refused) || isAhead(bm) {
									continue
								}
								if mysqlMockInRecordedWindow(bm, winStart, winEnd) {
									skipOutOfWinPaired = true
									break
								}
							}
						}
						idx.mu.Unlock()
					}
					if !skipOutOfWinPaired {
						return mysqlFastPathResult{
							matched: true,
							exact:   true,
							mock:    paired,
							resp:    &paired.Spec.MySQLResponses[0],
						}
					}
				}
			}
			if hasTxMismatchPaired || hasOffBoundPaired {
				return mysqlFastPathResult{}
			}
		}
		if entry.moved {
			movedSQL := liveStatement
			if req.Header.Type == comStmtExecute {
				movedSQL = liveStmtQuery
			}
			if movedSQL != "" && mysqlReqHasClockDateOrTime(req, movedSQL) {
				var unusedBucket []*models.Mock
				deferWalk := false
				idx.mu.Lock()
				var bMoved *mysqlOwnShapeBucket
				switch req.Header.Type {
				case comQuery:
					if liveStatement != "" {
						bMoved = idx.queryByMasked[maskSQLLiterals(liveStatement)]
					}
				case comStmtExecute:
					if liveExec.identity != "" {
						bMoved = idx.execByStmt[foldKey(liveExec.identity)]
					}
				}
				if bMoved != nil {
					for _, bm := range bMoved.mocks {
						if bm == nil || idx.isConsumedLocked(bm, refused) || isAhead(bm) {
							continue
						}
						if bound != nil && (bm.Spec.Metadata["connID"] != bound.Spec.Metadata["connID"] || !onBound(bound, bm)) {
							deferWalk = true
							break
						}
						if !txAgrees(bm) {
							deferWalk = true
							break
						}
						unusedBucket = append(unusedBucket, bm)
					}
				}
				idx.mu.Unlock()
				if deferWalk {
					return mysqlFastPathResult{}
				}
				sameAuthUnused := make([]*models.Mock, 0, len(unusedBucket))
				for _, bm := range orderMySQLCandsByOwnAuth(mockDb, unusedBucket, decodeCtx) {
					if bm != nil && !mysqlOwnAuthIsOtherKnown(mockDb, bm, decodeCtx) {
						sameAuthUnused = append(sameAuthUnused, bm)
					}
				}
				if next := pickMySQLUnusedOwnMovedDateMock(ctx, mockDb, gate, sameAuthUnused, nil, movedSQL, req, !entry.movedPeriod); next != nil {
					return mysqlFastPathResult{
						matched: true,
						mock:    next,
						resp:    &next.Spec.MySQLResponses[0],
					}
				}
			}
		}
		bucketHasNoise := len(userBodyNoise) > 0 || len(gate.shapeNoise()) > 0 || (noiseEngine != nil && noiseEngine.StrictEnabled())
		if !bucketHasNoise {
			idx.mu.Lock()
			var bCheck *mysqlOwnShapeBucket
			switch req.Header.Type {
			case comQuery:
				if liveStatement != "" {
					bCheck = idx.queryByMasked[maskSQLLiterals(liveStatement)]
				}
			case comStmtExecute:
				if liveExec.identity != "" {
					bCheck = idx.execByStmt[foldKey(liveExec.identity)]
				}
			}
			if bCheck != nil && bCheck.hasReqBodyNoise {
				bucketHasNoise = true
			}
			idx.mu.Unlock()
		}
		if !mysqlCommandIsWrite(req, decodeCtx) {
			if bucketHasNoise {
				deferredRepeatResp = entry.resp
			} else {
				return mysqlFastPathResult{matched: true, repeatResp: entry.resp}
			}
		} else {
			writeRepeatRefused = true
		}
	}

	// Step 3 (Door c): if any session/startup mock exists for this statement,
	// let the regular walk check Door (c) ahead of Door (d).
	if sessionHasExactCandidate(keyReader, req, liveStatement, liveExec.identity, execParamKey, execFallbackKey) {
		return mysqlFastPathResult{}
	}

	// Step 4: O(1) amortized cursor lookup in the statement shape bucket,
	// stopping at the FIRST fit in recorded order across all 3 modes (no rules,
	// statement noise rules, and secret masking on).
	// Known-recorded-call guard: when an exact matching recording for req exists
	// anywhere in the staged set (used, unused, outside a test, or in another
	// test), the live value is known, never app-made.
	// - READ or WRITE not yet sent by this test: defer to the full walk so
	//   calendar clock-distance twins (moved dates/months/weeks/hours/LIKE/
	//   daily tables) still match while non-date known values stay protected.
	// - Repeated WRITE already sent by this test: keep writeRepeatRefused so
	//   same-day repeats are refused.
	if liveRecKeyOK && mysqlSetHasExactRecordedCall(mockDb, req, decodeCtx) {
		if !mysqlCommandIsWrite(req, decodeCtx) || !writeRepeatRefused {
			return mysqlFastPathResult{}
		}
		writeRepeatRefused = true
	}
	var bucket *mysqlOwnShapeBucket
	var sqlText string
	var leftOut []string
	var verdicts *map[*models.Mock]gateVerdict
	if req.Header.Type == comQuery {
		bucket = idx.queryByMasked[liveQueryState.maskedLiterals()]
		sqlText = liveQueryState.identity
		if sqlText == "" {
			sqlText = liveStatement
		}
		leftOut = literalsLeftOut
		verdicts = &gate.literalVerdicts
	} else {
		sqlText = liveStmtQuery
		bucket = idx.execByStmt[foldKey(liveExec.identity)]
		verdicts = &gate.driftVerdicts
	}
	if bucket == nil {
		// Reordered SQL column / WHERE fast-path: lazily index the distinct
		// statement templates in this test by canonical template so 2,000
		// reordered writes/queries hit O(1) amortized cursor lookup instead of
		// falling back to an O(N^2) full-pool walk.
		return tryMySQLOwnTestReorderedFastPath(
			ctx, logger, mockDb, idx, req, decodeCtx, gate, sqlText,
			writeRepeatRefused, isAhead, txAgrees, refused, bound,
		)
	}

	// If masked pairs exist in this test, remember so any masked candidate
	// falls back to known-pair / conflict-avoidance ranking.
	testKey, hasTestKey := activeMaskedPairTestKey(mockDb)
	maskedState := getMySQLMaskedPairState(mockDb)
	hasAnyMaskedPairs := hasTestKey && maskedState != nil && maskedState.hasAnyForTest(testKey)
	if hasAnyMaskedPairs && maskedState.hasAnyLiveValue(testKey, liveMaskedValuesForCheck(req, sqlText, liveStatementParams)) {
		return mysqlFastPathResult{}
	}

	// Lazy dynamicval options -- built once per call ONLY if needed.
	var baseOpts dynamicval.Options
	var attrNames []string
	baseOptsReady := false
	ensureBaseOpts := func() {
		if !baseOptsReady {
			baseOpts = newMySQLDynamicValBaseOpts(logger, mockDb)
			baseOpts.AppZone = mysqlAppZoneOf(ctx)
			attrNames = extractLiveAttrNames(req)
			baseOptsReady = true
		}
	}

	// Advance cursor past already-consumed mocks in amortized O(1).
	liveLongTextKeys := extractMySQLLongTextKeys(req, sqlText, liveStatementParams)
	liveDateSlots := countMySQLLiveDateSlots(req, sqlText, liveStatementParams)
	liveReqDateSlots := 0
	var livePlainDates []mysqlPlainDateKey
	if liveDateSlots > 0 {
		ensureBaseOpts()
		liveReqDateSlots = countMySQLLiveReqDateSlots(mockDb, req, sqlText, liveStatementParams, baseOpts)
		livePlainDates = extractLiveMySQLPlainDates(req, sqlText, liveStatementParams)
	} else if mysqlLongTextKeysHaveDate(liveLongTextKeys) {
		ensureBaseOpts()
	}
	var longTextCands []mysqlLongTextEntry
	var promotedDateCands []mysqlPlainDateEntry
	idx.mu.Lock()
	if bound != nil && !bucket.allOnConnLocked(bound.Spec.Metadata["connID"]) {
		idx.mu.Unlock()
		return mysqlFastPathResult{}
	}
	for bucket.cursor < len(bucket.mocks) && idx.isConsumedLocked(bucket.mocks[bucket.cursor], refused) {
		bucket.cursor++
	}
	startIdx := bucket.cursor
	if startIdx >= len(bucket.mocks) {
		idx.mu.Unlock()
		return mysqlFastPathResult{}
	}
	if len(liveLongTextKeys) > 0 {
		filteredLongKeys := liveLongTextKeys
		if baseOptsReady {
			filteredLongKeys = filterMySQLLongTextKeysForClock(liveLongTextKeys, bucket.mocks[startIdx:], baseOpts)
		}
		rawLong := bucket.longTextCandsLocked(filteredLongKeys)
		for _, e := range rawLong {
			if e.pos >= startIdx && !idx.isConsumedLocked(e.m, refused) {
				longTextCands = append(longTextCands, e)
			}
		}
	}
	if liveReqDateSlots > 0 && len(livePlainDates) > 0 && baseOptsReady && !baseOpts.IndexIncomplete {
		for _, e := range bucket.plainDateExactCandsLocked(livePlainDates, startIdx) {
			if !idx.isConsumedLocked(e.m, refused) {
				promotedDateCands = append(promotedDateCands, e)
			}
		}
	}
	fnames := bucket.fieldNamesLocked(sqlText)
	minAuthRank, bucketMultiUser, bucketMultiDB := bucket.authInfoLocked(mockDb, decodeCtx)
	sharedStrict := idx.strictEngine
	idx.mu.Unlock()

	if gate.driftEngine == nil && sharedStrict != nil {
		gate.driftEngine = sharedStrict
	}
	if gate.recJSONCache == nil && idx.recJSONCache != nil {
		gate.recJSONCache = idx.recJSONCache
	}

	var bestFallback *models.Mock
	var bestFallbackPin *dynamicval.ClockZonePin
	bestFallbackRank := 18
	bestFallbackMask := false
	bestFallbackNoiseRule := false
	bestFallbackPos := -1
	bestFallbackVerdict := dynamicval.VerdictDifferent
	bestFallbackUPath, bestFallbackUReason := "", ""
	bestFallbackCandRank := mysqlCandRank{unclear: 1 << 30}
	var spentMemo mysqlSpentClockWriteMemo
	isWriteCmd := sqlText != "" && !sqlIsReadOnly(sqlText)
	var cachedRCLookup mysqlRandomCodeLookup
	rcLookupBuilt := false
	ensureRCLookup := func() mysqlRandomCodeLookup {
		if !rcLookupBuilt {
			rcLookupBuilt = true
			if isWriteCmd {
				cachedRCLookup = newMySQLWriteRandomCodeLookup(mockDb, req, sqlText, bucket.mocks)
			}
		}
		return cachedRCLookup
	}

	nextMockAlsoFits := func(pos int, evalBase func(*models.Mock) bool) bool {
		idx.mu.Lock()
		var next *models.Mock
		for j := pos + 1; j < len(bucket.mocks); j++ {
			if !idx.isConsumedLocked(bucket.mocks[j], refused) && (bound == nil || onBound(bound, bucket.mocks[j])) {
				next = bucket.mocks[j]
				break
			}
		}
		idx.mu.Unlock()
		if next == nil || isAhead(next) || !txAgrees(next) {
			return false
		}
		return evalBase(next)
	}

	evalBucketMock := func(m *models.Mock, pos int, fromLongText bool) (mysqlFastPathResult, bool) {
		if isAhead(m) || !txAgrees(m) || (bound != nil && !onBound(bound, m)) {
			return mysqlFastPathResult{}, false
		}
		bgCheckSQL := liveStatement
		if req.Header.Type == comStmtExecute {
			bgCheckSQL = liveStmtQuery
		}
		if f, _, _ := mysqlOwnAuthRefusalDiffForCall(mockDb, m, decodeCtx, &req, bgCheckSQL); f != "" {
			return mysqlFastPathResult{}, false
		}
		if mysqlForeignUserShadowLedgerApplies(mockDb, m, decodeCtx) {
			return mysqlFastPathResult{}, false
		}
		if mysqlNonTxWriteBlocksInTxOwn(ctx, mockDb, gate, decodeCtx, req, bgCheckSQL, liveStatementParams, m) {
			return mysqlFastPathResult{}, false
		}
		if mysqlBgWordSkeletonBlocksOwnWrite(ctx, mockDb, gate, req, bgCheckSQL, liveStatementParams, decodeCtx, m) {
			return mysqlFastPathResult{}, false
		}
		if mysqlCommandIsWrite(req, decodeCtx) &&
			!mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
			return mysqlFastPathResult{}, false
		}

		// Auth rank check: if this mock has a worse auth rank than
		// the test's minimum, remember the best fallback and keep scanning for
		// a rank <= minAuthRank match in the bucket.
		authRank := mysqlOwnAuthRankWithMulti(mockDb, m, decodeCtx, bucketMultiUser, bucketMultiDB)
		if m.TestModeInfo.Concurrent {
			authRank += 9
		}
		if authRank > minAuthRank && bestFallbackVerdict == dynamicval.VerdictAppMinted && authRank >= bestFallbackRank {
			return mysqlFastPathResult{}, false
		}

		// Mode 1: Secret masking (mock.Noise) -- cached NoiseChecker per statement shape.
		// Known-pair live values were already routed to the full walk above; fresh
		// masked calls stay in O(1) Mode 1 here.
		if len(m.Noise) > 0 {
			idx.mu.Lock()
			nc := bucket.noiseCheckerLocked(m.Noise)
			idx.mu.Unlock()
			maskFit := false
			rejectedMask := false
			if req.Header.Type == comQuery {
				if qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); ok && qp != nil {
					fit, used := queryMaskedLiteralsFit(sqlStatementIdentity(qp.Query), sqlText, nc)
					if !fit {
						rejectedMask = true
					}
					maskFit = fit && used
				}
			} else {
				expQ := m.Spec.MySQLRequests[0].StoredQuery()
				ok, _, _, used, rej := matchStmtExecuteLiveWithMask(logger, m.Spec.MySQLRequests[0].PacketBundle, req.PacketBundle, expQ, liveExec, liveStatementParams, m.Name, nc, true, false)
				rejectedMask = rej
				maskFit = ok && used
			}
			// Never let Mode 2 (noise rules) or Mode 3 (dynamicval) serve an
			// empty live value for a masked secret slot.
			if rejectedMask {
				return mysqlFastPathResult{}, false
			}
			if maskFit && !writeRepeatRefused {
				gateOK := gate.allows(m)
				if gateOK && req.Header.Type == comQuery {
					gateOK = gate.allowsLiterals(m)
				}
				if gateOK {
					if authRank <= minAuthRank {
						return mysqlFastPathResult{
							matched:  true,
							usedMask: true,
							mock:     m,
							resp:     &m.Spec.MySQLResponses[0],
						}, true
					}
					bestFallback, bestFallbackRank, bestFallbackMask, bestFallbackNoiseRule = m, authRank, true, false
					bestFallbackPin = nil
					bestFallbackPos = pos
					bestFallbackVerdict = dynamicval.VerdictAppMinted
					return mysqlFastPathResult{}, false
				}
			}
		}

		// Mode 2: Noise rules (ReqBodyNoise, userBodyNoise, or strict noise engine).
		// Marks only decide whether a recording MAY fit; ranking runs as if no
		// field were marked (Mode 3 below). Compute noiseAllowed lazily so
		// normal marked writes avoid a redundant strict JSON diff when Mode 3
		// already matches via dynamicval.
		noiseChecked := false
		noiseAllowedVal := false
		checkNoiseAllowed := func() bool {
			if noiseChecked {
				return noiseAllowedVal
			}
			noiseChecked = true
			if len(m.Spec.ReqBodyNoise) > 0 || len(userBodyNoise) > 0 || len(gate.shapeNoise()) > 0 || (noiseEngine != nil && noiseEngine.StrictEnabled()) {
				if req.Header.Type == comQuery {
					noiseAllowedVal = gate.allowsLiterals(m) && gate.allows(m)
				} else {
					noiseAllowedVal = gate.allowsDrift(m)
				}
			}
			return noiseAllowedVal
		}
		if isMySQLLearnRound(ctx) {
			if checkNoiseAllowed() && !writeRepeatRefused {
				if authRank <= minAuthRank {
					return mysqlFastPathResult{
						matched: true,
						mock:    m,
						resp:    &m.Spec.MySQLResponses[0],
					}, true
				}
				bestFallback, bestFallbackRank, bestFallbackMask, bestFallbackNoiseRule = m, authRank, false, true
				bestFallbackPos = pos
				bestFallbackVerdict = dynamicval.VerdictAppMinted
				return mysqlFastPathResult{}, false
			}
			return mysqlFastPathResult{}, true
		}

		// Mode 3: Excused dynamic drift via dynamicval - stops at FIRST fit in recorded order.
		if hasAnyMaskedPairs && len(m.Noise) > 0 {
			return mysqlFastPathResult{}, true
		}
		if req.Header.Type == comQuery && len(m.Noise) > 0 {
			// Guard against matching an empty live literal to a masked slot.
			if qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); ok && qp != nil {
				idx.mu.Lock()
				nc := bucket.noiseCheckerLocked(m.Noise)
				idx.mu.Unlock()
				if fit, _ := queryMaskedLiteralsFit(sqlStatementIdentity(qp.Query), sqlText, nc); !fit {
					return mysqlFastPathResult{}, false
				}
			}
		}
		ensureBaseOpts()
		candOpts := baseOpts
		candOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
		if mysqlCandidateHasClockDistanceMismatch(mockDb, m, gate, sqlText, req, candOpts, isWriteCmd, writeRepeatRefused, false, &spentMemo) {
			return mysqlFastPathResult{}, false
		}
		if !isWriteCmd && mysqlReqHasClockDateOrTime(req, sqlText) && !mysqlCandidateHasStrictClockDistance(mockDb, m, sqlText, req, candOpts) {
			if !checkNoiseAllowed() {
				return mysqlFastPathResult{}, true
			}
		}
		if deferredRepeatResp != nil && !checkNoiseAllowed() {
			return mysqlFastPathResult{}, false
		}
		var tracker mysqlUnclearTracker
		rcLookup := ensureRCLookup()
		eval := newMySQLDynamicValVerdictEvaluatorWithRandomCode(ctx, candOpts, m, fnames, attrNames, &tracker, rcLookup)
		fit, v, uPath, uReason := gate.allowsExcusedDriftVerdict(ctx, m, verdicts, leftOut, true, true, &fnames, eval, &tracker)
		if !fit {
			if checkNoiseAllowed() {
				orderPos := pos
				if orderPos < 0 {
					orderPos = 1 << 29
				}
				noiseRank := mysqlBuildNoiseAdmittedRank(mockDb, req, m, sqlText, liveStatementParams, baseOpts, orderPos)
				if bestFallback == nil || authRank < bestFallbackRank ||
					(authRank == bestFallbackRank && noiseRank.betterThan(bestFallbackCandRank)) {
					bestFallback, bestFallbackRank, bestFallbackMask, bestFallbackNoiseRule = m, authRank, false, true
					bestFallbackPin = candOpts.ClockZonePin
					bestFallbackPos = pos
					bestFallbackVerdict = dynamicval.VerdictUnclear
					bestFallbackUPath, bestFallbackUReason = "", "noise_mark"
					bestFallbackCandRank = noiseRank
				}
			}
			return mysqlFastPathResult{}, false
		}
		measuredOnly := v == dynamicval.VerdictUnclear && tracker.onlyMeasured()
		if writeRepeatRefused && v != dynamicval.VerdictAppMinted && !measuredOnly && !checkNoiseAllowed() {
			return mysqlFastPathResult{}, false
		}
		orderPos := pos
		if orderPos < 0 {
			orderPos = 1 << 29
		}
		candRank := mysqlBuildCandRank(mockDb, req, m, sqlText, liveStatementParams, baseOpts, v, &tracker, orderPos, mysqlCallShouldComputeFieldOverlap(gate, bucket.hasReqBodyNoise))
		betterCand := bestFallback == nil ||
			authRank < bestFallbackRank ||
			(authRank == bestFallbackRank && candRank.betterThan(bestFallbackCandRank))
		allowPromotedEarly := !fromLongText || liveDateSlots == 0 || len(longTextCands) == 1
		unclearEarlyOK := false
		if v == dynamicval.VerdictUnclear && bestFallback == nil && allowPromotedEarly && pos >= 0 && !candRank.served &&
			!candRank.overlapScorable && candRank.knownReqDateEqual >= liveReqDateSlots {
			idx.mu.Lock()
			unclearEarlyOK = bucket.noLaterExactForDifferingSlotsLocked(req, sqlText, liveStatementParams, m, pos, startIdx, baseOpts, isWriteCmd)
			idx.mu.Unlock()
		}
		appEarlyOK := allowPromotedEarly && candRank.unclear == 0 && !candRank.served && candRank.knownReqDateEqual >= liveReqDateSlots &&
			(liveDateSlots == 0 || tracker.strictClockDates > 0 || tracker.sameMonthDates > 0 || len(bucket.mocks) > 32 || (liveReqDateSlots > 0 && candRank.knownReqDateEqual >= liveReqDateSlots)) &&
			(v == dynamicval.VerdictAppMinted || (liveDateSlots > 0 && (tracker.strictClockDates > 0 || tracker.sameMonthDates > 0)))
		if appEarlyOK && candRank.diffLeaves > 0 && pos >= 0 && mysqlRequestMayHaveJSON(req, sqlText) {
			idx.mu.Lock()
			appEarlyOK = bucket.noLaterExactForDifferingSlotsLocked(req, sqlText, liveStatementParams, m, pos, startIdx, baseOpts, isWriteCmd)
			idx.mu.Unlock()
		}
		canEarlyReturn := appEarlyOK ||
			unclearEarlyOK ||
			(baseOpts.IndexIncomplete && v != dynamicval.VerdictUnclear && len(longTextCands) == 0 && len(promotedDateCands) == 0)
		if authRank <= minAuthRank && canEarlyReturn && betterCand {
			shape := sqlLogShape(sqlText)
			if v == dynamicval.VerdictUnclear {
				noticeMySQLUnclearOnce(logger, mockDb, m.Name, uPath, uReason, shape)
			} else if writeRepeatRefused {
				noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
			} else if !hasMySQLDynamicNotice(mockDb, "lookalike:"+shape) && pos >= 0 {
				if nextMockAlsoFits(pos, func(nm *models.Mock) bool {
					probeOpts := baseOpts
					probeOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
					ne := newMySQLDynamicValVerdictEvaluator(ctx, probeOpts, nm, fnames, attrNames)
					nfit, nv, _, _ := gate.allowsExcusedDriftVerdict(ctx, nm, verdicts, leftOut, true, true, &fnames, ne, nil)
					return nfit && nv == dynamicval.VerdictAppMinted
				}) {
					noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
				}
			}
			baseOpts.ClockZonePin.CommitFrom(candOpts.ClockZonePin)
			return mysqlFastPathResult{
				matched: true,
				mock:    m,
				resp:    &m.Spec.MySQLResponses[0],
			}, true
		}
		if betterCand {
			bestFallback, bestFallbackRank, bestFallbackMask, bestFallbackNoiseRule = m, authRank, false, false
			bestFallbackPin = candOpts.ClockZonePin
			bestFallbackPos = pos
			bestFallbackVerdict, bestFallbackUPath, bestFallbackUReason = v, uPath, uReason
			bestFallbackCandRank = candRank
		}
		return mysqlFastPathResult{}, false
	}

	var triedPromoted map[*models.Mock]struct{}
	if len(promotedDateCands) > 0 {
		triedPromoted = make(map[*models.Mock]struct{}, len(promotedDateCands)+len(longTextCands))
		for _, e := range promotedDateCands {
			if ctx != nil && ctx.Err() != nil {
				return mysqlFastPathResult{}
			}
			if _, dup := triedPromoted[e.m]; dup {
				continue
			}
			triedPromoted[e.m] = struct{}{}
			if res, done := evalBucketMock(e.m, e.pos, false); done {
				return res
			}
		}
	}
	if len(longTextCands) > 0 {
		if triedPromoted == nil {
			triedPromoted = make(map[*models.Mock]struct{}, len(longTextCands))
		}
		for _, e := range longTextCands {
			if ctx != nil && ctx.Err() != nil {
				return mysqlFastPathResult{}
			}
			if _, dup := triedPromoted[e.m]; dup {
				continue
			}
			triedPromoted[e.m] = struct{}{}
			if res, done := evalBucketMock(e.m, e.pos, true); done {
				return res
			}
		}
	}

	evaluatedFallback := 0
	for pos := startIdx; pos < len(bucket.mocks); pos++ {
		if pos&0xff == 0 && ctx != nil && ctx.Err() != nil {
			return mysqlFastPathResult{}
		}
		idx.mu.Lock()
		m := bucket.mocks[pos]
		consumed := idx.isConsumedLocked(m, refused)
		idx.mu.Unlock()
		if consumed {
			continue
		}
		if triedPromoted != nil {
			if _, seen := triedPromoted[m]; seen {
				continue
			}
		}
		if evaluatedFallback >= maxUniqueFitCandidates {
			if bestFallback != nil || evaluatedFallback >= maxUniqueFitCandidates*8 {
				break
			}
		}
		evaluatedFallback++
		if res, done := evalBucketMock(m, pos, false); done {
			return res
		}
	}

	if bestFallback != nil {
		if !bestFallbackMask && !bestFallbackNoiseRule {
			shape := sqlLogShape(sqlText)
			if bestFallbackVerdict == dynamicval.VerdictUnclear {
				noticeMySQLUnclearOnce(logger, mockDb, bestFallback.Name, bestFallbackUPath, bestFallbackUReason, shape)
			} else if writeRepeatRefused {
				noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
			} else if !hasMySQLDynamicNotice(mockDb, "lookalike:"+shape) && bestFallbackPos >= 0 {
				if nextMockAlsoFits(bestFallbackPos, func(nm *models.Mock) bool {
					probeOpts := baseOpts
					probeOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
					ne := newMySQLDynamicValVerdictEvaluator(ctx, probeOpts, nm, fnames, attrNames)
					nfit, nv, _, _ := gate.allowsExcusedDriftVerdict(ctx, nm, verdicts, leftOut, true, true, &fnames, ne, nil)
					return nfit && nv == dynamicval.VerdictAppMinted
				}) {
					noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
				}
			}
		}
		if bestFallbackPin != nil {
			baseOpts.ClockZonePin.CommitFrom(bestFallbackPin)
		}
		return mysqlFastPathResult{
			matched:  true,
			usedMask: bestFallbackMask,
			mock:     bestFallback,
			resp:     &bestFallback.Spec.MySQLResponses[0],
		}
	}
	if deferredRepeatResp != nil {
		return mysqlFastPathResult{matched: true, repeatResp: deferredRepeatResp}
	}
	return mysqlFastPathResult{}
}

func tryMySQLOwnTestReorderedFastPath(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	idx *mysqlOwnTestIndex,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	gate *strictGate,
	sqlText string,
	writeRepeatRefused bool,
	isAhead func(*models.Mock) bool,
	txAgrees func(*models.Mock) bool,
	refused map[*models.Mock]struct{},
	bound *models.Mock,
) mysqlFastPathResult {
	if sqlText == "" || req.Header == nil || isMySQLLearnRound(ctx) {
		return mysqlFastPathResult{}
	}
	liveCanon, ok := canonicalizeReorderedWriteSQL(sqlText)
	if !ok || liveCanon.canonTemplate == "" {
		return mysqlFastPathResult{}
	}

	isExec := req.Header.Type == comStmtExecute
	var actExec *mysql.StmtExecutePacket
	var actQuery *mysql.QueryPacket
	var liveExactKey string
	var hasLiveExactKey bool
	if isExec {
		actExec, _ = req.Message.(*mysql.StmtExecutePacket)
		liveExactKey, hasLiveExactKey = reorderedExecExactIndexKey(liveCanon, actExec)
	} else if req.Header.Type == comQuery {
		actQuery, _ = req.Message.(*mysql.QueryPacket)
		liveExactKey, hasLiveExactKey = reorderedQueryExactIndexKey(liveCanon, actQuery)
	}

	idx.mu.Lock()
	var buckets []*mysqlOwnShapeBucket
	var exactCands []*models.Mock
	if isExec {
		if !idx.reorderedExecBuilt {
			idx.reorderedExecBuilt = true
			if len(idx.execByStmt) > 0 {
				idx.reorderedExecByCanon = make(map[string][]*mysqlOwnShapeBucket, len(idx.execByStmt))
				idx.reorderedExecExact = make(map[string][]*models.Mock, idx.totalOwn)
				for _, b := range idx.execByStmt {
					if len(b.mocks) == 0 || len(b.mocks[0].Spec.MySQLRequests) == 0 {
						continue
					}
					if recQ := b.mocks[0].Spec.MySQLRequests[0].StoredQuery(); recQ != "" {
						if rc, rcOK := canonicalizeReorderedWriteSQL(sqlStatementIdentity(recQ)); rcOK && rc.canonSQL != "" {
							idx.reorderedExecByCanon[rc.canonSQL] = append(idx.reorderedExecByCanon[rc.canonSQL], b)
							for _, m := range b.mocks {
								if m == nil || len(m.Spec.MySQLRequests) == 0 {
									continue
								}
								if ep, isEP := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket); isEP && ep != nil {
									if ek, ekOK := reorderedExecExactIndexKey(rc, ep); ekOK {
										idx.reorderedExecExact[ek] = append(idx.reorderedExecExact[ek], m)
									}
								}
							}
						}
					}
				}
			}
		}
		buckets = idx.reorderedExecByCanon[liveCanon.canonSQL]
		if hasLiveExactKey {
			exactCands = idx.reorderedExecExact[liveExactKey]
		}
	} else {
		if !idx.reorderedQueryBuilt {
			idx.reorderedQueryBuilt = true
			if len(idx.queryByMasked) > 0 {
				idx.reorderedQueryByCanon = make(map[string][]*mysqlOwnShapeBucket, len(idx.queryByMasked))
				idx.reorderedQueryExact = make(map[string][]*models.Mock, idx.totalOwn)
				for _, b := range idx.queryByMasked {
					if len(b.mocks) == 0 || len(b.mocks[0].Spec.MySQLRequests) == 0 {
						continue
					}
					if qp0, qOK := b.mocks[0].Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); qOK && qp0 != nil {
						if rc0, rcOK := canonicalizeReorderedWriteSQL(sqlStatementIdentity(qp0.Query)); rcOK && rc0.canonTemplate != "" {
							idx.reorderedQueryByCanon[rc0.canonTemplate] = append(idx.reorderedQueryByCanon[rc0.canonTemplate], b)
							for _, m := range b.mocks {
								if m == nil || len(m.Spec.MySQLRequests) == 0 {
									continue
								}
								if qp, isQP := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); isQP && qp != nil && qp.Query != "" {
									if rc, mOK := canonicalizeReorderedWriteSQL(sqlStatementIdentity(qp.Query)); mOK && rc.canonTemplate == rc0.canonTemplate {
										if ek, ekOK := reorderedQueryExactIndexKey(rc, qp); ekOK {
											idx.reorderedQueryExact[ek] = append(idx.reorderedQueryExact[ek], m)
										}
									}
								}
							}
						}
					}
				}
			}
		}
		buckets = idx.reorderedQueryByCanon[liveCanon.canonTemplate]
		if hasLiveExactKey {
			exactCands = idx.reorderedQueryExact[liveExactKey]
		}
	}
	if len(buckets) != 1 {
		idx.mu.Unlock()
		return mysqlFastPathResult{}
	}
	b := buckets[0]
	if bound != nil && !b.allOnConnLocked(bound.Spec.Metadata["connID"]) {
		idx.mu.Unlock()
		return mysqlFastPathResult{}
	}
	_, bMultiUser, bMultiDB := b.authInfoLocked(mockDb, decodeCtx)
	if bMultiUser || bMultiDB {
		idx.mu.Unlock()
		return mysqlFastPathResult{}
	}

	// Step 0: O(1) exact reordered match across the entire bucket (even behind
	// >64 UNCLEAR recordings) before the 64-cand first-fit loop. When the
	// replay clock moved and the live call carries a date/time value, check
	// earlier unused bucket entries before exactHit for a calendar clock-
	// distance twin so moved dates/months/weeks never swap periods.
	if len(exactCands) > 0 {
		var exactHit *models.Mock
		hasBlockedExact := false
		for _, m := range exactCands {
			if idx.isConsumedLocked(m, refused) || isAhead(m) {
				continue
			}
			if !sqlIsReadOnly(sqlText) && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
				continue
			}
			if !reorderedMockMatchesExact(m, gate, req.Header.Type, sqlText, liveCanon, actQuery, actExec) {
				continue
			}
			if !txAgrees(m) || (bound != nil && !onBound(bound, m)) {
				hasBlockedExact = true
				continue
			}
			exactHit = m
			break
		}
		if exactHit != nil && len(exactHit.Spec.MySQLResponses) > 0 {
			var earlier []*models.Mock
			appNow := integrations.AppClockNow(mockDb, time.Now())
			clockDiff := appNow.Sub(exactHit.Spec.ReqTimestampMock)
			if clockDiff < 0 {
				clockDiff = -clockDiff
			}
			clockMoved := exactHit.Spec.ReqTimestampMock.IsZero() || clockDiff > 10*time.Second
			exactServed := isMySQLMockServedInReplay(mockDb, exactHit.Name)
			if clockMoved && reorderedLiveMayHaveClockDate(req.Header.Type, liveCanon, actQuery, actExec) {
				for pos := b.cursor; pos < len(b.mocks); pos++ {
					m := b.mocks[pos]
					if m == exactHit {
						if !exactServed {
							break
						}
						continue
					}
					if idx.isConsumedLocked(m, refused) {
						continue
					}
					earlier = append(earlier, m)
				}
			}
			idx.mu.Unlock()
			if len(earlier) > 0 {
				baseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
				baseOpts.AppZone = mysqlAppZoneOf(ctx)
				for _, m := range earlier {
					if isAhead(m) || !txAgrees(m) || (bound != nil && !onBound(bound, m)) {
						continue
					}
					if !sqlIsReadOnly(sqlText) && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
						continue
					}
					if isMySQLMockServedInReplay(mockDb, m.Name) {
						continue
					}
					if len(m.Spec.MySQLResponses) > 0 {
						candOpts := baseOpts
						candOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
						if matched, clockShifted := reorderedMockMatchesExactOrClockDetail(mockDb, m, gate, req.Header.Type, sqlText, liveCanon, actQuery, actExec, candOpts, true); matched && clockShifted {
							if !isProbeMockDb(mockDb) {
								baseOpts.ClockZonePin.CommitFrom(candOpts.ClockZonePin)
							}
							return mysqlFastPathResult{
								matched: true,
								exact:   true,
								mock:    m,
								resp:    &m.Spec.MySQLResponses[0],
							}
						}
					}
				}
			}
			return mysqlFastPathResult{
				matched: true,
				exact:   true,
				mock:    exactHit,
				resp:    &exactHit.Spec.MySQLResponses[0],
			}
		}
		if hasBlockedExact {
			idx.mu.Unlock()
			return mysqlFastPathResult{}
		}
	}
	for b.cursor < len(b.mocks) && idx.isConsumedLocked(b.mocks[b.cursor], refused) {
		b.cursor++
	}
	const maxFastReorderedBatch = 64
	cands := make([]*models.Mock, 0, min(len(b.mocks)-b.cursor, maxFastReorderedBatch))
	hasMoreReordered := false
	for pos := b.cursor; pos < len(b.mocks); pos++ {
		m := b.mocks[pos]
		if idx.isConsumedLocked(m, refused) {
			continue
		}
		if len(cands) >= maxFastReorderedBatch {
			hasMoreReordered = true
			break
		}
		cands = append(cands, m)
	}
	idx.mu.Unlock()

	if len(cands) == 0 {
		return mysqlFastPathResult{}
	}
	eligible := cands[:0]
	for _, m := range cands {
		if isAhead(m) || !txAgrees(m) || (bound != nil && !onBound(bound, m)) {
			continue
		}
		eligible = append(eligible, m)
	}
	if len(eligible) == 0 {
		return mysqlFastPathResult{}
	}

	reordBaseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
	reordBaseOpts.AppZone = mysqlAppZoneOf(ctx)
	canStopUnclear := func(m *models.Mock) bool {
		idx.mu.Lock()
		defer idx.mu.Unlock()
		return b.noLaterExactReorderedLocked(req, liveCanon, m, reordBaseOpts)
	}
	pick := pickReorderedMySQLWriteMockWithStop(ctx, logger, mockDb, gate, eligible, nil, sqlText, req, writeRepeatRefused, true, canStopUnclear)
	if pick.mock == nil || len(pick.mock.Spec.MySQLResponses) == 0 {
		return mysqlFastPathResult{}
	}
	if pick.verdict == dynamicval.VerdictUnclear && hasMoreReordered && !reordBaseOpts.IndexIncomplete && !canStopUnclear(pick.mock) {
		return mysqlFastPathResult{}
	}
	if pick.clockZonePin != nil && !isProbeMockDb(mockDb) {
		reordBaseOpts.ClockZonePin.CommitFrom(pick.clockZonePin)
	}
	usedMask := pick.masked
	shape := sqlLogShape(sqlText)
	if pick.verdict == dynamicval.VerdictUnclear {
		noticeMySQLUnclearOnce(logger, mockDb, pick.mock.Name, pick.unclearPath, pick.unclearReason, shape)
	} else if !usedMask && pick.lookAlike {
		noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
	}
	return mysqlFastPathResult{
		matched:  true,
		usedMask: usedMask,
		mock:     pick.mock,
		resp:     &pick.mock.Spec.MySQLResponses[0],
	}
}

type mysqlSetExactReadsSlot struct{}

type mysqlSetExactReadsState struct {
	mu                  sync.Mutex
	inFlight            chan struct{}
	inFlightKey         uint64
	built               bool
	builtKey            uint64
	keys                map[[32]byte]struct{}
	dbKeys              map[[32]byte]struct{}
	unknownDBKeys       map[[32]byte]struct{}
	noTestKeys          map[[32]byte]struct{}
	noTestDBKeys        map[[32]byte]struct{}
	noTestUnknownDBKeys map[[32]byte]struct{}
	shapeNoise          map[mysqlWriteShapeKey]map[string][]string
	scopedNoiseEntries  map[mysqlWriteShapeKey][]mysqlScopedNoiseEntry
}

func mysqlKnownSetKey(db integrations.MockMemDb) (uint64, bool) {
	if gen, ok := integrations.RecordedSetGenOf(db); ok && gen != 0 {
		return gen, true
	}
	if ep, ok := integrations.StagingEpochOf(db); ok && ep != 0 {
		return ep, true
	}
	return integrations.StagingGenerationOf(db, "")
}

func unwrapMySQLRootMockDb(db integrations.MockMemDb) integrations.MockMemDb {
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		u, ok := cur.(interface {
			RootMockMemDb() integrations.MockMemDb
		})
		if !ok {
			break
		}
		next := u.RootMockMemDb()
		if next == nil || next == cur {
			break
		}
		cur = next
	}
	return cur
}

// unwrapMySQLViewMockDb unwraps round-holding scopes (such as *heldScope)
// while stopping at any per-connection or per-worker view (such as
// *scopedMockDb) whose OutsidePoolRevision is a non-kept per-view generation,
// so sibling WorkerViewForTest views on one MockManager stay isolated.
func unwrapMySQLViewMockDb(db integrations.MockMemDb) integrations.MockMemDb {
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		if rev, ok := integrations.OutsidePoolRevision(cur, models.MySQL); ok && rev != 0 && !integrations.KeptGeneration(rev) {
			return cur
		}
		u, ok := cur.(interface {
			RootMockMemDb() integrations.MockMemDb
		})
		if !ok {
			break
		}
		next := u.RootMockMemDb()
		if next == nil || next == cur {
			break
		}
		cur = next
	}
	return cur
}

func (s *mysqlSetExactReadsState) invalidateIfStale(db integrations.MockMemDb) bool {
	cur, ok := mysqlKnownSetKey(db)
	s.mu.Lock()
	if !s.built {
		s.mu.Unlock()
		return true
	}
	if !ok || cur == 0 || !integrations.KeptGeneration(cur) || cur != s.builtKey {
		s.built = false
		s.builtKey = 0
		s.keys = nil
		s.dbKeys = nil
		s.unknownDBKeys = nil
		s.noTestKeys = nil
		s.noTestDBKeys = nil
		s.noTestUnknownDBKeys = nil
		s.shapeNoise = nil
		s.scopedNoiseEntries = nil
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()
	return false
}

func (s *mysqlSetExactReadsState) armWhenRestaged(db integrations.MockMemDb) {
	target := unwrapMySQLRootMockDb(db)
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(target, mysqlSetExactReadsSlot{}, func() {
		if !s.invalidateIfStale(target) && !inArm.Load() {
			s.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	s.invalidateIfStale(target)
}

func mysqlRequestBundleShapeKey(rq *mysql.PacketBundle) (mysqlWriteShapeKey, bool) {
	if rq == nil || rq.Header == nil {
		return mysqlWriteShapeKey{}, false
	}
	switch rq.Header.Type {
	case comQuery:
		qp, ok := rq.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || qp.Query == "" {
			return mysqlWriteShapeKey{}, false
		}
		id := sqlStatementIdentity(qp.Query)
		if id == "" {
			return mysqlWriteShapeKey{}, false
		}
		return mysqlWriteShapeKey{reqType: comQuery, shape: maskSQLLiterals(id)}, true
	case comStmtExecute:
		recQ := rq.StoredQuery()
		if recQ == "" {
			return mysqlWriteShapeKey{}, false
		}
		id := sqlStatementIdentity(recQ)
		if id == "" {
			return mysqlWriteShapeKey{}, false
		}
		return mysqlWriteShapeKey{reqType: comStmtExecute, shape: foldKey(id)}, true
	default:
		return mysqlWriteShapeKey{}, false
	}
}

// mysqlMockBelongsToNoTestSetWide reports whether m belongs to NO recorded test
// in the staged set. If m's timestamp falls inside any seeded test window, it
// belongs to that test even when exposed via a worker/pool tier in tests.
func mysqlMockBelongsToNoTestSetWide(mockDb integrations.MockMemDb, m *models.Mock) bool {
	if mockDb == nil || m == nil {
		return false
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	if tw, ok := rootDb.(integrations.TestWindows); ok && tw != nil {
		if !m.Spec.ReqTimestampMock.IsZero() {
			if inside, known := tw.InRecordedTestWindow(m.Spec.ReqTimestampMock); known {
				return !inside
			}
		} else if !m.Spec.ResTimestampMock.IsZero() {
			if inside, known := tw.InRecordedTestWindow(m.Spec.ResTimestampMock); known {
				return !inside
			}
		}
	}
	return !mysqlOutsideWriteBelongsToAnyTestSetWide(rootDb, m)
}

type mysqlSetExactLookup struct {
	keys                map[[32]byte]struct{}
	dbKeys              map[[32]byte]struct{}
	unknownDBKeys       map[[32]byte]struct{}
	noTestKeys          map[[32]byte]struct{}
	noTestDBKeys        map[[32]byte]struct{}
	noTestUnknownDBKeys map[[32]byte]struct{}
	shapeNoise          map[mysqlWriteShapeKey]map[string][]string
	scopedNoiseEntries  map[mysqlWriteShapeKey][]mysqlScopedNoiseEntry
}

func loadMySQLSetExactLookup(mockDb integrations.MockMemDb) mysqlSetExactLookup {
	if mockDb == nil {
		return mysqlSetExactLookup{}
	}
	v, kept := integrations.Keep(mockDb, mysqlSetExactReadsSlot{}, func() any {
		return &mysqlSetExactReadsState{}
	})
	var st *mysqlSetExactReadsState
	if kept {
		st, _ = v.(*mysqlSetExactReadsState)
	}

	curKey, curOK := mysqlKnownSetKey(mockDb)
	var flightCh chan struct{}
	if st != nil {
		for {
			st.mu.Lock()
			if st.built && curOK && curKey != 0 && curKey == st.builtKey && integrations.KeptGeneration(curKey) {
				out := mysqlSetExactLookup{
					keys:                st.keys,
					dbKeys:              st.dbKeys,
					unknownDBKeys:       st.unknownDBKeys,
					noTestKeys:          st.noTestKeys,
					noTestDBKeys:        st.noTestDBKeys,
					noTestUnknownDBKeys: st.noTestUnknownDBKeys,
					shapeNoise:          st.shapeNoise,
					scopedNoiseEntries:  st.scopedNoiseEntries,
				}
				st.mu.Unlock()
				return out
			}
			if curOK && curKey != 0 && integrations.KeptGeneration(curKey) {
				if st.inFlight != nil && st.inFlightKey == curKey {
					wait := st.inFlight
					st.mu.Unlock()
					<-wait
					curKey, curOK = mysqlKnownSetKey(mockDb)
					continue
				}
				flightCh = make(chan struct{})
				st.inFlight = flightCh
				st.inFlightKey = curKey
			}
			st.mu.Unlock()
			break
		}
		if flightCh != nil {
			defer func() {
				st.mu.Lock()
				if st.inFlight == flightCh {
					st.inFlight = nil
					st.inFlightKey = 0
				}
				st.mu.Unlock()
				close(flightCh)
			}()
		}
	}

	keys := make(map[[32]byte]struct{}, 64)
	var dbKeys map[[32]byte]struct{}
	var unknownDBKeys map[[32]byte]struct{}
	var noTestKeys map[[32]byte]struct{}
	var noTestDBKeys map[[32]byte]struct{}
	var noTestUnknownDBKeys map[[32]byte]struct{}
	var shapeNoise map[mysqlWriteShapeKey]map[string][]string
	var scopedNoiseEntries map[mysqlWriteShapeKey][]mysqlScopedNoiseEntry
	seenMock := make(map[*models.Mock]struct{}, 64)
	addMock := func(m *models.Mock) {
		if m == nil || m.Kind != models.MySQL {
			return
		}
		if _, dup := seenMock[m]; dup {
			return
		}
		seenMock[m] = struct{}{}
		if !mysqlMockAllRecordedParamsNull(m) {
			if rk, rOK := mysqlRecordedCallKey(m); rOK {
				keys[rk] = struct{}{}
				noTest := mysqlMockBelongsToNoTestSetWide(mockDb, m)
				if noTest {
					if noTestKeys == nil {
						noTestKeys = make(map[[32]byte]struct{}, 16)
					}
					noTestKeys[rk] = struct{}{}
				}
				recDB, _ := mysqlRecordedDBAndUserWithConn(mockDb, m, false)
				recDB = strings.ToLower(strings.TrimSpace(recDB))
				if recDB != "" {
					if rkd, dOK := mysqlCommandKey(m.Spec.MySQLRequests[0], nil, recDB, ""); dOK {
						if dbKeys == nil {
							dbKeys = make(map[[32]byte]struct{}, 64)
						}
						dbKeys[rkd] = struct{}{}
						if noTest {
							if noTestDBKeys == nil {
								noTestDBKeys = make(map[[32]byte]struct{}, 16)
							}
							noTestDBKeys[rkd] = struct{}{}
						}
					}
				} else {
					if unknownDBKeys == nil {
						unknownDBKeys = make(map[[32]byte]struct{}, 16)
					}
					unknownDBKeys[rk] = struct{}{}
					if noTest {
						if noTestUnknownDBKeys == nil {
							noTestUnknownDBKeys = make(map[[32]byte]struct{}, 8)
						}
						noTestUnknownDBKeys[rk] = struct{}{}
					}
				}
			}
		}
		if len(m.Spec.ReqBodyNoise) > 0 && len(m.Spec.MySQLRequests) > 0 {
			at := models.PlaceOf(m)
			lt := m.TestModeInfo.Lifetime
			for j := range m.Spec.MySQLRequests {
				rq := &m.Spec.MySQLRequests[j].PacketBundle
				key, kOK := mysqlRequestBundleShapeKey(rq)
				if !kOK {
					continue
				}
				if shapeNoise == nil {
					shapeNoise = make(map[mysqlWriteShapeKey]map[string][]string, 4)
				}
				dst := shapeNoise[key]
				if dst == nil {
					dst = make(map[string][]string, len(m.Spec.ReqBodyNoise))
					shapeNoise[key] = dst
				}
				mergeMySQLReqBodyNoise(dst, m.Spec.ReqBodyNoise)
				if scopedNoiseEntries == nil {
					scopedNoiseEntries = make(map[mysqlWriteShapeKey][]mysqlScopedNoiseEntry, 4)
				}
				noiseCopy := make(map[string][]string, len(m.Spec.ReqBodyNoise))
				mergeMySQLReqBodyNoise(noiseCopy, m.Spec.ReqBodyNoise)
				scopedNoiseEntries[key] = append(scopedNoiseEntries[key], mysqlScopedNoiseEntry{
					at:       at,
					lifetime: lt,
					noise:    noiseCopy,
				})
			}
		}
	}
	loadErr := false
	visitedRange := false
	var seenRangeNames map[string]struct{}
	whole, rangeErr := integrations.RangeRecordedSetRequestsOnly(mockDb, models.MySQL, func(name string, load func() (*models.Mock, error)) bool {
		visitedRange = true
		m, err := load()
		if err != nil {
			loadErr = true
			return true
		}
		if m != nil {
			if name != "" {
				if seenRangeNames == nil {
					seenRangeNames = make(map[string]struct{}, 16)
				}
				seenRangeNames[name] = struct{}{}
			}
			addMock(m)
		}
		return true
	})
	if !visitedRange || (rangeErr == nil && !whole) {
		_, allErr := integrations.RangeAllRecordedSetRequestsOnly(mockDb, func(name string, load func() (*models.Mock, error)) bool {
			if name != "" && seenRangeNames != nil {
				if _, already := seenRangeNames[name]; already {
					return true
				}
			}
			m, err := load()
			if err != nil {
				loadErr = true
				return true
			}
			if m != nil && m.Kind == models.MySQL {
				addMock(m)
			}
			return true
		})
		if rangeErr == nil {
			rangeErr = allErr
		}
	}
	if sr, ok := mockDb.(integrations.StagedReader); ok {
		for _, m := range sr.StagedMocks() {
			addMock(m)
		}
	}
	if cr, ok := mockDb.(integrations.ExactConsumedReader); ok {
		for _, m := range cr.ConsumedTestMocks() {
			addMock(m)
		}
	}
	if list, err := mockDb.GetPerTestMocksInWindow(); err == nil {
		for _, m := range list {
			addMock(m)
		}
	}
	if list, err := mockDb.GetStartupMocks(); err == nil {
		for _, m := range list {
			addMock(m)
		}
	}
	if ssr, ok := mockDb.(interface {
		GetSessionScopedMocks() ([]*models.Mock, error)
	}); ok {
		if list, err := ssr.GetSessionScopedMocks(); err == nil {
			for _, m := range list {
				addMock(m)
			}
		}
	}

	out := mysqlSetExactLookup{
		keys:                keys,
		dbKeys:              dbKeys,
		unknownDBKeys:       unknownDBKeys,
		noTestKeys:          noTestKeys,
		noTestDBKeys:        noTestDBKeys,
		noTestUnknownDBKeys: noTestUnknownDBKeys,
		shapeNoise:          shapeNoise,
		scopedNoiseEntries:  scopedNoiseEntries,
	}
	if st != nil {
		afterKey, afterOK := mysqlKnownSetKey(mockDb)
		shouldArm := false
		if rangeErr == nil && !loadErr && curOK && afterOK && curKey != 0 && afterKey == curKey && integrations.KeptGeneration(curKey) {
			st.mu.Lock()
			if !st.built || st.builtKey != curKey {
				st.keys = keys
				st.dbKeys = dbKeys
				st.unknownDBKeys = unknownDBKeys
				st.noTestKeys = noTestKeys
				st.noTestDBKeys = noTestDBKeys
				st.noTestUnknownDBKeys = noTestUnknownDBKeys
				st.shapeNoise = shapeNoise
				st.scopedNoiseEntries = scopedNoiseEntries
				st.builtKey = curKey
				st.built = true
				shouldArm = true
			} else {
				out = mysqlSetExactLookup{
					keys:                st.keys,
					dbKeys:              st.dbKeys,
					unknownDBKeys:       st.unknownDBKeys,
					noTestKeys:          st.noTestKeys,
					noTestDBKeys:        st.noTestDBKeys,
					noTestUnknownDBKeys: st.noTestUnknownDBKeys,
					shapeNoise:          st.shapeNoise,
					scopedNoiseEntries:  st.scopedNoiseEntries,
				}
			}
			st.mu.Unlock()
		}
		if shouldArm {
			st.armWhenRestaged(mockDb)
		}
	}
	return out
}

const maxMySQLExecExactCacheStmts = 1024

type mysqlExecExactStmtSlot struct{}

type mysqlExecExactStmtEntry struct {
	keys                map[[32]byte]struct{}
	dbKeys              map[[32]byte]struct{}
	unknownDBKeys       map[[32]byte]struct{}
	noTestKeys          map[[32]byte]struct{}
	noTestDBKeys        map[[32]byte]struct{}
	noTestUnknownDBKeys map[[32]byte]struct{}
}

type mysqlExecExactStmtCache struct {
	mu          sync.Mutex
	armed       bool
	builtKey    uint64
	byStmt      map[string]*mysqlExecExactStmtEntry
	inFlightKey uint64
	inFlight    map[string]chan struct{}
}

func lookupOrBuildMySQLExecExactStmtEntry(
	mockDb integrations.MockMemDb,
	stmtKey string,
	reqKeys []string,
) (*mysqlExecExactStmtEntry, bool) {
	if mockDb == nil || stmtKey == "" || len(reqKeys) == 0 {
		return nil, false
	}
	setKey, hasSet := mysqlKnownSetKey(mockDb)
	cacheable := hasSet && setKey != 0 && integrations.KeptGeneration(setKey)
	var st *mysqlExecExactStmtCache
	var flightCh chan struct{}
	if cacheable {
		if v, kept := integrations.Keep(mockDb, mysqlExecExactStmtSlot{}, func() any {
			return &mysqlExecExactStmtCache{}
		}); kept {
			st, _ = v.(*mysqlExecExactStmtCache)
			if st != nil {
				for {
					st.mu.Lock()
					if st.builtKey == setKey && st.byStmt != nil {
						if e, hit := st.byStmt[stmtKey]; hit {
							st.mu.Unlock()
							return e, true
						}
					}
					if st.inFlightKey != setKey {
						st.inFlightKey = setKey
						st.inFlight = make(map[string]chan struct{}, 8)
					}
					if wait, busy := st.inFlight[stmtKey]; busy {
						st.mu.Unlock()
						<-wait
						setKey, hasSet = mysqlKnownSetKey(mockDb)
						cacheable = hasSet && setKey != 0 && integrations.KeptGeneration(setKey)
						if !cacheable {
							break
						}
						continue
					}
					flightCh = make(chan struct{})
					st.inFlight[stmtKey] = flightCh
					st.mu.Unlock()
					break
				}
				if flightCh != nil {
					defer func() {
						st.mu.Lock()
						if st.inFlight != nil && st.inFlight[stmtKey] == flightCh {
							delete(st.inFlight, stmtKey)
						}
						st.mu.Unlock()
						close(flightCh)
					}()
				}
			}
		}
	}

	entry := &mysqlExecExactStmtEntry{
		keys:                make(map[[32]byte]struct{}, 8),
		dbKeys:              make(map[[32]byte]struct{}, 8),
		unknownDBKeys:       make(map[[32]byte]struct{}, 4),
		noTestKeys:          make(map[[32]byte]struct{}, 4),
		noTestDBKeys:        make(map[[32]byte]struct{}, 4),
		noTestUnknownDBKeys: make(map[[32]byte]struct{}, 4),
	}
	loadErr := false
	usedIdx, keyErr := integrations.RangeRecordedSetByKeys(mockDb, models.MySQL, reqKeys, func(_ string, load func() (*models.Mock, error)) bool {
		m, lerr := load()
		if lerr != nil {
			loadErr = true
			return true
		}
		if m == nil || m.Kind != models.MySQL || mysqlMockAllRecordedParamsNull(m) {
			return true
		}
		rk, rOK := mysqlRecordedCallKey(m)
		if !rOK {
			return true
		}
		isNoTest := mysqlMockBelongsToNoTestSetWide(mockDb, m)
		entry.keys[rk] = struct{}{}
		if isNoTest {
			entry.noTestKeys[rk] = struct{}{}
		}
		recDB, _ := mysqlRecordedDBAndUserWithConn(mockDb, m, false)
		recDB = strings.ToLower(strings.TrimSpace(recDB))
		if recDB != "" {
			if rkd, ok2 := mysqlCommandKey(m.Spec.MySQLRequests[0], nil, recDB, ""); ok2 {
				entry.dbKeys[rkd] = struct{}{}
				if isNoTest {
					entry.noTestDBKeys[rkd] = struct{}{}
				}
			}
		} else {
			entry.unknownDBKeys[rk] = struct{}{}
			if isNoTest {
				entry.noTestUnknownDBKeys[rk] = struct{}{}
			}
		}
		return true
	})
	if !usedIdx || keyErr != nil {
		return nil, false
	}
	if st != nil && cacheable && !loadErr {
		if afterKey, afterOK := mysqlKnownSetKey(mockDb); afterOK && afterKey == setKey {
			shouldArm := false
			st.mu.Lock()
			if st.builtKey != setKey {
				st.builtKey = setKey
				st.byStmt = make(map[string]*mysqlExecExactStmtEntry, 16)
			}
			if st.byStmt == nil {
				st.byStmt = make(map[string]*mysqlExecExactStmtEntry, 16)
			}
			if len(st.byStmt) < maxMySQLExecExactCacheStmts {
				st.byStmt[stmtKey] = entry
			}
			if !st.armed {
				st.armed = true
				shouldArm = true
			}
			st.mu.Unlock()
			if shouldArm {
				integrations.WhenRestaged(mockDb, mysqlExecExactStmtSlot{}, func() {
					st.mu.Lock()
					st.armed = false
					st.builtKey = 0
					st.byStmt = nil
					st.mu.Unlock()
				})
			}
		}
	}
	return entry, true
}

const maxMySQLSetExactKeyedEntries = 4096

var mysqlSetExactKeyedRangeScans atomic.Int64

// MySQLSetExactKeyedRangeScansForTest returns the monotonic count of
// RangeRecordedSetByKeys scans performed by mysqlSetExactRecordedMatchForDB.
func MySQLSetExactKeyedRangeScansForTest() int64 {
	return mysqlSetExactKeyedRangeScans.Load()
}

type mysqlSetExactKeyedSlot struct{}

type mysqlSetExactKeyedKey struct {
	checkDB bool
	dOK     bool
	dbKey   [32]byte
	noDBKey [32]byte
}

type mysqlSetExactKeyedRes struct {
	anyMatch    bool
	noTestMatch bool
	ok          bool
}

type mysqlSetExactKeyedFlight struct {
	done chan struct{}
	res  mysqlSetExactKeyedRes
}

type mysqlSetExactKeyedCache struct {
	mu       sync.Mutex
	armed    bool
	builtKey uint64
	entries  map[mysqlSetExactKeyedKey]mysqlSetExactKeyedRes
	inFlight map[mysqlSetExactKeyedKey]*mysqlSetExactKeyedFlight
}

func lookupOrScanMySQLSetExactKeyed(
	mockDb integrations.MockMemDb,
	lookupKeys []string,
	checkDB bool,
	dOK bool,
	dbKey [32]byte,
	noDBKey [32]byte,
) (anyMatch bool, noTestMatch bool, ok bool) {
	if mockDb == nil || len(lookupKeys) == 0 {
		return false, false, false
	}
	ck := mysqlSetExactKeyedKey{
		checkDB: checkDB,
		dOK:     dOK,
		dbKey:   dbKey,
		noDBKey: noDBKey,
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey, hasSet := mysqlKnownSetKey(rootDb)
	cacheable := hasSet && setKey != 0 && integrations.KeptGeneration(setKey)
	var st *mysqlSetExactKeyedCache
	var myFlight *mysqlSetExactKeyedFlight
	if cacheable {
		if v, kept := integrations.Keep(rootDb, mysqlSetExactKeyedSlot{}, func() any {
			return &mysqlSetExactKeyedCache{}
		}); kept {
			st, _ = v.(*mysqlSetExactKeyedCache)
			if st != nil {
				st.mu.Lock()
				if st.builtKey != setKey {
					st.builtKey = setKey
					st.entries = make(map[mysqlSetExactKeyedKey]mysqlSetExactKeyedRes, 16)
					st.inFlight = make(map[mysqlSetExactKeyedKey]*mysqlSetExactKeyedFlight, 8)
				}
				if hit, found := st.entries[ck]; found {
					st.mu.Unlock()
					return hit.anyMatch, hit.noTestMatch, hit.ok
				}
				if f, waiting := st.inFlight[ck]; waiting {
					st.mu.Unlock()
					<-f.done
					return f.res.anyMatch, f.res.noTestMatch, f.res.ok
				}
				if st.inFlight == nil {
					st.inFlight = make(map[mysqlSetExactKeyedKey]*mysqlSetExactKeyedFlight, 8)
				}
				myFlight = &mysqlSetExactKeyedFlight{done: make(chan struct{})}
				st.inFlight[ck] = myFlight
				st.mu.Unlock()
			}
		}
	}

	var keyedAny, keyedNoTest bool
	loadErr := false
	checkOne := func(m *models.Mock) {
		if m == nil || m.Kind != models.MySQL || mysqlMockAllRecordedParamsNull(m) {
			return
		}
		rk, rOK := mysqlRecordedCallKey(m)
		if !rOK {
			return
		}
		if checkDB {
			recDB, _ := mysqlRecordedDBAndUserWithConn(mockDb, m, false)
			recDB = strings.ToLower(strings.TrimSpace(recDB))
			if recDB != "" {
				if !dOK {
					return
				}
				rkd, ok2 := mysqlCommandKey(m.Spec.MySQLRequests[0], nil, recDB, "")
				if !ok2 || rkd != dbKey {
					return
				}
			} else if rk != noDBKey {
				return
			}
		} else if rk != noDBKey {
			return
		}
		keyedAny = true
		if mysqlMockBelongsToNoTestSetWide(mockDb, m) {
			keyedNoTest = true
		}
	}
	mysqlSetExactKeyedRangeScans.Add(1)
	usedIdx, keyErr := integrations.RangeRecordedSetByKeys(mockDb, models.MySQL, lookupKeys, func(_ string, load func() (*models.Mock, error)) bool {
		m, lerr := load()
		if lerr != nil {
			loadErr = true
			return true
		}
		if m != nil {
			checkOne(m)
		}
		return !keyedAny || !keyedNoTest
	})
	res := mysqlSetExactKeyedRes{
		anyMatch:    keyedAny,
		noTestMatch: keyedNoTest,
		ok:          usedIdx && keyErr == nil,
	}

	if st != nil && myFlight != nil {
		myFlight.res = res
		shouldArm := false
		st.mu.Lock()
		delete(st.inFlight, ck)
		if keyErr == nil && !loadErr {
			if afterKey, afterOK := mysqlKnownSetKey(rootDb); afterOK && afterKey == setKey && integrations.KeptGeneration(setKey) {
				if st.builtKey != setKey {
					st.builtKey = setKey
					st.entries = make(map[mysqlSetExactKeyedKey]mysqlSetExactKeyedRes, 16)
				}
				if st.entries == nil {
					st.entries = make(map[mysqlSetExactKeyedKey]mysqlSetExactKeyedRes, 16)
				}
				if len(st.entries) < maxMySQLSetExactKeyedEntries {
					st.entries[ck] = res
				}
				if !st.armed {
					st.armed = true
					shouldArm = true
				}
			}
		}
		st.mu.Unlock()
		close(myFlight.done)
		if shouldArm {
			integrations.WhenRestaged(rootDb, mysqlSetExactKeyedSlot{}, func() {
				st.mu.Lock()
				st.armed = false
				st.builtKey = 0
				st.entries = nil
				st.inFlight = nil
				st.mu.Unlock()
			})
		}
	}
	return res.anyMatch, res.noTestMatch, res.ok
}

// mysqlSetExactRecordedMatchForDB reports whether an exact matching MySQL
// recording for req exists anywhere in the staged set for the live connection's
// database (anyMatch) and whether at least one such exact recording belongs to
// NO test (noTestMatch). Recordings in another recorded database are ignored
// when the live connection's database is present in the recording.
func mysqlSetExactRecordedMatchForDB(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) (anyMatch bool, noTestMatch bool) {
	if mockDb == nil || req.Header == nil {
		return false, false
	}
	if req.Header.Type == comStmtExecute {
		if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && mysqlExecAllRecordedParamsNull(ep) {
			return false, false
		}
	}
	noDBKey, ok := mysqlCommandKey(req, decodeCtx, "", "")
	if !ok {
		return false, false
	}
	liveDB, _ := mysqlLiveDBAndUser(decodeCtx)
	liveDB = strings.ToLower(strings.TrimSpace(liveDB))
	reqSQL := ""
	switch req.Header.Type {
	case comQuery:
		if qp, ok := req.Message.(*mysql.QueryPacket); ok && qp != nil {
			reqSQL = qp.Query
		}
	case comStmtExecute:
		if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && ep != nil && decodeCtx != nil {
			reqSQL = decodeCtx.StmtIDToQuery[ep.StatementID]
		}
	}
	checkDB := liveDB != "" && mysqlSetHasRecordedDB(mockDb, liveDB) && !mysqlSQLAllTablesSchemaQualified(reqSQL)
	var dbKey [32]byte
	var dOK bool
	if checkDB {
		dbKey, dOK = mysqlCommandKey(req, decodeCtx, liveDB, "")
	}

	// Fast keyed path: look up ONLY the recorded mocks matching this live
	// statement's request key instead of decoding the entire set into RAM.
	// For COM_STMT_EXECUTE, try parameter-narrowed keys first so large
	// same-template cohorts stay O(1) on the very first call; fall back to the
	// per-statement cache only when the statement cannot be parameter-keyed.
	reqKeys, _ := mysqlColdCacheRequestKeys(req, decodeCtx)
	var paramExecKeys []string
	var execParamKeyed bool
	if req.Header.Type == comStmtExecute {
		paramExecKeys, _, execParamKeyed = mysqlColdCacheExactExecKeys(req, decodeCtx)
	}
	if len(reqKeys) > 0 || execParamKeyed {
		lookupExecEntry := func(entry *mysqlExecExactStmtEntry) (bool, bool) {
			var eAny, eNoTest bool
			if checkDB {
				if dOK {
					if _, hit := entry.dbKeys[dbKey]; hit {
						eAny = true
					}
					if _, hit := entry.noTestDBKeys[dbKey]; hit {
						eNoTest = true
					}
				}
				if !eAny {
					if _, hit := entry.unknownDBKeys[noDBKey]; hit {
						eAny = true
					}
				}
				if !eNoTest {
					if _, hit := entry.noTestUnknownDBKeys[noDBKey]; hit {
						eNoTest = true
					}
				}
				return eAny, eNoTest
			}
			_, eAny = entry.keys[noDBKey]
			_, eNoTest = entry.noTestKeys[noDBKey]
			return eAny, eNoTest
		}
		if req.Header.Type == comStmtExecute && !execParamKeyed {
			if entry, hitOK := lookupOrBuildMySQLExecExactStmtEntry(mockDb, reqKeys[0], reqKeys); hitOK && entry != nil {
				return lookupExecEntry(entry)
			}
		} else if execParamKeyed && len(paramExecKeys) > 0 {
			// Check the exact parameter-hash bucket per call (O(1)), and coalesce
			// any skip/unnamed fallback buckets into ONE shared single-flight pass
			// per statement so 200 concurrent callers with distinct live params
			// never scan a large skip/unnamed bucket 200 times in parallel.
			if keyedAny, keyedNoTest, hitOK := lookupOrScanMySQLSetExactKeyed(mockDb, paramExecKeys[:1], checkDB, dOK, dbKey, noDBKey); hitOK {
				if (keyedAny && keyedNoTest) || len(paramExecKeys) == 1 {
					return keyedAny, keyedNoTest
				}
				skipStmtKey := "skip:" + paramExecKeys[1]
				if len(reqKeys) > 0 {
					skipStmtKey = "skip:" + reqKeys[0]
				}
				if entry, skipOK := lookupOrBuildMySQLExecExactStmtEntry(mockDb, skipStmtKey, paramExecKeys[1:]); skipOK && entry != nil {
					eAny, eNoTest := lookupExecEntry(entry)
					return keyedAny || eAny, keyedNoTest || eNoTest
				}
			}
		} else {
			if keyedAny, keyedNoTest, hitOK := lookupOrScanMySQLSetExactKeyed(mockDb, reqKeys, checkDB, dOK, dbKey, noDBKey); hitOK {
				return keyedAny, keyedNoTest
			}
		}
	}

	lu := loadMySQLSetExactLookup(mockDb)
	if checkDB {
		if dOK {
			if _, hit := lu.dbKeys[dbKey]; hit {
				anyMatch = true
			}
			if _, hit := lu.noTestDBKeys[dbKey]; hit {
				noTestMatch = true
			}
		}
		if !anyMatch {
			if _, hit := lu.unknownDBKeys[noDBKey]; hit {
				anyMatch = true
			}
		}
		if !noTestMatch {
			if _, hit := lu.noTestUnknownDBKeys[noDBKey]; hit {
				noTestMatch = true
			}
		}
		return anyMatch, noTestMatch
	}
	_, anyMatch = lu.keys[noDBKey]
	_, noTestMatch = lu.noTestKeys[noDBKey]
	return anyMatch, noTestMatch
}

// mysqlSetHasExactRecordedCall reports whether an exact matching MySQL
// recording for req exists ANYWHERE in the staged test set (used, unused,
// outside a test, or in another test) for the live database. Recordings whose
// prepared statement parameters are all NULL have unknown values and are
// excluded.
func mysqlSetHasExactRecordedCall(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) bool {
	anyMatch, _ := mysqlSetExactRecordedMatchForDB(mockDb, req, decodeCtx)
	return anyMatch
}

// mysqlSetHasUnmarkedMovedDateMatch reports whether ANY unmarked recording of
// the same SQL shape in a small (<=256) cohort fits the whole live call without
// a mark (every non-date slot equal, every calendar date slot fitting the clock
// rule). Larger cohorts (>256) are already handled by ShapeBucketIndex.
func mysqlSetHasUnmarkedMovedDateMatch(ctx context.Context, mockDb integrations.MockMemDb, req mysql.Request, liveSQL string, decodeCtx *wire.DecodeContext) bool {
	if mockDb == nil || req.Header == nil {
		return false
	}
	if req.Header.Type != comQuery && req.Header.Type != comStmtExecute {
		return false
	}
	if liveSQL == "" {
		switch req.Header.Type {
		case comQuery:
			if qp, ok := req.Message.(*mysql.QueryPacket); ok && qp != nil {
				liveSQL = qp.Query
			}
		case comStmtExecute:
			if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && ep != nil && decodeCtx != nil {
				liveSQL = decodeCtx.StmtIDToQuery[ep.StatementID]
			}
			if liveSQL == "" {
				liveSQL = req.StoredQuery()
			}
		}
	}
	if !mysqlReqHasClockDateOrTime(req, liveSQL) {
		return false
	}
	liveParams := -1
	if req.Header.Type == comStmtExecute {
		if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
			liveParams = len(ep.Parameters)
		}
	}
	shapeKey, okKey := mysqlShapeBucketKeyForLive(req, liveSQL, liveParams, false, false)
	if !okKey || shapeKey == "" {
		return false
	}
	scope := mysqlShapeBucketScope{}
	liveSlots, _, liveOK := extractMySQLShapeBucketLive(req, liveSQL, liveParams, decodeCtx, false, scope)
	if !liveOK || len(liveSlots) == 0 {
		return false
	}
	totalCompound := 0
	for _, sl := range liveSlots {
		if sl.IsNullOrAbsent {
			continue
		}
		tr := strings.TrimSpace(sl.Value)
		if !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
			totalCompound++
		}
	}
	baseSlotCount := len(liveSlots) - 3*totalCompound
	if baseSlotCount <= 0 {
		baseSlotCount = len(liveSlots)
	}
	hasDateSlot := false
	for p := 0; p < baseSlotCount; p++ {
		if liveSlots[p].Class == integrations.ShapeBucketSlotDate {
			hasDateSlot = true
			break
		}
	}
	if !hasDateSlot {
		return false
	}
	if isMySQLShapeBigForMovedDateCheck(mockDb, shapeKey) {
		return false
	}
	liveDB, _ := mysqlLiveDBAndUser(decodeCtx)
	liveDB = strings.ToLower(strings.TrimSpace(liveDB))
	checkDB := liveDB != "" && mysqlSetHasRecordedDB(mockDb, liveDB) && !mysqlSQLAllTablesSchemaQualified(liveSQL)
	now := integrations.AppClockNow(mockDb, time.Now())
	baseOpts := dynamicval.Options{
		Now:     now,
		AppZone: integrations.AppZoneOf(ctx),
	}

	found := false
	sameShapeSeen := 0
	const maxSmallShapeScan = 256
	seen := make(map[string]struct{}, 32)
	visit := func(name string, load func() (*models.Mock, error)) bool {
		if found {
			return false
		}
		if name != "" {
			if _, dup := seen[name]; dup {
				return true
			}
			seen[name] = struct{}{}
		}
		m, err := load()
		if err != nil || m == nil || m.Kind != models.MySQL {
			return true
		}
		if mysqlMockHasRequestMaskOrNoise(m) {
			return true
		}
		rk, ok := mysqlShapeBucketKeyForRec(m, false)
		if !ok || rk != shapeKey {
			return true
		}
		sameShapeSeen++
		if sameShapeSeen > maxSmallShapeScan {
			return false
		}
		if checkDB {
			recDB, _ := mysqlRecordedDBAndUser(m)
			recDB = strings.ToLower(strings.TrimSpace(recDB))
			if recDB != "" && recDB != liveDB {
				return true
			}
		}
		recEx := extractMySQLShapeBucketRec(m, scope)
		if recEx.Undecided || len(recEx.Slots) < baseSlotCount {
			return true
		}
		for p := 0; p < baseSlotCount; p++ {
			ls := liveSlots[p]
			rs := recEx.Slots[p]
			if ls.IsNullOrAbsent != rs.IsNullOrAbsent {
				return true
			}
			if ls.IsNullOrAbsent {
				continue
			}
			rv := strings.TrimSpace(rs.Value)
			lv := strings.TrimSpace(ls.Value)
			if strings.EqualFold(rv, lv) {
				continue
			}
			if ls.Class == integrations.ShapeBucketSlotDate || rs.Class == integrations.ShapeBucketSlotDate {
				recAt := models.PlaceOf(m)
				if recAt.IsZero() || baseOpts.Now.IsZero() {
					return true
				}
				cOpts := baseOpts
				cOpts.RecordedAt = recAt
				cOpts.FieldName = ls.FieldName
				cOpts.ClockZonePinReadOnly = true
				v, _, _ := dynamicval.MatchFieldValueVerdict(cOpts.FieldName, rv, lv, cOpts)
				if v == dynamicval.VerdictDifferent {
					return true
				}
				continue
			}
			return true
		}
		found = true
		return false
	}

	lookupKeys := mysqlShapeRecordedSetKeys(req, liveSQL, decodeCtx)
	usedIdx := false
	if len(lookupKeys) > 0 {
		// 0-load cardinality guard: shapes >256 are already handled by
		// ShapeBucketIndex, so never hydrate disk mocks on big cohorts.
		keyCount := 0
		counted, countErr := integrations.RangeAllRecordedSetByKeys(mockDb, models.MySQL, lookupKeys, func(_ string, _ func() (*models.Mock, error)) bool {
			keyCount++
			return keyCount <= maxSmallShapeScan
		})
		if countErr == nil && counted && keyCount > maxSmallShapeScan {
			markMySQLShapeBigForMovedDateCheck(mockDb, shapeKey)
			return false
		}
		usedIdx, _ = integrations.RangeAllRecordedSetByKeys(mockDb, models.MySQL, lookupKeys, visit)
	}
	if !usedIdx && !found {
		_, _ = integrations.RangeAllRecordedSet(mockDb, visit)
	}
	return found
}

// mysqlMarkedExecFitsUnmarkedParamsAndClock checks whether a noise-marked
// COM_STMT_EXECUTE candidate fits req on every unmarked parameter (exact equal
// for non-date values; calendar dates/times by the clock rule using AppClockNow
// only, never invoking newMySQLDynamicValBaseOpts or set-wide scans).
func mysqlMarkedExecFitsUnmarkedParamsAndClock(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	cand *models.Mock,
	req mysql.Request,
	userBodyNoise map[string][]string,
) bool {
	if cand == nil || len(cand.Spec.MySQLRequests) == 0 || req.Header == nil || req.Header.Type != comStmtExecute {
		return false
	}
	liveEP, okL := req.Message.(*mysql.StmtExecutePacket)
	recEP, okR := cand.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
	if !okL || !okR || liveEP == nil || recEP == nil || len(liveEP.Parameters) != len(recEP.Parameters) {
		return false
	}
	now := integrations.AppClockNow(mockDb, time.Now())
	appZone := integrations.AppZoneOf(ctx)
	recAt := models.PlaceOf(cand)
	for k := range liveEP.Parameters {
		rv, rNull, _, rOK := mysqlExtractParamSlotRaw(recEP.Parameters[k].Value)
		lv, lNull, _, lOK := mysqlExtractParamSlotRaw(liveEP.Parameters[k].Value)
		if !rOK || !lOK {
			return false
		}
		if mysqlMockSlotMarkedNoiseWithVal(cand, false, k, rv, rv) {
			if mysqlLearnedMarkBlocksOutsideSlot(mockDb, cand, false, k, rv, lv, userBodyNoise) {
				return false
			}
			continue
		}
		if rNull != lNull {
			return false
		}
		if rNull {
			continue
		}
		rTrim := strings.TrimSpace(rv)
		lTrim := strings.TrimSpace(lv)
		if strings.EqualFold(rTrim, lTrim) {
			continue
		}
		if mysqlValueLooksLikeClockDateOrTime(rTrim) || mysqlValueLooksLikeClockDateOrTime(lTrim) {
			if recAt.IsZero() || now.IsZero() {
				return false
			}
			v, _, _ := dynamicval.MatchFieldValueVerdict("", rTrim, lTrim, dynamicval.Options{
				Now:                  now,
				AppZone:              appZone,
				RecordedAt:           recAt,
				ClockZonePinReadOnly: true,
			})
			if v == dynamicval.VerdictDifferent {
				return false
			}
			continue
		}
		return false
	}
	return true
}

// mysqlMockHasNonDateReqNoiseForReq reports whether m carries a noise mark on a
// non-date slot (or whole body/query) for req. Date-only marks already compare
// every non-date field strictly and must not be stripped by unmarked-fit checks.
func mysqlMockHasNonDateReqNoiseForReq(m *models.Mock, req mysql.Request, liveSQL string, decodeCtx *wire.DecodeContext) bool {
	if m == nil || !mysqlMockHasRequestMaskOrNoise(m) || req.Header == nil {
		return false
	}
	if liveSQL == "" {
		switch req.Header.Type {
		case comQuery:
			if qp, ok := req.Message.(*mysql.QueryPacket); ok && qp != nil {
				liveSQL = qp.Query
			}
		case comStmtExecute:
			if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && ep != nil && decodeCtx != nil {
				liveSQL = decodeCtx.StmtIDToQuery[ep.StatementID]
			}
			if liveSQL == "" {
				liveSQL = req.StoredQuery()
			}
		}
	}
	liveParams := -1
	if req.Header.Type == comStmtExecute {
		if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
			liveParams = len(ep.Parameters)
		}
	}
	liveSlots, _, liveOK := extractMySQLShapeBucketLive(req, liveSQL, liveParams, decodeCtx, false, mysqlShapeBucketScope{})
	if !liveOK || len(liveSlots) == 0 {
		return true
	}
	return mysqlMockHasNonDateReqNoise(m, req.Header.Type == comQuery, liveSlots)
}

type mysqlSetWriteColsSlot struct{}

type mysqlWriteShapeKey struct {
	reqType string
	shape   string
}

type mysqlRandomCodePrepKey struct {
	reqType   string
	shape     string
	slot      int
	fieldName string
	reordered bool
}

type mysqlSetWriteColsState struct {
	mu              sync.Mutex
	built           bool
	builtKey        uint64
	byShape         map[mysqlWriteShapeKey][][]string
	reordByCanon    map[mysqlWriteShapeKey][][]string
	minReqTime      map[mysqlWriteShapeKey]time.Time
	reordMinReqTime map[mysqlWriteShapeKey]time.Time
	phraseSetPrep   map[mysqlRandomCodePrepKey]dynamicval.GeneratedPhraseColumn
	prepTestKey     mysqlMaskedTestKey
	prepared        map[mysqlRandomCodePrepKey]dynamicval.RandomCodeColumn
	phraseTestPrep  map[mysqlRandomCodePrepKey]dynamicval.GeneratedPhraseColumn
}

func (s *mysqlSetWriteColsState) invalidateIfStale(db integrations.MockMemDb) bool {
	cur, ok := mysqlKnownSetKey(db)
	s.mu.Lock()
	if !s.built {
		s.mu.Unlock()
		return true
	}
	if !ok || cur == 0 || !integrations.KeptGeneration(cur) || cur != s.builtKey {
		s.built = false
		s.builtKey = 0
		s.byShape = nil
		s.reordByCanon = nil
		s.minReqTime = nil
		s.reordMinReqTime = nil
		s.phraseSetPrep = nil
		s.prepTestKey = mysqlMaskedTestKey{}
		s.prepared = nil
		s.phraseTestPrep = nil
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()
	return false
}

func (s *mysqlSetWriteColsState) armWhenRestaged(db integrations.MockMemDb) {
	target := unwrapMySQLRootMockDb(db)
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(target, mysqlSetWriteColsSlot{}, func() {
		if !s.invalidateIfStale(target) && !inArm.Load() {
			s.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	s.invalidateIfStale(target)
}

func extractMySQLMockRandomCodeScalars(m *models.Mock, reqType string) ([]string, bool) {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return nil, false
	}
	switch reqType {
	case comQuery:
		var expQ *mysql.QueryPacket
		for j := range m.Spec.MySQLRequests {
			if qp, ok := m.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				expQ = qp
				break
			}
		}
		if expQ == nil {
			return nil, false
		}
		shape := extractQueryShape(sqlStatementIdentity(expQ.Query))
		if shape == nil || !shape.ok {
			return nil, false
		}
		out := make([]string, len(shape.literals))
		for k, lit := range shape.literals {
			out[k] = unquoteSQLLiteral(lit)
		}
		return out, true
	case comStmtExecute:
		var expE *mysql.StmtExecutePacket
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expE = ep
				break
			}
		}
		if expE == nil {
			return nil, false
		}
		out := make([]string, len(expE.Parameters))
		for k, p := range expE.Parameters {
			if p.Value == nil {
				out[k] = ""
				continue
			}
			if raw, isBytes := extractRawBinaryBytes(p.Value); isBytes {
				out[k] = string(raw)
				continue
			}
			if s, ok := rawMySQLParamScalarText(p.Value); ok {
				out[k] = s
			}
		}
		return out, true
	}
	return nil, false
}

func appendWriteColsValues(dst map[mysqlWriteShapeKey][][]string, key mysqlWriteShapeKey, vals []string) {
	if len(vals) == 0 {
		return
	}
	cols := dst[key]
	if len(cols) < len(vals) {
		grown := make([][]string, len(vals))
		copy(grown, cols)
		cols = grown
	}
	for k, v := range vals {
		cols[k] = append(cols[k], v)
	}
	dst[key] = cols
}

func noteWriteShapeMinTime(dst map[mysqlWriteShapeKey]time.Time, key mysqlWriteShapeKey, ts time.Time) {
	if ts.IsZero() {
		return
	}
	if prev, ok := dst[key]; !ok || ts.Before(prev) {
		dst[key] = ts
	}
}

func collectMySQLSetWriteCols(mockDb integrations.MockMemDb, extraMocks []*models.Mock) (
	map[mysqlWriteShapeKey][][]string,
	map[mysqlWriteShapeKey][][]string,
	map[mysqlWriteShapeKey]time.Time,
	map[mysqlWriteShapeKey]time.Time,
	bool,
) {
	byShape := make(map[mysqlWriteShapeKey][][]string, 16)
	reordByCanon := make(map[mysqlWriteShapeKey][][]string, 8)
	minReqTime := make(map[mysqlWriteShapeKey]time.Time, 16)
	reordMinReqTime := make(map[mysqlWriteShapeKey]time.Time, 8)
	seenPtr := make(map[*models.Mock]struct{}, 64)
	seenName := make(map[string]struct{}, 64)

	addMock := func(m *models.Mock) {
		if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 {
			return
		}
		if _, dup := seenPtr[m]; dup {
			return
		}
		seenPtr[m] = struct{}{}
		if m.Name != "" {
			if _, dup := seenName[m.Name]; dup {
				return
			}
			seenName[m.Name] = struct{}{}
		}
		req := m.Spec.MySQLRequests[0]
		if req.Header == nil {
			return
		}
		switch req.Header.Type {
		case comQuery:
			qp, ok := req.Message.(*mysql.QueryPacket)
			if !ok || qp == nil || qp.Query == "" {
				return
			}
			id := sqlStatementIdentity(qp.Query)
			if id == "" || sqlIsReadOnly(id) {
				return
			}
			if vals, vOK := extractMySQLMockRandomCodeScalars(m, comQuery); vOK && len(vals) > 0 {
				sk := mysqlWriteShapeKey{reqType: comQuery, shape: maskSQLLiterals(id)}
				appendWriteColsValues(byShape, sk, vals)
				noteWriteShapeMinTime(minReqTime, sk, m.Spec.ReqTimestampMock)
			}
			if rc, rOK := canonicalizeReorderedWriteSQL(id); rOK && len(rc.literals) > 0 {
				reordLits := make([]string, len(rc.literals))
				for k, lit := range rc.literals {
					reordLits[k] = unquoteSQLLiteral(lit)
				}
				rk := mysqlWriteShapeKey{reqType: comQuery, shape: rc.canonSQL}
				appendWriteColsValues(reordByCanon, rk, reordLits)
				noteWriteShapeMinTime(reordMinReqTime, rk, m.Spec.ReqTimestampMock)
			}
		case comStmtExecute:
			ep, ok := req.Message.(*mysql.StmtExecutePacket)
			if !ok || ep == nil {
				return
			}
			recQ := req.StoredQuery()
			if recQ == "" {
				return
			}
			id := sqlStatementIdentity(recQ)
			if id == "" || sqlIsReadOnly(id) {
				return
			}
			vals, vOK := extractMySQLMockRandomCodeScalars(m, comStmtExecute)
			if !vOK || len(vals) == 0 {
				return
			}
			sk := mysqlWriteShapeKey{reqType: comStmtExecute, shape: foldKey(id)}
			appendWriteColsValues(byShape, sk, vals)
			noteWriteShapeMinTime(minReqTime, sk, m.Spec.ReqTimestampMock)
			if rc, rOK := canonicalizeReorderedWriteSQL(id); rOK && len(rc.paramPerm) > 0 && len(vals) >= len(rc.paramPerm) {
				reordVals := make([]string, len(rc.paramPerm))
				for k, idx := range rc.paramPerm {
					if idx >= 0 && idx < len(vals) {
						reordVals[k] = vals[idx]
					}
				}
				rk := mysqlWriteShapeKey{reqType: comStmtExecute, shape: rc.canonSQL}
				appendWriteColsValues(reordByCanon, rk, reordVals)
				noteWriteShapeMinTime(reordMinReqTime, rk, m.Spec.ReqTimestampMock)
			}
		}
	}

	loadErr := false
	var rangeErr error
	if mockDb != nil {
		var seenRangeNames map[string]struct{}
		whole, rErr := integrations.RangeRecordedSetRequestsOnly(mockDb, models.MySQL, func(name string, load func() (*models.Mock, error)) bool {
			m, err := load()
			if err != nil {
				loadErr = true
				return true
			}
			if m != nil {
				if name != "" {
					if seenRangeNames == nil {
						seenRangeNames = make(map[string]struct{}, 16)
					}
					seenRangeNames[name] = struct{}{}
				}
				addMock(m)
			}
			return true
		})
		rangeErr = rErr
		if rangeErr == nil && !whole {
			_, allErr := integrations.RangeAllRecordedSetRequestsOnly(mockDb, func(name string, load func() (*models.Mock, error)) bool {
				if name != "" && seenRangeNames != nil {
					if _, already := seenRangeNames[name]; already {
						return true
					}
				}
				m, err := load()
				if err != nil {
					loadErr = true
					return true
				}
				if m != nil && m.Kind == models.MySQL {
					addMock(m)
				}
				return true
			})
			rangeErr = allErr
		}
		if sr, ok := mockDb.(integrations.StagedReader); ok {
			for _, m := range sr.StagedMocks() {
				addMock(m)
			}
		}
		if cr, ok := mockDb.(integrations.ExactConsumedReader); ok {
			for _, m := range cr.ConsumedTestMocks() {
				addMock(m)
			}
		}
		if list, err := mockDb.GetPerTestMocksInWindow(); err == nil {
			for _, m := range list {
				addMock(m)
			}
		}
		if list, err := mockDb.GetStartupMocks(); err == nil {
			for _, m := range list {
				addMock(m)
			}
		}
		if ssr, ok := mockDb.(interface {
			GetSessionScopedMocks() ([]*models.Mock, error)
		}); ok {
			if list, err := ssr.GetSessionScopedMocks(); err == nil {
				for _, m := range list {
					addMock(m)
				}
			}
		}
	}
	for _, m := range extraMocks {
		addMock(m)
	}
	return byShape, reordByCanon, minReqTime, reordMinReqTime, rangeErr == nil && !loadErr
}

func mysqlSourceDbForDynamicVal(mockDb integrations.MockMemDb) integrations.MockMemDb {
	if u, ok := mockDb.(interface{ dynamicValSourceDb() integrations.MockMemDb }); ok && u.dynamicValSourceDb() != nil {
		return u.dynamicValSourceDb()
	}
	return mockDb
}

func mysqlPhraseLiveOpts(mockDb integrations.MockMemDb, colOpts dynamicval.Options) dynamicval.Options {
	if mockDb == nil || colOpts.RecordedAt.IsZero() {
		return colOpts
	}
	srcDb := mysqlSourceDbForDynamicVal(mockDb)
	pOpts := integrations.DynamicValOptions(srcDb, colOpts.RecordedAt)
	pOpts.FieldName = colOpts.FieldName
	pOpts.RecordedAt = colOpts.RecordedAt
	if pOpts.AppZone == nil {
		pOpts.AppZone = colOpts.AppZone
	}
	if pOpts.Now.IsZero() {
		pOpts.Now = colOpts.Now
	}
	return pOpts
}

func lookupMySQLGeneratedPhraseColumn(
	mockDb integrations.MockMemDb,
	st *mysqlSetWriteColsState,
	curKey uint64,
	canCache bool,
	hasTestKey bool,
	testKey mysqlMaskedTestKey,
	prepKey mysqlRandomCodePrepKey,
	recVals []string,
	minAt time.Time,
	liveVal string,
	colOpts dynamicval.Options,
) (dynamicval.Verdict, string) {
	if len(recVals) < dynamicval.MinGeneratedPhraseColumnRecordings || colOpts.IndexIncomplete || len(colOpts.SkippedBodies) > 0 {
		return dynamicval.VerdictDifferent, ""
	}
	if st != nil && canCache && curKey != 0 {
		st.mu.Lock()
		if st.built && st.builtKey == curKey && integrations.KeptGeneration(curKey) {
			if hasTestKey && st.prepTestKey == testKey {
				if pCol, ok := st.phraseTestPrep[prepKey]; ok {
					st.mu.Unlock()
					if !pCol.Valid() {
						return dynamicval.VerdictDifferent, ""
					}
					return pCol.MatchLive(true, liveVal, mysqlPhraseLiveOpts(mockDb, colOpts))
				}
			}
			setCol, hasSet := st.phraseSetPrep[prepKey]
			st.mu.Unlock()
			if !hasSet {
				srcDb := mysqlSourceDbForDynamicVal(mockDb)
				setAt := minAt
				if setAt.IsZero() {
					setAt = colOpts.RecordedAt
				}
				setOpts := integrations.DynamicValSetPhraseOptions(srcDb, colOpts.FieldName, setAt)
				setCol = dynamicval.PrepareGeneratedPhraseColumn(recVals, setOpts)
				st.mu.Lock()
				if st.built && st.builtKey == curKey {
					if st.phraseSetPrep == nil {
						st.phraseSetPrep = make(map[mysqlRandomCodePrepKey]dynamicval.GeneratedPhraseColumn, 8)
					}
					if len(st.phraseSetPrep) < 256 {
						st.phraseSetPrep[prepKey] = setCol
					}
				}
				st.mu.Unlock()
			}
			if !setCol.Valid() {
				return dynamicval.VerdictDifferent, ""
			}
			liveOpts := mysqlPhraseLiveOpts(mockDb, colOpts)
			testCol := setCol.ForTest(liveOpts)
			if hasTestKey {
				st.mu.Lock()
				if st.built && st.builtKey == curKey {
					if st.prepTestKey != testKey {
						st.prepTestKey = testKey
						st.prepared = make(map[mysqlRandomCodePrepKey]dynamicval.RandomCodeColumn, 8)
						st.phraseTestPrep = make(map[mysqlRandomCodePrepKey]dynamicval.GeneratedPhraseColumn, 8)
					}
					if st.phraseTestPrep == nil {
						st.phraseTestPrep = make(map[mysqlRandomCodePrepKey]dynamicval.GeneratedPhraseColumn, 8)
					}
					if len(st.phraseTestPrep) < 256 {
						st.phraseTestPrep[prepKey] = testCol
					}
				}
				st.mu.Unlock()
			}
			if !testCol.Valid() {
				return dynamicval.VerdictDifferent, ""
			}
			return testCol.MatchLive(true, liveVal, liveOpts)
		}
		st.mu.Unlock()
	}
	liveOpts := mysqlPhraseLiveOpts(mockDb, colOpts)
	return dynamicval.MatchGeneratedPhraseColumnVerdict(true, recVals, liveVal, liveOpts)
}

func lookupMySQLRandomCodeColumn(
	mockDb integrations.MockMemDb,
	reqType string,
	shape string,
	reordered bool,
	slotIdx int,
	fieldName string,
	liveVal string,
	opts dynamicval.Options,
	extraMocks []*models.Mock,
) (dynamicval.Verdict, string) {
	if slotIdx < 0 || opts.IndexIncomplete {
		return dynamicval.VerdictDifferent, ""
	}
	colOpts := opts
	colOpts.FieldName = fieldName
	key := mysqlWriteShapeKey{reqType: reqType, shape: shape}

	var st *mysqlSetWriteColsState
	if mockDb != nil {
		if v, kept := integrations.Keep(mockDb, mysqlSetWriteColsSlot{}, func() any {
			return &mysqlSetWriteColsState{}
		}); kept {
			st, _ = v.(*mysqlSetWriteColsState)
		}
	}

	var testKey mysqlMaskedTestKey
	hasTestKey := false
	if mockDb != nil {
		testKey, hasTestKey = activeMaskedPairTestKey(mockDb)
	}
	prepKey := mysqlRandomCodePrepKey{
		reqType:   reqType,
		shape:     shape,
		slot:      slotIdx,
		fieldName: fieldName,
		reordered: reordered,
	}

	var recVals []string
	var minAt time.Time
	if st != nil {
		curKey, curOK := mysqlKnownSetKey(mockDb)
		st.mu.Lock()
		if st.built && curOK && curKey != 0 && curKey == st.builtKey && integrations.KeptGeneration(curKey) {
			var cols [][]string
			if reordered {
				cols = st.reordByCanon[key]
				minAt = st.reordMinReqTime[key]
			} else {
				cols = st.byShape[key]
				minAt = st.minReqTime[key]
			}
			if slotIdx < len(cols) {
				recVals = cols[slotIdx]
			}
			var preparedCol dynamicval.RandomCodeColumn
			hasPreparedRC := false
			if hasTestKey && st.prepTestKey == testKey {
				preparedCol, hasPreparedRC = st.prepared[prepKey]
			}
			st.mu.Unlock()
			if hasPreparedRC {
				if v, r := preparedCol.MatchLive(true, liveVal, colOpts); v == dynamicval.VerdictUnclear {
					return v, r
				}
				return lookupMySQLGeneratedPhraseColumn(mockDb, st, curKey, true, hasTestKey, testKey, prepKey, recVals, minAt, liveVal, colOpts)
			}
			if len(recVals) >= dynamicval.MinRandomCodeColumnRecordings {
				if !hasTestKey {
					if v, r := dynamicval.MatchRandomCodeColumnVerdict(true, recVals, liveVal, colOpts); v == dynamicval.VerdictUnclear {
						return v, r
					}
				} else {
					preparedCol = dynamicval.PrepareRandomCodeColumn(recVals, colOpts)
					st.mu.Lock()
					if st.built && st.builtKey == curKey {
						if st.prepTestKey != testKey {
							st.prepTestKey = testKey
							st.prepared = make(map[mysqlRandomCodePrepKey]dynamicval.RandomCodeColumn, 8)
							st.phraseTestPrep = nil
						}
						if st.prepared == nil {
							st.prepared = make(map[mysqlRandomCodePrepKey]dynamicval.RandomCodeColumn, 8)
						}
						if len(st.prepared) < 256 {
							st.prepared[prepKey] = preparedCol
						}
					}
					st.mu.Unlock()
					if v, r := preparedCol.MatchLive(true, liveVal, colOpts); v == dynamicval.VerdictUnclear {
						return v, r
					}
				}
			}
			return lookupMySQLGeneratedPhraseColumn(mockDb, st, curKey, true, hasTestKey, testKey, prepKey, recVals, minAt, liveVal, colOpts)
		}
		st.mu.Unlock()

		byShape, reordByCanon, minReqTime, reordMinReqTime, cleanBuild := collectMySQLSetWriteCols(mockDb, extraMocks)
		var cols [][]string
		if reordered {
			cols = reordByCanon[key]
			minAt = reordMinReqTime[key]
		} else {
			cols = byShape[key]
			minAt = minReqTime[key]
		}
		if slotIdx < len(cols) {
			recVals = cols[slotIdx]
		}

		afterKey, afterOK := mysqlKnownSetKey(mockDb)
		shouldArm := false
		canCache := cleanBuild && curOK && afterOK && curKey != 0 && afterKey == curKey && integrations.KeptGeneration(curKey)
		if canCache {
			st.mu.Lock()
			if !st.built || st.builtKey != curKey {
				st.byShape = byShape
				st.reordByCanon = reordByCanon
				st.minReqTime = minReqTime
				st.reordMinReqTime = reordMinReqTime
				st.phraseSetPrep = nil
				st.builtKey = curKey
				st.built = true
				st.prepTestKey = mysqlMaskedTestKey{}
				st.prepared = nil
				st.phraseTestPrep = nil
				shouldArm = true
			}
			st.mu.Unlock()
		}
		if shouldArm {
			st.armWhenRestaged(mockDb)
		}
		if len(recVals) >= dynamicval.MinRandomCodeColumnRecordings {
			if !hasTestKey {
				if v, r := dynamicval.MatchRandomCodeColumnVerdict(true, recVals, liveVal, colOpts); v == dynamicval.VerdictUnclear {
					return v, r
				}
			} else {
				preparedCol := dynamicval.PrepareRandomCodeColumn(recVals, colOpts)
				if canCache {
					st.mu.Lock()
					if st.built && st.builtKey == curKey {
						if st.prepTestKey != testKey {
							st.prepTestKey = testKey
							st.prepared = make(map[mysqlRandomCodePrepKey]dynamicval.RandomCodeColumn, 8)
							st.phraseTestPrep = nil
						}
						if st.prepared == nil {
							st.prepared = make(map[mysqlRandomCodePrepKey]dynamicval.RandomCodeColumn, 8)
						}
						if len(st.prepared) < 256 {
							st.prepared[prepKey] = preparedCol
						}
					}
					st.mu.Unlock()
				}
				if v, r := preparedCol.MatchLive(true, liveVal, colOpts); v == dynamicval.VerdictUnclear {
					return v, r
				}
			}
		}
		return lookupMySQLGeneratedPhraseColumn(mockDb, st, curKey, canCache, hasTestKey, testKey, prepKey, recVals, minAt, liveVal, colOpts)
	}

	byShape, reordByCanon, _, _, _ := collectMySQLSetWriteCols(mockDb, extraMocks)
	var cols [][]string
	if reordered {
		cols = reordByCanon[key]
	} else {
		cols = byShape[key]
	}
	if slotIdx >= len(cols) {
		return dynamicval.VerdictDifferent, ""
	}
	recVals = cols[slotIdx]
	if len(recVals) >= dynamicval.MinRandomCodeColumnRecordings {
		if v, r := dynamicval.MatchRandomCodeColumnVerdict(true, recVals, liveVal, colOpts); v == dynamicval.VerdictUnclear {
			return v, r
		}
	}
	return lookupMySQLGeneratedPhraseColumn(mockDb, nil, 0, false, false, mysqlMaskedTestKey{}, prepKey, recVals, time.Time{}, liveVal, colOpts)
}

func newMySQLWriteRandomCodeLookup(mockDb integrations.MockMemDb, req mysql.Request, liveSQL string, extraMocks []*models.Mock) mysqlRandomCodeLookup {
	if req.Header == nil || liveSQL == "" || sqlIsReadOnly(liveSQL) {
		return nil
	}
	id := sqlStatementIdentity(liveSQL)
	if id == "" {
		return nil
	}
	reqType := req.Header.Type
	var shape string
	switch reqType {
	case comQuery:
		shape = maskSQLLiterals(id)
	case comStmtExecute:
		shape = foldKey(id)
	default:
		return nil
	}
	if shape == "" {
		return nil
	}
	return func(slotIdx int, isLit bool, fieldName, liveVal string, opts dynamicval.Options) (dynamicval.Verdict, string) {
		if (reqType == comQuery) != isLit {
			return dynamicval.VerdictDifferent, ""
		}
		return lookupMySQLRandomCodeColumn(mockDb, reqType, shape, false, slotIdx, fieldName, liveVal, opts, extraMocks)
	}
}

func newMySQLReorderedRandomCodeLookup(mockDb integrations.MockMemDb, req mysql.Request, liveSQL string, liveCanon canonicalWriteSQL, extraMocks []*models.Mock) func(canonSlot int, fieldName, liveVal string, opts dynamicval.Options) (dynamicval.Verdict, string) {
	if req.Header == nil || liveSQL == "" || sqlIsReadOnly(liveSQL) || liveCanon.canonSQL == "" {
		return nil
	}
	reqType := req.Header.Type
	if reqType != comQuery && reqType != comStmtExecute {
		return nil
	}
	fnames := extractSQLValueFieldNames(liveSQL)
	return func(canonSlot int, fieldName, liveVal string, opts dynamicval.Options) (dynamicval.Verdict, string) {
		switch reqType {
		case comQuery:
			if canonSlot < 0 || canonSlot >= len(liveCanon.litPerm) {
				return dynamicval.VerdictDifferent, ""
			}
			lIdx := liveCanon.litPerm[canonSlot]
			if lIdx < 0 || lIdx >= len(fnames.litWriteCol) || !fnames.litWriteCol[lIdx] {
				return dynamicval.VerdictDifferent, ""
			}
		case comStmtExecute:
			if canonSlot < 0 || canonSlot >= len(liveCanon.paramPerm) {
				return dynamicval.VerdictDifferent, ""
			}
			lIdx := liveCanon.paramPerm[canonSlot]
			if lIdx < 0 || lIdx >= len(fnames.paramWriteCol) || !fnames.paramWriteCol[lIdx] {
				return dynamicval.VerdictDifferent, ""
			}
		}
		return lookupMySQLRandomCodeColumn(mockDb, reqType, liveCanon.canonSQL, true, canonSlot, fieldName, liveVal, opts, extraMocks)
	}
}

func mergeMySQLReqBodyNoise(dst, src map[string][]string) {
	for path, pats := range src {
		existing, ok := dst[path]
		if !ok {
			if len(pats) == 0 {
				dst[path] = []string{}
			} else {
				cp := make([]string, len(pats))
				copy(cp, pats)
				dst[path] = cp
			}
			continue
		}
		if len(existing) == 0 {
			continue
		}
		if len(pats) == 0 {
			dst[path] = []string{}
			continue
		}
		for _, p := range pats {
			dup := false
			for _, ep := range existing {
				if ep == p {
					dup = true
					break
				}
			}
			if !dup {
				existing = append(existing, p)
			}
		}
		dst[path] = existing
	}
}

type mysqlShapeNoiseSlot struct{}

type mysqlScopedNoiseEntry struct {
	at       time.Time
	lifetime models.Lifetime
	noise    map[string][]string
}

type mysqlNoiseWindowScope struct {
	outside    bool
	hasOpenWin bool
	startNano  int64
	endNano    int64
}

type mysqlShapeNoiseState struct {
	mu            sync.Mutex
	inFlight      chan struct{}
	inFlightKey   uint64
	armed         bool
	built         bool
	builtKey      uint64
	shapeNoise    map[mysqlWriteShapeKey]map[string][]string
	scopedEntries map[mysqlWriteShapeKey][]mysqlScopedNoiseEntry
	windowScope   mysqlNoiseWindowScope
	windowCache   map[mysqlWriteShapeKey]map[string][]string
}

func (s *mysqlShapeNoiseState) armWhenRestaged(mockDb integrations.MockMemDb) {
	s.mu.Lock()
	if s.armed {
		s.mu.Unlock()
		return
	}
	s.armed = true
	s.mu.Unlock()
	integrations.WhenRestaged(mockDb, mysqlShapeNoiseSlot{}, func() {
		s.mu.Lock()
		s.armed = false
		s.built = false
		s.builtKey = 0
		s.shapeNoise = nil
		s.scopedEntries = nil
		s.windowScope = mysqlNoiseWindowScope{}
		s.windowCache = nil
		s.mu.Unlock()
	})
}

// loadMySQLShapeReqBodyNoiseKeyed loads Spec.ReqBodyNoise indexed by statement
// shape using only the request-keyed mysqlReqBodyNoiseKey bucket when the store
// supports RangeRecordedSetByKeys, avoiding a full recorded-set decode on the
// first never-recorded call when no recordings carry ReqBodyNoise.
func loadMySQLShapeReqBodyNoiseKeyed(mockDb integrations.MockMemDb) (map[mysqlWriteShapeKey]map[string][]string, map[mysqlWriteShapeKey][]mysqlScopedNoiseEntry, bool) {
	if mockDb == nil {
		return nil, nil, true
	}
	v, kept := integrations.Keep(mockDb, mysqlShapeNoiseSlot{}, func() any {
		return &mysqlShapeNoiseState{}
	})
	var st *mysqlShapeNoiseState
	if kept {
		st, _ = v.(*mysqlShapeNoiseState)
	}
	curKey, curOK := mysqlKnownSetKey(mockDb)
	var flightCh chan struct{}
	if st != nil {
		for {
			st.mu.Lock()
			if st.built && curOK && curKey != 0 && curKey == st.builtKey && integrations.KeptGeneration(curKey) {
				out := st.shapeNoise
				scoped := st.scopedEntries
				st.mu.Unlock()
				return out, scoped, true
			}
			if curOK && curKey != 0 && integrations.KeptGeneration(curKey) {
				if st.inFlight != nil && st.inFlightKey == curKey {
					wait := st.inFlight
					st.mu.Unlock()
					<-wait
					curKey, curOK = mysqlKnownSetKey(mockDb)
					continue
				}
				flightCh = make(chan struct{})
				st.inFlight = flightCh
				st.inFlightKey = curKey
			}
			st.mu.Unlock()
			break
		}
		if flightCh != nil {
			defer func() {
				st.mu.Lock()
				if st.inFlight == flightCh {
					st.inFlight = nil
					st.inFlightKey = 0
				}
				st.mu.Unlock()
				close(flightCh)
			}()
		}
	}

	var shapeNoise map[mysqlWriteShapeKey]map[string][]string
	var scopedEntries map[mysqlWriteShapeKey][]mysqlScopedNoiseEntry
	loadErr := false
	usedIdx, keyErr := integrations.RangeRecordedSetByKeys(mockDb, models.MySQL, []string{mysqlReqBodyNoiseKey}, func(_ string, load func() (*models.Mock, error)) bool {
		m, lerr := load()
		if lerr != nil {
			loadErr = true
			return true
		}
		if m == nil || m.Kind != models.MySQL || len(m.Spec.ReqBodyNoise) == 0 || len(m.Spec.MySQLRequests) == 0 {
			return true
		}
		at := models.PlaceOf(m)
		lt := m.TestModeInfo.Lifetime
		for j := range m.Spec.MySQLRequests {
			rq := &m.Spec.MySQLRequests[j].PacketBundle
			key, kOK := mysqlRequestBundleShapeKey(rq)
			if !kOK {
				continue
			}
			if shapeNoise == nil {
				shapeNoise = make(map[mysqlWriteShapeKey]map[string][]string, 4)
			}
			dst := shapeNoise[key]
			if dst == nil {
				dst = make(map[string][]string, len(m.Spec.ReqBodyNoise))
				shapeNoise[key] = dst
			}
			mergeMySQLReqBodyNoise(dst, m.Spec.ReqBodyNoise)
			if scopedEntries == nil {
				scopedEntries = make(map[mysqlWriteShapeKey][]mysqlScopedNoiseEntry, 4)
			}
			noiseCopy := make(map[string][]string, len(m.Spec.ReqBodyNoise))
			mergeMySQLReqBodyNoise(noiseCopy, m.Spec.ReqBodyNoise)
			scopedEntries[key] = append(scopedEntries[key], mysqlScopedNoiseEntry{
				at:       at,
				lifetime: lt,
				noise:    noiseCopy,
			})
		}
		return true
	})
	if !usedIdx || keyErr != nil {
		return nil, nil, false
	}
	if st != nil && !loadErr {
		afterKey, afterOK := mysqlKnownSetKey(mockDb)
		shouldArm := false
		if curOK && afterOK && curKey != 0 && afterKey == curKey && integrations.KeptGeneration(curKey) {
			st.mu.Lock()
			if !st.built || st.builtKey != curKey {
				st.shapeNoise = shapeNoise
				st.scopedEntries = scopedEntries
				st.builtKey = curKey
				st.built = true
				st.windowScope = mysqlNoiseWindowScope{}
				st.windowCache = nil
				shouldArm = true
			} else {
				shapeNoise = st.shapeNoise
				scopedEntries = st.scopedEntries
			}
			st.mu.Unlock()
		}
		if shouldArm {
			st.armWhenRestaged(mockDb)
		}
	}
	return shapeNoise, scopedEntries, true
}

// lookupMySQLShapeReqBodyNoise returns the union of Spec.ReqBodyNoise across
// staged recordings of the same MySQL statement shape visible to the current
// test or outside scope. A marked recording belonging to another recorded test
// window never contributes shape noise outside its own test.
func lookupMySQLShapeReqBodyNoise(mockDb integrations.MockMemDb, reqType, shape string, extraMocks []*models.Mock) map[string][]string {
	if shape == "" || (mockDb == nil && len(extraMocks) == 0) {
		return nil
	}
	key := mysqlWriteShapeKey{reqType: reqType, shape: shape}
	shapeNoise, scopedEntries, keyedOK := loadMySQLShapeReqBodyNoiseKeyed(mockDb)
	if !keyedOK {
		lu := loadMySQLSetExactLookup(mockDb)
		shapeNoise = lu.shapeNoise
		scopedEntries = lu.scopedNoiseEntries
	}
	var base map[string][]string
	if entries := scopedEntries[key]; len(entries) > 0 && mockDb != nil {
		outside := !mockDb.IsTestWindowActive()
		_, sched, _, hasOpenWin, openWin := mysqlCurrentOpenTestWindow(mockDb, outside)
		if sched != nil {
			scopeKey := mysqlNoiseWindowScope{
				outside:    outside,
				hasOpenWin: hasOpenWin,
			}
			if hasOpenWin {
				scopeKey.startNano = openWin.Start.UnixNano()
				scopeKey.endNano = openWin.End.UnixNano()
			}
			var st *mysqlShapeNoiseState
			curKey, curOK := mysqlKnownSetKey(mockDb)
			if curOK && curKey != 0 && integrations.KeptGeneration(curKey) {
				if v, kept := integrations.Keep(mockDb, mysqlShapeNoiseSlot{}, func() any {
					return &mysqlShapeNoiseState{}
				}); kept {
					st, _ = v.(*mysqlShapeNoiseState)
				}
			}
			cachedHit := false
			if st != nil {
				st.mu.Lock()
				if st.built && st.builtKey == curKey && st.windowCache != nil && st.windowScope == scopeKey {
					base, cachedHit = st.windowCache[key]
				}
				st.mu.Unlock()
			}
			if !cachedHit {
				for _, ent := range entries {
					if ent.lifetime != models.LifetimeSession && ent.lifetime != models.LifetimeConnection &&
						!ent.at.IsZero() && sched.Contains(ent.at) {
						if outside || (hasOpenWin && (ent.at.Before(openWin.Start) || ent.at.After(openWin.End))) {
							continue
						}
					}
					if base == nil {
						base = make(map[string][]string, len(ent.noise))
					}
					mergeMySQLReqBodyNoise(base, ent.noise)
				}
				if st != nil {
					st.mu.Lock()
					if st.built && st.builtKey == curKey {
						if st.windowCache == nil || st.windowScope != scopeKey {
							st.windowScope = scopeKey
							st.windowCache = make(map[mysqlWriteShapeKey]map[string][]string, 4)
						}
						st.windowCache[key] = base
					}
					st.mu.Unlock()
				}
			}
		} else {
			base = shapeNoise[key]
		}
	} else {
		base = shapeNoise[key]
	}
	if len(extraMocks) == 0 {
		return base
	}
	var merged map[string][]string
	outside := mockDb != nil && !mockDb.IsTestWindowActive()
	for _, m := range extraMocks {
		if m == nil || m.Kind != models.MySQL || len(m.Spec.ReqBodyNoise) == 0 {
			continue
		}
		if mockDb != nil && mysqlMockBelongsToOtherTestForDB(mockDb, m, outside) {
			continue
		}
		if merged == nil {
			merged = make(map[string][]string, len(base)+len(m.Spec.ReqBodyNoise))
			mergeMySQLReqBodyNoise(merged, base)
		}
		mergeMySQLReqBodyNoise(merged, m.Spec.ReqBodyNoise)
	}
	if merged != nil {
		return merged
	}
	return base
}
