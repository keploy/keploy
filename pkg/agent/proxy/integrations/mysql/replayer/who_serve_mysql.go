package replayer

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

type mysqlWhoServeAdapter struct {
	ctx           context.Context
	logger        *zap.Logger
	req           mysql.Request
	liveSQL       string
	liveID        string
	liveShape     *queryShape
	liveParams    int
	liveDB        string
	liveUser      string
	isQuery       bool
	isRead        bool
	outside       bool
	unusedOnly    bool
	db            integrations.MockMemDb
	rootDb        integrations.MockMemDb
	decodeCtx     *wire.DecodeContext
	msGate        *mysqlMayServeGate
	userBodyNoise map[string][]string
	testsOwn      func(*models.Mock) bool
	shapeKey      string
	diskKeys      []string
	sched         *models.WindowSchedule
	curPauseIdx   int
	hasCurPause   bool
}

func mysqlWhoBuildColDups(cols []string) map[string]bool {
	if len(cols) <= 1 {
		return nil
	}
	var seen map[string]int
	var dups map[string]bool
	for _, c := range cols {
		cl := strings.ToLower(strings.TrimSpace(c))
		if cl == "" {
			continue
		}
		if seen == nil {
			seen = make(map[string]int, len(cols))
		}
		seen[cl]++
		if seen[cl] == 2 {
			if dups == nil {
				dups = make(map[string]bool, 2)
			}
			dups[cl] = true
		}
	}
	return dups
}

func mysqlWhoSlotField(isQuery bool, slotIdx int, colName string, dups map[string]bool) string {
	cl := strings.ToLower(strings.TrimSpace(colName))
	if cl != "" && !dups[cl] && !strings.ContainsAny(cl, ".[]*:") {
		return "body." + cl
	}
	if isQuery {
		return "body.l" + strconv.Itoa(slotIdx)
	}
	return "body.p" + strconv.Itoa(slotIdx)
}

func mysqlWhoJSONPrefix(isQuery bool, slotIdx int, colName string, dups map[string]bool) string {
	cl := strings.ToLower(strings.TrimSpace(colName))
	if cl != "" && !dups[cl] && !strings.ContainsAny(cl, ".[]*:") {
		return "body." + cl
	}
	if isQuery {
		return "body.l" + strconv.Itoa(slotIdx)
	}
	return "body.p" + strconv.Itoa(slotIdx)
}

func mysqlWhoLooksLikeJSON(trimmed string) bool {
	return len(trimmed) >= 2 && ((trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}') || (trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']'))
}

func mysqlWhoDecodeWireValue(isQuery bool, raw string) string {
	if isQuery || raw == "" {
		return raw
	}
	return dynamicval.WireBase64UTF8Display(raw)
}

func mysqlWhoRedactedPlaceholder(val string) bool {
	if isAutoLearnRedactedPlaceholder(val) {
		return true
	}
	t := strings.TrimSpace(val)
	if t == "" {
		return false
	}
	up := strings.ToUpper(t)
	if up == "REDACTED_VALUE" || strings.Contains(up, "KEPLOY_REDACTED") {
		return true
	}
	if len(t) < 3 {
		return false
	}
	for i := 0; i < len(t); i++ {
		c := t[i]
		if c != '*' && c != 'X' && c != 'x' && c != '#' {
			return false
		}
	}
	return true
}

func mysqlWhoPIIMetaKindForField(m *models.Mock, field string) string {
	if m == nil || m.Spec.Metadata == nil || field == "" {
		return ""
	}
	raw := strings.TrimSpace(m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey])
	if raw == "" {
		return ""
	}
	for _, part := range strings.Split(raw, ",") {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		colon := strings.IndexByte(item, ':')
		if colon <= 0 {
			continue
		}
		kind := strings.TrimSpace(item[:colon])
		loc := strings.TrimSpace(item[colon+1:])
		if kind == "" || loc == "" {
			continue
		}
		if mocknoise.MaybeSamePlace(loc, field) || strings.EqualFold(loc, "mysql") || strings.EqualFold(loc, "body") {
			return kind
		}
	}
	return ""
}

