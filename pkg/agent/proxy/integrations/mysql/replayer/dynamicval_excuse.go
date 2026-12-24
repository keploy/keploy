package replayer

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/vitesslog"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"vitess.io/vitess/go/vt/sqlparser"
)

type sqlFieldNames struct {
	paramCols     []string
	litCols       []string
	paramInGroups [][]int
	litInGroups   [][]int
}

// mysqlLeafEvaluator judges one differing value pair (recVal, liveVal) at
// fieldPath and returns a three-way dynamicval.Verdict and a non-secret reason.
type mysqlLeafEvaluator func(fieldPath, recVal, liveVal string) (dynamicval.Verdict, string)

// extractSQLValueFieldNames parses sql and maps positional '?' parameters and
// inline literals (in the same AST walk order as computeQueryShape) to their
// enclosing SQL column name when unambiguous (INSERT column list, UPDATE SET,
// or binary/IN/BETWEEN comparison). Unknown positions stay empty string. It
// also records positional index groups belonging to SQL IN / NOT IN value lists
// (length 2..maxUnorderedListLen) for order-insensitive list matching.
func extractSQLValueFieldNames(sqlText string) (res sqlFieldNames) {
	if sqlText == "" {
		return res
	}
	defer func() {
		if r := recover(); r != nil {
			res = sqlFieldNames{}
		}
	}()
	p := getReadOnlyParser()
	if p == nil {
		return res
	}
	stmt, err := p.Parse(sqlText)
	if err != nil {
		return res
	}

	// Build a node -> column-name lookup for expressions whose parent binds a
	// clear column name, plus IN / NOT IN tuple membership IDs. Only insert
	// hashable pointer nodes (*sqlparser.Literal and *sqlparser.Argument);
	// ValTuple is a slice type and panics as a map key.
	nodeCol := make(map[sqlparser.SQLNode]string)
	nodeInGroup := make(map[sqlparser.SQLNode]int)
	nextInGroup := 1
	var bindExpr func(expr sqlparser.Expr, col string)
	bindExpr = func(expr sqlparser.Expr, col string) {
		if expr == nil || col == "" {
			return
		}
		switch e := expr.(type) {
		case *sqlparser.Literal, *sqlparser.Argument:
			nodeCol[e] = col
		case sqlparser.ValTuple:
			for _, elem := range e {
				bindExpr(elem, col)
			}
		}
	}

	_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		switch n := node.(type) {
		case *sqlparser.Insert:
			if len(n.Columns) > 0 {
				if vals, ok := n.Rows.(sqlparser.Values); ok {
					for _, row := range vals {
						for i, expr := range row {
							if i < len(n.Columns) {
								bindExpr(expr, n.Columns[i].String())
							}
						}
					}
				}
			}
		case *sqlparser.UpdateExpr:
			if n.Name != nil {
				bindExpr(n.Expr, n.Name.Name.String())
			}
		case *sqlparser.ComparisonExpr:
			if cn, ok := n.Left.(*sqlparser.ColName); ok {
				bindExpr(n.Right, cn.Name.String())
			} else if cn, ok := n.Right.(*sqlparser.ColName); ok {
				bindExpr(n.Left, cn.Name.String())
			}
			if (n.Operator == sqlparser.InOp || n.Operator == sqlparser.NotInOp) && n.Right != nil {
				if vt, ok := n.Right.(sqlparser.ValTuple); ok && len(vt) >= 2 && len(vt) <= maxUnorderedListLen {
					allSimple := true
					for _, elem := range vt {
						switch elem.(type) {
						case *sqlparser.Literal, *sqlparser.Argument:
						default:
							allSimple = false
						}
					}
					if allSimple {
						gid := nextInGroup
						nextInGroup++
						for _, elem := range vt {
							nodeInGroup[elem] = gid
						}
					}
				}
			}
		case *sqlparser.BetweenExpr:
			if cn, ok := n.Left.(*sqlparser.ColName); ok {
				bindExpr(n.From, cn.Name.String())
				bindExpr(n.To, cn.Name.String())
			}
		}
		return true, nil
	}, stmt)

	// Walk in deterministic order matching computeQueryShape (literals) and
	// positional '?' placeholders (arguments).
	var litGroupByID map[int][]int
	var paramGroupByID map[int][]int
	_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		switch n := node.(type) {
		case *sqlparser.Literal:
			idx := len(res.litCols)
			res.litCols = append(res.litCols, nodeCol[n])
			if gid := nodeInGroup[n]; gid > 0 {
				if litGroupByID == nil {
					litGroupByID = make(map[int][]int)
				}
				litGroupByID[gid] = append(litGroupByID[gid], idx)
			}
		case *sqlparser.Argument:
			idx := len(res.paramCols)
			res.paramCols = append(res.paramCols, nodeCol[n])
			if gid := nodeInGroup[n]; gid > 0 {
				if paramGroupByID == nil {
					paramGroupByID = make(map[int][]int)
				}
				paramGroupByID[gid] = append(paramGroupByID[gid], idx)
			}
		}
		return true, nil
	}, stmt)

	for gid := 1; gid < nextInGroup; gid++ {
		if grp := litGroupByID[gid]; len(grp) >= 2 {
			res.litInGroups = append(res.litInGroups, grp)
		}
		if grp := paramGroupByID[gid]; len(grp) >= 2 {
			res.paramInGroups = append(res.paramInGroups, grp)
		}
	}

	return res
}

// resolveMySQLDynamicFieldName maps a strictGate drift path (or JSON interior
// key prefixed with "json:") to the best field name for
// dynamicval.MatchFieldValueVerdict.
func resolveMySQLDynamicFieldName(fieldPath string, names sqlFieldNames, attrNames []string) string {
	if key, isJSON := strings.CutPrefix(fieldPath, "json:"); isJSON {
		return key
	}
	if rest, ok := strings.CutPrefix(fieldPath, "body.query.literals."); ok {
		if idx, err := strconv.Atoi(rest); err == nil && idx >= 0 && idx < len(names.litCols) {
			return names.litCols[idx]
		}
		return ""
	}
	if rest, ok := strings.CutPrefix(fieldPath, "body.parameters."); ok {
		dot := strings.IndexByte(rest, '.')
		if dot > 0 {
			if idx, err := strconv.Atoi(rest[:dot]); err == nil && idx >= 0 && idx < len(names.paramCols) {
				return names.paramCols[idx]
			}
		}
		return ""
	}
	if rest, ok := strings.CutPrefix(fieldPath, "body.attributes."); ok {
		dot := strings.IndexByte(rest, '.')
		if dot > 0 {
			name := rest[:dot]
			if idx, err := strconv.Atoi(name); err == nil && idx >= 0 && idx < len(attrNames) {
				return attrNames[idx]
			}
			return name
		}
		return ""
	}
	return ""
}

func extractLiveAttrNames(req mysql.Request) []string {
	if req.Header == nil {
		return nil
	}
	switch req.Header.Type {
	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil || len(ep.Parameters) == 0 {
			return nil
		}
		out := make([]string, len(ep.Parameters))
		for i, p := range ep.Parameters {
			out[i] = p.Name
		}
		return out
	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || len(qp.Parameters) == 0 {
			return nil
		}
		out := make([]string, len(qp.Parameters))
		for i, p := range qp.Parameters {
			out[i] = p.Name
		}
		return out
	default:
		return nil
	}
}

type mysqlDynamicNoticeSlot struct{}

const maxMySQLNoticeKeysPerSet = 64

type mysqlDynamicNoticeState struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

