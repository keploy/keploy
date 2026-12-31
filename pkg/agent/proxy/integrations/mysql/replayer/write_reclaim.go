package replayer

import (
	"context"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

const (
	mysqlWordSkeletonMaxScanBytes = 2048
	mysqlWordSkeletonMaxTokens    = 64
	mysqlMaxTakenByOtherWords     = 256
)

func isMySQLWordTokenByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

// mysqlExtractFixedWordSkeleton extracts the lowercased sequence of real fixed
// words from s (ASCII letters only, length >= 4, not all hex) in a single pass
// with zero regular expressions. Tokens containing digits, underscores, or
// hyphens (timestamps, UUIDs, dates, IDs, numbers) or composed solely of hex
// letters (a-f) are skipped.
func mysqlExtractFixedWordSkeleton(s string) string {
	if s == "" {
		return ""
	}
	var sb strings.Builder
	kept := 0
	i := 0
	n := len(s)
	for i < n && i < mysqlWordSkeletonMaxScanBytes && kept < mysqlWordSkeletonMaxTokens {
		if isMySQLWordTokenByte(s[i]) {
			start := i
			allLetters := true
			allHex := true
			for i < n && isMySQLWordTokenByte(s[i]) {
				b := s[i]
				isLetter := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
				if !isLetter {
					allLetters = false
				}
				isHex := (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
				if !isHex {
					allHex = false
				}
				i++
			}
			if allLetters && i-start >= 4 && !allHex {
				if kept > 0 {
					sb.WriteByte(' ')
				}
				for j := start; j < i; j++ {
					sb.WriteByte(s[j] | 0x20)
				}
				kept++
			}
			continue
		}
		i++
	}
	return sb.String()
}

func mysqlWordSkeletonFromSlots(vals []string) string {
	if len(vals) == 0 {
		return ""
	}
	var sb strings.Builder
	wrote := false
	for i, raw := range vals {
		clean := unquoteSQLLiteral(strings.TrimPrefix(raw, mysqlSlotBytesPrefix))
		if clean == "" || mysqlValueLooksLikeClockDateOrTime(clean) {
			continue
		}
		sk := mysqlExtractFixedWordSkeleton(clean)
		if sk == "" {
			continue
		}
		if wrote {
			sb.WriteByte('\x00')
		}
		sb.WriteByte(byte('0' + (i % 10)))
		sb.WriteByte(':')
		sb.WriteString(sk)
		wrote = true
	}
	return sb.String()
}

func mysqlWriteWordSkeletonMock(m *models.Mock, reqType string, expectedLen int) string {
	vals, ok := extractMySQLMockSlotScalars(m, reqType, expectedLen)
	if !ok {
		return ""
	}
	return mysqlWordSkeletonFromSlots(vals)
}

// mysqlNonTxWriteBlocksInTxOwn reports whether a non-transactional live write
// during an open test must skip an own write recording that ran inside a
// transaction (SERVER_STATUS_IN_TRANS set on a real non-zero status_flags).
// Only skips when a background write of the same SQL shape is recorded in the
// set so an isolated transactional test whose live InTx drifted (e.g. from a
// session-scoped @@session read) still answers with its own write.
func mysqlMockIsWriteCmd(m *models.Mock) bool {
	if m == nil || len(m.Spec.MySQLRequests) == 0 || m.Spec.MySQLRequests[0].Header == nil {
		return false
	}
	r := m.Spec.MySQLRequests[0]
	switch r.Header.Type {
	case comQuery:
		qp, _ := r.Message.(*mysql.QueryPacket)
		return qp != nil && qp.Query != "" && !sqlIsReadOnly(qp.Query)
	case comStmtExecute:
		q := r.StoredQuery()
		return q == "" || !sqlIsReadOnly(q)
	default:
		return false
	}
}

func mysqlNonTxWriteBlocksInTxOwn(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	decodeCtx *wire.DecodeContext,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	m *models.Mock,
) bool {
	if decodeCtx == nil || decodeCtx.InTx || m == nil || txControlOf(req) != txNone {
		return false
	}
	if !mysqlCommandIsWrite(req, decodeCtx) || !mysqlMockIsWriteCmd(m) {
		return false
	}
	status, known := answeredStatus(m)
	if !known || status == 0 || status&serverStatusInTrans == 0 {
		return false
	}
	if mockDb == nil || liveSQL == "" {
		return false
	}
	shapeKey, ok := mysqlWriteShapeOfLive(req, liveSQL, liveStatementParams)
	if !ok {
		return false
	}
	bgIdx := getMySQLBgWriteIndex(mockDb)
	return bgIdx != nil && bgIdx.hasShape(ctx, mockDb, gate, shapeKey)
}

// mysqlBgWordSkeletonBlocksOwnWrite reports whether a live write during an
// open test carries a fixed-word skeleton matching a recorded outside or
// background write of the same SQL shape while differing from the own test's
// write recording's fixed-word skeleton. This keeps a background writer
// running in the same transaction mode (e.g. a JPA/Spring scheduled task
// using SET autocommit=0) from stealing a request's own write recording.
func mysqlBgWordSkeletonBlocksOwnWrite(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	decodeCtx *wire.DecodeContext,
	m *models.Mock,
) bool {
	if mockDb == nil || m == nil || req.Header == nil || liveSQL == "" || sqlIsReadOnly(liveSQL) {
		return false
	}
	if !mysqlMockIsWriteCmd(m) {
		return false
	}
	if req.Header.Type != comQuery && req.Header.Type != comStmtExecute {
		return false
	}
	if integrations.IsOutsideTest(mockDb) || integrations.MockReplaySession(mockDb) || isMySQLLearnRound(ctx) {
		return false
	}
	if !mysqlCommandIsWrite(req, decodeCtx) {
		return false
	}
	// Check live vs own-recording fixed-word skeletons BEFORE consulting the
	// background write index: when the live write has no fixed-word slots or
	// carries the same fixed-word skeleton as the test's own recording, no
	// outside write can block it.
	liveVals, ok := extractMySQLLiveSlotScalars(req, liveSQL, liveStatementParams)
	if !ok || len(liveVals) == 0 {
		return false
	}
	liveSkel := mysqlWordSkeletonFromSlots(liveVals)
	if liveSkel == "" {
		return false
	}
	recSkel := mysqlWriteWordSkeletonMock(m, req.Header.Type, len(liveVals))
	if recSkel == "" || recSkel == liveSkel {
		return false
	}
	shapeKey, ok := mysqlWriteShapeOfLive(req, liveSQL, liveStatementParams)
	if !ok {
		return false
	}
	bgIdx := getMySQLBgWriteIndex(mockDb)
	if bgIdx == nil {
		return false
	}
	skels := bgIdx.wordSkeletonsFor(ctx, mockDb, gate, shapeKey)
	if len(skels) == 0 {
		return false
	}
	_, isBg := skels[liveSkel]
	return isBg
}

// noteMySQLOwnWriteServedWords records an open test's own write mock when it
// was consumed by a live write carrying a DIFFERENT fixed-word skeleton (e.g.
// a background scheduler heartbeat consuming a request's audit-order write).
// Never stashes when skeletons match, so duplicate identical writes remain
// refused.
func noteMySQLOwnWriteServedWords(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	servedMock *models.Mock,
) {
	if mockDb == nil || servedMock == nil || servedMock.Name == "" || servedMock.TestModeInfo.Concurrent {
		return
	}
	if req.Header == nil || (req.Header.Type != comQuery && req.Header.Type != comStmtExecute) {
		return
	}
	if liveSQL == "" || sqlIsReadOnly(liveSQL) {
		return
	}
	liveVals, ok := extractMySQLLiveSlotScalars(req, liveSQL, liveStatementParams)
	if !ok || len(liveVals) == 0 {
		return
	}
	liveSkel := mysqlWordSkeletonFromSlots(liveVals)
	recSkel := mysqlWriteWordSkeletonMock(servedMock, req.Header.Type, len(liveVals))
	if liveSkel == "" || recSkel == "" || liveSkel == recSkel {
		return
	}
	testKey, hasKey := activeMaskedPairTestKey(mockDb)
	if !hasKey {
		return
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return
	}
	st.mu.Lock()
	armRestage, stale := st.resetIfTestChangedLocked(testKey)
	if !stale && len(st.takenByOtherWords) < mysqlMaxTakenByOtherWords {
		dup := false
		for _, prev := range st.takenByOtherWords {
			if prev != nil && prev.Name == servedMock.Name {
				dup = true
				break
			}
		}
		if !dup {
			st.takenByOtherWords = append(st.takenByOtherWords, servedMock)
		}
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
}

// tryReclaimMySQLStolenOwnWrite checks whether an open test's own write
// recording was earlier consumed by a different-words call (e.g. a scheduler
// heartbeat in the same transaction mode) and matches this live write with the
// exact same SQL shape, auth, fixed-word skeleton, and clean dynamicval checks.
// Each stolen recording is reclaimed at most once per test with one Info notice
// per set.
func tryReclaimMySQLStolenOwnWrite(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	decodeCtx *wire.DecodeContext,
) *models.Mock {
	if mockDb == nil || gate == nil || req.Header == nil || liveSQL == "" || sqlIsReadOnly(liveSQL) || integrations.MockReplaySession(mockDb) {
		return nil
	}
	if req.Header.Type != comQuery && req.Header.Type != comStmtExecute {
		return nil
	}
	testKey, hasKey := activeMaskedPairTestKey(mockDb)
	if !hasKey {
		return nil
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return nil
	}
	st.mu.Lock()
	if st.activeKey != testKey || len(st.takenByOtherWords) == 0 {
		st.mu.Unlock()
		return nil
	}
	cands := make([]*models.Mock, 0, len(st.takenByOtherWords))
	for _, m := range st.takenByOtherWords {
		if m == nil || m.Name == "" || m.TestModeInfo.Concurrent || len(m.Spec.MySQLResponses) == 0 {
			continue
		}
		if _, done := st.reclaimedOnce[m.Name]; done {
			continue
		}
		cands = append(cands, m)
	}
	st.mu.Unlock()
	if len(cands) == 0 {
		return nil
	}

	liveShape, shapeOK := mysqlWriteShapeOfLive(req, liveSQL, liveStatementParams)
	if !shapeOK {
		return nil
	}
	liveVals, ok := extractMySQLLiveSlotScalars(req, liveSQL, liveStatementParams)
	if !ok || len(liveVals) == 0 {
		return nil
	}
	liveSkel := mysqlWordSkeletonFromSlots(liveVals)
	if liveSkel == "" {
		return nil
	}
	alwaysOwn := func(*models.Mock) bool { return true }
	for _, m := range cands {
		if ctx != nil && ctx.Err() != nil {
			return nil
		}
		if f, _, _ := mysqlOwnAuthRefusalDiff(mockDb, m, decodeCtx); f != "" {
			continue
		}
		if mysqlNonTxWriteBlocksInTxOwn(ctx, mockDb, gate, decodeCtx, req, liveSQL, liveStatementParams, m) {
			continue
		}
		recShape, rOK := mysqlWriteShapeOfMock(m, gate)
		if !rOK || recShape != liveShape {
			continue
		}
		recSkel := mysqlWriteWordSkeletonMock(m, req.Header.Type, len(liveVals))
		if recSkel == "" || recSkel != liveSkel {
			continue
		}
		verdicts := make(map[*models.Mock]gateVerdict, 1)
		pick := pickExcusedMySQLMockWithOpts(ctx, logger, mockDb, gate, &verdicts, nil, []*models.Mock{m}, alwaysOwn, liveSQL, req, false, true)
		if pick.mock != m {
			continue
		}
		claimed := false
		st.mu.Lock()
		if st.activeKey == testKey {
			if st.reclaimedOnce == nil {
				st.reclaimedOnce = make(map[string]struct{}, 4)
			}
			if _, done := st.reclaimedOnce[m.Name]; !done {
				st.reclaimedOnce[m.Name] = struct{}{}
				claimed = true
			}
		}
		st.mu.Unlock()
		if !claimed {
			continue
		}
		if logger != nil && markMySQLDynamicNoticeOnce(logger, mockDb, "reclaim_stolen_own_write") {
			logger.Info("mysql replay notice: reclaimed own write recording taken earlier by another call",
				zap.String("mock", m.Name),
				zap.String("statement", sqlLogShape(liveSQL)))
		}
		return m
	}
	return nil
}