func mysqlWhoRemaskMatch(m *models.Mock, field, recVal, liveVal string) bool {
	if m == nil || recVal == "" || liveVal == "" || !models.MockHasPIIMaskedValues(m) {
		return false
	}
	kind := mysqlWhoPIIMetaKindForField(m, field)
	if kind == "" {
		return false
	}
	// Rule (b): re-masked live value equals recorded value.
	if remasked, ok := mocknoise.RemaskRegisteredValue(m, field, kind, liveVal); ok && remasked != "" {
		if remasked == recVal || (kind == "email" && strings.EqualFold(remasked, recVal)) {
			return true
		}
	}
	// Rule (c): re-masked recorded value equals live value (recorder left clear, replay delivers masked).
	if remaskedRec, ok := mocknoise.RemaskRegisteredValue(m, field, kind, recVal); ok && remaskedRec != "" {
		if remaskedRec == liveVal || (kind == "email" && strings.EqualFold(remaskedRec, liveVal)) {
			return true
		}
	}
	return false
}

func newMySQLWhoServeAdapter(
	ctx context.Context,
	logger *zap.Logger,
	req mysql.Request,
	liveSQL string,
	liveParams int,
	db, rootDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	msGate *mysqlMayServeGate,
	userBodyNoise map[string][]string,
	testsOwn func(*models.Mock) bool,
	outside bool,
) (*mysqlWhoServeAdapter, bool) {
	if req.Header == nil || liveSQL == "" || db == nil {
		return nil, false
	}
	isQuery := req.Header.Type == comQuery
	if !isQuery && req.Header.Type != comStmtExecute {
		return nil, false
	}
	sqlID := sqlStatementIdentity(liveSQL)
	if sqlID == "" {
		return nil, false
	}
	if isMySQLLockTableSQL(sqlID) || isSessionControlStatement(sqlID) || strings.Contains(sqlID, "@@") {
		return nil, false
	}
	var liveShape *queryShape
	var shapeBody string
	var diskKeys []string
	if isQuery {
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || len(qp.Parameters) > 0 {
			return nil, false
		}
		liveShape = extractQueryShape(sqlID)
		if liveShape == nil || !liveShape.ok {
			return nil, false
		}
		shapeBody = liveShape.template
		masked := maskSQLLiterals(sqlID)
		if masked != "" {
			diskKeys = append(diskKeys, winKeyQueryMask+masked)
		}
		diskKeys = append(diskKeys, winKeyQueryExact+sqlID)
	} else {
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return nil, false
		}
		liveShape = extractQueryShape(sqlID)
		shapeBody = sqlID
		if liveShape != nil && liveShape.ok {
			shapeBody = liveShape.template
		}
		diskKeys = append(diskKeys, winKeyExecExact+sqlID)
		if masked := maskSQLLiterals(sqlID); masked != "" && masked != sqlID {
			diskKeys = append(diskKeys, winKeyExecMask+masked)
		}
	}

	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	isRead := !mysqlCommandIsWrite(req, decodeCtx)
	sched := integrations.RecordedWindowScheduleOf(db)
	curPauseIdx, curSched, hasCurPause := integrations.CurrentPauseIndex(db)
	if sched == nil {
		sched = curSched
	}
	cmdTag := "e"
	if isQuery {
		cmdTag = "q"
	}
	shapeKey := "mysql|" + cmdTag + "|" + strings.ToLower(strings.TrimSpace(liveDB)) + "|" + strings.ToLower(strings.TrimSpace(liveUser)) + "|" + shapeBody

	return &mysqlWhoServeAdapter{
		ctx:           ctx,
		logger:        logger,
		req:           req,
		liveSQL:       liveSQL,
		liveID:        sqlID,
		liveShape:     liveShape,
		liveParams:    liveParams,
		liveDB:        liveDB,
		liveUser:      liveUser,
		isQuery:       isQuery,
		isRead:        isRead,
		outside:       outside,
		unusedOnly:    !isRead || !outside,
		db:            db,
		rootDb:        rootDb,
		decodeCtx:     decodeCtx,
		msGate:        msGate,
		userBodyNoise: userBodyNoise,
		testsOwn:      testsOwn,
		shapeKey:      shapeKey,
		diskKeys:      diskKeys,
		sched:         sched,
		curPauseIdx:   curPauseIdx,
		hasCurPause:   hasCurPause,
	}, true
}

func (a *mysqlWhoServeAdapter) Kind() models.Kind { return models.MySQL }

func (a *mysqlWhoServeAdapter) ShapeKey() string { return a.shapeKey }