func (s *mysqlDynamicNoticeState) markOnce(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = make(map[string]struct{}, 8)
	}
	if _, ok := s.seen[key]; ok {
		return false
	}
	if len(s.seen) >= maxMySQLNoticeKeysPerSet {
		return false
	}
	s.seen[key] = struct{}{}
	return true
}

func (s *mysqlDynamicNoticeState) clear() {
	s.mu.Lock()
	s.seen = nil
	s.mu.Unlock()
}

func (s *mysqlDynamicNoticeState) count() int {
	s.mu.Lock()
	n := len(s.seen)
	s.mu.Unlock()
	return n
}

func markMySQLDynamicNoticeOnce(mockDb integrations.MockMemDb, key string) bool {
	if mockDb == nil {
		return true
	}
	v, ok := integrations.Keep(mockDb, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return true
	}
	st, ok := v.(*mysqlDynamicNoticeState)
	if !ok || st == nil {
		return true
	}
	first := st.markOnce(key)
	if first {
		integrations.WhenRestaged(mockDb, mysqlDynamicNoticeSlot{}, func() {
			st.clear()
		})
	}
	return first
}

// MySQLDynamicNoticeCount returns how many per-set dynamicval/unclear notices
// are currently retained for mockDb (read-only helper for per-set cache drop
// tests verifying WhenRestaged clears every per-set notice cache).
func MySQLDynamicNoticeCount(mockDb integrations.MockMemDb) int {
	if mockDb == nil {
		return 0
	}
	v, ok := integrations.Keep(mockDb, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return 0
	}
	st, ok := v.(*mysqlDynamicNoticeState)
	if !ok || st == nil {
		return 0
	}
	return st.count()
}

// newMySQLDynamicValBaseOpts builds dynamicval.Options ONCE per call on the
// held store (pinning Now and avoiding repeated store reads across candidates)
// and emits at most one per-set notice if the origin index is incomplete or
// skipped unreadable bodies.
func newMySQLDynamicValBaseOpts(logger *zap.Logger, mockDb integrations.MockMemDb) dynamicval.Options {
	opts := integrations.DynamicValOptions(mockDb, time.Time{})
	if opts.IndexIncomplete || len(opts.SkippedBodies) > 0 {
		noticeMySQLDynamicOriginOnce(logger, mockDb, opts)
	}
	return opts
}

func noticeMySQLDynamicOriginOnce(logger *zap.Logger, mockDb integrations.MockMemDb, opts dynamicval.Options) {
	if logger == nil {
		return
	}
	key := "origin:incomplete"
	if !opts.IndexIncomplete {
		key = "origin:skipped"
	}
	if !markMySQLDynamicNoticeOnce(mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: origin index incomplete or skipped unreadable bodies (unknown dynamic values require unique fit; reported once per test set)",
		zap.Bool("indexIncomplete", opts.IndexIncomplete),
		zap.Strings("skippedBodies", opts.SkippedBodies))
}

func noticeMySQLUnclearOnce(logger *zap.Logger, mockDb integrations.MockMemDb, fieldPath, reason, sqlShape string) {
	if logger == nil {
		return
	}
	key := "unclear:" + fieldPath + ":" + reason
	if !markMySQLDynamicNoticeOnce(mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: served unique MySQL recording for unclear changing value (reported once per test set)",
		zap.String("field", fieldPath),
		zap.String("reason", reason),
		zap.String("statement", sqlShape))
}

func noticeMySQLDynamicLookAlikeOnce(logger *zap.Logger, mockDb integrations.MockMemDb, sqlShape string) {
	if logger == nil {
		return
	}
	key := "lookalike:" + sqlShape
	if !markMySQLDynamicNoticeOnce(mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: served look-alike MySQL recordings in recorded order (reported once per test set)",
		zap.String("statement", sqlShape))
}

func noticeMySQLMaskedLookAlikeOnce(logger *zap.Logger, mockDb integrations.MockMemDb, sqlShape string) {
	if logger == nil {
		return
	}
	key := "masked_lookalike:" + sqlShape
	if !markMySQLDynamicNoticeOnce(mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: served masked look-alike MySQL recordings in recorded order (reported once per test set)",
		zap.String("statement", sqlShape))
}

// newMySQLDynamicValVerdictEvaluator builds a per-candidate three-way verdict
// evaluator from a pinned call-level baseOpts by copying baseOpts and setting
// RecordedAt from cand.
func newMySQLDynamicValVerdictEvaluator(baseOpts dynamicval.Options, cand *models.Mock, names sqlFieldNames, attrNames []string) mysqlLeafEvaluator {
	if cand == nil {
		return nil
	}
	opts := baseOpts
	opts.RecordedAt = cand.Spec.ReqTimestampMock
	return func(fieldPath, recVal, liveVal string) (dynamicval.Verdict, string) {
		if fieldPath == "body.query.template" {
			return evaluateMySQLCompoundOrIdentPair("table_name", recVal, liveVal, opts, true)
		}
		fieldName := resolveMySQLDynamicFieldName(fieldPath, names, attrNames)
		return evaluateMySQLCompoundOrIdentPair(fieldName, recVal, liveVal, opts, false)
	}
}

// mysqlCommonUTCOffsets lists standard IANA UTC offsets (-12..+14h) so
// rounded date/minute/hour table and key buckets emitted in an app's local
// timezone match symmetrically against UTC RecordedAt/Now under one offset.
var mysqlCommonUTCOffsets = func() []*time.Location {
	mins := []int{
		-12 * 60, -11 * 60, -10 * 60, -(9*60 + 30), -9 * 60, -8 * 60, -7 * 60,
		-6 * 60, -5 * 60, -4 * 60, -(3*60 + 30), -3 * 60, -2 * 60, -1 * 60,
		0,
		1 * 60, 2 * 60, 3 * 60, 3*60 + 30, 4 * 60, 4*60 + 30,
		5 * 60, 5*60 + 30, 5*60 + 45, 6 * 60, 6*60 + 30, 7 * 60,
		8 * 60, 8*60 + 45, 9 * 60, 9*60 + 30, 10 * 60, 10*60 + 30,
		11 * 60, 12 * 60, 12*60 + 45, 13 * 60, 13*60 + 45, 14 * 60,
	}
	locs := make([]*time.Location, 0, len(mins))
	for _, m := range mins {
		if m == 0 {
			locs = append(locs, time.UTC)
			continue
		}
		locs = append(locs, time.FixedZone("", m*60))
	}
	return locs
}()

func mysqlPairIsKnown(opts dynamicval.Options, recVal, liveVal string) bool {
	if opts.IsKnownValue != nil && (opts.IsKnownValue(recVal) || opts.IsKnownValue(liveVal)) {
		return true
	}
	if opts.IsKnownRecordedValue != nil && opts.IsKnownRecordedValue(liveVal) {
		return true
	}
	return false
}

func mysqlAbsDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// matchMySQLRoundedTimeBucket reports whether recMid and liveMid parse as the
// same rounded date, hour, or minute bucket format anchored to opts.RecordedAt
// and opts.Now under one consistent UTC offset (e.g. daily_counter_20261223 ->
// daily_counter_20261224, rate_limit_20261223_1430 -> rate_limit_20261224_1545).
func matchMySQLRoundedTimeBucket(recMid, liveMid string, opts dynamicval.Options) bool {
	if recMid == "" || liveMid == "" || recMid == liveMid || len(recMid) != len(liveMid) || len(recMid) > 32 {
		return false
	}
	if opts.IndexIncomplete || opts.RecordedAt.IsZero() {
		return false
	}
	if mysqlPairIsKnown(opts, recMid, liveMid) {
		return false
	}
	// Plain date variants (YYYYMMDD, YYYY-MM-DD, YYYY_MM_DD): delegate to
	// dynamicval.MatchTimestamp which enforces "today" under one UTC offset.
	normRec := strings.ReplaceAll(recMid, "_", "-")
	normLive := strings.ReplaceAll(liveMid, "_", "-")
	if dynamicval.MatchTimestamp(normRec, normLive, opts) {
		return true
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	type bucketLayout struct {
		layout string
		window time.Duration
	}
	layouts := []bucketLayout{
		{"20060102_1504", time.Hour},
		{"200601021504", time.Hour},
		{"2006-01-02:1504", time.Hour},
		{"2006-01-02_1504", time.Hour},
		{"2006-01-02_15-04", time.Hour},
		{"2006_01_02_15_04", time.Hour},
		{"2006-01-02T15:04", time.Hour},
		{"2006-01-02:15:04", time.Hour},
		{"20060102_15", 2 * time.Hour},
		{"2006010215", 2 * time.Hour},
		{"2006-01-02:15", 2 * time.Hour},
		{"2006-01-02_15", 2 * time.Hour},
		{"2006_01_02_15", 2 * time.Hour},
	}
	for _, bl := range layouts {
		if len(recMid) != len(bl.layout) {
			continue
		}
		if _, err := time.ParseInLocation(bl.layout, recMid, time.UTC); err != nil {
			continue
		}
		if _, err := time.ParseInLocation(bl.layout, liveMid, time.UTC); err != nil {
			continue
		}
		for _, loc := range mysqlCommonUTCOffsets {
			rt, err1 := time.ParseInLocation(bl.layout, recMid, loc)
			lt, err2 := time.ParseInLocation(bl.layout, liveMid, loc)
			if err1 != nil || err2 != nil {
				continue
			}
			if mysqlAbsDuration(rt.Sub(opts.RecordedAt)) <= bl.window &&
				mysqlAbsDuration(lt.Sub(now)) <= bl.window {
				return true
			}
		}
		return false
	}
	return false
}

// matchMySQLDelimitedRoundedTimeBucket checks whether a and b share a
// non-empty delimiter-bounded prefix and/or suffix whose remaining differing
// middle is a valid rounded date/hour/minute bucket matching (RecordedAt, Now).
// Checks every shared delimiter boundary (longest to shortest) so multi-part
// buckets like "2026-12-23" or "2026-12-23:1430" are tested whole rather than
// truncated at an inner '-' or ':'.
func matchMySQLDelimitedRoundedTimeBucket(a, b string, opts dynamicval.Options, isIdent bool) bool {
	maxPref := len(a)
	if len(b) < maxPref {
		maxPref = len(b)
	}
	prefBounds := make([]int, 0, 8)
	prefBounds = append(prefBounds, 0)
	for i := 0; i < maxPref && a[i] == b[i]; i++ {
		if isMySQLCompoundDelim(a[i], isIdent) {
			prefBounds = append(prefBounds, i+1)
		}
	}
	for pi := len(prefBounds) - 1; pi >= 0; pi-- {
		p := prefBounds[pi]
		aRest, bRest := a[p:], b[p:]
		maxSuf := len(aRest)
		if len(bRest) < maxSuf {
			maxSuf = len(bRest)
		}
		sufBounds := make([]int, 0, 8)
		sufBounds = append(sufBounds, 0)
		for i := 0; i < maxSuf && aRest[len(aRest)-1-i] == bRest[len(bRest)-1-i]; i++ {
			if isMySQLCompoundDelim(aRest[len(aRest)-1-i], isIdent) {
				sufBounds = append(sufBounds, i+1)
			}
		}
		for si := 0; si < len(sufBounds); si++ {
			s := sufBounds[si]
			if p == 0 && s == 0 {
				continue
			}
			rMid := aRest[:len(aRest)-s]
			lMid := bRest[:len(bRest)-s]
			if matchMySQLRoundedTimeBucket(rMid, lMid, opts) {
				return true
			}
		}
	}
	return false
}

func isMySQLCompoundDelim(c byte, isIdent bool) bool {
	if c == '_' || c == '-' || c == '.' {
		return true
	}
	return !isIdent && (c == ':' || c == '/')
}

func isASCIIPlainNumberToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// splitNumberedEntity parses s matching ^[a-zA-Z][a-zA-Z_-]{0,23}[0-9]{1,6}$
// (e.g. "tenant1", "user10", "enterpriseAccount1", "east1", "us-east1",
// "acct_100", "v1"). Genuine Prisma cuid()/cuid2(), UUIDs, ULIDs, and
// mixed-alphanumeric random tokens contain digits inside the stem or exceed
// these bounds and return ok=false.
func splitNumberedEntity(s string) (stem, digits string, hasDelim, hasCamel, ok bool) {
	n := len(s)
	if n < 2 || n > 30 {
		return "", "", false, false, false
	}
	i := n
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	dLen := n - i
	if dLen < 1 || dLen > 6 || i < 1 || i > 24 {
		return "", "", false, false, false
	}
	c0 := s[0]
	if (c0 < 'a' || c0 > 'z') && (c0 < 'A' || c0 > 'Z') {
		return "", "", false, false, false
	}
	hasUpper, hasLower := c0 >= 'A' && c0 <= 'Z', c0 >= 'a' && c0 <= 'z'
	for j := 1; j < i; j++ {
		c := s[j]
		switch {
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c == '_' || c == '-':
			hasDelim = true
		default:
			return "", "", false, false, false
		}
	}
	// Mixed-case inside the stem (not plain TitleCase) indicates camelCase.
	if hasUpper && hasLower {
		for j := 1; j < i; j++ {
			if s[j] >= 'A' && s[j] <= 'Z' {
				hasCamel = true
				break
			}
		}
	}
	return s[:i], s[i:], hasDelim, hasCamel, true
}

func isNumberedEntityToken(s string) bool {
	_, _, _, _, ok := splitNumberedEntity(s)
	return ok
}

// isShortEntityWordToken reports whether s is a short (<20-char) ASCII
// business word or identifier (letters with optional '_' or '-', zero digits,
// including camelCase such as "tenantA"/"tenantB").
func isShortEntityWordToken(s string) bool {
	if len(s) == 0 || len(s) >= 20 {
		return false
	}
	hasLetter := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasLetter = true
		} else if c != '_' && c != '-' {
			return false
		}
	}
	return hasLetter
}

// isNumberedEntityPair reports whether a and b are distinct business entity
// identifiers with trailing digits: same-stem pairs ("tenant1"/"tenant2",
// "user10"/"user20", "enterpriseAccount1"/"enterpriseAccount2",
// "acct_100"/"acct_200", "v1"/"v2"), differing-stem entity pairs with
// delimiters, camelCase, or >=4-char stems ("us-east1"/"us-west2",
// "east1"/"west2"), or a numbered entity paired with a short entity word
// ("tenantA"/"tenant1"). Short 3-letter differing-stem random codes such as
// "abc123"/"xyz789" return false so they stay VerdictUnclear.
func isNumberedEntityPair(a, b string) bool {
	if a == "" || b == "" || a == b {
		return false
	}
	sa, _, da, ca, okA := splitNumberedEntity(a)
	sb, _, db, cb, okB := splitNumberedEntity(b)
	if okA && okB {
		if strings.EqualFold(sa, sb) {
			return true
		}
		return da || db || ca || cb || (len(sa) >= 4 && len(sb) >= 4)
	}
	if okA && isShortEntityWordToken(b) {
		return da || ca || len(sa) >= 4 || strings.EqualFold(sa, b)
	}
	if okB && isShortEntityWordToken(a) {
		return db || cb || len(sb) >= 4 || strings.EqualFold(sb, a)
	}
	return false
}

