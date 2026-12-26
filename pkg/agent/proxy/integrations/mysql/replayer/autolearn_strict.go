package replayer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"

	// vitesslog must load before any vitess code logs: see that package.
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/vitesslog"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"vitess.io/vitess/go/vt/sqlparser"
)

const (
	defaultAutoLearnIndexMaxMocks             = 65536
	defaultAutoLearnIndexMaxAnswerBytes       = 64 << 20
	defaultAutoLearnIndexMaxSingleAnswerBytes = 1 << 20
	defaultAutoLearnMaxRequestBodyBytes       = 512 << 10
	autoLearnUntimedOrderBase                 = int64(1) << 60
	autoLearnMaxJSONDepth                     = 32
)

var (
	mysqlAutoLearnIndexBuildCount atomic.Int64
	autoLearnIndexMaxMocks        atomic.Int64
)

func init() {
	autoLearnIndexMaxMocks.Store(defaultAutoLearnIndexMaxMocks)
}

type autoLearnLiteralKind uint8

const (
	autoLearnLitOther autoLearnLiteralKind = iota
	autoLearnLitString
	autoLearnLitNumber
	autoLearnLitBinary
)

func classifySQLLiteralKind(t sqlparser.ValType) autoLearnLiteralKind {
	switch t {
	case sqlparser.StrVal:
		return autoLearnLitString
	case sqlparser.IntVal, sqlparser.FloatVal, sqlparser.DecimalVal:
		return autoLearnLitNumber
	default:
		return autoLearnLitBinary
	}
}

func extractSQLLiteralKinds(sqlText string) (kinds []autoLearnLiteralKind, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			kinds, ok = nil, false
		}
	}()
	parser, err := sqlparser.New(sqlparser.Options{})
	if err != nil {
		return nil, false
	}
	stmt, err := parser.Parse(sqlText)
	if err != nil {
		return nil, false
	}
	if c, isCommented := stmt.(sqlparser.Commented); isCommented {
		c.SetComments(nil)
	}
	sqlparser.Rewrite(stmt, func(cursor *sqlparser.Cursor) bool {
		if lit, isLit := cursor.Node().(*sqlparser.Literal); isLit {
			kinds = append(kinds, classifySQLLiteralKind(lit.Type))
			cursor.Replace(sqlparser.NewArgument("kp_lit_" + strconv.Itoa(len(kinds))))
		}
		return true
	}, nil)
	return kinds, true
}

type autoLearnParamKind uint8

const (
	autoLearnParamNull autoLearnParamKind = iota
	autoLearnParamString
	autoLearnParamNumber
	autoLearnParamBool
	autoLearnParamBytes
	autoLearnParamTime
	autoLearnParamOther
)

func classifyMySQLParamKind(p mysql.Parameter) autoLearnParamKind {
	if p.Value == nil || p.Type == uint16(mysql.FieldTypeNULL) {
		return autoLearnParamNull
	}
	switch p.Value.(type) {
	case string:
		return autoLearnParamString
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number:
		return autoLearnParamNumber
	case bool:
		return autoLearnParamBool
	case []byte:
		return autoLearnParamBytes
	case time.Time:
		return autoLearnParamTime
	default:
		return autoLearnParamOther
	}
}

// jsonContainersSameSchema reports whether two decoded JSON values share the
// exact same structure, key set, array lengths, nullability, and leaf types
// (differing only in scalar values), bounded to autoLearnMaxJSONDepth.
func jsonContainersSameSchema(a, b any) bool {
	return jsonContainersSameSchemaDepth(a, b, 0)
}

func jsonContainersSameSchemaDepth(a, b any, depth int) bool {
	if depth > autoLearnMaxJSONDepth {
		return false
	}
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, ae := range av {
			be, exists := bv[k]
			if !exists || !jsonContainersSameSchemaDepth(ae, be, depth+1) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !jsonContainersSameSchemaDepth(av[i], bv[i], depth+1) {
				return false
			}
		}
		return true
	case string:
		_, ok := b.(string)
		return ok
	case bool:
		_, ok := b.(bool)
		return ok
	case json.Number, float64, float32, int, int64, uint64:
		switch b.(type) {
		case json.Number, float64, float32, int, int64, uint64:
			return true
		default:
			return false
		}
	default:
		return false
	}
}

// isMySQLAutoLearnValuePath reports whether path names a learnable value field
// for reqType (parameter value, inline SQL literal, or read attribute value),
// never a statement template, metadata, type, unsigned flag, or whole body.
func isMySQLAutoLearnValuePath(reqType, path string) bool {
	if rest, ok := strings.CutPrefix(path, "body.parameters."); ok && reqType == comStmtExecute {
		idx, field, hasField := strings.Cut(rest, ".")
		if !hasField || idx == "" {
			return false
		}
		if _, err := strconv.Atoi(idx); err != nil {
			return false
		}
		return field == "value" || strings.HasPrefix(field, "value.")
	}
	if rest, ok := strings.CutPrefix(path, "body.query.literals."); ok && reqType == comQuery {
		if rest == "" {
			return false
		}
		idx, _, _ := strings.Cut(rest, ".")
		_, err := strconv.Atoi(idx)
		return err == nil
	}
	if rest, ok := strings.CutPrefix(path, "body.attributes."); ok && (reqType == comQuery || reqType == comStmtExecute) {
		return strings.HasSuffix(rest, ".value") || strings.Contains(rest, ".value.")
	}
	return false
}

