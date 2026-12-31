package replayer

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

type mysqlAutoLearnResult struct {
	outcome               mocknoise.LearnServeOutcome
	denyReason            mocknoise.LearnDenyReason
	mock                  *models.Mock
	stampedClone          *models.Mock
	consumed              bool
	drift                 map[string][]string
	answerWithoutLearning bool
	usedOtherTest         bool
	usedOtherPause        bool
	usedOtherScope        bool
	emitNotice            func(*zap.Logger)
}

type mysqlLearnServeAdapter struct {
	leafExtractor   mocknoise.LearnLeafExtractor
	isOtherCall     func(cand *models.Mock) bool
	finalGate       func(cand *models.Mock, learning bool, fromOtherScope bool) bool
	knownInOther    func(chosenMock, val string) (known bool, complete bool)
	step2RefusesID  func(cand *models.Mock, path, recVal, liveVal string) bool
	isExemptDiff    func(cand *models.Mock, path, recVal, liveVal string) bool
	normalizePath   func(path string) (string, bool)
	extraForbidden  func(path string) bool
	matchOtherPause func(cand *models.Mock, exactMatch, newIDOnlyMatch bool) bool
	consume         func(original, finished *models.Mock, learned bool) bool
}

func (a mysqlLearnServeAdapter) LeafExtractor() mocknoise.LearnLeafExtractor {
	return a.leafExtractor
}

func (a mysqlLearnServeAdapter) IsOtherCall(cand *models.Mock) bool {
	return a.isOtherCall(cand)
}

func (a mysqlLearnServeAdapter) FinalGate(cand *models.Mock, learning bool, fromOtherScope bool) bool {
	return a.finalGate(cand, learning, fromOtherScope)
}

func (a mysqlLearnServeAdapter) KnownInOther(chosenMock, val string) (bool, bool) {
	return a.knownInOther(chosenMock, val)
}

func (a mysqlLearnServeAdapter) Step2RefusesIDField(cand *models.Mock, path, recVal, liveVal string) bool {
	return a.step2RefusesID(cand, path, recVal, liveVal)
}

func (a mysqlLearnServeAdapter) IsExemptDiff(cand *models.Mock, path, recVal, liveVal string) bool {
	return a.isExemptDiff(cand, path, recVal, liveVal)
}

func (a mysqlLearnServeAdapter) NormalizePath(path string) (string, bool) {
	return a.normalizePath(path)
}

func (a mysqlLearnServeAdapter) ExtraForbidden(path string) bool {
	return a.extraForbidden(path)
}

func (a mysqlLearnServeAdapter) MatchOtherPause(cand *models.Mock, exactMatch, newIDOnlyMatch bool) bool {
	return a.matchOtherPause(cand, exactMatch, newIDOnlyMatch)
}

func (a mysqlLearnServeAdapter) Consume(original, finished *models.Mock, learned bool) bool {
	return a.consume(original, finished, learned)
}

func mysqlJSONObjSafeForLeafExpand(v any, depth int) bool {
	if depth > autoLearnMaxJSONDepth {
		return false
	}
	switch x := v.(type) {
	case map[string]any:
		for k, elem := range x {
			if !isSafeAutoLearnIdentSegment(strings.ReplaceAll(k, "-", "_")) || !mysqlJSONObjSafeForLeafExpand(elem, depth+1) {
				return false
			}
		}
	case []any:
		for _, elem := range x {
			if !mysqlJSONObjSafeForLeafExpand(elem, depth+1) {
				return false
			}
		}
	}
	return true
}

func expandMySQLAutoLearnJSONBody(raw []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if len(raw) == 0 || dec.Decode(&doc) != nil || doc == nil {
		return raw
	}
	expandSlot := func(rawStr string, unquote bool) (any, bool) {
		if unquote {
			rawStr = unquoteSQLLiteral(rawStr)
		}
		disp := dynamicval.WireBase64UTF8Display(rawStr)
		if s := strings.TrimSpace(disp); len(s) >= 2 && s[0] == '{' && s[len(s)-1] == '}' && !mysqlStringHasMalformedOrTrailingJSON(s) {
			d := json.NewDecoder(strings.NewReader(s))
			d.UseNumber()
			var obj map[string]any
			var extra any
			if d.Decode(&obj) == nil && obj != nil && d.Decode(&extra) == io.EOF && mysqlJSONObjSafeForLeafExpand(obj, 0) {
				return obj, true
			}
			return nil, false
		}
		return disp, !unquote && disp != rawStr
	}
	changed := false
	for _, pv := range mapOf(doc["parameters"]) {
		if pm := mapOf(pv); pm != nil {
			if tn, ok := pm["type"].(json.Number); ok {
				pm["type"], changed = "t"+tn.String(), true
			}
			if rs, ok := pm["value"].(string); ok {
				if v, okE := expandSlot(rs, false); okE {
					pm["value"], changed = v, true
				}
			} else if bm := mapOf(pm["value"]); bm != nil && bm["$type"] == "bin" {
				if ds, okD := bm["data"].(string); okD {
					if v, okE := expandSlot(ds, false); okE {
						bm["data"], changed = v, true
					}
				}
			}
		}
	}
	for k, lv := range mapOf(mapOf(doc["query"])["literals"]) {
		if rs, ok := lv.(string); ok {
			if v, okE := expandSlot(rs, true); okE {
				mapOf(mapOf(doc["query"])["literals"])[k], changed = v, true
			}
		}
	}
	if changed {
		if out, err := json.Marshal(doc); err == nil {
			return out
		}
	}
	return raw
}

func mapOf(v any) map[string]any { m, _ := v.(map[string]any); return m }

func collectAutoLearnPathVals(cur any, segs []string, visit func(any)) bool {
	if len(segs) == 0 {
		visit(cur)
		return true
	}
	m, ok := cur.(map[string]any)
	if !ok {
		return false
	}
	if base, isArr := strings.CutSuffix(segs[0], "[]"); isArr {
		arr, okA := m[base].([]any)
		for _, elem := range arr {
			if !collectAutoLearnPathVals(elem, segs[1:], visit) {
				return false
			}
		}
		return okA
	}
	next, exists := m[segs[0]]
	return exists && collectAutoLearnPathVals(next, segs[1:], visit)
}

func isMySQLDashedUUID(s string) bool {
	return len(s) == 36 && s[8] == '-' && s[13] == '-' && s[18] == '-' && s[23] == '-' && (s[14] == '4' || s[14] == '1' || s[14] == '6' || s[14] == '7')
}

type mysqlAutoLearnPrepKey struct {
	connID string
	stmtID uint32
}

const maxMySQLCollectScalarBytes = 64 * 1024

// mysqlCollectEmitFieldValue emits a parameter or inline literal value directly
// (without custom prefixes) to mocknoise.CollectForLearn so shared
// OtherFieldVals swap checks and valOwners work verbatim. When raw is a bounded
// valid JSON container, it splits and emits scalar leaves; >4096-byte JSON
// containers or depth > autoLearnMaxJSONDepth return truncated=true so
// CollectForLearn fails closed instead of caching an incomplete snapshot.
func mysqlCollectEmitFieldValue(emitField func(path, val string), basePath, raw string) (truncated bool) {
	if emitField == nil || basePath == "" || raw == "" {
		return false
	}
	if isJSONContainerString(raw) {
		if len(raw) > 4096 {
			return true
		}
		dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(raw)))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err == nil && parsed != nil {
			emitted := 0
			depthExceeded := false
			var walk func(prefix string, v any, depth int)
			walk = func(prefix string, v any, depth int) {
				if v == nil || depthExceeded {
					return
				}
				if depth > autoLearnMaxJSONDepth {
					depthExceeded = true
					return
				}
				switch x := v.(type) {
				case map[string]any:
					for k, elem := range x {
						walk(prefix+"."+k, elem, depth+1)
					}
				case []any:
					for i, elem := range x {
						walk(prefix+"["+strconv.Itoa(i)+"]", elem, depth+1)
					}
				default:
					if s := autoLearnDisplayString(x); s != "" {
						emitted++
						emitField(prefix, s)
					}
				}
			}
			walk(basePath, parsed, 0)
			if depthExceeded {
				return true
			}
			if emitted > 0 {
				return false
			}
		}
	}
	if len(raw) > maxMySQLCollectScalarBytes {
		return true
	}
	emitField(basePath, raw)
	return false
}

