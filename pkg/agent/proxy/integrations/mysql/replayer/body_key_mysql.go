package replayer

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

var mysqlBodyKeyStats integrations.BodyKeyStats

// MySQLBodyKeyStatsForTest returns cumulative MySQL body-key index counters for tests.
func MySQLBodyKeyStatsForTest() (builds, hits, misses, fallbacks, loads int64) {
	return mysqlBodyKeyStats.Builds.Load(),
		mysqlBodyKeyStats.KeyHits.Load(),
		mysqlBodyKeyStats.KeyMisses.Load(),
		mysqlBodyKeyStats.FallbackCalls.Load(),
		mysqlBodyKeyStats.CandidateLoads.Load()
}

func isMySQLBodyKeyPerCallRequestKey(k string) bool {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "nonce", "trace", "trace_id", "traceid", "span", "span_id", "spanid",
		"request_id", "requestid", "req_id", "reqid",
		"correlation_id", "correlationid", "idempotency_key", "idempotencykey":
		return true
	}
	return false
}

func mysqlBodyKeyJSONOpts() integrations.BodyKeyJSONOpts {
	return integrations.BodyKeyJSONOpts{
		IsDynamicKey: isMySQLBodyKeyPerCallRequestKey,
		IsDateValue: func(_, val string) bool {
			if mysqlValueLooksLikeClockDateOrTime(val) {
				return true
			}
			if _, ok := parseMySQLCalendarDate(val); ok {
				return true
			}
			return false
		},
		IsWeekdayValue: func(_, val string) bool {
			return isMySQLWeekdayName(val)
		},
	}
}

func mysqlLiveSlotsHaveCompound(slots []integrations.ShapeBucketSlot) bool {
	for _, sl := range slots {
		if sl.IsNullOrAbsent {
			continue
		}
		tr := strings.TrimSpace(sl.Value)
		if !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
			return true
		}
	}
	return false
}

func mysqlBodyKeyRawSlotsFromRec(m *models.Mock) (rawVals []string, isNulls []bool, colNames []string, hasCompound bool, ok bool) {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return nil, nil, nil, false, false
	}
	req := m.Spec.MySQLRequests[0]
	if req.Header == nil {
		return nil, nil, nil, false, false
	}
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || len(qp.Parameters) > 0 {
			return nil, nil, nil, false, false
		}
		sqlText := qp.Query
		if id := sqlStatementIdentity(sqlText); id != "" {
			sqlText = id
		}
		shape := extractQueryShape(sqlText)
		if shape == nil || !shape.ok || len(shape.literals) == 0 {
			return nil, nil, nil, false, false
		}
		fnames := extractSQLValueFieldNames(sqlText)
		n := len(shape.literals)
		rawVals = make([]string, n)
		isNulls = make([]bool, n)
		colNames = make([]string, n)
		for k, lit := range shape.literals {
			if k < len(fnames.litCols) {
				colNames[k] = fnames.litCols[k]
			}
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[k] = true
				continue
			}
			rv := unquoteSQLLiteral(lit)
			rawVals[k] = rv
			if tr := strings.TrimSpace(rv); !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
				hasCompound = true
			}
		}
		return rawVals, isNulls, colNames, hasCompound, true

	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return nil, nil, nil, false, false
		}
		recSQL := strings.TrimSpace(req.StoredQuery())
		if recSQL == "" {
			return nil, nil, nil, false, false
		}
		params := executeOwnParameters(ep, -1)
		fnames := extractSQLValueFieldNames(recSQL)
		var litShape *queryShape
		if id := sqlStatementIdentity(recSQL); id != "" && maskSQLLiterals(id) != id {
			if sh := extractQueryShape(id); sh != nil && sh.ok && len(sh.literals) > 0 {
				litShape = sh
			}
		}
		litN := 0
		if litShape != nil {
			litN = len(litShape.literals)
		}
		totalN := len(params) + litN
		if totalN == 0 {
			return nil, nil, nil, false, false
		}
		rawVals = make([]string, totalN)
		isNulls = make([]bool, totalN)
		colNames = make([]string, totalN)
		for k, p := range params {
			if k < len(fnames.paramCols) {
				colNames[k] = fnames.paramCols[k]
			}
			raw, isNull, _, okP := mysqlExtractParamSlotRaw(p.Value)
			if !okP {
				return nil, nil, nil, false, false
			}
			if isNull {
				isNulls[k] = true
				continue
			}
			rawVals[k] = raw
			if tr := strings.TrimSpace(raw); !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
				hasCompound = true
			}
		}
		for li := 0; li < litN; li++ {
			k := len(params) + li
			if li < len(fnames.litCols) {
				colNames[k] = fnames.litCols[li]
			}
			lit := litShape.literals[li]
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[k] = true
				continue
			}
			rv := unquoteSQLLiteral(lit)
			rawVals[k] = rv
			if tr := strings.TrimSpace(rv); !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
				hasCompound = true
			}
		}
		return rawVals, isNulls, colNames, hasCompound, true
	}
	return nil, nil, nil, false, false
}