// looksLikeOneName reports whether s has the shape of a single identifier or
// compound key (no whitespace, quotes, JSON braces/brackets, URL scheme/query,
// HTML punctuation, email '@', or hash/base64 '$'/'+').
func looksLikeOneName(s string) bool {
	if s == "" || strings.Contains(s, "://") {
		return false
	}
	return !strings.ContainsAny(s, " \t\r\n\"'{}[]=?&@<>$+")
}

// isIndependentRandomTokenPair reports whether a and b are same-length (>=20)
// URL-safe random tokens (e.g. nanoid, base64url, Prisma cuid) with at least
// two character classes (upper/lower/digit) that differ across at least half
// their positions, so random tokens containing '_' or '-' are served as a
// whole instead of being split into failing segments.
func isIndependentRandomTokenPair(a, b string) bool {
	if len(a) < 20 || len(a) != len(b) {
		return false
	}
	isTok := func(s string) bool {
		trimmed := strings.TrimRight(s, "=")
		if len(trimmed) < 20 {
			return false
		}
		var hasUpper, hasLower, hasDigit bool
		for i := 0; i < len(trimmed); i++ {
			c := trimmed[i]
			switch {
			case c >= 'A' && c <= 'Z':
				hasUpper = true
			case c >= 'a' && c <= 'z':
				hasLower = true
			case c >= '0' && c <= '9':
				hasDigit = true
			case c == '_' || c == '-':
			default:
				return false
			}
		}
		classes := 0
		if hasUpper {
			classes++
		}
		if hasLower {
			classes++
		}
		if hasDigit {
			classes++
		}
		return classes >= 2
	}
	if !isTok(a) || !isTok(b) {
		return false
	}
	diffs := 0
	for i := 0; i < len(a); i++ {
		if a[i] != b[i] {
			diffs++
		}
	}
	return diffs*2 >= len(a)
}

// checkK8sPodNamePair checks whether a and b are Kubernetes Deployment pod
// names (<name>-<8..10-alnum-hash>-<5-lower-alnum>, e.g.
// "orders-api-7d9f8b6c4-xk9p2" vs "orders-api-7d9f8b6c4-mn3q7"). Returns
// bothPods=true when both match the pod-name shape, and sameWorkload=true only
// when they share the exact same workload prefix.
func checkK8sPodNamePair(a, b string) (bothPods, sameWorkload bool) {
	parsePod := func(s string) (prefix string, ok bool) {
		last := strings.LastIndexByte(s, '-')
		if last <= 0 || len(s)-last-1 != 5 {
			return "", false
		}
		suf := s[last+1:]
		for i := 0; i < len(suf); i++ {
			c := suf[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
				return "", false
			}
		}
		rest := s[:last]
		prev := strings.LastIndexByte(rest, '-')
		if prev <= 0 {
			return "", false
		}
		hash := rest[prev+1:]
		if len(hash) < 8 || len(hash) > 10 {
			return "", false
		}
		var hasDigit, hasLetter bool
		for i := 0; i < len(hash); i++ {
			c := hash[i]
			if c >= '0' && c <= '9' {
				hasDigit = true
			} else if c >= 'a' && c <= 'z' {
				hasLetter = true
			} else {
				return "", false
			}
		}
		if !hasDigit || !hasLetter {
			return "", false
		}
		return rest[:prev], true
	}
	pa, okA := parsePod(a)
	pb, okB := parsePod(b)
	if !okA || !okB {
		return false, false
	}
	return true, pa == pb
}

func isSnowflakeDigitToken(s string) bool {
	return len(s) >= 15 && len(s) <= 19 && s[0] != '0' && isASCIIPlainNumberToken(s)
}

func isRealEmailAddress(s string) (local, domain string, ok bool) {
	if s == "" || strings.ContainsAny(s, " \t\r\n<>\"'/?&") || strings.Contains(s, "://") {
		return "", "", false
	}
	at := strings.IndexByte(s, '@')
	if at <= 0 || at != strings.LastIndexByte(s, '@') || at == len(s)-1 {
		return "", "", false
	}
	local, domain = s[:at], s[at+1:]
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return "", "", false
	}
	return local, domain, true
}

func isIPv4HostPort(s string) (host, port string, ok bool) {
	host = s
	if colon := strings.LastIndexByte(s, ':'); colon > 0 {
		p := s[colon+1:]
		if !isASCIIPlainNumberToken(p) || len(p) > 5 {
			return "", "", false
		}
		host, port = s[:colon], p
	}
	parts := strings.Split(host, ".")
	if len(parts) != 4 {
		return "", "", false
	}
	for _, p := range parts {
		if len(p) == 0 || len(p) > 3 || !isASCIIPlainNumberToken(p) {
			return "", "", false
		}
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || v > 255 {
			return "", "", false
		}
	}
	return host, port, true
}

func parseSlashDateTriple(a, b, c string) (string, bool) {
	if len(a) != 4 || len(b) != 2 || len(c) != 2 {
		return "", false
	}
	if !isASCIIPlainNumberToken(a) || !isASCIIPlainNumberToken(b) || !isASCIIPlainNumberToken(c) {
		return "", false
	}
	d := a + "-" + b + "-" + c
	if _, err := time.Parse("2006-01-02", d); err != nil {
		return "", false
	}
	return d, true
}

// evaluateSlashPathPair compares two '/'-separated paths segment-by-segment,
// grouping YYYY/MM/DD date triples so dated upload paths such as
// "uploads/2026/12/23/<uuid>.png" vs "uploads/2026/12/24/<uuid>.png" pass
// while changed business path segments (e.g. tenantA vs tenantB) are refused.
func evaluateSlashPathPair(fieldName, recVal, liveVal string, opts dynamicval.Options) (bool, dynamicval.Verdict, string) {
	if !strings.Contains(recVal, "/") || !strings.Contains(liveVal, "/") {
		return false, dynamicval.VerdictDifferent, ""
	}
	rParts := strings.Split(recVal, "/")
	lParts := strings.Split(liveVal, "/")
	if len(rParts) != len(lParts) {
		return true, dynamicval.VerdictDifferent, "path_segment_count_diff"
	}
	overall := dynamicval.VerdictAppMinted
	unclearReason := ""
	for i := 0; i < len(rParts); i++ {
		if rParts[i] == lParts[i] {
			continue
		}
		// Check whether index i belongs to a YYYY/MM/DD date triple at
		// (i-2,i-1,i), (i-1,i,i+1), or (i,i+1,i+2).
		dateMatched := false
		for start := i - 2; start <= i; start++ {
			if start < 0 || start+2 >= len(rParts) {
				continue
			}
			rd, rOK := parseSlashDateTriple(rParts[start], rParts[start+1], rParts[start+2])
			ld, lOK := parseSlashDateTriple(lParts[start], lParts[start+1], lParts[start+2])
			if rOK && lOK {
				dv, _, dr := dynamicval.MatchFieldValueVerdict("date", rd, ld, opts)
				if dv == dynamicval.VerdictDifferent {
					return true, dynamicval.VerdictDifferent, dr
				}
				if dv == dynamicval.VerdictUnclear && overall != dynamicval.VerdictUnclear {
					overall = dynamicval.VerdictUnclear
					unclearReason = dr
				}
				if start+2 > i {
					i = start + 2
				}
				dateMatched = true
				break
			}
		}
		if dateMatched {
			continue
		}
		sv, sr := evaluateMySQLCompoundOrIdentPair(fieldName, rParts[i], lParts[i], opts, false)
		if sv == dynamicval.VerdictDifferent {
			return true, dynamicval.VerdictDifferent, sr
		}
		if sv == dynamicval.VerdictUnclear && overall != dynamicval.VerdictUnclear {
			overall = dynamicval.VerdictUnclear
			unclearReason = sr
		}
	}
	return true, overall, unclearReason
}