// isSafeAutoLearnIdentSegment reports whether seg is a short plain field name
// identifier (never an email, phone number, PIN, UUID, or arbitrary map key
// carrying user data).
func isSafeAutoLearnIdentSegment(seg string) bool {
	if len(seg) == 0 || len(seg) > 32 {
		return false
	}
	c0 := seg[0]
	if (c0 < 'a' || c0 > 'z') && (c0 < 'A' || c0 > 'Z') && c0 != '_' {
		return false
	}
	for i := 1; i < len(seg); i++ {
		c := seg[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// sanitizeMySQLAutoLearnDisplayPath ensures user-facing refusal hints and info
// logs never emit dynamic map-key values (such as emails, phones, PINs, or
// user IDs embedded as JSON object keys). Plain index/field paths are returned
// unchanged; JSON subpaths containing non-identifier segments collapse to the
// parent parameter/literal value path.
func sanitizeMySQLAutoLearnDisplayPath(path string) string {
	if rest, ok := strings.CutPrefix(path, "body.parameters."); ok {
		idx, field, hasField := strings.Cut(rest, ".")
		if !hasField {
			return path
		}
		if field == "value" {
			return path
		}
		if sub, hasSub := strings.CutPrefix(field, "value."); hasSub {
			for _, seg := range strings.Split(sub, ".") {
				if !isSafeAutoLearnIdentSegment(seg) {
					return "body.parameters." + idx + ".value"
				}
			}
			return path
		}
	}
	if rest, ok := strings.CutPrefix(path, "body.query.literals."); ok {
		idx, sub, hasSub := strings.Cut(rest, ".")
		if !hasSub {
			return path
		}
		for _, seg := range strings.Split(sub, ".") {
			if !isSafeAutoLearnIdentSegment(seg) {
				return "body.query.literals." + idx
			}
		}
		return path
	}
	if rest, ok := strings.CutPrefix(path, "body.attributes."); ok {
		if attrName, _, hasVal := strings.Cut(rest, ".value"); hasVal {
			if !isSafeAutoLearnIdentSegment(attrName) {
				return "body.attributes"
			}
		}
	}
	return path
}

// mysqlAutoLearnAuthMatches enforces strict WHO isolation (database user and
// database name) during auto-learning: any known user or database difference
// (or an unknown live identity against a recorded identity) is a hard refusal.
func mysqlAutoLearnAuthMatches(mockDb integrations.MockMemDb, cand *models.Mock, decodeCtx *wire.DecodeContext) bool {
	if cand == nil {
		return false
	}
	if decodeCtx == nil {
		return true
	}
	if mysqlOwnAuthIsOtherKnown(mockDb, cand, decodeCtx) {
		return false
	}
	recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, cand, true)
	if decodeCtx.UsernameUnknown && recUser != "" {
		return false
	}
	if decodeCtx.DatabaseUnknown && recDB != "" {
		return false
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveUser != "" && recUser != "" && recUser != liveUser {
		return false
	}
	if liveDB != "" && recDB != "" && !strings.EqualFold(recDB, liveDB) {
		return false
	}
	return true
}

var mysqlIdentityNameCleaner = strings.NewReplacer("_", "", "-", "")

// isMySQLIdentityFieldName reports whether a SQL column name or JSON key names
// a principal, tenant, account, or credential identity field that must never
// be auto-learned as noise. Underscores and hyphens are stripped after
// lowercasing so snake_case, kebab-case, and camelCase spellings match alike.
func isMySQLIdentityFieldName(name string) bool {
	s := strings.ToLower(strings.TrimSpace(name))
	if s == "" {
		return false
	}
	if dot := strings.LastIndexByte(s, '.'); dot >= 0 && dot+1 < len(s) {
		s = s[dot+1:]
	}
	s = strings.Trim(s, "`\"[]")
	s = mysqlIdentityNameCleaner.Replace(s)
	switch s {
	case "user", "username", "userid", "useruuid", "userlogin", "useremail",
		"owner", "ownerid", "owneruuid", "owneremail",
		"tenant", "tenantid", "tenantuuid", "tenantcode", "tenantname", "tenantslug",
		"org", "orgid", "orguuid", "orgcode", "orgname",
		"organization", "organizationid", "organizationuuid", "organizationcode", "organizationname",
		"company", "companyid", "companycode", "companyname",
		"merchant", "merchantid", "merchantcode", "merchantname",
		"workspace", "workspaceid", "workspacename",
		"store", "storeid", "shop", "shopid", "branch", "branchid",
		"account", "accountid", "accountuuid", "accountnumber", "accountno", "accountcode", "accountname", "accountemail",
		"customer", "customerid", "customeruuid", "customeremail", "customercode", "customername",
		"client", "clientid", "clientsecret",
		"member", "memberid", "memberemail",
		"project", "projectid", "team", "teamid",
		"vendor", "vendorid", "buyer", "buyerid", "seller", "sellerid",
		"payer", "payerid", "payee", "payeeid",
		"recipient", "recipientid", "sender", "senderid",
		"author", "authorid", "creator", "creatorid",
		"createdby", "updatedby", "assignee", "assigneeid",
		"email", "role", "roles", "scope", "scopes",
		"principal", "subject", "sub", "actor", "actorid",
		"token", "accesstoken", "refreshtoken", "idtoken", "authtoken", "sessiontoken", "bearertoken", "csrftoken",
		"apikey", "sessionid", "sid", "cookie", "bearer", "auth", "authorization",
		"password", "passwd", "secret", "privatekey":
		return true
	}
	return false
}

func isMySQLIdentityLeafName(leafKey string) bool {
	leaf := strings.ToLower(strings.Trim(strings.TrimSpace(leafKey), "`\"[]"))
	leaf = mysqlIdentityNameCleaner.Replace(leaf)
	switch leaf {
	case "id", "uuid", "key", "code", "name", "slug", "handle", "email", "login", "sub", "subject":
		return true
	}
	return false
}

func isMySQLIdentityEntityName(entityKey string) bool {
	parent := strings.ToLower(strings.Trim(strings.TrimSpace(entityKey), "`\"[]"))
	if parent == "" {
		return false
	}
	if dot := strings.LastIndexByte(parent, '.'); dot >= 0 && dot+1 < len(parent) {
		parent = parent[dot+1:]
	}
	parent = mysqlIdentityNameCleaner.Replace(parent)
	switch parent {
	case "tenant", "tenants",
		"user", "users",
		"account", "accounts",
		"org", "orgs", "organization", "organizations",
		"customer", "customers",
		"member", "members",
		"owner", "owners",
		"actor", "actors",
		"principal", "principals",
		"subject", "subjects",
		"merchant", "merchants",
		"company", "companies",
		"workspace", "workspaces",
		"store", "stores",
		"shop", "shops",
		"branch", "branches",
		"client", "clients",
		"project", "projects",
		"team", "teams",
		"vendor", "vendors",
		"buyer", "buyers",
		"seller", "sellers",
		"payer", "payers",
		"payee", "payees",
		"recipient", "recipients",
		"sender", "senders",
		"author", "authors",
		"creator", "creators",
		"assignee", "assignees",
		"role", "roles",
		"profile", "profiles",
		"auth", "session", "sessions", "token", "tokens", "credential", "credentials":
		return true
	}
	return false
}

// isMySQLNestedIdentityKey reports whether a leaf key like "id", "uuid",
// "key", "code", "name", or "slug" nested under an identity entity object key
// (singular or plural, e.g. tenant.id, user.id, customer.id, users[0].id)
// identifies a principal, tenant, account, or credential.
func isMySQLNestedIdentityKey(parentKey, leafKey string) bool {
	return isMySQLIdentityLeafName(leafKey) && isMySQLIdentityEntityName(parentKey)
}

// jsonContainsMySQLIdentityKey reports whether a decoded JSON document holds
// any identity or credential field at any nesting depth (including inside
// nested objects such as tenant.data.id or arrays such as entries[0].account.id).
// Because MySQL ReqBodyNoise marks the entire parameter or literal string, a
// JSON text holding an identity key must never be learned as a whole parameter.
// Exceeding autoLearnMaxJSONDepth fails closed (returns true).
func jsonContainsMySQLIdentityKey(v any, ancestorIdentity bool, parentKey string, depth int) bool {
	if v == nil {
		return false
	}
	if depth > autoLearnMaxJSONDepth {
		return true
	}
	switch x := v.(type) {
	case map[string]any:
		for k, elem := range x {
			if isMySQLIdentityFieldName(k) || isMySQLNestedIdentityKey(parentKey, k) || (ancestorIdentity && isMySQLIdentityLeafName(k)) {
				return true
			}
			nextAnc := ancestorIdentity || isMySQLIdentityEntityName(k)
			if jsonContainsMySQLIdentityKey(elem, nextAnc, k, depth+1) {
				return true
			}
		}
	case []any:
		for _, elem := range x {
			if jsonContainsMySQLIdentityKey(elem, ancestorIdentity, parentKey, depth+1) {
				return true
			}
		}
	}
	return false
}

func autoLearnMockStmtSQL(gate *strictGate, m *models.Mock) string {
	if gate != nil && m != nil {
		if q := gate.queries[m]; q != "" {
			return q
		}
	}
	if m == nil {
		return ""
	}
	if q := queryMockSQL(m); q != "" {
		return q
	}
	for i := range m.Spec.MySQLRequests {
		if stored := m.Spec.MySQLRequests[i].StoredQuery(); stored != "" {
			return stored
		}
	}
	return ""
}

// autoLearnDetectedPathHoldsIdentityJSON reports whether a field path that
// noiseEngine.DetectRecorded proposes to mark as whole-parameter/whole-literal
// noise holds a JSON string payload (on either the recorded or live side) that
// contains any identity or credential key (including nested keys whose parent
// SQL column names an identity entity, e.g. profile -> {"id":7}). Dropping that
// blanket mark prevents an ordinary-door drift (e.g. a fresh UUID/event_id
// beside an unchanged tenant) from disabling tenant/user checking on subsequent
// plain replays.
func autoLearnDetectedPathHoldsIdentityJSON(gate *strictGate, matchedMock *models.Mock, path string) bool {
	if gate == nil || matchedMock == nil || path == "" {
		return false
	}
	dotted := strings.TrimPrefix(path, "body.")
	fnames := extractSQLValueFieldNames(autoLearnMockStmtSQL(gate, matchedMock))
	checkMap := func(m map[string]any) bool {
		if m == nil {
			return false
		}
		v, logicalPath, ok := unwrapAutoLearnTypedEnvelope(m, dotted)
		if !ok {
			return false
		}
		v = autoLearnDecodeWireString(v)
		raw, isStr := v.(string)
		if !isStr {
			return false
		}
		trimmed := strings.TrimSpace(raw)
		if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
			return false
		}
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err != nil {
			return false
		}
		colName, _ := resolveMySQLDynamicField(logicalPath, fnames, nil)
		if isMySQLIdentityFieldName(colName) {
			return true
		}
		return jsonContainsMySQLIdentityKey(parsed, isMySQLIdentityEntityName(colName), colName, 0)
	}
	if liveMap, ok := gate.liveBodyMapFor(matchedMock); ok && checkMap(liveMap) {
		return true
	}
	if recMap, ok := gate.recBodyMapFor(matchedMock); ok && checkMap(recMap) {
		return true
	}
	return false
}

// jsonIdentityLeavesEqual verifies that every identity or credential field
// inside two decoded JSON documents is exact-equal. Exceeding depth or
// mismatched structure fails closed (returns false).
func jsonIdentityLeavesEqual(a, b any, ancID bool, parentKey string, depth int) bool {
	if depth > autoLearnMaxJSONDepth {
		return false
	}
	switch ax := a.(type) {
	case map[string]any:
		bx, ok := b.(map[string]any)
		if !ok || len(ax) != len(bx) {
			return false
		}
		for k, av := range ax {
			bv, exists := bx[k]
			if !exists {
				return false
			}
			isID := isMySQLIdentityFieldName(k) || isMySQLNestedIdentityKey(parentKey, k) || (ancID && isMySQLIdentityLeafName(k))
			if isID && !reflect.DeepEqual(av, bv) {
				return false
			}
			nextAnc := ancID || isMySQLIdentityEntityName(k)
			if !jsonIdentityLeavesEqual(av, bv, nextAnc, k, depth+1) {
				return false
			}
		}
		return true
	case []any:
		bx, ok := b.([]any)
		if !ok || len(ax) != len(bx) {
			return false
		}
		for i := range ax {
			if !jsonIdentityLeavesEqual(ax[i], bx[i], ancID, parentKey, depth+1) {
				return false
			}
		}
		return true
	default:
		return true
	}
}

// allowsOutsideIdentityJSONAppMinted permits an outside-test write under
// --mock-noise-strict when strict rejection occurred solely because a JSON
// payload holding an identity key had no blanket noise mark (dropped by
// autoLearnDetectedPathHoldsIdentityJSON) and every differing leaf inside that
// JSON is non-identity and app-minted (UUID/timestamp) while all identity
// leaves are exact-equal.
func (g *strictGate) allowsOutsideIdentityJSONAppMinted(ctx context.Context, mockDb integrations.MockMemDb, mock *models.Mock) bool {
	if g == nil || g.engine == nil || !g.engine.StrictEnabled() || mock == nil || !g.hasLiveBody() {
		return false
	}
	v, ok := g.verdicts[mock]
	if !ok || len(v.drift) == 0 {
		return false
	}
	recMap, ok := g.recBodyMapFor(mock)
	if !ok || recMap == nil {
		return false
	}
	liveMap, ok := g.liveBodyMapFor(mock)
	if !ok || liveMap == nil {
		return false
	}
	fnames := extractSQLValueFieldNames(autoLearnMockStmtSQL(g, mock))
	opts := newMySQLDynamicValBaseOpts(nil, mockDb)
	opts.RecordedAt = mock.Spec.ReqTimestampMock
	leafEval := func(fp, rv, lv string) (dynamicval.Verdict, string) {
		return evaluateMySQLCompoundOrIdentPairWithMode(ctx, strings.TrimPrefix(fp, "json:"), rv, lv, opts, false, false, nil, nil)
	}

	checked := 0
	for path := range v.drift {
		if !autoLearnDetectedPathHoldsIdentityJSON(g, mock, path) {
			return false
		}
		dotted := strings.TrimPrefix(path, "body.")
		rv, logicalPath, rOK := unwrapAutoLearnTypedEnvelope(recMap, dotted)
		lv, _, lOK := unwrapAutoLearnTypedEnvelope(liveMap, dotted)
		if !rOK || !lOK {
			return false
		}
		recStr, rIsStr := autoLearnDecodeWireString(rv).(string)
		liveStr, lIsStr := autoLearnDecodeWireString(lv).(string)
		if !rIsStr || !lIsStr {
			return false
		}
		var recJSON, liveJSON any
		rDec := json.NewDecoder(strings.NewReader(strings.TrimSpace(recStr)))
		rDec.UseNumber()
		if err := rDec.Decode(&recJSON); err != nil {
			return false
		}
		lDec := json.NewDecoder(strings.NewReader(strings.TrimSpace(liveStr)))
		lDec.UseNumber()
		if err := lDec.Decode(&liveJSON); err != nil {
			return false
		}
		colName, _ := resolveMySQLDynamicField(logicalPath, fnames, nil)
		if !jsonIdentityLeavesEqual(recJSON, liveJSON, isMySQLIdentityEntityName(colName), colName, 0) {
			return false
		}
		verdict, _ := sameJSONStringValueVerdict(ctx, recStr, liveStr, false, leafEval)
		if verdict != dynamicval.VerdictAppMinted {
			return false
		}
		checked++
	}
	return checked > 0
}

// isMySQLJSONPathIdentity reports whether a MySQL JSON path expression such as
// "$.tenant.id", "$.tenant.data.id", or "$.users[0].id" targets an identity leaf.
func isMySQLJSONPathIdentity(jsonPath string) bool {
	p := strings.TrimSpace(jsonPath)
	p = strings.TrimPrefix(p, "$")
	p = strings.TrimPrefix(p, ".")
	if p == "" {
		return false
	}
	rawParts := strings.Split(p, ".")
	parts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		if br := strings.IndexByte(seg, '['); br >= 0 {
			seg = seg[:br]
		}
		seg = strings.Trim(strings.TrimSpace(seg), "`\"'")
		if seg != "" {
			parts = append(parts, seg)
		}
	}
	if len(parts) == 0 {
		return false
	}
	leaf := parts[len(parts)-1]
	if isMySQLIdentityFieldName(leaf) {
		return true
	}
	if isMySQLIdentityLeafName(leaf) {
		for _, anc := range parts[:len(parts)-1] {
			if isMySQLIdentityEntityName(anc) {
				return true
			}
		}
	}
	return false
}

// extractAutoLearnJSONPathTargets inspects SQL statements containing
// JSON_SET / JSON_INSERT / JSON_REPLACE calls and maps positional parameter
// indices (0-based, for COM_STMT_EXECUTE) and positional literal indices
// (0-based, for COM_QUERY) to their JSON path expressions (e.g. "$.tenant.id").
func extractAutoLearnJSONPathTargets(sqlText string) (paramTargets map[int]string, litTargets map[int]string) {
	if sqlText == "" || !strings.Contains(strings.ToUpper(sqlText), "JSON_") {
		return nil, nil
	}
	defer func() { _ = recover() }()
	p := getReadOnlyParser()
	if p == nil {
		return nil, nil
	}
	stmt, err := p.Parse(sqlText)
	if err != nil || stmt == nil {
		return nil, nil
	}
	paramIdx := 0
	litIdx := 0
	var walk func(n sqlparser.SQLNode, activeJSONPath string)
	walk = func(n sqlparser.SQLNode, activeJSONPath string) {
		if n == nil {
			return
		}
		switch node := n.(type) {
		case *sqlparser.JSONValueModifierExpr:
			walk(node.JSONDoc, "")
			for _, p := range node.Params {
				if p == nil {
					continue
				}
				// Walk p.Key first so any "?" path placeholder or string path
				// literal advances paramIdx/litIdx in lexical order.
				walk(p.Key, "")
				jp := ""
				if lit, ok := p.Key.(*sqlparser.Literal); ok && lit.Type == sqlparser.StrVal {
					jp = lit.Val
				}
				walk(p.Value, jp)
			}
			return
		case *sqlparser.Argument:
			if activeJSONPath != "" {
				if paramTargets == nil {
					paramTargets = make(map[int]string, 2)
				}
				paramTargets[paramIdx] = activeJSONPath
			}
			paramIdx++
			return
		case *sqlparser.Literal:
			if activeJSONPath != "" {
				if litTargets == nil {
					litTargets = make(map[int]string, 2)
				}
				litTargets[litIdx] = activeJSONPath
			}
			litIdx++
			return
		}
		first := true
		_ = sqlparser.Walk(func(child sqlparser.SQLNode) (bool, error) {
			if first {
				first = false
				return true, nil
			}
			walk(child, activeJSONPath)
			return false, nil
		}, n)
	}
	walk(stmt, "")
	return paramTargets, litTargets
}

// isAutoLearnEligibleMock reports whether m is a per-test, non-concurrent,
// non-reusable, non-config/background/worker recording owned by the open test.
func isAutoLearnEligibleMock(m *models.Mock) bool {
	if m == nil {
		return false
	}
	if m.TestModeInfo.Concurrent || m.TestModeInfo.IsSessionMapped {
		return false
	}
	if m.TestModeInfo.Lifetime != models.LifetimePerTest {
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

// ---------------------------------------------------------------------------
// Per-set cached known-value index (keyed by RecordedSetGen / StagingEpoch)
// ---------------------------------------------------------------------------

type mysqlAutoLearnIndexSlot struct{}

type autoLearnValOwner struct {
	firstMock string
	count     uint32
}

type autoLearnRespOwner struct {
	firstMock string
	minOrd    int64
	count     uint32
}

type mysqlAutoLearnKnownIndex struct {
	incomplete        bool
	incompleteReason  string
	skippedBodies     int
	skippedBodyNotice string
	// stmtPathVals[stmtKey][path][scalarKey] tracks how many distinct
	// recordings of the same MySQL statement hold scalarKey at path.
	stmtPathVals map[string]map[string]map[string]autoLearnValOwner
	// respScalars[scalarKey] tracks the earliest response order and distinct
	// mock owners holding scalarKey across all recorded responses in the set
	// (including short ints/strings and >= 8 KiB hydrated responses).
	respScalars map[string]autoLearnRespOwner
}

func (idx *mysqlAutoLearnKnownIndex) recordSkippedBody(mockKey string) {
	if idx == nil {
		return
	}
	idx.skippedBodies++
	if idx.skippedBodyNotice == "" {
		idx.skippedBodyNotice = mockKey
	}
}

func (idx *mysqlAutoLearnKnownIndex) recordStmtVal(stmtKey, path, scalarKey, mockKey string) {
	if idx == nil || stmtKey == "" || path == "" || scalarKey == "" {
		return
	}
	byPath := idx.stmtPathVals[stmtKey]
	if byPath == nil {
		byPath = make(map[string]map[string]autoLearnValOwner, 4)
		idx.stmtPathVals[stmtKey] = byPath
	}
	byVal := byPath[path]
	if byVal == nil {
		byVal = make(map[string]autoLearnValOwner, 4)
		byPath[path] = byVal
	}
	cur := byVal[scalarKey]
	if cur.count == 0 {
		byVal[scalarKey] = autoLearnValOwner{firstMock: mockKey, count: 1}
	} else if (cur.count != 1 || cur.firstMock != mockKey) && cur.count < math.MaxUint32 {
		cur.count++
		byVal[scalarKey] = cur
	}
}

func (idx *mysqlAutoLearnKnownIndex) recordRespVal(scalarKey, mockKey string, respOrd int64) bool {
	if idx == nil || scalarKey == "" {
		return false
	}
	cur := idx.respScalars[scalarKey]
	if cur.count == 0 {
		idx.respScalars[scalarKey] = autoLearnRespOwner{firstMock: mockKey, minOrd: respOrd, count: 1}
		return true
	}
	if respOrd < cur.minOrd {
		cur.minOrd = respOrd
	}
	if (cur.count != 1 || cur.firstMock != mockKey) && cur.count < math.MaxUint32 {
		cur.count++
	}
	idx.respScalars[scalarKey] = cur
	return false
}

func (idx *mysqlAutoLearnKnownIndex) isKnownInOtherSameStmt(stmtKey, path string, scalarKeys []string, chosenKey string) bool {
	if idx == nil || len(scalarKeys) == 0 {
		return false
	}
	byPath := idx.stmtPathVals[stmtKey]
	if byPath == nil {
		return false
	}
	byVal := byPath[path]
	if byVal == nil {
		return false
	}
	for _, k := range scalarKeys {
		ow, ok := byVal[k]
		if !ok || ow.count == 0 {
			continue
		}
		if ow.count >= 2 || (chosenKey == "" || ow.firstMock != chosenKey) {
			return true
		}
	}
	return false
}

func (idx *mysqlAutoLearnKnownIndex) isKnownInEarlierResponse(scalarKeys []string, chosenKey string, chosenReqOrd int64) bool {
	if idx == nil || len(scalarKeys) == 0 {
		return false
	}
	for _, k := range scalarKeys {
		ow, ok := idx.respScalars[k]
		if !ok || ow.count == 0 {
			continue
		}
		if ow.count == 1 && chosenKey != "" && ow.firstMock == chosenKey {
			continue
		}
		// Any earlier (or equal-timestamp, or untimed) recorded response that
		// contains this scalar makes it a known value from an earlier answer.
		if chosenReqOrd == 0 || ow.minOrd <= chosenReqOrd || ow.minOrd >= autoLearnUntimedOrderBase {
			return true
		}
	}
	return false
}

type mysqlAutoLearnIndexFlight struct {
	done chan struct{}
	idx  *mysqlAutoLearnKnownIndex
}

type mysqlAutoLearnIndexCache struct {
	mu       sync.Mutex
	epoch    uint64
	built    bool
	idx      *mysqlAutoLearnKnownIndex
	inFlight map[uint64]*mysqlAutoLearnIndexFlight
}

func mysqlAutoLearnSetKey(db integrations.MockMemDb) (uint64, bool) {
	target := unwrapMySQLRootMockDb(db)
	if target == nil {
		return 0, false
	}
	if gen, ok := integrations.RecordedSetGenOf(target); ok && gen != 0 {
		return gen, true
	}
	return integrations.StagingEpochOf(target)
}

func (c *mysqlAutoLearnIndexCache) invalidateIfStale(db integrations.MockMemDb) bool {
	cur, ok := mysqlAutoLearnSetKey(db)
	c.mu.Lock()
	if !c.built {
		c.mu.Unlock()
		return true
	}
	if !ok || cur == 0 || !integrations.KeptGeneration(cur) || cur != c.epoch {
		c.built = false
		c.idx = nil
		c.mu.Unlock()
		return true
	}
	c.mu.Unlock()
	return false
}

func (c *mysqlAutoLearnIndexCache) armWhenRestaged(db integrations.MockMemDb) {
	target := unwrapMySQLRootMockDb(db)
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(target, mysqlAutoLearnIndexSlot{}, func() {
		if !c.invalidateIfStale(target) && !inArm.Load() {
			c.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	c.invalidateIfStale(target)
}

func (c *mysqlAutoLearnIndexCache) getOrBuild(ctx context.Context, db integrations.MockMemDb) *mysqlAutoLearnKnownIndex {
	epoch, hasEpoch := mysqlAutoLearnSetKey(db)
	if !hasEpoch || epoch == 0 || !integrations.KeptGeneration(epoch) {
		return &mysqlAutoLearnKnownIndex{incomplete: true, incompleteReason: "uncacheable or zero set generation"}
	}

	c.mu.Lock()
	if c.built && c.epoch == epoch {
		idx := c.idx
		c.mu.Unlock()
		return idx
	}
	if c.inFlight == nil {
		c.inFlight = make(map[uint64]*mysqlAutoLearnIndexFlight)
	}
	if f, waiting := c.inFlight[epoch]; waiting {
		c.mu.Unlock()
		select {
		case <-f.done:
			return f.idx
		case <-ctx.Done():
			return &mysqlAutoLearnKnownIndex{incomplete: true, incompleteReason: "context cancelled while awaiting index build"}
		}
	}
	f := &mysqlAutoLearnIndexFlight{done: make(chan struct{})}
	c.inFlight[epoch] = f
	c.mu.Unlock()

	completed := false
	defer func() {
		if !completed {
			c.mu.Lock()
			f.idx = &mysqlAutoLearnKnownIndex{incomplete: true, incompleteReason: "aborted index build"}
			delete(c.inFlight, epoch)
			close(f.done)
			c.mu.Unlock()
		}
	}()

	idx, cancelled := buildMySQLAutoLearnIndex(ctx, db)
	epochAfter, okAfter := mysqlAutoLearnSetKey(db)
	staleKey := !okAfter || epochAfter != epoch || !integrations.KeptGeneration(epochAfter)
	if staleKey {
		idx = &mysqlAutoLearnKnownIndex{incomplete: true, incompleteReason: "recorded set restaged during index build"}
	}

	stored := false
	c.mu.Lock()
	f.idx = idx
	delete(c.inFlight, epoch)
	// Cache BOTH complete and incomplete builds so a capped or corrupt set is
	// never rescanned on every call; do NOT cache a cancelled build so a later
	// non-cancelled call can still build cleanly.
	if !staleKey && !cancelled && epoch > c.epoch {
		c.epoch = epoch
		c.built = true
		c.idx = idx
		stored = true
	}
	close(f.done)
	completed = true
	c.mu.Unlock()

	if stored {
		c.armWhenRestaged(db)
	}
	return idx
}

func getOrBuildMySQLAutoLearnIndex(ctx context.Context, db integrations.MockMemDb) *mysqlAutoLearnKnownIndex {
	if db == nil {
		return &mysqlAutoLearnKnownIndex{incomplete: true, incompleteReason: "nil mock store"}
	}
	// Check the live/held scope's own set generation before unwrapping so a
	// moved heldScope fails closed immediately without building the next set.
	if gen, ok := integrations.RecordedSetGenOf(db); ok {
		if gen == 0 || !integrations.KeptGeneration(gen) {
			return &mysqlAutoLearnKnownIndex{incomplete: true, incompleteReason: "stale or uncacheable recorded-set generation"}
		}
	} else if ep, ok := integrations.StagingEpochOf(db); ok {
		if ep == 0 || !integrations.KeptGeneration(ep) {
			return &mysqlAutoLearnKnownIndex{incomplete: true, incompleteReason: "stale or uncacheable staging epoch"}
		}
	}
	target := unwrapMySQLRootMockDb(db)
	if v, ok := integrations.Keep(target, mysqlAutoLearnIndexSlot{}, func() any {
		return &mysqlAutoLearnIndexCache{}
	}); ok {
		if cache, ok := v.(*mysqlAutoLearnIndexCache); ok && cache != nil {
			return cache.getOrBuild(ctx, target)
		}
	}
	idx, _ := buildMySQLAutoLearnIndex(ctx, target)
	return idx
}

func autoLearnStmtKey(reqType, stmtOrTemplate string) string {
	return reqType + "\x00" + strings.ToLower(stmtOrTemplate)
}

func autoLearnMockOrder(t time.Time, seq int64) int64 {
	if !t.IsZero() {
		return t.UnixNano()
	}
	return autoLearnUntimedOrderBase + seq
}

func autoLearnNormalizeNumberKey(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || len(trimmed) > 64 {
		return "", false
	}
	if i, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return "n:" + strconv.FormatInt(i, 10), true
	}
	if u, err := strconv.ParseUint(trimmed, 10, 64); err == nil {
		return "n:" + strconv.FormatUint(u, 10), true
	}
	if f, err := strconv.ParseFloat(trimmed, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		if f == math.Trunc(f) && f >= math.MinInt64 && f <= float64(math.MaxInt64-1024) {
			return "n:" + strconv.FormatInt(int64(f), 10), true
		}
		return "n:" + strconv.FormatFloat(f, 'g', -1, 64), true
	}
	return "", false
}

// autoLearnDecodeWireString decodes a MySQL COM_STMT_EXECUTE parameter that the
// wire decoder stored as canonical base64 because it contained non-ASCII UTF-8
// bytes back into its UTF-8 text before JSON parsing, identity checks, and
// known-value lookups. Pure-ASCII strings and non-UTF8 binary blobs stay as is.
func autoLearnDecodeWireString(v any) any {
	if s, ok := v.(string); ok {
		if dec, decOK := decodeStoredNonASCIIUTF8Base64(s); decOK {
			return dec
		}
	}
	return v
}

// autoLearnScalarKeys returns canonical comparison keys for a scalar value so
// text-protocol values (e.g. "4242") and binary-protocol integers (int64(4242))
// match identically.
func autoLearnScalarKeys(v any) []string {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case string:
		if x == "" {
			return nil
		}
		if nk, ok := autoLearnNormalizeNumberKey(x); ok {
			return []string{"s:" + x, nk}
		}
		return []string{"s:" + x}
	case []byte:
		if len(x) == 0 || len(x) > 4096 {
			return nil
		}
		s := string(x)
		if nk, ok := autoLearnNormalizeNumberKey(s); ok {
			return []string{"s:" + s, nk}
		}
		return []string{"s:" + s}
	case bool:
		if x {
			return []string{"b:true"}
		}
		return []string{"b:false"}
	case int:
		s := strconv.Itoa(x)
		return []string{"n:" + s, "s:" + s}
	case int8:
		s := strconv.FormatInt(int64(x), 10)
		return []string{"n:" + s, "s:" + s}
	case int16:
		s := strconv.FormatInt(int64(x), 10)
		return []string{"n:" + s, "s:" + s}
	case int32:
		s := strconv.FormatInt(int64(x), 10)
		return []string{"n:" + s, "s:" + s}
	case int64:
		s := strconv.FormatInt(x, 10)
		return []string{"n:" + s, "s:" + s}
	case uint:
		s := strconv.FormatUint(uint64(x), 10)
		return []string{"n:" + s, "s:" + s}
	case uint8:
		s := strconv.FormatUint(uint64(x), 10)
		return []string{"n:" + s, "s:" + s}
	case uint16:
		s := strconv.FormatUint(uint64(x), 10)
		return []string{"n:" + s, "s:" + s}
	case uint32:
		s := strconv.FormatUint(uint64(x), 10)
		return []string{"n:" + s, "s:" + s}
	case uint64:
		s := strconv.FormatUint(x, 10)
		return []string{"n:" + s, "s:" + s}
	case float32:
		if nk, ok := autoLearnNormalizeNumberKey(strconv.FormatFloat(float64(x), 'g', -1, 32)); ok {
			return []string{nk, "s:" + strings.TrimPrefix(nk, "n:")}
		}
		return nil
	case float64:
		if nk, ok := autoLearnNormalizeNumberKey(strconv.FormatFloat(x, 'g', -1, 64)); ok {
			return []string{nk, "s:" + strings.TrimPrefix(nk, "n:")}
		}
		return nil
	case json.Number:
		s := x.String()
		if nk, ok := autoLearnNormalizeNumberKey(s); ok {
			return []string{nk, "s:" + s}
		}
		return []string{"s:" + s}
	case time.Time:
		if x.IsZero() {
			return nil
		}
		orig := x.Format(time.RFC3339Nano)
		utc := x.UTC().Format(time.RFC3339Nano)
		if utc != orig {
			return []string{"s:" + orig, "s:" + utc}
		}
		return []string{"s:" + orig}
	case *time.Time:
		if x == nil || x.IsZero() {
			return nil
		}
		orig := x.Format(time.RFC3339Nano)
		utc := x.UTC().Format(time.RFC3339Nano)
		if utc != orig {
			return []string{"s:" + orig, "s:" + utc}
		}
		return []string{"s:" + orig}
	default:
		return nil
	}
}

func autoLearnDisplayString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case bool:
		return strconv.FormatBool(x)
	case json.Number:
		return x.String()
	case time.Time:
		if x.IsZero() {
			return ""
		}
		return x.Format(time.RFC3339Nano)
	case *time.Time:
		if x == nil || x.IsZero() {
			return ""
		}
		return x.Format(time.RFC3339Nano)
	case int:
		return strconv.Itoa(x)
	case int8:
		return strconv.FormatInt(int64(x), 10)
	case int16:
		return strconv.FormatInt(int64(x), 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint:
		return strconv.FormatUint(uint64(x), 10)
	case uint8:
		return strconv.FormatUint(uint64(x), 10)
	case uint16:
		return strconv.FormatUint(uint64(x), 10)
	case uint32:
		return strconv.FormatUint(uint64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float32:
		return strconv.FormatFloat(float64(x), 'g', -1, 32)
	case float64:
		if x == math.Trunc(x) && x >= math.MinInt64 && x <= float64(math.MaxInt64-1024) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	default:
		return ""
	}
}

func walkAutoLearnJSONScalars(v any, depth int, visit func(any)) bool {
	if depth > autoLearnMaxJSONDepth {
		return false
	}
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case map[string]any:
		for _, elem := range x {
			if !walkAutoLearnJSONScalars(elem, depth+1, visit) {
				return false
			}
		}
	case []any:
		for _, elem := range x {
			if !walkAutoLearnJSONScalars(elem, depth+1, visit) {
				return false
			}
		}
	default:
		visit(x)
	}
	return true
}

func indexAutoLearnJSONText(idx *mysqlAutoLearnKnownIndex, text, mockKey string, respOrd int64, budget *int64) bool {
	if text == "" {
		return true
	}
	n := int64(len(text))
	if n > defaultAutoLearnIndexMaxSingleAnswerBytes {
		idx.recordSkippedBody(mockKey)
		return true
	}
	*budget += n
	if *budget > defaultAutoLearnIndexMaxAnswerBytes {
		return false
	}
	trimmed := strings.TrimSpace(text)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err == nil {
			return walkAutoLearnJSONScalars(parsed, 0, func(leaf any) {
				for _, k := range autoLearnScalarKeys(leaf) {
					idx.recordRespVal(k, mockKey, respOrd)
				}
			})
		}
	}
	for _, k := range autoLearnScalarKeys(trimmed) {
		idx.recordRespVal(k, mockKey, respOrd)
	}
	return true
}

func indexAutoLearnMockResponses(idx *mysqlAutoLearnKnownIndex, m *models.Mock, mockKey string, respOrd int64, budget *int64) bool {
	if m == nil {
		return true
	}
	addCell := func(val any) bool {
		if val == nil {
			return true
		}
		switch s := val.(type) {
		case string:
			raw := s
			if dec, ok := decodeStoredNonASCIIUTF8Base64(s); ok {
				if !indexAutoLearnJSONText(idx, dec, mockKey, respOrd, budget) {
					return false
				}
				// Also index raw base64 form without charging budget twice.
				for _, k := range autoLearnScalarKeys(raw) {
					idx.recordRespVal(k, mockKey, respOrd)
				}
				return true
			}
			if !indexAutoLearnJSONText(idx, s, mockKey, respOrd, budget) {
				return false
			}
		case []byte:
			if len(s) > defaultAutoLearnIndexMaxSingleAnswerBytes {
				idx.recordSkippedBody(mockKey)
				return true
			}
			if !indexAutoLearnJSONText(idx, string(s), mockKey, respOrd, budget) {
				return false
			}
		default:
			keys := autoLearnScalarKeys(val)
			for _, k := range keys {
				if idx.recordRespVal(k, mockKey, respOrd) {
					*budget += 16
					if *budget > defaultAutoLearnIndexMaxAnswerBytes {
						return false
					}
				}
			}
		}
		return true
	}

	for i := range m.Spec.MySQLResponses {
		msg := m.Spec.MySQLResponses[i].Message
		switch r := msg.(type) {
		case *mysql.TextResultSet:
			if r == nil {
				continue
			}
			for _, row := range r.Rows {
				if row == nil {
					continue
				}
				for _, col := range row.Values {
					if !addCell(col.Value) {
						return false
					}
				}
			}
		case mysql.TextResultSet:
			for _, row := range r.Rows {
				if row == nil {
					continue
				}
				for _, col := range row.Values {
					if !addCell(col.Value) {
						return false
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
					if !addCell(col.Value) {
						return false
					}
				}
			}
		case mysql.BinaryProtocolResultSet:
			for _, row := range r.Rows {
				if row == nil {
					continue
				}
				for _, col := range row.Values {
					if !addCell(col.Value) {
						return false
					}
				}
			}
		case *mysql.OKPacket:
			if r != nil {
				if r.LastInsertID > 0 {
					if !addCell(r.LastInsertID) {
						return false
					}
				}
				if r.Info != "" {
					if !addCell(r.Info) {
						return false
					}
				}
			}
		case mysql.OKPacket:
			if r.LastInsertID > 0 {
				if !addCell(r.LastInsertID) {
					return false
				}
			}
			if r.Info != "" {
				if !addCell(r.Info) {
					return false
				}
			}
		}
	}
	if m.Spec.HTTPResp != nil {
		if m.Spec.HTTPResp.Body != "" {
			if !indexAutoLearnJSONText(idx, m.Spec.HTTPResp.Body, mockKey, respOrd, budget) {
				return false
			}
		}
		for _, hv := range m.Spec.HTTPResp.Header {
			if hv != "" {
				if !indexAutoLearnJSONText(idx, hv, mockKey, respOrd, budget) {
					return false
				}
			}
		}
	}
	if m.Spec.HTTP2Resp != nil {
		if m.Spec.HTTP2Resp.Body != "" {
			if !indexAutoLearnJSONText(idx, m.Spec.HTTP2Resp.Body, mockKey, respOrd, budget) {
				return false
			}
		}
		for _, hv := range m.Spec.HTTP2Resp.Headers {
			if hv != "" {
				if !indexAutoLearnJSONText(idx, hv, mockKey, respOrd, budget) {
					return false
				}
			}
		}
	}
	if m.Spec.GRPCResp != nil {
		if m.Spec.GRPCResp.Body.DecodedData != "" {
			if !indexAutoLearnJSONText(idx, m.Spec.GRPCResp.Body.DecodedData, mockKey, respOrd, budget) {
				return false
			}
		}
		for i := range m.Spec.GRPCResp.AdditionalMessages {
			if dd := m.Spec.GRPCResp.AdditionalMessages[i].DecodedData; dd != "" {
				if !indexAutoLearnJSONText(idx, dd, mockKey, respOrd, budget) {
					return false
				}
			}
		}
	}
	for i := range m.Spec.GenericResponses {
		for j := range m.Spec.GenericResponses[i].Message {
			if data := m.Spec.GenericResponses[i].Message[j].Data; data != "" {
				if !indexAutoLearnJSONText(idx, data, mockKey, respOrd, budget) {
					return false
				}
			}
		}
	}
	if m.Spec.PostgresV3 != nil && m.Spec.PostgresV3.Query != nil && m.Spec.PostgresV3.Query.Response != nil {
		for _, row := range m.Spec.PostgresV3.Query.Response.Rows {
			for _, cell := range row {
				if !addCell(cell.Value) {
					return false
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
			if !indexAutoLearnJSONText(idx, string(raw), mockKey, respOrd, budget) {
				return false
			}
		}
	}
	return true
}

func indexAutoLearnParamJSON(idx *mysqlAutoLearnKnownIndex, stmtKey, basePath string, raw string, mockKey string) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return
	}
	var walk func(prefix string, v any, depth int)
	walk = func(prefix string, v any, depth int) {
		if depth > autoLearnMaxJSONDepth {
			idx.incomplete = true
			if idx.incompleteReason == "" {
				idx.incompleteReason = "parameter JSON depth limit exceeded at " + mockKey
			}
			return
		}
		if v == nil {
			return
		}
		switch x := v.(type) {
		case map[string]any:
			for k, elem := range x {
				walk(prefix+"."+k, elem, depth+1)
			}
		case []any:
			for _, elem := range x {
				walk(prefix+".*", elem, depth+1)
			}
		default:
			for _, sk := range autoLearnScalarKeys(x) {
				idx.recordStmtVal(stmtKey, prefix, sk, mockKey)
			}
		}
	}
	walk(basePath, parsed, 0)
}

func buildMySQLAutoLearnIndex(ctx context.Context, db integrations.MockMemDb) (idx *mysqlAutoLearnKnownIndex, cancelled bool) {
	mysqlAutoLearnIndexBuildCount.Add(1)
	out := &mysqlAutoLearnKnownIndex{
		stmtPathVals: make(map[string]map[string]map[string]autoLearnValOwner, 32),
		respScalars:  make(map[string]autoLearnRespOwner, 64),
	}
	if db == nil {
		out.incomplete = true
		out.incompleteReason = "nil mock store"
		return out, false
	}

	maxMocks := autoLearnIndexMaxMocks.Load()
	if maxMocks <= 0 {
		maxMocks = defaultAutoLearnIndexMaxMocks
	}
	var (
		mockCount  int64
		answerByte int64
		seq        int64
		loadErr    error
	)
	prepQueries := make(map[string]string, 16)
	shapeCache := make(map[string]*queryShape, 32)
	type deferredExec struct {
		mockKey string
		connID  string
		stmtID  uint32
		params  []mysql.Parameter
	}
	var deferred []deferredExec

	indexExec := func(mockKey, q string, params []mysql.Parameter) {
		stmtID := sqlStatementIdentity(q)
		if stmtID == "" {
			return
		}
		sk := autoLearnStmtKey(comStmtExecute, stmtID)
		for i, p := range params {
			path := "body.parameters." + strconv.Itoa(i) + ".value"
			val := autoLearnDecodeWireString(p.Value)
			for _, k := range autoLearnScalarKeys(val) {
				out.recordStmtVal(sk, path, k, mockKey)
			}
			if s, ok := val.(string); ok {
				indexAutoLearnParamJSON(out, sk, path, s, mockKey)
			} else if b, ok := val.([]byte); ok && len(b) > 0 && len(b) <= 65536 {
				indexAutoLearnParamJSON(out, sk, path, string(b), mockKey)
			}
		}
	}

	whole, err := integrations.RangeAllRecordedSet(db, func(visitName string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			cancelled = true
			return false
		}
		mockCount++
		if mockCount > maxMocks {
			out.incomplete = true
			out.incompleteReason = "max_mocks limit exceeded at " + visitName
			return false
		}
		m, lerr := load()
		if lerr != nil {
			loadErr = lerr
			out.incomplete = true
			out.incompleteReason = "mock load error at " + visitName
			return false
		}
		if m == nil {
			return true
		}
		// Hydrate spilled responses (>= 8 KiB) on a ShallowCopy so large
		// recorded answers are never silently missing from the known-value set.
		if m.HasSpilledResponse() {
			cp := m.ShallowCopy()
			if herr := cp.HydrateResponse(); herr != nil {
				loadErr = herr
				out.incomplete = true
				out.incompleteReason = "spilled response hydrate error at " + visitName
				return false
			}
			m = cp
		}
		seq++
		mockKey := m.Name
		if mockKey == "" {
			mockKey = visitName
		}
		if mockKey == "" {
			mockKey = "#" + strconv.FormatInt(seq, 10)
		}
		respTime := m.Spec.ResTimestampMock
		if respTime.IsZero() {
			respTime = m.Spec.ReqTimestampMock
		}
		respOrd := autoLearnMockOrder(respTime, seq)

		if !indexAutoLearnMockResponses(out, m, mockKey, respOrd, &answerByte) {
			out.incomplete = true
			out.incompleteReason = "response index size/depth limit exceeded at " + mockKey
			return false
		}

		if m.Kind == models.MySQL && len(m.Spec.MySQLRequests) == 1 && !mysqlMockAllRecordedParamsNull(m) {
			rb := &m.Spec.MySQLRequests[0].PacketBundle
			if rb.Header != nil {
				switch rb.Header.Type {
				case comStmtPrepare:
					if pp, ok := rb.Message.(*mysql.StmtPreparePacket); ok && pp != nil && pp.Query != "" {
						var stmtID uint32
						if len(m.Spec.MySQLResponses) > 0 {
							if pr, ok := m.Spec.MySQLResponses[0].Message.(*mysql.StmtPrepareOkPacket); ok && pr != nil {
								stmtID = pr.StatementID
							}
						}
						if stmtID != 0 {
							prepKey := m.Spec.Metadata["connID"] + "\x00" + strconv.FormatUint(uint64(stmtID), 10)
							prepQueries[prepKey] = pp.Query
						}
					}
				case comStmtExecute:
					if ep, ok := rb.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
						expQ := rb.StoredQuery()
						if expQ != "" {
							indexExec(mockKey, expQ, ep.Parameters)
						} else {
							deferred = append(deferred, deferredExec{
								mockKey: mockKey,
								connID:  m.Spec.Metadata["connID"],
								stmtID:  ep.StatementID,
								params:  ep.Parameters,
							})
						}
					}
				case comQuery:
					if qp, ok := rb.Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
						recID := sqlStatementIdentity(qp.Query)
						rs, cached := shapeCache[recID]
						if !cached {
							rs = extractQueryShape(recID)
							shapeCache[recID] = rs
						}
						if rs != nil && rs.ok {
							sk := autoLearnStmtKey(comQuery, rs.template)
							for i, lit := range rs.literals {
								path := "body.query.literals." + strconv.Itoa(i)
								for _, k := range autoLearnScalarKeys(lit) {
									out.recordStmtVal(sk, path, k, mockKey)
								}
								indexAutoLearnParamJSON(out, sk, path, lit, mockKey)
							}
						}
					}
				}
			}
		}
		return true
	})

	if cancelled {
		out.incomplete = true
		if out.incompleteReason == "" {
			out.incompleteReason = "context cancelled during index build"
		}
		return out, true
	}
	if err != nil || loadErr != nil || !whole {
		out.incomplete = true
		if out.incompleteReason == "" {
			out.incompleteReason = "incomplete recorded set enumeration"
		}
		return out, false
	}
	for _, d := range deferred {
		if q := prepQueries[d.connID+"\x00"+strconv.FormatUint(uint64(d.stmtID), 10)]; q != "" {
			indexExec(d.mockKey, q, d.params)
		}
	}
	return out, false
}

