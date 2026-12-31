package replayer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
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
	defaultAutoLearnIndexMaxMocks       = 65536
	defaultAutoLearnMaxRequestBodyBytes = 512 << 10
	autoLearnMaxJSONDepth               = 32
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
		for _, candVal := range mysqlWireStringReadings(v) {
			raw, isStr := candVal.(string)
			if !isStr {
				continue
			}
			trimmed := strings.TrimSpace(raw)
			if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
				continue
			}
			dec := json.NewDecoder(strings.NewReader(trimmed))
			dec.UseNumber()
			var parsed any
			if err := dec.Decode(&parsed); err != nil {
				continue
			}
			colName, _ := resolveMySQLDynamicField(logicalPath, fnames, nil)
			if isMySQLIdentityFieldName(colName) {
				return true
			}
			if jsonContainsMySQLIdentityKey(parsed, isMySQLIdentityEntityName(colName), colName, 0) {
				return true
			}
		}
		return false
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
		recRaw, rIsStr := rv.(string)
		liveRaw, lIsStr := lv.(string)
		if !rIsStr || !lIsStr {
			return false
		}
		pair, equal, oneSideOnly, _ := resolveMySQLWireStringPair(recRaw, liveRaw)
		if equal {
			checked++
			continue
		}
		recStr, liveStr := pair.decRec, pair.decLive
		if oneSideOnly && (!isJSONContainerString(recStr) || !isJSONContainerString(liveStr)) {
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

// ---------------------------------------------------------------------------
// Set generation key for shared mocknoise.LearnSetCache / CollectForLearn.
// All set-wide snapshot caching, singleflight scanning, bounded budgets, and
// valOwners tracking live in shared integrations.LearnSetCacheFor +
// mocknoise.CollectForLearnWithKnown (zero MySQL-local learn cache).
// ---------------------------------------------------------------------------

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

func mysqlAutoLearnLiveSetGen(db integrations.MockMemDb) (uint64, bool) {
	if db == nil {
		return 0, false
	}
	// Check the live/held scope's own generation before unwrapping so a moved
	// heldScope fails closed immediately without scanning the next set.
	if gen, ok := integrations.RecordedSetGenOf(db); ok {
		if gen == 0 || !integrations.KeptGeneration(gen) {
			return 0, false
		}
	} else if ep, ok := integrations.StagingEpochOf(db); ok {
		if ep == 0 || !integrations.KeptGeneration(ep) {
			return 0, false
		}
	}
	setGen, okGen := mysqlAutoLearnSetKey(db)
	if !okGen || setGen == 0 || !integrations.KeptGeneration(setGen) {
		return 0, false
	}
	return setGen, true
}

func autoLearnStmtKey(reqType, stmtOrTemplate string) string {
	return reqType + "\x00" + strings.ToLower(stmtOrTemplate)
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
		keys := make([]string, 0, 3)
		keys = append(keys, "s:"+x)
		if norm := strings.ToLower(strings.TrimSpace(x)); norm != "" && norm != x {
			keys = append(keys, "s:"+norm)
		}
		if nk, ok := autoLearnNormalizeNumberKey(x); ok {
			keys = append(keys, nk)
		}
		return keys
	case []byte:
		if len(x) == 0 || len(x) > 4096 {
			return nil
		}
		s := string(x)
		keys := make([]string, 0, 3)
		keys = append(keys, "s:"+s)
		if norm := strings.ToLower(strings.TrimSpace(s)); norm != "" && norm != s {
			keys = append(keys, "s:"+norm)
		}
		if nk, ok := autoLearnNormalizeNumberKey(s); ok {
			keys = append(keys, nk)
		}
		return keys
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

// ---------------------------------------------------------------------------
// Auto-learn candidate selection
// ---------------------------------------------------------------------------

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
		recStr := dynamicval.WireBase64UTF8Display(autoLearnDisplayString(rv))
		liveStr := dynamicval.WireBase64UTF8Display(autoLearnDisplayString(lv))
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