func mysqlBodyKeyRawSlotsFromLive(req mysql.Request, liveSQL string, liveParams int) (rawVals []string, isNulls []bool, colNames []string, hasCompound bool, ok bool) {
	if req.Header == nil {
		return nil, nil, nil, false, false
	}
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || len(qp.Parameters) > 0 {
			return nil, nil, nil, false, false
		}
		sqlText := liveSQL
		if sqlText == "" {
			sqlText = qp.Query
		}
		if id := sqlStatementIdentity(sqlText); id != "" {
			sqlText = id
		}
		shape := extractQueryShape(sqlText)
		if shape == nil || !shape.ok || len(shape.literals) == 0 {
			return nil, nil, nil, false, false
		}
		fnames := extractSQLValueFieldNames(sqlText)
		n := len(shape.literals)
		rawVals = make([]string, n)
		isNulls = make([]bool, n)
		colNames = make([]string, n)
		for k, lit := range shape.literals {
			if k < len(fnames.litCols) {
				colNames[k] = fnames.litCols[k]
			}
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[k] = true
				continue
			}
			rv := unquoteSQLLiteral(lit)
			rawVals[k] = rv
			if tr := strings.TrimSpace(rv); !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
				hasCompound = true
			}
		}
		return rawVals, isNulls, colNames, hasCompound, true

	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil || liveSQL == "" {
			return nil, nil, nil, false, false
		}
		params := executeOwnParameters(ep, liveParams)
		n := len(params)
		fnames := extractSQLValueFieldNames(liveSQL)
		var litShape *queryShape
		if id := sqlStatementIdentity(liveSQL); id != "" && maskSQLLiterals(id) != id {
			if sh := extractQueryShape(id); sh != nil && sh.ok && len(sh.literals) > 0 {
				litShape = sh
			}
		}
		litN := 0
		if litShape != nil {
			litN = len(litShape.literals)
		}
		totalN := n + litN
		if totalN == 0 {
			return nil, nil, nil, false, false
		}
		rawVals = make([]string, totalN)
		isNulls = make([]bool, totalN)
		colNames = make([]string, totalN)
		for k, p := range params {
			if k < len(fnames.paramCols) {
				colNames[k] = fnames.paramCols[k]
			}
			raw, isNull, _, okP := mysqlExtractParamSlotRaw(p.Value)
			if !okP {
				return nil, nil, nil, false, false
			}
			if isNull {
				isNulls[k] = true
				continue
			}
			rawVals[k] = raw
			if tr := strings.TrimSpace(raw); !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
				hasCompound = true
			}
		}
		for li := 0; li < litN; li++ {
			k := n + li
			if li < len(fnames.litCols) {
				colNames[k] = fnames.litCols[li]
			}
			lit := litShape.literals[li]
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[k] = true
				continue
			}
			rv := unquoteSQLLiteral(lit)
			rawVals[k] = rv
			if tr := strings.TrimSpace(rv); !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
				hasCompound = true
			}
		}
		return rawVals, isNulls, colNames, hasCompound, true
	}
	return nil, nil, nil, false, false
}