// ---------------------------------------------------------------------------
// Auto-learn candidate selection
// ---------------------------------------------------------------------------

type autoLearnCandidate struct {
	mock          *models.Mock
	diffPaths     []string
	overlapScore  int
	overlapScored bool
}

func autoLearnIsASCIIAlphaNum(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func autoLearnParseDigits(s string, pos, n int) (int, bool) {
	if pos < 0 || pos+n > len(s) {
		return 0, false
	}
	v := 0
	for i := 0; i < n; i++ {
		c := s[pos+i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	return v, true
}

// autoLearnMatchTimeSpan returns the end offset of a clock time starting at
// pos (HH:MM or HH:MM:SS with optional fractional seconds and Z/+/-HH:MM offset).
func autoLearnMatchTimeSpan(s string, pos int) (int, bool) {
	hh, ok := autoLearnParseDigits(s, pos, 2)
	if !ok || hh > 23 || pos+5 > len(s) || s[pos+2] != ':' {
		return 0, false
	}
	mm, ok := autoLearnParseDigits(s, pos+3, 2)
	if !ok || mm > 59 {
		return 0, false
	}
	end := pos + 5
	if end+3 <= len(s) && s[end] == ':' {
		if ss, ok := autoLearnParseDigits(s, end+1, 2); ok && ss <= 59 {
			end += 3
			if end < len(s) && (s[end] == '.' || s[end] == ',') {
				fracEnd := end + 1
				for fracEnd < len(s) && s[fracEnd] >= '0' && s[fracEnd] <= '9' {
					fracEnd++
				}
				if fracEnd > end+1 {
					end = fracEnd
				}
			}
		}
	}
	// Optional timezone suffix: Z / z / +HH:MM / -HH:MM / +HHMM / -HHMM
	if end < len(s) && (s[end] == 'Z' || s[end] == 'z') {
		if end+1 == len(s) || !autoLearnIsASCIIAlphaNum(s[end+1]) {
			end++
		}
	} else if end+3 <= len(s) && (s[end] == '+' || s[end] == '-') {
		if tzh, ok := autoLearnParseDigits(s, end+1, 2); ok && tzh <= 23 {
			if end+6 <= len(s) && s[end+3] == ':' {
				if tzm, ok := autoLearnParseDigits(s, end+4, 2); ok && tzm <= 59 {
					end += 6
				}
			} else if end+5 <= len(s) {
				if tzm, ok := autoLearnParseDigits(s, end+3, 2); ok && tzm <= 59 {
					end += 5
				}
			}
		}
	}
	if end < len(s) && autoLearnIsASCIIAlphaNum(s[end]) {
		return 0, false
	}
	return end, true
}

// autoLearnStripDateTimeSpans replaces embedded calendar dates, year-month
// tokens, and clock times with spaces so moving-clock values never contribute
// accidental word or JSON-string overlap when ranking look-alike candidates.
func autoLearnStripDateTimeSpans(s string) string {
	hasSep := false
	for i := 0; i < len(s); i++ {
		if s[i] == '-' || s[i] == '/' || s[i] == ':' {
			hasSep = true
			break
		}
	}
	if !hasSep {
		return s
	}
	var b strings.Builder
	copied := 0
	n := len(s)
	for i := 0; i < n; {
		leftOK := i == 0 || !autoLearnIsASCIIAlphaNum(s[i-1])
		if leftOK {
			// YYYY-MM-DD or YYYY/MM/DD (with optional T/space + clock time)
			if i+10 <= n && (s[i+4] == '-' || s[i+4] == '/') && s[i+7] == s[i+4] {
				yr, okY := autoLearnParseDigits(s, i, 4)
				mo, okM := autoLearnParseDigits(s, i+5, 2)
				dy, okD := autoLearnParseDigits(s, i+8, 2)
				if okY && okM && okD && yr >= 1900 && yr <= 2199 && mo >= 1 && mo <= 12 && dy >= 1 && dy <= 31 {
					end := i + 10
					// Optional time part immediately after 'T', 't', or ' '.
					if end+6 <= n && (s[end] == 'T' || s[end] == 't' || s[end] == ' ') {
						if tEnd, ok := autoLearnMatchTimeSpan(s, end+1); ok {
							end = tEnd
						}
					}
					if end == n || !autoLearnIsASCIIAlphaNum(s[end]) {
						b.WriteString(s[copied:i])
						b.WriteByte(' ')
						i = end
						copied = i
						continue
					}
				}
			}
			// DD-MM-YYYY / MM-DD-YYYY / DD/MM/YYYY / MM/DD/YYYY
			if i+10 <= n && (s[i+2] == '-' || s[i+2] == '/') && s[i+5] == s[i+2] {
				p1, ok1 := autoLearnParseDigits(s, i, 2)
				p2, ok2 := autoLearnParseDigits(s, i+3, 2)
				yr, okY := autoLearnParseDigits(s, i+6, 4)
				if ok1 && ok2 && okY && yr >= 1900 && yr <= 2199 &&
					((p1 >= 1 && p1 <= 12 && p2 >= 1 && p2 <= 31) || (p2 >= 1 && p2 <= 12 && p1 >= 1 && p1 <= 31)) &&
					(i+10 == n || !autoLearnIsASCIIAlphaNum(s[i+10])) {
					b.WriteString(s[copied:i])
					b.WriteByte(' ')
					i += 10
					copied = i
					continue
				}
			}
			// YYYY-MM or YYYY/MM (not followed by another sep+digit)
			if i+7 <= n && (s[i+4] == '-' || s[i+4] == '/') {
				yr, okY := autoLearnParseDigits(s, i, 4)
				mo, okM := autoLearnParseDigits(s, i+5, 2)
				if okY && okM && yr >= 1900 && yr <= 2199 && mo >= 1 && mo <= 12 &&
					(i+7 == n || (!autoLearnIsASCIIAlphaNum(s[i+7]) && (i+8 >= n || s[i+7] != s[i+4] || s[i+8] < '0' || s[i+8] > '9'))) {
					b.WriteString(s[copied:i])
					b.WriteByte(' ')
					i += 7
					copied = i
					continue
				}
			}
			// Standalone clock time HH:MM[:SS[.fff]][Z|+/-HH:MM]
			if tEnd, ok := autoLearnMatchTimeSpan(s, i); ok {
				b.WriteString(s[copied:i])
				b.WriteByte(' ')
				i = tEnd
				copied = i
				continue
			}
		}
		i++
	}
	if copied == 0 {
		return s
	}
	b.WriteString(s[copied:])
	return b.String()
}

func autoLearnWordCounts(s string) map[string]int {
	s = autoLearnStripDateTimeSpans(s)
	counts := make(map[string]int, 16)
	start := -1
	for i, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			counts[s[start:i]]++
			start = -1
		}
	}
	if start >= 0 {
		counts[s[start:]]++
	}
	return counts
}

func autoLearnJSONScalarEqualForOverlap(key string, av, bv any) bool {
	if autoLearnScalarEqual(av, bv) {
		sv := autoLearnDisplayString(av)
		if sv == "" {
			return true
		}
		if isMySQLMeasuredEqualLeaf(key, sv) || mysqlValueLooksLikeClockDateOrTime(sv) {
			return false
		}
		if as, ok := av.(string); ok {
			stripped := autoLearnStripDateTimeSpans(as)
			if stripped != as && len(autoLearnWordCounts(stripped)) == 0 {
				return false
			}
		}
		return true
	}
	as, aOK := av.(string)
	bs, bOK := bv.(string)
	if aOK && bOK && as != "" && bs != "" {
		if isMySQLMeasuredEqualLeaf(key, as) || isMySQLMeasuredEqualLeaf(key, bs) ||
			mysqlValueLooksLikeClockDateOrTime(as) || mysqlValueLooksLikeClockDateOrTime(bs) {
			return false
		}
		sa := autoLearnStripDateTimeSpans(as)
		sb := autoLearnStripDateTimeSpans(bs)
		if (sa != as || sb != bs) && sa == sb && len(autoLearnWordCounts(sa)) > 0 {
			return true
		}
	}
	return false
}

func autoLearnCountEqualJSONMembers(a, b any, depth int) int {
	if depth > autoLearnMaxJSONDepth || a == nil || b == nil {
		return 0
	}
	switch ax := a.(type) {
	case map[string]any:
		bx, ok := b.(map[string]any)
		if !ok {
			return 0
		}
		score := 0
		for k, av := range ax {
			bv, exists := bx[k]
			if !exists {
				continue
			}
			switch av.(type) {
			case map[string]any, []any:
				score += autoLearnCountEqualJSONMembers(av, bv, depth+1)
			default:
				if autoLearnJSONScalarEqualForOverlap(k, av, bv) {
					score++
				}
			}
		}
		return score
	case []any:
		bx, ok := b.([]any)
		if !ok {
			return 0
		}
		n := len(ax)
		if len(bx) < n {
			n = len(bx)
		}
		score := 0
		for i := 0; i < n; i++ {
			switch ax[i].(type) {
			case map[string]any, []any:
				score += autoLearnCountEqualJSONMembers(ax[i], bx[i], depth+1)
			default:
				if autoLearnJSONScalarEqualForOverlap("", ax[i], bx[i]) {
					score++
				}
			}
		}
		return score
	default:
		if autoLearnJSONScalarEqualForOverlap("", a, b) {
			return 1
		}
		return 0
	}
}

func isAutoLearnUUID36(s string) bool {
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

func autoLearnHasWordDelimiter(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			return true
		}
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return true
		}
	}
	return false
}

