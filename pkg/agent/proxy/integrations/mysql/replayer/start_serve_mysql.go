package replayer

import (
	"context"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func mysqlExtractStartWHOSetFromSlots(
	isQuery bool,
	rawVals []string,
	isNulls []bool,
	cols []string,
	m *models.Mock,
	pRed redactedPlaces,
) mocknoise.StartWHOSet {
	dups := mysqlWhoBuildColDups(cols)
	var places []mocknoise.StartWHOPlace
	var rpm *mocknoise.RequestPlaceMatcher
	piiRaw := ""
	if m != nil {
		if m.Spec.Metadata != nil {
			piiRaw = m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey]
		}
		if len(m.Noise) > 0 || len(m.Spec.ReqBodyNoise) > 0 || piiRaw != "" || models.MockHasPIIMaskedValues(m) {
			rpm = mocknoise.NewRequestPlaceMatcher(m)
		}
	}

	for i, rv := range rawVals {
		if isNulls[i] {
			continue
		}
		colName := ""
		if i < len(cols) {
			colName = cols[i]
		}
		trimmed := strings.TrimSpace(rv)
		if trimmed == "" {
			continue
		}
		if mysqlWhoLooksLikeJSON(trimmed) {
			jp := mysqlWhoJSONPrefix(isQuery, i, colName, dups)
			sub := integrations.ExtractStartWHOFromJSON([]byte(trimmed), integrations.JSONWHOExtractOptions{
				PathPrefix:   jp,
				MockKind:     models.MySQL,
				PlaceMatcher: rpm,
				PIIFieldsRaw: piiRaw,
			})
			if !sub.Complete {
				return mocknoise.StartWHOSet{Complete: false}
			}
			places = append(places, sub.Places...)
			continue
		}
		sf := mysqlWhoSlotField(isQuery, i, colName, dups)
		isWho := mocknoise.IsWHOField(colName) || mocknoise.IsWHOField(sf) ||
			strings.Contains(trimmed, "@") || mocknoise.IsWHOValuePrefix(trimmed)
		if !isWho {
			continue
		}
		if mysqlPlaceRedactsSlot(pRed, isQuery, i) || mysqlWhoRedactedPlaceholder(trimmed) {
			return mocknoise.StartWHOSet{Complete: false}
		}
		if rpm != nil && (rpm.IsWholeRequestUnclear() || rpm.IsPlaceMasked(sf, trimmed)) {
			return mocknoise.StartWHOSet{Complete: false}
		}
		places = append(places, mocknoise.StartWHOPlace{
			Path:  sf,
			Value: trimmed,
		})
	}
	return mocknoise.StartWHOSet{
		Places:   places,
		Complete: true,
	}
}

func mysqlExtractStartWHOSetLive(req mysql.Request, liveID string, liveParams int) mocknoise.StartWHOSet {
	var emptyRed redactedPlaces
	if req.Header == nil || liveID == "" {
		return mocknoise.StartWHOSet{Complete: false}
	}
	fnames := extractSQLValueFieldNames(liveID)
	switch req.Header.Type {
	case comQuery:
		shape := extractQueryShape(liveID)
		if shape == nil || !shape.ok {
			return mocknoise.StartWHOSet{Complete: false}
		}
		rawVals := make([]string, len(shape.literals))
		isNulls := make([]bool, len(shape.literals))
		for i, lit := range shape.literals {
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[i] = true
			} else {
				rawVals[i] = unquoteSQLLiteral(lit)
			}
		}
		return mysqlExtractStartWHOSetFromSlots(true, rawVals, isNulls, fnames.litCols, nil, emptyRed)
	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return mocknoise.StartWHOSet{Complete: false}
		}
		params := executeOwnParameters(ep, liveParams)
		rawVals := make([]string, len(params))
		isNulls := make([]bool, len(params))
		for i, p := range params {
			rv, isN, _, rOK := mysqlExtractParamSlotRaw(p.Value)
			if !rOK {
				return mocknoise.StartWHOSet{Complete: false}
			}
			if isN {
				isNulls[i] = true
			} else {
				rawVals[i] = mysqlWhoDecodeWireValue(false, rv)
			}
		}
		return mysqlExtractStartWHOSetFromSlots(false, rawVals, isNulls, fnames.paramCols, nil, emptyRed)
	default:
		return mocknoise.StartWHOSet{Complete: true}
	}
}