func (a *mysqlWhoServeAdapter) matchesShapeMock(m *models.Mock) bool {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
		return false
	}
	r := &m.Spec.MySQLRequests[0]
	if r.Header == nil {
		return false
	}
	if a.isQuery {
		if r.Header.Type != comQuery {
			return false
		}
		qp, ok := r.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || qp.Query == "" {
			return false
		}
		recID := sqlStatementIdentity(qp.Query)
		recShape := extractQueryShape(recID)
		if recShape == nil || !recShape.ok || a.liveShape == nil || recShape.template != a.liveShape.template {
			return false
		}
	} else {
		if r.Header.Type != comStmtExecute {
			return false
		}
		ep, ok := r.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return false
		}
		recSQL := r.StoredQuery()
		if recSQL == "" {
			return false
		}
		recID := sqlStatementIdentity(recSQL)
		if recID != a.liveID {
			recShape := extractQueryShape(recID)
			if recShape == nil || !recShape.ok || a.liveShape == nil || !a.liveShape.ok || recShape.template != a.liveShape.template {
				return false
			}
		}
	}
	if m.Spec.Metadata != nil {
		if a.liveDB != "" {
			if mdb := strings.TrimSpace(m.Spec.Metadata["database"]); mdb != "" && !strings.EqualFold(mdb, a.liveDB) {
				return false
			}
		}
		if a.liveUser != "" {
			if mu := strings.TrimSpace(m.Spec.Metadata["username"]); mu != "" && !strings.EqualFold(mu, a.liveUser) {
				return false
			}
		}
	}
	return true
}

func (a *mysqlWhoServeAdapter) StreamShape(ctx context.Context, visit func(*models.Mock) bool) (bool, error) {
	if a.rootDb == nil {
		return false, nil
	}
	seen := make(map[string]struct{}, 64)
	deliver := func(m *models.Mock) bool {
		if !a.matchesShapeMock(m) {
			return true
		}
		if m.Name != "" {
			if _, dup := seen[m.Name]; dup {
				return true
			}
			seen[m.Name] = struct{}{}
		}
		return visit(m)
	}

	var streamErr error
	if len(a.diskKeys) > 0 {
		usedIdx, rErr := integrations.RangeAllRecordedSetByKeys(a.rootDb, models.MySQL, a.diskKeys, func(_ string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				streamErr = ctx.Err()
				return false
			}
			m, lErr := load()
			if lErr != nil {
				streamErr = lErr
				return false
			}
			return deliver(m)
		})
		if streamErr != nil {
			return false, streamErr
		}
		if rErr != nil {
			return false, rErr
		}
		if usedIdx {
			return true, nil
		}
	}

	whole, reqErr := integrations.RangeAllRecordedSetRequestsOnly(a.rootDb, func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			streamErr = ctx.Err()
			return false
		}
		m, lErr := load()
		if lErr != nil {
			streamErr = lErr
			return false
		}
		return deliver(m)
	})
	if streamErr != nil {
		return false, streamErr
	}
	if reqErr != nil {
		return false, reqErr
	}
	if whole {
		return true, nil
	}

	wholeAll, allErr := integrations.RangeAllRecordedSet(a.rootDb, func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			streamErr = ctx.Err()
			return false
		}
		m, lErr := load()
		if lErr != nil {
			streamErr = lErr
			return false
		}
		return deliver(m)
	})
	if streamErr != nil {
		return false, streamErr
	}
	if allErr != nil {
		return false, allErr
	}
	if wholeAll {
		return true, nil
	}

	if _, hasWin := a.rootDb.(integrations.WindowMockByNameLoader); !hasWin {
		if startup, sErr := a.rootDb.GetStartupMocks(); sErr == nil {
			for _, m := range startup {
				if !deliver(m) {
					return true, nil
				}
			}
		}
		if sess, uErr := a.rootDb.GetSessionScopedMocks(); uErr == nil {
			for _, m := range sess {
				if !deliver(m) {
					return true, nil
				}
			}
		}
		if filt, fErr := a.rootDb.GetPerTestMocksInWindow(); fErr == nil {
			for _, m := range filt {
				if !deliver(m) {
					return true, nil
				}
			}
		}
		return true, nil
	}
	return false, nil
}

func appendMySQLWhoSlots(
	ext *integrations.WhoServeExtract,
	isQuery bool,
	rawVals []string,
	isNulls []bool,
	cols []string,
	m *models.Mock,
	pRed redactedPlaces,
) bool {
	dups := mysqlWhoBuildColDups(cols)
	for i, rv := range rawVals {
		if isNulls[i] {
			continue
		}
		if len(rv) > 4<<20 {
			return false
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
			if len(ext.JSONBody) == 0 {
				ext.JSONBody = []byte(trimmed)
				ext.JSONPrefix = jp
			} else {
				ext.ExtraJSON = append(ext.ExtraJSON, integrations.WhoServeJSONBody{
					Body:   []byte(trimmed),
					Prefix: jp,
				})
			}
			continue
		}
		sf := mysqlWhoSlotField(isQuery, i, colName, dups)
		isWho := mocknoise.IsWHOField(colName) || mocknoise.IsWHOField(sf) ||
			strings.Contains(trimmed, "@") || mocknoise.IsWHOValuePrefix(trimmed)
		isMasked := mysqlWhoRedactedPlaceholder(trimmed)
		if !isMasked && (m == nil || !models.MockHasPIIMaskedValues(m)) {
			isMasked = mysqlPlaceRedactsSlot(pRed, isQuery, i)
		}
		ext.Fields = append(ext.Fields, integrations.WhoServeField{
			Field:  sf,
			Value:  trimmed,
			Who:    isWho,
			Masked: isMasked,
		})
	}
	return true
}