func autoLearnPairOverlapScore(recStr, liveStr string) int {
	if recStr == "" || liveStr == "" || recStr == liveStr {
		return 0
	}
	rTrim := strings.TrimSpace(recStr)
	lTrim := strings.TrimSpace(liveStr)
	if rTrim == "" || lTrim == "" || rTrim == lTrim {
		return 0
	}
	if isAutoLearnUUID36(rTrim) && isAutoLearnUUID36(lTrim) {
		return 0
	}
	if (rTrim[0] == '{' || rTrim[0] == '[') &&
		(lTrim[0] == '{' || lTrim[0] == '[') {
		var rj, lj any
		rDec := json.NewDecoder(strings.NewReader(rTrim))
		rDec.UseNumber()
		lDec := json.NewDecoder(strings.NewReader(lTrim))
		lDec.UseNumber()
		if rDec.Decode(&rj) == nil && lDec.Decode(&lj) == nil {
			return autoLearnCountEqualJSONMembers(rj, lj, 0)
		}
	}
	// Two distinct single alphanumeric tokens (no delimiters, not JSON) share
	// zero words: avoid allocating two maps on hot paths.
	if !autoLearnHasWordDelimiter(rTrim) && !autoLearnHasWordDelimiter(lTrim) {
		return 0
	}
	rw := autoLearnWordCounts(recStr)
	lw := autoLearnWordCounts(liveStr)
	score := 0
	for w, rc := range rw {
		if lc := lw[w]; lc > 0 {
			if lc < rc {
				score += lc
			} else {
				score += rc
			}
		}
	}
	return score
}