// emitMySQLAutoLearnResponseScalars emits raw scalar values from all recorded
// response kinds (MySQL, HTTP, HTTP2, gRPC, Generic, PostgresV3, Mongo) into
// CollectForLearn's shared valOwners without arbitrary count caps or custom
// prefixes. Oversized (>64 KiB) or too-deep JSON responses report truncated=true.
func emitMySQLAutoLearnResponseScalars(m *models.Mock, emitField func(path, val string)) (truncated bool) {
	if m == nil || emitField == nil {
		return false
	}
	emitRespVal := func(sv string) bool {
		sv = strings.TrimSpace(sv)
		if sv == "" || len(sv) > maxMySQLCollectScalarBytes {
			return true
		}
		emitField("resp.val", sv)
		return true
	}
	var walkJSON func(v any, depth int) bool
	walkJSON = func(v any, depth int) bool {
		if v == nil {
			return true
		}
		if depth > autoLearnMaxJSONDepth {
			truncated = true
			return false
		}
		switch x := v.(type) {
		case map[string]any:
			for _, elem := range x {
				if !walkJSON(elem, depth+1) {
					return false
				}
			}
		case []any:
			for _, elem := range x {
				if !walkJSON(elem, depth+1) {
					return false
				}
			}
		default:
			return emitRespVal(autoLearnDisplayString(x))
		}
		return true
	}
	emitRespText := func(raw string) bool {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || len(trimmed) > defaultAutoLearnMaxRequestBodyBytes {
			return true
		}
		if isJSONContainerString(trimmed) {
			dec := json.NewDecoder(strings.NewReader(trimmed))
			dec.UseNumber()
			var parsed any
			if err := dec.Decode(&parsed); err == nil && parsed != nil {
				return walkJSON(parsed, 0)
			}
		}
		return emitRespVal(trimmed)
	}
	emitRespCell := func(v any) bool {
		if v == nil {
			return true
		}
		if ts, okTS := v.(time.Time); okTS && !ts.IsZero() {
			orig := ts.Format(time.RFC3339Nano)
			if !emitRespVal(orig) {
				return false
			}
			if utc := ts.UTC().Format(time.RFC3339Nano); utc != orig {
				return emitRespVal(utc)
			}
			return true
		}
		if ts, okTS := v.(*time.Time); okTS && ts != nil && !ts.IsZero() {
			orig := ts.Format(time.RFC3339Nano)
			if !emitRespVal(orig) {
				return false
			}
			if utc := ts.UTC().Format(time.RFC3339Nano); utc != orig {
				return emitRespVal(utc)
			}
			return true
		}
		if s, okS := v.(string); okS {
			if disp := dynamicval.WireBase64UTF8Display(s); disp != "" && disp != s {
				if !emitRespText(disp) {
					return false
				}
			}
			return emitRespText(s)
		}
		if b, okB := v.([]byte); okB {
			if len(b) > defaultAutoLearnMaxRequestBodyBytes {
				return true
			}
			return emitRespText(string(b))
		}
		return emitRespText(autoLearnDisplayString(v))
	}

	for i := range m.Spec.MySQLResponses {
		switch r := m.Spec.MySQLResponses[i].Message.(type) {
		case *mysql.TextResultSet:
			if r == nil {
				continue
			}
			for _, row := range r.Rows {
				if row == nil {
					continue
				}
				for _, col := range row.Values {
					if !emitRespCell(col.Value) {
						return truncated
					}
				}
			}
		case mysql.TextResultSet:
			for _, row := range r.Rows {
				if row == nil {
					continue
				}
				for _, col := range row.Values {
					if !emitRespCell(col.Value) {
						return truncated
					}
				}
			}
		case *mysql.BinaryProtocolResultSet:
			if r == nil {
				continue
			}
			for _, row := range r.Rows {
				if row == nil {
					continue
				}
				for _, col := range row.Values {
					if !emitRespCell(col.Value) {
						return truncated
					}
				}
			}
		case mysql.BinaryProtocolResultSet:
			for _, row := range r.Rows {
				if row == nil {
					continue
				}
				for _, col := range row.Values {
					if !emitRespCell(col.Value) {
						return truncated
					}
				}
			}
		case *mysql.OKPacket:
			if r != nil {
				if r.LastInsertID > 0 {
					if !emitRespCell(r.LastInsertID) {
						return truncated
					}
				}
				if r.Info != "" {
					if !emitRespCell(r.Info) {
						return truncated
					}
				}
			}
		case mysql.OKPacket:
			if r.LastInsertID > 0 {
				if !emitRespCell(r.LastInsertID) {
					return truncated
				}
			}
			if r.Info != "" {
				if !emitRespCell(r.Info) {
					return truncated
				}
			}
		}
	}
	if m.Spec.HTTPResp != nil {
		if m.Spec.HTTPResp.Body != "" && !emitRespText(m.Spec.HTTPResp.Body) {
			return truncated
		}
		for _, hv := range m.Spec.HTTPResp.Header {
			if hv != "" && !emitRespText(hv) {
				return truncated
			}
		}
	}
	if m.Spec.HTTP2Resp != nil {
		if m.Spec.HTTP2Resp.Body != "" && !emitRespText(m.Spec.HTTP2Resp.Body) {
			return truncated
		}
		for _, hv := range m.Spec.HTTP2Resp.Headers {
			if hv != "" && !emitRespText(hv) {
				return truncated
			}
		}
	}
	if m.Spec.GRPCResp != nil {
		if m.Spec.GRPCResp.Body.DecodedData != "" && !emitRespText(m.Spec.GRPCResp.Body.DecodedData) {
			return truncated
		}
		for i := range m.Spec.GRPCResp.AdditionalMessages {
			if dd := m.Spec.GRPCResp.AdditionalMessages[i].DecodedData; dd != "" && !emitRespText(dd) {
				return truncated
			}
		}
	}
	for i := range m.Spec.GenericResponses {
		for j := range m.Spec.GenericResponses[i].Message {
			if data := m.Spec.GenericResponses[i].Message[j].Data; data != "" && !emitRespText(data) {
				return truncated
			}
		}
	}
	if m.Spec.PostgresV3 != nil && m.Spec.PostgresV3.Query != nil && m.Spec.PostgresV3.Query.Response != nil {
		for _, row := range m.Spec.PostgresV3.Query.Response.Rows {
			for _, cell := range row {
				if !emitRespCell(cell.Value) {
					return truncated
				}
			}
		}
	}
	for i := range m.Spec.MongoResponses {
		msg := m.Spec.MongoResponses[i].Message
		if msg == nil {
			continue
		}
		if raw, err := json.Marshal(msg); err == nil {
			if !emitRespText(string(raw)) {
				return truncated
			}
		}
	}
	return truncated
}

// mysqlEarlierAnswerHasShortScalar checks whether a 1..2-byte scalar (below
// dynamicval.KnownSet's 3-letter word and 6-byte scalar floors) appeared in an
// earlier recorded response (at or before chosenAt) of a different recording.
// Only called on the single winning learning candidate when a 1..2-byte leaf
// is being considered for automatic noise marking; never inspects requests so
// plain words in another test's request are never vetoed.
func mysqlEarlierAnswerHasShortScalar(mockDb integrations.MockMemDb, chosenName string, chosenAt time.Time, val string) bool {
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil || val == "" {
		return false
	}
	want := strings.ToLower(strings.TrimSpace(val))
	if want == "" {
		return false
	}
	found := false
	whole, err := integrations.RangeAllRecordedSet(rootDb, func(name string, load func() (*models.Mock, error)) bool {
		if found {
			return false
		}
		if name != "" && name == chosenName {
			return true
		}
		if load == nil {
			return true
		}
		m, lErr := load()
		if lErr != nil || m == nil {
			return true
		}
		if m.Name != "" && m.Name == chosenName {
			return true
		}
		if !chosenAt.IsZero() {
			at := models.PlaceOf(m)
			if !at.IsZero() && at.After(chosenAt) {
				return true
			}
		}
		respMock := m
		if m.HasSpilledResponse() {
			cp := m.ShallowCopy()
			if errH := cp.HydrateResponse(); errH != nil {
				return true
			}
			respMock = cp
		}
		_ = emitMySQLAutoLearnResponseScalars(respMock, func(_, cell string) {
			if !found && len(cell) == len(want) && strings.EqualFold(strings.TrimSpace(cell), want) {
				found = true
			}
		})
		return !found
	})
	if err != nil || !whole {
		return true
	}
	return found
}