func mysqlExtractStartWHOSetMock(m *models.Mock) mocknoise.StartWHOSet {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
		return mocknoise.StartWHOSet{Complete: false}
	}
	pRed := placesOf(m)
	if pRed.whole || pRed.statement || pRed.everyParam {
		return mocknoise.StartWHOSet{Complete: false}
	}
	r := &m.Spec.MySQLRequests[0]
	if r.Header == nil {
		return mocknoise.StartWHOSet{Complete: false}
	}
	switch r.Header.Type {
	case comQuery:
		qp, ok := r.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || qp.Query == "" {
			return mocknoise.StartWHOSet{Complete: false}
		}
		sqlID := sqlStatementIdentity(qp.Query)
		shape := extractQueryShape(sqlID)
		if shape == nil || !shape.ok {
			return mocknoise.StartWHOSet{Complete: false}
		}
		fnames := extractSQLValueFieldNames(sqlID)
		rawVals := make([]string, len(shape.literals))
		isNulls := make([]bool, len(shape.literals))
		for i, lit := range shape.literals {
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[i] = true
			} else {
				rawVals[i] = unquoteSQLLiteral(lit)
			}
		}
		return mysqlExtractStartWHOSetFromSlots(true, rawVals, isNulls, fnames.litCols, m, pRed)
	case comStmtExecute:
		ep, ok := r.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return mocknoise.StartWHOSet{Complete: false}
		}
		sqlText := r.StoredQuery()
		if sqlText == "" {
			return mocknoise.StartWHOSet{Complete: false}
		}
		sqlID := sqlStatementIdentity(sqlText)
		fnames := extractSQLValueFieldNames(sqlID)
		rawVals := make([]string, len(ep.Parameters))
		isNulls := make([]bool, len(ep.Parameters))
		for i, p := range ep.Parameters {
			rv, isN, _, rOK := mysqlExtractParamSlotRaw(p.Value)
			if !rOK {
				return mocknoise.StartWHOSet{Complete: false}
			}
			if isN {
				isNulls[i] = true
			} else {
				rawVals[i] = mysqlWhoDecodeWireValue(false, rv)
			}
		}
		return mysqlExtractStartWHOSetFromSlots(false, rawVals, isNulls, fnames.paramCols, m, pRed)
	default:
		return mocknoise.StartWHOSet{Complete: true}
	}
}

// tryMySQLStartServe routes app-start COM_QUERY / COM_STMT_EXECUTE lookups
// through shared mocknoise.StartServe (keyed O(1) exact/scalar lookup with
// strict WHO-place agreement and atomic claim).
func tryMySQLStartServe(
	ctx context.Context,
	logger *zap.Logger,
	req mysql.Request,
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	isWriteCmd bool,
	liveID string,
	liveParams int,
	matchReqIdx func(*models.Mock) (int, bool),
	served *servedRecording,
) (*mysql.Response, bool) {
	if req.Header == nil || (req.Header.Type != comQuery && req.Header.Type != comStmtExecute) || liveID == "" {
		return nil, false
	}
	idx := integrations.StartServeIndexFor(mockDb, models.MySQL)
	if idx == nil {
		return nil, false
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	var (
		exactKey string
		keys     []string
		shapeKey string
	)
	if req.Header.Type == comQuery {
		exactKey = winKeyQueryExact + liveID
		shapeKey = "mysql|start|q|" + strings.ToLower(strings.TrimSpace(liveDB)) + "|" + strings.ToLower(strings.TrimSpace(liveUser)) + "|" + maskSQLLiterals(liveID)
		keys = append(keys, mysqlQueryLiteralSubKeys(liveID)...)
	} else {
		exactKey = winKeyExecExact + liveID
		shapeKey = "mysql|start|e|" + strings.ToLower(strings.TrimSpace(liveDB)) + "|" + strings.ToLower(strings.TrimSpace(liveUser)) + "|" + liveID
		if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
			keys = append(keys, mysqlExecParamSubKeys(liveID, executeOwnParameters(ep, liveParams))...)
		}
	}

	liveWHO := mysqlExtractStartWHOSetLive(req, liveID, liveParams)
	spec := mocknoise.StartServeSpec{
		ShapeKey: shapeKey,
		ExactKey: exactKey,
		ExactEqual: func(rec *models.Mock) bool {
			_, ok := matchReqIdx(rec)
			return ok
		},
		Keys:       keys,
		LiveWHO:    liveWHO,
		RangeByKey: integrations.RangeAppStartByKeysFunc(mockDb, models.MySQL),
		Same: func(rec *models.Mock) bool {
			_, ok := matchReqIdx(rec)
			return ok
		},
		RecWHO: mysqlExtractStartWHOSetMock,
		Claim: func(rec *models.Mock) (*models.Mock, bool, error) {
			if rec == nil {
				return nil, false, nil
			}
			if claimer, ok := mockDb.(integrations.AppStartDiskClaimer); ok && claimer != nil {
				claimed, _, refused := claimer.ClaimAppStartDiskMock(rec, isWriteCmd)
				if refused || !claimed {
					return nil, false, nil
				}
			} else if isWriteCmd && !claimMySQLOutsideChangedMock(mockDb, rec.Name) {
				return nil, false, nil
			}
			if len(rec.Spec.MySQLResponses) == 0 && rec.HasSpilledResponse() {
				cp := *rec
				if err := cp.HydrateResponse(); err != nil || len(cp.Spec.MySQLResponses) == 0 {
					return nil, false, err
				}
				return &cp, true, nil
			}
			if len(rec.Spec.MySQLResponses) == 0 {
				return nil, false, nil
			}
			return rec, true, nil
		},
	}

	res, err := mocknoise.StartServe(ctx, idx, spec)
	if err != nil || !res.Hit || res.Mock == nil || len(res.Mock.Spec.MySQLResponses) == 0 {
		return nil, false
	}
	reqIdx, _ := matchReqIdx(res.Mock)
	respIdx := 0
	if reqIdx >= 0 && reqIdx < len(res.Mock.Spec.MySQLResponses) {
		respIdx = reqIdx
	}
	respCopy := res.Mock.Spec.MySQLResponses[respIdx]
	if served != nil {
		*served = servedRecording{mock: res.Mock, own: false}
	}
	debugOn := logger != nil && logger.Core().Enabled(zap.DebugLevel)
	return bindPreparedStmtResponse(logger, debugOn, req, &respCopy, decodeCtx), true
}