func (a *mysqlWhoServeAdapter) ExtractMock(m *models.Mock) integrations.WhoServeExtract {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
		return integrations.WhoServeExtract{Skip: true}
	}
	if len(m.Spec.Variables) > 0 || len(m.Spec.Correlations) > 0 {
		return integrations.WhoServeExtract{Undecided: true}
	}
	var pRed redactedPlaces
	if !models.MockHasPIIMaskedValues(m) {
		pRed = placesOf(m)
		if pRed.whole || pRed.statement || pRed.everyParam {
			return integrations.WhoServeExtract{Undecided: true}
		}
	}

	req := &m.Spec.MySQLRequests[0]
	if req.Header == nil {
		return integrations.WhoServeExtract{Skip: true}
	}

	at := models.PlaceOf(m)
	earlierTest := (a.sched != nil && !at.IsZero() && a.sched.Contains(at)) ||
		(a.sched == nil && m.TestModeInfo.Lifetime == models.LifetimePerTest)

	ext := integrations.WhoServeExtract{
		BareReceipt: len(m.Spec.MySQLResponses) > 0 && mysqlMockIsPlainOKNoData(m),
		EarlierTest: earlierTest,
	}

	switch req.Header.Type {
	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || qp.Query == "" {
			return integrations.WhoServeExtract{Skip: true}
		}
		if len(qp.Parameters) > 0 {
			return integrations.WhoServeExtract{Undecided: true}
		}
		sqlID := sqlStatementIdentity(qp.Query)
		shape := extractQueryShape(sqlID)
		if shape == nil || !shape.ok {
			return integrations.WhoServeExtract{Undecided: true}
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
		if !appendMySQLWhoSlots(&ext, true, rawVals, isNulls, fnames.litCols, m, pRed) {
			return integrations.WhoServeExtract{Undecided: true}
		}

	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return integrations.WhoServeExtract{Skip: true}
		}
		sqlText := req.StoredQuery()
		if sqlText == "" {
			return integrations.WhoServeExtract{Undecided: true}
		}
		sqlID := sqlStatementIdentity(sqlText)
		fnames := extractSQLValueFieldNames(sqlID)
		rawVals := make([]string, len(ep.Parameters))
		isNulls := make([]bool, len(ep.Parameters))
		for i, p := range ep.Parameters {
			rv, isN, _, rOK := mysqlExtractParamSlotRaw(p.Value)
			if !rOK {
				return integrations.WhoServeExtract{Undecided: true}
			}
			if isN {
				isNulls[i] = true
			} else {
				rawVals[i] = mysqlWhoDecodeWireValue(false, rv)
			}
		}
		if !appendMySQLWhoSlots(&ext, false, rawVals, isNulls, fnames.paramCols, m, pRed) {
			return integrations.WhoServeExtract{Undecided: true}
		}
		if shape := extractQueryShape(sqlID); shape != nil && shape.ok && len(shape.literals) > 0 {
			litVals := make([]string, len(shape.literals))
			litNulls := make([]bool, len(shape.literals))
			for i, lit := range shape.literals {
				if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
					litNulls[i] = true
				} else {
					litVals[i] = unquoteSQLLiteral(lit)
				}
			}
			if !appendMySQLWhoSlots(&ext, true, litVals, litNulls, fnames.litCols, m, pRed) {
				return integrations.WhoServeExtract{Undecided: true}
			}
		}

	default:
		return integrations.WhoServeExtract{Skip: true}
	}

	return ext
}