// pickAutoLearnMySQLDecision routes MySQL automatic noise learning through the
// shared mocknoise.CollectForLearnWithKnown + mocknoise.LearnServe for both
// ScopeOpenTest and ScopePresentPause, while preserving ScopeBeforeFirstTest
// fail-closed (0 builds) and MySQL-specific SQL-shape, auth, NULL, type, and
// nested-JSON identity checks.
func pickAutoLearnMySQLDecision(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	msGate *mysqlMayServeGate,
	learnScope mocknoise.LearnScope,
	pauseSched *models.WindowSchedule,
	curPauseIdx int,
	leftOut []string,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	liveSQL string,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	statementQuery func(*mysql.PacketBundle, string, uint32) (string, error),
) mysqlAutoLearnResult {
	if learnScope == mocknoise.ScopeBeforeFirstTest || integrations.LearnEnded(mockDb) ||
		gate == nil || gate.engine == nil || !gate.engine.DetectionEnabled() || gate.engine.StrictEnabled() ||
		!gate.hasLiveBody() || len(cands) == 0 || req.Header == nil {
		return mysqlAutoLearnResult{}
	}
	if learnScope == mocknoise.ScopeOpenTest && integrations.OutsideTestView(mockDb) {
		return mysqlAutoLearnResult{}
	}
	if learnScope == mocknoise.ScopePresentPause && (pauseSched == nil || curPauseIdx <= 0) {
		return mysqlAutoLearnResult{}
	}
	liveBody, ok := gate.liveRequestBody()
	if !ok || len(liveBody) == 0 || len(liveBody) > defaultAutoLearnMaxRequestBodyBytes {
		return mysqlAutoLearnResult{}
	}
	if ctx != nil && ctx.Err() != nil {
		return mysqlAutoLearnResult{}
	}
	reqType := req.Header.Type
	if reqType != comQuery && reqType != comStmtExecute {
		return mysqlAutoLearnResult{}
	}

	var (
		liveStmtID   string
		actExec      *mysql.StmtExecutePacket
		actParams    []mysql.Parameter
		liveShape    *queryShape
		liveLitKinds []autoLearnLiteralKind
	)
	switch reqType {
	case comStmtExecute:
		var okExec bool
		actExec, okExec = req.Message.(*mysql.StmtExecutePacket)
		if !okExec || actExec == nil || mysqlExecAllRecordedParamsNull(actExec) {
			return mysqlAutoLearnResult{}
		}
		liveStmtID = sqlStatementIdentity(liveSQL)
		if liveStmtID == "" {
			return mysqlAutoLearnResult{}
		}
		actParams = executeOwnParameters(actExec, gate.liveParams)
	case comQuery:
		actQP, okQ := req.Message.(*mysql.QueryPacket)
		if !okQ || actQP == nil {
			return mysqlAutoLearnResult{}
		}
		liveStmtID = sqlStatementIdentity(actQP.Query)
		if liveStmtID == "" {
			return mysqlAutoLearnResult{}
		}
		liveShape = extractQueryShape(liveStmtID)
		if liveShape == nil || !liveShape.ok {
			return mysqlAutoLearnResult{}
		}
		var okKinds bool
		liveLitKinds, okKinds = extractSQLLiteralKinds(liveStmtID)
		if !okKinds || len(liveLitKinds) != len(liveShape.literals) {
			return mysqlAutoLearnResult{}
		}
	}

	setGen, okGen := mysqlAutoLearnLiveSetGen(mockDb)
	if !okGen {
		noticeMySQLAutoLearnIncompleteOnce(logger, mockDb, "mysql recorded set generation unavailable")
		return mysqlAutoLearnResult{outcome: mocknoise.LearnServeNotMine, denyReason: mocknoise.DenyIncompleteList}
	}
	setCache := integrations.LearnSetCacheFor(mockDb)

	inboundKS, inboundUnread := integrations.InboundOriginOf(mockDb)
	if inboundUnread {
		noticeMySQLAutoLearnIncompleteOnce(logger, mockDb, "recorded set origin index incomplete")
		return mysqlAutoLearnResult{outcome: mocknoise.LearnServeNotMine, denyReason: mocknoise.DenyOriginIncomplete}
	}

	stmtKey := autoLearnStmtKey(reqType, liveStmtID)
	if reqType == comQuery && liveShape != nil {
		stmtKey = autoLearnStmtKey(comQuery, liveShape.template)
	}
	fnames := extractSQLValueFieldNames(liveSQL)
	jsonPathParamTargets, jsonPathLitTargets := extractAutoLearnJSONPathTargets(liveSQL)
	attrNames := extractLiveAttrNames(req)
	var (
		evalBaseOptsReady bool
		evalBaseOpts      dynamicval.Options
		lctxReady         bool
		lctx              *mysqlLearnedMarkContext
	)
	getEvalBaseOpts := func() dynamicval.Options {
		if !evalBaseOptsReady {
			evalBaseOpts = newMySQLDynamicValBaseOpts(nil, mockDb)
			evalBaseOptsReady = true
		}
		return evalBaseOpts
	}
	getLctx := func() *mysqlLearnedMarkContext {
		if !lctxReady {
			lctx = newMySQLLearnedMarkContext(mockDb, req, liveSQL, liveSQL, gate.liveParams, decodeCtx, gate.userBodyNoise)
			lctxReady = true
		}
		return lctx
	}

	// isMaskedDiff reports whether (recVal, liveVal) at path on cand is covered
	// by a PII mask / fake-delivery mark (Tier 3 masked PII serves without
	// learning even when liveVal also appears in inbound HTTP or another mock).
	isMaskedDiff := func(cand *models.Mock, path, recVal, liveVal string) bool {
		if cand == nil || path == "" {
			return false
		}
		field, okF := mysqlNoiseKeyToClearField(reqType, path)
		if !okF {
			return false
		}
		if mysqlRequestPlaceIsMasked(cand, field, recVal) {
			return true
		}
		if lc := getLctx(); lc != nil {
			if mysqlValsMaskedOrObfuscated([]string{liveVal}, lc.fakes, nil) {
				return true
			}
			mockNC := mysqlMaskedNoiseChecker(cand)
			if mysqlValsMaskedOrObfuscated([]string{liveVal}, nil, mockNC) ||
				(mockNC != nil && recVal != "" && (mockNC.IsNoisy(recVal) || mockNC.IsNoisyWithin(recVal))) {
				return true
			}
		}
		return false
	}

	// isExemptDiff reports whether differing (recVal, liveVal) at path on cand
	// is already exempt (equal, PII-masked, or dynamicval VerdictAppMinted such
	// as UUID/date/timestamp) and must be stripped before ranking & persisting.
	var knownInOtherRef func(chosenMock, val string) bool
	isExemptDiff := func(cand *models.Mock, path, recVal, liveVal string) bool {
		if recVal == liveVal {
			return true
		}
		if cand == nil || path == "" {
			return false
		}
		if isMaskedDiff(cand, path, recVal, liveVal) {
			return true
		}
		if knownInOtherRef != nil && (knownInOtherRef(cand.Name, liveVal) || knownInOtherRef(cand.Name, recVal)) {
			return false
		}
		colName, _ := resolveMySQLDynamicField(path, fnames, attrNames)
		if sub := mysqlJSONLeafSubpath(path); sub != "" {
			colName = strings.TrimSuffix(sub[strings.LastIndexByte(sub, '.')+1:], "[]")
		}
		opts := getEvalBaseOpts()
		opts.RecordedAt = cand.Spec.ReqTimestampMock
		v, _ := evaluateMySQLCompoundOrIdentPairWithMode(ctx, colName, recVal, liveVal, opts, false, false, nil, nil)
		lc := getLctx()
		return v == dynamicval.VerdictAppMinted ||
			(recVal != liveVal && isMySQLDashedUUID(recVal) && isMySQLDashedUUID(liveVal) && (lc == nil || lc.rule5 == nil || !lc.rule5.RefusesField(cand, path, recVal, liveVal)))
	}

	isEligible := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		if m.TestModeInfo.IsSessionMapped {
			return false
		}
		if m.Spec.Metadata != nil {
			if strings.EqualFold(m.Spec.Metadata["type"], "config") {
				return false
			}
			if strings.EqualFold(m.Spec.Metadata["curation"], "background") {
				return false
			}
			if strings.HasPrefix(m.Spec.Metadata["rule"], "worker-rule:") {
				return false
			}
		}
		return true
	}

	// checkStruct checks whether a same-shape recording cand shares the exact
	// same auth/WHO, parameter/literal types, NULL-ness, and JSON schema.
	// REQUEST-ONLY: CollectForLearn passes projected mocks with responses
	// stripped; response availability is verified in resolveMock + FinalGate.
	checkStruct := func(cand *models.Mock) (structOK bool, fastPaths []string, newIDOnly bool, unmaskedRecVals []string, unmaskedLiveVals []string, recDiffVals []string) {
		if cand == nil || len(cand.Spec.MySQLRequests) != 1 || mysqlMockAllRecordedParamsNull(cand) {
			return false, nil, false, nil, nil, nil
		}
		if !isEligible(cand) || !mysqlAutoLearnAuthMatches(mockDb, cand, decodeCtx) {
			return false, nil, false, nil, nil, nil
		}
		switch reqType {
		case comStmtExecute:
			recBundle := &cand.Spec.MySQLRequests[0].PacketBundle
			expExec, ok := recBundle.Message.(*mysql.StmtExecutePacket)
			if !ok || expExec == nil {
				return false, nil, false, nil, nil, nil
			}
			expQ := recBundle.StoredQuery()
			if expQ == "" && statementQuery != nil {
				if q, err := statementQuery(recBundle, cand.Spec.Metadata["connID"], expExec.StatementID); err == nil {
					expQ = q
				}
			}
			expCount := recordedStatementParams(recBundle, actExec, expQ, liveSQL, gate.liveParams)
			expParams := expExec.Parameters
			if expCount >= 0 && expCount < len(expParams) {
				expParams = expParams[:expCount]
			}
			if len(expParams) != len(actParams) || autoLearnExecParamsOverLimit(expParams, defaultAutoLearnMaxRequestBodyBytes) {
				return false, nil, false, nil, nil, nil
			}
			allDiffsExempt := true
			hasDiff := false
			for i := range expParams {
				ek := classifyMySQLParamKind(expParams[i])
				ak := classifyMySQLParamKind(actParams[i])
				if ek != ak {
					return false, nil, false, nil, nil, nil
				}
				var pPath string
				switch ek {
				case autoLearnParamBytes:
					pPath = "body.parameters." + strconv.Itoa(i) + ".value.data"
				case autoLearnParamTime:
					pPath = "body.parameters." + strconv.Itoa(i) + ".value.value"
				default:
					pPath = "body.parameters." + strconv.Itoa(i) + ".value"
				}
				rRaw := autoLearnDisplayString(expParams[i].Value)
				lRaw := autoLearnDisplayString(actParams[i].Value)
				pair, pairEq, pairOneSide, pairBothDec := resolveMySQLWireStringPair(rRaw, lRaw)
				if !pairEq && !autoLearnParamValuesEqual(expParams[i].Value, actParams[i].Value) {
					hasDiff = true
					fastPaths = append(fastPaths, pPath)
					effRec, effLive := pair.rawRec, pair.rawLive
					switch {
					case pairBothDec:
						effRec, effLive = pair.decRec, pair.decLive
					case pairOneSide:
						rLikely := pair.rDec && dynamicval.IsLikelyWireBase64UTF8(pair.rawRec, pair.decRec)
						lLikely := pair.lDec && dynamicval.IsLikelyWireBase64UTF8(pair.rawLive, pair.decLive)
						if rLikely || lLikely {
							if pair.rDec {
								effRec = pair.decRec
							} else {
								effLive = pair.decLive
							}
						}
					}
					recDiffVals = append(recDiffVals, effRec)
					if !isMaskedDiff(cand, pPath, effRec, effLive) {
						unmaskedRecVals = append(unmaskedRecVals, effRec)
						unmaskedLiveVals = append(unmaskedLiveVals, effLive)
					}
					if !isExemptDiff(cand, pPath, effRec, effLive) {
						allDiffsExempt = false
					}
				}
				if ek == autoLearnParamBytes {
					eb, _ := expParams[i].Value.([]byte)
					ab, _ := actParams[i].Value.([]byte)
					if string(eb) != string(ab) {
						ej, eOK := gate.cachedRecJSON(cand, "parameters."+strconv.Itoa(i)+".value", string(eb))
						aj, aOK := gate.cachedLiveJSON("parameters."+strconv.Itoa(i)+".value", string(ab))
						if eOK != aOK || (eOK && !jsonContainersSameSchema(ej, aj)) {
							return false, nil, false, nil, nil, nil
						}
					}
				}
				if ek == autoLearnParamString {
					es, _ := expParams[i].Value.(string)
					as, _ := actParams[i].Value.(string)
					if es != as {
						sPair, sEq, _, _ := resolveMySQLWireStringPair(es, as)
						if sEq {
							continue
						}
						esCheck, asCheck := sPair.rawRec, sPair.rawLive
						recCachePath := "parameters." + strconv.Itoa(i) + ".value"
						liveCachePath := "parameters." + strconv.Itoa(i) + ".value"
						if sPair.rDec && (sPair.lDec || len(es) >= 12 || dynamicval.IsLikelyWireBase64UTF8(es, sPair.decRec)) && isJSONContainerString(sPair.decRec) {
							esCheck = sPair.decRec
							recCachePath += "#utf8"
						}
						if sPair.lDec && (sPair.rDec || len(as) >= 12 || dynamicval.IsLikelyWireBase64UTF8(as, sPair.decLive)) && isJSONContainerString(sPair.decLive) {
							asCheck = sPair.decLive
							liveCachePath += "#utf8"
						}
						ej, eOK := gate.cachedRecJSON(cand, recCachePath, esCheck)
						aj, aOK := gate.cachedLiveJSON(liveCachePath, asCheck)
						if eOK != aOK || (eOK && !jsonContainersSameSchema(ej, aj)) {
							return false, nil, false, nil, nil, nil
						}
					}
				}
			}
			_, expAttrs := executeBodyParameters(expExec, expCount, expQ)
			_, actAttrs := executeBodyParameters(actExec, gate.liveParams, liveSQL)
			if len(expAttrs) != len(actAttrs) {
				return false, nil, false, nil, nil, nil
			}
			for attrName, epA := range expAttrs {
				apA, hasAttr := actAttrs[attrName]
				if !hasAttr || classifyMySQLParamKind(epA) != classifyMySQLParamKind(apA) {
					return false, nil, false, nil, nil, nil
				}
				rRaw := autoLearnDisplayString(epA.Value)
				lRaw := autoLearnDisplayString(apA.Value)
				pair, pairEq, _, _ := resolveMySQLWireStringPair(rRaw, lRaw)
				if !pairEq && !autoLearnParamValuesEqual(epA.Value, apA.Value) {
					hasDiff = true
					aPath := "body.attributes." + attrName + ".value"
					fastPaths = append(fastPaths, aPath)
					recDiffVals = append(recDiffVals, pair.rawRec)
					if !isMaskedDiff(cand, aPath, pair.rawRec, pair.rawLive) {
						unmaskedRecVals = append(unmaskedRecVals, pair.rawRec)
						unmaskedLiveVals = append(unmaskedLiveVals, pair.rawLive)
					}
					if !isExemptDiff(cand, aPath, pair.rawRec, pair.rawLive) {
						allDiffsExempt = false
					}
				}
			}
			sort.Strings(fastPaths)
			return true, fastPaths, hasDiff && allDiffsExempt, unmaskedRecVals, unmaskedLiveVals, recDiffVals

		case comQuery:
			expQP, ok := cand.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
			if !ok || expQP == nil || len(expQP.Query) > defaultAutoLearnMaxRequestBodyBytes {
				return false, nil, false, nil, nil, nil
			}
			recID := sqlStatementIdentity(expQP.Query)
			recShape := extractQueryShape(recID)
			if recShape == nil || !recShape.ok || len(recShape.literals) != len(liveShape.literals) {
				return false, nil, false, nil, nil, nil
			}
			recLitKinds, kOK := extractSQLLiteralKinds(recID)
			if !kOK || len(recLitKinds) != len(liveLitKinds) {
				return false, nil, false, nil, nil, nil
			}
			allDiffsExempt := true
			hasDiff := false
			for i := range recLitKinds {
				if recLitKinds[i] != liveLitKinds[i] {
					return false, nil, false, nil, nil, nil
				}
				pPath := "body.query.literals." + strconv.Itoa(i)
				rUnq := unquoteSQLLiteral(recShape.literals[i])
				lUnq := unquoteSQLLiteral(liveShape.literals[i])
				pair, pairEq, pairOneSide, pairBothDec := resolveMySQLWireStringPair(rUnq, lUnq)
				if !pairEq && recShape.literals[i] != liveShape.literals[i] {
					hasDiff = true
					fastPaths = append(fastPaths, pPath)
					effRec, effLive := pair.rawRec, pair.rawLive
					switch {
					case pairBothDec:
						effRec, effLive = pair.decRec, pair.decLive
					case pairOneSide:
						rLikely := pair.rDec && dynamicval.IsLikelyWireBase64UTF8(pair.rawRec, pair.decRec)
						lLikely := pair.lDec && dynamicval.IsLikelyWireBase64UTF8(pair.rawLive, pair.decLive)
						if rLikely || lLikely {
							if pair.rDec {
								effRec = pair.decRec
							} else {
								effLive = pair.decLive
							}
						}
					}
					recDiffVals = append(recDiffVals, effRec)
					if !isMaskedDiff(cand, pPath, effRec, effLive) {
						unmaskedRecVals = append(unmaskedRecVals, effRec)
						unmaskedLiveVals = append(unmaskedLiveVals, effLive)
					}
					if !isExemptDiff(cand, pPath, effRec, effLive) {
						allDiffsExempt = false
					}
				}
				if recLitKinds[i] == autoLearnLitString && !pairEq && recShape.literals[i] != liveShape.literals[i] {
					esCheck, asCheck := pair.rawRec, pair.rawLive
					recCachePath := "query.literals." + strconv.Itoa(i)
					liveCachePath := "query.literals." + strconv.Itoa(i)
					if pair.rDec && (pair.lDec || len(rUnq) >= 12 || dynamicval.IsLikelyWireBase64UTF8(rUnq, pair.decRec)) && isJSONContainerString(pair.decRec) {
						esCheck = pair.decRec
						recCachePath += "#utf8"
					}
					if pair.lDec && (pair.rDec || len(lUnq) >= 12 || dynamicval.IsLikelyWireBase64UTF8(lUnq, pair.decLive)) && isJSONContainerString(pair.decLive) {
						asCheck = pair.decLive
						liveCachePath += "#utf8"
					}
					ej, eOK := gate.cachedRecJSON(cand, recCachePath, esCheck)
					aj, aOK := gate.cachedLiveJSON(liveCachePath, asCheck)
					if eOK != aOK || (eOK && !jsonContainersSameSchema(ej, aj)) {
						return false, nil, false, nil, nil, nil
					}
				}
			}
			sort.Strings(fastPaths)
			return true, fastPaths, hasDiff && allDiffsExempt, unmaskedRecVals, unmaskedLiveVals, recDiffVals
		}
		return false, nil, false, nil, nil, nil
	}

	sched := pauseSched
	if sched == nil {
		sched = integrations.RecordedWindowScheduleOf(mockDb)
	}
	firstTestStart := integrations.StartupCutoffOf(mockDb)
	if firstTestStart.IsZero() && sched != nil && sched.Len() > 0 {
		firstTestStart = sched.Window(0).Start
	}
	var curTest string
	var curStart, curEnd time.Time
	switch learnScope {
	case mocknoise.ScopeOpenTest:
		if sv, hasSV := integrations.SequenceViewOf(mockDb); hasSV {
			curTest = sv.Test
			curStart = sv.Start
			curEnd = sv.End
		}
		if sched != nil && curTest != "" {
			if tw, okTW := sched.Of(curTest); okTW {
				curStart = tw.Start
				curEnd = tw.End
			}
		}
		if curStart.IsZero() || curEnd.IsZero() || curStart.Equal(models.BaseTime) {
			var spanMin, spanMax time.Time
			addSpan := func(m *models.Mock) {
				if m == nil {
					return
				}
				ts := models.PlaceOf(m)
				if ts.IsZero() {
					return
				}
				if spanMin.IsZero() || ts.Before(spanMin) {
					spanMin = ts
				}
				if spanMax.IsZero() || ts.After(spanMax) {
					spanMax = ts
				}
			}
			if ol, okOL := mockDb.(integrations.OwnedLister); okOL && ol != nil {
				if _, owned, has := ol.OwnedRecordings(); has {
					for _, om := range owned {
						addSpan(om)
					}
				}
			}
			if spanMin.IsZero() {
				for _, cm := range cands {
					if testsOwn == nil || testsOwn(cm) {
						addSpan(cm)
					}
				}
			}
			if !spanMin.IsZero() {
				curStart = spanMin
				curEnd = spanMax
			}
		}
	case mocknoise.ScopePresentPause:
		if sched != nil && curPauseIdx > 0 && curPauseIdx <= sched.Len() {
			prevEnd := sched.Window(curPauseIdx - 1).End
			if curPauseIdx < sched.Len() {
				curStart = prevEnd
				curEnd = sched.Window(curPauseIdx).Start
			} else {
				curStart = prevEnd.Add(time.Nanosecond)
				curEnd = time.Time{}
			}
		}
	}

	sg, hasSG := mockDb.(integrations.StagingGenerations)
	isReadCmd := !mysqlCommandIsWrite(req, decodeCtx) && sqlIsReadOnly(liveSQL)
	isUsed := func(m *models.Mock) bool {
		if m == nil || m.Name == "" {
			return false
		}
		if learnScope == mocknoise.ScopeOpenTest && isReadCmd {
			for _, cm := range cands {
				if cm != nil && cm.Name == m.Name {
					return false
				}
			}
		}
		if hasSG && sg.MockSpent(m.Name) {
			return true
		}
		if learnScope == mocknoise.ScopePresentPause {
			return isMySQLOutsideMockUsed(mockDb, m.Name)
		}
		if sched != nil {
			if rp, okRP := integrations.RecordingPauseIndex(sched, m); okRP && rp > 0 {
				return isMySQLOutsideMockUsed(mockDb, m.Name)
			}
		}
		return false
	}

	// Singleflight set scan callbacks supplied to mocknoise.CollectForLearnWithKnown:
	// MySQL supplies only its request/field splitter and statement-shape key.
	rootDb := unwrapMySQLRootMockDb(mockDb)
	var prepByConnStmt map[mysqlAutoLearnPrepKey]string
	resolveScanExecQuery := func(m *models.Mock, rb *mysql.PacketBundle, ep *mysql.StmtExecutePacket) string {
		if q := rb.StoredQuery(); q != "" {
			return q
		}
		connID := ""
		if m != nil && m.Spec.Metadata != nil {
			connID = m.Spec.Metadata["connID"]
		}
		if prepByConnStmt != nil {
			if q, ok := prepByConnStmt[mysqlAutoLearnPrepKey{connID: connID, stmtID: ep.StatementID}]; ok && q != "" {
				return q
			}
		}
		if statementQuery != nil {
			if q, err := statementQuery(rb, connID, ep.StatementID); err == nil && q != "" {
				return q
			}
		}
		return ""
	}

	// source runs the bounded set scan independent of the leader caller's ctx
	// so leader cancellation never poisons concurrent healthy waiters sharing
	// CollectForLearnWithKnown's singleflight snapshot. Unnamed COM_STMT_EXECUTE
	// recordings (StoredQuery() == "") are deferred until after all
	// COM_STMT_PREPARE recordings have populated prepByConnStmt.
	source := func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
		mysqlAutoLearnIndexBuildCount.Add(1)
		if rootDb == nil {
			return false, nil
		}
		prepByConnStmt = make(map[mysqlAutoLearnPrepKey]string, 16)
		type deferredExec struct {
			name string
			mock *models.Mock
		}
		var deferredExecs []deferredExec
		stopped := false
		visitOne := func(name string, load func() (*models.Mock, error)) bool {
			var loaded *models.Mock
			var loadErr error
			didLoad := false
			cachedLoad := func() (*models.Mock, error) {
				if !didLoad {
					loaded, loadErr = load()
					didLoad = true
				}
				return loaded, loadErr
			}
			m, err := cachedLoad()
			if err != nil {
				if !visit(name, cachedLoad) {
					stopped = true
					return false
				}
				return true
			}
			if m != nil && m.Kind == models.MySQL && len(m.Spec.MySQLRequests) > 0 && m.Spec.MySQLRequests[0].Header != nil {
				rb := &m.Spec.MySQLRequests[0].PacketBundle
				switch rb.Header.Type {
				case comStmtPrepare:
					if prepPkt, okP := rb.Message.(*mysql.StmtPreparePacket); okP && prepPkt != nil && prepPkt.Query != "" {
						connID := ""
						if m.Spec.Metadata != nil {
							connID = m.Spec.Metadata["connID"]
						}
						for _, resp := range m.Spec.MySQLResponses {
							if okp, okResp := resp.Message.(*mysql.StmtPrepareOkPacket); okResp && okp != nil && okp.StatementID != 0 {
								prepByConnStmt[mysqlAutoLearnPrepKey{connID: connID, stmtID: okp.StatementID}] = prepPkt.Query
								break
							}
						}
					}
				case comStmtExecute:
					if rb.StoredQuery() == "" {
						deferredExecs = append(deferredExecs, deferredExec{name: name, mock: m})
						return true
					}
				}
			}
			if !visit(name, cachedLoad) {
				stopped = true
				return false
			}
			return true
		}
		whole, err := integrations.RangeAllRecordedSet(rootDb, visitOne)
		if err != nil || !whole || stopped {
			return whole, err
		}
		for _, de := range deferredExecs {
			dm := de.mock
			if !visit(de.name, func() (*models.Mock, error) { return dm, nil }) {
				break
			}
		}
		return true, nil
	}

	// mysqlCollectPIIFieldMatcher matches keployPIIFields path entries (such as
	// "mysql.email") regardless of whether keployPIINoise="1" is set, so
	// CollectForLearn always sees the named PII leaf path for both old
	// keployPIIFields-only and new keployPIIFields+keployPIINoise recordings.
	mysqlCollectPIIFieldMatcher := func(m *models.Mock) *mocknoise.RequestPlaceMatcher {
		if m == nil || m.Spec.Metadata == nil {
			return nil
		}
		rawPII := strings.TrimSpace(m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey])
		if rawPII == "" {
			return nil
		}
		shadow := &models.Mock{
			Spec: models.MockSpec{
				Metadata: map[string]string{
					mocknoise.PIIFieldsMetadataKey: rawPII,
				},
			},
		}
		if stamp := m.Spec.Metadata[mocknoise.PIIMetadataKey]; stamp != "" {
			shadow.Spec.Metadata[mocknoise.PIIMetadataKey] = stamp
		}
		return mocknoise.NewRequestPlaceMatcherWithOptions(shadow, mocknoise.RequestPlaceMatcherOptions{IgnoreMockNoise: true})
	}

	fields := func(m *models.Mock, emitField func(path, val string)) (body []byte, jsonBody *mocknoise.JSONBody, truncated bool, ok bool) {
		if m == nil {
			return nil, nil, false, true
		}
		// Hydrate spilled responses (>= 8 KiB) on a ShallowCopy so resident
		// spilled mocks stay spilled while their response scalars enter the
		// shared valOwners set.
		respMock := m
		if m.HasSpilledResponse() {
			cp := m.ShallowCopy()
			if err := cp.HydrateResponse(); err != nil {
				return nil, nil, false, false
			}
			respMock = cp
		}
		respTrunc := emitMySQLAutoLearnResponseScalars(respMock, emitField)
		if m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 || m.Spec.MySQLRequests[0].Header == nil {
			return nil, nil, respTrunc, true
		}
		rb := &m.Spec.MySQLRequests[0].PacketBundle
		switch rb.Header.Type {
		case comStmtPrepare:
			return nil, nil, respTrunc, true

		case comStmtExecute:
			ep, okE := rb.Message.(*mysql.StmtExecutePacket)
			if !okE || ep == nil {
				return nil, nil, respTrunc, true
			}
			q := resolveScanExecQuery(m, rb, ep)
			stmtParams := executeAttributesFrom(ep, -1)
			params, attrs := executeBodyParameters(ep, stmtParams, q)
			reqTrunc := respTrunc
			var scanParamCols []string
			var scanRPM *mocknoise.RequestPlaceMatcher
			if m.Spec.Metadata != nil && strings.TrimSpace(m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey]) != "" {
				scanParamCols = extractSQLValueFieldNames(q).paramCols
				scanRPM = mysqlCollectPIIFieldMatcher(m)
			}
			for i, p := range params {
				if p.Value == nil || p.Type == uint16(mysql.FieldTypeNULL) {
					continue
				}
				var pPath string
				switch classifyMySQLParamKind(p) {
				case autoLearnParamBytes:
					pPath = "body.parameters." + strconv.Itoa(i) + ".value.data"
				case autoLearnParamTime:
					pPath = "body.parameters." + strconv.Itoa(i) + ".value.value"
				default:
					pPath = "body.parameters." + strconv.Itoa(i) + ".value"
				}
				rRaw := autoLearnDisplayString(p.Value)
				if scanRPM != nil && i < len(scanParamCols) && scanParamCols[i] != "" {
					colPath := "mysql." + scanParamCols[i]
					if scanRPM.IsPlaceMasked(colPath, rRaw) && !scanRPM.IsPlaceMasked(pPath, rRaw) {
						pPath = colPath
					}
				}
				if rRaw != "" {
					if mysqlCollectEmitFieldValue(emitField, pPath, rRaw) {
						reqTrunc = true
					}
					if disp := dynamicval.WireBase64UTF8Display(rRaw); disp != "" && disp != rRaw {
						if mysqlCollectEmitFieldValue(emitField, pPath, disp) {
							reqTrunc = true
						}
					}
				}
				if ts, okTS := p.Value.(time.Time); okTS && !ts.IsZero() {
					if utc := ts.UTC().Format(time.RFC3339Nano); utc != rRaw {
						emitField(pPath, utc)
					}
				}
			}
			for attrName, p := range attrs {
				if p.Value == nil || p.Type == uint16(mysql.FieldTypeNULL) {
					continue
				}
				attrPath := "body.attributes." + attrName + ".value"
				if rRaw := autoLearnDisplayString(p.Value); rRaw != "" {
					if mysqlCollectEmitFieldValue(emitField, attrPath, rRaw) {
						reqTrunc = true
					}
					if disp := dynamicval.WireBase64UTF8Display(rRaw); disp != "" && disp != rRaw {
						if mysqlCollectEmitFieldValue(emitField, attrPath, disp) {
							reqTrunc = true
						}
					}
				}
				if ts, okTS := p.Value.(time.Time); okTS && !ts.IsZero() {
					if utc := ts.UTC().Format(time.RFC3339Nano); utc != autoLearnDisplayString(p.Value) {
						emitField(attrPath, utc)
					}
				}
			}
			rawBody, okB := mysqlRequestBody(rb, stmtParams, q)
			if !okB || len(rawBody) == 0 {
				return nil, nil, reqTrunc, true
			}
			if len(rawBody) > defaultAutoLearnMaxRequestBodyBytes {
				return nil, nil, true, true
			}
			learnBody := expandMySQLAutoLearnJSONBody(rawBody)
			return learnBody, mocknoise.NewJSONBody(learnBody), reqTrunc, true

		case comQuery:
			qp, okQ := rb.Message.(*mysql.QueryPacket)
			if !okQ || qp == nil {
				return nil, nil, respTrunc, true
			}
			reqTrunc := respTrunc
			var scanLitCols []string
			var scanRPM *mocknoise.RequestPlaceMatcher
			if m.Spec.Metadata != nil && strings.TrimSpace(m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey]) != "" {
				scanLitCols = extractSQLValueFieldNames(qp.Query).litCols
				scanRPM = mysqlCollectPIIFieldMatcher(m)
			}
			qID := sqlStatementIdentity(qp.Query)
			if shape := extractQueryShape(qID); shape != nil && shape.ok {
				for i, lit := range shape.literals {
					rUnq := unquoteSQLLiteral(lit)
					if rUnq != "" {
						pPath := "body.query.literals." + strconv.Itoa(i)
						if scanRPM != nil && i < len(scanLitCols) && scanLitCols[i] != "" {
							colPath := "mysql." + scanLitCols[i]
							if scanRPM.IsPlaceMasked(colPath, rUnq) && !scanRPM.IsPlaceMasked(pPath, rUnq) {
								pPath = colPath
							}
						}
						if mysqlCollectEmitFieldValue(emitField, pPath, rUnq) {
							reqTrunc = true
						}
						if disp := dynamicval.WireBase64UTF8Display(rUnq); disp != "" && disp != rUnq {
							if mysqlCollectEmitFieldValue(emitField, pPath, disp) {
								reqTrunc = true
							}
						}
					}
				}
			}
			if readsQueryAttributes(qp.Query) {
				for _, p := range qp.Parameters {
					if p.Name == "" || p.Value == nil || p.Type == uint16(mysql.FieldTypeNULL) {
						continue
					}
					attrPath := "body.attributes." + p.Name + ".value"
					if rRaw := autoLearnDisplayString(p.Value); rRaw != "" {
						if mysqlCollectEmitFieldValue(emitField, attrPath, rRaw) {
							reqTrunc = true
						}
						if disp := dynamicval.WireBase64UTF8Display(rRaw); disp != "" && disp != rRaw {
							if mysqlCollectEmitFieldValue(emitField, attrPath, disp) {
								reqTrunc = true
							}
						}
					}
				}
			}
			rawBody, okB := mysqlRequestBody(rb, -1, qp.Query)
			if !okB || len(rawBody) == 0 {
				return nil, nil, reqTrunc, true
			}
			if len(rawBody) > defaultAutoLearnMaxRequestBodyBytes {
				return nil, nil, true, true
			}
			learnBody := expandMySQLAutoLearnJSONBody(rawBody)
			return learnBody, mocknoise.NewJSONBody(learnBody), reqTrunc, true

		default:
			return nil, nil, respTrunc, true
		}
	}

	shapeOf := func(m *models.Mock) (string, bool) {
		if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 || m.Spec.MySQLRequests[0].Header == nil {
			return "", false
		}
		rb := &m.Spec.MySQLRequests[0].PacketBundle
		switch rb.Header.Type {
		case comStmtExecute:
			ep, okE := rb.Message.(*mysql.StmtExecutePacket)
			if !okE || ep == nil {
				return "", false
			}
			qID := sqlStatementIdentity(resolveScanExecQuery(m, rb, ep))
			if qID == "" {
				return "", false
			}
			return autoLearnStmtKey(comStmtExecute, qID), true
		case comQuery:
			qp, okQ := rb.Message.(*mysql.QueryPacket)
			if !okQ || qp == nil {
				return "", false
			}
			shape := extractQueryShape(sqlStatementIdentity(qp.Query))
			if shape == nil || !shape.ok {
				return "", false
			}
			return autoLearnStmtKey(comQuery, shape.template), true
		default:
			return "", false
		}
	}

	type tieCand struct {
		recIdx    int
		mock      *models.Mock
		fastPaths []string
	}
	type unmaskedNewIDCand struct {
		mock     *models.Mock
		recVals  []string
		liveVals []string
	}
	type ownSharedDiffRec struct {
		mockName string
		recVals  []string
	}
	var (
		otherCalls             []*models.Mock
		tieCands               []tieCand
		unmaskedNewIDCands     []unmaskedNewIDCand
		ownScopeDiffs          []ownSharedDiffRec
		hasAnyNonOwnSameShape  bool
		hasAnyConc             bool
		ownUnusedHasExactOrNew bool
		recIdxCounter          int
	)
	isOwnScopeCand := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		switch learnScope {
		case mocknoise.ScopeOpenTest:
			if testsOwn == nil || testsOwn(m) {
				return true
			}
			if isReadCmd && !m.TestModeInfo.IsFiltered {
				if ts := models.PlaceOf(m); !ts.IsZero() && !curStart.IsZero() && !curEnd.IsZero() && !ts.Before(curStart) && !ts.After(curEnd) {
					return true
				}
			}
			return false
		case mocknoise.ScopePresentPause:
			if sched == nil {
				return false
			}
			rp, okRP := integrations.RecordingPauseIndex(sched, m)
			return okRP && rp == curPauseIdx
		default:
			return false
		}
	}

	matchLive := func(m *models.Mock, _ []byte, _ *mocknoise.JSONBody) (exactMatch bool, newIDOnlyMatch bool, otherFieldVals map[string]string) {
		recIdx := recIdxCounter
		recIdxCounter++
		if m == nil {
			return false, false, nil
		}
		if m.TestModeInfo.Concurrent {
			hasAnyConc = true
		}
		if !isOwnScopeCand(m) {
			hasAnyNonOwnSameShape = true
		}
		// Exclusive writes in ScopeOpenTest never borrow from another test or
		// pause, so skip per-parameter inspection on non-own recordings (0
		// per-call maps; keeps 20k-recording scale sets fast).
		if learnScope == mocknoise.ScopeOpenTest && !isReadCmd && testsOwn != nil && !testsOwn(m) {
			return false, false, nil
		}
		structOK, fp, newIDOnly, unmaskedRec, unmaskedLive, recDiffs := checkStruct(m)
		if !structOK {
			otherCalls = append(otherCalls, m)
			return false, false, nil
		}
		exact := len(fp) == 0
		if newIDOnly && (len(unmaskedRec) > 0 || len(unmaskedLive) > 0) {
			unmaskedNewIDCands = append(unmaskedNewIDCands, unmaskedNewIDCand{
				mock:     m,
				recVals:  unmaskedRec,
				liveVals: unmaskedLive,
			})
		}
		if isOwnScopeCand(m) {
			if m.Name != "" && len(recDiffs) > 0 {
				ownScopeDiffs = append(ownScopeDiffs, ownSharedDiffRec{
					mockName: m.Name,
					recVals:  recDiffs,
				})
			}
			if !isUsed(m) {
				if exact || newIDOnly {
					ownUnusedHasExactOrNew = true
				} else {
					tieCands = append(tieCands, tieCand{
						recIdx:    recIdx,
						mock:      m,
						fastPaths: fp,
					})
				}
			}
		}
		return exact, newIDOnly, nil
	}

	maxMocks := int(autoLearnIndexMaxMocks.Load())
	if maxMocks <= 0 {
		maxMocks = defaultAutoLearnIndexMaxMocks
	}
	maxPerShape := maxMocks
	if maxPerShape > 25000 {
		maxPerShape = 25000
	}

	resolveMock := func(name string) (*models.Mock, bool) {
		if name == "" {
			return nil, false
		}
		hydrateIfSpilled := func(m *models.Mock) (*models.Mock, bool) {
			if m == nil || m.Name != name {
				return nil, false
			}
			if len(m.Spec.MySQLResponses) == 0 && m.HasSpilledResponse() {
				cp := *m
				if err := cp.HydrateResponse(); err != nil || len(cp.Spec.MySQLResponses) == 0 {
					return nil, false
				}
				return &cp, true
			}
			if len(m.Spec.MySQLResponses) == 0 {
				return nil, false
			}
			return m, true
		}
		for _, cm := range cands {
			if cm != nil && cm.Name == name {
				return hydrateIfSpilled(cm)
			}
		}
		if rootDb != nil {
			if m, supported, err := integrations.LoadWindowMockByName(rootDb, models.MySQL, name); err == nil && supported && m != nil {
				return hydrateIfSpilled(m)
			}
			var found *models.Mock
			_, _ = integrations.RangeAllRecordedSet(rootDb, func(visitName string, load func() (*models.Mock, error)) bool {
				if visitName != "" && visitName != name {
					return true
				}
				if load == nil {
					return true
				}
				m, err := load()
				if err == nil && m != nil && m.Name == name {
					found = m
					return false
				}
				return true
			})
			if found != nil {
				return hydrateIfSpilled(found)
			}
		}
		return nil, false
	}

	serveRecs, collectKnownInOther, collectComplete := mocknoise.CollectForLearnWithKnown(mocknoise.LearnCollectRequest{
		Ctx:                ctx,
		Engine:             gate.engine,
		SetCache:           setCache,
		SetGen:             setGen,
		Kind:               "",
		CacheNamespace:     "mysql",
		Scope:              learnScope,
		ShapeKey:           stmtKey,
		WindowSchedule:     sched,
		CurrentStart:       curStart,
		CurrentEnd:         curEnd,
		FirstTestStart:     firstTestStart,
		CurrentTestCase:    curTest,
		OriginMissing:      false,
		IsReadCall:         isReadCmd,
		IsUsed:             isUsed,
		Source:             source,
		ShapeOf:            shapeOf,
		Fields:             fields,
		MatchLive:          matchLive,
		Resolve:            resolveMock,
		MaxTotalRecordings: maxMocks,
		MaxPerShape:        maxPerShape,
	})
	if ctx != nil && ctx.Err() != nil {
		return mysqlAutoLearnResult{}
	}
	if !collectComplete {
		noticeMySQLAutoLearnIncompleteOnce(logger, mockDb, "mysql recorded set collection incomplete or over cap")
		return mysqlAutoLearnResult{outcome: mocknoise.LearnServeNotMine, denyReason: mocknoise.DenyIncompleteList}
	}
	if len(serveRecs) == 0 {
		return mysqlAutoLearnResult{}
	}

	_, inboundIdx, _ := integrations.DynamicValOriginIndex(mockDb)
	var sampleRecAt time.Time
	for _, m := range cands {
		if m != nil && !m.Spec.ReqTimestampMock.IsZero() {
			sampleRecAt = m.Spec.ReqTimestampMock
			break
		}
	}
	dvOpts := integrations.DynamicValOptions(mockDb, sampleRecAt)
	if inboundUnread {
		dvOpts.IndexIncomplete = true
	}
	if dvOpts.IndexIncomplete {
		noticeMySQLAutoLearnIncompleteOnce(logger, mockDb, "recorded set origin index incomplete")
		return mysqlAutoLearnResult{outcome: mocknoise.LearnServeNotMine, denyReason: mocknoise.DenyOriginIncomplete}
	}
	if len(dvOpts.SkippedBodies) > 0 {
		for _, m := range cands {
			if m != nil && slices.Contains(dvOpts.SkippedBodies, m.Name) {
				noticeMySQLAutoLearnIncompleteOnce(logger, mockDb, "candidate recording body skipped by origin index")
				return mysqlAutoLearnResult{}
			}
		}
	}
	// When a single oversized (>1 MiB) response caused dynamicval's KnownSet
	// phrase table to trip frozenPhraseCut without undecodable SkippedBodies,
	// keep full scalar/token origin checks (IsKnownValueAt, WasAnsweredBefore,
	// IsInboundFieldValue, inboundKS) while routing word/phrase checks through
	// inboundIdx + WasAnsweredBefore so one oversized blob does not disable
	// learning for unrelated recordings.
	if len(dvOpts.SkippedBodies) == 0 &&
		dvOpts.WasAnsweredWordBefore != nil &&
		dvOpts.WasAnsweredWordBefore("kp__phrase_cut_probe__9f4e2a", sampleRecAt) {
		if inboundIdx != nil {
			dvOpts.IsKnownWordOrPhrase = inboundIdx.HasOutsideWordOrPhrase
		} else {
			dvOpts.IsKnownWordOrPhrase = nil
		}
		dvOpts.WasAnsweredWordBefore = dvOpts.WasAnsweredBefore
	}

	// Collect names of exact-view concurrent-neighbour candidates (set by
	// ServeExactTestConcurrent on staged copies, not on disk mocks returned
	// by SetRecordedAll) so finalGate refuses learning and cross-scope
	// borrowing whenever any concurrent neighbor exists, while Tier 1 exact
	// and Tier 3 in-scope masked-only serving remain allowed.
	var concNames []string
	for _, cm := range cands {
		if cm != nil && cm.TestModeInfo.Concurrent && cm.Name != "" {
			concNames = append(concNames, cm.Name)
		}
	}
	if ol, okOL := mockDb.(integrations.OwnedLister); okOL && ol != nil {
		if _, owned, has := ol.OwnedRecordings(); has {
			for _, om := range owned {
				if om != nil && om.TestModeInfo.Concurrent && om.Name != "" && !slices.Contains(concNames, om.Name) {
					concNames = append(concNames, om.Name)
				}
			}
		}
	}
	if len(concNames) > 0 {
		hasAnyConc = true
	}

	isOwnSiblingSharedRecVal := func(chosenMock, trimmed string) bool {
		if learnScope != mocknoise.ScopeOpenTest || len(ownScopeDiffs) < 2 || hasAnyNonOwnSameShape {
			return false
		}
		inChosen := false
		inSibling := false
		for _, od := range ownScopeDiffs {
			for _, rv := range od.recVals {
				if strings.TrimSpace(rv) == trimmed {
					if od.mockName == chosenMock {
						inChosen = true
					} else {
						inSibling = true
					}
				}
			}
		}
		return inChosen && inSibling
	}

	knownInOther := func(chosenMock, val string) (bool, bool) {
		trimmed := strings.TrimSpace(val)
		if inboundIdx != nil && inboundIdx.HasAnyInboundFieldValue(val) {
			return true, true
		}
		if dvOpts.WasAnsweredBefore != nil && dvOpts.WasAnsweredBefore(trimmed, sampleRecAt) {
			return true, true
		}
		known, okK := collectKnownInOther(chosenMock, val)
		if !okK {
			return false, false
		}
		if known {
			// When a multi-row open test (e.g. INSERT INTO order_items with two
			// own sibling rows) shares a single freshly-generated ID across its
			// own rows and no other test/response/inbound owns it, do not treat
			// the test's own sibling row as a foreign customer recording.
			if isOwnSiblingSharedRecVal(chosenMock, trimmed) {
				return false, true
			}
			return true, true
		}
		if ts, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
			if utc := ts.UTC().Format(time.RFC3339Nano); utc != val {
				kUTC, okUTC := collectKnownInOther(chosenMock, utc)
				if !okUTC {
					return false, false
				}
				if kUTC {
					return true, true
				}
			}
		}
		return false, true
	}
	knownInOtherRef = func(chosenMock, val string) bool {
		known, okK := knownInOther(chosenMock, val)
		return !okK || known
	}

	// When multiple unused own-scope non-concurrent candidates share the exact
	// same minimal differing field set (no exact match and no NewIDOnlyMatch),
	// rank by non-date token overlap (learn.whotext reversed-order tie-break)
	// before LearnServe's recorded-order selection, keeping only top-scoring
	// candidates when a strict overlap winner exists.
	if !ownUnusedHasExactOrNew && !hasAnyConc && len(tieCands) > 1 {
		basePaths := tieCands[0].fastPaths
		allSamePaths := len(basePaths) > 0
		for i := 1; i < len(tieCands) && allSamePaths; i++ {
			if !slices.Equal(tieCands[i].fastPaths, basePaths) {
				allSamePaths = false
			}
		}
		if allSamePaths {
			scores := make([]int, len(tieCands))
			maxScore := 0
			minScore := 0
			for i, tc := range tieCands {
				sc := autoLearnSameFieldOverlapScore(gate, tc.mock, tc.fastPaths)
				scores[i] = sc
				if i == 0 || sc > maxScore {
					maxScore = sc
				}
				if i == 0 || sc < minScore {
					minScore = sc
				}
			}
			if maxScore > 0 && maxScore > minScore {
				var dropIdxs []int
				for i, tc := range tieCands {
					if scores[i] < maxScore {
						dropIdxs = append(dropIdxs, tc.recIdx)
					}
				}
				if len(dropIdxs) > 0 {
					keptRecs := make([]mocknoise.LearnServeRecording, 0, len(serveRecs)-len(dropIdxs))
					for i, rec := range serveRecs {
						if slices.Contains(dropIdxs, i) {
							continue
						}
						keptRecs = append(keptRecs, rec)
					}
					serveRecs = keptRecs
				}
			}
		}
	}

	step2RefusesID := func(cand *models.Mock, path, recVal, liveVal string) bool {
		lc := getLctx()
		if cand == nil || lc == nil || lc.rule5 == nil {
			return true
		}
		field, okF := mysqlNoiseKeyToClearField(reqType, path)
		if !okF {
			return true
		}
		return lc.rule5.RefusesField(cand, field, recVal, liveVal)
	}

	extraForbidden := func(path string) bool {
		colName, _ := resolveMySQLDynamicField(path, fnames, attrNames)
		if mocknoise.IsForbiddenLearnField(colName) || isMySQLIdentityFieldName(colName) {
			return true
		}
		if sub := mysqlJSONLeafSubpath(path); sub != "" && mysqlJSONSubpathHasIdentity(colName, sub) {
			return true
		}
		if len(jsonPathParamTargets) > 0 {
			if rest, okP := strings.CutPrefix(path, "body.parameters."); okP {
				if dot := strings.IndexByte(rest, '.'); dot > 0 {
					if idxPos, err := strconv.Atoi(rest[:dot]); err == nil {
						if jp, hasJP := jsonPathParamTargets[idxPos]; hasJP && (mocknoise.IsForbiddenLearnField(jp) || isMySQLJSONPathIdentity(jp)) {
							return true
						}
					}
				}
			}
		}
		if len(jsonPathLitTargets) > 0 {
			if rest, okL := strings.CutPrefix(path, "body.query.literals."); okL {
				idxStr := rest
				if dot := strings.IndexByte(rest, '.'); dot > 0 {
					idxStr = rest[:dot]
				}
				if idxPos, err := strconv.Atoi(idxStr); err == nil {
					if jp, hasJP := jsonPathLitTargets[idxPos]; hasJP && (mocknoise.IsForbiddenLearnField(jp) || isMySQLJSONPathIdentity(jp)) {
						return true
					}
				}
			}
		}
		return false
	}

	normalizePath := func(p string) (string, bool) {
		if !isMySQLAutoLearnValuePath(reqType, p) {
			return "", false
		}
		if autoLearnPathHasRegexGuard(gate.userBodyNoise, p) {
			return "", false
		}
		return p, true
	}

	// Build effective user noise including leftOut so EvaluateLearnGuard never
	// marks left-out or user-configured paths.
	effUserNoise := gate.userBodyNoise
	if len(leftOut) > 0 {
		effUserNoise = make(map[string][]string, len(gate.userBodyNoise)+len(leftOut))
		for k, v := range gate.userBodyNoise {
			effUserNoise[k] = v
		}
		for _, p := range leftOut {
			effUserNoise[p] = []string{}
		}
	}

	testDirty := integrations.IsLearnWindowDirty(mockDb)
	listComplete := collectComplete && !dvOpts.IndexIncomplete
	learnLiveBody := expandMySQLAutoLearnJSONBody(liveBody)
	liveJSON := mocknoise.NewJSONBody(learnLiveBody)

	adapter := mysqlLearnServeAdapter{
		leafExtractor: mocknoise.JSONBodyLeafExtractor(),
		isOtherCall: func(cand *models.Mock) bool {
			if cand != nil && learnScope == mocknoise.ScopeOpenTest && testsOwn != nil && !testsOwn(cand) {
				if !isReadCmd {
					return true
				}
				if cand.TestModeInfo.IsFiltered {
					if ts := models.PlaceOf(cand); !ts.IsZero() && !curStart.IsZero() && !curEnd.IsZero() && !ts.Before(curStart) && !ts.After(curEnd) {
						return true
					}
				}
			}
			return slices.Contains(otherCalls, cand)
		},
		finalGate: func(cand *models.Mock, learning bool, fromOtherScope bool) bool {
			if cand == nil {
				return false
			}
			if len(concNames) > 0 && (learning || fromOtherScope) {
				return false
			}
			if !learning {
				for _, nc := range unmaskedNewIDCands {
					if nc.mock == nil || (nc.mock != cand && (nc.mock.Name == "" || nc.mock.Name != cand.Name)) {
						continue
					}
					for _, rv := range nc.recVals {
						if known, okK := knownInOther(cand.Name, rv); !okK || known {
							return false
						}
					}
					for _, lv := range nc.liveVals {
						if known, okK := knownInOther(cand.Name, lv); !okK || known {
							return false
						}
					}
					break
				}
			} else {
				var diffPaths []string
				if cand.Spec.Metadata != nil {
					if rawStamp := cand.Spec.Metadata[mocknoise.AutoLearnedNoiseMetaKey]; rawStamp != "" {
						diffPaths = models.SplitAutoLearnedNoiseStamp(rawStamp)
					}
				}
				if len(diffPaths) == 0 {
					for p := range cand.Spec.ReqBodyNoise {
						diffPaths = append(diffPaths, p)
					}
					sort.Strings(diffPaths)
				}
				if mysqlAutoLearnPostGuardRefuses(mockDb, gate, inboundIdx, fnames, attrNames, cand, diffPaths, learnScope, knownInOther) {
					return false
				}
			}
			if msGate != nil && !msGate.Allow(cand) {
				return false
			}
			return true
		},
		knownInOther:   knownInOther,
		step2RefusesID: step2RefusesID,
		isExemptDiff:   isExemptDiff,
		normalizePath:  normalizePath,
		extraForbidden: extraForbidden,
		matchOtherPause: func(_ *models.Mock, exactMatch, newIDOnlyMatch bool) bool {
			return exactMatch || newIDOnlyMatch
		},
		consume: func(original, finished *models.Mock, learned bool) bool {
			if original == nil || (ctx != nil && ctx.Err() != nil) {
				return false
			}
			if finished == nil {
				finished = original
			}
			if learnScope == mocknoise.ScopePresentPause {
				if !claimMySQLOutsideChangedMock(mockDb, original.Name) {
					return false
				}
				if learned {
					if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
						_ = dbUsed.MarkMockAsUsed(*finished)
					}
				}
				if original.Name != "" {
					_ = integrations.RecordColdCacheRead(mockDb, models.MySQL, "", "", original.Name)
				}
				return true
			}
			if integrations.RefusesAnswer(mockDb, original) {
				return false
			}
			if isReadCmd && learned {
				if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
					_ = dbUsed.MarkMockAsUsed(*finished)
				}
				if original.Name != "" {
					_ = integrations.RecordColdCacheRead(mockDb, models.MySQL, "", "", original.Name)
				}
				return true
			}
			if !consumeMySQLFinishedAutoLearnMock(ctx, logger, original, finished, mockDb) {
				return false
			}
			if original.Name != "" && testsOwn != nil && testsOwn(original) {
				markMySQLOwnTestIndexConsumed(mockDb, original.Name)
			}
			return true
		},
	}

	serveRes := mocknoise.LearnServe(
		gate.engine,
		models.MySQL,
		learnScope,
		stmtKey,
		setGen,
		integrations.LearnEnded(mockDb),
		testDirty,
		learnLiveBody,
		liveJSON,
		effUserNoise,
		dvOpts,
		inboundKS,
		serveRecs,
		listComplete,
		adapter,
	)

	switch serveRes.Outcome {
	case mocknoise.LearnServeServe:
		served := serveRes.Served
		if served == nil {
			served = serveRes.Chosen
		}
		if served == nil {
			return mysqlAutoLearnResult{outcome: mocknoise.LearnServeNotMine}
		}
		if !serveRes.Learned {
			return mysqlAutoLearnResult{
				outcome:               mocknoise.LearnServeServe,
				mock:                  served,
				consumed:              serveRes.Consumed,
				answerWithoutLearning: true,
				usedOtherTest:         serveRes.UsedOtherTest,
				usedOtherPause:        serveRes.UsedOtherPause,
				usedOtherScope:        serveRes.UsedOtherScope,
			}
		}
		return mysqlAutoLearnResult{
			outcome:      mocknoise.LearnServeServe,
			mock:         served,
			stampedClone: serveRes.StampedClone,
			consumed:     serveRes.Consumed,
			drift:        serveRes.Drift,
			emitNotice:   serveRes.EmitNotice,
		}
	case mocknoise.LearnServeRefuse:
		return mysqlAutoLearnResult{outcome: mocknoise.LearnServeRefuse, denyReason: serveRes.DenyReason}
	default:
		return mysqlAutoLearnResult{outcome: mocknoise.LearnServeNotMine, denyReason: serveRes.DenyReason}
	}
}