// evaluateMySQLURLPair verifies two http(s):// URLs share identical scheme,
// host (allowing IPv4 pod-IP host changes with identical port as
// VerdictUnclear), non-dynamic path segments, and query parameter keys, while
// permitting dynamic tokens in differing path/query value segments.
func evaluateMySQLURLPair(recURL, liveURL string, opts dynamicval.Options) (dynamicval.Verdict, string) {
	if recURL == liveURL {
		return dynamicval.VerdictAppMinted, ""
	}
	if v, _, r := dynamicval.MatchFieldValueVerdict("url", recURL, liveURL, opts); v == dynamicval.VerdictAppMinted || v == dynamicval.VerdictDifferent {
		return v, r
	}
	splitURL := func(u string) (scheme, host, path, query string, ok bool) {
		idx := strings.Index(u, "://")
		if idx <= 0 {
			return "", "", "", "", false
		}
		scheme = strings.ToLower(u[:idx])
		if scheme != "http" && scheme != "https" {
			return "", "", "", "", false
		}
		rest := u[idx+3:]
		if q := strings.IndexByte(rest, '?'); q >= 0 {
			query = rest[q+1:]
			rest = rest[:q]
		}
		if sl := strings.IndexByte(rest, '/'); sl >= 0 {
			host = rest[:sl]
			path = rest[sl:]
		} else {
			host = rest
		}
		return scheme, host, path, query, host != ""
	}
	rSch, rHost, rPath, rQuery, rOK := splitURL(recURL)
	lSch, lHost, lPath, lQuery, lOK := splitURL(liveURL)
	if !rOK || !lOK || rSch != lSch {
		return dynamicval.VerdictDifferent, "url_scheme_diff"
	}
	overall := dynamicval.VerdictAppMinted
	unclearReason := ""
	if rHost != lHost {
		_, rPort, rIP := isIPv4HostPort(rHost)
		_, lPort, lIP := isIPv4HostPort(lHost)
		if rIP && lIP && rPort == lPort {
			overall = dynamicval.VerdictUnclear
			unclearReason = "url_pod_ip"
		} else {
			return dynamicval.VerdictDifferent, "url_host_diff"
		}
	}
	if rPath != lPath {
		rSegs := strings.Split(rPath, "/")
		lSegs := strings.Split(lPath, "/")
		if len(rSegs) != len(lSegs) {
			return dynamicval.VerdictDifferent, "url_path_diff"
		}
		for i := range rSegs {
			if rSegs[i] == lSegs[i] {
				continue
			}
			sv, sr := evaluateMySQLCompoundOrIdentPair("path", rSegs[i], lSegs[i], opts, false)
			if sv == dynamicval.VerdictDifferent {
				return dynamicval.VerdictDifferent, "url_path_diff"
			}
			if sv == dynamicval.VerdictUnclear && overall != dynamicval.VerdictUnclear {
				overall = dynamicval.VerdictUnclear
				unclearReason = sr
			}
		}
	}
	if rQuery != lQuery {
		rPairs := strings.Split(rQuery, "&")
		lPairs := strings.Split(lQuery, "&")
		if len(rPairs) != len(lPairs) {
			return dynamicval.VerdictDifferent, "url_query_diff"
		}
		for i := range rPairs {
			if rPairs[i] == lPairs[i] {
				continue
			}
			rk, rv, rHas := strings.Cut(rPairs[i], "=")
			lk, lv, lHas := strings.Cut(lPairs[i], "=")
			if !rHas || !lHas || rk != lk {
				return dynamicval.VerdictDifferent, "url_query_key_diff"
			}
			qv, qr := evaluateMySQLCompoundOrIdentPair(rk, rv, lv, opts, false)
			if qv == dynamicval.VerdictDifferent {
				return dynamicval.VerdictDifferent, qr
			}
			if qv == dynamicval.VerdictUnclear && overall != dynamicval.VerdictUnclear {
				overall = dynamicval.VerdictUnclear
				unclearReason = qr
			}
		}
	}
	return overall, unclearReason
}

// evaluateTextWithEmbeddedURLs compares two text/HTML strings containing one
// or more http(s):// URLs, requiring all surrounding text to be byte-equal and
// every differing URL to pass evaluateMySQLURLPair.
func evaluateTextWithEmbeddedURLs(recVal, liveVal string, opts dynamicval.Options) (bool, dynamicval.Verdict, string) {
	if (!strings.Contains(recVal, "http://") && !strings.Contains(recVal, "https://")) ||
		(!strings.Contains(liveVal, "http://") && !strings.Contains(liveVal, "https://")) {
		return false, dynamicval.VerdictDifferent, ""
	}
	splitURLs := func(s string) (lits []string, urls []string) {
		pos := 0
		for pos < len(s) {
			iHTTP := strings.Index(s[pos:], "http://")
			iHTTPS := strings.Index(s[pos:], "https://")
			next := -1
			if iHTTP >= 0 && (iHTTPS < 0 || iHTTP < iHTTPS) {
				next = pos + iHTTP
			} else if iHTTPS >= 0 {
				next = pos + iHTTPS
			}
			if next < 0 {
				lits = append(lits, s[pos:])
				break
			}
			lits = append(lits, s[pos:next])
			end := next
			for end < len(s) {
				c := s[end]
				if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '"' || c == '\'' || c == '<' || c == '>' || c == ')' {
					break
				}
				end++
			}
			urls = append(urls, s[next:end])
			pos = end
		}
		return lits, urls
	}
	rLits, rURLs := splitURLs(recVal)
	lLits, lURLs := splitURLs(liveVal)
	if len(rURLs) == 0 || len(rURLs) != len(lURLs) || len(rLits) != len(lLits) {
		return true, dynamicval.VerdictDifferent, "embedded_url_structure_diff"
	}
	for i := range rLits {
		if rLits[i] != lLits[i] {
			return true, dynamicval.VerdictDifferent, "embedded_url_surrounding_text_diff"
		}
	}
	overall := dynamicval.VerdictAppMinted
	unclearReason := ""
	for i := range rURLs {
		if rURLs[i] == lURLs[i] {
			continue
		}
		uv, ur := evaluateMySQLURLPair(rURLs[i], lURLs[i], opts)
		if uv == dynamicval.VerdictDifferent {
			return true, dynamicval.VerdictDifferent, ur
		}
		if uv == dynamicval.VerdictUnclear && overall != dynamicval.VerdictUnclear {
			overall = dynamicval.VerdictUnclear
			unclearReason = ur
		}
	}
	return true, overall, unclearReason
}

// trimCommonDelimAffixes strips the longest shared delimiter-bounded prefix
// and suffix from a and b, returning (prefix, recMid, liveMid, suffix).
func trimCommonDelimAffixes(a, b string, isIdent bool) (prefix, recMid, liveMid, suffix string) {
	maxPref := len(a)
	if len(b) < maxPref {
		maxPref = len(b)
	}
	prefEnd := 0
	for i := 0; i < maxPref && a[i] == b[i]; i++ {
		if isMySQLCompoundDelim(a[i], isIdent) {
			prefEnd = i + 1
		}
	}
	aRest, bRest := a[prefEnd:], b[prefEnd:]
	maxSuf := len(aRest)
	if len(bRest) < maxSuf {
		maxSuf = len(bRest)
	}
	sufLen := 0
	for i := 0; i < maxSuf && aRest[len(aRest)-1-i] == bRest[len(bRest)-1-i]; i++ {
		if isMySQLCompoundDelim(aRest[len(aRest)-1-i], isIdent) {
			sufLen = i + 1
		}
	}
	return a[:prefEnd], aRest[:len(aRest)-sufLen], bRest[:len(bRest)-sufLen], aRest[len(aRest)-sufLen:]
}

