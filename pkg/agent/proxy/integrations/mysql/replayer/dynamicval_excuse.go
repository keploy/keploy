package replayer

import (
	"context"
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
	mu               sync.Mutex
	seen             map[string]struct{}
	overflowNotified bool
}

type mysqlNoticeMark uint8

const (
	mysqlNoticeSkip mysqlNoticeMark = iota
	mysqlNoticeEmit
	mysqlNoticeOverflow
)

func (s *mysqlDynamicNoticeState) markOnce(key string) mysqlNoticeMark {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = make(map[string]struct{}, 8)
	}
	if _, ok := s.seen[key]; ok {
		return mysqlNoticeSkip
	}
	if len(s.seen) >= maxMySQLNoticeKeysPerSet {
		if s.overflowNotified {
			return mysqlNoticeSkip
		}
		s.overflowNotified = true
		return mysqlNoticeOverflow
	}
	s.seen[key] = struct{}{}
	return mysqlNoticeEmit
}

func (s *mysqlDynamicNoticeState) clear() {
	s.mu.Lock()
	s.seen = nil
	s.overflowNotified = false
	s.mu.Unlock()
}

func (s *mysqlDynamicNoticeState) count() int {
	s.mu.Lock()
	n := len(s.seen)
	s.mu.Unlock()
	return n
}