func mysqlAutoLearnPostGuardRefuses(
	mockDb integrations.MockMemDb,
	gate *strictGate,
	inboundIdx interface {
		HasInboundFieldValue(fieldName, val string) bool
		HasAnyInboundFieldValue(val string) bool
	},
	fnames sqlFieldNames,
	attrNames []string,
	chosen *models.Mock,
	diffPaths []string,
	learnScope mocknoise.LearnScope,
	collectKnownInOther func(chosenMock, val string) (bool, bool),
) bool {
	if gate == nil || chosen == nil || len(diffPaths) == 0 {
		return true
	}
	for _, p := range diffPaths {
		if autoLearnPathHasRegexGuard(chosen.Spec.ReqBodyNoise, p) {
			return true
		}
	}
	liveRaw, ok := gate.liveRequestBody()
	if !ok || len(liveRaw) == 0 {
		return true
	}
	var liveMap, recMap map[string]any
	decL := json.NewDecoder(bytes.NewReader(expandMySQLAutoLearnJSONBody(liveRaw)))
	decL.UseNumber()
	if err := decL.Decode(&liveMap); err != nil || liveMap == nil {
		return true
	}
	if recRaw, okR := gate.recordedBody(chosen); okR && len(recRaw) > 0 {
		decR := json.NewDecoder(bytes.NewReader(expandMySQLAutoLearnJSONBody(recRaw)))
		decR.UseNumber()
		_ = decR.Decode(&recMap)
	}
	chosenKey := chosen.Name
	dvOpts := integrations.DynamicValOptions(mockDb, chosen.Spec.ReqTimestampMock)

	checkLeaf := func(path, fieldName string, lv any) bool {
		if mocknoise.IsForbiddenLearnField(fieldName) || isMySQLIdentityFieldName(fieldName) {
			return true
		}
		readings := mysqlWireStringReadings(lv)
		for _, lr := range readings {
			sv := autoLearnDisplayString(lr)
			if sv == "" {
				continue
			}
			if isAutoLearnRedactedPlaceholder(sv) || isMySQLWHOPrefixedIDValue(sv) || mysqlStringHasMalformedOrTrailingJSON(sv) {
				return true
			}
			if len(readings) > 1 {
				if dvOpts.IsKnownValueAt != nil && dvOpts.IsKnownValueAt(sv, chosen.Spec.ReqTimestampMock) {
					return true
				} else if dvOpts.IsKnownValue != nil && dvOpts.IsKnownValue(sv) {
					return true
				}
				if collectKnownInOther != nil {
					if known, okK := collectKnownInOther(chosenKey, sv); !okK || known {
						return true
					}
				}
			}
			if inboundIdx != nil && ((fieldName != "" && inboundIdx.HasInboundFieldValue(fieldName, sv)) || inboundIdx.HasAnyInboundFieldValue(sv)) {
				return true
			}
			if dvOpts.WasAnsweredBefore != nil && dvOpts.WasAnsweredBefore(sv, chosen.Spec.ReqTimestampMock) {
				return true
			}
			if shortNorm := strings.TrimSpace(unquoteSQLLiteral(sv)); len(shortNorm) > 0 && len(shortNorm) < 3 {
				if mysqlEarlierAnswerHasShortScalar(mockDb, chosenKey, chosen.Spec.ReqTimestampMock, shortNorm) {
					return true
				}
			}
			if collectKnownInOther != nil && mysqlJSONLeafSubpath(path) != "" && (learnScope == mocknoise.ScopePresentPause || mocknoise.LooksLikeIDValue(sv)) {
				if known, okK := collectKnownInOther(chosenKey, sv); !okK || known {
					return true
				}
			}
		}
		return false
	}

	for _, p := range diffPaths {
		dotted := strings.TrimPrefix(p, "body.")
		colName, _ := resolveMySQLDynamicField(p, fnames, attrNames)
		fieldName := colName
		if sub := mysqlJSONLeafSubpath(p); sub != "" {
			fieldName = strings.TrimSuffix(sub[strings.LastIndexByte(sub, '.')+1:], "[]")
		}
		var liveVals, recVals []any
		if v, _, found := unwrapAutoLearnTypedEnvelope(liveMap, dotted); found {
			liveVals = []any{v}
		} else if !collectAutoLearnPathVals(liveMap, strings.Split(dotted, "."), func(v any) { liveVals = append(liveVals, v) }) || len(liveVals) == 0 {
			return true
		}
		if recMap != nil {
			if rv, _, rFound := unwrapAutoLearnTypedEnvelope(recMap, dotted); rFound {
				recVals = []any{rv}
			} else {
				collectAutoLearnPathVals(recMap, strings.Split(dotted, "."), func(v any) { recVals = append(recVals, v) })
			}
		}
		for _, lv := range liveVals {
			if checkLeaf(p, fieldName, lv) {
				return true
			}
		}
		for _, rv := range recVals {
			if checkLeaf(p, fieldName, rv) {
				return true
			}
		}
	}
	return false
}