func evaluateMySQLCompoundOrIdentPair(fieldName, recVal, liveVal string, opts dynamicval.Options, isIdent bool) (dynamicval.Verdict, string) {
	if recVal == liveVal {
		return dynamicval.VerdictAppMinted, ""
	}
	if mysqlPairIsKnown(opts, recVal, liveVal) {
		return dynamicval.VerdictDifferent, "known_value"
	}
	v, _, reason := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, opts)
	if v == dynamicval.VerdictAppMinted || v == dynamicval.VerdictDifferent {
		return v, reason
	}

	if !isIdent {
		// Preserve explicit dynamicval VerdictUnclear time/origin classifications
		// (epochs, non-fit dates, missing RecordedAt, Create-List-Use) and
		// 15-19 digit snowflakes, plus JWT / base64-JSON payloads already
		// deep-verified by dynamicval. Note: "origin index is incomplete" is
		// NOT short-circuited here so business/entity diffs (e.g. t-old-1 vs
		// t-new-7, tenantA vs tenantB) stay VerdictDifferent even when the
		// origin index is incomplete, while genuine unknown tokens still
		// return VerdictUnclear below.
		if reason == "unrecognized date or time value" ||
			reason == "unrecognized epoch timestamp value" ||
			reason == "recording has no request time" ||
			reason == "recorded value appeared in an earlier or overlapping answer" {
			return dynamicval.VerdictUnclear, reason
		}
		if isSnowflakeDigitToken(recVal) && isSnowflakeDigitToken(liveVal) {
			return dynamicval.VerdictUnclear, reason
		}
		if strings.HasPrefix(recVal, "eyJ") && strings.HasPrefix(liveVal, "eyJ") {
			return dynamicval.VerdictUnclear, reason
		}

		// Run the compound-name split rule ONLY for values that look like ONE
		// name (no space, quote, brace, '=', '?', '&', '@', '<', '>', '$', '+').
		// Other text handles JSON strings, real email addresses, URLs/links
		// with embedded tokens, and preserves dynamicval UNCLEAR on prose/hashes.
		if !looksLikeOneName(recVal) || !looksLikeOneName(liveVal) {
			if isJSONContainerString(recVal) && isJSONContainerString(liveVal) {
				leafEval := func(fp, rv, lv string) (dynamicval.Verdict, string) {
					return evaluateMySQLCompoundOrIdentPair(strings.TrimPrefix(fp, "json:"), rv, lv, opts, false)
				}
				return sameJSONStringValueVerdict(recVal, liveVal, true, leafEval)
			}
			if rLoc, rDom, rEm := isRealEmailAddress(recVal); rEm {
				if lLoc, lDom, lEm := isRealEmailAddress(liveVal); lEm {
					if !strings.EqualFold(rDom, lDom) {
						return dynamicval.VerdictDifferent, "email_domain_diff"
					}
					return evaluateMySQLCompoundOrIdentPair("email_local", rLoc, lLoc, opts, false)
				}
			}
			if !strings.ContainsAny(recVal, " \t\r\n<>\"'") && !strings.ContainsAny(liveVal, " \t\r\n<>\"'") &&
				(strings.HasPrefix(recVal, "http://") || strings.HasPrefix(recVal, "https://")) &&
				(strings.HasPrefix(liveVal, "http://") || strings.HasPrefix(liveVal, "https://")) {
				return evaluateMySQLURLPair(recVal, liveVal, opts)
			}
			if handled, uv, ur := evaluateTextWithEmbeddedURLs(recVal, liveVal, opts); handled {
				return uv, ur
			}
			return v, reason
		}

		// Kubernetes Deployment pod names (<name>-<8..10-hash>-<5-alnum>):
		// same workload prefix -> VerdictUnclear; different workload -> refused.
		if bothPods, sameWorkload := checkK8sPodNamePair(recVal, liveVal); bothPods {
			if sameWorkload {
				return dynamicval.VerdictUnclear, "pod_name"
			}
			return dynamicval.VerdictDifferent, "pod_workload_diff"
		}
		// Independent random tokens of same length >= 20 chars (nanoid,
		// base64url, Prisma cuid, even containing '_' or '-') stay whole
		// VerdictUnclear and are NEVER split into failing segments.
		if isIndependentRandomTokenPair(recVal, liveVal) {
			return dynamicval.VerdictUnclear, reason
		}
	}

	// Standalone short entity words (including camelCase like tenantA/tenantB)
	// and numbered entities (tenant1/tenant2, user10/user20,
	// enterpriseAccount1/enterpriseAccount2, east1/west2, us-east1/us-west2)
	// stay strictly VerdictDifferent even with no shared delimited affix.
	if isNumberedEntityPair(recVal, liveVal) ||
		(isShortEntityWordToken(recVal) && isShortEntityWordToken(liveVal)) {
		if isIdent {
			return dynamicval.VerdictDifferent, "table_name_entity_diff"
		}
		return dynamicval.VerdictDifferent, "numbered_entity_diff"
	}
	if (dynamicval.IsUUID(recVal) && (isShortEntityWordToken(liveVal) || isNumberedEntityToken(liveVal))) ||
		(dynamicval.IsUUID(liveVal) && (isShortEntityWordToken(recVal) || isNumberedEntityToken(recVal))) {
		return dynamicval.VerdictDifferent, "uuid_vs_entity_diff"
	}

	if !isIdent {
		if handled, pv, pr := evaluateSlashPathPair(fieldName, recVal, liveVal, opts); handled {
			return pv, pr
		}
	}

	prefix, recMid, liveMid, suffix := trimCommonDelimAffixes(recVal, liveVal, isIdent)
	if prefix == "" && suffix == "" {
		if isIdent {
			// Two SQL table/identifier names that share no delimited prefix or
			// suffix and did not match dynamicval (e.g. "t1" vs "t2") stay
			// strictly different.
			return dynamicval.VerdictDifferent, "table_name_diff"
		}
		return v, reason
	}
	if recMid == "" || liveMid == "" {
		return dynamicval.VerdictDifferent, "compound_shape_diff"
	}
	if mysqlPairIsKnown(opts, recMid, liveMid) {
		return dynamicval.VerdictDifferent, "known_value"
	}
	// Rounded date / hour / minute bucket inside a table or compound key name.
	// Walk delimiter boundaries from the longest shared prefix/suffix backwards
	// so multi-delimiter dates/times like "2026-12-23", "2026_12_23",
	// "2026-12-23:1504", or "20261223_1504" are never split across '-' / '_' / ':'.
	if matchMySQLDelimitedRoundedTimeBucket(recVal, liveVal, opts, isIdent) {
		return dynamicval.VerdictAppMinted, ""
	}

	// SQL table/identifier names must NEVER fall back to VerdictUnclear:
	// every differing table name must be proven VerdictAppMinted (via rounded
	// time bucket above or dynamicval on the single differing middle, e.g.
	// tmp_work_<uuid>). Multi-segment table diffs, cross-tenant daily tables,
	// versioned/sharded entity tables, and stale dates stay strictly refused.
	if isIdent {
		if strings.ContainsAny(recMid, "_-.") || strings.ContainsAny(liveMid, "_-.") {
			return dynamicval.VerdictDifferent, "table_name_segment_diff"
		}
		if isNumberedEntityPair(recMid, liveMid) || isASCIIPlainNumberToken(recMid) || isASCIIPlainNumberToken(liveMid) ||
			(isShortEntityWordToken(recMid) && isShortEntityWordToken(liveMid)) {
			return dynamicval.VerdictDifferent, "table_name_entity_diff"
		}
		mv, _, mr := dynamicval.MatchFieldValueVerdict(fieldName, recMid, liveMid, opts)
		if mv == dynamicval.VerdictAppMinted {
			return dynamicval.VerdictAppMinted, mr
		}
		return dynamicval.VerdictDifferent, "table_name_diff"
	}

	// Whole-middle check first so hyphenated/underscored random tokens (UUIDs,
	// ISO timestamps, base64url session IDs), prefixed recent epochs
	// ("ORD-1766570400123"), and plain-number middles ("order-1001-eu" vs
	// "order-1002-eu") are classified accurately before segment splitting.
	mv, _, mr := dynamicval.MatchFieldValueVerdict(fieldName, recMid, liveMid, opts)
	if mv == dynamicval.VerdictAppMinted || mv == dynamicval.VerdictDifferent {
		return mv, mr
	}
	if mr == "unrecognized date or time value" ||
		mr == "unrecognized epoch timestamp value" ||
		mr == "recording has no request time" ||
		mr == "recorded value appeared in an earlier or overlapping answer" {
		return dynamicval.VerdictUnclear, mr
	}
	if bothPods, sameWorkload := checkK8sPodNamePair(recMid, liveMid); bothPods {
		if sameWorkload {
			return dynamicval.VerdictUnclear, "pod_name"
		}
		return dynamicval.VerdictDifferent, "pod_workload_diff"
	}
	if isIndependentRandomTokenPair(recMid, liveMid) {
		return dynamicval.VerdictUnclear, mr
	}

	// For compound keys whose differing middle still contains ':', '/', '_',
	// '.', or '-' segments (e.g. "tenantA:2026-12-23" vs "tenantB:2026-12-24",
	// "acct_100:2026-12-23" vs "acct_200:2026-12-24",
	// "tenantA.20261223" vs "tenantB.20261224"), verify EVERY differing
	// segment is proven app-minted (rounded time bucket or VerdictAppMinted)
	// so any changed tenant/account/entity part is strictly refused.
	for _, sep := range []string{":", "/", "_", ".", "-"} {
		if strings.Contains(recMid, sep) && strings.Contains(liveMid, sep) {
			rParts := strings.Split(recMid, sep)
			lParts := strings.Split(liveMid, sep)
			if len(rParts) != len(lParts) {
				return dynamicval.VerdictDifferent, "compound_segment_count_diff"
			}
			for i := range rParts {
				if rParts[i] == lParts[i] {
					continue
				}
				if matchMySQLRoundedTimeBucket(rParts[i], lParts[i], opts) {
					continue
				}
				if isNumberedEntityPair(rParts[i], lParts[i]) || isASCIIPlainNumberToken(rParts[i]) || isASCIIPlainNumberToken(lParts[i]) ||
					(isShortEntityWordToken(rParts[i]) && isShortEntityWordToken(lParts[i])) {
					return dynamicval.VerdictDifferent, "compound_segment_diff"
				}
				sv, _, sr := dynamicval.MatchFieldValueVerdict(fieldName, rParts[i], lParts[i], opts)
				if sv != dynamicval.VerdictAppMinted {
					return dynamicval.VerdictDifferent, sr
				}
			}
			return dynamicval.VerdictAppMinted, ""
		}
	}

	if isNumberedEntityPair(recMid, liveMid) || isASCIIPlainNumberToken(recMid) || isASCIIPlainNumberToken(liveMid) ||
		(isShortEntityWordToken(recMid) && isShortEntityWordToken(liveMid)) {
		return dynamicval.VerdictDifferent, "numbered_entity_diff"
	}
	return mv, mr
}