func mysqlBodyKeyResponseHash(m *models.Mock) uint64 {
	if m == nil || len(m.Spec.MySQLResponses) == 0 {
		return 0
	}
	h := fnv.New64a()
	var cntBuf [4]byte
	binary.LittleEndian.PutUint32(cntBuf[:], uint32(len(m.Spec.MySQLResponses)))
	_, _ = h.Write(cntBuf[:])
	for i := range m.Spec.MySQLResponses {
		resp := &m.Spec.MySQLResponses[i]
		if resp.Header != nil {
			_, _ = h.Write([]byte(resp.Header.Type))
		}
		_, _ = h.Write([]byte{0})
		if resp.Payload != "" {
			_, _ = h.Write([]byte{'P'})
			_, _ = h.Write([]byte(resp.Payload))
			_, _ = h.Write([]byte{0})
			continue
		}
		switch msg := resp.Message.(type) {
		case *mysql.TextResultSet:
			if msg != nil {
				for _, col := range msg.Columns {
					if col != nil {
						_, _ = h.Write([]byte(col.Name))
						_, _ = h.Write([]byte{col.Type, 0})
					}
				}
				for _, row := range msg.Rows {
					if row == nil {
						continue
					}
					_, _ = h.Write([]byte{'R'})
					for _, val := range row.Values {
						_, _ = fmt.Fprint(h, val.Value)
						_, _ = h.Write([]byte{0})
					}
				}
			}
		case *mysql.BinaryProtocolResultSet:
			if msg != nil {
				for _, col := range msg.Columns {
					if col != nil {
						_, _ = h.Write([]byte(col.Name))
						_, _ = h.Write([]byte{col.Type, 0})
					}
				}
				for _, row := range msg.Rows {
					if row == nil {
						continue
					}
					_, _ = h.Write([]byte{'B'})
					for _, val := range row.Values {
						_, _ = fmt.Fprint(h, val.Value)
						_, _ = h.Write([]byte{0})
					}
				}
			}
		case *mysql.OKPacket:
			if msg != nil {
				var buf [16]byte
				binary.LittleEndian.PutUint64(buf[0:8], msg.AffectedRows)
				binary.LittleEndian.PutUint64(buf[8:16], msg.LastInsertID)
				_, _ = h.Write(buf[:])
				_, _ = h.Write([]byte(msg.Info))
			}
		case *mysql.ERRPacket:
			if msg != nil {
				var buf [2]byte
				binary.LittleEndian.PutUint16(buf[:], msg.ErrorCode)
				_, _ = h.Write(buf[:])
				_, _ = h.Write([]byte(msg.ErrorMessage))
			}
		}
		_, _ = h.Write([]byte{0xff})
	}
	return h.Sum64()
}

type mysqlBodyKeyComputed struct {
	primaryKey   [16]byte
	coarseKey    [16]byte
	dateWDHash   [32]byte
	rawHash      uint64
	hasNonOpaque bool
	ok           bool
}

func mysqlComputeBodyKeyFromSlots(
	shapeKey string,
	rawVals []string,
	isNulls []bool,
	colNames []string,
) mysqlBodyKeyComputed {
	opts := mysqlBodyKeyJSONOpts()
	hp := sha256.New()
	hc := sha256.New()
	dwH := sha256.New()
	rawH := fnv.New64a()

	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[0:4], uint32(len(rawVals)))

	_, _ = hp.Write([]byte("mybk1:"))
	_, _ = hp.Write([]byte(shapeKey))
	_, _ = hp.Write([]byte{0})
	_, _ = hp.Write(hdr[:])

	_, _ = hc.Write([]byte("mybk1:"))
	_, _ = hc.Write([]byte(shapeKey))
	_, _ = hc.Write([]byte{0})
	_, _ = hc.Write(hdr[:])

	_, _ = rawH.Write([]byte(shapeKey))
	_, _ = rawH.Write(hdr[:])

	nonOpaqueCount := 0
	var slotTagBuf [16]byte
	for k := range rawVals {
		if k < len(isNulls) && isNulls[k] {
			_, _ = hp.Write([]byte{'N', 0})
			_, _ = hc.Write([]byte{'N', 0})
			_, _ = rawH.Write([]byte{'N', 0})
			continue
		}
		rv := rawVals[k]
		tr := strings.TrimSpace(rv)
		_, _ = rawH.Write([]byte{'V'})
		_, _ = rawH.Write([]byte(tr))
		_, _ = rawH.Write([]byte{0})

		col := ""
		if k < len(colNames) {
			col = colNames[k]
		}
		if !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
			copy(slotTagBuf[:4], "jsn:")
			binary.LittleEndian.PutUint32(slotTagBuf[4:8], uint32(k))
			jr := integrations.ComputeCanonicalJSONBodyKey(slotTagBuf[:8], []byte(tr), opts)
			if !jr.OK {
				return mysqlBodyKeyComputed{}
			}
			_, _ = hp.Write([]byte{'J'})
			_, _ = hp.Write(jr.PrimaryKey[:])
			_, _ = hc.Write([]byte{'J'})
			_, _ = hc.Write(jr.CoarseKey[:])
			_, _ = dwH.Write(jr.DateWeekdayHash[:])
			nonOpaqueCount += jr.NonOpaqueIDCount
			continue
		}
		integrations.WriteCanonicalBodyKeyScalar(hp, dwH, col, tr, false, &nonOpaqueCount, opts)
		var dummy int
		integrations.WriteCanonicalBodyKeyScalar(hc, nil, col, tr, true, &dummy, opts)
	}

	var out mysqlBodyKeyComputed
	var psum, csum [32]byte
	hp.Sum(psum[:0])
	hc.Sum(csum[:0])
	dwH.Sum(out.dateWDHash[:0])
	copy(out.primaryKey[:], psum[:16])
	copy(out.coarseKey[:], csum[:16])
	out.rawHash = rawH.Sum64()
	out.hasNonOpaque = nonOpaqueCount > 0
	out.ok = true
	return out
}