func markMySQLDynamicNoticeOnce(logger *zap.Logger, mockDb integrations.MockMemDb, key string) bool {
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
	mark := st.markOnce(key)
	if mark == mysqlNoticeEmit {
		integrations.WhenRestaged(mockDb, mysqlDynamicNoticeSlot{}, func() {
			st.clear()
		})
		return true
	}
	if mark == mysqlNoticeOverflow {
		integrations.WhenRestaged(mockDb, mysqlDynamicNoticeSlot{}, func() {
			st.clear()
		})
		if logger != nil {
			logger.Info("mysql replay notice: more than 64 distinct MySQL replay notice shapes in this test set (and more)",
				zap.Int("limit", maxMySQLNoticeKeysPerSet))
		}
	}
	return false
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
	srcDb := mockDb
	if u, ok := mockDb.(interface{ dynamicValSourceDb() integrations.MockMemDb }); ok && u.dynamicValSourceDb() != nil {
		srcDb = u.dynamicValSourceDb()
	}
	opts := integrations.DynamicValOptions(srcDb, time.Time{})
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
	if !markMySQLDynamicNoticeOnce(logger, mockDb, key) {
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
	if !markMySQLDynamicNoticeOnce(logger, mockDb, key) {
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
	if !markMySQLDynamicNoticeOnce(logger, mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: served look-alike MySQL recordings in recorded order (reported once per test set)",
		zap.String("statement", sqlShape))
}

func noticeMySQLSchemaDiffOnce(logger *zap.Logger, mockDb integrations.MockMemDb, recDB, liveDB, sqlShape string) {
	if logger == nil {
		return
	}
	key := "schema:" + strings.ToLower(recDB) + "->" + strings.ToLower(liveDB)
	if !markMySQLDynamicNoticeOnce(logger, mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: served MySQL recording whose recorded schema differs from live connection schema (reported once per test set)",
		zap.String("recordedSchema", recDB),
		zap.String("liveSchema", liveDB),
		zap.String("statement", sqlShape))
}

// newMySQLDynamicValVerdictEvaluator builds a per-candidate three-way verdict
// evaluator from a pinned call-level baseOpts by copying baseOpts and setting
// RecordedAt from cand.
func newMySQLDynamicValVerdictEvaluator(ctx context.Context, baseOpts dynamicval.Options, cand *models.Mock, names sqlFieldNames, attrNames []string) mysqlLeafEvaluator {
	if cand == nil {
		return nil
	}
	opts := baseOpts
	opts.RecordedAt = cand.Spec.ReqTimestampMock
	return func(fieldPath, recVal, liveVal string) (dynamicval.Verdict, string) {
		if fieldPath == "body.query.template" {
			return evaluateMySQLCompoundOrIdentPair(ctx, "table_name", recVal, liveVal, opts, true)
		}
		fieldName := resolveMySQLDynamicFieldName(fieldPath, names, attrNames)
		return evaluateMySQLCompoundOrIdentPair(ctx, fieldName, recVal, liveVal, opts, false)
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

	// Year-month buckets (YYYYMM, YYYY_MM, YYYY-MM): app-made ONLY when recMid
	// is the recording's month and liveMid is the live app clock's current month
	// (e.g. events_2026_11 recorded 30 Nov -> events_2026_12 replayed 1 Dec).
	// Historical/static months (2020_01 vs 2020_02) stay refused.
	for _, layout := range []string{"200601", "2006_01", "2006-01"} {
		if len(recMid) != len(layout) || len(liveMid) != len(layout) {
			continue
		}
		rt, err1 := time.ParseInLocation(layout, recMid, time.UTC)
		lt, err2 := time.ParseInLocation(layout, liveMid, time.UTC)
		if err1 != nil || err2 != nil {
			continue
		}
		for _, loc := range mysqlCommonUTCOffsets {
			recAt := opts.RecordedAt.In(loc)
			liveAt := now.In(loc)
			if rt.Year() == recAt.Year() && rt.Month() == recAt.Month() &&
				lt.Year() == liveAt.Year() && lt.Month() == liveAt.Month() {
				return true
			}
		}
		return false
	}

	// Plain 4-digit year part (YYYY): app-made ONLY when recMid is the
	// recording's year and liveMid is the live app clock's current year (e.g.
	// archive_2026 recorded 31 Dec -> archive_2027 replayed 1 Jan).
	if len(recMid) == 4 && len(liveMid) == 4 && isASCIIPlainNumberToken(recMid) && isASCIIPlainNumberToken(liveMid) {
		rt, err1 := time.ParseInLocation("2006", recMid, time.UTC)
		lt, err2 := time.ParseInLocation("2006", liveMid, time.UTC)
		if err1 == nil && err2 == nil {
			for _, loc := range mysqlCommonUTCOffsets {
				if rt.Year() == opts.RecordedAt.In(loc).Year() && lt.Year() == now.In(loc).Year() {
					return true
				}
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

// isMySQLHexWithAlphaAndDigit reports whether s is a hex token of at least 8
// characters containing at least one ASCII hex letter (a-f/A-F) and at least
// one ASCII digit (0-9). Used for dynamic table/schema suffix parts such as
// tmp_a1b2c3d4 while refusing plain words, short tokens, and plain numbers.
func isMySQLHexWithAlphaAndDigit(s string) bool {
	if len(s) < 8 {
		return false
	}
	hasAlpha, hasDigit := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			hasAlpha = true
		default:
			return false
		}
	}
	return hasAlpha && hasDigit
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

// evaluateMySQLCompoundOrIdentPair classifies a differing SQL identifier or
// value pair. For SQL table identifiers (isIdent=true, structural AST rule),
// only proven app-minted names (rounded time buckets or a single dynamicval
// VerdictAppMinted segment such as tmp_work_<uuid>) are accepted; table names
// never fall back to VerdictUnclear. For ordinary values (isIdent=false),
// dynamicval's three-way verdict is propagated verbatim without post-dynamicval
// value filters: only structural rules (JSON vs plain text, JSON type/field
// mismatches) and rounded time-bucket upgrades apply.
func evaluateMySQLCompoundOrIdentPair(ctx context.Context, fieldName, recVal, liveVal string, opts dynamicval.Options, isIdent bool) (dynamicval.Verdict, string) {
	if recVal == liveVal {
		return dynamicval.VerdictAppMinted, ""
	}
	if mysqlPairIsKnown(opts, recVal, liveVal) {
		return dynamicval.VerdictDifferent, "known_value"
	}

	// Structural JSON check for non-identifier values: JSON container vs plain
	// text is always refused; two JSON containers are compared structurally
	// with scalar leaves delegated verbatim to dynamicval.
	if !isIdent {
		rJSON := isJSONContainerString(recVal)
		lJSON := isJSONContainerString(liveVal)
		if rJSON && lJSON {
			leafEval := func(fp, rv, lv string) (dynamicval.Verdict, string) {
				return evaluateMySQLCompoundOrIdentPair(ctx, strings.TrimPrefix(fp, "json:"), rv, lv, opts, false)
			}
			return sameJSONStringValueVerdict(ctx, recVal, liveVal, true, leafEval)
		}
		if rJSON != lJSON {
			if rJSON {
				if _, ok := decodeStrictJSONContainer(recVal); ok {
					return dynamicval.VerdictDifferent, "json_vs_plain_text"
				}
			} else {
				if _, ok := decodeStrictJSONContainer(liveVal); ok {
					return dynamicval.VerdictDifferent, "json_vs_plain_text"
				}
			}
		}
	}

	v, _, reason := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, opts)
	if v == dynamicval.VerdictAppMinted || v == dynamicval.VerdictDifferent {
		return v, reason
	}

	// SQL table/identifier names (structural SQL AST rule): NEVER fall back
	// to VerdictUnclear. Only rounded date/hour/minute table buckets or a
	// single differing VerdictAppMinted segment (e.g. tmp_work_<uuid>) pass.
	if isIdent {
		if matchMySQLDelimitedRoundedTimeBucket(recVal, liveVal, opts, true) {
			return dynamicval.VerdictAppMinted, ""
		}
		prefix, recMid, liveMid, suffix := trimCommonDelimAffixes(recVal, liveVal, true)
		if (prefix == "" && suffix == "") || recMid == "" || liveMid == "" {
			return dynamicval.VerdictDifferent, "table_name_diff"
		}
		if mysqlPairIsKnown(opts, recMid, liveMid) {
			return dynamicval.VerdictDifferent, "known_value"
		}
		if strings.ContainsAny(recMid, "_-.") || strings.ContainsAny(liveMid, "_-.") ||
			isASCIIPlainNumberToken(recMid) || isASCIIPlainNumberToken(liveMid) {
			return dynamicval.VerdictDifferent, "table_name_segment_diff"
		}
		mv, _, mr := dynamicval.MatchFieldValueVerdict(fieldName, recMid, liveMid, opts)
		if mv == dynamicval.VerdictAppMinted {
			return dynamicval.VerdictAppMinted, mr
		}
		if isMySQLHexWithAlphaAndDigit(recMid) && isMySQLHexWithAlphaAndDigit(liveMid) {
			return dynamicval.VerdictUnclear, "table_name_hex_part"
		}
		return dynamicval.VerdictDifferent, "table_name_diff"
	}

	// Ordinary values where dynamicval returned VerdictUnclear: upgrade ONLY
	// proven rounded time buckets inside a delimited compound key (e.g.
	// "counter:tenantA:2026-12-23" -> "counter:tenantA:2026-12-24") to
	// VerdictAppMinted; NEVER override dynamicval's VerdictUnclear into a
	// refusal.
	if matchMySQLDelimitedRoundedTimeBucket(recVal, liveVal, opts, false) {
		return dynamicval.VerdictAppMinted, ""
	}
	return v, reason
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