func autoLearnSameFieldOverlapScore(gate *strictGate, cand *models.Mock, diffPaths []string) int {
	if gate == nil || cand == nil || len(diffPaths) == 0 {
		return 0
	}
	recMap, rOK := gate.recBodyMapFor(cand)
	liveMap, lOK := gate.liveBodyMapFor(cand)
	if !rOK || !lOK || recMap == nil || liveMap == nil {
		return 0
	}
	total := 0
	for _, p := range diffPaths {
		dotted := strings.TrimPrefix(p, "body.")
		rv, _, rf := unwrapAutoLearnTypedEnvelope(recMap, dotted)
		lv, _, lf := unwrapAutoLearnTypedEnvelope(liveMap, dotted)
		if !rf || !lf {
			continue
		}
		recStr := autoLearnDisplayString(autoLearnDecodeWireString(rv))
		liveStr := autoLearnDisplayString(autoLearnDecodeWireString(lv))
		if !isMySQLMeasuredEqualLeaf("", recStr) && !isMySQLMeasuredEqualLeaf("", liveStr) {
			total += autoLearnPairOverlapScore(recStr, liveStr)
		}
	}
	return total
}

func autoLearnExecParamsOverLimit(params []mysql.Parameter, limit int) bool {
	total := 0
	for i := range params {
		switch v := params[i].Value.(type) {
		case string:
			total += len(v)
		case []byte:
			total += len(v)
		}
		if total > limit {
			return true
		}
	}
	return false
}