func (a *mysqlWhoServeAdapter) ExtractLive() (integrations.WhoServeExtract, bool) {
	var ext integrations.WhoServeExtract
	var emptyRed redactedPlaces
	fnames := extractSQLValueFieldNames(a.liveID)
	if a.isQuery {
		if a.liveShape == nil || !a.liveShape.ok {
			return integrations.WhoServeExtract{}, false
		}
		rawVals := make([]string, len(a.liveShape.literals))
		isNulls := make([]bool, len(a.liveShape.literals))
		for i, lit := range a.liveShape.literals {
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[i] = true
			} else {
				rawVals[i] = unquoteSQLLiteral(lit)
			}
		}
		if !appendMySQLWhoSlots(&ext, true, rawVals, isNulls, fnames.litCols, nil, emptyRed) {
			return integrations.WhoServeExtract{}, false
		}
		return ext, true
	}

	ep, ok := a.req.Message.(*mysql.StmtExecutePacket)
	if !ok || ep == nil {
		return integrations.WhoServeExtract{}, false
	}
	params := executeOwnParameters(ep, a.liveParams)
	rawVals := make([]string, len(params))
	isNulls := make([]bool, len(params))
	for i, p := range params {
		rv, isN, _, rOK := mysqlExtractParamSlotRaw(p.Value)
		if !rOK {
			return integrations.WhoServeExtract{}, false
		}
		if isN {
			isNulls[i] = true
		} else {
			rawVals[i] = mysqlWhoDecodeWireValue(false, rv)
		}
	}
	if !appendMySQLWhoSlots(&ext, false, rawVals, isNulls, fnames.paramCols, nil, emptyRed) {
		return integrations.WhoServeExtract{}, false
	}
	if a.liveShape != nil && a.liveShape.ok && len(a.liveShape.literals) > 0 {
		litVals := make([]string, len(a.liveShape.literals))
		litNulls := make([]bool, len(a.liveShape.literals))
		for i, lit := range a.liveShape.literals {
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				litNulls[i] = true
			} else {
				litVals[i] = unquoteSQLLiteral(lit)
			}
		}
		if !appendMySQLWhoSlots(&ext, true, litVals, litNulls, fnames.litCols, nil, emptyRed) {
			return integrations.WhoServeExtract{}, false
		}
	}
	return ext, true
}