func containsASCIIFold(s, sub string) bool {
	if len(sub) == 0 || len(sub) > len(s) {
		return false
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		match := true
		for j := 0; j < len(sub); j++ {
			a, b := s[i+j], sub[j]
			if a >= 'a' && a <= 'z' {
				a -= 'a' - 'A'
			}
			if b >= 'a' && b <= 'z' {
				b -= 'a' - 'A'
			}
			if a != b {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func firstASCIIWordUpper(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	end := 0
	for end < len(s) && ((s[end] >= 'a' && s[end] <= 'z') || (s[end] >= 'A' && s[end] <= 'Z')) {
		end++
	}
	if end == 0 {
		return ""
	}
	return strings.ToUpper(s[:end])
}

// firstSQLTableToken scans sql in O(len(sql)) with zero allocations for the
// first table identifier following FROM, INTO, UPDATE, or TABLE (skipping
// common DML modifiers such as IGNORE, LOW_PRIORITY, QUICK, ONLY). Returns ""
// when none is found cleanly.
func firstSQLTableToken(sql string) string {
	n := len(sql)
	isWord := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '$'
	}
	nextTok := func(pos int) (tok string, next int) {
		for pos < n {
			c := sql[pos]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ',' || c == '(' || c == ')' {
				pos++
				continue
			}
			if c == '\'' || c == '"' {
				q := c
				pos++
				for pos < n {
					if sql[pos] == '\\' && pos+1 < n {
						pos += 2
						continue
					}
					if sql[pos] == q {
						pos++
						if pos < n && sql[pos] == q {
							pos++
							continue
						}
						break
					}
					pos++
				}
				continue
			}
			if c == '`' {
				pos++
				start := pos
				for pos < n && sql[pos] != '`' {
					pos++
				}
				tok = sql[start:pos]
				if pos < n {
					pos++
				}
				return tok, pos
			}
			if isWord(c) {
				start := pos
				for pos < n && isWord(sql[pos]) {
					pos++
				}
				return sql[start:pos], pos
			}
			pos++
		}
		return "", n
	}
	for pos := 0; pos < n; {
		tok, next := nextTok(pos)
		pos = next
		if tok == "" {
			break
		}
		switch strings.ToUpper(tok) {
		case "FROM", "INTO", "UPDATE", "TABLE":
			for pos < n {
				t2, next2 := nextTok(pos)
				pos = next2
				if t2 == "" {
					return ""
				}
				u2 := strings.ToUpper(t2)
				if u2 == "IGNORE" || u2 == "LOW_PRIORITY" || u2 == "QUICK" || u2 == "ONLY" || u2 == "IF" || u2 == "NOT" || u2 == "EXISTS" || u2 == "TEMPORARY" {
					continue
				}
				// Skip schema qualifier (`db`.`tbl` -> return `tbl`).
				if pos < n && sql[pos] == '.' {
					pos++
					if t3, _ := nextTok(pos); t3 != "" {
						return t3
					}
				}
				return t2
			}
		}
	}
	return ""
}

// sqlCouldDifferInDynamicTable is a fast zero-parse prefilter deciding whether
// two non-matching SQL statements could plausibly be the same statement with an
// app-made dynamic table name (e.g. events_20261223 vs events_20261224,
// rate_limit_20261223_1430 vs rate_limit_20261224_1545, tmp_work_<uuid>).
// Rejects same-table queries (e.g. literal syntax diffs), plain-word unrelated
// tables (users vs orders), and mismatched SQL verbs in O(len(sql)) without
// invoking Vitess.
func sqlCouldDifferInDynamicTable(recSQL, liveSQL string) bool {
	if recSQL == "" || liveSQL == "" || recSQL == liveSQL {
		return false
	}
	rv := firstASCIIWordUpper(recSQL)
	lv := firstASCIIWordUpper(liveSQL)
	if rv == "" || rv != lv {
		return false
	}
	switch rv {
	case "SELECT", "INSERT", "UPDATE", "DELETE", "REPLACE", "CREATE", "DROP", "TRUNCATE":
	default:
		return false
	}
	recTbl := firstSQLTableToken(recSQL)
	liveTbl := firstSQLTableToken(liveSQL)
	if recTbl != "" && liveTbl != "" {
		if strings.EqualFold(recTbl, liveTbl) {
			// Primary table is identical: unless a JOIN introduces a second
			// table, this cannot be a dynamic table-name difference.
			if !containsASCIIFold(recSQL, "JOIN") {
				return false
			}
		} else {
			// Primary tables differ: require at least one digit in BOTH table
			// names (every date/minute/UUID/token dynamic table name carries
			// digits; plain-word tables like users vs orders or events_alpha
			// vs events_beta fail fast here with zero Vitess parse).
			hasDigit := func(s string) bool {
				for i := 0; i < len(s); i++ {
					if s[i] >= '0' && s[i] <= '9' {
						return true
					}
				}
				return false
			}
			if !hasDigit(recTbl) || !hasDigit(liveTbl) {
				return false
			}
			return true
		}
	}
	// Fallback for multi-table JOINs: verify via Vitess AST that at least one
	// table name actually differs (so same-table literal syntax diffs such as
	// string vs 0b bit-literal never enter dynamic-table excusal).
	hasDigit := func(s string) bool {
		for i := 0; i < len(s); i++ {
			if s[i] >= '0' && s[i] <= '9' {
				return true
			}
		}
		return false
	}
	if !hasDigit(recSQL) || !hasDigit(liveSQL) {
		return false
	}
	p := getReadOnlyParser()
	if p == nil {
		return false
	}
	recStmt, err1 := p.Parse(recSQL)
	if err1 != nil {
		return false
	}
	liveStmt, err2 := p.Parse(liveSQL)
	if err2 != nil {
		return false
	}
	var recT, liveT []string
	_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		if tn, ok := node.(sqlparser.TableName); ok && !tn.Name.IsEmpty() {
			recT = append(recT, tn.Name.String())
		}
		return true, nil
	}, recStmt)
	_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		if tn, ok := node.(sqlparser.TableName); ok && !tn.Name.IsEmpty() {
			liveT = append(liveT, tn.Name.String())
		}
		return true, nil
	}, liveStmt)
	if len(recT) == 0 || len(recT) != len(liveT) {
		return false
	}
	for i := range recT {
		if !strings.EqualFold(recT[i], liveT[i]) && hasDigit(recT[i]) && hasDigit(liveT[i]) {
			return true
		}
	}
	return false
}