// pickAutoLearnMySQLMock selects a recording to serve and learn value-only
// field noise onto when --mock-noise-detection is explicitly enabled under
// strict matching.
//
// Serving rules (enforced strictly):
//   - Requires an active open test window (never runs outside a test or in
//     mock-replay without an open test).
//   - Only eligible unused recordings owned by the open test (never
//     concurrent, reusable, session, startup, config, or background mocks).
//   - Picks the earliest unused own recording with the fewest differing value
//     paths (serving repeated identical shapes in recorded order) and refuses
//     an exact count tie between different differing field sets.
//   - Hard refusals (never learned): WHO (user/database), table/op/structure/
//     column-list mismatch, NULL vs non-NULL, type mismatch (including SQL
//     string vs numeric literal and JSON leaf type changes), incomplete or
//     uncacheable known-value index, or any differing field whose live value is
//     known from another recording of the same statement, an earlier recorded
//     response (including >= 8 KiB hydrated responses), or the open test's
//     inbound request.
func pickAutoLearnMySQLMock(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	hasOpenTest bool,
	leftOut []string,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	recordedInATestsWindow func(*models.Mock) bool,
	liveSQL string,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	statementQuery func(*mysql.PacketBundle, string, uint32) (string, error),
	knownRecordedCall bool,
) *models.Mock {
	if !hasOpenTest || integrations.OutsideTestView(mockDb) || integrations.LearnEnded(mockDb) ||
		gate == nil || !gate.hasLiveBody() || len(cands) == 0 || knownRecordedCall || req.Header == nil {
		return nil
	}
	if liveBody, ok := gate.liveRequestBody(); !ok || len(liveBody) > defaultAutoLearnMaxRequestBodyBytes {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	reqType := req.Header.Type
	if reqType != comQuery && reqType != comStmtExecute {
		return nil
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
		var ok bool
		actExec, ok = req.Message.(*mysql.StmtExecutePacket)
		if !ok || actExec == nil || mysqlExecAllRecordedParamsNull(actExec) {
			return nil
		}
		liveStmtID = sqlStatementIdentity(liveSQL)
		if liveStmtID == "" {
			return nil
		}
		actParams = executeOwnParameters(actExec, gate.liveParams)
	case comQuery:
		actQP, ok := req.Message.(*mysql.QueryPacket)
		if !ok || actQP == nil {
			return nil
		}
		liveStmtID = sqlStatementIdentity(actQP.Query)
		if liveStmtID == "" {
			return nil
		}
		liveShape = extractQueryShape(liveStmtID)
		if liveShape == nil || !liveShape.ok {
			return nil
		}
		liveLitKinds, ok = extractSQLLiteralKinds(liveStmtID)
		if !ok || len(liveLitKinds) != len(liveShape.literals) {
			return nil
		}
	}

	evalCandStrictJSON := func(cand *models.Mock) ([]string, bool) {
		if recBody, ok := gate.recordedBody(cand); !ok || len(recBody) > defaultAutoLearnMaxRequestBodyBytes {
			return nil, false
		}
		noise := gate.bodyNoise(cand, leftOut)
		recorded, recordedOK := gate.recordedJSONBody(cand)
		if !recordedOK {
			return nil, false
		}
		liveDoc := gate.bodyDocFor(cand)
		eng := gate.strictEngine()
		fullAllowed, fullDrift := eng.StrictRejectRecordedJSONBody(cand, recorded, recordedOK, liveDoc, noise)
		if fullAllowed || len(fullDrift) == 0 {
			return nil, false
		}
		known := eng.KnownNoise(cand, noise)
		valDrift, comparable := mysqlNoiseAdapter{}.DiffJSONBodies(cand, recorded, liveDoc, known, nil, true, mysqlNoiseAdapter{}.RecordedValueIsNoise(cand))
		if !comparable || len(valDrift) != len(fullDrift) {
			return nil, false
		}
		paths := make([]string, 0, len(fullDrift))
		for p := range fullDrift {
			if _, ok := valDrift[p]; !ok {
				return nil, false
			}
			if !isMySQLAutoLearnValuePath(reqType, p) {
				return nil, false
			}
			if autoLearnPathHasRegexGuard(noise, p) || autoLearnPathHasRegexGuard(cand.Spec.ReqBodyNoise, p) {
				return nil, false
			}
			paths = append(paths, p)
		}
		sort.Strings(paths)
		return paths, true
	}

	evalCand := func(cand *models.Mock) ([]string, bool) {
		if cand == nil || len(cand.Spec.MySQLRequests) != 1 || len(cand.Spec.MySQLResponses) == 0 || mysqlMockAllRecordedParamsNull(cand) {
			return nil, false
		}
		if !isAutoLearnEligibleMock(cand) {
			return nil, false
		}
		if !mysqlAutoLearnAuthMatches(mockDb, cand, decodeCtx) {
			return nil, false
		}
		var fastExecPaths []string
		fastExecOK := false
		switch reqType {
		case comStmtExecute:
			recBundle := &cand.Spec.MySQLRequests[0].PacketBundle
			expExec, ok := recBundle.Message.(*mysql.StmtExecutePacket)
			if !ok || expExec == nil {
				return nil, false
			}
			expQ := recBundle.StoredQuery()
			if expQ == "" && statementQuery != nil {
				q, err := statementQuery(recBundle, cand.Spec.Metadata["connID"], expExec.StatementID)
				if err == nil {
					expQ = q
				}
			}
			if expQ == "" || !strings.EqualFold(sqlStatementIdentity(expQ), liveStmtID) {
				return nil, false
			}
			expCount := recordedStatementParams(recBundle, actExec, expQ, liveSQL, gate.liveParams)
			expParams := expExec.Parameters
			if expCount >= 0 && expCount < len(expParams) {
				expParams = expParams[:expCount]
			}
			if len(expParams) != len(actParams) {
				return nil, false
			}
			if autoLearnExecParamsOverLimit(expParams, defaultAutoLearnMaxRequestBodyBytes) {
				return nil, false
			}
			hasJSONDiff := false
			for i := range expParams {
				ek := classifyMySQLParamKind(expParams[i])
				ak := classifyMySQLParamKind(actParams[i])
				if ek != ak {
					return nil, false
				}
				if !autoLearnParamValuesEqual(expParams[i].Value, actParams[i].Value) {
					switch ek {
					case autoLearnParamBytes:
						fastExecPaths = append(fastExecPaths, "body.parameters."+strconv.Itoa(i)+".value.data")
					case autoLearnParamTime:
						fastExecPaths = append(fastExecPaths, "body.parameters."+strconv.Itoa(i)+".value.value")
					default:
						fastExecPaths = append(fastExecPaths, "body.parameters."+strconv.Itoa(i)+".value")
					}
				}
				if ek == autoLearnParamBytes {
					eb, _ := expParams[i].Value.([]byte)
					ab, _ := actParams[i].Value.([]byte)
					if string(eb) != string(ab) {
						ej, eOK := gate.cachedRecJSON(cand, "parameters."+strconv.Itoa(i)+".value", string(eb))
						aj, aOK := gate.cachedLiveJSON("parameters."+strconv.Itoa(i)+".value", string(ab))
						if eOK != aOK {
							return nil, false
						}
						if eOK {
							if !jsonContainersSameSchema(ej, aj) {
								return nil, false
							}
							hasJSONDiff = true
						}
					}
				}
				if ek == autoLearnParamString {
					es, _ := expParams[i].Value.(string)
					as, _ := actParams[i].Value.(string)
					if es != as {
						esDec, esB64 := decodeStoredNonASCIIUTF8Base64(es)
						asDec, asB64 := decodeStoredNonASCIIUTF8Base64(as)
						recCachePath := "parameters." + strconv.Itoa(i) + ".value"
						if esB64 {
							recCachePath += "#utf8"
						}
						liveCachePath := "parameters." + strconv.Itoa(i) + ".value"
						if asB64 {
							liveCachePath += "#utf8"
						}
						ej, eOK := gate.cachedRecJSON(cand, recCachePath, esDec)
						aj, aOK := gate.cachedLiveJSON(liveCachePath, asDec)
						if eOK != aOK {
							return nil, false
						}
						if eOK {
							if !jsonContainersSameSchema(ej, aj) {
								return nil, false
							}
							hasJSONDiff = true
						}
					}
				}
			}
			// Fast path for plain non-JSON parameter drift without existing
			// noise or query attributes: avoids O(K) JSON marshaling across
			// large same-statement pools; chosen candidate is still verified
			// through the full strict JSON engine below.
			if !hasJSONDiff && len(fastExecPaths) > 0 && len(leftOut) == 0 &&
				len(cand.Spec.ReqBodyNoise) == 0 && len(gate.userBodyNoise) == 0 &&
				(mysqlNoiseAdapter{}).RecordedValueIsNoise(cand) == nil &&
				!readsQueryAttributes(liveSQL) && !readsQueryAttributes(expQ) {
				sort.Strings(fastExecPaths)
				fastExecOK = true
			}
		case comQuery:
			expQP, ok := cand.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
			if !ok || expQP == nil {
				return nil, false
			}
			recID := sqlStatementIdentity(expQP.Query)
			recShape := extractQueryShape(recID)
			if recShape == nil || !recShape.ok || !strings.EqualFold(recShape.template, liveShape.template) {
				return nil, false
			}
			if len(recShape.literals) != len(liveShape.literals) {
				return nil, false
			}
			recLitKinds, kOK := extractSQLLiteralKinds(recID)
			if !kOK || len(recLitKinds) != len(liveLitKinds) {
				return nil, false
			}
			for i := range recLitKinds {
				if recLitKinds[i] != liveLitKinds[i] {
					return nil, false
				}
				if recLitKinds[i] == autoLearnLitString && recShape.literals[i] != liveShape.literals[i] {
					ej, eOK := gate.cachedRecJSON(cand, "query.literals."+strconv.Itoa(i), recShape.literals[i])
					aj, aOK := gate.cachedLiveJSON("query.literals."+strconv.Itoa(i), liveShape.literals[i])
					if eOK != aOK {
						return nil, false
					}
					if eOK && !jsonContainersSameSchema(ej, aj) {
						return nil, false
					}
				}
			}
		}

		if fastExecOK {
			return fastExecPaths, true
		}

		// Compare canonical JSON bodies using the exact strict engine and
		// value-only diff: any non-value difference (type, null, missing key,
		// template, metadata) causes fullDrift != valDrift and rejects.
		return evalCandStrictJSON(cand)
	}

	var best *autoLearnCandidate
	ambiguous := false
	sg, hasSG := mockDb.(integrations.StagingGenerations)
	seenPtr := make(map[*models.Mock]struct{}, len(cands))
	seenName := make(map[string]struct{}, len(cands))
	for _, m := range cands {
		if m == nil {
			continue
		}
		if _, dup := seenPtr[m]; dup {
			continue
		}
		seenPtr[m] = struct{}{}
		if m.Name != "" {
			if _, dup := seenName[m.Name]; dup {
				continue
			}
			seenName[m.Name] = struct{}{}
			if hasSG && sg.MockSpent(m.Name) {
				continue
			}
		}
		if testsOwn == nil || !testsOwn(m) {
			continue
		}
		_ = recordedInATestsWindow
		paths, ok := evalCand(m)
		if !ok {
			continue
		}
		if best == nil || len(paths) < len(best.diffPaths) {
			best = &autoLearnCandidate{mock: m, diffPaths: paths}
			ambiguous = false
		} else if len(paths) == len(best.diffPaths) {
			if !slices.Equal(paths, best.diffPaths) {
				// Tie on fewest differing fields with different field sets is ambiguous.
				ambiguous = true
			} else if !ambiguous {
				// Same differing field set: count equal words or equal JSON members
				// before falling back to earliest recorded order.
				if !best.overlapScored {
					best.overlapScore = autoLearnSameFieldOverlapScore(gate, best.mock, best.diffPaths)
					best.overlapScored = true
				}
				candScore := autoLearnSameFieldOverlapScore(gate, m, paths)
				if candScore > best.overlapScore {
					best = &autoLearnCandidate{
						mock:          m,
						diffPaths:     paths,
						overlapScore:  candScore,
						overlapScored: true,
					}
				}
			}
		}
	}

	if best == nil || ambiguous {
		return nil
	}
	// Always cross-check the chosen candidate through the exact strict JSON
	// engine so the fast parameter comparison can never relax strict validation.
	verifiedPaths, verifiedOK := evalCandStrictJSON(best.mock)
	if !verifiedOK || !slices.Equal(verifiedPaths, best.diffPaths) {
		return nil
	}
	chosen := autoLearnCandidate{mock: best.mock, diffPaths: verifiedPaths}

	// Build or reuse the per-set cached known-value index (O(1) lookup after
	// one build per test set; fails closed when incomplete or uncacheable).
	idx := getOrBuildMySQLAutoLearnIndex(ctx, mockDb)
	if idx == nil || idx.incomplete {
		reason := "mysql known-value index incomplete or over size limit"
		if idx != nil && idx.incompleteReason != "" {
			reason = idx.incompleteReason
		}
		noticeMySQLAutoLearnIncompleteOnce(logger, mockDb, reason)
		return nil
	}
	if idx.skippedBodies > 0 {
		noticeMySQLAutoLearnSkippedBodyOnce(logger, mockDb, idx.skippedBodies, idx.skippedBodyNotice)
	}
	_, inboundIdx, dvComplete := integrations.DynamicValOriginIndex(mockDb)
	if !dvComplete {
		noticeMySQLAutoLearnIncompleteOnce(logger, mockDb, "recorded set origin index incomplete or has skipped bodies")
		return nil
	}

	stmtKey := autoLearnStmtKey(reqType, liveStmtID)
	if reqType == comQuery && liveShape != nil {
		stmtKey = autoLearnStmtKey(comQuery, liveShape.template)
	}
	fnames := extractSQLValueFieldNames(liveSQL)
	jsonPathParamTargets, jsonPathLitTargets := extractAutoLearnJSONPathTargets(liveSQL)
	attrNames := extractLiveAttrNames(req)
	if autoLearnLiveValueKnown(mockDb, gate, idx, inboundIdx, fnames, jsonPathParamTargets, jsonPathLitTargets, attrNames, chosen.mock, chosen.diffPaths, stmtKey) {
		return nil
	}

	noticeMySQLAutoLearnOnce(logger, mockDb, sqlLogShape(liveStmtID), chosen.diffPaths)
	return chosen.mock
}

func isAutoLearnRedactedPlaceholder(val string) bool {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	switch lower {
	case "***", "****", "[redacted]", "redacted", "<redacted>", "[masked]", "masked", "xxxx", "xxxxx", "xxxxxx":
		return true
	}
	if len(trimmed) >= 3 && strings.Trim(trimmed, "*") == "" {
		return true
	}
	return false
}

func autoLearnLiveValueKnown(
	mockDb integrations.MockMemDb,
	gate *strictGate,
	idx *mysqlAutoLearnKnownIndex,
	inboundIdx interface {
		HasInboundFieldValue(fieldName, val string) bool
		HasAnyInboundFieldValue(val string) bool
	},
	fnames sqlFieldNames,
	jsonPathParamTargets map[int]string,
	jsonPathLitTargets map[int]string,
	attrNames []string,
	chosen *models.Mock,
	diffPaths []string,
	stmtKey string,
) bool {
	if gate == nil || idx == nil || chosen == nil || len(diffPaths) == 0 {
		return true
	}
	liveMap, ok := gate.liveBodyMapFor(chosen)
	if !ok || liveMap == nil {
		return true
	}
	dvOpts := integrations.DynamicValOptions(mockDb, chosen.Spec.ReqTimestampMock)
	if dvOpts.IndexIncomplete || len(dvOpts.SkippedBodies) > 0 {
		return true
	}
	chosenKey := chosen.Name
	var chosenReqOrd int64
	if !chosen.Spec.ReqTimestampMock.IsZero() {
		chosenReqOrd = chosen.Spec.ReqTimestampMock.UnixNano()
	}

	checkVal := func(path, fieldName string, val any) bool {
		if isMySQLIdentityFieldName(fieldName) {
			return true
		}
		keys := autoLearnScalarKeys(val)
		if idx.isKnownInOtherSameStmt(stmtKey, path, keys, chosenKey) {
			return true
		}
		if idx.isKnownInEarlierResponse(keys, chosenKey, chosenReqOrd) {
			return true
		}
		if sv := autoLearnDisplayString(val); sv != "" {
			if isAutoLearnRedactedPlaceholder(sv) {
				return true
			}
			if dvOpts.IsKnownValue != nil && dvOpts.IsKnownValue(sv) {
				return true
			}
			// Short (<6 char) values from the open test's inbound request (e.g.
			// "8307", "Goa", "vip", or cross-field to=Leh -> dest_city) are
			// omitted from the length-filtered token set; check both
			// field-scoped and field-agnostic inbound indices.
			if inboundIdx != nil && fieldName != "" && inboundIdx.HasInboundFieldValue(fieldName, sv) {
				return true
			}
			if inboundIdx != nil && inboundIdx.HasAnyInboundFieldValue(sv) {
				return true
			}
		}
		return false
	}

	recMap, _ := gate.recBodyMapFor(chosen)
	for _, p := range diffPaths {
		dotted := strings.TrimPrefix(p, "body.")
		v, logicalPath, found := unwrapAutoLearnTypedEnvelope(liveMap, dotted)
		if !found {
			return true
		}
		rawV := v
		v = autoLearnDecodeWireString(v)
		colName, _ := resolveMySQLDynamicField(logicalPath, fnames, attrNames)
		if isMySQLIdentityFieldName(colName) {
			return true
		}
		if recMap != nil {
			if rv, _, rFound := unwrapAutoLearnTypedEnvelope(recMap, dotted); rFound {
				recStr := autoLearnDisplayString(autoLearnDecodeWireString(rv))
				liveStr := autoLearnDisplayString(v)
				if mysqlSoleCallHasChangedIdentityPrefix(recStr, liveStr) {
					return true
				}
			}
		}
		if len(jsonPathParamTargets) > 0 {
			if rest, ok := strings.CutPrefix(logicalPath, "body.parameters."); ok {
				if dot := strings.IndexByte(rest, '.'); dot > 0 {
					if idxPos, err := strconv.Atoi(rest[:dot]); err == nil {
						if jp, hasJP := jsonPathParamTargets[idxPos]; hasJP && isMySQLJSONPathIdentity(jp) {
							return true
						}
					}
				}
			}
		}
		if len(jsonPathLitTargets) > 0 {
			if rest, ok := strings.CutPrefix(logicalPath, "body.query.literals."); ok {
				idxStr := rest
				if dot := strings.IndexByte(rest, '.'); dot > 0 {
					idxStr = rest[:dot]
				}
				if idxPos, err := strconv.Atoi(idxStr); err == nil {
					if jp, hasJP := jsonPathLitTargets[idxPos]; hasJP && isMySQLJSONPathIdentity(jp) {
						return true
					}
				}
			}
		}
		var rv any
		var rFound bool
		if recMap != nil {
			rv, _, rFound = unwrapAutoLearnTypedEnvelope(recMap, dotted)
			if rFound {
				rv = autoLearnDecodeWireString(rv)
				if rsv := autoLearnDisplayString(rv); rsv != "" && isAutoLearnRedactedPlaceholder(rsv) {
					return true
				}
			}
		}
		if checkVal(logicalPath, colName, v) {
			return true
		}
		if rawV != v && checkVal(logicalPath, colName, rawV) {
			return true
		}
		// If the differing path holds a JSON string payload, never learn the
		// whole parameter if either the recorded or live JSON holds any
		// identity key (at any nesting depth or inside a list), because MySQL
		// noise marks cover the whole parameter string. Otherwise inspect each
		// differing leaf scalar inside the JSON document as well.
		if raw, isStr := v.(string); isStr {
			trimmed := strings.TrimSpace(raw)
			if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
				dec := json.NewDecoder(strings.NewReader(trimmed))
				dec.UseNumber()
				var liveJSON any
				if err := dec.Decode(&liveJSON); err == nil {
					var recJSON any
					if rFound {
						if rStr, rIsStr := rv.(string); rIsStr {
							rDec := json.NewDecoder(strings.NewReader(strings.TrimSpace(rStr)))
							rDec.UseNumber()
							_ = rDec.Decode(&recJSON)
						}
					}
					if jsonContainsMySQLIdentityKey(liveJSON, false, colName, 0) ||
						jsonContainsMySQLIdentityKey(recJSON, false, colName, 0) {
						return true
					}
					hit := false
					var walkDiff func(prefix string, ancID bool, parentKey, keyName string, lv, rv any, depth int)
					walkDiff = func(prefix string, ancID bool, parentKey, keyName string, lv, rv any, depth int) {
						if hit {
							return
						}
						if depth > autoLearnMaxJSONDepth {
							// Fail closed when JSON nesting exceeds max depth.
							hit = true
							return
						}
						switch lx := lv.(type) {
						case map[string]any:
							rx, _ := rv.(map[string]any)
							nextAnc := ancID || isMySQLIdentityEntityName(keyName)
							for k, le := range lx {
								walkDiff(prefix+"."+k, nextAnc, keyName, k, le, rx[k], depth+1)
							}
						case []any:
							rx, _ := rv.([]any)
							for i, le := range lx {
								var re any
								if i < len(rx) {
									re = rx[i]
								}
								walkDiff(prefix+".*", ancID, parentKey, keyName, le, re, depth+1)
							}
						default:
							if !autoLearnScalarEqual(lv, rv) {
								if isMySQLNestedIdentityKey(parentKey, keyName) || (ancID && isMySQLIdentityLeafName(keyName)) {
									hit = true
									return
								}
								if rsv := autoLearnDisplayString(rv); rsv != "" && isAutoLearnRedactedPlaceholder(rsv) {
									hit = true
									return
								}
								if checkVal(prefix, keyName, lv) {
									hit = true
								}
							}
						}
					}
					walkDiff(logicalPath, false, "", colName, liveJSON, recJSON, 0)
					if hit {
						return true
					}
				}
			}
		}
	}
	return false
}