func (a *mysqlWhoServeAdapter) LoadByName(ctx context.Context, name string) (*models.Mock, bool, error) {
	if name == "" || a.rootDb == nil {
		return nil, false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	hydrate := func(m *models.Mock) (*models.Mock, bool, error) {
		if m == nil {
			return nil, false, nil
		}
		if len(m.Spec.MySQLResponses) == 0 && m.HasSpilledResponse() {
			cp := *m
			if err := cp.HydrateResponse(); err != nil {
				return nil, false, err
			}
			if len(cp.Spec.MySQLResponses) == 0 {
				return nil, false, nil
			}
			return &cp, true, nil
		}
		if len(m.Spec.MySQLResponses) == 0 {
			return nil, false, nil
		}
		return m, true, nil
	}

	if m, supported, err := integrations.LoadWindowMockByName(a.rootDb, models.MySQL, name); err != nil {
		return nil, false, err
	} else if supported {
		return hydrate(m)
	}

	var found *models.Mock
	if startup, sErr := a.rootDb.GetStartupMocks(); sErr == nil {
		for _, m := range startup {
			if m != nil && m.Name == name {
				found = m
				break
			}
		}
	}
	if found == nil {
		if sess, uErr := a.rootDb.GetSessionScopedMocks(); uErr == nil {
			for _, m := range sess {
				if m != nil && m.Name == name {
					found = m
					break
				}
			}
		}
	}
	if found == nil {
		if filt, fErr := a.rootDb.GetPerTestMocksInWindow(); fErr == nil {
			for _, m := range filt {
				if m != nil && m.Name == name {
					found = m
					break
				}
			}
		}
	}
	if found == nil {
		_, rErr := integrations.RangeAllRecordedSet(a.rootDb, func(visitName string, load func() (*models.Mock, error)) bool {
			if visitName != "" && visitName != name {
				return true
			}
			if load == nil {
				return true
			}
			m, lErr := load()
			if lErr == nil && m != nil && m.Name == name {
				found = m
				return false
			}
			return true
		})
		if rErr != nil {
			return nil, false, rErr
		}
	}
	return hydrate(found)
}

func mysqlWhoJSONValuesEqualOrProven(
	cand *models.Mock,
	prefix string,
	recRaw, liveRaw string,
	allowBareAppMade bool,
) (exact bool, proven bool) {
	if recRaw == liveRaw {
		return true, true
	}
	var recV, liveV any
	if err := json.Unmarshal([]byte(recRaw), &recV); err != nil {
		return false, false
	}
	if err := json.Unmarshal([]byte(liveRaw), &liveV); err != nil {
		return false, false
	}
	allExact := true
	var walk func(path string, rv, lv any) bool
	walk = func(path string, rv, lv any) bool {
		switch rx := rv.(type) {
		case map[string]any:
			lx, ok := lv.(map[string]any)
			if !ok || len(rx) != len(lx) {
				return false
			}
			for k, rElem := range rx {
				lElem, has := lx[k]
				if !has {
					return false
				}
				nextPath := k
				if path != "" {
					nextPath = path + "." + k
				}
				if !walk(nextPath, rElem, lElem) {
					return false
				}
			}
			return true
		case []any:
			lx, ok := lv.([]any)
			if !ok || len(rx) != len(lx) {
				return false
			}
			for i := range rx {
				if !walk(path+"[]", rx[i], lx[i]) {
					return false
				}
			}
			return true
		default:
			rs := autoLearnDisplayString(rv)
			ls := autoLearnDisplayString(lv)
			if rs == ls {
				return true
			}
			allExact = false
			if mysqlWhoRemaskMatch(cand, path, rs, ls) {
				return true
			}
			if allowBareAppMade && mysqlWhoPairIsAppMadeOnly(path, rs, ls) {
				return true
			}
			return false
		}
	}
	if !walk(prefix, recV, liveV) {
		return false, false
	}
	return allExact, true
}

func mysqlWhoPairIsAppMadeOnly(field, recVal, liveVal string) bool {
	if mocknoise.IsWHOField(field) || strings.Contains(recVal, "@") || strings.Contains(liveVal, "@") ||
		mocknoise.IsWHOValuePrefix(recVal) || mocknoise.IsWHOValuePrefix(liveVal) {
		return false
	}
	return (dynamicval.IsUUID(recVal) && dynamicval.IsUUID(liveVal)) ||
		(dynamicval.IsUUIDNoDash(recVal) && dynamicval.IsUUIDNoDash(liveVal)) ||
		(dynamicval.IsULID(recVal) && dynamicval.IsULID(liveVal))
}

func (a *mysqlWhoServeAdapter) CompareOne(cand *models.Mock) integrations.WhoCompareVerdict {
	if cand == nil || len(cand.Spec.MySQLRequests) == 0 || len(cand.Spec.MySQLResponses) == 0 {
		return integrations.WhoCompareNoMatch
	}
	if !a.matchesShapeMock(cand) {
		return integrations.WhoCompareNoMatch
	}
	if a.outside {
		if isMySQLAtAppStart(a.db) && integrations.IsAppStartHidden(a.db, cand) {
			return integrations.WhoCompareNoMatch
		}
		if !a.isRead && mysqlOutsideWriteBelongsToAnyTest(a.db, cand) {
			return integrations.WhoCompareNoMatch
		}
		if a.hasCurPause && a.sched != nil && !a.isRead {
			if rp, okRP := integrations.RecordingPauseIndex(a.sched, cand); okRP && rp > a.curPauseIdx {
				return integrations.WhoCompareOutOfWindow
			}
		}
	} else {
		if !a.isRead && a.testsOwn != nil && !a.testsOwn(cand) {
			return integrations.WhoCompareNoMatch
		}
	}
	if a.unusedOnly && (isMySQLOutsideUsedByEitherLedger(a.db, cand.Name) || integrations.IsRecordingUsed(a.db, cand)) {
		return integrations.WhoCompareNoMatch
	}
	if mysqlOutsideAuthDiffers(a.db, cand, a.decodeCtx) {
		return integrations.WhoCompareNoMatch
	}
	if a.msGate == nil {
		a.msGate = newMySQLMayServeGate(a.db, a.req, a.liveID, a.liveParams, a.userBodyNoise, nil)
	}
	if a.msGate != nil && !a.msGate.Allow(cand) {
		return integrations.WhoCompareNoMatch
	}

	// Rule 1 ("equal first"): an exact unmasked request match always wins
	// before any masked or app-made comparison.
	r := &cand.Spec.MySQLRequests[0]
	if a.isQuery {
		lq := liveQuery{identity: a.liveID}
		if ok, _, _ := matchQueryLive(a.logger, r.PacketBundle, a.req.PacketBundle, &lq, queryPacketText); ok {
			return integrations.WhoCompareServe
		}
	} else {
		le := liveExecStatement{
			query:           a.liveSQL,
			identity:        a.liveID,
			readsAttributes: readsQueryAttributes(a.liveSQL),
		}
		if ok, _, _ := matchStmtExecuteLive(a.logger, r.PacketBundle, a.req.PacketBundle, r.StoredQuery(), le, a.liveParams, cand.Name, nil); ok {
			return integrations.WhoCompareServe
		}
	}

	// Compare slot-by-slot for:
	//  (a) remask-proven PII match (RemaskRegisteredValue(cand, field, kind, live) == rec), OR
	//  (b) bare-receipt write where every WHO field matches verbatim and only
	//      app-made UUID/ULID request IDs differ (keeps 30k-scale writes at 1 load/call
	//      while distinct data-bearing answers still hand the full stream to DecideFull).
	allowBareAppMade := !a.isRead && mysqlMockIsPlainOKNoData(cand)
	fnames := extractSQLValueFieldNames(a.liveID)
	checkSlotPairs := func(isQuery bool, recVals, liveVals []string, recNulls, liveNulls []bool, cols []string) bool {
		if len(recVals) != len(liveVals) {
			return false
		}
		dups := mysqlWhoBuildColDups(cols)
		for i := range recVals {
			if recNulls[i] != liveNulls[i] {
				return false
			}
			if recNulls[i] {
				continue
			}
			rv := strings.TrimSpace(recVals[i])
			lv := strings.TrimSpace(liveVals[i])
			if rv == lv {
				continue
			}
			colName := ""
			if i < len(cols) {
				colName = cols[i]
			}
			if mysqlWhoLooksLikeJSON(rv) && mysqlWhoLooksLikeJSON(lv) {
				jp := mysqlWhoJSONPrefix(isQuery, i, colName, dups)
				if _, okJ := mysqlWhoJSONValuesEqualOrProven(cand, jp, rv, lv, allowBareAppMade); okJ {
					continue
				}
				return false
			}
			sf := mysqlWhoSlotField(isQuery, i, colName, dups)
			if mysqlWhoRemaskMatch(cand, sf, rv, lv) {
				continue
			}
			if allowBareAppMade && mysqlWhoPairIsAppMadeOnly(sf, rv, lv) {
				continue
			}
			return false
		}
		return true
	}

	if a.isQuery {
		qp, ok := r.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || a.liveShape == nil {
			return integrations.WhoCompareNeedFullDecision
		}
		recShape := extractQueryShape(sqlStatementIdentity(qp.Query))
		if recShape == nil || !recShape.ok || len(recShape.literals) != len(a.liveShape.literals) {
			return integrations.WhoCompareNeedFullDecision
		}
		recVals := make([]string, len(recShape.literals))
		liveVals := make([]string, len(a.liveShape.literals))
		recNulls := make([]bool, len(recShape.literals))
		liveNulls := make([]bool, len(a.liveShape.literals))
		for i := range recShape.literals {
			if strings.EqualFold(strings.TrimSpace(recShape.literals[i]), "NULL") {
				recNulls[i] = true
			} else {
				recVals[i] = unquoteSQLLiteral(recShape.literals[i])
			}
			if strings.EqualFold(strings.TrimSpace(a.liveShape.literals[i]), "NULL") {
				liveNulls[i] = true
			} else {
				liveVals[i] = unquoteSQLLiteral(a.liveShape.literals[i])
			}
		}
		if checkSlotPairs(true, recVals, liveVals, recNulls, liveNulls, fnames.litCols) {
			return integrations.WhoCompareServe
		}
		return integrations.WhoCompareNeedFullDecision
	}

	epRec, okR := r.Message.(*mysql.StmtExecutePacket)
	epLive, okL := a.req.Message.(*mysql.StmtExecutePacket)
	if !okR || !okL || epRec == nil || epLive == nil {
		return integrations.WhoCompareNeedFullDecision
	}
	livePs := executeOwnParameters(epLive, a.liveParams)
	if len(epRec.Parameters) != len(livePs) {
		return integrations.WhoCompareNeedFullDecision
	}
	recVals := make([]string, len(epRec.Parameters))
	liveVals := make([]string, len(livePs))
	recNulls := make([]bool, len(epRec.Parameters))
	liveNulls := make([]bool, len(livePs))
	for i := range epRec.Parameters {
		rv, rN, _, rOK := mysqlExtractParamSlotRaw(epRec.Parameters[i].Value)
		lv, lN, _, lOK := mysqlExtractParamSlotRaw(livePs[i].Value)
		if !rOK || !lOK {
			return integrations.WhoCompareNeedFullDecision
		}
		recNulls[i] = rN
		liveNulls[i] = lN
		if !rN {
			recVals[i] = mysqlWhoDecodeWireValue(false, rv)
		}
		if !lN {
			liveVals[i] = mysqlWhoDecodeWireValue(false, lv)
		}
	}
	if checkSlotPairs(false, recVals, liveVals, recNulls, liveNulls, fnames.paramCols) {
		return integrations.WhoCompareServe
	}
	return integrations.WhoCompareNeedFullDecision
}

func (a *mysqlWhoServeAdapter) DecideFull(
	_ context.Context,
	_ func(visit func(*models.Mock) bool) (whole bool, err error),
) (integrations.WhoServeOutcome, *models.Mock, error) {
	return integrations.WhoServeFallthrough, nil, nil
}

// tryMySQLWhoServe runs shared integrations.WhoServe (Half 1 O(1) WHO refusal +
// Half 2 WHO narrowing with remask-proven PII matching) before MySQL loads a
// full shape cohort. Returns WhoServeFallthrough on any doubt, learning mode,
// app start (handled by StartServe), mock-replay, or non-exact mode.
func tryMySQLWhoServe(
	ctx context.Context,
	logger *zap.Logger,
	req mysql.Request,
	liveSQL string,
	liveParams int,
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	testsOwn func(*models.Mock) bool,
	outside bool,
	opts matchOptions,
) (integrations.WhoServeOutcome, *models.Mock, error) {
	if mockDb == nil || req.Header == nil {
		return integrations.WhoServeFallthrough, nil, nil
	}
	if opts.exactOnly || opts.probed != nil || opts.fullScan || opts.wholeWalk || opts.outsideSecondLook {
		return integrations.WhoServeFallthrough, nil, nil
	}
	if !integrations.ExactMatching(mockDb) || integrations.OwnRepeat(mockDb) || integrations.MockReplaySession(mockDb) {
		return integrations.WhoServeFallthrough, nil, nil
	}
	if noiseEngine != nil && noiseEngine.DetectionEnabled() {
		return integrations.WhoServeFallthrough, nil, nil
	}
	atAppStart := outside && isMySQLAtAppStart(mockDb)
	rootDb := mysqlSourceDbForDynamicVal(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	adapter, ok := newMySQLWhoServeAdapter(ctx, logger, req, liveSQL, liveParams, mockDb, rootDb, decodeCtx, nil, userBodyNoise, testsOwn, outside)
	if !ok {
		return integrations.WhoServeFallthrough, nil, nil
	}
	whoOpts := integrations.WhoServeOptions{
		UserNoise:     userBodyNoise,
		DisableRefuse: atAppStart,
	}

	const maxClaimAttempts = 4
	for attempt := 0; attempt < maxClaimAttempts; attempt++ {
		res := integrations.WhoServe(ctx, mockDb, adapter, whoOpts)
		if res.Err != nil {
			return integrations.WhoServeFallthrough, nil, res.Err
		}
		switch res.Outcome {
		case integrations.WhoServeRefuse:
			return integrations.WhoServeRefuse, nil, nil
		case integrations.WhoServeServe:
			chosen := res.Chosen
			if chosen == nil || len(chosen.Spec.MySQLResponses) == 0 {
				return integrations.WhoServeFallthrough, nil, nil
			}
			if adapter.msGate == nil {
				adapter.msGate = newMySQLMayServeGate(mockDb, req, adapter.liveID, liveParams, userBodyNoise, nil)
			}
			if adapter.msGate != nil && !adapter.msGate.Allow(chosen) {
				return integrations.WhoServeFallthrough, nil, nil
			}
			if integrations.WindowKindActive(rootDb, models.MySQL) {
				admitCopy := *chosen
				_ = integrations.AdmitWindowMock(rootDb, &admitCopy)
			}
			if outside {
				if !adapter.isRead {
					if !claimMySQLOutsideChangedMock(mockDb, chosen.Name) {
						continue
					}
					markMySQLMockServedInReplay(mockDb, chosen, true, true, true)
				} else {
					markMySQLMockServedInReplay(mockDb, chosen, false, true, false)
				}
				return integrations.WhoServeServe, chosen, nil
			}
			if isConsumablePerTestMock(chosen) {
				if !mockDb.DeleteFilteredMock(*chosen) {
					if integrations.ConsumeRefused(mockDb, chosen.Name) {
						continue
					}
					return integrations.WhoServeFallthrough, nil, nil
				}
			}
			markMySQLMockServedInReplay(mockDb, chosen, !adapter.isRead, false, !adapter.isRead)
			return integrations.WhoServeServe, chosen, nil
		default:
			return integrations.WhoServeFallthrough, nil, nil
		}
	}
	return integrations.WhoServeFallthrough, nil, nil
}