func extractMySQLJSONLeafStrings(vals []string, sub string) []string {
	segs := strings.Split(sub, ".")
	var out []string
	for _, raw := range vals {
		if s := strings.TrimSpace(dynamicval.WireBase64UTF8Display(unquoteSQLLiteral(raw))); len(s) >= 2 && s[0] == '{' {
			d := json.NewDecoder(strings.NewReader(s))
			d.UseNumber()
			var doc any
			if d.Decode(&doc) == nil && doc != nil {
				collectAutoLearnPathVals(doc, segs, func(v any) {
					if sv := autoLearnDisplayString(v); sv != "" {
						out = append(out, sv)
					}
				})
			}
		}
	}
	return out
}

func mysqlJSONSubpathHasIdentity(parent, sub string) bool {
	ancID := isMySQLIdentityEntityName(parent)
	for _, rawSeg := range strings.Split(sub, ".") {
		seg := strings.TrimSuffix(rawSeg, "[]")
		if isMySQLIdentityFieldName(seg) || isMySQLNestedIdentityKey(parent, seg) || (ancID && isMySQLIdentityLeafName(seg)) {
			return true
		}
		ancID = ancID || isMySQLIdentityEntityName(seg)
		parent = seg
	}
	return false
}

func mysqlJSONLeafSubpath(path string) string {
	if rest, ok := strings.CutPrefix(path, "body.parameters."); ok {
		if _, sub, okV := strings.Cut(rest, ".value."); okV {
			return sub
		}
	}
	if rest, ok := strings.CutPrefix(path, "body.query.literals."); ok {
		if _, sub, okS := strings.Cut(rest, "."); okS {
			return sub
		}
	}
	return ""
}