// autoLearnPathHasRegexGuard reports whether noise configures a non-empty
// regex pattern list on path (exact, ancestor, leaf key, or case-insensitive
// match via matcher.NoiseLookup). Auto-learn must never serve a
// regex-violating value or overwrite a regex guard with [].
func autoLearnPathHasRegexGuard(noise map[string][]string, path string) bool {
	if len(noise) == 0 || path == "" {
		return false
	}
	normPath := strings.TrimPrefix(path, "body.")
	// Normalize any "body."-prefixed keys in noise (e.g. ReqBodyNoise) so
	// NoiseLookup matches identically to keploy.yml userBodyNoise.
	var normNoise map[string][]string
	for k, pats := range noise {
		if len(pats) == 0 {
			continue
		}
		hasNonEmpty := false
		for _, pat := range pats {
			if strings.TrimSpace(pat) != "" {
				hasNonEmpty = true
				break
			}
		}
		if !hasNonEmpty {
			continue
		}
		nk := strings.TrimPrefix(k, "body.")
		if normNoise == nil {
			normNoise = make(map[string][]string, len(noise))
		}
		normNoise[nk] = pats
	}
	if len(normNoise) == 0 {
		return false
	}
	if pats, ok := matcher.NewNoiseLookup(normNoise).Patterns(normPath); ok && len(pats) > 0 {
		return true
	}
	return false
}