func mysqlBodyKeyConfig(
	logger *zap.Logger,
	shapeKey string,
	viewTag string,
	isWrite bool,
	isHidden func(m *models.Mock) bool,
	sched *models.WindowSchedule,
	stream func(ctx context.Context, visit func(m *models.Mock) bool) error,
) integrations.BodyKeyConfig {
	return integrations.BodyKeyConfig{
		Kind:     models.MySQL,
		ViewTag:  viewTag,
		RouteKey: shapeKey,
		Stream:   stream,
		Stats:    &mysqlBodyKeyStats,
		Logger:   logger,
		Extract: func(m *models.Mock) integrations.BodyKeyExtracted {
			if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
				return integrations.BodyKeyExtracted{Skip: true}
			}
			if isHidden != nil && isHidden(m) {
				return integrations.BodyKeyExtracted{Skip: true}
			}
			var recUnix int64
			if at := models.PlaceOf(m); !at.IsZero() {
				recUnix = at.UnixNano()
			}
			if m.HasSpilledResponse() || mysqlMockHasRequestMaskOrNoise(m) {
				return integrations.BodyKeyExtracted{Marked: true, RecUnix: recUnix}
			}
			rawVals, isNulls, colNames, hasCompound, ok := mysqlBodyKeyRawSlotsFromRec(m)
			if !ok || !hasCompound {
				return integrations.BodyKeyExtracted{Unindexed: true, RecUnix: recUnix}
			}
			recDB, recUser := mysqlRecordedDBAndUser(m)
			loginHash := mysqlShapeBucketLoginHash(recDB, recUser)
			comp := mysqlComputeBodyKeyFromSlots(shapeKey, rawVals, isNulls, colNames)
			if !comp.ok {
				return integrations.BodyKeyExtracted{Unindexed: true, RecUnix: recUnix}
			}
			ext := integrations.BodyKeyExtracted{
				PrimaryKey:   comp.primaryKey,
				HasCoarseKey: true,
				CoarseKey:    comp.coarseKey,
				RawHash:      comp.rawHash,
				RecUnix:      recUnix,
			}
			if !isWrite {
				respHash := mysqlBodyKeyResponseHash(m)
				inTestWin := byte(0)
				if sched != nil {
					if at := models.PlaceOf(m); !at.IsZero() && sched.Contains(at) {
						inTestWin = 1
					}
				}
				th := sha256.New()
				_, _ = th.Write(comp.primaryKey[:])
				_, _ = th.Write(comp.dateWDHash[:])
				var tail [17]byte
				binary.LittleEndian.PutUint64(tail[0:8], loginHash)
				binary.LittleEndian.PutUint64(tail[8:16], respHash)
				tail[16] = inTestWin
				_, _ = th.Write(tail[:])
				th.Sum(ext.TemplateHash[:0])
				ext.HasTemplateHash = true
			}
			return ext
		},
	}
}