// isMySQLWHOPrefixedIDValue reports whether s is an identifier-shaped value
// whose leading prefix before '-', '_', or ':' belongs to the shared WHO
// identity vocabulary (e.g. "cust-24567", "acct-2002", "user-4711",
// "tenant-99"), while permitting non-WHO prefixes such as "ord-001",
// "job-4711", and "run-99999".
func isMySQLWHOPrefixedIDValue(s string) bool {
	s = strings.TrimSpace(unquoteSQLLiteral(strings.TrimSpace(s)))
	if s == "" || isJSONContainerString(s) || !mocknoise.LooksLikeIDValue(s) {
		return false
	}
	sep := strings.IndexAny(s, "-_:")
	if sep <= 0 || sep >= len(s)-1 {
		return false
	}
	prefix := s[:sep]
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return mocknoise.IsWHOField(prefix)
}

// mysqlDetectUnclearIsScalarWHO reports whether an unmarked VerdictUnclear pick
// during an active noise-detection learning pass differs on a scalar WHO SQL
// column (such as partner/customer/tenant). JSON container columns (such as
// profile='{"id":7,"event_id":"<uuid>"}') return false so an inner exempt UUID
// continues to serve without writing a blanket mark.
func mysqlDetectUnclearIsScalarWHO(gate *strictGate, mock *models.Mock, unclearPath, liveSQL string) bool {
	if gate == nil || mock == nil || unclearPath == "" || liveSQL == "" {
		return false
	}
	colName, _ := resolveMySQLDynamicField(unclearPath, extractSQLValueFieldNames(liveSQL), nil)
	if colName == "" || !mocknoise.IsWHOField(colName) {
		return false
	}
	if liveMap, ok := gate.liveBodyMapFor(mock); ok && liveMap != nil {
		dotted := strings.TrimPrefix(unclearPath, "body.")
		if v, _, found := unwrapAutoLearnTypedEnvelope(liveMap, dotted); found {
			for _, lr := range mysqlWireStringReadings(v) {
				if s := unquoteSQLLiteral(autoLearnDisplayString(lr)); isJSONContainerString(s) {
					return false
				}
			}
		}
	}
	return true
}