// unwrapAutoLearnTypedEnvelope resolves dotted inside root and unwraps
// mysql.Request JSON envelopes:
//   - {"\$type":"bin","data":"<base64>"} -> decoded string, logical path without ".data"
//   - {"\$type":"ts","value":"<rfc3339>"} -> timestamp string, logical path without ".value"
//
// Fails closed (ok=false) if a binary envelope carries invalid base64.
func unwrapAutoLearnTypedEnvelope(root map[string]any, dotted string) (any, string, bool) {
	v, found := lookupAutoLearnBodyPath(root, dotted)
	if !found {
		return nil, "", false
	}
	if strings.HasSuffix(dotted, ".value.data") {
		parentDot := strings.TrimSuffix(dotted, ".data")
		if pm, ok := lookupAutoLearnBodyPath(root, parentDot); ok {
			if env, isMap := pm.(map[string]any); isMap && env["$type"] == "bin" {
				rawB64, isStr := v.(string)
				if !isStr {
					return nil, "", false
				}
				decoded, err := base64.StdEncoding.DecodeString(rawB64)
				if err != nil {
					return nil, "", false
				}
				return string(decoded), "body." + parentDot, true
			}
		}
	}
	if strings.HasSuffix(dotted, ".value.value") {
		parentDot := strings.TrimSuffix(dotted, ".value")
		if pm, ok := lookupAutoLearnBodyPath(root, parentDot); ok {
			if env, isMap := pm.(map[string]any); isMap && env["$type"] == "ts" {
				if rawTS, isStr := v.(string); isStr {
					if parsed, err := time.Parse(time.RFC3339Nano, rawTS); err == nil {
						return parsed, "body." + parentDot, true
					}
				}
				return v, "body." + parentDot, true
			}
		}
	}
	return v, "body." + dotted, true
}

func lookupAutoLearnBodyPath(root map[string]any, dotted string) (any, bool) {
	if root == nil || dotted == "" {
		return nil, false
	}
	var cur any = root
	parts := strings.Split(dotted, ".")
	for i := 0; i < len(parts); i++ {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		// Attribute keys may contain dots (e.g. attributes.foo.bar.value):
		// when descending into "attributes", join all segments up to ".value".
		if i == 1 && parts[0] == "attributes" && len(parts) > 2 && parts[len(parts)-1] == "value" {
			attrKey := strings.Join(parts[1:len(parts)-1], ".")
			if next, exists := m[attrKey]; exists {
				cur = next
				i = len(parts) - 2
				continue
			}
		}
		next, exists := m[parts[i]]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func autoLearnParamValuesEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ak := autoLearnScalarKeys(a)
	bk := autoLearnScalarKeys(b)
	if len(ak) > 0 && len(bk) > 0 {
		return ak[0] == bk[0]
	}
	return autoLearnScalarEqual(a, b)
}

func autoLearnScalarEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch av := a.(type) {
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case json.Number:
		switch bv := b.(type) {
		case json.Number:
			as := strings.TrimSpace(av.String())
			bs := strings.TrimSpace(bv.String())
			if as == bs {
				return true
			}
			if ai, aErr := strconv.ParseInt(as, 10, 64); aErr == nil {
				if bi, bErr := strconv.ParseInt(bs, 10, 64); bErr == nil {
					return ai == bi
				}
			}
			if au, aErr := strconv.ParseUint(as, 10, 64); aErr == nil {
				if bu, bErr := strconv.ParseUint(bs, 10, 64); bErr == nil {
					return au == bu
				}
			}
			// Do not compare large integer strings via float64 (precision loss > 2^53).
			if !strings.ContainsAny(as, ".eE") && !strings.ContainsAny(bs, ".eE") {
				return false
			}
			af, aErr := av.Float64()
			bf, bErr := bv.Float64()
			return aErr == nil && bErr == nil && af == bf
		case float64:
			as := strings.TrimSpace(av.String())
			if !strings.ContainsAny(as, ".eE") && len(as) > 15 {
				return false
			}
			af, aErr := av.Float64()
			return aErr == nil && af == bv
		default:
			return false
		}
	case float64:
		switch bv := b.(type) {
		case float64:
			return av == bv
		case json.Number:
			bs := strings.TrimSpace(bv.String())
			if !strings.ContainsAny(bs, ".eE") && len(bs) > 15 {
				return false
			}
			bf, bErr := bv.Float64()
			return bErr == nil && av == bf
		default:
			return false
		}
	default:
		ab, aErr := json.Marshal(a)
		bb, bErr := json.Marshal(b)
		return aErr == nil && bErr == nil && string(ab) == string(bb)
	}
}

func noticeMySQLAutoLearnSkippedBodyOnce(logger *zap.Logger, mockDb integrations.MockMemDb, count int, detail string) {
	if logger == nil || isProbeMockDb(mockDb) {
		return
	}
	if !markMySQLDynamicNoticeOnce(logger, mockDb, "autolearn:skipped-body") {
		return
	}
	logger.Info("mysql replay notice: skipped oversized (>1 MiB) recorded body while building --mock-noise-detection known-value index; remaining recordings stayed active (reported once per test set)",
		zap.Int("skipped_bodies", count),
		zap.String("detail", detail))
}

func noticeMySQLAutoLearnIncompleteOnce(logger *zap.Logger, mockDb integrations.MockMemDb, reason string) {
	if logger == nil || isProbeMockDb(mockDb) {
		return
	}
	if !markMySQLDynamicNoticeOnce(logger, mockDb, "autolearn:incomplete:"+reason) {
		return
	}
	logger.Info("mysql replay notice: skipped --mock-noise-detection auto-learn because known-value index is incomplete (reported once per test set)",
		zap.String("reason", reason))
}

func noticeMySQLAutoLearnOnce(logger *zap.Logger, mockDb integrations.MockMemDb, sqlShape string, diffPaths []string) {
	if logger == nil || isProbeMockDb(mockDb) {
		return
	}
	key := "autolearn:" + sqlShape
	if !markMySQLDynamicNoticeOnce(logger, mockDb, key) {
		return
	}
	safePaths := make([]string, 0, len(diffPaths))
	seen := make(map[string]struct{}, len(diffPaths))
	for _, p := range diffPaths {
		sp := sanitizeMySQLAutoLearnDisplayPath(p)
		if _, dup := seen[sp]; dup {
			continue
		}
		seen[sp] = struct{}{}
		safePaths = append(safePaths, sp)
	}
	logger.Info("mysql replay notice: served MySQL recording under --mock-noise-detection and learned differing value field(s) (reported once per test set)",
		zap.String("statement", sqlShape),
		zap.Strings("fields", safePaths))
}

// extractActionableMySQLMarkPaths returns the distinct real differing value
// field paths from diffs (e.g. body.parameters.0.value, body.query.literals.0)
// in order, sanitized so refusal hints never print dynamic user-data map keys.
func extractActionableMySQLMarkPaths(isQuery bool, diffs []models.MockFieldDiff) []string {
	reqType := comStmtExecute
	if isQuery {
		reqType = comQuery
	}
	seen := make(map[string]struct{}, len(diffs))
	var out []string
	for _, d := range diffs {
		if d.Path == "" {
			continue
		}
		if d.Kind != models.DiffKindValueChanged {
			continue
		}
		if !isMySQLAutoLearnValuePath(reqType, d.Path) {
			continue
		}
		sp := sanitizeMySQLAutoLearnDisplayPath(d.Path)
		if _, dup := seen[sp]; dup {
			continue
		}
		seen[sp] = struct{}{}
		out = append(out, sp)
	}
	return out
}

// formatExactDriftNextSteps builds the refusal hint when strict MySQL matching
// refuses a call because parameter or inline-literal values differ. When diffs
// name real differing value field path(s), it leads with one clear actionable
// line showing the exact mocks.yaml noise.req mark (e.g. - body.parameters.0.value
// or - body.query.literals.0) and substitutes that real path in the keploy.yml
// global noise example.
func formatExactDriftNextSteps(isQuery, detectionOn bool, diffs []models.MockFieldDiff) string {
	base := exactDriftNextSteps
	defaultPath := "body.parameters.0.value"
	if isQuery {
		base = exactLiteralNextSteps
		defaultPath = "body.query.literals.0"
	}
	paths := extractActionableMySQLMarkPaths(isQuery, diffs)
	if len(paths) == 0 {
		if isQuery {
			return "Each recording of this statement did not match the live call under exact matching, and no unmarked inline-literal value field differed. Check the recorded query, attributes, or existing noise patterns, or re-record the test."
		}
		return "Each recording of this statement did not match the live call under exact matching, and no unmarked parameter value field differed. Check the recorded parameters, types/nullability, or existing noise patterns, or re-record the test."
	}
	markItems := make([]string, len(paths))
	for i, p := range paths {
		markItems[i] = "- " + p
	}
	noun := "field"
	if len(paths) > 1 {
		noun = "fields"
	}
	var action string
	if detectionOn {
		action = fmt.Sprintf("To mark the differing %s on this recording in mocks.yaml, add under noise.req: %s.", noun, strings.Join(markItems, ", "))
	} else {
		action = fmt.Sprintf("To mark the differing %s on this recording in mocks.yaml, add under noise.req: %s (or re-run once with --mock-noise-detection).", noun, strings.Join(markItems, ", "))
	}
	customized := strings.Replace(base, `{"`+defaultPath+`": []}`, `{"`+paths[0]+`": []}`, 1)
	return action + " " + customized
}

// formatStrictRejectedNextSteps builds the refusal hint when --mock-noise-strict
// rejects candidates directly without exactRejected set.
func formatStrictRejectedNextSteps(isQuery bool, strictRejected int, diffs []models.MockFieldDiff) string {
	paths := extractActionableMySQLMarkPaths(isQuery, diffs)
	if len(paths) > 0 {
		markItems := make([]string, len(paths))
		for i, p := range paths {
			markItems[i] = "- " + p
		}
		return fmt.Sprintf("To mark the differing field(s) on this recording in mocks.yaml, add under noise.req: %s (or run once with --mock-noise-detection). Strict noise enforcement rejected %d candidate mock(s): the listed request fields drifted outside configured/learned noise.", strings.Join(markItems, ", "), strictRejected)
	}
	return fmt.Sprintf("Strict noise enforcement rejected %d candidate mock(s): the listed request fields drifted outside configured/learned noise. Mark them under test.globalNoise.global.requestBody, run once with --mock-noise-detection to learn them, or re-record.", strictRejected)
}