func tryMySQLBodyKeyNarrow(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	bkCfg integrations.BodyKeyConfig,
	req mysql.Request,
	liveSQL string,
	liveParams int,
	loginHash uint64,
	isSpent func(string) bool,
	isHidden func(m *models.Mock) bool,
	hydrateOne func(string) (*models.Mock, error),
) ([]*models.Mock, bool) {
	if mockDb == nil || hydrateOne == nil || bkCfg.RouteKey == "" {
		return nil, false
	}
	rawVals, isNulls, colNames, hasCompound, ok := mysqlBodyKeyRawSlotsFromLive(req, liveSQL, liveParams)
	if !ok || !hasCompound {
		return nil, false
	}
	_ = loginHash
	comp := mysqlComputeBodyKeyFromSlots(bkCfg.RouteKey, rawVals, isNulls, colNames)
	if !comp.ok {
		return nil, false
	}

	bkIdx, cached := integrations.GetBodyKeyIndex(mockDb, bkCfg)
	if !cached {
		var err error
		bkIdx, cached, err = integrations.LoadBodyKeyIndex(ctx, mockDb, bkCfg)
		if err != nil || !cached || bkIdx == nil {
			return nil, false
		}
	}

	q := integrations.BodyKeyQuery{
		PrimaryKey:  comp.primaryKey,
		HasRawHash:  true,
		RawHash:     comp.rawHash,
		AllowCoarse: true,
		CoarseKey:   comp.coarseKey,
	}
	res := bkIdx.Lookup(q, isSpent, &mysqlBodyKeyStats, logger)
	if res.Fallback {
		return nil, false
	}

	positions := make([]uint32, 0, len(res.ExactCandidatePositions)+len(res.CandidatePositions)+len(res.MarkedPositions)+len(res.UnindexedPositions)+1)
	positions = append(positions, res.ExactCandidatePositions...)
	positions = append(positions, res.CandidatePositions...)
	positions = append(positions, res.MarkedPositions...)
	positions = append(positions, res.UnindexedPositions...)
	if !res.HitPrimary && len(res.CandidatePositions) == 0 && res.HasCoarsePos {
		positions = append(positions, res.CoarseEarliestPos)
	}
	if len(positions) == 0 {
		return nil, true
	}

	loaded, truncated, err := integrations.LoadBodyKeyCandidates(ctx, mockDb, bkIdx, positions, integrations.BodyKeyLoadOpts{
		Limit:             integrations.MaxBodyKeyLoadLimit,
		PresentPauseFirst: true,
		Hydrate:           hydrateOne,
		Stats:             &mysqlBodyKeyStats,
	})
	if err != nil || truncated {
		return nil, false
	}
	var out []*models.Mock
	if isHidden == nil {
		out = loaded
	} else {
		out = make([]*models.Mock, 0, len(loaded))
		for _, m := range loaded {
			if m != nil && !isHidden(m) {
				out = append(out, m)
			}
		}
	}
	if isSpent != nil && len(out) > 1 {
		out = orderMySQLBodyKeyReadCandidates(mockDb, out, isSpent)
	}
	return out, true
}

// orderMySQLBodyKeyReadCandidates orders narrowed repeatable-read candidates so
// unused recordings in the present pause come first (earliest-recorded order),
// followed by spent recordings in the present pause (latest-recorded first so
// K+1 polls repeat the final state rather than wrapping to the earliest), then
// unused recordings from other pauses (earliest-recorded order), and finally
// spent recordings from other pauses (latest-recorded first).
func orderMySQLBodyKeyReadCandidates(
	mockDb integrations.MockMemDb,
	cands []*models.Mock,
	isSpent func(string) bool,
) []*models.Mock {
	curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
	var unusedPres, usedPres, unusedOther, usedOther []*models.Mock
	for _, m := range cands {
		if m == nil {
			continue
		}
		inPres := !hasSched
		if hasSched {
			if rp, ok := integrations.RecordingPauseIndex(sched, m); ok && rp == curPause {
				inPres = true
			}
		}
		spent := isSpent(m.Name)
		switch {
		case inPres && !spent:
			unusedPres = append(unusedPres, m)
		case inPres && spent:
			usedPres = append(usedPres, m)
		case !spent:
			unusedOther = append(unusedOther, m)
		default:
			usedOther = append(usedOther, m)
		}
	}
	reverseMocks := func(s []*models.Mock) {
		for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
			s[i], s[j] = s[j], s[i]
		}
	}
	reverseMocks(usedPres)
	reverseMocks(usedOther)
	out := make([]*models.Mock, 0, len(cands))
	out = append(out, unusedPres...)
	out = append(out, usedPres...)
	out = append(out, unusedOther...)
	out = append(out, usedOther...)
	return out
}