// extractSQLDifferingTablePairs parses recSQL and liveSQL with Vitess and
// returns the ordered differing (recordedTableName, liveTableName) pairs ONLY
// when both statements have the exact same AST structure (same database
// qualifiers, columns, joins, clauses, and literal placeholders) once differing
// table names are normalized to positional sentinels.
func extractSQLDifferingTablePairs(recSQL, liveSQL string) (pairs [][2]string, ok bool) {
	if !sqlCouldDifferInDynamicTable(recSQL, liveSQL) {
		return nil, false
	}
	defer func() {
		if r := recover(); r != nil {
			pairs, ok = nil, false
		}
	}()
	p := getReadOnlyParser()
	if p == nil {
		return nil, false
	}
	recStmt, err1 := p.Parse(recSQL)
	if err1 != nil {
		return nil, false
	}
	liveStmt, err2 := p.Parse(liveSQL)
	if err2 != nil {
		return nil, false
	}
	collectAndNormalize := func(stmt sqlparser.Statement) ([]sqlparser.TableName, sqlparser.SQLNode) {
		var out []sqlparser.TableName
		rewritten := sqlparser.Rewrite(stmt, func(cursor *sqlparser.Cursor) bool {
			switch tn := cursor.Node().(type) {
			case sqlparser.TableName:
				if !tn.Name.IsEmpty() {
					out = append(out, tn)
					repl := tn
					repl.Name = sqlparser.NewIdentifierCS("__keploy_dyn_tbl_" + strconv.Itoa(len(out)-1))
					cursor.Replace(repl)
				}
			case *sqlparser.TableName:
				if tn != nil && !tn.Name.IsEmpty() {
					out = append(out, *tn)
					repl := *tn
					repl.Name = sqlparser.NewIdentifierCS("__keploy_dyn_tbl_" + strconv.Itoa(len(out)-1))
					cursor.Replace(&repl)
				}
			}
			return true
		}, nil)
		return out, rewritten
	}
	recTables, recOut := collectAndNormalize(recStmt)
	liveTables, liveOut := collectAndNormalize(liveStmt)
	if len(recTables) == 0 || len(recTables) != len(liveTables) {
		return nil, false
	}
	seenMap := make(map[string]string, len(recTables))
	for i := range recTables {
		// Database qualifiers must match identically (never cross databases).
		if !strings.EqualFold(recTables[i].Qualifier.String(), liveTables[i].Qualifier.String()) {
			return nil, false
		}
		rn := recTables[i].Name.String()
		ln := liveTables[i].Name.String()
		rKey := strings.ToLower(rn)
		lKey := strings.ToLower(ln)
		if prev, ok := seenMap[rKey]; ok && prev != lKey {
			// Self-join consistency: one repeated recorded table name must map
			// to the same live table name everywhere in the statement.
			return nil, false
		}
		seenMap[rKey] = lKey
		if strings.EqualFold(rn, ln) {
			continue
		}
		pairs = append(pairs, [2]string{rn, ln})
	}
	if len(pairs) == 0 {
		return nil, false
	}
	recNorm := sqlparser.String(recOut)
	liveNorm := sqlparser.String(liveOut)
	if recNorm != liveNorm {
		return nil, false
	}
	return pairs, true
}

// formatBinaryUUID16IfRFC4122 formats a 16-byte raw binary value (such as a
// MySQL BINARY(16) / UUID_TO_BIN column) as canonical lowercase RFC 4122 UUID
// string ONLY when it carries the RFC 4122 variant (10xx) and a dynamic UUID
// version (v1, v4, v6, or v7). Deterministic hashes (v3, v5), zero/counting
// sequences, and arbitrary binary BLOBs return ("", false) so non-UUID binary
// bytes stay strictly exact.
func formatBinaryUUID16IfRFC4122(raw []byte) (string, bool) {
	if len(raw) != 16 {
		return "", false
	}
	// RFC 4122 variant bits: 10xxxxxx in byte 8.
	if raw[8]&0xc0 != 0x80 {
		return "", false
	}
	ver := raw[6] >> 4
	if ver != 1 && ver != 4 && ver != 6 && ver != 7 {
		return "", false
	}
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]), true
}

// decodeBase64Exact16 decodes a 24-character standard base64 string (with "=="
// padding) into exactly 16 raw bytes, matching how MySQL prepared-statement
// decoding serializes non-ASCII BINARY(16) parameters.
func decodeBase64Exact16(s string) ([]byte, bool) {
	if len(s) != 24 || !strings.HasSuffix(s, "==") {
		return nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(raw) != 16 {
		return nil, false
	}
	return raw, true
}
